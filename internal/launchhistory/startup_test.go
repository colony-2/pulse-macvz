package launchhistory

import (
	"os"
	"strings"
	"testing"
)

func TestStartupSnapshotBoundsAndRetention(t *testing.T) {
	root := t.TempDir()
	input := strings.Repeat("x", StartupLimit+4096)
	if err := SaveStartup(root, "a", "bootstrap", []byte(input), false); err != nil {
		t.Fatal(err)
	}
	name := StartupPath(root, "a", "bootstrap")
	b, err := os.ReadFile(name)
	if err != nil || len(b) != StartupLimit+len(startupTruncated) || !strings.HasSuffix(string(b), startupTruncated) {
		t.Fatal(len(b), err)
	}
	st, _ := os.Stat(name)
	if st.Mode().Perm() != 0600 {
		t.Fatal(st.Mode())
	}
	if err := SaveStartup(root, "a", "bootstrap", []byte(input), false); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(name)
	if !st.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged snapshot rewritten")
	}
	if err := Save(root, Record{LaunchID: "a", LogsExpired: true}); err != nil {
		t.Fatal(err)
	}
	os.Remove(name)
	if err := SaveStartup(root, "a", "bootstrap", []byte("new"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("expired log resurrected", err)
	}
}
