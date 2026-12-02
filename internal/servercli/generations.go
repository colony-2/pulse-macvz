package servercli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	macvz "github.com/colony-2/pulse-macvz"
	"github.com/colony-2/pulse-macvz/internal/config"
	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/releases"
	"github.com/colony-2/pulse-macvz/internal/vz"
	"github.com/colony-2/pulse-macvz/internal/vz/image"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

type buildCheckpoint struct {
	ValidationFailed              bool
	RequestVersion                int
	ID, Parent, Request, Revision string
	Created                       time.Time
}

func publishImages(parent context.Context, o serverOptions, upgrade bool) (result error) {
	ctx, cancel := context.WithTimeout(parent, o.managementTimeout)
	defer cancel()
	catalog := generations.New(o.vmHome, o.owner)
	if err := os.MkdirAll(catalog.Root, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(catalog.Root, "build.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("another image build is running; server jobs are unaffected")
	}
	request := imageBuildRequest(o.config)
	path := filepath.Join(catalog.Root, "build.json")
	var build buildCheckpoint
	if err := generations.Read(path, &build); err != nil && !os.IsNotExist(err) {
		return err
	}
	current, err := catalog.Current()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if current.ID != "" && build.ID == current.ID {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		build = buildCheckpoint{}
	}
	// Older checkpoints hashed controller paths/logging/capacity too. Migrate
	// completed candidates only when their image contract and resolved c2j match.
	if build.ID != "" && build.RequestVersion == 0 && build.Request != request {
		candidate, e := catalog.Generation(build.ID)
		if e == nil && manifestFits(o, candidate) {
			revision, e := releases.Resolve(ctx, o.config.C2JVersion)
			if e == nil && revision == build.Revision {
				build.Request = request
				build.RequestVersion = 2
				if err := generations.Write(path, build); err != nil {
					return err
				}
			}
		}
	}
	if build.ValidationFailed && build.Request != request {
		build = buildCheckpoint{}
	}
	if build.ID == "" {
		if !upgrade && manifestFits(o, current) && publishedSourcesPresent(ctx, o, current) {
			fmt.Fprintf(o.log, "Prepared images are current (generation %s); slots are created on admission\n", current.ID)
			return nil
		}
		revision, err := releases.Resolve(ctx, o.config.C2JVersion)
		if err != nil {
			return err
		}
		build = buildCheckpoint{RequestVersion: 2, ID: generations.ID(), Parent: current.ID, Request: request, Revision: revision, Created: time.Now().UTC()}
		if err := generations.Write(path, build); err != nil {
			return err
		}
	} else if build.Request != request {
		return errors.New("an interrupted build has different options; resume with its original options before starting another upgrade")
	}
	c := o.config
	c.OwnerID = "build-" + build.ID
	c.StateDir = ""
	c.C2JVersion = build.Revision
	r, err := macvz.NewVZImageBuilder(c, macvz.VZConfig{Home: o.vmHome, Runner: o.runner, DockerEndpoint: o.endpoint})
	if err != nil {
		return err
	}
	defer r.Close()
	published := false
	defer func() {
		if result != nil && !published {
			// Collect even after cancellation, before closing the owning runtime.
			call, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			reportPreparationFailure(call, o, r, build.ID, current.ID, result)
		}
	}()
	fmt.Fprintf(o.log, "Preparing image generation %s; current generation %s continues serving\n", build.ID, build.Parent)
	reporter := newPreparationReporter(o.log, o.progressMode)
	reporter.basesOnly = true
	var images map[string]generations.Image
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("image build retained for resume: %w", err)
		}
		if err := r.ReconcileMaintenance(ctx); err != nil {
			return err
		}
		retrying, err := r.RepairPreparations(ctx)
		if err != nil {
			return err
		}
		if err := reporter.print(o.log, c, r, false); err != nil {
			return err
		}
		var ready bool
		images, ready, err = r.PreparedSources()
		if err != nil && !retrying {
			return err
		}
		if ready && !retrying {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(o.poll):
		}
	}
	manifest := generations.Manifest{Version: 1, ID: build.ID, Parent: build.Parent, Created: build.Created, Images: images}
	// Register candidate identity before validation so a failed, superseded build
	// remains visible to clean. build.json protects the active candidate.
	if err := catalog.Register(ctx, manifest); err != nil {
		return err
	}
	fmt.Fprintln(o.log, "Validating fresh cold clones before publication")
	validation, stop := context.WithTimeout(ctx, 10*time.Minute)
	err = r.ValidatePreparedSources(validation, images, func(message string) { fmt.Fprintln(o.log, message) })
	stop()
	if err != nil {
		build.ValidationFailed = true
		if saveErr := generations.Write(path, build); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		return fmt.Errorf("candidate validation failed; current images unchanged (rerun to retry, or change build options): %w", err)
	}
	if err := catalog.Publish(ctx, manifest); err != nil {
		return err
	}
	published = true
	if err := os.Remove(path); err != nil {
		return err
	}
	fmt.Fprintf(o.log, "Published generation %s; new admissions use it, accepted jobs continue unchanged\n", manifest.ID)
	return nil
}

// Controller-only settings do not change immutable prepared image contents.
func imageBuildRequest(c macvz.Config) string {
	images := map[string]string{}
	for _, g := range c.Slots {
		if g.Count == 0 {
			continue
		}
		for _, b := range c.Bases {
			if b.Name != g.Base {
				continue
			}
			images["base:"+b.Name] = c.BaseContract(b)
			if b.OS != "linux" && g.DockerProfile != "" {
				images["engine:"+g.DockerProfile] = c.EngineContract(g.DockerProfile)
			}
		}
	}
	raw, _ := json.Marshal(struct {
		C2J    string
		Images map[string]string
	}{c.C2JVersion, images})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func manifestFits(o serverOptions, m generations.Manifest) bool {
	if m.ID == "" {
		return false
	}
	for _, g := range o.config.Slots {
		if g.Count == 0 {
			continue
		}
		for _, b := range o.config.Bases {
			if b.Name != g.Base {
				continue
			}
			img, ok := m.Images["base:"+b.Name]
			if !ok || img.Reference != b.Image || img.Contract != o.config.BaseContract(b) {
				return false
			}
			if b.OS != "linux" && g.DockerProfile != "" {
				ep := o.config.Engine(g.DockerProfile)
				img, ok = m.Images["engine:"+ep.Name]
				if !ok || img.Reference != ep.Image || img.Contract != o.config.EngineContract(ep.Name) {
					return false
				}
			}
		}
	}
	return true
}

func NewCleanCommand() *cobra.Command {
	var dry bool
	var downloads bool
	var legacy bool
	cmd := providerCommand("clean", "Remove old unused image generations; preserve active launches and logs", func(ctx context.Context, o serverOptions) error {
		store := generations.New(o.vmHome, o.owner)
		native := &vz.Store{Home: o.vmHome, Runner: o.runner}
		results, err := store.Clean(ctx, dry, func(m generations.Manifest) error {
			for _, img := range m.Images {
				if err := native.DeletePublished(ctx, img.Name, img.UID); err != nil {
					return err
				}
			}
			return nil
		})
		for _, r := range results {
			action := "skipped"
			if r.Removed {
				action = "removed"
			} else if dry && r.Reason == "unused" {
				action = "would remove"
			}
			fmt.Fprintf(o.log, "%s %s: %s\n", action, r.ID, r.Reason)
		}
		if err == nil && legacy {
			protected := map[string]bool{}
			// Hold publication/pins stable while deriving all retained references.
			err = store.Locked(ctx, func() error {
				entries, e := os.ReadDir(filepath.Join(store.Root, "generations"))
				if e != nil && !os.IsNotExist(e) {
					return e
				}
				for _, entry := range entries {
					var m generations.Manifest
					if e := generations.Read(filepath.Join(store.Root, "generations", entry.Name()), &m); e != nil {
						return e
					}
					for _, img := range m.Images {
						protected[img.Name] = true
					}
				}
				scope := (config.Settings{Config: o.config, Kind: "vz", Endpoint: o.vmHome}).Scope()
				items, e := native.CleanLegacy(ctx, scope, protected, dry)
				for _, item := range items {
					action := "skipped"
					if item.Removed {
						action = "removed"
					} else if dry && item.Reason == "unused legacy image" {
						action = "would remove"
					}
					fmt.Fprintf(o.log, "%s legacy image %s: %s\n", action, item.Name, item.Reason)
				}
				return e
			})
		}
		if err == nil && downloads {
			items, e := image.CleanDownloads(ctx, filepath.Join(o.vmHome, "downloads"), dry)
			err = e
			for _, item := range items {
				action := "would remove"
				if item.Busy {
					action = "skipped active"
				} else if item.Removed {
					action = "removed"
				}
				fmt.Fprintf(o.log, "%s download %s\n", action, item.Name)
			}
		}
		return err
	})
	cmd.Flags().BoolVar(&legacy, "legacy", false, "Also remove unused legacy templates/bases (requires this owner’s server stopped)")
	cmd.Flags().BoolVar(&dry, "dry-run", false, "Show unused generations without deleting them")
	cmd.Flags().BoolVar(&downloads, "downloads", false, "Also remove inactive completed and partial download cache blobs")
	return cmd
}

func publishedSourcesPresent(ctx context.Context, o serverOptions, m generations.Manifest) bool {
	native := &vz.Store{Home: o.vmHome}
	for _, img := range m.Images {
		var meta struct {
			Native struct {
				UID      string
				Reusable bool
			}
		}
		if err := generations.Read(filepath.Join(o.vmHome, "vms", img.Name, "pulse.json"), &meta); err != nil || meta.Native.UID != img.UID || !meta.Native.Reusable {
			return false
		}
		state, err := native.Inspect(ctx, img.Name)
		if err != nil || state.Running || state.State != "stopped" {
			return false
		}
	}
	return true
}
