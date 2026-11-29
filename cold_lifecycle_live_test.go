//go:build darwin && arm64

package macvz

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/local"
	api "github.com/colony-2/pulse-provider-api"
)

// Consumes a separately prepared, isolated generation. Never point this at a
// production owner. The synthetic lease is sent only to this host's fixture,
// which never grants work. c2j/helper, Docker and KVM are the real guest programs.
func TestLiveColdLifecycle(t *testing.T) {
	home, runner := os.Getenv("PULSE_COLD_TEST_HOME"), os.Getenv("PULSE_VZ_RUNNER")
	if home == "" || runner == "" {
		t.Skip("set PULSE_COLD_TEST_HOME and PULSE_VZ_RUNNER after isolated setup --owner cold-qualification")
	}
	const owner = "cold-qualification"
	catalog := generations.New(home, owner)
	manifest, err := catalog.Current()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "192.168.64.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	fixture := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	fixture.Listener = listener
	fixture.Start()
	defer fixture.Close()
	defer close(done)
	cfg := Config{OwnerID: owner, PollInterval: time.Second}
	cfg, err = ResolveConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range cfg.Bases {
		img, ok := manifest.Images["base:"+base.Name]
		if !ok {
			continue
		}
		if img.Contract != cfg.BaseContract(base) {
			for i := range cfg.Slots {
				if cfg.Slots[i].Base == base.Name {
					cfg.Slots[i].DockerProfile = ""
				}
			}
		}
	}

	options := VZConfig{Home: home, Runner: runner, DockerEndpoint: DockerEndpoint{Address: "192.168.64.1", PortMin: 48000, PortMax: 48009}}
	r, err := NewVZ(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	caps, err := r.GetCapabilities(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(caps.Bases) == 0 {
		t.Fatal("no published base advertised")
	}
	previousMachine := ""
	for _, base := range caps.Bases {
		for _, docker := range []bool{false, true} {
			if docker && !slices.Contains(base.Capabilities, "docker") {
				continue
			}
			t.Run(fmt.Sprintf("%s/docker=%t", base.Name, docker), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
				defer cancel()
				id := generations.ID()
				launch := api.Launch{LaunchID: id, Allocation: api.Allocation{Base: base.Name}, Job: api.JobRef{JobDB: fixture.URL + "/cold-validation", InstanceID: "cold-validation", TenantID: "cold-validation", JobID: "startup-test"}, Lease: api.Lease(`{"version":2,"tenantId":"cold-validation","jobId":"startup-test","leaseId":"fixture","leaseToken":"fixture"}`)}
				if docker {
					launch.Capabilities = append(launch.Capabilities, "docker")
				}
				if slices.Contains(base.Capabilities, "kvm") {
					launch.Capabilities = append(launch.Capabilities, "kvm")
				}
				started := time.Now()
				out, _, err := r.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{})
				if err != nil || len(out) != 1 || out[0].Status != api.Accepted {
					t.Fatal(out, err)
				}
				// List is the public identity source; native inspection uses that same UID.
				page, err := r.List(ctx, api.ListRequest{LaunchID: id})
				if err != nil {
					t.Fatal(err)
				}
				_ = page
				pairs, err := r.DockerAllocations()
				if err != nil {
					t.Fatal(err)
				}
				var job DockerStatus
				for _, p := range pairs {
					if p.LaunchID == id {
						job = p
					}
				}
				if job.Primary == "" {
					t.Fatal("missing cold allocation")
				}
				b := r.p.Backend.(*local.Client)
				defer func() {
					cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
					defer stop()
					_ = b.Stop(cleanup, job.Primary, job.PrimaryUID)
					if job.Engine != "" {
						_ = b.Stop(cleanup, job.Engine, job.EngineUID)
					}
					for cleanup.Err() == nil {
						_ = r.ReconcileMaintenance(cleanup)
						_, e := b.Get(cleanup, job.Primary)
						if backend.IsStatus(e, 404) {
							break
						}
						time.Sleep(time.Second)
					}
				}()
				for {
					if err := r.ReconcileMaintenance(ctx); err != nil {
						t.Log("reconcile:", err)
					}
					obs, e := b.ProbeHealth(ctx, job.Primary, job.PrimaryUID, "cold-validation", "startup-test")
					if e == nil && obs.Snapshot != nil {
						break
					}
					v, e := b.Get(ctx, job.Primary)
					if e != nil || v.Stopped() {
						ev, _ := b.Events(ctx, job.Primary)
						t.Fatalf("stopped before health: %v %v events=%v", v.Status, e, ev)
					}
					if ctx.Err() != nil {
						t.Fatal(ctx.Err(), obs, e)
					}
					time.Sleep(time.Second)
				}
				t.Logf("generation=%s VM=%s uid=%s cold clone to c2j health=%s", manifest.ID, job.Primary, job.PrimaryUID, time.Since(started))
				command := "id pulseworker\n/opt/pulse-tart/bin/c2j version\n"
				if strings.HasPrefix(base.Name, "ubuntu") {
					command += "cat /etc/machine-id\ncat /proc/sys/kernel/random/boot_id\ncat /proc/cmdline\n"
					if docker {
						command += "sudo -n -u pulseworker /opt/pulse-tart/bin/docker info --format '{{.ID}} {{.ServerVersion}}'\n"
					} else {
						command += "test ! -S /var/run/docker.sock\n"
					}
					if slices.Contains(base.Capabilities, "kvm") {
						command += "sudo -n -u pulseworker /opt/pulse-tart/bin/python3 -c 'import os,fcntl;k=os.open(\"/dev/kvm\",os.O_RDWR);assert fcntl.ioctl(k,0xAE00,0)==12;v=fcntl.ioctl(k,0xAE01,0);os.close(v);os.close(k);print(\"KVM_CREATE_VM_PASS\")'\n"
					}
					machine, e := b.Exec(ctx, job.Primary, job.PrimaryUID, []byte("cat /etc/machine-id\n"))
					if e != nil {
						t.Fatal(e)
					}
					if strings.TrimSpace(string(machine)) == previousMachine {
						t.Fatal("reused Linux machine identity")
					}
					previousMachine = strings.TrimSpace(string(machine))
				}
				evidence, e := b.Exec(ctx, job.Primary, job.PrimaryUID, []byte(command))
				if e != nil {
					t.Fatal(e, string(evidence))
				}
				t.Log(string(evidence))
				// Close/reopen must adopt the same accepted worker, not dispatch another.
				if err := r.Close(); err != nil {
					t.Fatal(err)
				}
				r, err = NewVZ(cfg, options)
				if err != nil {
					t.Fatal(err)
				}
				b = r.p.Backend.(*local.Client)
				if err := r.ReconcileMaintenance(ctx); err != nil {
					t.Fatal(err)
				}
				v, e := b.Get(ctx, job.Primary)
				if e != nil || v.UID != job.PrimaryUID || v.Stopped() {
					t.Fatal("restart lost accepted worker", e)
				}
				again, _, e := r.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{})
				if e != nil || again[0].Status != api.Accepted {
					t.Fatal("duplicate launch changed assignment", again, e)
				}
			})
		}
	}
}
