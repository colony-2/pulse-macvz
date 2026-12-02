package local

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"golang.org/x/sys/unix"
)

// PreparationDiagnostic is read-only and restricted to this owner's unused
// builders. Reading logs cannot start a VM or replay guest work.
func (b *Client) PreparationDiagnostic(ctx context.Context, name, uid string) (backend.PreparationDiagnostic, error) {
	if err := b.mu.LockContext(ctx); err != nil {
		return backend.PreparationDiagnostic{}, err
	}
	defer b.mu.Unlock()
	d := backend.PreparationDiagnostic{Name: name, UID: uid}
	if _, err := b.preparationIdentity(name, uid); err != nil {
		return d, err
	}
	r := b.records[name]
	d.MAC = r.MAC
	if r.Delivery != nil {
		d.Stage, d.Cause, d.Attempts, d.ExecutionPossible = r.Delivery.Stage, r.Delivery.Cause, r.Delivery.Attempts, r.Delivery.ExecutionPossible
	}
	if s := b.basePreparations[name]; s != nil && s.uid == uid && s.err != nil {
		d.ObserverError = s.err.Error()
	}
	var retry preparationRetries
	if data, err := privateFile(filepath.Join(b.dir, "preparation-retries", name+".json")); err == nil && json.Unmarshal(data, &retry) == nil {
		d.Replacements = retry.Count
	}
	for _, item := range []struct {
		suffix string
		out    *string
	}{{"run.log", &d.RunnerLog}, {"events", &d.GuestOutput}, {"exit", &d.RunnerExit}, {"preparation.log", &d.GuestServiceLog}} {
		data, err := preparationLogTail(b.artifact(name, item.suffix), 16<<10)
		if err != nil && !os.IsNotExist(err) {
			d.ReadErrors = append(d.ReadErrors, item.suffix+": "+err.Error())
		}
		*item.out = string(data)
	}
	if network, ok := b.native.(interface {
		PreparationNetwork(context.Context, string) (string, string, error)
	}); ok {
		ip, arp, err := network.PreparationNetwork(ctx, name)
		d.IP, d.ARP = ip, arp
		if err != nil {
			d.ReadErrors = append(d.ReadErrors, "network: "+err.Error())
		}
	}
	return d, nil
}

func preparationLogTail(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular log file")
	}
	if info.Size() > limit {
		if _, err = f.Seek(-limit, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, limit))
}
