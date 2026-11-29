package generations

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Recovery struct {
	ProbePort    int       `json:"probe_port,omitempty"`
	ProbePassed  bool      `json:"probe_passed,omitempty"`
	Generation   string    `json:"generation"`
	Base         string    `json:"base"`
	Failures     int       `json:"failures"`
	Reason       string    `json:"reason"`
	NextProbe    time.Time `json:"next_probe"`
	ProbeName    string    `json:"probe_name,omitempty"`
	ProbeUID     string    `json:"probe_uid,omitempty"`
	ProbeStarted time.Time `json:"probe_started,omitempty"`
	LastLaunch   string    `json:"last_launch,omitempty"`
}

func (s *Store) recoveryPath(gen, base string) string {
	sum := sha256.Sum256([]byte(gen + "\x00" + base))
	return filepath.Join(s.Root, "recovery", fmt.Sprintf("%x.json", sum))
}
func (s *Store) Recovery(gen, base string) (Recovery, error) {
	r := Recovery{Generation: gen, Base: base}
	err := Read(s.recoveryPath(gen, base), &r)
	if os.IsNotExist(err) {
		err = nil
	}
	return r, err
}
func (s *Store) SaveRecovery(ctx context.Context, r Recovery) error {
	return s.Locked(ctx, func() error { return Write(s.recoveryPath(r.Generation, r.Base), r) })
}
func (s *Store) Fail(ctx context.Context, gen, base, launch, reason string) error {
	return s.Locked(ctx, func() error {
		r, err := s.Recovery(gen, base)
		if err != nil {
			return err
		}
		if launch != "" && r.LastLaunch == launch {
			return nil
		}
		r.Failures++
		r.LastLaunch = launch
		r.Reason = reason
		r.NextProbe = time.Now().UTC().Add(time.Minute * time.Duration(min(1<<min(r.Failures-1, 3), 5)))
		return Write(s.recoveryPath(gen, base), r)
	})
}

// ReleaseOrphans is called under the owning provider's admission lock after a
// successful inventory refresh. No concurrent admission can be selecting here.
func (s *Store) ReleaseOrphans(ctx context.Context, live map[string]bool) error {
	return s.Locked(ctx, func() error {
		entries, err := os.ReadDir(filepath.Join(s.Root, "pins"))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			id := entry.Name()[:len(entry.Name())-5]
			if !live[id] {
				if err := os.Remove(filepath.Join(s.Root, "pins", entry.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Store) Recoveries() ([]Recovery, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "recovery"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Recovery
	for _, e := range entries {
		var r Recovery
		if err := Read(filepath.Join(s.Root, "recovery", e.Name()), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
