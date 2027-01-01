"""Pack a small tree with make_tarball from build.sh, and look at the owners."""
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
BUILD_USER = 1001


class TarballOwnerTests(unittest.TestCase):
    def setUp(self):
        self.build = (ROOT / "build.sh").read_text()

    def pack(self, tar):
        """Return what is in a tarball that this tar made from files of a build user."""
        function = re.search(r"^make_tarball\(\) \{\n.*?^\}\n", self.build, re.MULTILINE | re.DOTALL)
        self.assertIsNotNone(function, "build.sh should have the function make_tarball")
        with tempfile.TemporaryDirectory() as scratch:
            tree = Path(scratch) / "a tree"
            (tree / "etc/systemd").mkdir(parents=True)
            (tree / "etc/systemd/orchestrator.service").write_text("[Unit]\n")
            if os.geteuid() == 0:
                for path in [tree, *tree.rglob("*")]:
                    os.chown(path, BUILD_USER, BUILD_USER)
            (Path(scratch) / "bin").mkdir()
            (Path(scratch) / "bin/tar").symlink_to(tar)
            env = dict(os.environ, PATH=scratch + "/bin" + os.pathsep + os.environ["PATH"])
            result = Path(scratch) / "result.tar.gz"
            subprocess.run(["bash", "-e", "-c", function[0] + 'make_tarball "$@"', "build.sh", tree, result],
                           env=env, check=True)
            with tarfile.open(result) as tarball:
                return tarball.getmembers()

    def check_owner(self, tar):
        members = self.pack(tar)
        self.assertEqual(len(members), 4, "the whole tree should be in it")
        for member in members:
            with self.subTest(path=member.name):
                self.assertEqual((member.uid, member.gid), (0, 0), "root should own it")
                self.assertIn(member.uname, ("", "root"), "tar uses the name before the number")
                self.assertIn(member.gname, ("", "root"), "tar uses the name before the number")

    def test_root_owns_everything(self):
        """People unpack it in / as root, and tar then gives these owners to /etc too."""
        self.check_owner(shutil.which("tar"))

    @unittest.skipUnless(shutil.which("bsdtar"), "needs bsdtar, the tar of macOS")
    def test_root_owns_everything_with_the_tar_of_macos(self):
        self.check_owner(shutil.which("bsdtar"))

    def test_every_tarball_is_made_that_way(self):
        packing = [line for line in self.build.splitlines() if re.search(r"\btar\b.* -c", line)]
        self.assertEqual(len(packing), 1, "only make_tarball should call tar: %s" % packing)
        self.assertGreaterEqual(self.build.count("make_tarball $build_path/"), 4)


if __name__ == "__main__":
    unittest.main()
