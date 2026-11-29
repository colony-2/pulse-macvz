#!/usr/bin/env python3
"""Seed an isolated registry cache with APFS clones; never adopt production VMs."""
import argparse
import ctypes
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import tempfile

FILES = ('config.json', 'disk.img', 'nvram.bin', 'verified.json')


def regular(path):
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError(f'Cache file must be regular: {path}')


def provenance(entry):
    regular(entry / 'verified.json')
    reference = json.loads((entry / 'verified.json').read_text())
    if not isinstance(reference, str) or hashlib.sha256(reference.encode()).hexdigest() != entry.name:
        raise ValueError(f'Cache provenance mismatch: {entry}')
    for name in FILES:
        regular(entry / name)
    return reference


def clonefile(source, destination):
    libc = ctypes.CDLL(None, use_errno=True)
    clone = libc.clonefile
    clone.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_int]
    clone.restype = ctypes.c_int
    if clone(os.fsencode(source), os.fsencode(destination), 0):
        error = ctypes.get_errno()
        raise OSError(error, 'APFS clone failed; no full-copy fallback: ' + os.strerror(error), str(source))
    os.chmod(destination, 0o600)


def seed(source_home, target_home, copy=clonefile):
    source, target = Path(source_home) / 'cache', Path(target_home) / 'cache'
    if source.resolve() == target.resolve():
        raise ValueError('Qualification and source cache must be separate')
    if not source.is_dir():
        raise ValueError(f'Existing registry cache not found: {source}; set PULSE_COLD_CACHE_HOME to the existing VZ home')
    target.mkdir(parents=True, exist_ok=True, mode=0o700)
    reused = 0
    for entry in sorted(source.iterdir()):
        if entry.is_symlink() or not entry.is_dir() or not (entry / 'verified.json').exists():
            continue
        # Importers hold this same lock while assembling/publishing cache entries.
        # Existing source locks are opened read-only; no source metadata is changed.
        with (source / (entry.name + '.lock')).open('rb') as source_lock:
            fcntl.flock(source_lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
            reference = provenance(entry)
            lock_fd = os.open(target / (entry.name + '.lock'), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
            with os.fdopen(lock_fd, 'r+b') as target_lock:
                fcntl.flock(target_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                destination = target / entry.name
                if destination.is_symlink():
                    raise ValueError(f'Refusing symlink cache entry: {destination}')
                if destination.exists():
                    if provenance(destination) != reference:
                        raise ValueError(f'Conflicting destination cache: {destination}')
                    print('Cache already available: ' + reference, flush=True)
                else:
                    stage = Path(tempfile.mkdtemp(prefix='.seed-', dir=target))
                    try:
                        for name in FILES:
                            copy(entry / name, stage / name)
                        os.rename(stage, destination)
                    finally:
                        if stage.exists():
                            shutil.rmtree(stage)
                    print('Reused existing registry image (APFS clone): ' + reference, flush=True)
                reused += 1
    if not reused:
        raise ValueError(f'No verified registry images found in {source}')
    print(f'{reused} existing registry images available without downloading image bytes.', flush=True)
    return reused


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source_home', type=Path)
    parser.add_argument('target_home', type=Path)
    args = parser.parse_args()
    seed(args.source_home, args.target_home)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError) as error:
        raise SystemExit(f'Cache reuse failed: {error}')
