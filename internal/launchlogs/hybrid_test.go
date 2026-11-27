package launchlogs

import (
	"context"
	"errors"
	"hash/crc32"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/pulse-macvz/guest/logstore"
	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/launchhistory"
	"github.com/colony-2/pulse-macvz/internal/provider"
	api "github.com/colony-2/pulse-provider-api"
)

func workerPage(start uint64, text string, closed bool) logstore.Page {
	f := logstore.Frame{Offset: start, Data: []byte(text), CRC: crc32.ChecksumIEEE([]byte(text)), Timestamp: time.Now().UTC(), Sequence: start + 1}
	code := 7
	return logstore.Page{Manifest: logstore.Manifest{Version: 1, LaunchID: "launch", End: start + uint64(len(text)), Closed: closed, ExitCode: &code}, Frames: []logstore.Frame{f}, Next: start + uint64(len(text))}
}
func allOutput(t *testing.T, a *Archive) (string, logstore.Manifest) {
	t.Helper()
	var text string
	var offset uint64
	for {
		p, err := logstore.Read(a.root, "launch", offset)
		if err != nil || p.Gap {
			t.Fatal(p, err)
		}
		for _, f := range p.Frames {
			text += string(f.Data)
		}
		offset = p.Next
		if offset == p.Manifest.End {
			return text, p.Manifest
		}
	}
}
func TestHybridRestartGuestCursorAckAndExistingRetrieval(t *testing.T) {
	b := &archiveBackend{page: workerPage(0, "WORKER-A\n", false)}
	a := testArchive(t, b)
	target := provider.LogTarget{LaunchID: "launch", Name: "vm", UID: "identity", Phase: "active"}
	a.collect(t.Context(), target)
	before, m := allOutput(t, a)
	if m.Hybrid.GuestOffset != 9 || m.End <= 9 || m.Closed {
		t.Fatal(m)
	}
	reopened := testArchive(t, b)
	reopened.root = a.root
	b.page = workerPage(9, "WORKER-B\n", true)
	reopened.collect(t.Context(), target)
	text, m := allOutput(t, reopened)
	if !strings.HasPrefix(text, before) || strings.Count(text, "launch=\"launch\"") != 1 || strings.Count(text, "WORKER-A") != 1 || strings.Count(text, "WORKER-B") != 1 || !strings.Contains(text, "worker exit status=7") || m.Closed {
		t.Fatal(text, m)
	}
	if len(b.offsets) != 2 || b.offsets[0] != 0 || b.offsets[1] != 9 || len(b.acks) != 1 || b.acks[0] != 18 {
		t.Fatal(b.offsets, b.acks)
	}
	// Restart between a durable tail and cleanup repeats only its guest acknowledgment.
	reopened2 := testArchive(t, b)
	reopened2.root = a.root
	target.Phase = "done"
	reopened2.collect(t.Context(), target)
	text, m = allOutput(t, reopened2)
	if !m.Closed || m.Lost || strings.Count(text, "WORKER-B") != 1 || strings.Count(text, "cleanup observed") != 1 || b.acks[len(b.acks)-1] != 18 {
		t.Fatal(text, m)
	}
	// Existing public retrieval pages system and guest records with one cursor.
	q := api.LaunchLogRequest{LaunchID: "launch", PageSize: 1}
	var seq uint64
	var apiText string
	for {
		r, err := reopened2.GetLaunchLog(t.Context(), q)
		if err != nil || r.Incomplete || !r.Finalized {
			t.Fatal(r, err)
		}
		for _, record := range r.Records {
			if record.Sequence <= seq {
				t.Fatal("sequence regression")
			}
			seq = record.Sequence
			apiText += string(record.Data)
		}
		if !r.HasMore {
			break
		}
		q.PageToken = r.NextPageToken
	}
	if apiText != text {
		t.Fatal("CLI/archive and API differ")
	}
}
func TestHybridFailureIncludesRunnerEvidenceAndFinalizes(t *testing.T) {
	b := &archiveBackend{getErr: &backend.Error{Code: 404}}
	a := testArchive(t, b)
	code := 1
	now := time.Now().UTC()
	if err := launchhistory.Save(a.root, launchhistory.Record{LaunchID: "launch", VMUID: "identity", VMName: "vm", SubmittedAt: &now, ObservedAt: &now, CleanupObservedAt: &now, Phase: "done", Runtime: &launchhistory.RuntimeObservation{RunnerExit: &code, RunnerLog: "VZ runner: restore failed"}}); err != nil {
		t.Fatal(err)
	}
	targets := a.historyTargets(nil)
	if len(targets) != 1 {
		t.Fatal(targets)
	}
	a.collect(t.Context(), targets[0])
	text, m := allOutput(t, a)
	for _, want := range []string{"VM runner exit status=1", "restore failed", "capture interrupted", "VM stopped or no longer available", "worker exit status=unknown", "cleanup observed"} {
		if !strings.Contains(text, want) {
			t.Fatal(text, want)
		}
	}
	if !m.Closed || !m.Lost || m.Interrupted || len(b.offsets) != 0 {
		t.Fatal(m, b.offsets)
	}
	r, err := a.GetLaunchLog(t.Context(), api.LaunchLogRequest{LaunchID: "launch"})
	if err != nil || !r.Finalized || !r.Incomplete {
		t.Fatal(r, err)
	}
	if targets := a.historyTargets(nil); len(targets) != 0 {
		t.Fatal("revisited final archive")
	}
}
func TestHybridTransientFailureRecoversAndDoesNotRepeat(t *testing.T) {
	b := &archiveBackend{err: context.DeadlineExceeded}
	a := testArchive(t, b)
	target := provider.LogTarget{LaunchID: "launch", Name: "vm", UID: "identity", Phase: "active"}
	a.collect(t.Context(), target)
	a.collect(t.Context(), target)
	text, m := allOutput(t, a)
	if m.Closed || m.Lost || strings.Count(text, "timed out") != 1 {
		t.Fatal(text, m)
	}
	b.err = nil
	b.page = workerPage(0, "RECOVERED\n", true)
	a.collect(t.Context(), target)
	text, m = allOutput(t, a)
	if !strings.Contains(text, "connection recovered") || !strings.Contains(text, "RECOVERED") || m.Lost {
		t.Fatal(text, m)
	}
}
func TestHistoryRetentionDoesNotRecreateExpiredArchive(t *testing.T) {
	a := testArchive(t, &archiveBackend{})
	now := time.Now().UTC()
	if err := launchhistory.Save(a.root, launchhistory.Record{LaunchID: "launch", VMUID: "identity", VMName: "vm", SubmittedAt: &now, LogsExpired: true}); err != nil {
		t.Fatal(err)
	}
	if got := a.historyTargets(nil); len(got) != 0 {
		t.Fatal(got)
	}
}
func TestCancelledCollectorDoesNotMarkInterruption(t *testing.T) {
	b := &archiveBackend{err: context.Canceled}
	a := testArchive(t, b)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a.collect(ctx, provider.LogTarget{LaunchID: "launch", Name: "vm", UID: "identity", Phase: "active"})
	_, m := allOutput(t, a)
	if m.Closed || m.Lost || m.Interrupted || m.Hybrid.Failure != "" {
		t.Fatal(m)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("fixture")
	}
}

func TestHybridZeroOutputSuccessfulWorker(t *testing.T) {
	code := 0
	b := &archiveBackend{page: logstore.Page{Manifest: logstore.Manifest{Version: 1, LaunchID: "launch", Closed: true, ExitCode: &code}}}
	a := testArchive(t, b)
	a.collect(t.Context(), provider.LogTarget{LaunchID: "launch", Name: "vm", UID: "identity", Phase: "done"})
	text, m := allOutput(t, a)
	if !m.Closed || m.Lost || m.End == 0 || !strings.Contains(text, "worker exit status=0") || !strings.Contains(text, "cleanup observed") {
		t.Fatal(text, m)
	}
}

func TestHybridStartupSurvivesRestartCleanupAndPrecedesWorker(t *testing.T) {
	b := &archiveBackend{page: workerPage(0, "WORKER\n", false)}
	a := testArchive(t, b)
	if err := launchhistory.SaveStartup(a.root, "launch", "bootstrap", []byte("BOOT-OUT\nBOOT-ERR\n"), false); err != nil {
		t.Fatal(err)
	}
	target := provider.LogTarget{LaunchID: "launch", Name: "vm", UID: "identity", Phase: "active"}
	a.collect(t.Context(), target)
	text, _ := allOutput(t, a)
	if strings.Index(text, "BOOT-ERR") > strings.Index(text, "WORKER\n") {
		t.Fatal(text)
	}
	if err := launchhistory.SaveStartup(a.root, "launch", "bootstrap", []byte("BOOT-OUT\nBOOT-ERR\nBOOT-EXIT 7\n"), false); err != nil {
		t.Fatal(err)
	}
	if err := launchhistory.SaveStartup(a.root, "launch", "handoff", []byte("HANDOFF-ERR\n"), true); err != nil {
		t.Fatal(err)
	}
	reopened := testArchive(t, b)
	reopened.root = a.root
	target.Phase = "done"
	b.getErr = &backend.Error{Code: 404}
	reopened.collect(t.Context(), target)
	text, m := allOutput(t, reopened)
	for _, want := range []string{"BOOT-OUT", "BOOT-ERR", "BOOT-EXIT 7", "HANDOFF-ERR", "WORKER\n"} {
		if strings.Count(text, want) != 1 {
			t.Fatal(want, text)
		}
	}
	if !m.Closed || m.Hybrid.BootstrapOffset != uint64(len("BOOT-OUT\nBOOT-ERR\nBOOT-EXIT 7\n")) || m.Hybrid.HandoffOffset != 12 {
		t.Fatal(m.Hybrid, m)
	}
}
