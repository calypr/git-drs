"""Offline end-to-end tests. Put the current git-drs binary on PATH."""

import base64
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent


class TerraSetup(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.project = self.root / "new project"
        self.inventory = self.root / "inventory.tsv"
        self.uri = "drs://drs.anv0:v2_fixture"
        self.payload = self.root / "files/sub/file.bin"
        self.payload.parent.mkdir(parents=True)
        data = b"fixture"
        self.payload.write_bytes(data)
        self.digest = hashlib.sha256(data).hexdigest()
        md5 = base64.b64encode(hashlib.md5(data, usedforsecurity=False).digest()).decode()
        self.inventory.write_text(f"path\tmd5_hash\tfile_ref\tsize_in_bytes\n"
                                  f"sub/file.bin\t{md5}\t{self.uri}\t{len(data)}\n")
        self.mapping = self.project / ".git/drs/sha256.tsv"

    def command(self, *args, fail=False):
        result = subprocess.run(args, cwd=self.root, capture_output=True, text=True,
                                env=dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull))
        self.assertEqual(result.returncode == 0, not fail, result.stdout + result.stderr)
        return result.stderr if fail else result.stdout

    def setup_project(self, *args, fail=False):
        return self.command(sys.executable, "-B", HERE / "setup.py", self.project,
                            "--inventory", self.inventory, *args, fail=fail)

    def test_payload_and_failed_replacement(self):
        self.setup_project("--payloads", self.root / "files")
        expected = f"sha256\tdrs_uri\n{self.digest}\t{self.uri}\n"
        self.assertEqual(self.mapping.read_text(), expected)
        snapshot, = self.mapping.parent.glob("lookup/*.json")
        original = snapshot.read_bytes()
        self.assertIn(self.digest.encode(), original)
        self.assertIn(self.uri.encode(), original)
        self.payload.write_bytes(b"corrupt")
        error = self.command(sys.executable, HERE / "install_table.py", self.project,
                             "--payloads", self.root / "files", fail=True)
        self.assertIn("MD5 mismatch", error)
        self.assertEqual(snapshot.read_bytes(), original)
        self.assertEqual(self.mapping.read_text(), expected)

    def test_hash_after_hydration(self):
        self.setup_project()
        install = [sys.executable, HERE / "install_table.py", self.project]
        self.assertIn("size mismatch", self.command(*install, fail=True))
        (self.project / "sub/file.bin").write_bytes(self.payload.read_bytes())
        self.command(*install)
        self.assertIn(self.digest, self.mapping.read_text())
        staged = self.command("git", "-C", self.project, "show", ":sub/file.bin")
        self.assertIn("oid " + self.uri, staged)

    def test_track_only_inventory_paths(self):
        row = self.inventory.read_text().splitlines()[1]
        with self.inventory.open("a") as inventory:
            for path in ("other/nested/file.bin", "top.bin"):
                inventory.write(row.replace("sub/file.bin", path) + "\n")
        self.setup_project()
        git = ["git", "-C", self.project]
        selected = {"sub/file.bin", "other/nested/file.bin", "top.bin"}
        self.assertEqual(set(self.command(*git, "ls-files").splitlines()), selected | {".gitattributes"})
        self.assertEqual(set(self.command(*git, "drs", "pull", "anvil", "--dry-run").splitlines()), selected)
        for path in selected:
            self.assertIn("drs: ro", self.command(*git, "check-attr", "drs", "--", path))
        for path in ("sub/unlisted.bin", "other/top.bin"):
            self.assertIn("filter: unspecified", self.command(*git, "check-attr", "filter", "--", path))

    def test_inventory_then_checksums(self):
        self.assertIn("No table installed", self.setup_project())
        self.assertFalse(self.mapping.exists())
        git = ["git", "-C", self.project]
        self.assertEqual(self.command(*git, "drs", "pull", "anvil", "--dry-run").strip(),
                         "sub/file.bin")
        self.assertIn("oid " + self.uri, self.command(*git, "show", ":sub/file.bin"))
        self.assertEqual(self.command(*git, "ls-files").splitlines(), [".gitattributes", "sub/file.bin"])
        sidecar = self.root / "checksums.tsv"
        sidecar.write_text(f"drs_uri\tsha256\n{self.uri}\tsha256:{self.digest.upper()}\n")
        install = [sys.executable, HERE / "install_table.py", self.project, "--checksums", sidecar]
        self.command(*install)
        original = self.mapping.read_text()
        self.assertIn(self.digest, original)
        with sidecar.open("a") as f:
            f.write(f"{self.uri}\t{'0' * 64}\n")
        self.assertIn("conflicting", self.command(*install, fail=True))
        self.assertEqual(self.mapping.read_text(), original)

    def test_reject_escape(self):
        self.inventory.write_text(self.inventory.read_text().replace("sub/file.bin", "../escape"))
        self.assertIn("unsafe", self.setup_project(fail=True))
        self.assertFalse(self.project.exists())


if __name__ == "__main__":
    unittest.main()
