package local

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparationDiagnosticsKeepFailureEvidenceWithoutCredentials(t *testing.T) {
	b, m, _ := fixture(t)
	preparedFixture(t, b, m, "base", "attempt", "failed")
	r := b.records["base"]
	r.Spec.Password = "DO_NOT_EXPORT_PASSWORD"
	r.Spec.StartupScript.Content = "DO_NOT_EXPORT_SCRIPT"
	r.Delivery = &DeliveryStatus{Stage: "expired_before_exec", Cause: "EHOSTUNREACH", Attempts: 9, Expired: true}
	for suffix, body := range map[string]string{"run.log": "native start completed\nnative stop completed\n", "exit": "0\n", "preparation.log": strings.Repeat("x", 32<<10) + "error: service failed\n"} {
		if err := os.WriteFile(b.artifact("base", suffix), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := b.PreparationDiagnostic(t.Context(), "base", "attempt")
	if err != nil {
		t.Fatal(err)
	}
	if d.Cause != "EHOSTUNREACH" || d.Attempts != 9 || d.RunnerExit != "0\n" || len(d.GuestServiceLog) > 16<<10 || !strings.HasSuffix(d.GuestServiceLog, "error: service failed\n") {
		t.Fatal(d)
	}
	encoded, _ := json.Marshal(d)
	if strings.Contains(string(encoded), "DO_NOT_EXPORT") {
		t.Fatal("exported private spec")
	}
	if _, err := b.PreparationDiagnostic(t.Context(), "base", "wrong"); err == nil {
		t.Fatal("accepted wrong identity")
	}
	if err := b.archivePreparationLogs("base", "attempt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.dir, "preparation-retries", "attempt.preparation.log")); err != nil {
		t.Fatal("service log lost on retry", err)
	}
	var props map[string]any
	if err := json.Unmarshal(b.properties["base"], &props); err != nil {
		t.Fatal(err)
	}
	props["job"] = map[string]string{"id": "accepted"}
	b.properties["base"], _ = json.Marshal(props)
	if _, err := b.PreparationDiagnostic(t.Context(), "base", "attempt"); err == nil {
		t.Fatal("read accepted job as preparation")
	}
}

func TestPreparationDiagnosticRejectsSymlinkLogs(t *testing.T) {
	b, m, _ := fixture(t)
	preparedFixture(t, b, m, "base", "attempt", "failed")
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("DO_NOT_READ"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, b.artifact("base", "run.log")); err != nil {
		t.Fatal(err)
	}
	d, err := b.PreparationDiagnostic(t.Context(), "base", "attempt")
	if err != nil || d.RunnerLog != "" || len(d.ReadErrors) == 0 {
		t.Fatal(d, err)
	}
}
