package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/generations"
	api "github.com/colony-2/pulse-provider-api"
)

type coldFake struct {
	*dockerFake
	probeReady bool
}

func (f *coldFake) AuthorizeSource(context.Context, string, string) error { return nil }
func coldFixture(t *testing.T, linux bool) (*Provider, *coldFake) {
	p, d := dockerFixture(t, linux)
	f := &coldFake{dockerFake: d}
	p.Backend = f
	p.Config.OnDemand = true
	p.Catalog = generations.New(t.TempDir(), "server")
	p.Store.data.Slots = map[string]*SlotRecord{}
	p.Store.data.Pairs = map[string]*PairRecord{}
	p.Config.Slots[0].Count = 2
	publishCold(t, p, "a", "")
	return p, f
}
func publishCold(t *testing.T, p *Provider, id, parent string) {
	t.Helper()
	images := map[string]generations.Image{}
	for _, b := range p.Config.Bases {
		images["base:"+b.Name] = generations.Image{Name: "source-" + b.Name + "-" + id, UID: id, Reference: b.Image, OS: b.OS, Contract: p.Config.BaseContract(b)}
	}
	for _, ep := range p.Config.Docker.Profiles {
		images["engine:"+ep.Name] = generations.Image{Name: "engine-" + id, UID: id, Reference: ep.Image, OS: "linux", Contract: p.Config.EngineContract(ep.Name)}
	}
	if err := p.Catalog.Publish(t.Context(), generations.Manifest{Version: 1, ID: id, Parent: parent, Images: images}); err != nil {
		t.Fatal(err)
	}
}
func TestColdAdmissionUsesCurrentGenerationWithoutWarmSlots(t *testing.T) {
	for _, linux := range []bool{false, true} {
		t.Run(map[bool]string{false: "mac", true: "linux"}[linux], func(t *testing.T) {
			p, f := coldFixture(t, linux)
			if err := p.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.creates != 0 {
				t.Fatal("reconcile created idle capacity", f.creates)
			}
			l := launch("first")
			l.Base = p.Config.Bases[0].Name
			out, err := p.Submit(t.Context(), []api.Launch{l})
			if err != nil || out[0].Status != api.Accepted {
				t.Fatal(out, err)
			}
			first := p.Store.data.Records[l.LaunchID]
			if first.Generation != "a" {
				t.Fatal(first)
			}
			spec := f.vms[first.Name].Spec
			if !strings.HasSuffix(spec.Image, "-a") || strings.Contains(spec.StartupScript.Content, "PULSE_RESTORE") || strings.Contains(spec.StartupScript.Content, "saved['boot_id']") {
				t.Fatal("did not use cold image")
			}
			if strings.Contains(spec.StartupScript.Content, "PULSE_COLD_ENGINE") {
				t.Fatal("started Docker for plain job")
			}
			publishCold(t, p, "b", "a")
			l.LaunchID = "second"
			out, err = p.Submit(t.Context(), []api.Launch{l})
			if err != nil || out[0].Status != api.Accepted {
				t.Fatal(out, err)
			}
			second := p.Store.data.Records[l.LaunchID]
			if second.Generation != "b" || f.vms[first.Name].Image != spec.Image {
				t.Fatal("publication changed accepted job")
			}
			if f.creates != 2 {
				t.Fatal("unexpected precreation", f.creates)
			}
			if _, err := p.Catalog.Clean(t.Context(), false, func(generations.Manifest) error { t.Fatal("deleted active source"); return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestColdCapabilitiesWithdrawAndRecoverWithoutReconnect(t *testing.T) {
	p, _ := coldFixture(t, false)
	base := p.Config.Bases[0].Name
	caps, err := p.ColdCapabilities(t.Context())
	if err != nil || len(caps.Bases) == 0 {
		t.Fatal(caps, err)
	}
	for _, id := range []string{"one", "two", "three"} {
		if err := p.Catalog.Fail(t.Context(), "a", base, id, "startup failed"); err != nil {
			t.Fatal(err)
		}
	}
	caps, err = p.ColdCapabilities(t.Context())
	if err != nil || !caps.BasesComplete || len(caps.Bases) != 0 {
		t.Fatal("bad image remains advertised", caps, err)
	}
	l := launch("racing")
	l.Base = base
	out, err := p.Submit(t.Context(), []api.Launch{l})
	if err != nil || out[0].Status == api.Accepted {
		t.Fatal(out, err)
	}
	publishCold(t, p, "b", "a")
	caps, err = p.ColdCapabilities(t.Context())
	if err != nil || len(caps.Bases) == 0 {
		t.Fatal("new generation inherited quarantine", caps, err)
	}
	// Retry timing survives reconnect/reconstruction; no rapid production retries.
	r, err := p.Catalog.Recovery("a", base)
	if err != nil || time.Until(r.NextProbe) < time.Minute {
		t.Fatal(r, err)
	}
}
func TestColdDockerCreatesCompanionOnlyOnRequest(t *testing.T) {
	p, f := coldFixture(t, false)
	l := launch("docker")
	l.Base = p.Config.Bases[0].Name
	l.Capabilities = []string{"docker"}
	out, err := p.Submit(t.Context(), []api.Launch{l})
	if err != nil || out[0].Status != api.Accepted {
		t.Fatal(out, err)
	}
	if f.creates != 2 {
		t.Fatal("expected exactly primary and companion", f.creates)
	}
	r := p.Store.data.Records[l.LaunchID]
	pair := p.Store.data.Pairs[r.PairID]
	if pair.Engine.Name == "" || pair.Port == 0 || !strings.Contains(pair.Primary.StartupScript.Content, "docker_readiness") {
		t.Fatal("companion not gated")
	}
}

func TestColdMissingOutputDoesNotCondemnImage(t *testing.T) {
	p, _ := coldFixture(t, false)
	r := &Record{LaunchID: "short", UID: "uid"}
	if p.coldStartupFailed(r, nil) {
		t.Fatal("missing output is not a startup failure")
	}
	for _, text := range []string{"PULSE_HANDOFF_OK\nPULSE_WORKER_FAILED\n", "PULSE_BOOTSTRAP_EXIT status=1 stage=envelope_ingest\n"} {
		if p.coldStartupFailed(r, []backend.Event{{Payload: text}}) {
			t.Fatal(text)
		}
	}
	if !p.coldStartupFailed(r, []backend.Event{{Payload: "PULSE_BOOTSTRAP_EXIT status=1 stage=cold_identity\n"}}) {
		t.Fatal("missed explicit bootstrap failure")
	}
}

func (f *coldFake) Events(ctx context.Context, name string) ([]backend.Event, error) {
	if f.probeReady && strings.Contains(name, "-probe-") {
		return []backend.Event{{Payload: "PULSE_DOCKER_ENGINE_READY probe-engine\nPULSE_COLD_IMAGE_VALIDATED\nPULSE_VALIDATION_EXIT=0\n"}}, nil
	}
	return f.dockerFake.Events(ctx, name)
}
func TestColdDockerFaultPreservesPlainAndProbesForwarding(t *testing.T) {
	p, f := coldFixture(t, false)
	base := p.Config.Bases[0].Name
	for _, id := range []string{"a", "b", "c"} {
		if err := p.Catalog.Fail(t.Context(), "a", base+":docker", id, "bridge unavailable"); err != nil {
			t.Fatal(err)
		}
	}
	caps, err := p.ColdCapabilities(t.Context())
	if err != nil || len(caps.Bases) != 1 || slices.Contains(caps.Bases[0].Capabilities, "docker") {
		t.Fatal(caps, err)
	}
	l := launch("blocked-docker")
	l.Base = base
	l.Capabilities = []string{"docker"}
	out, err := p.Submit(t.Context(), []api.Launch{l})
	if err != nil || out[0].Status == api.Accepted {
		t.Fatal(out, err)
	}
	l.LaunchID = "plain"
	l.Capabilities = nil
	out, err = p.Submit(t.Context(), []api.Launch{l})
	if err != nil || out[0].Status != api.Accepted {
		t.Fatal(out, err)
	}
	recovery, _ := p.Catalog.Recovery("a", base+":docker")
	recovery.NextProbe = time.Now().Add(-time.Second)
	if err := p.Catalog.SaveRecovery(t.Context(), recovery); err != nil {
		t.Fatal(err)
	}
	m, _ := p.Catalog.Current()
	f.probeReady = true
	for range 4 {
		if err := p.recoverDockerSources(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	recovery, _ = p.Catalog.Recovery("a", base+":docker")
	if recovery.Failures != 0 || recovery.ProbeName != "" {
		t.Fatal(recovery)
	}
	caps, err = p.ColdCapabilities(t.Context())
	if err != nil || !slices.Contains(caps.Bases[0].Capabilities, "docker") {
		t.Fatal(caps, err)
	}
}

func TestColdHostFaultsWithdrawOnlyAffectedOSAndRecover(t *testing.T) {
	p, f := coldFixture(t, false)
	linux := p.Config.Bases[0]
	linux.Name = "linux-other"
	linux.OS = "linux"
	p.Config.Bases = append(p.Config.Bases, linux)
	g := p.Config.Slots[0]
	g.Name = "linux"
	g.Base = linux.Name
	g.DockerProfile = ""
	p.Config.Slots = append(p.Config.Slots, g)
	publishCold(t, p, "host-test", "a")
	key, reason := hostFault(syscall.EPERM, "", "darwin")
	for _, id := range []string{"one", "two", "three"} {
		if err := p.Catalog.Fail(t.Context(), "host-test", key, id, reason); err != nil {
			t.Fatal(err)
		}
	}
	caps, err := p.ColdCapabilities(t.Context())
	if err != nil || len(caps.Bases) != 1 || caps.Bases[0].Name != linux.Name {
		t.Fatal(caps, err)
	}
	l := launch("stale-discovery")
	l.Base = p.Config.Bases[0].Name
	out, err := p.Submit(t.Context(), []api.Launch{l})
	if err != nil || out[0].Status == api.Accepted || !strings.Contains(out[0].Reason, "host unavailable") {
		t.Fatal(out, err)
	}
	r, _ := p.Catalog.Recovery("host-test", key)
	r.NextProbe = time.Now().Add(-time.Second)
	if err := p.Catalog.SaveRecovery(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if err := p.recoverColdSources(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, _ = p.Catalog.Recovery("host-test", key)
	if r.ProbeName == "" {
		t.Fatal("no host probe", r)
	}
	// Real readiness is required, not simply expiration of the cooldown.
	caps, _ = p.ColdCapabilities(t.Context())
	if len(caps.Bases) != 1 {
		t.Fatal("host reopened before probe", caps)
	}
	f.probeReady = true
	if err := f.Stop(t.Context(), r.ProbeName, r.ProbeUID); err != nil {
		t.Fatal(err)
	}
	if err := p.recoverColdSources(t.Context()); err != nil {
		t.Fatal(err)
	}
	caps, err = p.ColdCapabilities(t.Context())
	if err != nil || len(caps.Bases) != 2 {
		t.Fatal(caps, err)
	}
	for _, msg := range []string{"package install failed", "SSH timeout", "worker exited 1"} {
		if key, _ := hostFault(errors.New(msg), "", "darwin"); key != "" {
			t.Fatal("unproven host failure", msg)
		}
	}
	if key, _ := hostFault(syscall.ENOSPC, "", "darwin"); key != "@host:all" {
		t.Fatal(key)
	}
}

func TestColdRecoverySharesOneProbeBudget(t *testing.T) {
	p, _ := coldFixture(t, false)
	for _, key := range []string{p.Config.Bases[0].Name, p.Config.Bases[0].Name + ":docker"} {
		r := generations.Recovery{Generation: "a", Base: key, Failures: 3, NextProbe: time.Now().Add(-time.Second)}
		if err := p.Catalog.SaveRecovery(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := p.recoverColdSources(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	all, err := p.Catalog.Recoveries()
	if err != nil {
		t.Fatal(err)
	}
	active := 0
	for _, r := range all {
		if r.ProbeName != "" {
			active++
		}
	}
	if active != 1 {
		t.Fatal("parallel recovery storm", active)
	}
}
