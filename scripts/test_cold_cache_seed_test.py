import fcntl
import hashlib
import importlib.util
import json
from pathlib import Path
import shutil
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('seed', Path(__file__).with_name('seed-vz-cold-cache.py'))
seed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(seed)


class CacheReuse(unittest.TestCase):
    def source(self, root):
        reference = 'example.test/image@sha256:' + 'a' * 64
        entry = root / 'cache' / hashlib.sha256(reference.encode()).hexdigest()
        entry.mkdir(parents=True)
        for name in seed.FILES:
            (entry / name).write_text(json.dumps(reference) if name == 'verified.json' else name)
        (entry.parent / (entry.name + '.lock')).touch()
        return entry

    def test_reuses_complete_entries_and_resume_does_not_recopy(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp); source = root/'source'; target = root/'target'
            entry = self.source(source)
            before = {p.name: p.read_bytes() for p in entry.iterdir()}
            copied = []
            def copy(a, b):
                copied.append(a.name); shutil.copyfile(a, b)
            self.assertEqual(seed.seed(source, target, copy), 1)
            self.assertEqual(copied, list(seed.FILES))
            copied.clear()
            self.assertEqual(seed.seed(source, target, copy), 1)
            self.assertEqual(copied, [])
            self.assertEqual(before, {p.name: p.read_bytes() for p in entry.iterdir()})
            # A qualification clone has an independent writable disk.
            (target/'cache'/entry.name/'disk.img').write_text('changed clone')
            self.assertEqual((entry/'disk.img').read_text(), 'disk.img')

    def test_partial_clone_is_not_published(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp); entry = self.source(root/'source')
            def fail(a,b):
                shutil.copyfile(a,b)
                raise OSError('clone interrupted')
            with self.assertRaises(OSError): seed.seed(root/'source',root/'target',fail)
            self.assertFalse((root/'target/cache'/entry.name).exists())
            self.assertFalse(list((root/'target/cache').glob('.seed-*')))

    def test_busy_or_invalid_source_is_not_copied(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); entry=self.source(root/'source')
            with (entry.parent/(entry.name+'.lock')).open('rb') as lock:
                fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
                with self.assertRaises(BlockingIOError): seed.seed(root/'source',root/'target',shutil.copyfile)
            (entry/'verified.json').write_text(json.dumps('wrong reference'))
            with self.assertRaises(ValueError): seed.seed(root/'source',root/'target',shutil.copyfile)
            with self.assertRaises(ValueError): seed.seed(root/'source',root/'source',shutil.copyfile)
