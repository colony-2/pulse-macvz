package vz

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/local"
)

func fixture(t *testing.T) (*Store, string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "vms", "source")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c := diskConfig{OS: "linux", Arch: "arm64", CPU: 4, Memory: 8 << 30, MAC: "02:00:00:00:00:01", Version: layoutVersion}
	if err := atomicJSON(filepath.Join(dir, "config.json"), c); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"disk.img", "nvram.bin", "pulse.json", ".pulse-owner", "pulse.exit", "vz.started", "vz-control.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("private fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &Store{Home: home, Timeout: time.Second, PullTimeout: time.Minute}, dir
}
func TestColdCloneIsolationAndIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clone")
	}
	s, source := fixture(t)
	ctx := context.Background()
	if err := s.Clone(ctx, "source", "job"); err != nil {
		t.Fatal(err)
	}
	dir, _ := s.path("job")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("cloned non-VM files: %v", entries)
	}
	before, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Configure(ctx, "job", local.MachineOptions{CPU: 4, Memory: 8192, RandomMAC: true}); err != nil {
		t.Fatal(err)
	}
	c, err := readConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.MAC == "02:00:00:00:00:01" {
		t.Fatal("cold clone retained MAC")
	}
	after, _ := os.ReadFile(filepath.Join(source, "config.json"))
	if string(before) != string(after) {
		t.Fatal("source changed")
	}
	if err = s.Clone(ctx, "source", "job"); err == nil {
		t.Fatal("replaced existing clone")
	}
	if err = os.WriteFile(filepath.Join(dir, "disk.img"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(filepath.Join(source, "disk.img"))
	if string(disk) != "private fixture" {
		t.Fatal("source disk changed")
	}
}

func TestMacOSColdCloneSparseGrowth(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clone")
	}
	for _, tc := range []struct {
		name, os   string
		size, want int64
	}{
		{"mac-small", "darwin", 50_000_000_000, config.MacOSDiskBytes},
		{"mac-large", "darwin", 100 << 30, 100 << 30},
		{"linux", "linux", 50_000_000_000, 50_000_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, source := fixture(t)
			c, err := readConfig(source)
			if err != nil {
				t.Fatal(err)
			}
			c.OS = tc.os
			if err := atomicJSON(filepath.Join(source, "config.json"), c); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(filepath.Join(source, "disk.img"), tc.size); err != nil {
				t.Fatal(err)
			}
			if err := s.Clone(t.Context(), "source", "clone"); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]int64{"source": tc.size, "clone": tc.want} {
				info, err := os.Stat(filepath.Join(s.Home, "vms", name, "disk.img"))
				if err != nil || info.Size() != want {
					t.Fatalf("%s: %v %v", name, info, err)
				}
			}
		})
	}
}

func TestClonePreservesInstalledC2JVersion(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clone")
	}
	s, source := fixture(t)
	want := &local.ImageVersion{Version: "v1.2.3", Revision: strings.Repeat("a", 40)}
	if err := atomicJSON(filepath.Join(source, local.ImageVersionFile), want); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone(t.Context(), "source", "job"); err != nil {
		t.Fatal(err)
	}
	dir, _ := s.path("job")
	got, err := local.ReadImageVersion(dir)
	if err != nil || *got != *want {
		t.Fatal(got, err)
	}
	if err := atomicJSON(filepath.Join(source, local.ImageVersionFile), &local.ImageVersion{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	got, err = local.ReadImageVersion(dir)
	if err != nil || *got != *want {
		t.Fatal("source update changed clone provenance", got, err)
	}
}
func TestCloneRejectsRunningSourceAndRollsBack(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clone")
	}
	for _, kind := range []string{"vz.lock", "pulse.run.lock", "symlink", "missing"} {
		t.Run(kind, func(t *testing.T) {
			s, dir := fixture(t)
			switch kind {
			case "symlink":
				os.Remove(filepath.Join(dir, "nvram.bin"))
				if err := os.Symlink("disk.img", filepath.Join(dir, "nvram.bin")); err != nil {
					t.Fatal(err)
				}
			case "missing":
				os.Remove(filepath.Join(dir, "nvram.bin"))
			default:
				lock, err := lockFile(context.Background(), filepath.Join(dir, kind), false, false)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			}
			if err := s.Clone(context.Background(), "source", "job"); err == nil {
				t.Fatal("clone accepted unsafe source")
			}
			if _, err := os.Stat(filepath.Join(s.Home, "vms", "job")); !os.IsNotExist(err) {
				t.Fatal("partial clone published")
			}
			entries, _ := os.ReadDir(filepath.Join(s.Home, "vms"))
			if len(entries) != 1 {
				t.Fatal("temporary clone leaked")
			}
		})
	}
}
func TestSnapshotRequiresStateAndCompatibleIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("host build and APFS")
	}
	s, dir := fixture(t)
	c, _ := readConfig(dir)
	host, err := hostBuild()
	if err != nil {
		t.Fatal(err)
	}
	c.OS = "darwin"
	c.Hardware = []byte("hardware")
	c.Identity = []byte("identity")
	c.RestoreRequired = true
	c.Snapshot = &snapshot{Host: host, Layout: deviceLayout, ConfigHash: configHash(c)}
	if err = atomicJSON(filepath.Join(dir, "config.json"), c); err != nil {
		t.Fatal(err)
	}
	if err = s.Clone(context.Background(), "source", "job"); err == nil {
		t.Fatal("missing state became cold clone")
	}
	if err = os.WriteFile(filepath.Join(dir, "state.vzvmsave"), []byte("state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Clone(context.Background(), "source", "job"); err != nil {
		t.Fatal(err)
	}
	cloned, _ := readConfig(filepath.Join(s.Home, "vms", "job"))
	srcDisk, _ := os.Stat(filepath.Join(dir, "disk.img"))
	dstDisk, _ := os.Stat(filepath.Join(s.Home, "vms", "job", "disk.img"))
	if srcDisk.Size() != dstDisk.Size() {
		t.Fatal("resumed disk geometry changed")
	}
	if configHash(c) != configHash(cloned) {
		t.Fatal("snapshot identity changed")
	}
	if err = s.Configure(context.Background(), "job", local.MachineOptions{CPU: 4, Memory: 8192, RandomMAC: true}); err == nil {
		t.Fatal("snapshot reconfigured")
	}
	c.MAC = "02:00:00:00:00:02"
	if err = atomicJSON(filepath.Join(dir, "config.json"), c); err != nil {
		t.Fatal(err)
	}
	if err = s.Clone(context.Background(), "source", "bad"); err == nil {
		t.Fatal("changed identity accepted")
	}
	c.MAC = "02:00:00:00:00:01"
	c.Snapshot.Host = "other"
	atomicJSON(filepath.Join(dir, "config.json"), c)
	if err = s.Clone(context.Background(), "source", "bad"); err == nil {
		t.Fatal("different host build accepted")
	}
}
func TestInventoryAndMutationLocks(t *testing.T) {
	s, dir := fixture(t)
	ctx := context.Background()
	lock, err := lockFile(ctx, filepath.Join(dir, "pulse.run.lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Inspect(ctx, "source")
	if err != nil || h.State != "running" {
		t.Fatal(h, err)
	}
	if err = s.Delete(ctx, "source"); err == nil {
		t.Fatal("deleted active runner")
	}
	if err = s.Configure(ctx, "source", local.MachineOptions{CPU: 4, Memory: 8192}); err == nil {
		t.Fatal("configured active runner")
	}
	lock.Close()
	h, err = s.Inspect(ctx, "source")
	if err != nil || h.State != "stopped" {
		t.Fatal(h, err)
	}
	if _, err = s.path("../source"); err == nil {
		t.Fatal("accepted path traversal")
	}
	if err = os.Symlink(dir, filepath.Join(s.Home, "vms", "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Inspect(ctx, "alias"); err == nil {
		t.Fatal("accepted symlink VM")
	}
}
func TestDHCPNormalization(t *testing.T) {
	ips := leaseIPs("{\nip_address=192.168.64.2\nhw_address=1,2:0:0:0:0:1\n}\n{\nip_address=bad\nhw_address=1,2:0:0:0:0:1\n}", "02:00:00:00:00:01")
	if len(ips) != 1 || ips[0] != "192.168.64.2" {
		t.Fatal(ips)
	}
}
func TestRunRefusesUnownedDirectory(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("native runner")
	}
	_, dir := fixture(t)
	if err := runVM(dir); err == nil || !strings.Contains(err.Error(), "Pulse-owned") {
		t.Fatal(err)
	}
}
func TestConfigHashIgnoresStateButIncludesHardware(t *testing.T) {
	c := diskConfig{CPU: 4, Memory: 8 << 30, Identity: []byte("id"), MAC: "02:00:00:00:00:01"}
	original := configHash(c)
	c.RestoreRequired = true
	c.Snapshot = &snapshot{Host: "host"}
	if configHash(c) != original {
		t.Fatal("metadata changes identity")
	}
	c.Identity = []byte("new")
	if configHash(c) == original {
		t.Fatal("identity omitted from stamp")
	}
	data, _ := json.Marshal(c)
	if !json.Valid(data) {
		t.Fatal("invalid config")
	}
}

func TestCleanPublishedChecksValidatorAndBuilder(t *testing.T) {
	s, dir := fixture(t)
	scope := strings.Repeat("a", 64)
	if err := os.MkdirAll(filepath.Join(s.Home, ".pulse", scope), 0700); err != nil {
		t.Fatal(err)
	}
	save := func(name, uid, parent string, reusable bool) {
		path := filepath.Join(s.Home, "vms", name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		m := cleanIdentity{Version: 1, Scope: scope}
		m.Native.UID = uid
		m.Native.Inode = uint64(st.Sys().(*syscall.Stat_t).Ino)
		m.Native.Reusable = reusable
		m.Native.Spec.Name = name
		m.Native.Spec.Image = parent
		if err := atomicJSON(filepath.Join(path, "pulse.json"), m); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, ".pulse-owner"), []byte(uid), 0600); err != nil {
			t.Fatal(err)
		}
		c, _ := readConfig(dir)
		if err := atomicJSON(filepath.Join(path, "config.json"), c); err != nil {
			t.Fatal(err)
		}
	}
	save("source", "source-uid", "", true)
	save("source-verify", "validator-uid", "source", false)
	lock, err := lockFile(t.Context(), filepath.Join(s.Home, ".pulse", scope, "lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePublished(t.Context(), "source", "source-uid"); err == nil {
		t.Fatal("deleted active builder")
	}
	lock.Close()
	run, err := lockFile(t.Context(), filepath.Join(s.Home, "vms", "source-verify", "pulse.run.lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePublished(t.Context(), "source", "source-uid"); err == nil {
		t.Fatal("deleted running validator")
	}
	run.Close()
	if err := s.DeletePublished(t.Context(), "source", "wrong"); err == nil {
		t.Fatal("deleted replaced image")
	}
	if err := s.DeletePublished(t.Context(), "source", "source-uid"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"source", "source-verify"} {
		if _, err := os.Stat(filepath.Join(s.Home, "vms", name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
}

func TestCleanLegacyPreservesJobReferences(t *testing.T) {
	s, dir := fixture(t)
	scope := strings.Repeat("b", 64)
	if err := os.MkdirAll(filepath.Join(s.Home, ".pulse", scope), 0700); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(dir)
	m := cleanIdentity{Version: 1, Scope: scope}
	m.Native.UID = "old-base"
	m.Native.Reusable = true
	m.Native.Inode = uint64(st.Sys().(*syscall.Stat_t).Ino)
	m.Native.Spec.Name = "source"
	m.Properties = json.RawMessage(`{"scope":"` + scope + `","image":{"phase":"ready"}}`)
	if err := atomicJSON(filepath.Join(dir, "pulse.json"), m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pulse-owner"), []byte(m.Native.UID), 0600); err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(s.Home, "vms", "accepted")
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	job := cleanIdentity{Version: 1, Scope: scope}
	job.Native.Spec.Image = "source"
	if err := atomicJSON(filepath.Join(jobDir, "pulse.json"), job); err != nil {
		t.Fatal(err)
	}
	results, err := s.CleanLegacy(t.Context(), scope, nil, false)
	if err != nil || len(results) != 1 || results[0].Removed || !strings.Contains(results[0].Reason, "referenced by accepted") {
		t.Fatal(results, err)
	}
	// Removing the fixture reference permits explicit cleanup of the old base.
	if err := os.RemoveAll(jobDir); err != nil {
		t.Fatal(err)
	}
	results, err = s.CleanLegacy(t.Context(), scope, nil, true)
	if err != nil || len(results) != 1 || results[0].Reason != "unused legacy image" {
		t.Fatal(results, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("dry run removed base", err)
	}
	results, err = s.CleanLegacy(t.Context(), scope, nil, false)
	if err != nil || len(results) != 1 || !results[0].Removed {
		t.Fatal(results, err)
	}
}
