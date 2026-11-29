#!/usr/bin/env bash
# Isolated production cold-image setup + admission/restart/identity qualification.
set -euo pipefail
umask 077
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
if [[ $# != 0 || $(uname -s)/$(uname -m) != Darwin/arm64 ]]; then
  echo 'Usage: scripts/test-vz-cold-qualification.sh (Apple Silicon; ordinary terminal with launchd access)' >&2
  exit 2
fi
mkdir -p test-results
out=$(mktemp -d "$root/test-results/vz-cold.XXXXXX")
printf 'Cold lifecycle evidence: %s\n' "$out"
export CGO_ENABLED=0 GOWORK=off
export PULSE_COLD_TEST_HOME=${PULSE_COLD_TEST_HOME:-"$root/.local/vz-cold-qualification/home"}
export PULSE_COLD_CACHE_HOME=${PULSE_COLD_CACHE_HOME:-"$HOME/.pulse/vz"}
if [[ $PULSE_COLD_TEST_HOME != /* || $PULSE_COLD_TEST_HOME == "$HOME/.pulse/vz" ]]; then
  echo 'PULSE_COLD_TEST_HOME must be an absolute, isolated qualification home.' >&2
  exit 2
fi
export PULSE_VZ_HOME="$PULSE_COLD_TEST_HOME"
export PULSE_TEST_OUTPUT_DIR="$out"
if [[ -z ${PULSE_VZ_RUNNER:-} ]]; then
  install_bin=$(go env GOBIN)
  if [[ -z $install_bin ]]; then install_bin="$(go env GOPATH | cut -d: -f1)/bin"; fi
  export PULSE_VZ_RUNNER="$install_bin/PulseProvider.app/Contents/MacOS/pulse-macvz"
fi
if [[ $PULSE_VZ_RUNNER != /* || ! -x $PULSE_VZ_RUNNER ]]; then
  echo 'Set PULSE_VZ_RUNNER to the installed signed PulseProvider executable (make install).' >&2
  exit 2
fi
codesign --verify --strict "$PULSE_VZ_RUNNER"
python3 scripts/test-report.py snapshot "$out"
status=0
archive() {
  status=$?
  printf '%s\n' "$status" > "$out/exit-status"
  # Validation receipts contain only synthetic-probe output, not private VM specs.
  python3 - "$PULSE_COLD_TEST_HOME" "$out" <<'PULSE_VALIDATION_EVIDENCE'
import pathlib,shutil,sys
source=pathlib.Path(sys.argv[1])/'images'/'validation'
target=pathlib.Path(sys.argv[2])/'validation'
if source.is_dir():
    target.mkdir(exist_ok=True)
    for file in source.glob('*.json'):
        if file.is_file() and not file.is_symlink(): shutil.copyfile(file,target/file.name)
PULSE_VALIDATION_EVIDENCE
  # Never archive disks, private native metadata, or synthetic lease state.
  tar --exclude="$(basename "$out")/home" --exclude="$(basename "$out")/pulse-macvz" \
    -czf "$out.tar.gz" -C "$(dirname "$out")" "$(basename "$out")"
  printf 'Qualification exit=%s; evidence: %s.tar.gz\n' "$status" "$out"
  printf 'Retained isolated pool: %s (the next run resumes it)\n' "$PULSE_COLD_TEST_HOME"
}
trap archive EXIT
cd "$out/source"
{ date -u; git -C "$root" rev-parse HEAD; go version; uname -sm; sw_vers; } > "$out/environment.log"
printf 'Isolated resumable pool: %s\n' "$PULSE_COLD_TEST_HOME"
printf '1/4 Reusing verified registry images from %s (copy-on-write; source unchanged).\n' "$PULSE_COLD_CACHE_HOME"
python3 scripts/seed-vz-cold-cache.py "$PULSE_COLD_CACHE_HOME" "$PULSE_COLD_TEST_HOME" 2>&1 | tee "$out/cache.log"
printf '2/4 Checking launchd forwarding before image preparation.\n'
PULSE_TEST_VZ_DOCKER_ENDPOINT=1 go test ./internal/local -run '^TestLiveVZDockerEndpoint$' -v -count=1 -timeout 90s 2>&1 | tee "$out/endpoint.log"
printf '3/4 Building the test CLI and preparing/resuming cold images from the local cache.\n'
go build -o "$out/pulse-macvz" ./cmd/pulse-macvz
"$out/pulse-macvz" setup --config "$PULSE_COLD_TEST_HOME/provider.json" \
  --vm-home "$PULSE_COLD_TEST_HOME" --owner cold-qualification --state-dir "$PULSE_COLD_TEST_HOME/state" \
  --runner "$PULSE_VZ_RUNNER" --macos-base all --macos-capacity 2 --linux-capacity 4 \
  --macos-docker-capacity=-1 --c2j-version "${PULSE_C2J_VERSION:-main}" --progress linear \
  2>&1 | tee "$out/setup.log"
printf '4/4 Running cold-launch, Docker/KVM, and restart checks.\n'
go test . -run '^TestLiveColdLifecycle$' -json -count=1 -timeout 30m \
  2>&1 | tee "$out/tests.jsonl" | python3 scripts/test-report.py stream "$out/tests.log"
python3 - "$out" <<'PULSE_REPORT'
import json,sys
from pathlib import Path
out=Path(sys.argv[1])
events=[json.loads(line) for line in (out/'tests.jsonl').read_text().splitlines()]
expected={f'TestLiveColdLifecycle/{base}/docker={docker}'
          for base in ('macos-15-arm64','macos-26-arm64','ubuntu-24.04-arm64')
          for docker in ('false','true')}
passed={e.get('Test') for e in events if e.get('Action')=='pass'}
kvm=sum('KVM_CREATE_VM_PASS' in e.get('Output','') for e in events)
missing=sorted(expected-passed)
result={'passed':not missing and kvm>=2,'missing_scenarios':missing,'kvm_create_vm_checks':kvm}
(out/'report.json').write_text(json.dumps(result,indent=2)+'\n')
if not result['passed']: raise SystemExit('Incomplete cold qualification: '+json.dumps(result))
PULSE_REPORT
printf 'Resume/recheck this isolated generation with PULSE_COLD_TEST_HOME=%q\n' "$PULSE_COLD_TEST_HOME"
