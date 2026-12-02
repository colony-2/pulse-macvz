# Provider server CLI

`pulse-macvz server` is a Cobra command using the published
`github.com/colony-2/pulse-provider-api/plugin` SDK. It defaults to **outbound**
mode and the **VZ** backend. The Go library remains available; this
command owns transport and reconciliation when used as the standalone host.

Long flags use `--full-name`; short aliases use one character, such as
`-m outbound`, `-b vz`, `-l 4`, or `-h`. Run `pulse-macvz server --help` for all
options. All commands share a versioned JSON configuration file; transport
uses the published SDK unchanged.

## Embed setup and upgrade in Pulse

Import the public `cli` package and attach fresh commands to your Cobra tree:

```go
import (
    providercli "github.com/colony-2/pulse-macvz/cli"
    "github.com/spf13/cobra"
)

func addProviderCommands(root *cobra.Command) {
    vz := &cobra.Command{Use: "vz", Short: "Manage local VM capacity"}
    vz.AddCommand(providercli.NewSetupCommand(), providercli.NewUpgradeCommand())
    root.AddCommand(vz)
}
```

This exposes `pulse vz setup` and `pulse vz upgrade` with the same flags,
configuration loading/saving, validation, progress display, and lifecycle as
the standalone commands. No option definitions or preparation logic need to be
copied. `cli.NewCommand(version)` also constructs the complete standalone CLI.

Commands inherit the parent's context, output streams, version, and ordinary
Cobra persistent hooks. Execute the root with a signal-cancelled context for
Ctrl-C handling. Parent persistent flags are not read from or written to the
provider configuration. Provider flags are local to these commands; `--config`
selects the provider configuration, defaulting to `~/.pulse/vz/provider.json`.

Use the same `--owner`, storage paths, and capacity settings as Pulse's runtime;
embedding does not automatically read Pulse's own runtime configuration. The
default owner remains `server`. Image builds run independently of the controller;
there is no requirement to stop or drain it.

If the current executable is the VZ runner, keep `macvz.RunnerMain()` at the start
of `main`, before Cobra or other application initialization, and build/sign the
host executable with its virtualization entitlement. Alternatively, pass
`--runner` pointing to an installed signed runner. Embedding commands does not
change the VZ signing or Local Network permission requirements.

## Install and prepare

Build and install in Go's normal binary directory (`go env GOBIN`, or the
first `GOPATH` entry's `bin` directory):

```sh
make install
# Put the Go binary directory on PATH, then run from any directory:
pulse-macvz setup --owner production --macos-capacity 2 --linux-capacity 4 \
  --collector pulse.example.com:8443 \
  --tls-ca /etc/pulse/ca.pem --tls-cert /etc/pulse/worker.pem \
  --tls-key /etc/pulse/worker.key
pulse-macvz server
```

Inspect the pool while its controller is running:

```sh
pulse-macvz status
pulse-macvz status --json
pulse-macvz images
pulse-macvz images --json
```

Status reads the selected owner's VM metadata and native running/suspended state
without opening a controller, contacting guests, reconciling, or saving settings.
Use `--owner`, `--vm-home`, or `--config` to select a different pool. The table
includes configured slots without VMs, idle allocations, assigned jobs, and
published cold bases. Its c2j version column describes the assigned job VM or
currently published source, including the short commit when known. Tenant,
job ID, and launch ID remain separate columns; JobDB instance remains available
in JSON. The `images` command shows the detailed inventory, grouping slot VMs,
base images, and other cached images/templates separately, with VM identities,
creation times, and startup delivery information. Both commands' `--json` output
retains the full structured snapshot for automation.
`ready (cold clone)` means a published source is available; no VM runs until
admission. `idle` describes an unassigned legacy warm worker during migration. `assigned` means a job is attached. Startup
delivery describes dispatch of the guest script, not progress of the job itself.

Each VM detail includes its installed c2j version and seven-character commit.
Preparation records the actual binary version and resolved build revision in
`pulse.c2j.json` beside the VM disk; clones retain that metadata. It remains
readable when a VM is stopped or suspended. JSON retains the full recorded
revision. Older images without this metadata show `unknown`: status never wakes
them or substitutes today's configured version. New preparation records both
fields; existing images can acquire their binary version on their next normal
startup through the updated provider. A release version alone does not establish
its commit, so older images may still show an unknown commit until rebuilt.

“Last recorded submission” is the creation time of the newest surviving job
record for that slot. Deleted job records and declined submissions are not
included in this slot snapshot, so an empty timestamp means unknown, not “never used.” The
snapshot is observational: phases may lag reconciliation, and in-memory download
progress is not visible. `cli.NewStatusCommand()` exposes the same read-only
command for embedding in Pulse. `cli.NewImagesCommand()` exposes the separate
read-only image inventory.

### Launch history and worker logs

```sh
pulse-macvz launches
pulse-macvz launches --tenant c2 --since 24h --limit 20
pulse-macvz launches --job JOB_ID --json
pulse-macvz launches show LAUNCH_ID
pulse-macvz launches show LAUNCH_ID --json
pulse-macvz launches health LAUNCH_ID
pulse-macvz launches health LAUNCH_ID --json
pulse-macvz logs LAUNCH_ID
pulse-macvz logs LAUNCH_ID --follow
pulse-macvz logs LAUNCH_ID --offset 4096
```

These commands read host-side metadata and archives and can run alongside the
reverse provider. They do not acquire the controller lock, contact guests, change
configuration, or start VMs. Select the same `--owner`, `--vm-home`, `--config`,
and, when customized, `--log-directory` as the server.

`launches health LAUNCH_ID` probes a running c2j worker and shows its recorded
heartbeat status. See [worker health monitoring](worker-health.md) for startup
and failure windows, cleanup, restart behavior, and image compatibility.

`launches` shows submission time, tenant, job ID, c2j version/short commit, base,
log availability, and launch ID. Results are sorted by submission time, newest
first, with unknown times last. The default limit is 100; `--limit 0` shows all.
`--tenant` and `--job` match exactly. `--since` accepts an RFC3339 timestamp or
a nonnegative duration such as `24h`; records without submission time cannot
match this filter. `show` adds JobDB instance, slot, immutable VM identity, recorded
admission/phase, metadata observation and VM cleanup times, and log offsets.
VM cleanup and log closure do not establish job success or its exact finish time.

The provider snapshots public launch metadata when saving dispatch/admission and
reconciliation state, including the actual VM's c2j sidecar. Lightweight history
lives in `<log-directory>/<owner-scope>/history/` independently of VM deletion
and log byte/age retention. History is not currently expired automatically. It
contains no leases, SSH passwords, JobDB URLs, or worker command arguments, and
is never used to restore capacity or resubmit jobs. A history write failure is
reported as a warning and does not stop accepted work.

Existing archive identities and surviving VM records remain readable. Missing
historical submission times, image versions, or phases are shown as unknown;
archive update times are not substituted for launch times. Retention preserves
legacy archive identities in history before deleting their log files. The `status`
command remains a current slot snapshot rather than a historical last-use report.

`logs` prints a single combined log: `[pulse TIMESTAMP]` startup/lifecycle messages,
bootstrap/handoff stdout/stderr, guest service diagnostics, worker stdout/stderr,
and exit/cleanup details, including compressed rotated
segments. `--follow` (`-F`) waits for new bytes and exits when capture closes; Ctrl-C
stops waiting. The existing `--launch-id` (`-i`) form remains supported. `--offset`
is a raw-byte offset in the combined stream, not a line number. Missing or corrupt
archives are explicit errors; retention gaps and reported capture loss produce
warnings. Worker bytes are emitted unchanged. Provider lifecycle messages
are stored in the same stream; CLI usage/retention warnings go to stderr. A new
combined log with interrupted worker capture includes the reason, closes after
cleanup, and reports incomplete output. Historical worker-only interrupted logs
retain their original status. Worker exit status is distinct from VM runner exit
status, and either can be unknown when it was never observed.

Install the updated executable and restart the separate provider to persist the
new metadata for future launches. Older images need `upgrade` to install the
logging-capable guest helper; restarting the provider alone cannot add missing
guest capture or recover logs that were never collected.

`cli.NewLaunchesCommand()` (including `show`) and `cli.NewLogsCommand()` expose
these commands to embedding applications.

On Apple Silicon macOS, `make install` builds and signs `PulseProvider.app`
in that directory and installs `pulse-macvz` as a symlink to its executable.
It uses the signing policy described below. Other platforms get the cgo-free
CLI executable directly. To select a destination, use
`GOBIN="$HOME/.local/bin" make install`. For a custom app location, use
`scripts/build-server-app.sh /absolute/path/PulseProvider.app` instead.

The installed app contains one cgo-free executable. That same executable runs
Cobra commands, VM children, and the Go Docker bridge through private child
modes. It embeds the guest installation assets; production VZ operation needs
neither a source checkout, host Python, nor a second signed helper. Python in
the repository is for development and qualification tools only.
Keep the app bundle intact even when invoking its executable through a symlink.
Rebuilding with `build-server-app.sh` stages and verifies the entire signed app
before atomically replacing the installed bundle. A build/signing failure leaves
the installed app intact. Keep one installed production copy; development
verification uses a separate identity and persistent installation.

The build uses `PULSE_CODESIGN_IDENTITY` or selects a single Developer ID or
Apple Development identity; otherwise it falls back to ad-hoc signing. Use a
stable release identity for persistent Local Network consent and apply your
release notarization policy before distribution. `setup`/`upgrade` register the
app with LaunchServices when macOS Docker companions are configured. Run that
installation step from an ordinary terminal; the server does not re-register on
every startup. Allow macOS's Local Network prompt for Pulse Provider when it
first connects. See [VZ signing and qualification](vz-testing.md).

`setup` prepares missing/incompatible image generations; `upgrade` refreshes the
installed tools even when the current generation is usable. Both run directly
with the server up or down, save settings on success, and preserve accepted jobs.
They do not inherit unsaved options from a running server. Use the same owner,
VM home and configuration file. Collector credentials are unnecessary for builds.

Rerunning `setup` or `upgrade` explicitly means **try again**: each invocation
grants up to two replacements per failed preparation VM. Completed bases and
registry downloads are reused, and failure diagnostics are retained. The budget
does not reset during the command's reconcile loop, so a persistent failure ends
that invocation instead of rebuilding forever. Ordinary provider restarts and
background recovery do not grant a new preparation budget. No retry flag or
manual deletion of internal files is needed.

On failure, setup/upgrade prints evidence for every unfinished image: startup
delivery stage/cause and attempts, replacement count, runner exit status, bounded
runner/guest log tails, and available DHCP/ARP observations. Runner exit zero is
explicitly distinguished from successful guest preparation. Failed progress rows
retain their last observed stage and cause. The complete bounded report is saved
privately under `<vm-home>/images/<owner>/diagnostics/` and its exact path is
printed. Reports exclude native specs, credentials and accepted-job metadata;
guest log output is retained as diagnostic evidence. Guest service failure logs
are collected before replacing a builder and retained with its retry evidence.

Cold-image validation requires a c2j executable with `run with-lease --health-port`.
The default `--c2j-version latest` selects the latest GitHub release, not the main
branch. As of November 29, 2026, release `v0.0.125` resolves to `69c9d62` and lacks
this flag; use `--c2j-version main` (qualified at `5e673c7`) or an explicit
health-capable revision. Changing the selector after failed validation starts a
new candidate using the existing registry cache; no pool deletion is needed.

```sh
pulse-macvz upgrade --c2j-version main --timeout 2h
pulse-macvz clean --dry-run
pulse-macvz clean
# Optional removal of inactive compressed download cache/partials:
pulse-macvz clean --downloads --dry-run
# One-time legacy template cleanup, with this owner’s server stopped:
pulse-macvz clean --legacy --dry-run
```

A successful build atomically publishes `<vm-home>/images/<owner>/current.json`.
The provider reads and pins it on each admission. It cold-boots a private clone
with fresh guest identity; no per-slot suspended images or idle Linux allocations
are created. Old jobs and their logs remain associated with their original
generation. Publishing does not update a running server's capacity/auth flags.

Ctrl-C stops the CLI's build observation. Guest installation may continue under
launchd/systemd; repeat the same command/options to resume the durable candidate.
The previous current manifest remains usable until full validation succeeds.
Only one builder per owner is allowed; it does not hold the server's owner lock.
Build/validation failures never pause server admissions. The server does not
implicitly repair or finish interrupted image builds.

Progress lists bases, transfers, guest preparation and cold-clone validation.
Interactive terminals update changed lines; redirected output and `--progress
linear` produce ordinary log lines. Transfers report reused bytes, downloaded
bytes/total, throughput and rough download ETA. Installation and validation do not
have a reliable ETA. Partial downloads survive process death; completed and
resumed layers are verified before extraction.

Local cleanup and health monitoring continue across collector reconnects.
Repeated startup failures withdraw the affected base from capabilities while a
bounded recovery probe retries after cooldown. Occupied capacity alone does not
withdraw a base. `status`, `images`, `launches`, `logs` and health inspection remain
available. A running VM is not proof of a live JobDB job; terminal-job cancellation
still requires an authoritative lease/controller signal.

On hosts supporting nested virtualization, Linux ARM bases advertise `kvm` and
prepare ordinary-user KVM/networking access. Docker starts only when requested;
macOS uses its own Linux companion. Existing accepted jobs are never repaired in
place. Upgrade images to change their installed tools, and restart the provider
to change host code. No background service is installed by setup or upgrade.

See [immutable image lifecycle](image-lifecycle.md) for publication, retention,
download recovery and migration details. Legacy maintenance journals/templates
are retained as historical state; the server no longer executes that maintenance
protocol or selects suspended sources for new jobs.

All commands read `~/.pulse/vz/provider.json`, or `--config/-f PATH`. When the
default file does not exist, `~/.pulse/provider.json` is used with a stderr
warning. An invalid or unreadable new file never falls back. Explicit `--config`
disables fallback. Successful setup/upgrade saves to the new default location,
leaving the legacy file intact. Relative paths in a legacy file resolve against
its original directory. Unused old backend defaults are discarded when saving;
configurations selecting Tart or Orchard are rejected. Explicit flags
win over saved settings. `setup` and successful `upgrade` save effective settings
atomically with mode 0600; `server` does not rewrite them. The format is:

```json
{"version": 1, "flags": {"backend": "vz", "owner": "production", "macos-capacity": "2", "linux-capacity": "4"}}
```

Flag values are strings, using the same syntax as CLI arguments. Unknown options
and versions fail validation. Relative paths in the file resolve against its
directory; paths supplied on the command line resolve against the current
directory. Generated configurations save absolute paths. Credentials remain in
their certificate/key/token files; configuration stores those paths. A missing
default config is allowed; an explicitly named missing file is allowed only for
`setup`. An omitted `total-capacity` continues to follow macOS + Linux capacity.

For a bare executable, use `scripts/build-server.sh OUTPUT`. VZ requires Apple
Silicon macOS. `--runner /absolute/runner` remains available for embedding or
specialized installations, but is unnecessary with the bundled CLI.

## Outbound: provider connects to Pulse

```sh
pulse-macvz server \
  --collector pulse.example.com:8443 \
  --name mac-worker-01 \
  --tls-ca /etc/pulse/collector-ca.pem \
  --tls-cert /etc/pulse/mac-worker-01.pem \
  --tls-key /etc/pulse/mac-worker-01.key \
  --owner production \
  --macos-capacity 2 \
  --linux-capacity 4
```

The Pulse side must run the SDK's collector and authorize the client certificate
as `mac-worker-01`. `--name` defaults to `--owner`. The collector address is
`host:port`, not an HTTP URL. `--tls-server-name` defaults to the collector host;
set it explicitly when dialing an IP address for a DNS certificate.

Reverse authentication and transport are independently configurable:

| `--reverse-auth` | `--reverse-transport` | Credentials |
| --- | --- | --- |
| `mtls` (default) | `tls` (default) | `--tls-cert` and `--tls-key`; collector authorizes the certificate identity |
| `mutual-key` | `tls` | `--shared-key-file` or `--shared-key-env`; collector binds the same key to `--name` |
| `mutual-key` | `http` | Same shared-key options, over plaintext HTTP/2 |

TLS uses verified TLS 1.3, with system CA roots by default or `--tls-ca` for a
private CA. Shared-key TLS authenticates the collector certificate and uses the
SDK's mutual-key admission exchange; no client certificate is required. There
is no certificate-verification bypass. Plaintext `http` exposes credentials and
traffic; use it only on a trusted test connection. mTLS cannot use plaintext.

For shared-key TLS:

```sh
pulse-macvz server --collector pulse.example.net:8443 --name mac-worker-01 \
  --reverse-auth mutual-key --reverse-transport tls \
  --tls-ca /etc/pulse/ca.pem --shared-key-file /etc/pulse/provider.key
```

For plaintext testing with a key already supplied in the environment:

```sh
pulse-macvz server --collector 127.0.0.1:8080 --name mac-worker-01 \
  --reverse-auth mutual-key --reverse-transport http \
  --shared-key-env PULSE_PROVIDER_SHARED_KEY
```

Select exactly one shared-key source. A file contains one line: only its final
LF or CRLF is removed. Environment values are used exactly, including spaces.
Keys must be 1–4096 bytes with no embedded CR/LF. Configuration saves the file
path or environment variable name, never the key itself. These flags also work
with `setup` and `upgrade` for persisting server configuration. All TLS options
are rejected for plaintext, and client certificate/key flags require mTLS.

The provider opens no public listener. Use direct TCP or TCP passthrough; a normal
HTTP reverse proxy is not compatible. Both sides must select matching auth and
transport modes. Credential files are reloaded per connection attempt; restart
to force immediate rotation of an active session.

The root API and plugin SDK are pinned together at `2919f1ed5e42` (protocol
baseline 3); the Pulse collector/host must support the same baseline. Direct Go
callers now pass `api.SubmitOptions{}` and receive `(results, subscription, err)`.
Logging remains unsupported: without a listener, the subscription is nil; with
a listener, it is immediately complete with `source_unavailable` coverage for
all sources. This does not change admission results or start log readers.

Reverse mode keeps reconnecting until SIGINT/SIGTERM or cancellation of the host
context. There is no attempt or elapsed-time limit. It retries socket loss,
graceful collector shutdown/restart, authentication/protocol rejection,
session initialization errors. Credential files are reloaded
on each attempt, so replacing a key or certificate can recover a running server.
Invalid command-line/configuration options still fail validation before serving.

Local reconciliation and guest delivery errors do not terminate the reverse
session. Reconciliation has its own process-owned lifetime and backoff; accepted
jobs, listing and logs remain available. Repeated startup failures fence the
specific image/capability, while known native host failures fence the affected OS
or host storage. Disposable probes restore support after real readiness. An
uncertain command is never replayed. `setup`/`upgrade` can independently publish
replacement images while the provider continues serving.

Backoff uses [`cenkalti/backoff`](https://github.com/cenkalti/backoff), starting at
one second and doubling with 20% jitter. The actual wait is capped at **five
minutes**, including jitter. A session healthy for one minute resets the delay.
Use `--reconnect-initial-delay`, `--reconnect-max-delay`, and
`--reconnect-reset-after` to adjust these timings. Each retry prints its reason
and next delay to stderr. Cancellation interrupts the backoff immediately.

`--reconnect-attempts` is deprecated and ignored, including saved values of zero.
Old saved configurations that include this flag and the former default `30s`
cap adopt the new five-minute default. An explicit `--reconnect-max-delay` or a
different saved cap is retained. Setup/upgrade saves the migrated settings.

Reconnect never resends a submission or replaces the owning runtime. Local
cleanup and health monitoring continue during collector outages. Reconciliation
errors use a separate backoff capped at five minutes and cannot reset the reverse
connection's retry state.

## Capacity

| Flag | Default | Meaning |
| --- | --- | --- |
| `--macos-base` | `all` | Both `macos-26-arm64` and `macos-15-arm64`; accepts one name or a comma-separated selection |
| `--macos-capacity` | 2 | Total concurrent macOS job slots, limited to 0–2 |
| `--linux-capacity`, `-l` | 4 | Linux job VM slots; Docker starts inside the VM only when requested |
| `--macos-docker-capacity`, `-d` | -1 (all) | Slots per macOS version eligible for Docker; 0 disables it, a positive count limits eligibility |
| `--total-capacity`, `-c` | macOS + Linux | Shared job limit; explicitly setting 0 drains all capacity |

All macOS slots support ordinary and Docker-capable launches by default.
Only a launch carrying the `docker` capability starts a private Linux companion.
Linux workers warm with Docker software installed but its daemon and socket
stopped. A Docker request starts the daemon before admission; an ordinary
request receives no Docker environment variables. Preparation retains no lease:
the controller retries while the requested Docker environment becomes ready.

`--macos-docker-capacity 1` limits Docker eligibility to one template per version;
that template can also run an ordinary job. Companions and preparation builders
are not job slots. Each job VM uses 4 vCPU / 8 GiB; a macOS Docker companion uses
another 4 vCPU / 8 GiB while allocated.

Each selected macOS version has its own prepared base and suspended templates.
The running-job limits remain shared: the default creates two templates for
macOS 26 and two for macOS 15, but runs at most two macOS jobs in total. Setup
waits for every selected version's templates and the warm Linux workers,
without starting Docker. macOS templates remain suspended until requested. Pending template preparation may retire an idle
macOS Docker worker when both physical VM positions are occupied; accepted jobs
are preserved. Linux uses the library's pinned Ubuntu ARM64 base.
Set either OS capacity to 0 to disable it. Reduced capacity is reconciled without
terminating accepted work; it can take time to retire occupied allocations.

Existing saved configurations keep explicit settings, including the old
`--macos-docker-capacity 0`. To enable Docker eligibility for every macOS slot,
run setup/upgrade with `--macos-docker-capacity=-1`. Existing saved configurations
keep their explicit base selection. To add both
versions to an existing single-version setup, run:

```sh
pulse-macvz setup --macos-base all
```

Keep the same configuration file, owner and VM home as the serving controller.
When Pulse embeds the library, configure matching bases/slots in Pulse too;
Pulse does not automatically read the CLI's saved configuration. Base selectors
use advertised names (`macos-15*`, for example), not macOS point-version aliases.

macOS Docker requires a worker address reachable by its guests. The defaults are
`--docker-worker-address 192.168.64.1`, `--docker-port-min 45000`, and
`--docker-port-max 45099`. Reserve a separate port range for each owner using
companions on the same worker. Linux-only Docker needs no host bridge.

## Inbound: Pulse launches a local plugin process

```sh
pulse-macvz server --mode inbound --owner production
```

These are the executable arguments for the host's `plugin.Start` configuration,
not a standalone public TCP listener. The host creates the authenticated local
transport and parent-loss pipe. Invoke it through the SDK; running the command
alone lacks the required handshake. Do not pass outbound `--collector`, `--name`,
or `--tls-*` options in inbound mode. The host supplies its initialization name,
an absolute base directory, and an explicit child environment, including HOME and
PATH as needed. Provider configuration comes from the saved settings and CLI flags; `ConfigYAML`
must be empty or `{}`. Executor-environment overrides are rejected explicitly.

**Current upstream restriction:** the pinned SDK supports inbound `Start`/`Serve`
only on Linux. On macOS it returns `plugin: process safeguards unavailable on this
platform`, before constructing a provider. Thus inbound cannot yet run this local macOS VZ provider.
Use outbound on macOS. The requested Darwin safeguards work is tracked in the
`pulse-provider-api` cell as job `3MMBDIgfqQlxtJzTCnyTaSfHGrh`.

## Ownership, lifecycle, and diagnostics

`--owner` defaults to `server`; keep it stable across restarts. The default state
directory is `~/.pulse/vz/state/OWNER`, with `--state-dir` available to override
it. VM storage defaults to `~/.pulse/vz`; `--vm-home` overrides it. Existing
VZ data and ownership identities are unchanged. Relative paths and `~/` are
resolved before serving. Never run two controllers for the same home/owner scope.


The server constructs one owning runtime for its process lifetime. SDK sessions
borrow it after authentication; losing a session does not close it. Reconciliation
observes launches and retries cleanup independently of those sessions. It never
builds images. SIGINT/SIGTERM closes monitoring and the runtime while preserving
accepted VMs for adoption on restart. Inbound process transport cleanup remains
managed by the SDK and the dedicated CLI process.

`--rpc-concurrency` defaults to 4, `--max-message-bytes` to 16 MiB,
`--startup-timeout` to 30 seconds, and `--shutdown-timeout` to 5 seconds.
`--poll-interval` defaults to 2 seconds and `--bootstrap-timeout` to 45 minutes.
Image preparation happens only in the independent setup/upgrade builder, outside
the startup handshake.
Status/error output uses stderr; inbound stdout is reserved for the SDK handshake.

For sandbox permissions and VM/endpoint diagnostics, use [VZ testing](vz-testing.md).
Building/signing the CLI does not change sandbox permissions. macOS Docker
companions still require launchd job creation in addition to VZ/network access.

## Verification

```sh
go test -race ./internal/servercli
PULSE_TEST_SERVER_BINARY="$HOME/Applications/PulseProvider.app/Contents/MacOS/pulse-macvz" CGO_ENABLED=0 \
  go test ./internal/servercli -run '^TestLiveVZServer$' -v -count=1
```

The ordinary suite tests capacity/flag validation, lifecycle cleanup, and a real
SDK collector with temporary mutual-TLS certificates, provider API calls, and
forced transport loss/reconnection. The inbound subprocess test runs on Linux
and explicitly skips elsewhere due to the upstream restriction. The opt-in VZ
smoke test runs the signed CLI with a private home and zero capacity, verifies
registration/discovery/list and SIGTERM, and checks that no VMs were created.
It passed on this Apple Silicon host. This is not a replacement for the existing
VM lifecycle, JobDB, or Docker qualification suites.

Bootstrap output uses independent persisted cursors, so provider restarts do not
repeat captured startup bytes or mistake them for worker offsets. The host retains
up to 1 MiB per startup source per launch and reports truncation. Guest service
startup diagnostics require upgrading prepared images to the updated helper;
host-side bootstrap capture starts after restarting the updated provider. Neither
capture path replays a launch after an uncertain handoff.
