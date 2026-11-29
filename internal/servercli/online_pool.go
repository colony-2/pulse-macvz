package servercli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	macvz "github.com/colony-2/pulse-macvz"
	"github.com/colony-2/pulse-macvz/internal/launchlogs"
	api "github.com/colony-2/pulse-provider-api"
)

type onlineRuntime interface {
	runtimeProvider
	managedRuntime
	recoverableUpgrade
	api.ProviderWithLaunchLogs
	PauseAdmissions(context.Context, bool) error
	ReconcileMaintenance(context.Context) error
	RepairPreparations(context.Context) (bool, error)
	PreparationProgress() (macvz.PreparationProgress, error)
}

// The process owns the pool, independently of collector sessions. The proxy
// remains registered while maintenance swaps its underlying runtime. Its lock
// fences in-flight RPCs before closing an old runtime; accepted VMs survive.
type onlinePool struct {
	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.RWMutex
	runtime     onlineRuntime
	options     serverOptions
	open        runtimeOpener
	busy        bool
	closeErr    error
	needsReload bool
}

func newOnlinePool(o serverOptions, open runtimeOpener) (*onlinePool, error) {
	p := &onlinePool{options: o, open: open}
	r, err := open(o)
	if err != nil {
		return nil, err
	}
	p.runtime, _ = r.(onlineRuntime)
	if p.runtime == nil {
		_ = r.Close()
		return nil, errors.New("runtime does not support online maintenance")
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	go p.reconcile(ctx)
	return p, nil
}

func (p *onlinePool) reconcile(ctx context.Context) {
	defer close(p.done)
	p.mu.RLock()
	delay := p.options.poll
	p.mu.RUnlock()
	if delay <= 0 {
		delay = time.Second
	}
	for ctx.Err() == nil {
		p.mu.RLock()
		var err error
		if !p.busy && p.runtime != nil {
			err = p.runtime.ReconcileMaintenance(ctx)
		}
		poll, log := p.options.poll, p.options.log
		p.mu.RUnlock()
		if err != nil {
			if log != nil && ctx.Err() == nil {
				fmt.Fprintf(log, "Local reconciliation deferred: %s; retry in %s\n", statusText(err.Error()), delay)
			}
			delay = min(max(delay*2, time.Second), 5*time.Minute)
		} else {
			delay = poll
			if delay <= 0 {
				delay = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (p *onlinePool) lease(serverOptions) (runtimeProvider, error) { return &poolSession{pool: p}, nil }
func (p *onlinePool) close() error {
	if p.cancel != nil {
		p.cancel()
		<-p.done
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runtime != nil {
		p.closeErr = p.runtime.Close()
		if p.closeErr == nil {
			p.runtime = nil
		}
	}
	return p.closeErr
}
func (p *onlinePool) begin(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return errors.New("maintenance is already running")
	}
	if p.closeErr != nil {
		return fmt.Errorf("previous runtime cleanup failed: %w", p.closeErr)
	}
	if p.runtime != nil {
		if err := p.runtime.PauseAdmissions(ctx, true); err != nil {
			return err
		}
	}
	p.busy = true
	return nil
}
func (p *onlinePool) finish(ctx context.Context, success bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer func() { p.busy = false }()
	// Failed/timed-out maintenance leaves admissions fenced until a successful
	// setup/upgrade. Listing, logs and normal reconciliation remain available.
	if success && p.runtime != nil {
		return p.runtime.PauseAdmissions(ctx, false)
	}
	return nil
}

func (p *onlinePool) replace(o serverOptions) (managedRuntime, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.busy {
		return nil, errors.New("runtime replacement requires maintenance ownership")
	}
	if p.closeErr != nil {
		return nil, p.closeErr
	}
	if p.runtime != nil && !p.needsReload && reflect.DeepEqual(o.config, p.options.config) && o.runner == p.options.runner && o.endpoint == p.options.endpoint {
		p.options = o
		return &borrowedRuntime{onlineRuntime: p.runtime, pool: p}, nil
	}
	if p.runtime != nil {
		if p.closeErr = p.runtime.Close(); p.closeErr != nil {
			return nil, p.closeErr
		}
		p.runtime = nil
	}
	r, err := p.open(o)
	if err != nil {
		return nil, err
	}
	next, ok := r.(onlineRuntime)
	if !ok {
		_ = r.Close()
		return nil, errors.New("runtime does not support online maintenance")
	}
	if err = next.PauseAdmissions(context.Background(), true); err != nil {
		_ = next.Close()
		return nil, err
	}
	p.runtime, p.options = next, o
	p.needsReload = false
	return &borrowedRuntime{onlineRuntime: next, pool: p}, nil
}

type borrowedRuntime struct {
	onlineRuntime
	pool *onlinePool
}

func (b *borrowedRuntime) Drain(ctx context.Context) error {
	p := b.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	p.needsReload = true
	return b.onlineRuntime.Drain(ctx)
}
func (b *borrowedRuntime) Close() error {
	p := b.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runtime != b.onlineRuntime {
		return errors.New("maintenance runtime identity changed")
	}
	p.closeErr = b.onlineRuntime.Close()
	if p.closeErr == nil {
		p.runtime = nil
	}
	return p.closeErr
}

// Closing a collector session releases only its own reconciliation loop. The
// server's pool and an independently running maintenance operation remain alive.
type poolSession struct{ pool *onlinePool }

func (*poolSession) Close() error { return nil }
func (s *poolSession) Check(ctx context.Context) error {
	p := s.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.busy {
		return nil
	}
	if p.runtime == nil {
		return errors.New("pool runtime unavailable; run setup")
	}
	return p.runtime.Check(ctx)
}
func (s *poolSession) Run(ctx context.Context) error {
	if s.pool.cancel != nil {
		<-ctx.Done()
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := s.pool
		p.mu.RLock()
		period := p.options.poll
		var err error
		if !p.busy {
			if p.runtime == nil {
				err = errors.New("pool runtime unavailable; run setup")
			} else {
				err = p.runtime.ReconcileMaintenance(ctx)
			}
		}
		p.mu.RUnlock()
		if err != nil {
			return err
		}
		if period <= 0 {
			period = time.Second
		}
		timer := time.NewTimer(period)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func (s *poolSession) GetCapabilities(ctx context.Context) (api.Capabilities, error) {
	p := s.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.runtime == nil {
		return api.Capabilities{}, errors.New("maintenance is replacing the pool runtime")
	}
	return p.runtime.GetCapabilities(ctx)
}
func (s *poolSession) Submit(ctx context.Context, launches []api.Launch, options api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	p := s.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.runtime == nil {
		m := launchlogs.New(nil)
		m.Close()
		return nil, m.Subscribe(launches, options), errors.New("maintenance is replacing the pool runtime; no submission dispatched")
	}
	return p.runtime.Submit(ctx, launches, options)
}
func (s *poolSession) List(ctx context.Context, q api.ListRequest) (api.ListResponse, error) {
	p := s.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.runtime == nil {
		return api.ListResponse{}, errors.New("maintenance is replacing the pool runtime")
	}
	return p.runtime.List(ctx, q)
}
func (s *poolSession) GetLaunchLog(ctx context.Context, q api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	p := s.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.runtime == nil {
		return api.LaunchLogResponse{}, errors.New("maintenance is replacing the pool runtime")
	}
	return p.runtime.GetLaunchLog(ctx, q)
}
