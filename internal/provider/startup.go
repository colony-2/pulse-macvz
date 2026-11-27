package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/colony-2/pulse-macvz/internal/guestconn"
	"github.com/colony-2/pulse-macvz/internal/launchhistory"
)

// Stage names are fixed strings. Never trace shell commands: handoff scripts
// contain the private launch envelope. Merging stderr here is safe for these
// text-only commands; management calls returning JSON keep separate streams.
const bootstrapTrace = `set +x
exec 2>&1
pulse_stage=initialization
pulse_shutdown=0
work=
pulse_bootstrap_exit() {
 code=$?
 trap - EXIT
 set +e
 echo "PULSE_BOOTSTRAP_EXIT status=$code stage=$pulse_stage"
 if [ -n "$work" ]; then rm -rf "$work"; fi
 if [ "$code" -ne 0 ]; then
  # Let SSH drain startup diagnostics before a failed restore powers off.
  sleep 3
  if [ "$pulse_shutdown" = 1 ]; then sudo -n /sbin/shutdown -h now; fi
 fi
 exit "$code"
}
trap pulse_bootstrap_exit EXIT
set -eu
`

func (p *Provider) handoffExec(ctx context.Context, pair *PairRecord, script string) ([]byte, error) {
	out, err := p.Backend.(dockerBackend).Exec(ctx, pair.Primary.Name, pair.PrimaryUID, []byte(bootstrapTrace+script))
	// Output remains available even after a failed SSH command. This is an
	// observational spool, not an admission receipt or permission to retry work.
	if p.Store.onSave == nil {
		return out, err
	}
	data := append([]byte(nil), out...)
	if errors.Is(err, guestconn.ErrOutputLimit) {
		data = append(data, []byte("\n[pulse] handoff output truncated at 1 MiB\n")...)
	}
	if err != nil {
		data = append(data, []byte("\n[pulse] handoff command failed or connection interrupted\n")...)
	}
	if e := launchhistory.SaveStartup(launchhistory.Root(p.Config), pair.LaunchID, "handoff", data, true); e != nil {
		slog.Warn("launch bootstrap output could not be saved", "launch_id", pair.LaunchID)
	}
	return out, err
}

// Keep formatting separate from the envelope-bearing body.
func bootstrapStage(stage string) string {
	return fmt.Sprintf("pulse_stage=%s\necho PULSE_BOOTSTRAP_STAGE_%s\n", stage, stage)
}
