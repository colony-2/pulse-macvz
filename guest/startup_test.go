package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/guest/logstore"
)

func TestStartupLookupFailureHasJournalAndAcknowledgment(t *testing.T) {
	dir := t.TempDir()
	e := Envelope{Version: 1, LaunchID: "lookup", Process: Process{Command: []string{"missing-command"}, Env: map[string]string{"PATH": dir}, Stdin: "PRIVATE-LEASE"}}
	code, err := execute(e, dir, uint32(os.Getuid()), uint32(os.Getgid()))
	if err == nil || code != -1 {
		t.Fatal(code, err)
	}
	text := string(captured(t, dir, e.LaunchID))
	if !strings.Contains(text, "resolve worker executable") || strings.Contains(text, "PRIVATE-LEASE") {
		t.Fatal(text)
	}
	m, err := logstore.Load(logstore.Dir(filepath.Join(dir, "logs"), e.LaunchID), e.LaunchID)
	if err != nil || m.ExitCode == nil || *m.ExitCode != -1 {
		t.Fatal(m, err)
	}
	ack, _ := json.Marshal(logstore.Request{LaunchID: e.LaunchID, Offset: m.End})
	if err := ackLogs(dir, bytes.NewReader(ack)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	waitLogAck(dir, time.Second)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("acknowledged failure still waited")
	}
}
func TestServiceFailureBeforeExecutionSurvivesUnreadableEnvelope(t *testing.T) {
	dir := t.TempDir()
	e := Envelope{Version: 1, LaunchID: "bad-queue", Process: Process{Command: []string{"c2j"}}}
	data, _ := json.Marshal(e)
	if err := ingest(dir, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "launch.json"), []byte("broken"), 0600)
	serviceStage(dir, "initialize guest service")
	serviceFailure(dir, "validate launch envelope")
	var out bytes.Buffer
	if err := readLogs(dir, strings.NewReader(`{"launch_id":"bad-queue"}`), &out); err != nil {
		t.Fatal(err)
	}
	var page logstore.Page
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if !page.Manifest.Closed || page.Manifest.ExitCode == nil || *page.Manifest.ExitCode != -1 {
		t.Fatal(page)
	}
	text := string(captured(t, dir, e.LaunchID))
	if !strings.Contains(text, "validate launch envelope") || !strings.Contains(text, "initialize guest service") {
		t.Fatal(text)
	}
	if err := readLogs(dir, strings.NewReader(`{"launch_id":"different"}`), &out); err == nil {
		t.Fatal("cross-launch read")
	}
	ack, _ := json.Marshal(logstore.Request{LaunchID: e.LaunchID, Offset: page.Manifest.End})
	if err := ackLogs(dir, bytes.NewReader(ack)); err != nil {
		t.Fatal(err)
	}
}
func TestImmediateWorkerFailurePreservesBothStreamsAndStartup(t *testing.T) {
	dir := t.TempDir()
	serviceStage(dir, "execute worker")
	e := Envelope{Version: 1, LaunchID: "quick", Process: Process{Command: []string{"/bin/sh", "-c", "printf LAST-STDOUT; printf LAST-STDERR >&2; exit 7"}, WorkingDir: dir}}
	code, err := execute(e, dir, uint32(os.Getuid()), uint32(os.Getgid()))
	text := string(captured(t, dir, e.LaunchID))
	if err != nil || code != 7 || !strings.Contains(text, "LAST-STDOUT") || !strings.Contains(text, "LAST-STDERR") || !strings.Contains(text, "start worker process") {
		t.Fatal(code, err, text)
	}
}
