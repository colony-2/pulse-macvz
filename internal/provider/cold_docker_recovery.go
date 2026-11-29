package provider

import (
	"context"
	"errors"
	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"strings"
	"time"
)

// Docker faults withdraw only Docker eligibility. A no-lease engine probe must
// verify daemon readiness and (for macOS) actual host forwarding before recovery.
func (p *Provider) recoverDockerSources(ctx context.Context, m generations.Manifest) error {
	for _, base := range p.Config.Bases {
		key := base.Name + ":docker"
		r, err := p.Catalog.Recovery(m.ID, key)
		if err != nil {
			return err
		}
		if r.Failures < 3 {
			continue
		}
		profile := ""
		for _, g := range p.Config.Slots {
			if g.Base == base.Name && g.Count > 0 && g.DockerProfile != "" {
				profile = g.DockerProfile
				break
			}
		}
		if profile == "" {
			continue
		}
		ep := p.Config.Engine(profile)
		img, ok := m.Images["base:"+base.Name]
		if base.OS != "linux" {
			img, ok = m.Images["engine:"+profile]
		}
		if !ok {
			continue
		}
		spec := p.sourceSpec(engineBase(ep), ep.CPU, ep.MemoryMiB)
		if r.ProbeName == "" {
			if reason, e := p.coldHostBlocked(m, base.OS); e != nil {
				return e
			} else if reason != "" {
				continue
			}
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
			available, e := p.canStartVMs(ctx, spec)
			if e != nil {
				return e
			}
			if !available {
				continue
			}
			if e := p.authorizeImage(ctx, img); e != nil {
				return p.Catalog.Fail(ctx, m.ID, key, "", "Docker probe source unavailable")
			}
			var host, client []byte
			if base.OS != "linux" {
				used := map[int]bool{}
				for _, pair := range p.Store.data.Pairs {
					if pair.Phase != "gone" {
						used[pair.Port] = true
					}
				}
				all, e := p.Catalog.Recoveries()
				if e != nil {
					return e
				}
				for _, other := range all {
					if other.ProbeName != "" {
						used[other.ProbePort] = true
					}
				}
				for port := p.Config.DockerEndpoint.PortMin; port <= p.Config.DockerEndpoint.PortMax; port++ {
					if !used[port] {
						r.ProbePort = port
						break
					}
				}
				if r.ProbePort == 0 {
					continue
				}
				host, _, err = keyPair()
				if err != nil {
					return err
				}
				_, client, err = keyPair()
				if err != nil {
					return err
				}
			}
			script, e := p.engineStartup(ep, host, client)
			if e != nil {
				return e
			}
			r.ProbeName = "pulse-" + p.Config.Scope()[:12] + "-probe-" + newID()
			r.ProbeStarted = time.Now().UTC()
			r.ProbePassed = false
			spec.Name = r.ProbeName
			spec.Image = img.Name
			spec.StartupScript.Content = script
			if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
				return err
			}
			v, e := p.Backend.Create(ctx, spec)
			if e != nil {
				return e
			}
			r.ProbeUID = v.UID
			return p.Catalog.SaveRecovery(ctx, r)
		}
		v, e := p.Backend.Get(ctx, r.ProbeName)
		if backend.IsStatus(e, 404) {
			r.ProbeName = ""
			r.ProbeUID = ""
			r.ProbePort = 0
			r.ProbePassed = false
			r.NextProbe = time.Now().Add(5 * time.Minute)
			return p.Catalog.SaveRecovery(ctx, r)
		}
		if e != nil {
			return e
		}
		if v.Image != img.Name || r.ProbeUID != "" && v.UID != r.ProbeUID {
			return errors.New("Docker recovery probe identity mismatch")
		}
		if r.ProbeUID == "" {
			r.ProbeUID = v.UID
			if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
				return err
			}
		}
		expired := time.Since(r.ProbeStarted) > 3*time.Minute
		if !v.Stopped() && !r.ProbePassed && !expired {
			events, e := p.Backend.(templateBackend).Events(ctx, v.Name)
			if e != nil {
				return e
			}
			ready := false
			for _, event := range events {
				for _, line := range strings.Split(event.Payload, "\n") {
					ready = ready || strings.HasPrefix(line, "PULSE_DOCKER_ENGINE_READY ")
				}
			}
			if !ready {
				continue
			}
			if r.ProbePort != 0 {
				ready, e = p.Backend.(dockerBackend).Endpoint(ctx, v.Name, v.UID, r.ProbePort)
				if e != nil {
					return e
				}
				if !ready {
					continue
				}
			}
			r.ProbePassed = true
			if err := p.Catalog.SaveRecovery(ctx, r); err != nil {
				return err
			}
		}
		if !v.Stopped() && !r.ProbePassed && !expired {
			continue
		}
		if r.ProbePort != 0 {
			if remover, ok := p.Backend.(interface {
				RemoveEndpoint(context.Context, string, string) error
			}); ok {
				if err := remover.RemoveEndpoint(ctx, v.Name, v.UID); err != nil {
					return err
				}
			}
		}
		if !v.Stopped() {
			return p.Backend.(dockerBackend).Stop(ctx, v.Name, v.UID)
		}
		if err := p.deleteObserved(ctx, v.Name); err != nil {
			return err
		}
		if r.ProbePassed {
			r = generations.Recovery{Generation: m.ID, Base: key}
		} else {
			r.Failures++
			r.ProbeName = ""
			r.ProbeUID = ""
			r.ProbePort = 0
			r.NextProbe = time.Now().Add(5 * time.Minute)
			r.Reason = "Docker recovery probe failed"
		}
		return p.Catalog.SaveRecovery(ctx, r)
	}
	return nil
}
