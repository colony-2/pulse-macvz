#!/bin/bash
# Shared cache policy for unused macOS/Linux builders and idle Linux workers.
# Callers serialize against handoff. Never restart a daemon for accepted work.
set -euo pipefail
set +x
[[ $EUID == 0 ]]
platform=$(uname -s)
[[ $platform == Darwin || $platform == Linux ]]
umask 022
install -d -m 755 /etc/nix
managed=$(mktemp /etc/nix/.pulse-cache.XXXXXX)
config=$(mktemp /etc/nix/.pulse-config.XXXXXX)
trap 'rm -f "$managed" "$config"' EXIT
cat > "$managed" <<'CONFIG'
# Managed by pulse-macvz: shared worker Nix configuration.
extra-experimental-features = nix-command flakes
extra-substituters = https://colony2.cachix.org
extra-trusted-public-keys = colony2.cachix.org-1:KFMHSiaf14yDf8qopSAgsFj9gs783OlFuE7Hs2AU4Hc=
CONFIG
chmod 644 "$managed"
if ! cmp -s "$managed" /etc/nix/pulse-macvz.conf; then
 mv -f "$managed" /etc/nix/pulse-macvz.conf
fi
# Keep unrelated settings, comments, ownership and permissions. Publish the
# managed file first so an interrupted update never leaves a dangling include.
if [[ -e /etc/nix/nix.conf ]]; then
 cp -p /etc/nix/nix.conf "$config"
else
 chmod 644 "$config"
fi
if ! awk '
 { sub(/#.*/, ""); if ($1 == "include" && $2 == "pulse-macvz.conf" && NF == 2) found=1 }
 END { exit !found }
' "$config"; then
 # Preserve an existing missing final newline without joining two directives.
 if [[ -s $config && -n $(tail -c 1 "$config") ]]; then printf '\n' >> "$config"; fi
 printf 'include pulse-macvz.conf\n' >> "$config"
 mv -f "$config" /etc/nix/nix.conf
fi
# Retry the restart even if a prior invocation wrote files then failed here.
# An unprivileged client's settings cannot replace the daemon's signing trust.
if [[ $platform == Darwin ]]; then
 launchctl kickstart -k system/org.nixos.nix-daemon
else
 systemctl restart nix-daemon
fi
