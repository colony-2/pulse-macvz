#!/usr/bin/env python3
"""Read-only restore diagnostics; writes only a private report and archive.

Run outside Safehouse, as the user running pulse-macvz. Uses Python's standard
library. Never launches guests, requests maintenance, or changes host settings.
"""

import argparse
import datetime as dt
import json
import os
from pathlib import Path
import shutil
import signal
import stat
import subprocess
import tarfile
import tempfile
import time


UTC = dt.timezone.utc
LIMIT = 8 << 20


def timestamp(value):
    parsed = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    if parsed.tzinfo is None:
        raise argparse.ArgumentTypeError("include a timezone, e.g. 2026-11-28T05:00:00Z")
    return parsed.astimezone(UTC)


def metadata(path):
    try:
        s = path.lstat()
        return dict(size=s.st_size, mode=oct(stat.S_IMODE(s.st_mode)), uid=s.st_uid,
                    gid=s.st_gid, symlink=stat.S_ISLNK(s.st_mode),
                    flags=getattr(s, "st_flags", 0),
                    modified=dt.datetime.fromtimestamp(s.st_mtime, UTC).isoformat())
    except OSError as exc:
        return {"error": str(exc)}


def read_json(path):
    # Never copy credentials or complete VM/property records into the archive.
    with path.open("rb") as stream:
        data = stream.read((1 << 20) + 1)
    if len(data) > 1 << 20:
        raise ValueError("metadata exceeds 1 MiB")
    return json.loads(data)


class Collector:
    def __init__(self, root):
        self.root = root
        self.commands = []

    def save(self, name, value):
        (self.root / name).write_text(json.dumps(value, indent=2) + "\n")

    def run(self, name, argv, timeout=60, transform=None):
        print(f"Collecting {name} (limit {timeout}s)...", flush=True)
        started = time.monotonic()
        record = dict(file=name, command=list(map(str, argv)))
        output, errors = "", ""
        try:
            with tempfile.TemporaryFile() as out, tempfile.TemporaryFile() as err:
                proc = subprocess.Popen(argv, stdout=out, stderr=err, start_new_session=True)
                try:
                    while proc.poll() is None:
                        if time.monotonic() - started > timeout:
                            record["timeout"] = True
                            break
                        if os.fstat(out.fileno()).st_size + os.fstat(err.fileno()).st_size > LIMIT:
                            record["truncated"] = True
                            break
                        time.sleep(0.1)
                finally:
                    if proc.poll() is None:
                        # Only terminate this diagnostic command's own process group.
                        try:
                            os.killpg(proc.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                    record["exit_code"] = proc.wait()
                record["truncated"] = record.get("truncated", False) or (
                    os.fstat(out.fileno()).st_size + os.fstat(err.fileno()).st_size > LIMIT)
                out.seek(0)
                err.seek(0)
                output = out.read(LIMIT).decode("utf-8", "replace")
                errors = err.read(LIMIT).decode("utf-8", "replace")
            if transform:
                output = transform(output)
        except (OSError, ValueError) as exc:
            record["error"] = str(exc)
        record["elapsed_seconds"] = round(time.monotonic() - started, 2)
        self.commands.append(record)
        (self.root / name).write_text(output)
        if errors:
            (self.root / (name + ".stderr")).write_text(errors)
        incomplete = record.get("error") or record.get("timeout") or record.get("truncated") or record.get("exit_code") != 0
        print(f"  {'incomplete; see report' if incomplete else 'done'} ({record['elapsed_seconds']}s)", flush=True)
        return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--start", type=timestamp, help="RFC3339 start (default: 24 hours ago)")
    parser.add_argument("--end", type=timestamp, help="RFC3339 end (default: now)")
    parser.add_argument("--binary", default=shutil.which("pulse-macvz"), help="Installed pulse-macvz executable")
    parser.add_argument("--owner", default="server")
    parser.add_argument("--vm-home", type=Path, default=Path.home() / ".pulse/vz")
    parser.add_argument("--config", type=Path, help="Optional existing provider configuration; not copied")
    parser.add_argument("--output-dir", type=Path, default=Path(__file__).resolve().parent.parent / "test-results")
    args = parser.parse_args()
    if not args.binary:
        parser.error("pulse-macvz not found; pass --binary /path/to/pulse-macvz")
    end = args.end or dt.datetime.now(UTC)
    start = args.start or end - dt.timedelta(days=1)
    if start >= end:
        parser.error("--start must precede --end")
    if os.uname().sysname != "Darwin":
        parser.error("run on the affected macOS host")
    os.umask(0o077)
    args.output_dir.mkdir(parents=True, exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix="vz-restore-diag.", dir=args.output_dir)).resolve()
    collect = Collector(root)
    binary = str(Path(args.binary).resolve())
    home = args.vm_home.expanduser().resolve()
    print(f"Report: {root}\nWindow: {start.isoformat()} through {end.isoformat()}\n"
          "Read-only: no VM, service, permission, or power-setting changes.\n"
          "Run outside Safehouse; denied commands are recorded and collection continues.", flush=True)
    collect.save("collection.json", dict(start=start.isoformat(), end=end.isoformat(),
                 collected_at=dt.datetime.now(UTC).isoformat(), uid=os.getuid(), owner=args.owner,
                 vm_home=str(home), binary=binary, binary_stat=metadata(Path(binary))))

    collect.run("host.txt", ["/usr/bin/sw_vers"])
    collect.run("boot-time.txt", ["/usr/sbin/sysctl", "kern.boottime"])
    collect.run("disk-space.txt", ["/bin/df", "-h", str(home)])
    collect.run("power-settings.txt", ["/usr/bin/pmset", "-g", "custom"])
    collect.run("console-session.txt", ["/usr/sbin/ioreg", "-n", "Root", "-d1"],
                transform=lambda s: "\n".join(line for line in s.splitlines() if "IOConsoleUsers" in line) + "\n")
    collect.run("signing.txt", ["/usr/bin/codesign", "-d", "--verbose=4", binary])
    collect.run("entitlements.txt", ["/usr/bin/codesign", "-d", "--entitlements", ":-", binary])
    collect.run("signature-verification.txt", ["/usr/bin/codesign", "--verify", "--strict", binary])
    if shutil.which("go"):
        collect.run("build.txt", [shutil.which("go"), "version", "-m", binary])
    processes = collect.run("processes.txt", ["/bin/ps", "-axo", "pid,ppid,uid,lstart,etime,pcpu,comm"],
                            transform=lambda s: "\n".join(line for line in s.splitlines()
                                if any(word in line.lower() for word in ("pulse", "virtualization", "safehouse"))) + "\n")
    pids = [line.split()[0] for line in processes.splitlines() if line.split() and line.split()[0].isdigit()]
    if pids:
        collect.run("vm-open-files.txt", ["/usr/sbin/lsof", "-nP", "-p", ",".join(pids), "-Fn"],
                    transform=lambda s: "\n".join(line for line in s.splitlines()
                        if line.startswith("p") or line.endswith(("/disk.img", "/nvram.bin", "/state.vzvmsave"))) + "\n")

    flags = ["--owner", args.owner, "--vm-home", str(home)]
    if args.config:
        flags += ["--config", str(args.config.expanduser().resolve())]
    collect.run("status.json", [binary, "status", "--json", *flags])
    raw = collect.run("launches.json", [binary, "launches", "--json", "--since", start.isoformat(), "--limit", "0", *flags])
    try:
        launches = json.loads(raw)["launches"]
        lines = ["SUBMITTED UTC\tBASE\tSLOT\tLAUNCH\tRUNNER EXIT\tRESTORE RESULT\tJOB"]
        for item in sorted(launches, key=lambda x: x.get("submitted_at", "")):
            runtime = item.get("runtime") or {}
            tail = runtime.get("runner_log_tail", "")
            result = "permission denied" if "permission denied" in tail else "restored" if "native restore completed" in tail else "other/unknown"
            lines.append("\t".join(str(x) for x in (item.get("submitted_at"), item.get("base"), item.get("slot"),
                         item.get("launch_id"), runtime.get("runner_exit_code"), result, item.get("job_id"))))
        (root / "launch-timeline.tsv").write_text("\n".join(lines) + "\n")
    except (ValueError, KeyError, TypeError) as exc:
        (root / "launch-timeline-error.txt").write_text(str(exc))

    snapshots = []
    for directory in sorted((home / "vms").glob("*")):
        if not directory.is_dir() or directory.is_symlink():
            continue
        try:
            config = read_json(directory / "config.json")
            row = dict(vm=directory.name, directory=metadata(directory),
                       configuration={k: config[k] for k in ("os", "arch", "cpuCount", "memorySize", "vzVersion", "restoreRequired", "snapshot") if k in config})
            row["files"] = {name: metadata(directory / name) for name in ("disk.img", "nvram.bin", "state.vzvmsave", "pulse.run.log", "pulse.exit")}
            if (directory / "state.vzvmsave").is_file():
                try:
                    with (directory / "state.vzvmsave").open("rb") as stream:
                        row["saved_state_header_readable"] = len(stream.read(32)) == 32
                except OSError as exc:
                    row["saved_state_read_error"] = str(exc)
            snapshots.append(row)
        except (OSError, ValueError) as exc:
            snapshots.append(dict(vm=directory.name, error=str(exc)))
    collect.save("vm-metadata.json", snapshots)
    permission_paths = [home.parent, home, home / "vms"]
    for row in snapshots[:100]:
        directory = home / "vms" / row["vm"]
        permission_paths.append(directory)
        saved = directory / "state.vzvmsave"
        if saved.exists():
            permission_paths.append(saved)
    collect.run("filesystem-permissions.txt", ["/bin/ls", "-ldeO@", *map(str, permission_paths)])

    # No endpoint tokens, complete configuration, startup scripts, job payloads,
    # environment variables, keychain contents, disks, or RAM snapshots collected.
    log_args = ["/usr/bin/log", "show", "--style", "compact", "--info", "--debug", "--timezone", "UTC",
                "--start", start.strftime("%Y-%m-%d %H:%M:%S%z"), "--end", end.strftime("%Y-%m-%d %H:%M:%S%z")]
    predicates = {
        "virtualization.log": '(process CONTAINS[c] "virtualization" OR process == "pulse-macvz" OR subsystem CONTAINS[c] "virtualization") AND (eventMessage CONTAINS[c] "restore" OR eventMessage CONTAINS[c] "denied" OR eventMessage CONTAINS[c] "decrypt" OR eventMessage CONTAINS[c] "failed" OR eventMessage CONTAINS[c] "key")',
        "saved-state-security.log": '(subsystem BEGINSWITH "com.apple.security" OR process == "securityd" OR process CONTAINS[c] "virtualization") AND (eventMessage CONTAINS[c] "SecKeyCreateDecryptedData" OR eventMessage CONTAINS[c] "sepk" OR eventMessage CONTAINS[c] "keybag" OR eventMessage CONTAINS[c] "-25308" OR eventMessage CONTAINS[c] "errSecInteractionNotAllowed")',
        "lock-sleep-timeline.log": '(process == "loginwindow" OR process == "WindowServer" OR process == "powerd") AND (eventMessage CONTAINS[c] "lock" OR eventMessage CONTAINS[c] "unlock" OR eventMessage CONTAINS[c] "sleep" OR eventMessage CONTAINS[c] "wake")',
        "sandbox-denials.log": '(process == "kernel" OR process == "sandboxd") AND eventMessage CONTAINS[c] "deny" AND (eventMessage CONTAINS[c] "pulse" OR eventMessage CONTAINS[c] "virtualization" OR eventMessage CONTAINS[c] "vzvmsave")',
    }
    for name, predicate in predicates.items():
        collect.run(name, [*log_args, "--predicate", predicate])
    collect.save("commands.json", collect.commands)
    incomplete = [r["file"] for r in collect.commands if r.get("error") or r.get("timeout") or r.get("truncated") or r.get("exit_code") != 0]
    (root / "README.txt").write_text(
        "Read-only VZ restore incident collection. All unified-log timestamps are UTC.\n"
        "Launch history starts at the requested start and also includes subsequent launches through collection time.\n"
        "The current console snapshot does not establish whether the screen was locked during the incident.\n"
        "Empty system logs do not prove an event did not occur: retention and privacy may limit visibility.\n"
        "No VM boot/restore or maintenance was attempted. No host settings were changed.\n"
        "Includes local paths, job/tenant IDs, runner error text, and filtered system logs.\n"
        "Excludes guest job output, credentials, process arguments/environment, private keys, disks and saved RAM.\n"
        "commands.json records timeouts, truncation and failures; errors also appear in *.stderr.\n"
        "Incomplete commands: " + (", ".join(incomplete) if incomplete else "none") + "\n")
    archive = root.with_suffix(root.suffix + ".tar.gz")
    with tarfile.open(archive, "w:gz") as bundle:
        bundle.add(root, arcname=root.name)
    print(f"\nSaved: {archive}", flush=True)
    if incomplete:
        print("Partial collection: " + ", ".join(incomplete), flush=True)
    print("Send back the archive path. No VM or provider restart is needed.", flush=True)


if __name__ == "__main__":
    main()
