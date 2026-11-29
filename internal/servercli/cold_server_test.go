package servercli

import (
	"context"
	"errors"
	api "github.com/colony-2/pulse-provider-api"
	"github.com/colony-2/pulse-provider-api/plugin"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type recoveringFake struct {
	onlineFake
	fault atomic.Bool
}

func (f *recoveringFake) ReconcileMaintenance(context.Context) error {
	f.reconciles.Add(1)
	if f.fault.Load() {
		return errors.New("temporary observation failure")
	}
	return nil
}
func (f *recoveringFake) GetCapabilities(context.Context) (api.Capabilities, error) {
	out := api.Capabilities{BasesComplete: true, Bases: []api.BaseCapabilities{}}
	if !f.fault.Load() {
		out.Bases = append(out.Bases, api.BaseCapabilities{Name: "macos-26-arm64"})
	}
	return out, nil
}
func TestColdReverseRefreshesCapabilitiesWithoutReplacingRuntime(t *testing.T) {
	t.Setenv("COLD_TEST_KEY", "test-only-shared-key")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	collector, err := plugin.StartCollector(ctx, listener, plugin.CollectorOptions{AuthMode: plugin.ReverseAuthMutualKey, Transport: plugin.ReverseTransportHTTP, MutualKeys: map[string][]byte{"worker": []byte("test-only-shared-key")}})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	f := &recoveringFake{}
	f.active.Store(true)
	var opens atomic.Int32
	cmd := newCommand(func(ctx context.Context, o serverOptions) error {
		return runControlledServer(ctx, o, func(serverOptions) (runtimeProvider, error) { opens.Add(1); return f, nil })
	})
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"server", "--collector", listener.Addr().String(), "--name", "worker", "--reverse-auth", "mutual-key", "--reverse-transport", "http", "--shared-key-env", "COLD_TEST_KEY", "--vm-home", t.TempDir(), "--poll-interval", "1s"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	var provider plugin.AvailableProvider
	for {
		snap, err := collector.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Providers) > 0 {
			provider = snap.Providers[0]
			break
		}
		if _, err := collector.WaitForChange(ctx, snap.Revision); err != nil {
			t.Fatal(err)
		}
	}
	caps, err := provider.Provider.GetCapabilities(ctx)
	if err != nil || len(caps.Bases) != 1 {
		t.Fatal(caps, err)
	}
	f.fault.Store(true)
	before := f.reconciles.Load()
	awaitOnline(t, func() bool { return f.reconciles.Load() > before })
	caps, err = provider.Provider.GetCapabilities(ctx)
	if err != nil || !caps.BasesComplete || len(caps.Bases) != 0 {
		t.Fatal("empty authoritative catalog not propagated", caps, err)
	}
	list, err := provider.Provider.List(ctx, api.ListRequest{})
	if err != nil || len(list.Items) != 1 {
		t.Fatal("accepted listing lost", list, err)
	}
	f.fault.Store(false)
	caps, err = provider.Provider.GetCapabilities(ctx)
	if err != nil || len(caps.Bases) != 1 {
		t.Fatal(caps, err)
	}
	if opens.Load() != 1 || f.closed.Load() != 0 {
		t.Fatal("reconciliation error replaced runtime")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown hung")
	}
}
