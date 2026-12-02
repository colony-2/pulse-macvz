package macvz

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/local"
	engine "github.com/colony-2/pulse-macvz/internal/provider"
)

// PreparedSources returns only verified cold bases. Slot capacity is logical and
// does not require booting or saving a separate image for each slot.
func (r *Runtime) PreparedSources() (map[string]generations.Image, bool, error) {
	images, err := r.Images()
	if err != nil {
		return nil, false, err
	}
	byName := map[string]ImageStatus{}
	baseNames := map[string]string{}
	for _, img := range images {
		byName[img.Name] = img
		if img.Base != "" && !img.Obsolete {
			baseNames[img.Base] = img.Name
		}
	}
	result := map[string]generations.Image{}
	ready := true
	add := func(key, name, ref, os, contract string) error {
		img, ok := byName[name]
		if !ok || img.Phase != "ready" {
			ready = false
			if ok && (img.Phase == "failed" || img.Phase == "quarantine") {
				return fmt.Errorf("image preparation failed: %s (%s)", name, img.Phase)
			}
			return nil
		}
		result[key] = generations.Image{Name: img.LocalName, UID: img.UID, Reference: ref, OS: os, Contract: contract}
		return nil
	}
	for _, g := range r.p.Config.Slots {
		if g.Count == 0 {
			continue
		}
		var base config.Base
		for _, b := range r.p.Config.Bases {
			if b.Name == g.Base {
				base = b
			}
		}
		if err := add("base:"+base.Name, baseNames[base.Name], base.Image, base.OS, r.p.Config.BaseContract(base)); err != nil {
			return nil, false, err
		}
		if base.OS != "linux" && g.DockerProfile != "" {
			ep := r.p.Config.Engine(g.DockerProfile)
			if err := add("engine:"+ep.Name, config.EngineBaseImageName(r.p.Config.OwnerID, ep), ep.Image, "linux", r.p.Config.EngineContract(ep.Name)); err != nil {
				return nil, false, err
			}
		}
	}
	return result, ready, nil
}

// ValidatePreparedSources boots disposable cold clones. The optional observer
// receives bounded progress messages; it never receives credentials or scripts.
func (r *Runtime) ValidatePreparedSources(ctx context.Context, images map[string]generations.Image, observers ...func(string)) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return ErrClosed
	}
	if _, ok := r.p.Backend.(coldValidationBackend); !ok {
		return errors.New("backend cannot validate cold images")
	}
	keys := make([]string, 0, len(images))
	for key := range images {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for i, key := range keys {
		report := func(message string) {
			for _, observer := range observers {
				if observer != nil {
					observer(fmt.Sprintf("Validation %d/%d [%s]: %s", i+1, len(keys), key, message))
				}
			}
		}
		call, cancel := context.WithTimeout(ctx, 3*time.Minute)
		err := r.validatePreparedSource(call, key, images[key], report)
		cancel()
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return nil
}

type coldValidationBackend interface {
	Events(context.Context, string) ([]backend.Event, error)
	Stop(context.Context, string, string) error
}

func (r *Runtime) validatePreparedSource(ctx context.Context, key string, img generations.Image, report func(string)) (result error) {
	events := r.p.Backend.(coldValidationBackend)
	source, err := r.p.Backend.Get(ctx, img.Name)
	if err != nil {
		return err
	}
	if source.UID != img.UID {
		return errors.New("validation source identity mismatch")
	}
	spec := source.Spec
	spec.Name = img.Name + "-verify"
	spec.Image = img.Name
	var base config.Base
	for _, candidate := range r.p.Config.Bases {
		if "base:"+candidate.Name == key {
			base = candidate
		}
	}
	for _, g := range r.p.Config.Slots {
		if g.Base == base.Name && g.DockerProfile != "" {
			base.Capabilities = append(base.Capabilities, "docker")
			break
		}
	}
	spec.StartupScript = backend.Script{Content: engine.ColdValidationScript(base, strings.HasPrefix(key, "engine:"))}
	report("booting or observing disposable cold clone")
	v, err := r.p.Backend.Get(ctx, spec.Name)
	if err == nil {
		if v.Image != img.Name || v.Name != spec.Name {
			return errors.New("validation VM identity mismatch")
		}
		if v.Stopped() {
			ev, e := events.Events(ctx, v.Name)
			if e != nil {
				return e
			}
			if passed, _ := engine.ColdValidationReceipt(ev); !passed {
				report("replacing stopped validator without a successful receipt")
				if e := r.deleteValidation(ctx, v.Name); e != nil {
					return e
				}
				err = &backend.Error{Code: 404}
			}
		}
	}
	if backend.IsStatus(err, 404) {
		v, err = r.p.Backend.Create(ctx, spec)
	}
	if err != nil {
		return err
	}
	if v.Image != img.Name || v.Name != spec.Name {
		return errors.New("validation VM identity mismatch")
	}
	started := time.Now()
	var lastEvents []backend.Event
	var power string
	var delivery *local.DeliveryObservation
	diagnostic := filepath.Join(r.p.Config.Endpoint, "images", "validation", v.UID+".json")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		observed, e := r.p.Backend.Get(cleanup, v.Name)
		if e == nil && observed.UID == v.UID && !observed.Stopped() {
			result = errors.Join(result, events.Stop(cleanup, v.Name, v.UID))
		}
		detail := "passed"
		if result != nil {
			detail = result.Error()
		}
		evidence := struct {
			Image, VM, UID, Result, Power string
			Elapsed                       time.Duration
			Events                        []backend.Event
			Delivery                      *local.DeliveryObservation `json:",omitempty"`
		}{key, v.Name, v.UID, detail, power, time.Since(started), lastEvents, delivery}
		result = errors.Join(result, generations.Write(diagnostic, evidence))
		if result != nil {
			result = fmt.Errorf("%w; validation diagnostics: %s", result, diagnostic)
		}
	}()
	lastReport := time.Time{}
	stopping := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ev, err := events.Events(ctx, v.Name)
		if err != nil {
			return err
		}
		lastEvents = ev
		passed, finished := engine.ColdValidationReceipt(ev)
		observed, err := r.p.Backend.Get(ctx, v.Name)
		if err != nil {
			return err
		}
		if observed.UID != v.UID {
			return errors.New("validation VM replaced")
		}
		power = observed.PowerState
		if observer, ok := r.p.Backend.(interface {
			DeliveryObservations(context.Context) ([]local.DeliveryObservation, error)
		}); ok {
			observations, e := observer.DeliveryObservations(ctx)
			if e != nil {
				return e
			}
			for _, d := range observations {
				if d.Name == v.Name && d.UID == v.UID {
					delivery = &d
				}
			}
			if delivery != nil && delivery.Expired && !delivery.ExecutionPossible && !finished {
				return fmt.Errorf("validation script was not delivered: stage=%s cause=%s attempts=%d", delivery.Stage, delivery.Cause, delivery.Attempts)
			}
		}
		if finished && !observed.Stopped() && !stopping {
			// This clone is disposable and has finished its checks. It is never a
			// published source or accepted job. Guest shutdown is best-effort; do not
			// wait ten minutes for a guest shutdown service after a complete receipt.
			report("guest checks finished; stopping disposable validator")
			if err := events.Stop(ctx, v.Name, v.UID); err != nil {
				return err
			}
			stopping = true
			continue
		}
		if observed.Stopped() {
			if err := r.deleteValidation(ctx, v.Name); err != nil {
				return err
			}
			if !passed {
				return engine.ColdValidationFailure(ev)
			}
			report(fmt.Sprintf("passed; clone removed (elapsed %s)", time.Since(started).Round(time.Second)))
			return nil
		}
		if time.Since(lastReport) >= 15*time.Second {
			detail := "waiting for completed guest checks"
			if delivery != nil && !delivery.ExecutionPossible {
				detail = fmt.Sprintf("delivering validation script: stage=%s cause=%s attempts=%d", delivery.Stage, delivery.Cause, delivery.Attempts)
			}
			report(fmt.Sprintf("VM %s; %s (elapsed %s)", power, detail, time.Since(started).Round(time.Second)))
			lastReport = time.Now()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (r *Runtime) deleteValidation(ctx context.Context, name string) error {
	cleanup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		err := r.p.Backend.Delete(cleanup, name)
		if err == nil || backend.IsStatus(err, 404) {
			return nil
		}
		if !errors.Is(err, backend.ErrBusy) {
			return err
		}
		select {
		case <-cleanup.Done():
			return errors.Join(err, cleanup.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
