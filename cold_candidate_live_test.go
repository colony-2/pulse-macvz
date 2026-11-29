//go:build darwin && arm64

package macvz

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/local"
	engine "github.com/colony-2/pulse-macvz/internal/provider"
	"golang.org/x/sys/unix"
)

// Seeds an isolated canary from a read-only APFS clone of an existing stopped
// prepared base, then exercises new cold validation/publication across owners.
func TestLiveColdCandidate(t *testing.T) {
	source, home, runner, baseName := os.Getenv("PULSE_COLD_SOURCE"), os.Getenv("PULSE_COLD_TEST_HOME"), os.Getenv("PULSE_VZ_RUNNER"), os.Getenv("PULSE_COLD_BASE")
	if source == "" || home == "" || runner == "" || baseName == "" {
		t.Skip("set isolated cold candidate paths and base name")
	}
	var base Base
	for _, b := range append(DefaultBases(), DefaultLinuxBase()) {
		if b.Name == baseName {
			base = b
		}
	}
	if base.Name == "" {
		t.Fatal("unknown base")
	}
	cfg := Config{OwnerID: "cold-qualification", Bases: []Base{base}, Slots: []SlotGroup{{Name: "test", Base: baseName, Count: 1}}, PollInterval: time.Second}
	if base.OS == "linux" {
		cfg.Docker = &DockerConfig{Profiles: []DockerEngineProfile{DefaultDockerEngine()}}
		cfg.Slots[0].DockerProfile = "standard"
	}
	cfg, err := ResolveConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	base = cfg.Bases[0]
	catalog := generations.New(home, cfg.OwnerID)
	if _, err := catalog.Current(); !os.IsNotExist(err) {
		t.Fatal("requires an unpublished isolated home", err)
	}
	disk, err := os.Open(filepath.Join(source, "disk.img"))
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := unix.Flock(int(disk.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(source, "state.vzvmsave")); !os.IsNotExist(err) {
		t.Fatal("source must be cold")
	}
	dir := filepath.Join(home, "vms", "seed")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"config.json", "disk.img", "nvram.bin", "pulse.c2j.json"} {
		if err := unix.Clonefile(filepath.Join(source, file), filepath.Join(dir, file), 0); err != nil {
			t.Fatal(err)
		}
	}
	builderCfg := cfg
	builderCfg.OwnerID = "cold-candidate-builder"
	r, err := NewVZImageBuilder(builderCfg, VZConfig{Home: home, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b := r.p.Backend.(*local.Client)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	spec := backend.Spec{Name: "seed", OS: base.OS, Arch: "arm64", CPU: 4, Memory: 8192, Username: base.SSHUsername, Password: string(base.SSHPassword)}
	if _, err := b.AdoptSource(ctx, spec, nil); err != nil {
		t.Fatal(err)
	}
	spec.Name = "candidate"
	spec.Image = "seed"
	spec.StartupScript.Content = engine.ColdValidationScript(base, false)
	if base.OS == "linux" {
		spec.StartupScript.Content = strings.Replace(spec.StartupScript.Content, "echo PULSE_COLD_IMAGE_VALIDATED", "sudo -n truncate -s 0 /etc/machine-id\necho PULSE_COLD_IMAGE_VALIDATED", 1)
	}
	start := time.Now()
	v, err := b.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = b.Stop(cleanup, v.Name, v.UID)
	}()
	validated := false
	for ctx.Err() == nil {
		events, err := b.Events(ctx, v.Name)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if strings.Contains(e.Payload, "PULSE_COLD_IMAGE_VALIDATED\n") {
				validated = true
			}
		}
		current, err := b.Get(ctx, v.Name)
		if err != nil {
			t.Fatal(err)
		}
		if current.Stopped() {
			if !validated {
				t.Fatalf("validation failed: %v", events)
			}
			break
		}
		time.Sleep(time.Second)
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if err := b.RetainSource(ctx, v.Name, v.UID); err != nil {
		t.Fatal(err)
	}
	// The production validator performs another independent cold clone and removes it.
	image := generations.Image{Name: v.Name, UID: v.UID, OS: base.OS, Reference: base.Image, Contract: cfg.BaseContract(base)}
	if err := r.ValidatePreparedSources(ctx, map[string]generations.Image{"base:" + baseName: image}); err != nil {
		t.Fatal(err)
	}
	m := generations.Manifest{Version: 1, ID: generations.ID(), Created: time.Now().UTC(), Images: map[string]generations.Image{"base:" + baseName: image}}
	if err := catalog.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// Source remains owned by builder; consumer only receives read/clone access.
	consumer, err := NewVZ(cfg, VZConfig{Home: home, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	caps, err := consumer.GetCapabilities(ctx)
	if err != nil || len(caps.Bases) != 1 {
		t.Fatal(caps, err)
	}
	raw, _ := json.Marshal(caps)
	t.Logf("published generation=%s base=%s two cold validations=%s capabilities=%s", m.ID, baseName, time.Since(start), raw)
}
