//go:build darwin && arm64

package macvz

import (
	"context"
	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/local"
	engine "github.com/colony-2/pulse-macvz/internal/provider"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Adds a validated Docker companion to an isolated macOS canary. No production
// source is changed: input disks are read-locked and cloned before use.
func TestLiveColdAddCompanion(t *testing.T) {
	home, source, runner := os.Getenv("PULSE_COLD_TEST_HOME"), os.Getenv("PULSE_COLD_ENGINE_SOURCE"), os.Getenv("PULSE_VZ_RUNNER")
	if home == "" || source == "" || runner == "" {
		t.Skip("set isolated cold companion paths")
	}
	catalog := generations.New(home, "cold-qualification")
	old, err := catalog.Current()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := old.Images["engine:standard"]; ok {
		t.Fatal("companion already published")
	}
	cfg, err := ResolveConfig(Config{OwnerID: "cold-companion-builder"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := DockerEndpoint{Address: "192.168.64.1", PortMin: 48000, PortMax: 48009}
	r, err := NewVZImageBuilder(cfg, VZConfig{Home: home, Runner: runner, DockerEndpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	disk, err := os.Open(filepath.Join(source, "disk.img"))
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := unix.Flock(int(disk.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(source, "state.vzvmsave")); !os.IsNotExist(err) {
		t.Fatal("requires cold source")
	}
	dir := filepath.Join(home, "vms", "engine-seed")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"config.json", "disk.img", "nvram.bin"} {
		if err := unix.Clonefile(filepath.Join(source, file), filepath.Join(dir, file), 0); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	b := r.p.Backend.(*local.Client)
	spec := backend.Spec{Name: "engine-seed", OS: "linux", Arch: "arm64", CPU: 4, Memory: 8192, Username: "admin", Password: "admin"}
	if _, err := b.AdoptSource(ctx, spec, nil); err != nil {
		t.Fatal(err)
	}
	spec.Name = "engine-candidate"
	spec.Image = "engine-seed"
	spec.StartupScript.Content = engine.ColdValidationScript(Base{}, true)
	v, err := b.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		_ = b.Stop(cleanup, v.Name, v.UID)
	}()
	validated := false
	for ctx.Err() == nil {
		events, e := b.Events(ctx, v.Name)
		if e != nil {
			t.Fatal(e)
		}
		for _, event := range events {
			validated = validated || strings.Contains(event.Payload, "PULSE_COLD_IMAGE_VALIDATED\n")
		}
		got, e := b.Get(ctx, v.Name)
		if e != nil {
			t.Fatal(e)
		}
		if got.Stopped() {
			if !validated {
				t.Fatal(events)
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
	for _, base := range cfg.Bases {
		if img, ok := old.Images["base:"+base.Name]; ok {
			img.Contract = cfg.BaseContract(base)
			old.Images["base:"+base.Name] = img
		}
	}
	ep := cfg.Engine("standard")
	old.Images["engine:standard"] = generations.Image{Name: v.Name, UID: v.UID, OS: "linux", Reference: ep.Image, Contract: cfg.EngineContract(ep.Name)}
	old.Parent = old.ID
	old.ID = generations.ID()
	old.Created = time.Now().UTC()
	if err := catalog.Publish(ctx, old); err != nil {
		t.Fatal(err)
	}
	t.Log("published companion generation", old.ID)
}
