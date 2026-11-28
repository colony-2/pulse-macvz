package servercli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func discoverControl(o serverOptions) (controlEndpoint, bool, error) {
	dir := controlDirectory(o)
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return controlEndpoint{}, false, nil
	} else if err != nil {
		return controlEndpoint{}, false, err
	}
	if err := privateControlDirectory(dir); err != nil {
		return controlEndpoint{}, false, err
	}
	lock, err := controlLock(dir)
	if err == nil {
		defer lock.Close()
		var old maintenanceRecord
		if err := readControlJSON(filepath.Join(dir, "operation.json"), &old); err == nil && (old.Snapshot.State == "running" || old.Snapshot.State == "interrupted") {
			return controlEndpoint{}, false, fmt.Errorf("online %s %s was interrupted; start this pool's server to resume it", old.Request.Kind, old.Request.ID)
		} else if err != nil && !os.IsNotExist(err) {
			return controlEndpoint{}, false, err
		} else if err == nil && old.Snapshot.State == "failed" {
			return controlEndpoint{}, false, fmt.Errorf("online %s %s failed; start this pool's server, then rerun setup/upgrade to repair it and reopen admissions", old.Request.Kind, old.Request.ID)
		}
		return controlEndpoint{}, false, nil
	}
	if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
		return controlEndpoint{}, false, err
	}
	var ep controlEndpoint
	if err := readControlJSON(filepath.Join(dir, "endpoint.json"), &ep); err != nil {
		return ep, true, fmt.Errorf("server owns the pool but its control endpoint is unavailable; retry shortly: %w", err)
	}
	host, port, err := net.SplitHostPort(ep.Address)
	n, parseErr := strconv.Atoi(port)
	if err != nil || parseErr != nil || host != "127.0.0.1" || n < 1 || n > 65535 || ep.Version != 1 || len(ep.Token) != 48 {
		return ep, true, errors.New("invalid local server control endpoint")
	}
	return ep, true, nil
}

func controlCall(ctx context.Context, client *http.Client, ep controlEndpoint, method, path string, body any, out any) error {
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+ep.Address+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("server maintenance: %s", strings.TrimSpace(string(data)))
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid maintenance response")
	}
	return nil
}

func requestOnlineMaintenance(ctx context.Context, o serverOptions, kind string, explicit map[string]string) (bool, error) {
	ep, found, err := discoverControl(o)
	if err != nil || !found {
		return found, err
	}
	flags := map[string]string{}
	if _, ok := explicit["config"]; ok {
		for key, value := range o.flags {
			if onlinePoolFlag(key) {
				flags[key] = value
			}
		}
	}
	for key, value := range explicit {
		switch key {
		case "config", "progress", "owner", "vm-home", "backend":
			continue
		}
		if !onlinePoolFlag(key) {
			return true, fmt.Errorf("--%s requires a server restart; online maintenance changes pool preparation options", key)
		}
		// Use resolved absolute paths rather than client-relative paths.
		if value2, ok := o.flags[key]; ok {
			value = value2
		}
		flags[key] = value
	}
	id, err := randomControlID()
	if err != nil {
		return true, err
	}
	req := maintenanceRequest{ID: id, Kind: kind, Owner: o.owner, Home: o.vmHome, Flags: flags}
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var state maintenanceSnapshot
	if err := controlCall(ctx, client, ep, http.MethodPost, "/maintenance", req, &state); err != nil {
		return true, fmt.Errorf("%w; the request may have reached the server; repeat the command to attach, not to run a second controller", err)
	}
	fmt.Fprintf(o.log, "Following server-owned %s %s; Ctrl-C detaches without cancelling maintenance.\n", kind, state.ID)
	reporter := newPreparationReporter(o.log, o.progressMode)
	revision := uint64(0)
	lastMessages := []string(nil)
	first := true
	for {
		if first || state.Revision != revision {
			// Messages are a bounded rolling suffix. Find their overlap to avoid replay
			// on each poll, including when an old prefix has been discarded.
			overlap := 0
			for n := min(len(lastMessages), len(state.Messages)); n > 0; n-- {
				same := true
				for i := 0; i < n; i++ {
					if lastMessages[len(lastMessages)-n+i] != state.Messages[i] {
						same = false
						break
					}
				}
				if same {
					overlap = n
					break
				}
			}
			for _, message := range state.Messages[overlap:] {
				reporter.frame = nil
				fmt.Fprintln(o.log, cleanProgressText(message))
			}
			lastMessages = append([]string(nil), state.Messages...)
			if state.Rows != nil {
				rows := make([]progressRow, len(state.Rows))
				for i, row := range state.Rows {
					rows[i] = progressRow{row.Section, row.Name, row.Phase, row.Detail}
				}
				if err := reporter.render(o.log, rows, state.Elapsed, first || state.State != "running"); err != nil {
					return true, err
				}
			}
			revision = state.Revision
			first = false
		}
		switch state.State {
		case "complete":
			return true, nil
		case "failed":
			return true, errors.New(state.Error)
		case "interrupted":
			return true, errors.New("server stopped during maintenance; restart it and repeat this command to resume monitoring")
		case "running":
		default:
			return true, errors.New("invalid maintenance state")
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, fmt.Errorf("detached; server-owned %s %s continues: %w", kind, state.ID, ctx.Err())
		case <-timer.C:
		}
		if err := controlCall(ctx, client, ep, http.MethodGet, "/maintenance?id="+state.ID, nil, &state); err != nil {
			return true, fmt.Errorf("lost maintenance monitoring: %w; the operation remains owned by the server; repeat the command to attach", err)
		}
	}
}
