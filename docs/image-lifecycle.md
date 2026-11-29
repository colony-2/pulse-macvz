# Immutable image generations

macOS and Linux use the same lifecycle: a prepared, cleanly stopped base is
published once, then every accepted launch gets a private copy-on-write clone.
Slots are logical concurrency reservations. There are no new suspended templates
or idle running workers. macOS Docker companions are cold-cloned on demand too.

```mermaid
flowchart LR
    Registry[Digest-pinned registry images] --> Build[Independent CLI builder]
    Build --> Validate[Disposable cold-boot validation]
    Validate --> Current[Atomic current manifest]
    Current --> Pin[Admission pins one generation]
    Pin --> Clone[Fresh private clone and guest identity]
    Clone --> Worker[c2j and health monitoring]
    Worker --> Logs[Retain logs and delete clone]
```

## Setup and upgrade

`pulse-macvz setup` publishes missing or incompatible images, or resumes its
interrupted candidate. When the configured images are already published it does
not reinstall tools. `upgrade` intentionally builds a new generation using the
selected c2j revision. Both work with the provider running or stopped. They do
not connect to the server, pause admission, drain jobs, or replace its runtime.

Each candidate uses a separate builder owner and a durable checkpoint under
`<vm-home>/images/<owner>/build.json`. One build at a time is allowed per owner;
the build lock is separate from the provider's admission lock. Repeat the same
command/options after interruption. After a validation failure, changed options
start a new candidate and leave the failed generation eligible for `clean`. The resolved c2j revision is checkpointed,
so a resumed build cannot silently switch revisions. Guest installation services
may continue after Ctrl-C; rerunning the CLI resumes observation and validation.
The serving provider never takes over image installation.

Preparation installs tools and capabilities. Disposable clones then verify cold
boot, guest delivery, installed c2j/helper, the ordinary user's Nix daemon access,
and c2j's health endpoint using a synthetic lease and a loopback fixture. Linux
KVM validation opens `/dev/kvm` and creates a VM as the ordinary job account.
Companion validation starts Docker and checks its daemon. No production lease is
used to validate an image. A failed candidate does not change current images.

## Publication and admission

The manifest at `<vm-home>/images/<owner>/current.json` maps logical base and
companion names to immutable VM names, UIDs, registry references and preparation
contracts. Publication writes and syncs the generation record, then atomically
renames a synced temporary current manifest and syncs its directory. A stale
publisher cannot overwrite a generation published since its build started.

Each admission selects and pins the entire manifest under a short filesystem
lock. The same selection covers primary and companion. Running jobs retain their
generation after publication. macOS gets a fresh ECID/MAC; Linux gets a fresh MAC
and systemd machine ID. Docker starts only when requested. The existing helper
records intent before executing the lease; an uncertain dispatch is observed,
never replayed. Provider restart adopts matching owned VMs and resumes health,
logging and cleanup. Generation identity is retained in launch history/logs.

Capacity configuration and server resource limits remain in force. There is no
new cross-process builder scheduling. A builder may have to wait for a physical
macOS position while jobs run. Publishing does not hot-reload the server's flags:
change its capacity/base selection by restarting with the intended configuration.

## Fault isolation and cleanup

Local reconciliation continues independently of reverse connections and retries
errors with backoff up to five minutes. Three failed starts before worker handoff
quarantine that base in its generation. `GetCapabilities` returns an authoritative
catalog without quarantined entries, and admission checks the same fence.
Docker failures quarantine Docker separately, preserving plain-job eligibility.
Accepted jobs and logs remain available. After cooldown, a bounded disposable
cold-boot probe can restore the base; it never carries a production lease.
Known native permission failures withdraw the affected OS; host disk exhaustion
withdraws all bases. Recovery probes share a one-at-a-time pool budget. Unknown
SSH or job errors are not treated as proof of a host-wide fault.
A new generation has separate recovery state. Host permission failures still
require the host to permit the operation; repeatedly rebuilding images is not a
repair for host policy.

`pulse-macvz clean --dry-run` reports unused generations. `clean` removes only
unreferenced, stopped images with matching ownership markers/UIDs. Current
images, active builds, recovery probes and launch pins are protected under the
same transaction lock as admission/publication. Logs are not image cleanup
inputs. Legacy templates are not selected for new jobs. `clean --legacy` removes
unreferenced legacy templates/bases as a one-time migration step; it requires
this owner’s server to be stopped because old binaries can still select them. There is no automatic image garbage collection.

## Download recovery

Digest-pinned Cirrus Labs images come from `ghcr.io/cirruslabs`: macOS Tahoe,
macOS Sequoia and Ubuntu. Registry format identifiers still mention Tart; no
Tart executable is involved. The unpacked registry cache remains under `cache/`.
Compressed layers and partial transfers live under `downloads/`, keyed by SHA256.

Interrupted transfers resume with HTTP Range. A registry ignoring Range restarts
only that layer. Compressed digests and uncompressed disk digests are verified
before use; corrupt partials are discarded. Per-digest locks prevent competing
pulls or cleanup from corrupting a transfer. Progress separates reused bytes,
new transfer throughput/ETA and extraction. ETA excludes guest installation.
`clean --downloads` additionally removes inactive complete and partial download
blobs; `--dry-run` applies to both. Removing those blobs does not remove prepared
images, but a later uncached import will download them again.

Cold boot removes dependence on encrypted saved VM state. Locked-host and
reboot/login behavior still require host qualification; this does not claim
Virtualization.framework works before login or override host sleep/privacy policy.

See [qualification results and commands](cold-lifecycle-qualification.md) for
measured cold-start timings and remaining host-specific checks.
