package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/generations"
	api "github.com/colony-2/pulse-provider-api"
)

func (p *Provider) ColdCapabilities(ctx context.Context) (api.Capabilities, error) {
	out := api.Capabilities{BasesComplete: true, Bases: []api.BaseCapabilities{}}
	if err := p.Store.mu.LockContext(ctx); err != nil {
		return out, err
	}
	defer p.Store.mu.Unlock()
	m, err := p.Catalog.Current()
	// A missing/invalid current manifest cannot safely advertise any new work.
	if err != nil {
		return out, nil
	}
	for _, base := range p.Config.Bases {
		enabled := false
		for _, g := range p.Config.Slots {
			enabled = enabled || g.Base == base.Name && g.Count > 0
		}
		if !enabled {
			continue
		}
		if reason, e := p.coldHostBlocked(m, base.OS); e != nil || reason != "" {
			continue
		}
		img, ok := m.Images["base:"+base.Name]
		if !ok || img.Reference != base.Image || img.Contract != p.Config.BaseContract(base) {
			continue
		}
		r, err := p.Catalog.Recovery(m.ID, base.Name)
		if err != nil || r.Failures >= 3 {
			continue
		}
		if err := p.authorizeImage(ctx, img); err != nil {
			if err := p.Catalog.Fail(ctx, m.ID, base.Name, "", "published source unavailable"); err != nil {
				return out, err
			}
			continue
		}
		caps := append([]string{}, p.Config.BaseCapabilities(base.Name)...)
		d, e := p.Catalog.Recovery(m.ID, base.Name+":docker")
		if e != nil || d.Failures >= 3 {
			caps = slices.DeleteFunc(caps, func(c string) bool { return c == "docker" })
		}
		if base.OS != "linux" {
			for _, g := range p.Config.Slots {
				if g.Base != base.Name || g.DockerProfile == "" {
					continue
				}
				ep := p.Config.Engine(g.DockerProfile)
				engine, ok := m.Images["engine:"+ep.Name]
				if !ok || engine.Contract != p.Config.EngineContract(ep.Name) || p.authorizeImage(ctx, engine) != nil {
					caps = slices.DeleteFunc(caps, func(c string) bool { return c == "docker" })
				}
			}
		}
		out.Bases = append(out.Bases, api.BaseCapabilities{Name: base.Name, Capabilities: caps})
	}
	return out, nil
}

func (p *Provider) recoverColdSources(ctx context.Context) error {
	m, err := p.Catalog.Current()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	recoveries, err := p.Catalog.Recoveries()
	if err != nil {
		return err
	}
	for _, r := range recoveries {
		if r.Generation == m.ID || r.ProbeName == "" {
			continue
		}
		v, e := p.Backend.Get(ctx, r.ProbeName)
		if e != nil && !backend.IsStatus(e, 404) {
			return e
		}
		if e == nil {
			old, e := p.Catalog.Generation(r.Generation)
			if e != nil {
				return e
			}
			var img generations.Image
			ok := false
			for _, candidate := range old.Images {
				if candidate.Name == v.Image {
					img = candidate
					ok = true
					break
				}
			}

			if !ok || v.Image != img.Name || r.ProbeUID != "" && v.UID != r.ProbeUID {
				return errors.New("obsolete recovery probe identity mismatch")
			}
			if remover, ok := p.Backend.(interface {
				RemoveEndpoint(context.Context, string, string) error
			}); ok && r.ProbePort != 0 {
				if err := remover.RemoveEndpoint(ctx, v.Name, v.UID); err != nil {
					return err
				}
			}
			if !v.Stopped() {
				if err := p.Backend.(dockerBackend).Stop(ctx, v.Name, v.UID); err != nil {
					return err
				}
				continue
			}
			if err := p.deleteObserved(ctx, v.Name); err != nil {
				return err
			}
		}
		r.ProbeName = ""
		r.ProbeUID = ""
		if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
			return err
		}
	}
	type probeTask struct {
		base config.Base
		key  string
	}
	var tasks []probeTask
	for _, base := range p.Config.Bases {
		tasks = append(tasks, probeTask{base, base.Name})
	}
	for _, key := range []string{"@host:all", "@host:darwin", "@host:linux"} {
		for _, base := range p.Config.Bases {
			_, present := m.Images["base:"+base.Name]
			if present && (key == "@host:all" || key == "@host:"+base.OS) {
				tasks = append(tasks, probeTask{base, key})
				break
			}
		}
	}
	for _, task := range tasks {
		base, key := task.base, task.key

		r, err := p.Catalog.Recovery(m.ID, key)
		if err != nil {
			return err
		}
		if r.Failures < 3 {
			continue
		}
		img, ok := m.Images["base:"+base.Name]
		if !ok {
			continue
		}
		if r.ProbeName == "" {
			busy, e := p.recoveryProbeBusy()
			if e != nil {
				return e
			}
			if busy {
				continue
			}
			if time.Now().Before(r.NextProbe) {
				continue
			}
			spec := p.sourceSpec(base, 4, 8192)
			available, err := p.canStartVMs(ctx, spec)
			if err != nil {
				return err
			}
			if !available {
				continue
			}
			if err := p.authorizeImage(ctx, img); err != nil {
				if err := p.Catalog.Fail(ctx, m.ID, key, "", "published source remains unavailable"); err != nil {
					return err
				}
				continue
			}
			r.ProbeName = "pulse-" + p.Config.Scope()[:12] + "-probe-" + newID()
			r.ProbeStarted = time.Now().UTC()
			spec.Name = r.ProbeName
			spec.Image = img.Name
			spec.StartupScript.Content = ColdValidationScript(base, false)
			if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
				return err
			}
			v, err := p.Backend.Create(ctx, spec)
			if err == nil {
				r.ProbeUID = v.UID
				return p.Catalog.SaveRecovery(ctx, r)
			}
			return fmt.Errorf("recovery probe dispatch: %w", err)
		}
		v, err := p.Backend.Get(ctx, r.ProbeName)
		if backend.IsStatus(err, 404) {
			r.ProbeName = ""
			r.ProbeUID = ""
			r.NextProbe = time.Now().Add(5 * time.Minute)
			return p.Catalog.SaveRecovery(ctx, r)
		}
		if err != nil {
			return err
		}
		if v.Image != img.Name || r.ProbeUID != "" && v.UID != r.ProbeUID {
			return errors.New("recovery probe identity mismatch")
		}
		if r.ProbeUID == "" {
			r.ProbeUID = v.UID
			if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
				return err
			}
		}
		events, err := p.Backend.(templateBackend).Events(ctx, v.Name)
		if err != nil {
			return err
		}
		passed, finished := ColdValidationReceipt(events)
		if !v.Stopped() {
			if finished || time.Since(r.ProbeStarted) > 3*time.Minute {
				return p.Backend.(dockerBackend).Stop(ctx, v.Name, v.UID)
			}
			continue
		}
		if err := p.deleteObserved(ctx, v.Name); err != nil {
			return err
		}
		r.ProbeName = ""
		r.ProbeUID = ""
		r.NextProbe = time.Now().Add(5 * time.Minute)
		if passed {
			r = generations.Recovery{Generation: m.ID, Base: key}
		} else {
			r.Failures++
			r.Reason = "cold recovery probe failed; retry after cooldown"
		}
		if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
			return err
		}
	}
	return p.recoverDockerSources(ctx, m)
}
