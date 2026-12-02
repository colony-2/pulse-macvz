package macvz

import (
	"context"

	"github.com/colony-2/pulse-macvz/internal/backend"
)

type PreparationDiagnostic = backend.PreparationDiagnostic

// PreparationDiagnostics reads bounded evidence for configured unfinished images.
// It never changes a VM, current generation, or accepted launch.
func (r *Runtime) PreparationDiagnostics(ctx context.Context) ([]PreparationDiagnostic, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrClosed
	}
	reader, ok := r.p.Backend.(interface {
		PreparationDiagnostic(context.Context, string, string) (backend.PreparationDiagnostic, error)
	})
	if !ok {
		return nil, nil
	}
	images, err := r.p.Images()
	if err != nil {
		return nil, err
	}
	var out []PreparationDiagnostic
	for _, img := range images {
		if img.Obsolete || img.Phase == "ready" || img.UID == "" {
			continue
		}
		d, err := reader.PreparationDiagnostic(ctx, img.Name, img.UID)
		d.Name, d.UID, d.Base, d.Phase = img.Name, img.UID, img.Base, img.Phase
		if img.Companion {
			d.Base = "Docker companion"
		}
		if err != nil {
			d.ReadErrors = append(d.ReadErrors, err.Error())
		}
		out = append(out, d)
	}
	return out, nil
}
