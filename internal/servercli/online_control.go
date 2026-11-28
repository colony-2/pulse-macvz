package servercli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/colony-2/pulse-macvz/internal/config"
	"golang.org/x/sys/unix"
)

// Only loopback is bound. A per-process random bearer token is published in a
// same-user, mode-0600 rendezvous file; no collector credential is used here.
// The separate control lock survives controller replacement during upgrade.
type controlEndpoint struct {
	Version        int
	Address, Token string
}
type maintenanceRequest struct {
	ID, Kind, Owner, Home string
	Flags                 map[string]string
}
type maintenanceRow struct{ Section, Name, Phase, Detail string }
type maintenanceSnapshot struct {
	ID, Kind, State, Error string
	Started, Updated       time.Time
	Messages               []string
	Rows                   []maintenanceRow
	Elapsed                time.Duration
	Revision               uint64
}
type maintenanceRecord struct {
	Version  int
	Request  maintenanceRequest
	Flags    map[string]string
	Snapshot maintenanceSnapshot
}
type maintenanceControl struct {
	mu        sync.Mutex
	pool      *onlinePool
	ctx       context.Context
	cancel    context.CancelFunc
	dir       string
	lock      *os.File
	listener  net.Listener
	server    *http.Server
	endpoint  controlEndpoint
	current   *maintenanceRecord
	history   map[string]maintenanceSnapshot
	done      chan struct{}
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
}

func controlDirectory(o serverOptions) string {
	scope := (config.Settings{Config: o.config, Kind: "vz", Endpoint: o.vmHome}).Scope()
	return filepath.Join(o.vmHome, ".control", scope)
}
func privateControlDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || !ok || stat.Uid != uint32(os.Getuid()) {
		return errors.New("control directory must be private and owned by this user")
	}
	return nil
}
func controlLock(dir string) (*os.File, error) {
	if err := privateControlDirectory(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "server.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || !ok || owner.Uid != uint32(os.Getuid()) {
		f.Close()
		return nil, errors.New("invalid control lock ownership or permissions")
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
func writeControlJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".control-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func readControlJSON(path string, v any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 1<<20 || !ok || owner.Uid != uint32(os.Getuid()) {
		return errors.New("control file must be bounded, private, regular and owned by this user")
	}
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if err = dec.Decode(v); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid control file")
	}
	return nil
}
func randomControlID() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func startMaintenanceControl(parent context.Context, p *onlinePool) (*maintenanceControl, error) {
	dir := controlDirectory(p.options)
	if err := privateControlDirectory(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	lock, err := controlLock(dir)
	if err != nil {
		return nil, fmt.Errorf("another server owns this pool's control endpoint, or its lock is unavailable: %w", err)
	}
	c := &maintenanceControl{pool: p, dir: dir, lock: lock, history: map[string]maintenanceSnapshot{}, closeDone: make(chan struct{})}
	c.ctx, c.cancel = context.WithCancel(parent)
	fail := func(err error) (*maintenanceControl, error) {
		c.cancel()
		if c.listener != nil {
			c.listener.Close()
		}
		lock.Close()
		return nil, err
	}
	token, err := randomControlID()
	if err != nil {
		return fail(err)
	}
	c.listener, err = net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fail(err)
	}
	c.endpoint = controlEndpoint{Version: 1, Address: c.listener.Addr().String(), Token: token}
	var saved maintenanceRecord
	err = readControlJSON(filepath.Join(dir, "operation.json"), &saved)
	if err != nil && !os.IsNotExist(err) {
		return fail(err)
	}
	if err == nil {
		if saved.Version != 1 || (saved.Request.Kind != "setup" && saved.Request.Kind != "upgrade") || saved.Request.Home != p.options.vmHome || saved.Request.Owner != p.options.owner || saved.Snapshot.ID != saved.Request.ID {
			return fail(errors.New("invalid saved maintenance operation"))
		}
		c.current = &saved
		switch saved.Snapshot.State {
		case "running", "interrupted", "complete", "failed":
		default:
			return fail(errors.New("invalid saved maintenance state"))
		}
		if saved.Snapshot.State == "failed" {
			if err = p.runtime.PauseAdmissions(c.ctx, true); err != nil {
				return fail(err)
			}
		}
	}
	c.server = &http.Server{Handler: http.HandlerFunc(c.serve), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	if err = writeControlJSON(filepath.Join(dir, "endpoint.json"), c.endpoint); err != nil {
		return fail(err)
	}
	if c.current != nil && (c.current.Snapshot.State == "running" || c.current.Snapshot.State == "interrupted") {
		if err = c.pool.begin(c.ctx); err != nil {
			os.Remove(filepath.Join(dir, "endpoint.json"))
			return fail(err)
		}
		c.current.Snapshot.State = "running"
		c.done = make(chan struct{})
		go c.execute(c.current, c.done)
	}
	go c.server.Serve(c.listener)
	return c, nil
}
func (c *maintenanceControl) close(timeout time.Duration) error {
	c.closeOnce.Do(func() {
		c.cancel()
		_ = c.server.Close()
		c.mu.Lock()
		done := c.done
		c.mu.Unlock()
		go func() {
			if done != nil {
				<-done
			}
			err := c.pool.close()
			_ = os.Remove(filepath.Join(c.dir, "endpoint.json"))
			c.closeErr = errors.Join(err, c.lock.Close())
			close(c.closeDone)
		}()
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.closeDone:
		return c.closeErr
	case <-timer.C:
		return errors.New("maintenance is still stopping; persisted operation will resume on server restart")
	}
}
func (c *maintenanceControl) saveLocked() error {
	return writeControlJSON(filepath.Join(c.dir, "operation.json"), c.current)
}
func (c *maintenanceControl) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+c.endpoint.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/maintenance":
		var req maintenanceRequest
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid maintenance request", 400)
			return
		}
		snapshot, err := c.start(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(snapshot)
	case r.Method == http.MethodGet && r.URL.Path == "/maintenance":
		c.mu.Lock()
		defer c.mu.Unlock()
		id := r.URL.Query().Get("id")
		if c.current != nil && c.current.Snapshot.ID == id {
			_ = json.NewEncoder(w).Encode(c.current.Snapshot)
			return
		}
		if old, ok := c.history[id]; ok {
			_ = json.NewEncoder(w).Encode(old)
			return
		}
		http.Error(w, "maintenance operation not found", 404)
	default:
		http.Error(w, "not found", 404)
	}
}

func onlinePoolFlag(name string) bool {
	switch name {
	case "macos-base", "macos-capacity", "linux-capacity", "macos-docker-capacity", "total-capacity", "c2j-version", "poll-interval", "bootstrap-timeout", "docker-worker-address", "docker-port-min", "docker-port-max", "log-directory", "log-segment-mib", "log-backups", "log-compress", "log-max-bytes", "log-max-age", "timeout":
		return true
	}
	return false
}
func onlineOptions(base serverOptions, kind string, flags map[string]string) (serverOptions, error) {
	cmd, o := providerCommandOptions(kind, "", nil)
	for name, value := range flags {
		if len(value) > 4096 {
			return serverOptions{}, errors.New("maintenance option is too long")
		}
		if err := cmd.Flags().Set(name, value); err != nil {
			return serverOptions{}, fmt.Errorf("invalid maintenance option --%s", name)
		}
	}
	o.capacity.totalSet = cmd.Flags().Changed("total-capacity")
	o.configPath, o.version, o.log = base.configPath, base.version, base.log
	// Pool identity and the runner belong to the server, never to a caller.
	o.owner, o.backend, o.vmHome, o.stateDir, o.runner = base.owner, base.backend, base.vmHome, base.stateDir, base.runner
	if err := o.resolvePool(); err != nil {
		return serverOptions{}, err
	}
	if o.managementTimeout <= 0 {
		return serverOptions{}, errors.New("--timeout must be positive")
	}
	o.flags = configurationFlags(cmd)
	return *o, nil
}
func (c *maintenanceControl) start(req maintenanceRequest) (maintenanceSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return maintenanceSnapshot{}, err
	}
	c.pool.mu.RLock()
	base := c.pool.options
	c.pool.mu.RUnlock()
	if req.Owner != base.owner || req.Home != base.vmHome || (req.Kind != "setup" && req.Kind != "upgrade") || len(req.ID) != 48 {
		return maintenanceSnapshot{}, errors.New("maintenance request does not match this server pool")
	}
	if _, err := hex.DecodeString(req.ID); err != nil {
		return maintenanceSnapshot{}, errors.New("invalid operation ID")
	}
	if len(req.Flags) > 40 {
		return maintenanceSnapshot{}, errors.New("too many maintenance options")
	}
	for key := range req.Flags {
		if !onlinePoolFlag(key) {
			return maintenanceSnapshot{}, fmt.Errorf("--%s requires a server restart", key)
		}
	}
	if c.current != nil && c.current.Snapshot.State == "running" {
		if req.Kind != c.current.Request.Kind || !maps.Equal(req.Flags, c.current.Request.Flags) {
			return maintenanceSnapshot{}, errors.New("different maintenance is already running; repeat its setup/upgrade command to attach")
		}
		return c.current.Snapshot, nil
	}
	if c.current != nil && req.ID == c.current.Request.ID {
		return c.current.Snapshot, nil
	}
	flags := maps.Clone(base.flags)
	if flags == nil {
		flags = map[string]string{}
	}
	maps.Copy(flags, req.Flags)
	if _, err := onlineOptions(base, req.Kind, flags); err != nil {
		return maintenanceSnapshot{}, err
	}
	now := time.Now().UTC()
	old := c.current
	c.current = &maintenanceRecord{Version: 1, Request: req, Flags: flags, Snapshot: maintenanceSnapshot{ID: req.ID, Kind: req.Kind, State: "running", Started: now, Updated: now}}
	if err := c.saveLocked(); err != nil {
		c.current = old
		return maintenanceSnapshot{}, err
	}
	if err := c.pool.begin(c.ctx); err != nil {
		c.current.Snapshot.State = "failed"
		c.current.Snapshot.Error = err.Error()
		_ = c.saveLocked()
		return maintenanceSnapshot{}, err
	}
	if old != nil {
		if len(c.history) >= 16 {
			clear(c.history)
		}
		c.history[old.Snapshot.ID] = old.Snapshot
	}
	c.done = make(chan struct{})
	go c.execute(c.current, c.done)
	return c.current.Snapshot, nil
}

func (c *maintenanceControl) execute(record *maintenanceRecord, done chan struct{}) {
	defer close(done)
	c.pool.mu.RLock()
	base := c.pool.options
	c.pool.mu.RUnlock()
	o, err := onlineOptions(base, record.Request.Kind, record.Flags)
	if err == nil {
		o.managementTimeout -= time.Since(record.Snapshot.Started)
		o.log = &maintenanceOutput{control: c}
		o.progressMode = "linear"
		o.progressCallback = func(rows []progressRow, d time.Duration) {
			c.mu.Lock()
			defer c.mu.Unlock()
			s := &record.Snapshot
			s.Rows = make([]maintenanceRow, len(rows))
			for i, row := range rows {
				s.Rows[i] = maintenanceRow{row.section, row.name, row.phase, row.detail}
			}
			s.Elapsed = d
			s.Updated = time.Now().UTC()
			s.Revision++
		}
		err = manageOwned(c.ctx, o, record.Request.Kind == "upgrade", c.pool.replace, false)
		if err == nil {
			err = saveConfigurationFlags(o.configPath, o.flags, o.log)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	record.Snapshot.State = "complete"
	if err != nil {
		record.Snapshot.State = "failed"
		record.Snapshot.Error = err.Error()
	}
	if c.ctx.Err() != nil {
		record.Snapshot.State = "interrupted"
	}
	record.Snapshot.Updated = time.Now().UTC()
	record.Snapshot.Revision++
	if saveErr := c.saveLocked(); saveErr != nil {
		err = errors.Join(err, saveErr)
		record.Snapshot.State = "failed"
		record.Snapshot.Error = err.Error()
	}
	// Durable completion precedes reopening admissions. Keep the operation lock
	// until the admission fence has changed, so another request cannot overlap.
	if finishErr := c.pool.finish(context.Background(), err == nil && record.Snapshot.State == "complete"); finishErr != nil {
		record.Snapshot.State = "failed"
		record.Snapshot.Error = errors.Join(err, finishErr).Error()
		_ = c.saveLocked()
	}
}

type maintenanceOutput struct{ control *maintenanceControl }

func (w *maintenanceOutput) Write(data []byte) (int, error) {
	c := w.control
	c.mu.Lock()
	defer c.mu.Unlock()
	text := strings.TrimSpace(string(data))
	if len(text) > 4096 {
		text = text[len(text)-4096:]
	}
	if text != "" {
		s := &c.current.Snapshot
		s.Messages = append(s.Messages, text)
		if len(s.Messages) > 32 {
			s.Messages = s.Messages[len(s.Messages)-32:]
		}
		s.Updated = time.Now().UTC()
		s.Revision++
	}
	return len(data), nil
}
