package launchlogs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/colony-2/pulse-macvz/guest/logstore"
	"github.com/colony-2/pulse-macvz/internal/launchhistory"
	"github.com/colony-2/pulse-macvz/internal/provider"
	"golang.org/x/crypto/ssh"
)

// Every append commits the guest cursor and system-event checkpoints in the
// same manifest as the combined byte cursor. Restart never interprets inserted
// provider bytes as offsets in the guest journal.
type hybridBatch struct {
	m      logstore.Manifest
	frames []logstore.Frame
}

func (b *hybridBatch) data(data []byte, stamp time.Time) {
	if stamp.IsZero() {
		stamp = time.Now().UTC()
	}
	for len(data) > 0 {
		n := min(len(data), logstore.Chunk)
		b.m.Hybrid.Sequence++
		f := logstore.Frame{Offset: b.m.End, Sequence: b.m.Hybrid.Sequence, Timestamp: stamp, Data: append([]byte(nil), data[:n]...)}
		f.CRC = crc32.ChecksumIEEE(f.Data)
		b.frames = append(b.frames, f)
		b.m.End += uint64(n)
		data = data[n:]
	}
}
func (b *hybridBatch) system(message string) {
	now := time.Now().UTC()
	b.data([]byte(fmt.Sprintf("\n[pulse %s] %s\n", now.Format(time.RFC3339Nano), message)), now)
}
func (a *Archive) commitBatch(b *hybridBatch) error {
	return logstore.Mirror(a.root, b.m.LaunchID, logstore.Page{Manifest: b.m, Frames: b.frames, Next: b.m.End}, *a.config.Compress)
}
func exitText(code *int) string {
	if code == nil {
		return "unknown"
	}
	return fmt.Sprint(*code)
}
func captureError(err error) string {
	var command *ssh.ExitError
	switch {
	case errors.Is(err, provider.ErrLogsGone):
		return "VM stopped or no longer available"
	case errors.Is(err, provider.ErrLogsUnavailable):
		return "guest logging helper unavailable (prepared image needs upgrade)"
	case errors.Is(err, logstore.ErrJournal):
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "guest log read timed out; retrying"
	case errors.As(err, &command):
		return fmt.Sprintf("guest logging command exit status=%d; retrying", command.ExitStatus())
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "guest log connection: network unreachable; retrying"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "guest log connection refused; retrying"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "guest log connection: permission denied; retrying"
	default:
		return "guest log connection/read failed; retrying"
	}
}
func (a *Archive) collectHybrid(ctx context.Context, t provider.LogTarget, m logstore.Manifest) error {
	b := hybridBatch{m: m}
	if b.m.Version == 0 {
		b.m = logstore.Manifest{Version: 1, LaunchID: t.LaunchID}
	}
	history, _ := launchhistory.Read(a.root, t.LaunchID)
	if b.m.Hybrid == nil {
		b.m.Hybrid = &logstore.Hybrid{GuestOffset: b.m.End, Sequence: b.m.End}
		if b.m.End > 0 {
			b.system("provider resumed collection of an existing worker stream")
		}
		version := "unknown"
		if history.C2J != nil {
			version = history.C2J.Version + " (" + history.C2J.Revision + ")"
		}
		submitted := "unknown"
		if history.SubmittedAt != nil {
			submitted = history.SubmittedAt.Format(time.RFC3339Nano)
		}
		b.system(fmt.Sprintf("launch=%q tenant=%q job=%q VM=%q base=%q c2j=%q submitted=%s", t.LaunchID, t.Job.TenantID, t.Job.JobID, t.Name, history.Base, version, submitted))
		if history.Generation != "" {
			b.system(fmt.Sprintf("image generation=%q", history.Generation))
		}
	}
	h := b.m.Hybrid
	if h.Phase != t.Phase {
		h.Phase = t.Phase
		b.system("launch phase=" + safePhase(t.Phase))
	}
	// A durable public snapshot survives VM deletion. Hash it to avoid repeating
	// unchanged status on every poll or after a provider restart.
	runtimeRaw, _ := json.Marshal(history.Runtime)
	runtimeSum := sha256.Sum256(runtimeRaw)
	signature := hex.EncodeToString(runtimeSum[:])
	if history.Runtime != nil && signature != h.Observation {
		h.Observation = signature
		r := history.Runtime
		if d := r.Delivery; d != nil {
			b.system(fmt.Sprintf("guest startup delivery: stage=%q cause=%q attempts=%d", d.Stage, d.Cause, d.Attempts))
		}
		if r.RunnerExit != nil {
			b.system("VM runner exit status=" + exitText(r.RunnerExit))
		}
		if r.RunnerLog != "" {
			for _, line := range strings.Split(strings.TrimSpace(r.RunnerLog), "\n") {
				b.system(fmt.Sprintf("VM runner: %q", line))
			}
		}
	}
	// These private snapshots survive VM deletion. Their cursors commit with
	// the combined stream, independently of the guest worker journal.
	for _, source := range []struct {
		name   string
		offset *uint64
	}{
		{"bootstrap", &h.BootstrapOffset}, {"handoff", &h.HandoffOffset},
	} {
		f, err := os.Open(launchhistory.StartupPath(a.root, t.LaunchID, source.name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.Seek(int64(*source.offset), io.SeekStart)
		var data []byte
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(f, launchhistory.StartupLimit+128))
		}
		f.Close()
		if err != nil {
			return err
		}
		if len(data) > 0 {
			b.system("guest " + source.name + " output:")
			b.data(data, time.Time{})
			*source.offset += uint64(len(data))
			if *source.offset > launchhistory.StartupLimit {
				b.m.Lost = true
			}
		}
	}
	if len(b.frames) > 0 {
		if err := a.commitBatch(&b); err != nil {
			return err
		}
		b.frames = nil
	}
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if h.GuestClosed {
		// A crash after committing the tail but before acknowledgment is recoverable.
		_ = a.provider.AckLogs(short, t, h.GuestOffset)
	}
	if !h.GuestClosed && h.Failure == "" {
		for i := 0; i < 16; i++ {
			page, err := a.provider.Logs(short, t, h.GuestOffset)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				reason := captureError(err)
				terminal := errors.Is(err, provider.ErrLogsGone) || errors.Is(err, provider.ErrLogsUnavailable) || errors.Is(err, logstore.ErrJournal)
				if terminal {
					h.Failure = reason
					b.m.Lost = true
					b.system("worker log capture interrupted: " + reason)
				} else if h.LastError != reason {
					h.LastError = reason
					b.system(reason)
				}
				if len(b.frames) > 0 {
					if err := a.commitBatch(&b); err != nil {
						return err
					}
					b.frames = nil
				}
				break
			}
			if page.Pending {
				break
			}
			if h.LastError != "" {
				h.LastError = ""
				b.system("worker log connection recovered")
			}
			if page.Gap || page.Manifest.Lost {
				if !b.m.Lost {
					b.system("worker output has a gap or reported capture loss")
				}
				b.m.Lost = true
			}
			for _, f := range page.Frames {
				b.data(f.Data, f.Timestamp)
			}
			h.GuestOffset = page.Next
			if page.Manifest.Closed && page.Next == page.Manifest.End {
				h.GuestClosed = true
				b.m.ExitCode = page.Manifest.ExitCode
				b.system("worker output complete; worker exit status=" + exitText(b.m.ExitCode))
			}
			if err := a.commitBatch(&b); err != nil {
				return err
			}
			b.frames = nil
			if h.GuestClosed {
				_ = a.provider.AckLogs(short, t, h.GuestOffset)
				break
			}
			if len(page.Frames) == 0 || page.Next == page.Manifest.End {
				break
			}
		}
	}
	if t.Phase == "done" || history.CleanupObservedAt != nil {
		if !h.GuestClosed && h.Failure == "" {
			h.Failure = "VM cleanup observed before the worker log ended"
			b.m.Lost = true
			b.system("worker log capture interrupted: " + h.Failure)
		}
		if history.Health != nil {
			b.system(fmt.Sprintf("last worker health: status=%q reason=%q failures=%d", history.Health.Status, history.Health.Reason, history.Health.Failures))
		}
		b.system("launch cleanup observed; worker exit status=" + exitText(b.m.ExitCode))
		b.m.Closed = true
		return a.commitBatch(&b)
	}
	return nil
}

// Finished launches may disappear between polls or while the provider is down.
// Their independently retained history must still produce a useful launch log.
func (a *Archive) historyTargets(targets []provider.LogTarget) []provider.LogTarget {
	seen := map[string]bool{}
	for _, t := range targets {
		seen[t.LaunchID] = true
	}
	entries, _ := os.ReadDir(filepath.Join(a.root, "history"))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := launchhistory.ReadJSON(filepath.Join(a.root, "history", e.Name()))
		if err != nil {
			continue
		}
		var r launchhistory.Record
		if json.Unmarshal(raw, &r) != nil || r.Version != 1 || r.LogsExpired || r.LaunchID == "" || seen[r.LaunchID] || r.VMUID == "" {
			continue
		}
		if r.SubmittedAt == nil || time.Since(*r.SubmittedAt) > a.config.MaxAge {
			continue
		}
		if m, err := logstore.Load(logstore.Dir(a.root, r.LaunchID), r.LaunchID); err == nil && (m.Closed || m.Interrupted) {
			continue
		}
		// These records are absent from a successful provider inventory. Finish
		// their streams even if the last saved history preceded cleanup.
		targets = append(targets, provider.LogTarget{LaunchID: r.LaunchID, Name: r.VMName, UID: r.VMUID, Phase: "done"})
		targets[len(targets)-1].Job.TenantID = r.Tenant
		targets[len(targets)-1].Job.JobID = r.JobID
	}
	return targets
}
func (a *Archive) finishMissing(id string) {
	m, err := logstore.Load(logstore.Dir(a.root, id), id)
	if err != nil || m.Closed || m.Interrupted {
		return
	}
	if m.Hybrid == nil {
		a.fail(id, provider.ErrLogsGone)
		return
	}
	b := hybridBatch{m: m}
	b.m.Lost = b.m.Lost || !m.Hybrid.GuestClosed
	b.system("launch no longer present in provider inventory; worker exit status=" + exitText(m.ExitCode))
	b.m.Closed = true
	if err := a.commitBatch(&b); err != nil {
		a.fail(id, logstore.ErrJournal)
	}
}
