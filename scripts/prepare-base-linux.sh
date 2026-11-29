#!/bin/bash
# Disposable Ubuntu worker image builder. No leases or runtime credentials.
set -euo pipefail
set +x
[[ $(uname -s) == Linux && ( $(uname -m) == aarch64 || $(uname -m) == x86_64 ) && $EUID == 0 ]]
bundle=$1
expected=$3
engine_version=${4:-}
. /etc/os-release
[[ $ID == ubuntu && $VERSION_ID == "$expected" ]]
if [[ ${PULSE_LINUX_BUILD_SERVICE:-0} != 1 ]]; then
 install -d -m 700 /var/lib/pulse-tart-build
 cp -a "$bundle"/. /var/lib/pulse-tart-build/
 if ! systemctl cat pulse-tart-build.service >/dev/null 2>&1; then
  cat > /etc/systemd/system/pulse-tart-build.service <<UNIT
[Unit]
After=network-online.target
Wants=network-online.target
[Service]
Type=oneshot
Environment=PULSE_LINUX_BUILD_SERVICE=1
ExecStart=/bin/bash /var/lib/pulse-tart-build/prepare-base-linux.sh /var/lib/pulse-tart-build "$2" "$3" "$engine_version"
TimeoutStartSec=$2
StandardOutput=append:/var/log/pulse-tart-build.log
StandardError=append:/var/log/pulse-tart-build.log
UNIT
  systemctl daemon-reload
  systemctl start --no-block pulse-tart-build.service
 fi
 for ((i=0;i<$2;i++)); do
  if [[ -f /var/lib/pulse-tart-build/ready ]]; then
   cat /opt/pulse-tart-image/c2j-version 2>/dev/null || true
   # Every cold clone gets a systemd machine ID on its first boot.
   rm -f /var/lib/dbus/machine-id
   ln -s /etc/machine-id /var/lib/dbus/machine-id
   : > /etc/machine-id
   echo PULSE_BASE_READY; sync; shutdown -h now; exit 0
  fi
  if systemctl is-failed --quiet pulse-tart-build; then echo PULSE_BASE_FAILED; tail -c 10000 /var/log/pulse-tart-build.log; exit 1; fi
  sleep 1
 done
 exit 1
fi
rm -f /var/lib/pulse-tart-build/ready
export DEBIAN_FRONTEND=noninteractive HOME=/root
# Only this disposable builder owns package preparation. Disable periodic
# triggers before they race apt; allow any already-running transaction to finish.
systemctl disable --now apt-daily.timer apt-daily-upgrade.timer
apt-get -o DPkg::Lock::Timeout=900 update
# Fresh Ubuntu boots may still be applying unattended updates. Let apt wait
# for its own lock rather than failing a disposable builder immediately.
apt-get -o DPkg::Lock::Timeout=900 install -y nix-bin nix-setup-systemd curl ca-certificates git xz-utils python3
systemctl enable --now nix-daemon.socket
export PATH=/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin
/bin/bash "$bundle/setup-linux-nix.sh"
# Keep the builder's syscall-filter workaround local to these root builds;
# adding a binary cache must not overwrite the guest's unrelated Nix policy.
NIX_CONFIG="${NIX_CONFIG:-}"$'\nfilter-syscalls = false' /bin/bash "$bundle/resolve-c2j-vendor.sh" "$bundle"
nix build --option filter-syscalls false --no-write-lock-file --out-link /opt/pulse-tart "$bundle#$(cat "$bundle/profile")"
if [[ -n $engine_version ]]; then
 /bin/bash "$bundle/prepare-docker-engine.sh" "$engine_version"
fi
id pulseworker >/dev/null 2>&1 || useradd --uid 55050 --user-group --create-home --shell /bin/bash pulseworker
[[ $(id -u pulseworker) == 55050 && $(id -g pulseworker) == 55050 ]]
install -d -m 700 -o pulseworker -g pulseworker /home/pulseworker /home/pulseworker/work /home/pulseworker/work/tmp
# Ubuntu restricts the daemon socket to nix-users. Preserve other memberships
# (notably docker), and exercise the daemon as the account that runs jobs.
/bin/bash "$bundle/setup-linux-nix.sh"
/bin/bash "$bundle/setup-linux-kvm.sh"
if [[ $(uname -m) == aarch64 ]]; then
 python3 "$bundle/configure-linux-gic-traps.py"
fi
mkdir -p /opt/pulse-tart-image
cp "$bundle/bootstrap-guest.sh" /opt/pulse-tart-image/
/bin/bash "$bundle/record-c2j-version.sh" "$bundle"
/opt/pulse-tart/bin/c2j version
/opt/pulse-tart/bin/pulse-tart-guest version
rm -f /etc/systemd/system/pulse-tart-build.service
sync
touch /var/lib/pulse-tart-build/ready
