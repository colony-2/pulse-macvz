package servercli

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"time"

	macvz "github.com/colony-2/pulse-macvz"
	"github.com/colony-2/pulse-macvz/internal/generations"
)

type preparationDiagnosticReader interface {
	PreparationDiagnostics(context.Context) ([]macvz.PreparationDiagnostic, error)
}

func reportPreparationFailure(ctx context.Context, o serverOptions, r preparationDiagnosticReader, id, current string, cause error) {
	items, err := r.PreparationDiagnostics(ctx)
	if err != nil {
		fmt.Fprintf(o.log, "Could not collect preparation diagnostics: %s\n", statusText(err.Error()))
		return
	}
	now := time.Now().UTC()
	report := struct {
		Observed                  time.Time
		Candidate, Serving, Error string
		Images                    []macvz.PreparationDiagnostic
	}{now, id, current, cause.Error(), items}
	path := filepath.Join(generations.New(o.vmHome, o.owner).Root, "diagnostics", id+"-"+now.Format("20060102T150405.000000000")+".json")
	fmt.Fprintln(o.log, "\nImage preparation failure details:")
	for _, d := range items {
		printPreparationDiagnostic(o.log, d)
	}
	if len(items) == 0 {
		fmt.Fprintf(o.log, "  %s\n", statusText(cause.Error()))
	}
	if err := generations.Write(path, report); err != nil {
		fmt.Fprintf(o.log, "Could not save diagnostics: %s\n", statusText(err.Error()))
	} else {
		fmt.Fprintf(o.log, "Diagnostic report: %s\n", path)
	}
	if current != "" {
		fmt.Fprintf(o.log, "Serving generation %s is unchanged.\n", current)
	} else {
		fmt.Fprintln(o.log, "No generation has been published yet.")
	}
	fmt.Fprintln(o.log, "Keep the pool and download cache. Resolve the reported cause, then rerun the same setup/upgrade command for a fresh bounded retry.")
}

func printPreparationDiagnostic(w io.Writer, d macvz.PreparationDiagnostic) {
	label := d.Base
	if label == "" {
		label = d.Name
	}
	fmt.Fprintf(w, "  %s: %s; replacements=%d/2\n    VM=%s UID=%s\n", statusText(label), statusText(d.Phase), d.Replacements, statusText(d.Name), statusText(d.UID))
	if d.Stage != "" {
		fmt.Fprintf(w, "    startup delivery: stage=%s cause=%s attempts=%d execution-may-have-started=%t\n", statusText(d.Stage), statusText(d.Cause), d.Attempts, d.ExecutionPossible)
	}
	if d.RunnerExit != "" {
		fmt.Fprintf(w, "    runner exit=%s (runner shutdown status, not guest preparation result)\n", statusText(strings.TrimSpace(d.RunnerExit)))
	}
	if d.ObserverError != "" {
		fmt.Fprintf(w, "    guest observation: %s\n", statusText(d.ObserverError))
	}
	printDiagnosticTail(w, "runner", d.RunnerLog)
	printDiagnosticTail(w, "guest output", d.GuestOutput)
	printDiagnosticTail(w, "guest service log", d.GuestServiceLog)
	if d.GuestOutput == "" && !d.ExecutionPossible && d.Stage != "" {
		fmt.Fprintln(w, "    No guest output; startup delivery did not reach guest execution.")
	}
	if d.MAC != "" {
		fmt.Fprintf(w, "    network: VM MAC=%s DHCP IP=%s\n", statusText(d.MAC), statusText(d.IP))
	}
	if d.ARP != "" {
		fmt.Fprintf(w, "    host ARP: %s\n", statusText(strings.TrimSpace(d.ARP)))
		fields := strings.Fields(d.ARP)
		for i, f := range fields {
			if f != "at" || i+1 >= len(fields) {
				continue
			}
			expected, e1 := net.ParseMAC(d.MAC)
			actual, e2 := net.ParseMAC(fields[i+1])
			if e1 == nil && e2 == nil && expected.String() != actual.String() {
				fmt.Fprintln(w, "    DHCP/ARP mismatch: this IP maps to a different MAC. Check for an address conflict or stale host network state before retrying.")
			}
		}
	}
	if strings.Contains(d.RunnerLog, "Unable to access security information") {
		fmt.Fprintln(w, "    Next: check the runner user's GUI login/keychain state; VZ could not access host security information. Rebuilding the image will not unlock it.")
	} else if !d.ExecutionPossible && (d.Cause == "EHOSTUNREACH" || d.Cause == "ENETUNREACH" || d.Cause == "permission_denied") {
		fmt.Fprintln(w, "    Next: check host routing and Local Network permission for the runner's launch context.")
	} else if !d.ExecutionPossible && d.Cause == "ECONNREFUSED" {
		fmt.Fprintln(w, "    Next: check guest SSH readiness and whether DHCP/ARP identify the intended VM; no guest command was delivered.")
	}
	for _, e := range d.ReadErrors {
		fmt.Fprintf(w, "    evidence unavailable: %s\n", statusText(e))
	}
}

func printDiagnosticTail(w io.Writer, label, data string) {
	lines := strings.Split(strings.TrimSpace(data), "\n")
	if data == "" {
		return
	}
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	fmt.Fprintf(w, "    %s (last lines):\n", label)
	for _, line := range lines {
		if len(line) > 1000 {
			line = line[:1000] + " [truncated]"
		}
		fmt.Fprintf(w, "      %s\n", statusText(line))
	}
}
