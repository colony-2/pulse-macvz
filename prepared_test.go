package macvz

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/local"
	engine "github.com/colony-2/pulse-macvz/internal/provider"
)

type validationFake struct {
	engine.Backend
	clone            *backend.VM
	output           string
	stopped, deleted bool
	creates          int
	nextOutput       string
	delivery         []local.DeliveryObservation
}

func (f *validationFake) Get(_ context.Context, name string) (backend.VM, error) {
	if name == "source" {
		return backend.VM{UID: "source-uid", Spec: backend.Spec{Name: name, OS: "darwin"}}, nil
	}
	if f.clone == nil || f.deleted {
		return backend.VM{}, &backend.Error{Code: 404}
	}
	v := *f.clone
	v.PowerState = "running"
	running := "true"
	if f.stopped {
		v.PowerState = "stopped"
		running = "false"
	}
	v.Conditions = []backend.Condition{{Type: "running", State: running}}
	return v, nil
}
func (f *validationFake) Create(_ context.Context, s backend.Spec) (backend.VM, error) {
	f.creates++
	f.stopped, f.deleted = false, false
	if f.nextOutput != "" {
		f.output = f.nextOutput
	}
	v := backend.VM{UID: "validator-uid", Spec: s}
	f.clone = &v
	return v, nil
}
func (f *validationFake) DeliveryObservations(context.Context) ([]local.DeliveryObservation, error) {
	return f.delivery, nil
}
func (f *validationFake) Events(context.Context, string) ([]backend.Event, error) {
	return []backend.Event{{Payload: f.output}}, nil
}

func TestColdValidationRetriesStoppedIncompleteClone(t *testing.T) {
	for _, completed := range []bool{false, true} {
		f := &validationFake{clone: &backend.VM{UID: "validator-uid", Spec: backend.Spec{Name: "source-verify", Image: "source"}}, stopped: true, nextOutput: "PULSE_COLD_IMAGE_VALIDATED\nPULSE_VALIDATION_EXIT=0\n"}
		if completed {
			f.output = f.nextOutput
		}
		r := &Runtime{p: &engine.Provider{Backend: f, Config: config.Settings{Endpoint: t.TempDir()}}}
		if err := r.ValidatePreparedSources(t.Context(), map[string]generations.Image{"base:mac": {Name: "source", UID: "source-uid"}}); err != nil {
			t.Fatal(err)
		}
		want := 1
		if completed {
			want = 0
		}
		if f.creates != want || !f.deleted {
			t.Fatalf("completed=%v creates=%d deleted=%v", completed, f.creates, f.deleted)
		}
	}
}

func TestColdValidationReportsExpiredDelivery(t *testing.T) {
	f := &validationFake{delivery: []local.DeliveryObservation{{Name: "source-verify", UID: "validator-uid", DeliveryStatus: local.DeliveryStatus{Stage: "expired_before_exec", Cause: "ECONNREFUSED", Attempts: 9, Expired: true}}}}
	home := t.TempDir()
	r := &Runtime{p: &engine.Provider{Backend: f, Config: config.Settings{Endpoint: home}}}
	err := r.ValidatePreparedSources(t.Context(), map[string]generations.Image{"base:mac": {Name: "source", UID: "source-uid"}})
	if err == nil || !strings.Contains(err.Error(), "cause=ECONNREFUSED attempts=9") || !f.stopped {
		t.Fatal(err, f.stopped)
	}
	data, e := os.ReadFile(filepath.Join(home, "images/validation/validator-uid.json"))
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(data), "expired_before_exec") {
		t.Fatal("missing delivery diagnostics", string(data))
	}
}
func (f *validationFake) Stop(_ context.Context, name, uid string) error {
	if name != "source-verify" || uid != "validator-uid" {
		return errors.New("stopped wrong VM")
	}
	f.stopped = true
	return nil
}
func (f *validationFake) Delete(_ context.Context, name string) error {
	if name != "source-verify" || !f.stopped {
		return errors.New("unsafe delete")
	}
	f.deleted = true
	return nil
}

func TestColdValidationStopsCompletedDisposableClone(t *testing.T) {
	for _, tt := range []struct {
		name, output    string
		pass, completed bool
	}{
		{"success", "PULSE_COLD_IMAGE_VALIDATED\nPULSE_VALIDATION_EXIT=0\n", true, true},
		{"failed after checks", "PULSE_COLD_IMAGE_VALIDATED\nPULSE_VALIDATION_EXIT=1\n", false, true},
		{"incomplete", "PULSE_COLD_IMAGE_VALIDATED\n", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &validationFake{output: tt.output}
			home := t.TempDir()
			r := &Runtime{p: &engine.Provider{Backend: f, Config: config.Settings{Endpoint: home}}}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			var progress []string
			err := r.ValidatePreparedSources(ctx, map[string]generations.Image{"base:mac": {Name: "source", UID: "source-uid"}}, func(s string) { progress = append(progress, s) })
			if (err == nil) != tt.pass {
				t.Fatal(err)
			}
			if !f.stopped || f.deleted != tt.completed {
				t.Fatal("disposable cleanup", f.stopped, f.deleted)
			}
			if _, err := os.Stat(filepath.Join(home, "images/validation/validator-uid.json")); err != nil {
				t.Fatal("missing evidence", err)
			}
			if len(progress) == 0 || !strings.Contains(progress[0], "base:mac") {
				t.Fatal(progress)
			}
		})
	}
}
