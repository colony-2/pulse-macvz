# Apple virtio-fs cache-sharing validation

Tested 2026-11-24 on Apple M4 Max, macOS 26.7.3 build 25G342, with two independent
Ubuntu ARM64 VMs running kernel `7.0.0-42-generic`.

**Result: the tested Apple VZ virtio-fs configuration does not provide cross-VM
advisory lock exclusion.** POSIX locks and `flock` work within each guest, but
another guest can acquire the same exclusive lock while the first still holds
it. Atomic file replacement also produces temporary cross-VM lookup failures.
This does not qualify a concurrently writable shared `/nix` store.

Production images, allocations, and provider configuration were not modified.
Both disposable test VMs were stopped. No production virtio-fs implementation
was added.

## Setup

A diagnostic build of the existing VZ runner attached one
`VZVirtioFileSystemDeviceConfiguration` with a writable `VZSingleDirectoryShare`
to each test VM. Both devices exported the exact same host directory. A Go build
overlay restricted the additional device to the private test directory, leaving
the production source tree and installed runner unchanged.

- Provider commit: `2044dd3c089e230fdb6bfce66528bfa1dd267d5e`.
- Cold source: `pulse-server-id-1b1839dcaedcd226fd61-base`,
  UID `61addba3a3b4518f7e079e612d637fc4`.
- c2j: `unstable-a61afac`, revision `a61afac98358c0e34b5a351a153f2704a99b2ae5`.
- VM A: `cache-a`, UID `2c20cb9faf380966b2c2ac42e65e9108`,
  boot ID `a4a48cbe-923b-4179-8439-06373eaa0b3d`.
- VM B: `cache-b`, UID `16e73efd9f45fdf802eb5c87ef11d79e`,
  boot ID `bc224b0c-b595-4081-ab0a-c295ee50447a`.
- Each VM: 4 vCPU / 8 GiB, cloned with APFS copy-on-write from the stopped source.
- Host export: `test-results/virtiofs-cache.3f0lvxhn/shared`.
- Guest mount: `/mnt/pulse-cache-test`, tag `pulse-cache-test`.
- Actual mount options: `rw,relatime`, filesystem `virtiofs`.
- Guest operations ran as the normal job user: `pulseworker`, UID/GID 55050.

Both guests used Apple's documented mount procedure:

```sh
mount -t virtiofs pulse-cache-test /mnt/pulse-cache-test
```

## Lock exclusion

The host created persistent lock files before the tests. Lock files were never
renamed or replaced. For each lock kind, a guest process acquired an exclusive
lock and reported readiness through SSH. It kept the descriptor open until the
controller explicitly released it through a separate SSH command and a
**guest-local** control file. A 20-second holder deadline prevented abandoned
processes.

While the lock remained held, separate processes attempted a nonblocking
exclusive lock:

- In the same VM, to prove the holder was active and the lock operation worked.
- In the other VM, to test coordination across guests.
- On the host's backing file, to test forwarding to the host filesystem.

Tests used Python `fcntl.lockf` (POSIX `fcntl` locks) and `fcntl.flock`, in both
VM directions, three times each. Additional trials held the lock on the host
and checked both guests. Every guest-to-guest test also confirmed acquisition
after explicit release.

| Check | Expected exclusions observed |
| --- | --- |
| Same VM, separate processes | 12/12 |
| VM A versus VM B, both directions | **0/12** |
| Guest-held lock versus host contender | **0/12** |
| Host-held lock versus guest contenders | **0/12** |
| Acquisition after release | 12/12 successful acquisitions |

Representative result for **both** POSIX locks and `flock`:

```text
VM A holds exclusive lock.
Second process in A: EAGAIN (correctly excluded).
Process in B: acquires exclusive lock (incorrectly concurrent).
Host process: acquires exclusive lock (not coordinated with A).
```

A Linux FUSE request trace captured successful POSIX and flock acquisitions.
It contained lookup/open/flush/release traffic but **no FUSE_GETLK, FUSE_SETLK,
or FUSE_SETLKW requests**. Locking was not forwarded to the server in this trace.
This is consistent with the guest-local behavior above. We did not capture the
initial feature-negotiation response, so the exact negotiated flags are not
claimed as directly observed.

The virtio-fs/FUSE interfaces support remote locking, but it is an optional
negotiated feature. Linux sets local-lock fallback state when the server does
not advertise the corresponding features. Protocol capability alone therefore
does not establish cross-VM locking in Apple's implementation.

## Visibility after completed writes

These checks used SSH command completion as an independent ordering barrier.
The reader first read the old file. The writer then acquired the lock, wrote
16 KiB of new recognizable data, called `fsync`, closed the file, and unlocked.
Only after the writer command completed did the reader acquire its lock and
reopen the file. This avoids confusing missing lock exclusion with overlapping
write/read timing.

Two write patterns were tested: overwrite the existing inode, and write/fsync a
temporary file then atomically replace the target with `os.replace`. Both lock
kinds, both VM directions, and three trials per combination were exercised.

| Operation | Correct first reads |
| --- | --- |
| Cross-VM overwrite of existing file | 12/12 |
| Cross-VM atomic replacement | **0/12** |
| Same-VM overwrite and replacement controls | 4/4 |

Every cross-VM replacement failure was `ENOENT` when reopening the existing
logical pathname. The host could already read the correct new contents.
Subsequent guest reads recovered after approximately **0.24–0.98 seconds**, using
50 ms retry pauses plus SSH round trips. These are observed recovery timings,
not precise cache-expiry measurements. Correct overwrite reads were observed
roughly 0.09–0.12 seconds after writer command completion.

## What this means for caches

The earlier successful two-container Nix test is compatible with these results:
containers using ordinary volumes share one Linux kernel's file-lock machinery.
These two VMs have separate kernels and require working remote lock forwarding.
The same-VM controls demonstrate that distinction directly.

A shared writable Nix store needs more than successful `flock`/`fcntl` calls:
mutual exclusion and correct file visibility must hold across all participating
VMs. They do not hold in the configuration tested here. Concurrent Nix/pnpm/uv
workloads were **not run** after these prerequisite failures; no claim is made
that a particular cache was corrupted or that every tool's cache layout fails.

Persistent caches with one VM writer, or a cache service that owns its storage
and coordinates requests, remain separate designs to evaluate. This test does
not reject virtio-fs as a protocol, read-only sharing, or all possible server and
mount configurations. It specifically disqualifies this default Apple VZ setup
for shared mutable caches that rely on cross-VM advisory locking and immediate
atomic-replacement visibility. macOS guest sharing and suspend/resume were not
part of this Linux-to-Linux test.

## Evidence

Archive: `test-results/virtiofs-cache.3f0lvxhn-results.tar.gz`.

It contains `results.json`, per-trial logs, same-VM controls, guest identities,
mount details, the kernel FUSE trace, and the diagnostic runner/probe sources.
The original visibility run stopped on its first `ENOENT`; the completed run
records read errors and subsequent recovery explicitly. Both logs are retained.
VM disks and production metadata containing guest credentials are excluded.

References:

- [Apple virtio-fs device and guest mounts](https://developer.apple.com/documentation/virtualization/vzvirtiofilesystemdeviceconfiguration/).
- [FUSE remote-lock feature semantics](https://virtio-fs.gitlab.io/virtiofsd/doc/virtiofsd/fuse/struct.FsOptions.html).
- [Linux FUSE feature negotiation](https://github.com/torvalds/linux/blob/v7.0/fs/fuse/inode.c).
