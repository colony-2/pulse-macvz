package local

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPublishedSourceChecksNativeOwnershipAndNeverClaimsIt(t *testing.T) {
	b, _, spec := fixture(t)
	v, err := b.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(t.Context(), v.Name, v.UID); err != nil {
		t.Fatal(err)
	}
	if err := b.RetainSource(t.Context(), v.Name, v.UID); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(b.path(v.Name), "pulse.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AuthorizeSource(context.Background(), v.Name, v.UID); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(b.path(v.Name), "pulse.json"))
	if string(before) != string(after) {
		t.Fatal("authorization mutated source")
	}
	if err := b.AuthorizeSource(t.Context(), v.Name, "wrong-uid"); err == nil {
		t.Fatal("wrong identity accepted")
	}
	if err := os.WriteFile(filepath.Join(b.path(v.Name), ".pulse-owner"), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.AuthorizeSource(t.Context(), v.Name, v.UID); err == nil {
		t.Fatal("replaced source accepted")
	}
}
