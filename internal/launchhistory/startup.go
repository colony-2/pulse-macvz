package launchhistory

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/colony-2/pulse-macvz/guest/logstore"
)

// Startup output is a bounded private spool, retained with the combined log.
// It contains command output only, never the script, envelope, or environment.
// A snapshot is atomic so the collector can checkpoint offsets across restarts.
const StartupLimit = 1 << 20
const startupTruncated = "\n[pulse] startup output truncated at 1 MiB\n"

func StartupPath(root, id, source string) string {
	return filepath.Join(logstore.Dir(root, id), source+".raw")
}

func SaveStartup(root, id, source string, data []byte, appendOutput bool) error {
	if id == "" || (source != "bootstrap" && source != "handoff") {
		return ErrIdentity
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	h, err := Read(root, id)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if h.LogsExpired {
		return nil
	}
	dir := logstore.Dir(root, id)
	if m, err := logstore.Load(dir, id); err == nil && (m.Closed || m.Interrupted) {
		return nil
	}
	old, err := os.ReadFile(StartupPath(root, id, source))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if appendOutput {
		data = append(old, data...)
	}
	if len(data) > StartupLimit {
		data = append(append([]byte(nil), data[:StartupLimit]...), []byte(startupTruncated)...)
	}
	if len(data) == 0 || bytes.Equal(old, data) {
		return nil
	}
	return logstore.Atomic(dir, source+".raw", data)
}

// SnapshotStartup is called only after the source VM's scope and UID match.
// Copy before deleting the VM, including launches that finish between polls.
func SnapshotStartup(root, id, name string) error {
	f, err := os.Open(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("startup spool is not regular")
	}
	data, err := io.ReadAll(io.LimitReader(f, StartupLimit+1))
	if err != nil {
		return err
	}
	return SaveStartup(root, id, "bootstrap", data, false)
}
