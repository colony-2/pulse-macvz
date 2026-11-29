package image

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func TestDownloadSurvivesInterruptionAndResumes(t *testing.T) {
	cache := t.TempDir()
	data := bytes.Repeat([]byte("immutable blob"), 1024)
	desc := v1.Descriptor{Digest: digestBytes(data), Size: int64(len(data))}
	partial := len(data) / 3
	first := func(_ context.Context, offset int64) (*http.Response, error) {
		if offset != 0 {
			t.Fatal(offset)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, ContentLength: desc.Size, Body: io.NopCloser(bytes.NewReader(data[:partial]))}, nil
	}
	counter := func() *transferCounter { return &transferCounter{ctx: t.Context(), total: desc.Size} }
	if _, err := downloadBlob(t.Context(), cache, desc, counter(), first); err == nil {
		t.Fatal("short transfer succeeded")
	}
	// Fresh invocation: only persisted bytes are available, not any reader/hash state.
	second := func(_ context.Context, offset int64) (*http.Response, error) {
		if offset != int64(partial) {
			t.Fatalf("did not resume: %d", offset)
		}
		return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data))}}, ContentLength: desc.Size - offset, Body: io.NopCloser(bytes.NewReader(data[offset:]))}, nil
	}
	f, err := downloadBlob(t.Context(), cache, desc, counter(), second)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("resumed blob differs")
	}
	f, err = downloadBlob(t.Context(), cache, desc, counter(), func(context.Context, int64) (*http.Response, error) {
		t.Fatal("downloaded verified cache hit")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
func TestResumeIgnoredRangeAndCorruptPrefix(t *testing.T) {
	for _, kind := range []string{"ignored", "corrupt", "bad-range"} {
		t.Run(kind, func(t *testing.T) {
			data := []byte("the entire verified blob")
			desc := v1.Descriptor{Digest: digestBytes(data), Size: int64(len(data))}
			cache := t.TempDir()
			prefix := data[:5]
			if kind == "corrupt" {
				prefix = []byte("wrong")
			}
			path := filepath.Join(cache, desc.Digest.Hex+".partial")
			if err := os.WriteFile(path, prefix, 0600); err != nil {
				t.Fatal(err)
			}
			get := func(_ context.Context, offset int64) (*http.Response, error) {
				r := &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data))}}, ContentLength: int64(len(data)) - offset, Body: io.NopCloser(bytes.NewReader(data[offset:]))}
				if kind == "ignored" {
					r.StatusCode = 200
					r.ContentLength = int64(len(data))
					r.Body = io.NopCloser(bytes.NewReader(data))
				}
				if kind == "bad-range" {
					r.Header.Set("Content-Range", "bytes 0-22/23")
				}
				return r, nil
			}
			f, err := downloadBlob(t.Context(), cache, desc, &transferCounter{ctx: t.Context(), total: desc.Size}, get)
			if kind == "ignored" {
				if err != nil {
					t.Fatal(err)
				}
				f.Close()
			} else if err == nil {
				f.Close()
				t.Fatal("invalid data accepted")
			}
			if kind == "corrupt" {
				st, err := os.Stat(path)
				if err != nil || st.Size() != 0 {
					t.Fatal("poisoned partial retained", err)
				}
			}
		})
	}
}

// A process killed during an HTTP body copy leaves reusable bytes, not merely
// an in-memory retry buffer. Its released flock also permits the next process.
func TestDownloadProcessDeath(t *testing.T) {
	data := bytes.Repeat([]byte("persistent bytes"), 8192)
	desc := v1.Descriptor{Digest: digestBytes(data), Size: int64(len(data))}
	if cache := os.Getenv("PULSE_DOWNLOAD_CRASH_TEST"); cache != "" {
		_, _ = downloadBlob(context.Background(), cache, desc, &transferCounter{ctx: context.Background(), total: desc.Size}, func(context.Context, int64) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, ContentLength: desc.Size, Body: &crashBody{data: data[:len(data)/3], marker: filepath.Join(cache, "copied")}}, nil
		})
		os.Exit(9)
	}
	cache := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDownloadProcessDeath$")
	cmd.Env = append(os.Environ(), "PULSE_DOWNLOAD_CRASH_TEST="+cache)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(cache, "copied")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not copy bytes")
		}
		time.Sleep(10 * time.Millisecond)
	}
	items, err := CleanDownloads(t.Context(), cache, false)
	if err != nil || len(items) != 1 || !items[0].Busy {
		t.Fatal("clean did not protect active partial", items, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	f, err := downloadBlob(t.Context(), cache, desc, &transferCounter{ctx: t.Context(), total: desc.Size}, func(_ context.Context, offset int64) (*http.Response, error) {
		if offset != int64(len(data)/3) {
			t.Fatalf("lost partial after process death: %d", offset)
		}
		return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data))}}, ContentLength: desc.Size - offset, Body: io.NopCloser(bytes.NewReader(data[offset:]))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if !bytes.Equal(got, data) {
		t.Fatal("resumed bytes differ")
	}
}

type crashBody struct {
	data   []byte
	marker string
}

func (r *crashBody) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	_ = os.WriteFile(r.marker, []byte("ready"), 0600)
	for {
		time.Sleep(time.Hour)
	}
}
func (*crashBody) Close() error { return nil }
