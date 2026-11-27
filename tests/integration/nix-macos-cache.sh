#!/bin/bash
# Run as pulseworker in a disposable prepared macOS allocation. Never repairs
# configuration: this must fail if image preparation omitted cache policy.
set -euo pipefail
[[ $(uname -s) == Darwin && $(uname -m) == arm64 && $(id -u) == 55050 ]]
export PATH=/opt/pulse-tart/bin:/nix/var/nix/profiles/default/bin:/usr/bin:/bin:/usr/sbin:/sbin
export NIX_SSL_CERT_FILE=/etc/ssl/cert.pem SSL_CERT_FILE=/etc/ssl/cert.pem
id
sw_vers
nix --version
nix config show --json | python3 -c '
import json,sys
c=json.load(sys.stdin)
assert "https://colony2.cachix.org" in c["substituters"]["value"], "Colony cache missing"
assert "colony2.cachix.org-1:KFMHSiaf14yDf8qopSAgsFj9gs783OlFuE7Hs2AU4Hc=" in c["trusted-public-keys"]["value"], "Colony signing key missing"
assert c["require-sigs"]["value"], "signature verification disabled"
assert "pulseworker" not in c["trusted-users"]["value"], "worker unnecessarily trusted"
'
nix store ping --store daemon
# Published revision that exposed the missing macOS cache, pinned so a mutable
# selector cannot silently change this regression fixture's expected output.
selector='github:colony-2/c2ops/79a0bf06921d14f969446e35caa445d526ad4aba#packages.aarch64-darwin.codex'
expected=/nix/store/l8y5z7mxwdn67ca9ar2qjnw59bjb8jvi-c2ops-codex-0.1.0
resolved=$(nix eval --raw --option allow-import-from-derivation false "$selector.outPath")
[[ $resolved == "$expected" ]]
nix-store --realise --option max-jobs 0 --option fallback false "$resolved"
nix store verify --recursive --sigs-needed 1 "$resolved"
printf 'NIX_MACOS_CACHE_PASS output=%s closure_paths=' "$resolved"
nix-store --query --requisites "$resolved" | wc -l
