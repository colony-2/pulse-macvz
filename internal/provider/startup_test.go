package provider

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/colony-2/pulse-macvz/internal/launchhistory"
)

func TestBootstrapFailureDrainsBeforeShutdownAndPreservesStatus(t *testing.T) {
	// Substitute power control and sleep, never touch a real VM or the host.
	fixtures := `sleep() { echo "GRACE $1"; }
sudo() { echo "SHUTDOWN $*"; }
`
	for _, code := range []string{"0", "7"} {
		script := fixtures + bootstrapTrace + "pulse_stage=template_restore\npulse_shutdown=1\necho OUTPUT\necho ERROR >&2\nexit " + code + "\n"
		cmd := exec.Command("/bin/bash", "-s")
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.CombinedOutput()
		text := string(out)
		if !strings.Contains(text, "OUTPUT\nERROR\nPULSE_BOOTSTRAP_EXIT status="+code+" stage=template_restore") {
			t.Fatal(text, err)
		}
		if code == "0" {
			if err != nil || strings.Contains(text, "GRACE") || strings.Contains(text, "SHUTDOWN") {
				t.Fatal(text, err)
			}
		} else {
			var status *exec.ExitError
			if !errors.As(err, &status) || status.ExitCode() != 7 || !strings.HasSuffix(text, "GRACE 3\nSHUTDOWN -n /sbin/shutdown -h now\n") {
				t.Fatal(text, err)
			}
		}
	}
}
func TestBootstrapEarlyFailureReportsStageWithoutPayload(t *testing.T) {
	script := "sleep() { :; }\nsudo() { echo helper-failed >&2; return 9; }\n" + startup([]byte("PRIVATE-ENVELOPE"))
	cmd := exec.Command("/bin/bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "helper-failed") || !strings.Contains(string(out), "status=9 stage=helper_version") || strings.Contains(string(out), "PRIVATE-ENVELOPE") {
		t.Fatal(string(out), err)
	}
}

type failedHandoff struct{ Backend }

func (f *failedHandoff) Exec(_ context.Context, _, _ string, script []byte) ([]byte, error) {
	if !strings.Contains(string(script), "exec 2>&1") {
		return nil, errors.New("missing stderr redirection")
	}
	return []byte("bootstrap stdout\nbootstrap stderr\n"), errors.New("SSH exit 1")
}
func (f *failedHandoff) Stop(context.Context, string, string) error { return nil }
func (f *failedHandoff) Endpoint(context.Context, string, string, int) (bool, error) {
	return true, nil
}
func TestHandoffFailureOutputSurvivesFailedCommand(t *testing.T) {
	p, _ := fixture(t)
	p.Config.Logging.Directory = t.TempDir()
	p.EnableHistory()
	p.Backend = &failedHandoff{}
	pair := &PairRecord{LaunchID: "handoff"}
	_, err := p.handoffExec(t.Context(), pair, "false\n")
	if err == nil {
		t.Fatal("failed handoff accepted")
	}
	data, err := os.ReadFile(launchhistory.StartupPath(launchhistory.Root(p.Config), "handoff", "handoff"))
	if err != nil || !strings.Contains(string(data), "bootstrap stderr") || !strings.Contains(string(data), "command failed") {
		t.Fatal(string(data), err)
	}
}
