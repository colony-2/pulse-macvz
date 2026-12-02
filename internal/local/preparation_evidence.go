package local

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Called after the unused builder and its delivery worker have stopped, while
// holding b.mu. Retry and rollback must not erase the reason preparation failed.
func (b *Client) archivePreparationLogs(name, uid string) error {
	if _, err := b.preparationIdentity(name, uid); err != nil {
		return err
	}
	dir := filepath.Join(b.dir, "preparation-retries")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, suffix := range []string{"events", "run.log", "exit", "preparation.log"} {
		f, err := os.OpenFile(b.artifact(name, suffix), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return fmt.Errorf("preparation evidence must be a regular file: %s", suffix)
		}
		const limit = 1 << 20
		var prefix []byte
		if info.Size() > limit {
			if _, err = f.Seek(-limit, io.SeekEnd); err != nil {
				f.Close()
				return err
			}
			prefix = []byte("[earlier preparation output omitted; retaining final 1 MiB]\n")
		}
		data, err := io.ReadAll(io.LimitReader(f, limit))
		f.Close()
		if err != nil {
			return err
		}
		if err = atomicPrivateFile(filepath.Join(dir, uid+"."+suffix), append(prefix, data...)); err != nil {
			return err
		}
	}
	return nil
}
