#!/usr/bin/env bash
# Compatibility entrypoint: the warm-pool suite does not exercise cold generations.
set -euo pipefail
if [[ $# -gt 1 ]]; then
  echo 'Usage: scripts/test-vz-docker-qualification.sh [legacy-prepared-base]' >&2
  exit 2
fi
if [[ $# == 1 ]]; then
  echo 'Cold qualification builds isolated generations; the legacy prepared-base argument is no longer used.' >&2
fi
exec bash "$(dirname "$0")/test-vz-cold-qualification.sh"
