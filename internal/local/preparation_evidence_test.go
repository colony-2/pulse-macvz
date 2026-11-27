package local

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparationEvidenceIsBoundedPrivateAndIdentityChecked(t *testing.T) {
	b, m, _ := fixture(t)
	preparedFixture(t, b, m, "base", "attempt", "failed")
	data := strings.Repeat("x", 2<<20) + "final failure\n"
	if err := os.WriteFile(b.artifact("base", "events"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.archivePreparationLogs("base", "different"); err == nil {
		t.Fatal("accepted wrong builder identity")
	}
	if err := b.archivePreparationLogs("base", "attempt"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(b.dir, "preparation-retries", "attempt.events")
	got, err := os.ReadFile(p)
	if err != nil || len(got) > (1<<20)+100 || !strings.HasPrefix(string(got), "[earlier preparation output omitted;") || !strings.HasSuffix(string(got), "final failure\n") {
		t.Fatal("missing bounded tail", len(got), err)
	}
	info, err := os.Stat(p)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("evidence is not private", err)
	}
	if err := os.Symlink(p, b.artifact("base", "run.log")); err != nil {
		t.Fatal(err)
	}
	if err := b.archivePreparationLogs("base", "attempt"); err == nil {
		t.Fatal("followed evidence symlink")
	}
}
