package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/colony-2/pulse-macvz/internal/config"
)

type LegacyCleanResult struct {
	Name, Reason string
	Removed      bool
}

// CleanLegacy is an explicit, one-time migration cleanup. The old owner's
// controller must be closed: unlike generation builders, old controllers could
// still select a suspended template by name. Never infer disuse from age.
func (s *Store) CleanLegacy(ctx context.Context, scope string, protected map[string]bool, dry bool) ([]LegacyCleanResult, error) {
	if len(scope) != 64 || !config.Name(scope) {
		return nil, errors.New("invalid legacy scope")
	}
	lock, err := lockFile(ctx, filepath.Join(s.Home, ".pulse", scope, "lock"), false, false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("legacy cleanup requires this owner's server stopped: %w", err)
	}
	defer lock.Close()
	entries, err := os.ReadDir(filepath.Join(s.Home, "vms"))
	if err != nil {
		return nil, err
	}
	records := map[string]cleanIdentity{}
	for _, entry := range entries {
		m, e := s.cleanIdentity(entry.Name())
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, e
		}
		records[entry.Name()] = m
	}
	var names []string
	for name, m := range records {
		if m.Scope == scope {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var results []LegacyCleanResult
	// Two passes allow unreferenced templates to disappear before their bases.
	for pass := 0; pass < 2; pass++ {
		for _, name := range names {
			m, exists := records[name]
			if !exists {
				continue
			}
			var props struct {
				Scope       string `json:"scope"`
				Job, Pair   json.RawMessage
				Image, Slot *struct {
					Phase string `json:"phase"`
				}
			}
			if err := json.Unmarshal(m.Properties, &props); err != nil {
				continue
			}
			isSlot := props.Slot != nil
			if (pass == 0) != isSlot || props.Scope != scope {
				continue
			}
			if props.Image == nil && !isSlot {
				continue
			}
			r := LegacyCleanResult{Name: name}
			switch {
			case protected[name]:
				r.Reason = "retained generation reference"
			case len(props.Job) > 0 && string(props.Job) != "null", len(props.Pair) > 0 && string(props.Pair) != "null":
				r.Reason = "launch or allocation reference"
			case !m.Native.Reusable:
				r.Reason = "not a retained image"
			}
			if r.Reason == "" {
				for other, ref := range records {
					if other != name && ref.Native.Spec.Image == name {
						r.Reason = "referenced by " + other
						break
					}
				}
			}
			if r.Reason == "" {
				hw, e := s.Inspect(ctx, name)
				if e != nil || hw.Running {
					r.Reason = "native state not safely stopped"
				}
			}
			if r.Reason == "" {
				r.Reason = "unused legacy image"
				if !dry {
					if e := s.delete(ctx, name, m.Native.UID); e != nil {
						r.Reason = e.Error()
					} else {
						r.Removed = true
						delete(records, name)
					}
				} else {
					delete(records, name)
				}
			}
			results = append(results, r)
		}
	}
	return results, nil
}
