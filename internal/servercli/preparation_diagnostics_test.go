package servercli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	macvz "github.com/colony-2/pulse-macvz"
)

type diagnosticFixture []macvz.PreparationDiagnostic

func (f diagnosticFixture) PreparationDiagnostics(context.Context) ([]macvz.PreparationDiagnostic, error) {
	return f, nil
}

func TestPreparationFailureReportIncludesEveryImageAndAction(t *testing.T) {
	var out bytes.Buffer
	home := t.TempDir()
	f := diagnosticFixture{
		{Base: "macos-15-arm64", Name: "mac", UID: "one", Phase: "failed", Stage: "expired_before_exec", Cause: "EHOSTUNREACH", Attempts: 9, Replacements: 2, RunnerExit: "0\n", RunnerLog: "native start completed\nnative stop completed\n"},
		{Base: "ubuntu", Name: "linux", UID: "two", Phase: "failed", ExecutionPossible: true, GuestServiceLog: "error: package fetch failed\x1b\n"},
	}
	reportPreparationFailure(t.Context(), serverOptions{log: &out, vmHome: home, owner: "server"}, f, "candidate", "serving", errors.New("preparation failed"))
	for _, want := range []string{"macos-15-arm64", "ubuntu", "EHOSTUNREACH", "attempts=9", "not guest preparation result", "package fetch failed", "Local Network", "Serving generation serving is unchanged", "rerun the same", "Diagnostic report:"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q: %s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("terminal escape leaked")
	}
	files, err := filepath.Glob(filepath.Join(home, "images/server/diagnostics/*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	info, err := os.Stat(files[0])
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("report not private", err)
	}
}

func TestFailedProgressPreservesDeliveryCause(t *testing.T) {
	got := vmStage("failed", macvz.VMProgress{Stage: "expired_before_exec", Cause: "ECONNREFUSED", RetryAttempt: 2})
	for _, want := range []string{"failed", "replacement 2/2", "connection deadline expired", "ECONNREFUSED"} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
}
