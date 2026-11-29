// Package generations publishes immutable prepared image sets independently of
// a running provider. Short filesystem transactions serialize publication, pins
// and clean; no server connection is involved.
package generations

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

var validID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var ErrConflict = errors.New("current image generation changed during build; candidate retained")

type Image struct {
	Contract  string `json:"contract,omitempty"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Reference string `json:"reference"`
	OS        string `json:"os"`
}
type Manifest struct {
	Version int              `json:"version"`
	ID      string           `json:"id"`
	Parent  string           `json:"parent,omitempty"`
	Created time.Time        `json:"created"`
	Images  map[string]Image `json:"images"`
}
type Store struct{ Root string }

func New(home, owner string) *Store { return &Store{Root: filepath.Join(home, "images", owner)} }
func ID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (s *Store) Locked(ctx context.Context, fn func() error) error {
	if err := os.MkdirAll(s.Root, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.Root, "lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}
func Write(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}
func syncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func Read(path string, value any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return errors.New("invalid generation metadata file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}
func (m Manifest) Validate() error {
	if m.Version != 1 || !validID.MatchString(m.ID) || m.Parent != "" && !validID.MatchString(m.Parent) || m.Images == nil {
		return errors.New("invalid image manifest")
	}
	for key, img := range m.Images {
		if key == "" || !validID.MatchString(img.Name) || img.UID == "" || img.OS != "darwin" && img.OS != "linux" {
			return fmt.Errorf("invalid manifest image %q", key)
		}
	}
	return nil
}
func (s *Store) Current() (Manifest, error) {
	var m Manifest
	err := Read(filepath.Join(s.Root, "current.json"), &m)
	if err == nil {
		err = m.Validate()
	}
	return m, err
}
func (s *Store) Publish(ctx context.Context, m Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	return s.Locked(ctx, func() error {
		old, err := s.Current()
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if old.ID == m.ID {
			if !reflect.DeepEqual(old, m) {
				return errors.New("current generation contents are immutable")
			}
			return nil
		}
		if old.ID != m.Parent {
			return ErrConflict
		}
		if err := s.register(m); err != nil {
			return err
		}
		return Write(filepath.Join(s.Root, "current.json"), m)
	})
}

// Register retains a candidate before validation without changing admission.
// A candidate's identity and contents are immutable, including on resume.
func (s *Store) Register(ctx context.Context, m Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	return s.Locked(ctx, func() error { return s.register(m) })
}
func (s *Store) register(m Manifest) error {
	path := filepath.Join(s.Root, "generations", m.ID+".json")
	var saved Manifest
	if err := Read(path, &saved); err == nil {
		if !reflect.DeepEqual(saved, m) {
			return errors.New("generation already exists with different contents")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return Write(path, m)
}

type Pin struct {
	Generation string    `json:"generation"`
	Created    time.Time `json:"created"`
}

// Select pins the entire set, including companion images, in the same transaction
// as selection. An identical launch retry cannot change its selected generation.
func (s *Store) Select(ctx context.Context, id string) (Manifest, error) {
	var m Manifest
	if !validID.MatchString(id) {
		return m, errors.New("invalid image pin")
	}
	err := s.Locked(ctx, func() error {
		path := filepath.Join(s.Root, "pins", id+".json")
		var pin Pin
		if err := Read(path, &pin); err == nil {
			if !validID.MatchString(pin.Generation) {
				return errors.New("invalid pinned generation")
			}
			if err := Read(filepath.Join(s.Root, "generations", pin.Generation+".json"), &m); err != nil {
				return err
			}
			return m.Validate()
		} else if !os.IsNotExist(err) {
			return err
		}
		var err error
		m, err = s.Current()
		if err != nil {
			return err
		}
		return Write(path, Pin{m.ID, time.Now().UTC()})
	})
	return m, err
}
func (s *Store) Release(ctx context.Context, id string) error {
	if !validID.MatchString(id) {
		return errors.New("invalid image pin")
	}
	return s.Locked(ctx, func() error {
		err := os.Remove(filepath.Join(s.Root, "pins", id+".json"))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

type CleanResult struct {
	ID, Reason string
	Removed    bool
}

// Clean invokes remove only for a manifest no current selection or durable pin
// references. remove must verify native identity/stopped state and be idempotent.
func (s *Store) Clean(ctx context.Context, dry bool, remove func(Manifest) error) ([]CleanResult, error) {
	var out []CleanResult
	err := s.Locked(ctx, func() error {
		protected := map[string]string{}
		current, err := s.Current()
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		protected[current.ID] = "current"
		var build struct{ ID string }
		if err := Read(filepath.Join(s.Root, "build.json"), &build); err == nil {
			protected[build.ID] = "build awaiting publication"
		} else if !os.IsNotExist(err) {
			return err
		}
		recoveries, err := os.ReadDir(filepath.Join(s.Root, "recovery"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range recoveries {
			var r Recovery
			if err := Read(filepath.Join(s.Root, "recovery", entry.Name()), &r); err != nil {
				return err
			}
			if r.ProbeName != "" {
				protected[r.Generation] = "recovery probe"
			}
		}
		pins, err := os.ReadDir(filepath.Join(s.Root, "pins"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range pins {
			var pin Pin
			if err := Read(filepath.Join(s.Root, "pins", entry.Name()), &pin); err != nil {
				return err
			}
			protected[pin.Generation] = "in use"
		}
		entries, err := os.ReadDir(filepath.Join(s.Root, "generations"))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		protectedImages := map[string]bool{}
		for _, entry := range entries {
			var m Manifest
			if err := Read(filepath.Join(s.Root, "generations", entry.Name()), &m); err != nil {
				return err
			}
			if protected[m.ID] != "" {
				for _, img := range m.Images {
					protectedImages[img.Name+"/"+img.UID] = true
				}
			}
		}
		for _, entry := range entries {
			var m Manifest
			if err := Read(filepath.Join(s.Root, "generations", entry.Name()), &m); err != nil {
				return err
			}
			if err := m.Validate(); err != nil {
				return err
			}
			r := CleanResult{ID: m.ID, Reason: protected[m.ID]}
			if r.Reason == "" {
				for _, img := range m.Images {
					if protectedImages[img.Name+"/"+img.UID] {
						r.Reason = "shares a protected image"
						break
					}
				}
			}
			if r.Reason == "" {
				r.Reason = "unused"
				if !dry {
					if err := remove(m); err != nil {
						r.Reason = err.Error()
					} else {
						if err := os.Remove(filepath.Join(s.Root, "generations", entry.Name())); err != nil {
							return err
						}
						r.Removed = true
					}
				}
			}
			out = append(out, r)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, err
}

func (s *Store) Generation(id string) (Manifest, error) {
	var m Manifest
	if !validID.MatchString(id) {
		return m, errors.New("invalid generation")
	}
	err := Read(filepath.Join(s.Root, "generations", id+".json"), &m)
	if err == nil {
		err = m.Validate()
	}
	if err == nil && m.ID != id {
		err = errors.New("generation identity mismatch")
	}
	return m, err
}
