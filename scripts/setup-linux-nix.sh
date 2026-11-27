#!/bin/bash
# Shared Ubuntu Nix setup, used by base builders and unused warm allocations.
# Callers must serialize against handoff before running this in an allocation.
set -euo pipefail
set +x
[[ $EUID == 0 && $(uname -s) == Linux ]]
/bin/bash "$(dirname "$0")/setup-nix-cache.sh"
if id pulseworker >/dev/null 2>&1; then
 if getent group nix-users >/dev/null; then usermod -aG nix-users pulseworker; fi
 sudo -n -H -u pulseworker /usr/bin/nix --extra-experimental-features nix-command store ping --store daemon
fi
