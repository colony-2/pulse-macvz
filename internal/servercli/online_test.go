package servercli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	macvz "github.com/colony-2/pulse-macvz"
	api "github.com/colony-2/pulse-provider-api"
	"github.com/colony-2/pulse-provider-api/plugin"
)

type onlineFake struct {
	onlineRuntime
	mu                                      sync.Mutex
	phase                                   string
	ready, active, paused, draining, purged atomic.Bool
	closed, reconciles, logReads            atomic.Int32
}

func (*onlineFake) Check(context.Context) error                       { return nil }
func (f *onlineFake) Close() error                                    { f.closed.Add(1); return nil }
func (f *onlineFake) PauseAdmissions(_ context.Context, v bool) error { f.paused.Store(v); return nil }
func (f *onlineFake) ReconcileMaintenance(context.Context) error      { f.reconciles.Add(1); return nil }
func (f *onlineFake) Reconcile(ctx context.Context) error             { return f.ReconcileMaintenance(ctx) }
func (*onlineFake) RepairPreparations(context.Context) (bool, error)  { return false, nil }
func (*onlineFake) PreparationProgress() (macvz.PreparationProgress, error) {
	return macvz.PreparationProgress{}, nil
}
func (f *onlineFake) Slots() ([]macvz.SlotStatus, error) {
	if f.draining.Load() {
		return nil, nil
	}
	phase := "preparing"
	if f.ready.Load() {
		phase = "ready"
	}
	return []macvz.SlotStatus{{ID: "standard-0001", Phase: phase}}, nil
}
func (f *onlineFake) Images() ([]macvz.ImageStatus, error) {
	phase := "preparing"
	if f.ready.Load() {
		phase = "ready"
	}
	return []macvz.ImageStatus{{Name: "base", Base: "macos-26-arm64", Phase: phase}}, nil
}
func (*onlineFake) DockerAllocations() ([]macvz.DockerStatus, error) { return nil, nil }
func (f *onlineFake) List(context.Context, api.ListRequest) (api.ListResponse, error) {
	if f.active.Load() {
		return api.ListResponse{Items: []api.Instance{{ID: "accepted-job"}}}, nil
	}
	return api.ListResponse{Items: []api.Instance{}}, nil
}
func (f *onlineFake) Drain(context.Context) error { f.draining.Store(true); return nil }
func (f *onlineFake) ImageUpgradeState() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.phase, nil
}
func (f *onlineFake) BeginImageUpgrade(context.Context) error {
	if f.active.Load() || !f.draining.Load() {
		return errors.New("checkpoint touched accepted work")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phase = "staged"
	return nil
}
func (f *onlineFake) ActivateImageUpgrade(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phase = "preparing"
	return nil
}
func (f *onlineFake) CommitImageUpgrade(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phase = ""
	return nil
}
func (*onlineFake) RollbackImageUpgrade(context.Context) (bool, error) { return true, nil }
func (f *onlineFake) PurgeImages(context.Context) error {
	if f.active.Load() || !f.draining.Load() {
		return errors.New("purge touched accepted work")
	}
	f.purged.Store(true)
	return nil
}
func (*onlineFake) GetCapabilities(context.Context) (api.Capabilities, error) {
	return api.Capabilities{BasesComplete: true}, nil
}
func (f *onlineFake) GetLaunchLog(context.Context, api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	f.logReads.Add(1)
	return api.LaunchLogResponse{}, nil
}
func (f *onlineFake) Submit(_ context.Context, ls []api.Launch, _ api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	out := []api.Submission{}
	for _, l := range ls {
		s := api.Accepted
		reason := ""
		if f.paused.Load() {
			s = api.NoCapacity
			reason = "maintenance"
		}
		out = append(out, api.Submission{LaunchID: l.LaunchID, Status: s, Reason: reason})
	}
	return out, nil, nil
}

func onlineTestOptions(t *testing.T) serverOptions {
	t.Helper()
	cmd, o := providerCommandOptions("server", "", nil)
	for k, v := range map[string]string{"macos-capacity": "1", "linux-capacity": "0", "macos-docker-capacity": "0", "macos-base": "macos-26-arm64", "vm-home": filepath.Join(t.TempDir(), "pool"), "state-dir": t.TempDir(), "poll-interval": "1s"} {
		if err := cmd.Flags().Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	o.log = io.Discard
	o.configPath = filepath.Join(t.TempDir(), "provider.json")
	if err := o.resolvePool(); err != nil {
		t.Fatal(err)
	}
	o.flags = configurationFlags(cmd)
	return *o
}
func testControl(t *testing.T, o serverOptions, open runtimeOpener) (*onlinePool, *maintenanceControl) {
	t.Helper()
	p, err := newOnlinePool(o, open)
	if err != nil {
		t.Fatal(err)
	}
	c, err := startMaintenanceControl(t.Context(), p)
	if err != nil {
		p.close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.close(time.Second); err != nil {
			t.Error(err)
		}
	})
	return p, c
}
func reqFor(t *testing.T, o serverOptions, kind string) maintenanceRequest {
	t.Helper()
	id, err := randomControlID()
	if err != nil {
		t.Fatal(err)
	}
	return maintenanceRequest{ID: id, Kind: kind, Owner: o.owner, Home: o.vmHome, Flags: map[string]string{}}
}
func awaitOnline(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("online condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
func awaitOperation(t *testing.T, c *maintenanceControl) maintenanceSnapshot {
	t.Helper()
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("maintenance did not finish")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current.Snapshot
}

func TestOnlineUpgradeDrainsJobsKeepsRPCsAndSurvivesCollectorDisconnect(t *testing.T) {
	o := onlineTestOptions(t)
	old, next := &onlineFake{}, &onlineFake{}
	old.ready.Store(true)
	old.active.Store(true)
	next.ready.Store(true)
	var opens atomic.Int32
	p, c := testControl(t, o, func(serverOptions) (runtimeProvider, error) {
		if opens.Add(1) == 1 {
			return old, nil
		}
		if old.active.Load() || !old.purged.Load() || old.closed.Load() != 1 {
			return nil, errors.New("replacement before drain/purge/close")
		}
		return next, nil
	})
	f := &providerFactory{open: p.lease, fail: func(err error) { t.Error(err) }}
	provider, cleanup, err := f.construct(t.Context(), plugin.Init{Lifetime: t.Context()})
	if err != nil {
		t.Fatal(err)
	}
	state, err := c.start(reqFor(t, o, "upgrade"))
	if err != nil {
		t.Fatal(err)
	}
	awaitOnline(t, func() bool { return old.draining.Load() })
	if old.closed.Load() != 0 || old.purged.Load() {
		t.Fatal("maintenance interrupted accepted work")
	}
	results, _, err := provider.Submit(t.Context(), []api.Launch{{LaunchID: "new"}}, api.SubmitOptions{})
	if err != nil || results[0].Status != api.NoCapacity {
		t.Fatal(results, err)
	}
	list, err := provider.List(t.Context(), api.ListRequest{})
	if err != nil || len(list.Items) != 1 {
		t.Fatal("accepted job disappeared", list, err)
	}
	if _, err := provider.(api.ProviderWithLaunchLogs).GetLaunchLog(t.Context(), api.LaunchLogRequest{LaunchID: "existing"}); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if old.closed.Load() != 0 {
		t.Fatal("collector disconnect closed maintenance runtime")
	}
	nextFactory := &providerFactory{open: p.lease, fail: func(err error) { t.Error(err) }}
	provider, cleanup, err = nextFactory.construct(t.Context(), plugin.Init{Lifetime: t.Context()})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup(t.Context())
	if _, err := c.start(reqFor(t, o, "setup")); err == nil {
		t.Fatal("concurrent incompatible operation accepted")
	}
	attached, err := c.start(reqFor(t, o, "upgrade"))
	if err != nil || attached.ID != state.ID {
		t.Fatal("did not attach", attached, err)
	}
	old.active.Store(false)
	finished := awaitOperation(t, c)
	if finished.State != "complete" {
		t.Fatal(finished.Error)
	}
	if opens.Load() != 2 || next.closed.Load() != 0 || next.paused.Load() {
		t.Fatal("runtime not retained/resumed", opens.Load(), next.closed.Load(), next.paused.Load())
	}
	results, _, err = provider.Submit(t.Context(), []api.Launch{{LaunchID: "after"}}, api.SubmitOptions{})
	if err != nil || results[0].Status != api.Accepted {
		t.Fatal(results, err)
	}
	var saved savedConfiguration
	if err := readControlJSON(o.configPath, &saved); err != nil {
		t.Fatal("config not persisted by server", err)
	}
}

type attachmentWriter struct {
	io.Writer
	ready chan struct{}
	once  sync.Once
}

func (w *attachmentWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	if bytes.Contains(b, []byte("Following server-owned")) {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}

func TestOnlineClientDetachesAndReattachesWithoutCancellingSetup(t *testing.T) {
	o := onlineTestOptions(t)
	r := &onlineFake{}
	var opens atomic.Int32
	_, c := testControl(t, o, func(serverOptions) (runtimeProvider, error) { opens.Add(1); return r, nil })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		handled, err := requestOnlineMaintenance(ctx, o, "setup", nil)
		if !handled {
			err = errors.New("fell back to direct controller")
		}
		done <- err
	}()
	awaitOnline(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.current != nil && c.current.Snapshot.State == "running"
	})
	cancel()
	if err := <-done; err == nil {
		t.Fatal("detach was not reported")
	}
	c.mu.Lock()
	id := c.current.Snapshot.ID
	state := c.current.Snapshot.State
	c.mu.Unlock()
	if state != "running" {
		t.Fatal("client cancelled maintenance")
	}
	var output bytes.Buffer
	attached := make(chan struct{})
	o.log = &attachmentWriter{Writer: &output, ready: attached}
	go func() { _, err := requestOnlineMaintenance(t.Context(), o, "setup", nil); done <- err }()
	select {
	case <-attached:
	case <-time.After(3 * time.Second):
		t.Fatal("second client did not attach")
	}
	r.ready.Store(true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), id) || !strings.Contains(output.String(), "Base images") {
		t.Fatal("missing attachment/progress", output.String())
	}
	if opens.Load() != 1 || r.closed.Load() != 0 {
		t.Fatal("setup unnecessarily replaced runtime", opens.Load(), r.closed.Load())
	}
}

func TestOnlineControlAuthenticationAndStaleEndpoint(t *testing.T) {
	o := onlineTestOptions(t)
	r := &onlineFake{}
	r.ready.Store(true)
	_, c := testControl(t, o, func(serverOptions) (runtimeProvider, error) { return r, nil })
	ep, found, err := discoverControl(o)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	for _, name := range []string{"endpoint.json", "server.lock"} {
		info, err := os.Stat(filepath.Join(c.dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal(name, err)
		}
	}
	bad := ep
	bad.Token = "wrong"
	var got maintenanceSnapshot
	if err := controlCall(t.Context(), &http.Client{}, bad, http.MethodPost, "/maintenance", reqFor(t, o, "setup"), &got); err == nil {
		t.Fatal("unauthenticated maintenance accepted")
	}
	req := reqFor(t, o, "setup")
	req.Home = "/wrong"
	if err := controlCall(t.Context(), &http.Client{}, ep, http.MethodPost, "/maintenance", req, &got); err == nil {
		t.Fatal("wrong pool accepted")
	}
	req = reqFor(t, o, "setup")
	req.Flags["collector"] = "elsewhere:1"
	if _, err := c.start(req); err == nil {
		t.Fatal("transport mutation accepted")
	}
	if err := c.close(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := writeControlJSON(filepath.Join(c.dir, "endpoint.json"), ep); err != nil {
		t.Fatal(err)
	}
	if _, found, err := discoverControl(o); found || err != nil {
		t.Fatal("stale file prevented offline setup", found, err)
	}
}

func TestOnlineInterruptedOperationResumesOnServerRestart(t *testing.T) {
	o := onlineTestOptions(t)
	old := &onlineFake{}
	p, err := newOnlinePool(o, func(serverOptions) (runtimeProvider, error) { return old, nil })
	if err != nil {
		t.Fatal(err)
	}
	c, err := startMaintenanceControl(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	state, err := c.start(reqFor(t, o, "setup"))
	if err != nil {
		t.Fatal(err)
	}
	awaitOnline(t, func() bool { return old.reconciles.Load() > 0 })
	if err := c.close(time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discoverControl(o); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatal("offline controller could race pending operation", err)
	}
	ready := &onlineFake{}
	ready.ready.Store(true)
	_, resumed := testControl(t, o, func(serverOptions) (runtimeProvider, error) { return ready, nil })
	finished := awaitOperation(t, resumed)
	if finished.ID != state.ID || finished.State != "complete" {
		t.Fatal("operation not resumed", finished)
	}
}

func TestOnlineTimeoutKeepsAdmissionsPausedAndAllowsRepair(t *testing.T) {
	o := onlineTestOptions(t)
	r := &onlineFake{}
	_, c := testControl(t, o, func(serverOptions) (runtimeProvider, error) { return r, nil })
	req := reqFor(t, o, "setup")
	req.Flags["timeout"] = "20ms"
	if _, err := c.start(req); err != nil {
		t.Fatal(err)
	}
	failed := awaitOperation(t, c)
	if failed.State != "failed" || (!strings.Contains(failed.Error, "deadline") && !strings.Contains(failed.Error, "timeout")) || !r.paused.Load() {
		t.Fatal(failed, r.paused.Load())
	}
	r.ready.Store(true)
	if _, err := c.start(reqFor(t, o, "setup")); err != nil {
		t.Fatal(err)
	}
	if repaired := awaitOperation(t, c); repaired.State != "complete" || r.paused.Load() {
		t.Fatal(repaired, r.paused.Load())
	}
}

func TestImageCLIIsIndependentOfRunningServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	o := onlineTestOptions(t)
	var opens atomic.Int32
	p, _ := testControl(t, o, func(serverOptions) (runtimeProvider, error) {
		opens.Add(1)
		r := &onlineFake{}
		r.ready.Store(true)
		return r, nil
	})
	var built serverOptions
	cmd := providerCommand("setup", "", func(_ context.Context, options serverOptions) error { built = options; return nil })
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--vm-home", o.vmHome, "--bootstrap-timeout", "30m", "--progress", "linear", "--c2j-version", "v1.2.3"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if built.config.C2JVersion != "v1.2.3" || built.config.BootstrapTimeout != 30*time.Minute {
		t.Fatal("independent builder options lost", built.config)
	}
	p.mu.RLock()
	busy := p.busy
	p.mu.RUnlock()
	if busy || opens.Load() != 1 {
		t.Fatal("CLI coordinated with or replaced server runtime")
	}
}

func TestOnlineMaintenanceThroughReverseSDK(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ONLINE_TEST_KEY", "test-only-shared-key")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &faultListener{Listener: raw}
	collector, err := plugin.StartCollector(ctx, listener, plugin.CollectorOptions{AuthMode: plugin.ReverseAuthMutualKey, Transport: plugin.ReverseTransportHTTP, MutualKeys: map[string][]byte{"worker": []byte("test-only-shared-key")}})
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	defer collector.Close()
	old, next := &onlineFake{}, &onlineFake{}
	old.ready.Store(true)
	old.active.Store(true)
	next.ready.Store(true)
	var opened atomic.Int32
	home := filepath.Join(t.TempDir(), "pool")
	cmd := newCommand(func(ctx context.Context, o serverOptions) error {
		return runLegacyControlledTestServer(ctx, o, func(serverOptions) (runtimeProvider, error) {
			if opened.Add(1) == 1 {
				return old, nil
			}
			return next, nil
		})
	})
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"server", "--collector", listener.Addr().String(), "--name", "worker", "--reverse-auth", "mutual-key", "--reverse-transport", "http", "--shared-key-env", "ONLINE_TEST_KEY", "--reconnect-initial-delay", "10ms", "--reconnect-max-delay", "10ms", "--vm-home", home, "--macos-base", "macos-26-arm64", "--macos-capacity", "1", "--linux-capacity", "0", "--macos-docker-capacity", "0", "--poll-interval", "1s"})
	serverDone := make(chan error, 1)
	go func() { serverDone <- cmd.ExecuteContext(ctx) }()
	waitProvider := func(after uint64) plugin.AvailableProvider {
		t.Helper()
		for {
			snap, err := collector.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range snap.Providers {
				if p.Generation > after {
					return p
				}
			}
			if _, err := collector.WaitForChange(ctx, snap.Revision); err != nil {
				t.Fatal(err)
			}
		}
	}
	first := waitProvider(0)
	upgrade := providerCommand("upgrade", "legacy maintenance protocol test", func(ctx context.Context, o serverOptions) error {
		handled, err := requestOnlineMaintenance(ctx, o, "upgrade", map[string]string{"timeout": "10s"})
		if !handled && err == nil {
			return errors.New("legacy endpoint unavailable")
		}
		return err
	})
	upgrade.SetErr(io.Discard)
	upgrade.SetArgs([]string{"--vm-home", home, "--timeout", "10s"})
	maintenanceDone := make(chan error, 1)
	go func() { maintenanceDone <- upgrade.ExecuteContext(ctx) }()
	awaitOnline(t, func() bool { return old.draining.Load() })
	list, err := first.Provider.List(ctx, api.ListRequest{})
	if err != nil || len(list.Items) != 1 {
		t.Fatal("accepted work lost during drain", list, err)
	}
	listener.disconnect()
	second := waitProvider(first.Generation)
	if opened.Load() != 1 || old.closed.Load() != 0 {
		t.Fatal("reconnect replaced the pool during maintenance")
	}
	old.active.Store(false)
	select {
	case err := <-maintenanceDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := second.Provider.GetCapabilities(ctx); err != nil {
		t.Fatal("existing collector session lost after maintenance", err)
	}
	if opened.Load() != 2 || next.paused.Load() || next.closed.Load() != 0 {
		t.Fatal("pool not ready after upgrade")
	}
	cancel()
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop")
	}
	if next.closed.Load() != 1 {
		t.Fatal("server leaked pool")
	}
}

func TestOnlineFailedOperationKeepsAdmissionFenceAcrossRestart(t *testing.T) {
	o := onlineTestOptions(t)
	old := &onlineFake{}
	_, c := testControl(t, o, func(serverOptions) (runtimeProvider, error) { return old, nil })
	req := reqFor(t, o, "setup")
	req.Flags["timeout"] = "20ms"
	if _, err := c.start(req); err != nil {
		t.Fatal(err)
	}
	if state := awaitOperation(t, c); state.State != "failed" {
		t.Fatal(state)
	}
	if err := c.close(time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discoverControl(o); err == nil || !strings.Contains(err.Error(), "reopen admissions") {
		t.Fatal("offline repair could leave stale admission fence", err)
	}
	ready := &onlineFake{}
	ready.ready.Store(true)
	_, restarted := testControl(t, o, func(serverOptions) (runtimeProvider, error) { return ready, nil })
	if !ready.paused.Load() {
		t.Fatal("restart dropped failed-maintenance fence")
	}
	if _, err := restarted.start(reqFor(t, o, "setup")); err != nil {
		t.Fatal(err)
	}
	if state := awaitOperation(t, restarted); state.State != "complete" || ready.paused.Load() {
		t.Fatal(state)
	}
}

func runLegacyControlledTestServer(ctx context.Context, o serverOptions, open runtimeOpener) error {
	p, err := newOnlinePool(o, open)
	if err != nil {
		return err
	}
	c, err := startMaintenanceControl(ctx, p)
	if err != nil {
		return errors.Join(err, p.close())
	}
	err = runPlugin(ctx, o, p.lease)
	return errors.Join(err, c.close(o.transport.shutdown))
}
