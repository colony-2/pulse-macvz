# Cold lifecycle qualification — 2026-11-28

The implementation uses immutable stopped bases, on-demand clones, atomic
publication, durable generation pins, resumable downloads, and independently
running reconciliation. Production images and accepted VMs were not modified
for these checks. Test homes are under `test-results/cold-*`.

## Recorded live results

| Image | Cold clone to c2j health | Checks |
| --- | ---: | --- |
| macOS 15 | 21.3 seconds | Native cold clone, c2j/helper, ordinary-user Nix, restart adoption, duplicate launch |
| macOS 26 | 26.4 seconds | Same checks |
| Ubuntu 24.04, plain | 10.2 seconds | Fresh machine ID, no Docker socket, ordinary-user KVM VM creation, restart adoption |
| Ubuntu 24.04, Docker | 12.2 seconds | Docker daemon, fresh machine ID, ordinary-user KVM VM creation, restart adoption |

These are individual measurements, not percentile guarantees or complete JobDB
workload timings. Linux `/proc/cmdline` retained all three GIC trapping parameters.
Two fresh cold-clone validations also passed for each worker OS. A separately
prepared Linux companion passed a real Docker-daemon check.

Fresh CLI setup built and published an Ubuntu generation from the registry cache
with c2j `unstable-5e673c7`, then passed plain and Docker/KVM admissions. That
confirmed the normal installation path as well as cloning existing prepared
sources. Its generation was `791633bd58d25e7983b6c3b74132227a`.

Evidence:

- `test-results/cold-mac15-lifecycle-20261128.log`
- `test-results/cold-mac26-lifecycle-20261128.log`
- `test-results/cold-linux-lifecycle-20261128.log`
- `test-results/cold-lifecycle-20261128/main-setup.log`
- `test-results/cold-lifecycle-20261128/launches.log`
- `test-results/cold-mac26-docker-20261128.log`

The macOS Docker end-to-end attempt **failed**: launchd returned bootstrap exit
status 5 when the provider tried to create the forwarding service in this tool
session. The cold primary and companion started, but their Docker path did not
become usable. This is not a passing macOS Docker qualification. All test VMs
were subsequently confirmed stopped through their runner locks.

## Repeatable qualification

From an ordinary macOS terminal with launchd and Local Network access:

```sh
make install
./scripts/test-vz-cold-qualification.sh
```

The script uses the installed signed runner, snapshots the current test sources,
reuses verified registry images from `~/.pulse/vz/cache` using APFS copy-on-write
clones, checks launchd before creating VMs, prepares all enabled base images in a
private home, and exercises plain/Docker cold admissions plus provider restart. It saves
logs and a source/evidence archive, excluding VM disks and private VM metadata.
`PULSE_C2J_VERSION` defaults to `main` for this qualification because the candidate
must provide the health endpoint. This does not change the CLI's release default.

The default test home is `.local/vz-cold-qualification/home`; repeating the
command resumes the same candidate or reuses the completed generation. No image
bytes are downloaded again when the verified registry image is already present.
Set `PULSE_COLD_CACHE_HOME` if the existing registry cache is in another VZ home.
`PULSE_COLD_TEST_HOME` overrides the isolated destination (including an earlier
run’s home). Registry import failure now exits with its actual error rather than
repeating indefinitely; rerunning resumes retained preparation/download state.
To select an installed runner explicitly, set
`PULSE_VZ_RUNNER` to its absolute executable path. Never use the production home.
The former `test-vz-docker-qualification.sh` entrypoint redirects here; its old
prepared-base positional argument is no longer used.

Validation reports each image and emits a progress update every 15 seconds. Each
image has a three-minute validation deadline. Once both the completed-check marker
and exit-zero receipt arrive, the host stops and removes the disposable validator;
publication does not wait indefinitely for guest shutdown. Failed checks cannot
pass on the marker alone. Validation receipts and failures are saved under the
isolated home's `images/validation/` directory and included in the evidence archive.

### Shutdown-wait regression

`test-results/vz-cold.Y0ItEa.tar.gz` reused the registry cache, passed the launchd
preflight, and prepared all four bases in 3m39s. Its macOS 15 validator completed
the guest checks in approximately 18 seconds, including c2j health, and emitted
`PULSE_VALIDATION_EXIT=0`. The runner remained alive after the guest requested
shutdown, and the old validator timed out after ten minutes. The completion-driven
host stop fixes that wait; the underlying reason guest shutdown did not stop the
runner is not established by this evidence.

Regression tests cover a successful receipt with a still-running VM, a failure
after the check marker, incomplete validation, cleanup, diagnostics and progress.
The full Go suite, focused race tests and vet pass. A local disposable smoke retry
could not reach guest SSH and is **not** a live qualification pass. Its VMs are
stopped. The original prepared candidate is preserved and its build fingerprint
matches the qualification configuration, so the next terminal run resumes it
without rebuilding those bases. Controller paths, logging and polling settings no
longer invalidate an otherwise identical interrupted image build.

## Remaining host/workload qualification

- macOS Docker forwarding from an ordinary terminal passed in the repeat below;
  full application workloads remain a separate qualification.
- Repeat cold admissions with the host locked, and after reboot/login.
- Run actual JobDB workloads through simultaneous old/new generations during an
  upgrade; current tests cover publication/admission races and active-worker
  adoption but do not establish a complete workload result.
- Exercise host disk exhaustion, lost network and runner crashes at every launch
  stage on a disposable host. Existing fault tests are not evidence for every
  macOS host failure mode.

Cold boot removes saved-state decryption from the launch path. It does not claim
pre-login Virtualization.framework availability, override host permissions, or
make a disconnected provider an authority on whether a JobDB lease is valid.

## Successful terminal repeat — vz-cold.aL8GN7

`test-results/vz-cold.aL8GN7.tar.gz` exited zero, reported no missing scenarios,
and recorded two ordinary-user `KVM_CREATE_VM` successes. All four registry caches
were reused without downloading image bytes. All four prepared bases were already
ready; generation `08c889985d41530287741f59dc4ecf94` resumed validation and published.
The macOS 15 validator reused its previous successful receipt; fresh validation
completed for macOS 26 (23s), Ubuntu (9s), and the Docker companion (8s).

| Cold admission | To c2j health |
| --- | ---: |
| macOS 15, plain | 18.3s |
| macOS 15, Docker | 19.7s |
| macOS 26, plain | 21.4s |
| macOS 26, Docker | 23.1s |
| Ubuntu, plain | 8.3s |
| Ubuntu, Docker | 11.2s |

The six-scenario lifecycle suite took 128.59s. Each scenario also passed provider
close/reopen adoption and duplicate-launch checks. The macOS Docker cases briefly
reported bridge SSH-banner EOF during startup, recovered, and reached c2j health
after the bootstrap's ordinary-user `docker info` check. These results establish
daemon connectivity, not a complete Docker application workload. Linux retained
the GIC trapping arguments and used distinct machine IDs; Docker was absent from
the plain Linux worker and accessible to the job user when requested.
