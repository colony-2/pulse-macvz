package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/sys/unix"
)

func cachedBlob(ctx context.Context, cache string, ref name.Digest, desc v1.Descriptor, progress *transferCounter) (*os.File, error) {
	return downloadBlob(ctx, cache, desc, progress, func(ctx context.Context, offset int64) (*http.Response, error) {
		auth, err := authn.DefaultKeychain.Resolve(ref.Context())
		if err != nil {
			return nil, err
		}
		tr, err := transport.NewWithContext(ctx, ref.Registry, auth, remote.DefaultTransport, []string{ref.Context().Scope("pull")})
		if err != nil {
			return nil, err
		}
		url := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", ref.Registry.Scheme(), ref.RegistryStr(), ref.RepositoryStr(), desc.Digest)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept-Encoding", "identity")
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		return (&http.Client{Transport: tr}).Do(req)
	})
}

// downloadBlob never trusts partial bytes until the complete digest is checked.
// Reopen/hash after restart rather than persisting opaque hash state.
func downloadBlob(ctx context.Context, cache string, desc v1.Descriptor, progress *transferCounter, get func(context.Context, int64) (*http.Response, error)) (*os.File, error) {
	if desc.Digest.Algorithm != "sha256" || len(desc.Digest.Hex) != 64 || desc.Size <= 0 {
		return nil, errors.New("invalid blob descriptor")
	}
	if _, err := hex.DecodeString(desc.Digest.Hex); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(cache, desc.Digest.Hex)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	for {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	verify := func(f *os.File) bool {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		return err == nil && n == desc.Size && hex.EncodeToString(h.Sum(nil)) == desc.Digest.Hex
	}
	if f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0); err == nil {
		if verify(f) {
			f.Seek(0, io.SeekStart)
			progress.current += desc.Size
			progress.reused += desc.Size
			progress.report("cached_layer")
			return f, nil
		}
		f.Close()
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	partial := path + ".partial"
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	complete := false
	defer func() {
		if !complete {
			f.Sync()
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("download cache entry is not regular")
	}
	offset := st.Size()
	if offset > desc.Size {
		if err := f.Truncate(0); err != nil {
			return nil, err
		}
		offset = 0
	}
	if offset < desc.Size {
		response, err := get(ctx, offset)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		switch response.StatusCode {
		case http.StatusPartialContent:
			expected := fmt.Sprintf("bytes %d-%d/%d", offset, desc.Size-1, desc.Size)
			if response.Header.Get("Content-Range") != expected {
				return nil, errors.New("invalid resumed download Content-Range")
			}
		case http.StatusOK:
			// Registry ignored Range: retain other complete layers, restart this one.
			if err := f.Truncate(0); err != nil {
				return nil, err
			}
			offset = 0
		default:
			return nil, fmt.Errorf("download blob: HTTP %d", response.StatusCode)
		}
		if response.ContentLength >= 0 && response.ContentLength != desc.Size-offset {
			return nil, errors.New("download size differs from manifest")
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
		progress.current += offset
		progress.reused += offset
		progress.report("resuming")
		reader := &countReader{reader: io.LimitReader(response.Body, desc.Size-offset+1), transfer: progress}
		n, err := io.Copy(f, reader)
		if err != nil {
			return nil, err
		}
		if n != desc.Size-offset {
			return nil, io.ErrUnexpectedEOF
		}
	} else {
		progress.current += offset
		progress.reused += offset
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !verify(f) {
		// Do not poison every future retry with a corrupted prefix.
		f.Truncate(0)
		return nil, errors.New("image layer digest mismatch; discarded corrupt partial")
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := os.Rename(partial, path); err != nil {
		return nil, err
	}
	dir, err := os.Open(cache)
	if err != nil {
		return nil, err
	}
	err = dir.Sync()
	dir.Close()
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	complete = true
	return f, nil
}
