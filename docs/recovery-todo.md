# Provider recovery TODO

## Unattended operation and rolling upgrades — 2026-11-28

Implemented in this working tree. Production has not been upgraded. Qualification
and remaining host-specific work are recorded separately below; historical
incident checklists are not a statement of current pool health.

### Implemented

- [x] Immutable, prepared, cleanly stopped macOS and Linux images; private
  copy-on-write cold clones on admission. Fresh ECID/MAC on macOS, MAC and machine
  ID on Linux. Logical slots; no new suspended templates or warm idle allocations.
- [x] On-demand Docker only when requested, including macOS Linux companions.
  Preserve KVM, GIC trapping, networking and user-supervision preparation.
- [x] Independent CLI setup/upgrade with durable build checkpoints and disposable
  cold validation. No maintenance RPC, runtime replacement or accepted-job drain.
- [x] Atomic synced manifest publication with compare-and-swap parent checking;
  durable launch pins under the same narrow lock used by clean. Running jobs and
  retried LaunchIDs retain their selected generation. Candidate records cannot
  change identity after registration. Failed validation leaves current unchanged.
- [x] Explicit `clean --dry-run`, generation/reference/UID/runner protection, active
  builder and recovery-probe protection, and cleanup of stopped orphan validators.
  `clean --legacy` retires unreferenced legacy images only with the old controller
  closed. Logs and active jobs are preserved. No automatic image garbage collection.
- [x] Persistent compressed OCI blobs and partial transfers, per-digest locks,
  HTTP Range resume, compressed and decoded digest verification, sparse assembly,
  reused-byte and download progress reporting, `clean --downloads`.
- [x] Durable intent/identity and no-replay delivery, restart adoption, idempotent
  clone/companion cleanup, generation in hybrid logs/history, bounded cold startup
  health allowances (120 seconds plain; 240 with Docker, plus failure grace).
- [x] Server-owned reconciliation independent of reverse sessions, retries to five
  minutes. Generation/base quarantine after repeated positive startup failures,
  separate Docker quarantine, persisted cooldown and disposable no-lease probes.
  No image rebuild or software resolution in server recovery.
- [x] Authoritative dynamic capability withdrawal and matching admission fence;
  empty catalog when nothing can run. Listing/logs remain available. Verified the
  pinned reverse plugin observes catalog changes over the existing connection;
  no disconnect/re-register is needed for this protocol.
- [x] Documentation and cold qualification entrypoint replace warm-pool guidance.
  Existing legacy reconciliation code remains for adopting accepted older work
  and testing migration; new production admission never selects legacy templates.

### Evidence and remaining qualification

- [x] Live macOS 15/26 cold admissions, Linux plain/Docker/KVM admissions, distinct
  identities, actual ordinary-user KVM VM creation, real c2j health, provider
  restart adoption and duplicate-launch fencing. Fresh CLI Ubuntu build/publish
  followed by normal admissions also passed. See
  [recorded results](cold-lifecycle-qualification.md).
- [x] Automated publication/pin/clean races, competing publishers, failed
  publication/validation guards, active-builder protection, source ownership,
  reverse discovery and reconciliation isolation, and download tests including
  abrupt child-process death, malformed/ignored ranges and corruption.
- [x] macOS Docker forwarding and ordinary-user daemon connectivity outside this
  tool session: `vz-cold.aL8GN7` passed all six plain/Docker cold-admission cases,
  c2j health, restart adoption and duplicate-launch checks. Full application
  workloads remain part of the separate workload qualification below.
- [ ] Qualify host-locked operation and restart after reboot/login. Cold boot
  eliminates encrypted saved-state restoration; pre-login VZ availability and
  sleep/power policy remain host concerns.
- [ ] Full actual JobDB workload qualification during concurrent upgrade, and
  disposable-host disk-full/network-loss/runner-crash tests at each stage.
- [x] Known native permission failures fence the affected guest OS; host disk
  exhaustion fences all bases in the generation. One disposable recovery probe
  runs at a time per pool across image, capability and host faults. Unknown guest
  failures are not promoted to host failures; host policy still must permit the
  underlying operation before a probe can restore admissions.
- [ ] Retire legacy compatibility code after the migration window, once no
  accepted legacy records need adoption.

Out of scope: cross-process builder resource scheduling, in-place image/job
repair, automatic software upgrades, and age-based killing of responsive workers.
An authoritative cancellation/lease contract is still needed to reap a responsive
worker whose JobDB job is terminal. No protected candidates or excluded jobs were
modified by this work.

## Historical incident: 2026-11-21

Restore the server pool before further feature work.

## Restore service

- [x] Verify JobDB job `3MP8NgqQcE0kajyOrq7853x7Dq6` is cancelled and stop only its stale Linux VM (UID `f73fdde175df4dd176ebb3979b59fd78`). Runner exited 0.
- [x] Confirm upgrade drained the stale allocation and completed both macOS bases and three templates.
- [x] Recover Ubuntu base `pulse-server-id-ca1c953085473b708781-base`: added apt lock wait and restarted the failed build service in place. Verified ready receipt, recorded readiness through the new observer, and shut down cleanly.
- [x] Recover macOS 26 template `standard-0001`: retired only verified unused preparing VM UID `07542cbb8e2aa8a6f46e569ecf695c5c`; recreated from the existing ready base and suspended successfully. Other ready templates preserved.
- [x] Complete setup and verify four idle Linux allocations and four ready suspended macOS templates. All Linux guests independently answered SSH, reported c2j `unstable-5b70b0a` and helper `0.2.0`, allowed pulseworker read/write access to `/dev/kvm`, and had Docker stopped.
- [ ] Restart/verify the reverse connection. Saved `provider.json` has no collector or authentication settings; requested the existing launch command/config path.

## Correctness and diagnostics

- [x] Wait up to 300 seconds for the dpkg lock during Ubuntu worker and Docker companion package installation.
- [x] Observe the Ubuntu builder's systemd failure/ready receipt so setup reports a failed build instead of indefinitely waiting on uncertain delivery. Added recovery tests and live verified ready recovery.
- [x] Extend failure/receipt recovery to macOS templates and companion builders. Template receipt recovery validates the current boot UUID and configured MAC, persists the verified receipt, and leaves suspension to normal reconciliation. Companion builders persist a ready marker; older builders can be observed through their service journal. Neither path replays startup or accepted work. Tests cover failure, expiry, readiness, and stale/mismatched receipts.
- [ ] Establish the root cause of the old macOS template's lost connectivity. Evidence establishes an alive runner, SSH refusal, no complete host receipt, and successful replacement from the same ready base. It does not establish why the old guest stopped answering. Do not conflate this with the confirmed Ubuntu apt failure.
- [x] Treat temporary deletion blocked by a delivery worker as deferred cleanup. Only a verified stopped VM's delivery is cancelled; reconciliation retains its reservation and retries without failing the reverse session. Tests cover cancellation, unrelated cleanup, and paired slot/port retention.
- [x] Include VM identity in all local deletion errors and launch identity in job/allocation cleanup errors.
- [x] Distinguish uncertain handoff from an assignment in `status`; explain that VM liveness is not JobDB execution status.
- [ ] Automate recovery of orphan assignments whose JobDB jobs are terminal. The pinned provider API exposes capabilities, submit, list, and logging, but no cancellation operation or terminal-job feed. This needs an explicit controller/worker contract or a separately authorized administrative recovery operation; no age-based reaping or JobDB polling was added.

## Pending feature work

- [x] Review and commit the implemented/tested launch history and log CLI commands alongside the recovery fixes.
- [x] Full `CGO_ENABLED=0 go test ./...`, targeted recovery race tests, `go vet ./...`, shell/Python syntax checks, and live setup/readiness checks passed. Installed signed CLI. A second setup completed immediately with all eight slot VM identities unchanged. Evidence: `.local/pool-recovery/` (`all-recovery-tests.txt`, `new-recovery-race.txt`, `recovery-setup.txt`, before/after status snapshots). New template/companion lost-connection paths have regression coverage; no fresh full VM qualification was run in the ready pool.
- [x] Commit recovery work at the user's request. No publication/push is authorized.

Do not rebuild completed images unnecessarily, change accepted jobs, or modify the protected candidate `8187fb785dc8b076f32059929c7dbb7a6651429b` / excluded job `Uv7dTrifueEo48PogJxlTtjRwpt`.

## Upgrade recovery, 2026-11-22 UTC

- [x] Diagnose macOS 15 base failure: initial guest time was October 3, causing the Nix installer download to reject a not-yet-valid TLS certificate. A later launchd attempt finished successfully on November 22 (exit 0 and ready receipt), but retained the first attempt's failed receipt. The observer correctly rejected contradictory receipts.
- [x] Make each macOS builder service attempt invalidate prior ready/failed receipts before preparation. Regression tests execute the service path with isolated fake guest paths, covering successful retry after failure and failed retry after success. TLS verification remains enabled.
- [x] Verify current macOS 15 tools, OS, ready receipt, completed service and absence of accepted job state; preserve the stale failed receipt under a diagnostic name, then recover readiness through normal setup.
- [x] Retire only the two stopped, unused builders whose delivery expired before any exec: companion UID `e57e8f590fe2cc6ba5ce9ef520757acf` and macOS 26 UID `a0f80fa6229f20762f99aefd994d8bb8`. Validate owner, UID, image phase, absence of job/pair, no possible execution and native stopped state under the controller lock. Preserve metadata locally. Keep completed bases and recovered Linux allocations.
- [x] Install the signed receipt fix and restart normal setup. Linux's four idle allocations, both macOS 15 suspended templates and the companion base recovered.
- [x] Finish macOS 26 preparation/templates and verify repeat setup preserves all prepared VM identities. Recovery setup took about 5m17s; repeat setup completed immediately. All eight slots report c2j `unstable-98fcda4`; direct checks of all four Linux guests confirm KVM read/write access and Docker stopped. Receipt regression tests, local/provider/servercli Go tests, vet and shell syntax checks passed. Evidence: `.local/pool-recovery-1121b/`.

## Preparation reliability follow-through, 2026-11-22 UTC

- [x] Implement the [reliability plan](preparation-reliability-plan.md): fenced attempt receipts, bounded maintenance-only builder replacement, independent preparation, durable upgrade checkpoints, interruption recovery and rollback.
- [x] Test full Go suite, targeted race/fault tests, shell receipt execution, vet and signed installation. Record evidence in `.local/preparation-reliability/`.
- [x] Verify the running pool without interruption: four idle Linux workers and four ready macOS templates; slot/image snapshots unchanged across installation. The provider holds the pool lock; no setup, live destructive qualification, server restart, or accepted-job mutation performed.
