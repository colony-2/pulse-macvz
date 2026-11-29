package image

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type CacheRemoval struct {
	Name    string
	Removed bool
	Busy    bool
}

// CleanDownloads removes only inactive digest-addressed cache data. Lock files
// remain: unlinking a lock could create two independently locked writers.
func CleanDownloads(ctx context.Context, root string, dry bool) ([]CacheRemoval, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CacheRemoval
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		name := entry.Name()
		key := strings.TrimSuffix(name, ".partial")
		if len(key) != 64 || entry.IsDir() {
			continue
		}
		if _, err := hex.DecodeString(key); err != nil {
			continue
		}
		lock, err := os.OpenFile(filepath.Join(root, key+".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return out, err
		}
		r := CacheRemoval{Name: name}
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			r.Busy = true
		} else if err != nil {
			lock.Close()
			return out, err
		} else if !dry {
			err = os.Remove(filepath.Join(root, name))
			if err != nil && !os.IsNotExist(err) {
				lock.Close()
				return out, err
			}
			r.Removed = true
		}
		lock.Close()
		out = append(out, r)
	}
	return out, nil
}
