package provider

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/pulse-macvz/internal/backend"
)

func TestColdValidationRequiresExecutableHealthCapability(t *testing.T) {
	for _, tt := range []struct {
		name, help string
		exit       int
		want       bool
	}{
		{"supported", "--health-port int", 0, true},
		{"old release", "--lease-file string", 0, false},
		{"help failed", "--health-port int", 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "c2j")
			body := "#!/bin/sh\nprintf '%s\\n' " + shell(tt.help) + "\nexit "
			if tt.exit == 0 {
				body += "0\n"
			} else {
				body += "1\n"
			}
			if err := os.WriteFile(binary, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", "set -eu\n"+coldHealthCapabilityCheck(binary)+"echo HEALTH_CHECK_CAN_START\n")
			out, err := cmd.CombinedOutput()
			if (err == nil) != tt.want || strings.Contains(string(out), "HEALTH_CHECK_CAN_START") != tt.want {
				t.Fatal(string(out), err)
			}
			if !tt.want {
				events := []backend.Event{{Payload: string(out)}}
				if !strings.Contains(ColdValidationFailure(events).Error(), "--c2j-version main") {
					t.Fatal(string(out))
				}
				if passed, _ := ColdValidationReceipt(events); passed {
					t.Fatal("unsupported worker accepted")
				}
			}
		})
	}
}

func TestColdValidationExplainsLegacyUnknownHealthFlag(t *testing.T) {
	err := ColdValidationFailure([]backend.Event{{Payload: "Error: unknown flag: --health-port\nPULSE_VALIDATION_EXIT=1\n"}})
	if !strings.Contains(err.Error(), "latest means latest release") {
		t.Fatal(err)
	}
}
