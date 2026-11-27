package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/colony-2/pulse-macvz/guest/logstore"
)

const serviceLimit = 32 << 10

// Service diagnostics use fixed stage names, never envelope values or raw
// errors. They exist before executable lookup and the worker output pipes.
func serviceStage(dir, stage string) {
	f, err := os.OpenFile(filepath.Join(dir, "startup.events"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() < serviceLimit {
		fmt.Fprintf(f, "[pulse guest %s] %s\n", time.Now().UTC().Format(time.RFC3339Nano), stage)
		_ = f.Sync()
	}
}
func serviceOutput(dir string, dst io.Writer) bool {
	f, err := os.Open(filepath.Join(dir, "startup.events"))
	if err != nil {
		return false
	}
	defer f.Close()
	_, _ = io.Copy(dst, io.LimitReader(f, serviceLimit+256))
	return true
}

// The immutable ingest identity permits recovery of diagnostics even if the
// queued envelope is unreadable. It is not an execution receipt or replay fence.
func logIdentity(dir string) ([]byte, error) {
	id, err := os.ReadFile(filepath.Join(dir, "intent"))
	if os.IsNotExist(err) {
		id, err = os.ReadFile(filepath.Join(dir, "launch-id"))
	}
	if err == nil && !launchPattern.Match(id) {
		return nil, invalid
	}
	return id, err
}
func serviceFailure(dir, stage string) {
	serviceStage(dir, "startup failed: "+stage)
	id, err := logIdentity(dir)
	if err != nil {
		return
	}
	root := filepath.Join(dir, "logs")
	// Never replace a worker journal, including an interrupted/open one.
	if _, err := logstore.Load(logstore.Dir(root, string(id)), string(id)); !os.IsNotExist(err) {
		return
	}
	log := logstore.New(root, string(id), 16, 3, true)
	serviceOutput(dir, log)
	fmt.Fprintln(log, "[pulse guest] worker did not start; exit status=-1")
	log.SetExitCode(-1)
	log.Close()
	_ = writeAtomic(dir, "complete", []byte("-1"))
}
