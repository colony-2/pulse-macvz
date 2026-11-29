package provider

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"github.com/colony-2/pulse-macvz/internal/generations"
	"github.com/colony-2/pulse-macvz/internal/launchhistory"
)

// Only positive native evidence widens a fence to the host. Guest package/job
// errors and generic SSH timeouts must not be promoted into host-wide failures.
func hostFault(err error, runnerLog, os string) (key, reason string) {
	text := strings.ToLower(runnerLog)
	if errors.Is(err, syscall.ENOSPC) || strings.Contains(text, "no space left on device") {
		return "@host:all", "host storage exhausted; free host disk space; readiness will be probed after cooldown"
	}
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || strings.Contains(text, "permission denied") || strings.Contains(text, "operation not permitted") {
		return "@host:" + os, "host native VM permission unavailable; check host authorization; readiness will be probed after cooldown"
	}
	return "", ""
}
func (p *Provider) coldFailure(ctx context.Context, pair *PairRecord, reason string, dispatchErr error) error {
	runnerLog := ""
	if r := p.Store.data.Records[pair.LaunchID]; r != nil {
		if h, e := launchhistory.Read(launchhistory.Root(p.Config), r.LaunchID); e == nil && h.VMUID == r.UID && h.Runtime != nil && h.Runtime.RunnerExit != nil && *h.Runtime.RunnerExit != 0 {
			runnerLog = h.Runtime.RunnerLog
		}
	}
	key, hostReason := hostFault(dispatchErr, runnerLog, pair.Primary.OS)
	if key != "" {
		reason = hostReason
	} else {
		key = pair.Base
		if pair.DockerRequested {
			key += ":docker"
		}
	}
	return p.Catalog.Fail(ctx, pair.Generation, key, pair.LaunchID, reason)
}
func (p *Provider) recoveryProbeBusy() (bool, error) {
	all, err := p.Catalog.Recoveries()
	if err != nil {
		return true, err
	}
	for _, r := range all {
		if r.ProbeName != "" {
			return true, nil
		}
	}
	return false, nil
}
func hostRecoveryKeys(os string) []string { return []string{"@host:all", "@host:" + os} }
func (p *Provider) coldHostBlocked(m generations.Manifest, os string) (string, error) {
	for _, key := range hostRecoveryKeys(os) {
		r, err := p.Catalog.Recovery(m.ID, key)
		if err != nil {
			return "", err
		}
		if r.Failures >= 3 {
			return r.Reason, nil
		}
	}
	return "", nil
}
