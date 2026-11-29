package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/launchhistory"
	"github.com/colony-2/pulse-macvz/internal/workerhealth"
	api "github.com/colony-2/pulse-provider-api"
)

func (p *Provider) recoverAdmissionSources(ctx context.Context) error {
	if p.Config.OnDemand {
		return nil
	}
	return p.recoverPublishedSources(ctx)
}

func (p *Provider) authorizeImage(ctx context.Context, img generations.Image) error {
	b, ok := p.Backend.(interface {
		AuthorizeSource(context.Context, string, string) error
	})
	if !ok {
		return errors.New("backend cannot authorize published source")
	}
	return b.AuthorizeSource(ctx, img.Name, img.UID)
}

func (p *Provider) submitCold(ctx context.Context, l api.Launch, hash string) api.Submission {
	fail := func(status api.Status, err error) api.Submission {
		if err != nil {
			p.observeError("cold admission", err)
		}
		out := p.submission(l.LaunchID, status)
		if err != nil {
			out.Reason = err.Error()
		}
		return out
	}
	if why := unsupportedSemantics(l); why != "" {
		return fail(api.Unsupported, errors.New(why))
	}
	wantsDocker := slices.Contains(l.Capabilities, "docker")
	manifest, err := p.Catalog.Select(ctx, l.LaunchID)
	if err != nil {
		return fail(api.Unavailable, err)
	}
	dispatched := false
	defer func() {
		if !dispatched {
			_ = p.Catalog.Release(context.Background(), l.LaunchID)
		}
	}()
	var group config.SlotGroup
	slot := ""
	compatible := false
	var unavailable error
	for _, g := range p.Config.Slots {
		base := p.base(g.Base)
		if g.DockerProfile != "" {
			base.Capabilities = append(slices.Clone(base.Capabilities), "docker")
		}
		if !baseMatches(base, l) || g.CPU*1000 < l.CPUMillis || g.MemoryMiB*(1<<20) < l.MemoryBytes {
			continue
		}
		compatible = true
		if reason, e := p.coldHostBlocked(manifest, base.OS); e != nil || reason != "" {
			unavailable = fmt.Errorf("host unavailable for %s: %s", base.OS, reason)
			continue
		}
		img, present := manifest.Images["base:"+base.Name]
		recovery, e := p.Catalog.Recovery(manifest.ID, base.Name)
		if wantsDocker {
			d, e := p.Catalog.Recovery(manifest.ID, base.Name+":docker")
			if e != nil || d.Failures >= 3 {
				unavailable = fmt.Errorf("Docker for %s quarantined: %s; next probe %s", base.Name, d.Reason, d.NextProbe.Format(time.RFC3339))
				continue
			}
		}
		if e != nil || !present || img.Contract != p.Config.BaseContract(p.base(base.Name)) || recovery.Failures >= 3 {
			unavailable = fmt.Errorf("base %s unavailable: missing/incompatible image or quarantine (%s)", base.Name, recovery.Reason)
			continue
		}
		if wantsDocker && base.OS != "linux" {
			ep := p.Config.Engine(g.DockerProfile)
			img, ok := manifest.Images["engine:"+ep.Name]
			if !ok || img.Contract != p.Config.EngineContract(ep.Name) {
				continue
			}
		}
		for i := 1; i <= g.Count; i++ {
			id := fmt.Sprintf("%s-%04d", g.Name, i)
			if !p.slotBusy(id) {
				group = g
				slot = id
				break
			}
		}
		if slot != "" {
			break
		}
	}
	if !compatible {
		return fail(api.Unsupported, nil)
	}
	if slot == "" {
		return fail(api.NoCapacity, unavailable)
	}
	base := p.base(group.Base)
	spec := p.sourceSpec(base, group.CPU, group.MemoryMiB)
	spec.Name = "pulse-" + p.Config.Scope()[:12] + "-" + newID() + "-primary"
	available, err := p.canReserveJobs(ctx, spec)
	if err != nil {
		return fail(api.Unavailable, err)
	}
	if !available {
		return fail(api.NoCapacity, nil)
	}
	img, ok := manifest.Images["base:"+base.Name]
	if !ok || img.Reference != base.Image || img.Contract != p.Config.BaseContract(base) {
		return fail(api.Unavailable, errors.New("current generation does not contain compatible base; run setup"))
	}
	recovery, err := p.Catalog.Recovery(manifest.ID, base.Name)
	if err != nil {
		return fail(api.Unavailable, err)
	}
	if recovery.Failures >= 3 {
		return fail(api.NoCapacity, fmt.Errorf("base %s quarantined: %s; next recovery probe %s", base.Name, recovery.Reason, recovery.NextProbe.Format(time.RFC3339)))
	}
	if err := p.authorizeImage(ctx, img); err != nil {
		_ = p.Catalog.Fail(ctx, manifest.ID, base.Name, l.LaunchID, "published source unavailable")
		return fail(api.Unavailable, err)
	}
	spec.Image = img.Name
	pair := &PairRecord{Cold: true, Generation: manifest.ID, ID: newID(), SlotID: slot, Base: base.Name, Profile: group.DockerProfile, ConfigHash: p.dockerHash(group), Phase: "reserved", Created: time.Now().UTC(), Primary: spec, LaunchID: l.LaunchID, DockerRequested: wantsDocker}
	prefix := ""
	if base.OS == "linux" || wantsDocker {
		if wantsDocker && base.OS != "linux" {
			ep := p.Config.Engine(group.DockerProfile)
			engine, ok := manifest.Images["engine:"+ep.Name]
			if !ok || engine.Reference != ep.Image || engine.Contract != p.Config.EngineContract(ep.Name) {
				return fail(api.Unavailable, errors.New("current generation lacks Docker companion"))
			}
			if err := p.authorizeImage(ctx, engine); err != nil {
				return fail(api.Unavailable, err)
			}
			used := map[int]bool{}
			recoveries, e := p.Catalog.Recoveries()
			if e != nil {
				return fail(api.Unavailable, e)
			}
			for _, r := range recoveries {
				if r.ProbeName != "" {
					used[r.ProbePort] = true
				}
			}
			for _, other := range p.Store.data.Pairs {
				if other.Phase != "gone" {
					used[other.Port] = true
				}
			}
			for port := p.Config.DockerEndpoint.PortMin; port <= p.Config.DockerEndpoint.PortMax; port++ {
				if !used[port] {
					pair.Port = port
					break
				}
			}
			if pair.Port == 0 {
				return fail(api.NoCapacity, errors.New("Docker bridge ports occupied"))
			}
			client, clientPub, err := keyPair()
			if err != nil {
				return fail(api.Unavailable, err)
			}
			host, hostPub, err := keyPair()
			if err != nil {
				return fail(api.Unavailable, err)
			}
			pair.Engine = p.sourceSpec(engineBase(ep), ep.CPU, ep.MemoryMiB)
			pair.Engine.Image = engine.Name
			pair.Engine.Name = "pulse-" + p.Config.Scope()[:12] + "-" + pair.ID + "-engine"
			pair.Engine.StartupScript.Content, err = p.engineStartup(ep, host, clientPub)
			if err != nil {
				return fail(api.Unavailable, err)
			}
			conf, _ := json.Marshal(map[string]string{"Address": net.JoinHostPort(p.Config.DockerEndpoint.Address, strconv.Itoa(pair.Port)), "User": "pulseengine", "KeyFile": "/var/lib/pulse-docker/client-key", "HostKeyFile": "/var/lib/pulse-docker/host-key.pub", "Socket": "/var/lib/pulse-docker/docker.sock"})
			prefix = "sudo -n install -d -m 700 /var/lib/pulse-docker\n" + fileScript("/var/lib/pulse-docker/client-key", client, false) + fileScript("/var/lib/pulse-docker/host-key.pub", hostPub, false) + fileScript("/var/lib/pulse-docker/relay.json", conf, false)
		} else if wantsDocker {
			engineScript, err := p.engineScript(p.Config.Engine(group.DockerProfile), nil, nil, true)
			if err != nil {
				return fail(api.Unavailable, err)
			}
			// Run engine setup in a child shell: engineScript uses exec for login-shell safety.
			prefix = "/bin/bash <<'PULSE_COLD_ENGINE'\n" + engineScript + "PULSE_COLD_ENGINE\n"
		}
		configuration, err := p.primaryConfiguration(pair)
		if err != nil {
			return fail(api.Unavailable, err)
		}
		prefix += configuration
	}
	if wantsDocker {
		base.Capabilities = append(slices.Clone(base.Capabilities), "docker")
		prefix += "pulse_stage=docker_readiness\necho PULSE_BOOTSTRAP_STAGE_docker_readiness\nfor ((i=0;i<120;i++)); do\n if sudo -n -u pulseworker /opt/pulse-tart/bin/docker info >/dev/null 2>&1; then break; fi\n sleep 1\ndone\nsudo -n -u pulseworker /opt/pulse-tart/bin/docker info >/dev/null\n"
	}
	proc := p.workerProcess(l, base, spec.CPU, spec.Memory)
	proc.Env["PULSE_IMAGE_GENERATION"] = manifest.ID
	if wantsDocker {
		proc.Env["DOCKER_HOST"] = "unix:///var/run/docker.sock"
		proc.Env["TESTCONTAINERS_HOST_OVERRIDE"] = "127.0.0.1"
		proc.Env["TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE"] = "/var/run/docker.sock"
	}
	payload, _ := json.Marshal(envelope{1, l.LaunchID, proc})
	script := startup(payload)
	guard := "pulse_shutdown=1\npulse_stage=cold_identity\necho PULSE_BOOTSTRAP_STAGE_cold_identity\n"
	if base.OS != "linux" {
		guard += fmt.Sprintf("test \"$(/usr/bin/sw_vers -productVersion)\" = %s\ntest \"$(/usr/sbin/sysctl -n hw.ncpu)\" = %d\n", shell(base.OSVersion), spec.CPU)
	}
	guard += "sudo -n test ! -e /var/db/pulse-macvz/intent\nsudo -n test ! -e /var/db/pulse-tart/intent\n"
	if slices.Contains(base.Capabilities, "nix") {
		prefix += coldNixReadiness()
	}
	script = strings.Replace(script, "umask 077", "umask 077\n"+guard+prefix, 1)
	if base.OS == "linux" {
		script = strings.ReplaceAll(script, "/usr/bin/base64 -D", "/usr/bin/base64 -d")
		script = "exec /bin/bash <<'PULSE_COLD_START'\n" + script + "PULSE_COLD_START\n"
	}
	pair.Primary.StartupScript.Content = script
	pair.Primary.StartupScript.Env = map[string]string{"PULSE_LAUNCH_ID": l.LaunchID, "PULSE_JOBDB_INSTANCE_ID": l.Job.InstanceID, "PULSE_TENANT_ID": l.Job.TenantID, "PULSE_JOB_ID": l.Job.JobID, "PULSE_IMAGE_GENERATION": manifest.ID}
	pair.PrimaryHash = p.Store.hash(normalized(pair.Primary))
	pair.EngineHash = p.Store.hash(normalized(pair.Engine))
	// Allow bounded cold boot + Nix readiness, and the optional Docker gate.
	startupGrace := int64(120)
	if wantsDocker {
		startupGrace = 240
	}
	r := &Record{Generation: manifest.ID, Health: &workerhealth.State{Status: "pending", StartupGraceSeconds: startupGrace}, LaunchID: l.LaunchID, Fingerprint: hash, NativeHash: pair.PrimaryHash, Name: pair.Primary.Name, Job: l.Job, Created: pair.Created, Outcome: api.Unknown, Phase: "dispatch", SlotID: slot, PairID: pair.ID, Base: base.Name}
	p.Store.data.Pairs[pair.ID] = pair
	p.Store.data.Records[l.LaunchID] = r
	if err := p.Store.save(); err != nil {
		return fail(api.Unknown, err)
	}
	dispatched = true
	if err := p.dispatchCold(ctx, pair); err != nil {
		return fail(api.Unknown, err)
	}
	return p.submission(l.LaunchID, r.Outcome)
}

func (p *Provider) dispatchCold(ctx context.Context, pair *PairRecord) error {
	manifest, err := p.Catalog.Generation(pair.Generation)
	if err != nil {
		return err
	}
	for _, spec := range []struct {
		name       string
		dispatched bool
	}{{pair.Primary.Image, pair.PrimaryDispatched}, {pair.Engine.Image, pair.EngineDispatched}} {
		if spec.name == "" || spec.dispatched {
			continue
		}
		found := false
		for _, img := range manifest.Images {
			if img.Name == spec.name {
				found = true
				if err := p.authorizeImage(ctx, img); err != nil {
					return err
				}
				break
			}
		}
		if !found {
			return errors.New("pinned generation does not contain pending launch source")
		}
	}
	for _, primary := range []bool{false, true} {
		spec, done := pair.Engine, pair.EngineDispatched
		if primary {
			spec, done = pair.Primary, pair.PrimaryDispatched
		}
		if spec.Name == "" || done {
			continue
		}
		if primary {
			pair.PrimaryDispatched = true
		} else {
			pair.EngineDispatched = true
		}
		if err := p.Store.save(); err != nil {
			return err
		}
		v, err := p.Backend.Create(ctx, spec)
		if key, reason := hostFault(err, "", spec.OS); err != nil && key != "" && !pair.FailureRecorded {
			// Record the actual member OS (a macOS job may have a Linux companion).
			if e := p.Catalog.Fail(ctx, pair.Generation, key, pair.LaunchID, reason); e != nil {
				return errors.Join(err, e)
			}
			pair.FailureRecorded = true
		}
		if err == nil && p.pairMatches(pair, v, primary) {
			if primary {
				pair.PrimaryUID = v.UID
				r := p.Store.data.Records[pair.LaunchID]
				r.UID = v.UID
				r.Outcome = api.Accepted
				r.Phase = "active"
				pair.Phase = "running"
			} else {
				pair.EngineUID = v.UID
			}
		}
		if saveErr := p.Store.save(); saveErr != nil {
			return saveErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) reconcileCold(ctx context.Context) error {
	var failures []error
	for _, pair := range p.Store.data.Pairs {
		if !pair.Cold {
			continue
		}
		if pair.Phase == "gone" {
			if err := p.Catalog.Release(ctx, pair.LaunchID); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if pair.Phase == "quarantine" {
			continue
		}
		if pair.Phase != "reclaiming" {
			for _, primary := range []bool{false, true} {
				if !primary && pair.Engine.Name == "" {
					continue
				}
				v, exists, err := p.pairVM(ctx, pair, primary)
				if err != nil {
					failures = append(failures, err)
					continue
				}
				dispatched := pair.EngineDispatched
				if primary {
					dispatched = pair.PrimaryDispatched
				}
				if dispatched && (!exists || v.Stopped() && v.PowerState != "suspended") {
					if !primary && exists {
						pair.StartupFailure = "Docker companion stopped"
					}
					pair.Phase = "reclaiming"
					break
				}
				if primary && exists {
					r := p.Store.data.Records[pair.LaunchID]
					r.UID = v.UID
					r.Outcome = api.Accepted
					r.Phase = "active"
					pair.Phase = "running"
				}
				if !primary && exists && !v.Stopped() {
					if b, ok := p.Backend.(dockerBackend); ok {
						if _, err := b.Endpoint(ctx, pair.Engine.Name, pair.EngineUID, pair.Port); err != nil {
							failures = append(failures, err)
						}
					}
				}
			}
			if pair.Phase != "reclaiming" && !pair.PrimaryDispatched {
				// A recorded dispatch is never replayed. Only an undispatched member can start.
				if err := p.dispatchCold(ctx, pair); err != nil {
					failures = append(failures, err)
				}
			}
		}
		if pair.Phase == "reclaiming" {
			if !pair.FailureRecorded {
				r := p.Store.data.Records[pair.LaunchID]
				if r != nil && (r.Health == nil || r.Health.LastSuccess == nil) {
					events, err := p.Backend.(templateBackend).Events(ctx, pair.Primary.Name)
					if err == nil && (p.coldStartupFailed(r, events) || pair.StartupFailure != "" && !eventHas(events, "PULSE_HANDOFF_OK")) {
						if err := p.coldFailure(ctx, pair, "VM stopped before worker handoff; see launch startup log", nil); err != nil {
							failures = append(failures, err)
							continue
						}
					}
				}
				pair.FailureRecorded = true
				if err := p.Store.save(); err != nil {
					return err
				}
			}
			if err := p.reclaimPair(ctx, pair); err != nil {
				failures = append(failures, err)
			}
			if pair.Phase == "gone" {
				if err := p.Catalog.Release(ctx, pair.LaunchID); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}
	if err := p.Store.save(); err != nil {
		return err
	}
	// Retire old unassigned warm allocations; preserve already accepted legacy work.
	if err := p.reconcilePairs(ctx); err != nil {
		failures = append(failures, err)
	}
	if err := p.recoverColdSources(ctx); err != nil {
		failures = append(failures, err)
	}
	live := map[string]bool{}
	for _, r := range p.Store.data.Records {
		if r.Phase != "done" {
			live[r.LaunchID] = true
		}
	}
	if len(failures) == 0 {
		if err := p.Catalog.ReleaseOrphans(ctx, live); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Missing output is uncertainty, not evidence that a base is broken. In
// particular a short successful job must not count as an image startup failure.
func (p *Provider) coldStartupFailed(r *Record, events []backend.Event) bool {
	if eventHas(events, "PULSE_HANDOFF_OK") || r.Health != nil && r.Health.LastSuccess != nil {
		return false
	}
	for _, e := range events {
		for _, line := range strings.Split(e.Payload+"\n"+e.Message, "\n") {
			var code int
			var stage string
			if n, _ := fmt.Sscanf(strings.TrimSpace(line), "PULSE_BOOTSTRAP_EXIT status=%d stage=%s", &code, &stage); n == 2 && code != 0 && stage != "worker_completion" && stage != "envelope_ingest" {
				return true
			}
		}
	}
	if h, err := launchhistory.Read(launchhistory.Root(p.Config), r.LaunchID); err == nil && h.VMUID == r.UID && h.Runtime != nil && h.Runtime.RunnerExit != nil && *h.Runtime.RunnerExit != 0 {
		return true
	}
	return r.Health != nil && r.Health.ReapRequestedAt != nil && r.Health.LastSuccess == nil
}
