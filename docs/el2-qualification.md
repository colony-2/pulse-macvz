# ARM64 EL2 qualification: unavailable on the current VZ worker

Tested 2026-11-23 HST (2026-11-24 UTC) in response to
`pulse-macvz-el2-qualification.md`, for job `3MUMNt3TrDzumi5EOfs8s0PAFwL`.

**Result: the extra virtualization level is not available on this host/worker
combination.** Adding `kvm-arm.mode=nested` did not enable `KVM_CAP_ARM_EL2`.
No production preparation change was made, and no accepted allocation was edited.
The request explicitly allows returning kernel evidence when this capability is
zero; the deeper provider/workload boot was therefore not attempted.

## What was tested

- Host: Apple M4 Max, macOS 26.7.3, build 25G342.
- Provider checkout: `2044dd3c089e230fdb6bfce66528bfa1dd267d5e`.
- Deployed source: `pulse-server-id-1b1839dcaedcd226fd61-base`,
  UID `61addba3a3b4518f7e079e612d637fc4`.
- Source c2j: `unstable-a61afac`, revision
  `a61afac98358c0e34b5a351a153f2704a99b2ae5`.
- Kernel: Ubuntu `7.0.0-42-generic` (Ubuntu build reports Linux 7.0.14).
- Disposable image: `el2-image`, UID `39d95308d2056227b55090abaf01b6a0`.
- Fresh worker: `el2-worker`, UID `cf9ec50d95e76c77c13ef47e6944cd47`.
- Worker boot ID: `84155015-7906-4625-9c36-4c904d5fb5a8`.

The deployed source was observed stopped and cloned with APFS copy-on-write under
source locks. The baseline was measured before editing the disposable builder.
A dedicated GRUB drop-in added `kvm-arm.mode=nested`; `update-grub` succeeded.
The builder shut down, and a new worker was cloned and cold-booted from it.
Existing GIC settings were preserved. Both test VMs were stopped afterward.

Effective `/proc/cmdline`:

```text
BOOT_IMAGE=/vmlinuz-7.0.0-42-generic root=UUID=da3ec87b-3550-4f39-ab67-09f9e985ca0d ro kvm-arm.mode=nested kvm-arm.vgic_v3_group0_trap=1 kvm-arm.vgic_v3_group1_trap=1 kvm-arm.vgic_v3_common_trap=1 console=tty1 console=ttyAMA0
```

## Capabilities and kernel decision

The real ioctls ran as ordinary `pulseworker`, UID/GID 55050, using a read/write
open of `/dev/kvm`. `KVM_CAP_ARM_EL2` is capability number 240.

| Observation | Baseline with GIC traps | With `kvm-arm.mode=nested` |
| --- | --- | --- |
| `KVM_GET_API_VERSION` | 12 | 12 |
| `KVM_CHECK_EXTENSION(KVM_CAP_ARM_EL2)` | 0 | 0 |
| Ordinary-user `KVM_CREATE_VM` | succeeds | succeeds |
| Kernel's initialized mode | Hyp nVHE | Hyp nVHE |

The requested argument was present, but the kernel rejected it during early
initialization:

```text
WARNING: arch/arm64/kvm/arm.c:3050 at early_kvm_mode_cfg+0x174/0x1d8
Malformed early option 'kvm-arm.mode'
GICv3 sysreg trapping enabled ([G0G1C], reduced performance)
Hyp nVHE mode initialized successfully
```

The command line is syntactically the documented spelling. Upstream Linux's
[`early_kvm_mode_cfg`](https://github.com/torvalds/linux/blob/v7.0/arch/arm64/kvm/arm.c)
warns and rejects `nested` when the kernel is not in hypervisor/VHE mode. That
condition is consistent with the observed warning and nVHE initialization here;
this is not evidence of a typo in the drop-in. The exact Ubuntu source line
number differs from the upstream tag.

[Cloud Hypervisor v55](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v55.0/docs/cpu.md#kvm-aarch64-host-requirements)
and the [Linux parameter documentation](https://docs.kernel.org/admin-guide/kernel-parameters.html)
require VHE and FEAT_NV2 for this nested mode. VHE is already a blocking condition
in this worker. This test did not independently establish whether FEAT_NV2 is
exposed, nor does it establish that the physical M4 lacks either feature.

Our VZ runner already calls `SetNestedVirtualizationEnabled(true)` for supported
Linux configurations. Its live feature probe returned `nested_virtualization:
true`. The installed public `VZGenericPlatformConfiguration` API provides the
availability check and enable switch; it exposes no additional VHE/NV2 CPU-mode
selector. Enabling ordinary worker KVM does not establish the additional nesting
level requested here.

## Ordinary I/O regression

Cloud Hypervisor v55.0 ran the unchanged previously qualified reproducer as
`pulseworker`, with normal PCI/MSI-X and a fresh blank 64 MiB disk:

```sh
python3 run.py --guest-init ./init.aarch64 --mode cloud-hypervisor
```

```json
{"mode":"cloud-hypervisor","complete":true,"timeout":false,"elapsed_s":6.41,"exit":0,"last_guest_marker":"BLOCK complete 1 3.252"}
```

The archive's `SHA256SUMS` checks passed. Reproducer SHA-256:
`212adc89f1fe88fe3489469f8d6a3bedd9b0dd2e24e01c3ac58a5b487ffc80b6`.
Cloud Hypervisor binary SHA-256:
`446de7552dacc83bc86d1137e7ffa7c2d204cdda4850eac4f2d2666d63c0f697`.

There is no deeper guest output marker: the required EL2 capability was zero,
so the conditional `--cpus boot=2,nested=on` acceptance branch was not entered.
The passing ordinary guest test does not qualify that branch.

## Feasibility and next step

This cannot currently be implemented as a working pulse-macvz boot-argument
change on the tested platform. Shipping the attempted setting would add a boot
warning while leaving the required capability unavailable. Standard GIC trapping
and ordinary `kvm` support remain unchanged.

The provider-reboot test needs placement where the worker actually reports
`KVM_CAP_ARM_EL2 > 0` and passes the provider-VM-to-workload-VM boot test. The next
investigation belongs at the host virtualization/placement layer: a platform
exposing the required VHE/NV2 environment, or an Apple virtualization change that
makes that environment available. An image upgrade alone is not demonstrated to
solve this result.

Evidence archive: `test-results/el2-canary-results.tar.gz`. It includes
`provenance.json`, the before/after kernel logs and ioctls, GRUB preparation output,
probe scripts, runner feature output, and the successful ordinary I/O result.
Disposable disks are retained locally under `test-results/el2-canary/home`;
they are not included in the archive and were not registered with a collector.
