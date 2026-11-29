package generations

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func manifest(id, parent string) Manifest {
	return Manifest{Version: 1, ID: id, Parent: parent, Images: map[string]Image{"base:mac": {Name: "source-" + id, UID: "uid-" + id, OS: "darwin"}}}
}
func TestPublicationPinsAndClean(t *testing.T) {
	s := New(t.TempDir(), "server")
	ctx := t.Context()
	a := manifest("a", "")
	if err := s.Publish(ctx, a); err != nil {
		t.Fatal(err)
	}
	pinned, err := s.Select(ctx, "launch")
	if err != nil || pinned.ID != "a" {
		t.Fatal(pinned, err)
	}
	b := manifest("b", "a")
	if err := s.Publish(ctx, b); err != nil {
		t.Fatal(err)
	}
	same, err := s.Select(ctx, "launch")
	if err != nil || same.ID != "a" {
		t.Fatal("retry changed generation", same, err)
	}
	fresh, err := s.Select(ctx, "new")
	if err != nil || fresh.ID != "b" {
		t.Fatal(fresh, err)
	}
	deleted := []string{}
	remove := func(m Manifest) error { deleted = append(deleted, m.ID); return nil }
	if _, err := s.Clean(ctx, false, remove); err != nil || len(deleted) != 0 {
		t.Fatal("deleted pinned/current", deleted, err)
	}
	if err := s.Release(ctx, "launch"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Clean(ctx, true, remove); err != nil || len(deleted) != 0 {
		t.Fatal(deleted, err)
	}
	if _, err := s.Clean(ctx, false, remove); err != nil || len(deleted) != 1 || deleted[0] != "a" {
		t.Fatal(deleted, err)
	}
	if err := s.Publish(ctx, manifest("stale", "a")); !errors.Is(err, ErrConflict) {
		t.Fatal("stale publisher won", err)
	}
}
func TestPublicationCrashBeforePointer(t *testing.T) {
	s := New(t.TempDir(), "server")
	ctx := t.Context()
	a := manifest("a", "")
	// The immutable manifest was synced but current.json was not yet renamed.
	if err := Write(filepath.Join(s.Root, "generations", "a.json"), a); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, a); err != nil {
		t.Fatal("publication must resume", err)
	}
	current, err := s.Current()
	if err != nil || current.ID != "a" {
		t.Fatal(current, err)
	}
}
func TestInvalidPointerAndFailedCleanPreserveData(t *testing.T) {
	s := New(t.TempDir(), "server")
	ctx := t.Context()
	if err := s.Publish(ctx, manifest("a", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, manifest("b", "a")); err != nil {
		t.Fatal(err)
	}
	_, err := s.Clean(ctx, false, func(Manifest) error { return errors.New("runner still owns image") })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "generations", "a.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Root, "current.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Select(ctx, "x"); err == nil {
		t.Fatal("invalid manifest admitted")
	}
	if _, err := s.Clean(ctx, false, func(Manifest) error { t.Fatal("clean with unreadable current"); return nil }); err == nil {
		t.Fatal("invalid pointer ignored")
	}
}

func TestBuildCheckpointProtectsUnpublishedGeneration(t *testing.T) {
	s := New(t.TempDir(), "server")
	m := manifest("candidate", "")
	if err := Write(filepath.Join(s.Root, "generations", m.ID+".json"), m); err != nil {
		t.Fatal(err)
	}
	if err := Write(filepath.Join(s.Root, "build.json"), struct{ ID string }{m.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Clean(t.Context(), false, func(Manifest) error { t.Fatal("removed pending publication"); return nil }); err != nil {
		t.Fatal(err)
	}
}
func TestCompetingPublishersHaveOneWinner(t *testing.T) {
	s := New(t.TempDir(), "server")
	if err := s.Publish(t.Context(), manifest("a", "")); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, id := range []string{"b", "c"} {
		go func(id string) { results <- s.Publish(t.Context(), manifest(id, "a")) }(id)
	}
	a, b := <-results, <-results
	if (a == nil) == (b == nil) || a != nil && !errors.Is(a, ErrConflict) || b != nil && !errors.Is(b, ErrConflict) {
		t.Fatal(a, b)
	}
}

func TestRegisteredCandidateCannotChange(t *testing.T) {
	s := New(t.TempDir(), "server")
	m := manifest("candidate", "")
	if err := s.Register(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	m.Images["base:mac"] = Image{Name: "replacement", UID: "other", OS: "darwin"}
	if err := s.Register(t.Context(), m); err == nil {
		t.Fatal("mutated candidate identity")
	}
	if _, err := s.Current(); !os.IsNotExist(err) {
		t.Fatal("registration published candidate", err)
	}
}
