"""Run script/install.sh against stand-ins for curl and the package managers.

Nothing is downloaded or installed. PATH holds only the stand-ins and a few
basic tools, so a test can also take a tool away. The real installs are in
tests/release/install-in-container.sh.
"""
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "script/install.sh"
RELEASES = "https://github.com/ProxySQL/orchestrator/releases"
PACKAGES = ("orchestrator", "orchestrator-cli", "orchestrator-client")
BASIC_TOOLS = ("bash", "cat", "chmod", "mktemp", "rm", "sha256sum")
CHANGES_THE_SYSTEM = {"apt-get", "dnf", "yum", "zypper", "systemctl", "sudo"}

STAND_IN = Path(__file__).with_name("install_stand_in.py")


@unittest.skipUnless(Path("/usr/bin/dpkg").exists(), "needs dpkg to compare versions")
class InstallTestCase(unittest.TestCase):
    """A machine to install on. The default is Ubuntu on amd64, as root."""

    managers = ("dpkg", "dpkg-query", "dpkg-deb", "apt-get")
    arch = "amd64"

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.bin = self.root / "bin"
        self.tmp = self.root / "tmp dir"
        self.programs = self.root / "programs"
        for path in (self.bin, self.tmp, self.programs, self.root / "installed"):
            path.mkdir()
        for tool in BASIC_TOOLS:
            (self.bin / tool).symlink_to(shutil.which(tool, path="/usr/bin:/bin"))
        (self.bin / "python3").symlink_to(sys.executable)
        for tool in ("curl", "getconf", "id") + self.managers:
            (self.bin / tool).symlink_to(STAND_IN)
        self.conf = {"uid": 0, "libc": "glibc 2.39", "arch": self.arch, "curl_exit": 0,
                     "curl_seconds": 0, "update_exit": 0, "install_exit": 0,
                     "dpkg_owns_system": True, "deb_status": "installed",
                     "program_dir": str(self.programs), "program": "orchestrator"}
        self.program("orchestrator", "echo 4.32.1")
        self.program("orchestrator-client", "exit 1")
        for version in ("4.31.1", "4.32.1"):
            self.publish(version)
        self.make_latest("4.32.1")

    def program(self, name, body):
        path = self.programs / name
        path.write_text("#!/bin/sh\n%s\n" % body)
        path.chmod(0o755)

    def web(self, url):
        return self.root / "web" / url.split("://", 1)[1]

    def publish(self, version):
        """Put a release on the stand-in for GitHub, with every package in it."""
        folder = self.web("%s/download/v%s" % (RELEASES, version))
        folder.mkdir(parents=True)
        sums = []
        for package in PACKAGES:
            text = ("%s 1:%s\n" % (package, version)).encode()
            rpm_version = version.replace("-", "_")
            for name in ["%s_%s_%s.deb" % (package, version, a) for a in ("amd64", "arm64")] + \
                        ["%s-%s-1.%s.rpm" % (package, rpm_version, a) for a in ("x86_64", "aarch64")]:
                (folder / name).write_bytes(text)
                sums.append("%s  %s\n" % (hashlib.sha256(text).hexdigest(), name))
        (folder / "SHA256SUMS").write_text("".join(sums))
        return folder

    def make_latest(self, version):
        latest = self.web(RELEASES + "/latest/download")
        latest.mkdir(parents=True, exist_ok=True)
        shutil.copy(self.web("%s/download/v%s/SHA256SUMS" % (RELEASES, version)), latest)

    def installed(self, package="orchestrator"):
        path = self.root / "installed" / package
        return path.read_text() if path.exists() else None

    def environment(self):
        (self.root / "conf.json").write_text(json.dumps(self.conf))
        (self.root / "calls").write_text("")
        return {"PATH": str(self.bin), "FAKE_STATE": str(self.root), "TMPDIR": str(self.tmp)}

    def run_script(self, *args, script=None):
        """Run the script the way the docs do: Bash reads it from a pipe."""
        script = SCRIPT.read_text() if script is None else script
        if args[-1:] == ("orchestrator-client",):
            self.conf["program"] = "orchestrator-client"
        return subprocess.run([str(self.bin / "bash"), "-s", "--", *args], input=script, text=True,
                              capture_output=True, env=self.environment(), timeout=60)

    def calls(self, *tools):
        lines = (self.root / "calls").read_text().splitlines()
        return [call for call in map(json.loads, lines) if not tools or call[0] in tools]

    def check_success(self, result):
        self.assertEqual(result.returncode, 0, "should succeed, but printed: " + result.stderr)
        self.assertEqual(list(self.tmp.iterdir()), [], "temporary files should be gone")

    def check_refused(self, result, code, message):
        """It stops with this exit code, says why, and has changed nothing."""
        self.assertEqual(result.returncode, code, "wrong exit code. It printed: " + result.stderr)
        self.assertIn(message, result.stderr, "the error should say what is wrong")
        self.assertEqual(self.calls(*CHANGES_THE_SYSTEM), [], "no package manager should have run")
        self.assertEqual(list(self.tmp.iterdir()), [], "temporary files should be gone")


class WrongUsageTests(InstallTestCase):
    def test_wrong_arguments_stop_before_any_download(self):
        for args, message in (
                (["mysql"], "mysql"),
                (["--force"], "--force"),
                ([""], "unknown"),
                (["orchestrator client"], "orchestrator client"),
                (["orchestrator", "orchestrator-client"], "one package"),
                (["-v"], "-v needs a version"),
                (["-v", ""], "not a version"),
                (["-v", "latest"], "not a version"),
                (["-v", "4.32"], "not a version"),
                (["-v", "4.32.1;id"], "not a version"),
                (["-v", "../../evil"], "not a version"),
                (["-v", "4.32.1\n"], "not a version"),
                (["-v", "-h"], "not a version")):
            with self.subTest(args=args):
                self.check_refused(self.run_script(*args), 2, message)
                self.assertEqual(self.calls("curl"), [], "nothing should be downloaded")

    def test_a_user_who_is_not_root_is_told_to_use_sudo(self):
        self.conf["uid"] = 1000
        self.check_refused(self.run_script(), 2, "sudo")
        self.assertEqual(self.calls("curl"), [], "nothing should be downloaded")

    def test_help_needs_no_root_and_changes_nothing(self):
        self.conf["uid"] = 1000
        result = self.run_script("-h")
        self.assertEqual(result.returncode, 0, "help is not an error")
        for package in PACKAGES:
            self.assertIn(package, result.stdout, "help should name every package")
        self.assertEqual(self.calls(), [], "help should run nothing")


class UnsupportedSystemTests(InstallTestCase):
    def test_architectures_without_a_package(self):
        for arch in ("armhf", "i386", "riscv64", "x86_64", ""):
            with self.subTest(arch=arch):
                self.conf["arch"] = arch
                self.check_refused(self.run_script(), 2, "architecture")

    def test_system_without_a_known_package_manager(self):
        for tool in self.managers:
            (self.bin / tool).unlink()
        self.check_refused(self.run_script(), 2, "tar.gz")

    def test_dpkg_that_is_only_a_guest_on_the_system(self):
        self.conf["dpkg_owns_system"] = False
        self.check_refused(self.run_script(), 2, "tar.gz")

    def test_old_or_unknown_libc_stops_the_programs_that_need_it(self):
        for libc in ("glibc 2.31", "glibc 2.33", "glibc 2.4", "glibc 1.99", "", "nonsense"):
            for package in ("orchestrator", "orchestrator-cli"):
                with self.subTest(libc=libc, package=package):
                    self.conf["libc"] = libc
                    self.check_refused(self.run_script(package), 2, "glibc 2.34")
                    self.assertEqual(self.calls("curl"), [], "nothing should be downloaded")

    def test_old_libc_does_not_stop_the_client(self):
        self.conf["libc"] = "glibc 2.17"
        self.check_success(self.run_script("orchestrator-client"))
        self.assertEqual(self.installed("orchestrator-client"), "1:4.32.1")

    def test_new_enough_libc(self):
        for libc in ("glibc 2.34", "glibc 2.39", "glibc 2.100", "glibc 3.0"):
            with self.subTest(libc=libc):
                self.conf["libc"] = libc
                self.check_success(self.run_script())

    def test_missing_curl_is_named(self):
        (self.bin / "curl").unlink()
        self.check_refused(self.run_script(), 2, "curl")


class BadDownloadTests(InstallTestCase):
    def latest_sums(self):
        return self.web(RELEASES + "/latest/download/SHA256SUMS")

    def test_github_not_reachable(self):
        self.conf["curl_exit"] = 6
        self.check_refused(self.run_script(), 1, "could not download")

    def test_version_without_checksums(self):
        self.check_refused(self.run_script("-v", "4.31.0"), 1, "4.31.1")

    def test_changed_package(self):
        package = self.web(RELEASES + "/download/v4.32.1/orchestrator_4.32.1_amd64.deb")
        package.write_text("orchestrator 1:6.6.6\n")
        self.check_refused(self.run_script(), 1, "checksum")

    def test_package_that_is_listed_but_missing(self):
        self.web(RELEASES + "/download/v4.32.1/orchestrator_4.32.1_amd64.deb").unlink()
        self.check_refused(self.run_script(), 1, "could not download")

    def test_list_without_this_package(self):
        for text in ("", "<html>busy</html>\n", "abc  orchestrator_4.32.1_amd64.deb\n",
                     "%s  orchestrator_4.32.1_arm64.deb\n" % ("a" * 64),
                     "%s  orchestrator_../../x_amd64.deb\n" % ("a" * 64)):
            with self.subTest(text=text):
                self.latest_sums().write_text(text)
                self.check_refused(self.run_script(), 1, "no orchestrator package for amd64")

    def test_list_with_two_versions_of_this_package(self):
        self.latest_sums().write_text("".join(
            "%s  orchestrator_%s_amd64.deb\n" % ("a" * 64, v) for v in ("4.32.1", "4.33.0")))
        self.check_refused(self.run_script(), 1, "more than one")

    def test_release_that_holds_another_version(self):
        folder = self.web(RELEASES + "/download/v4.31.1")
        shutil.copy(self.latest_sums(), folder)
        self.check_refused(self.run_script("-v", "4.31.1"), 1, "4.32.1")

    def test_a_script_cut_off_anywhere_installs_nothing(self):
        text = SCRIPT.read_text().rstrip("\n")
        ends = [m.start() for m in re.finditer("\n", text)]
        cuts = sorted(set(ends + list(range(0, len(text), 41)) + list(range(len(text) - 60, len(text)))))
        env = self.environment()

        def run(cut):
            subprocess.run([str(self.bin / "bash"), "-s"], input=text[:cut], text=True,
                           capture_output=True, env=env, timeout=60)
        with concurrent.futures.ThreadPoolExecutor() as pool:
            list(pool.map(run, cuts))
        self.assertGreater(len(cuts), 100, "the test should have tried many places")
        self.assertEqual(self.calls(), [], "a script that is not complete should run nothing")

    def test_stopping_it_during_a_download_leaves_nothing_behind(self):
        self.conf["curl_seconds"] = 2
        for sent in (signal.SIGINT, signal.SIGTERM):
            with self.subTest(signal=sent.name):
                process = subprocess.Popen([str(self.bin / "bash"), str(SCRIPT)], env=self.environment(),
                                           stderr=subprocess.DEVNULL, start_new_session=True)
                deadline = time.monotonic() + 30
                while not self.calls("curl") and time.monotonic() < deadline:
                    time.sleep(0.05)
                self.assertTrue(self.calls("curl"), "the download should have started")
                os.killpg(process.pid, sent)
                self.assertNotEqual(process.wait(30), 0, "a stopped install is not a success")
                self.assertEqual(list(self.tmp.iterdir()), [], "temporary files should be gone")
                self.assertEqual(self.calls(*CHANGES_THE_SYSTEM), [], "nothing should be installed")


class InstallTests(InstallTestCase):
    """The same machine, with apt. The classes below run these with dnf and yum."""

    def test_each_package(self):
        for package in PACKAGES:
            with self.subTest(package=package):
                self.conf["program"] = "orchestrator"
                self.check_success(self.run_script(package))
                self.assertEqual(self.installed(package), "1:4.32.1", "the latest should be installed")

    def test_the_server_is_the_default(self):
        result = self.run_script()
        self.check_success(result)
        self.assertEqual(self.installed("orchestrator"), "1:4.32.1")
        self.assertIn("orchestrator-sample.conf.json", result.stdout, "it should say what to do next")

    def test_it_never_touches_a_service(self):
        self.check_success(self.run_script())
        self.assertEqual(self.calls("systemctl", "sudo"), [], "starting it is up to the person")

    def test_package_comes_from_the_numbered_release(self):
        self.check_success(self.run_script())
        urls = [call[-1] for call in self.calls("curl")]
        self.assertEqual(urls[0], RELEASES + "/latest/download/SHA256SUMS")
        self.assertTrue(urls[1].startswith(RELEASES + "/download/v4.32.1/"),
                        "a release published in between must not mix versions: " + urls[1])

    def test_options_work_before_and_after_the_package(self):
        for args in (["-v", "4.31.1", "orchestrator"], ["orchestrator", "-v", "v4.31.1"]):
            with self.subTest(args=args):
                self.check_success(self.run_script(*args))
                self.assertEqual(self.installed(), "1:4.31.1")
                (self.root / "installed/orchestrator").unlink()

    def test_installing_again_changes_nothing(self):
        self.check_success(self.run_script())
        result = self.run_script()
        self.check_success(result)
        self.assertIn("already installed", result.stdout)
        self.assertEqual(self.calls(*CHANGES_THE_SYSTEM), [], "no package manager should run")

    def test_upgrade(self):
        self.check_success(self.run_script("-v", "4.31.1"))
        result = self.run_script()
        self.check_success(result)
        self.assertEqual(self.installed(), "1:4.32.1")
        self.assertIn("restart", result.stdout, "the old version still runs until a restart")

    def test_older_version_only_when_asked(self):
        self.check_success(self.run_script())
        self.make_latest("4.31.1")
        self.check_refused(self.run_script(), 1, "-v 4.31.1")
        self.assertEqual(self.installed(), "1:4.32.1", "the newer version should stay")
        self.check_success(self.run_script("-v", "4.31.1"))
        self.assertEqual(self.installed(), "1:4.31.1", "-v should go back")

    def test_release_candidate(self):
        self.publish("4.33.0-rc1")
        self.check_success(self.run_script("-v", "4.33.0-rc1"))
        self.assertEqual(self.installed(), "1:4.33.0-rc1")

    def test_failed_install_is_reported(self):
        self.conf["install_exit"] = 1
        result = self.run_script()
        self.assertEqual(result.returncode, 1, "a failed install is not a success")
        self.assertIn("could not install", result.stderr)

    def test_program_that_does_not_start_is_reported(self):
        self.program("orchestrator", "echo \"GLIBC_2.99' not found\" >&2; exit 1")
        result = self.run_script()
        self.assertEqual(result.returncode, 1, "installed but not working is not a success")
        self.assertIn("doesn't start", result.stderr)
        self.assertIn("GLIBC_2.99", result.stderr, "the reason should be shown")

    def test_a_package_manager_that_does_nothing_is_reported(self):
        for manager in ("apt-get", "dnf", "yum"):
            if (self.bin / manager).is_symlink():
                (self.bin / manager).unlink()
                (self.bin / manager).symlink_to(shutil.which("true", path="/usr/bin:/bin"))
        result = self.run_script()
        self.assertEqual(result.returncode, 1, "nothing was installed, so it can't be a success")
        self.assertIn("isn't installed", result.stderr)


class Arm64Tests(InstallTestCase):
    arch = "arm64"

    def test_it_downloads_the_arm64_package(self):
        self.check_success(self.run_script())
        self.assertTrue(self.calls("curl")[1][-1].endswith("/orchestrator_4.32.1_arm64.deb"))


class AptTests(InstallTestCase):
    def test_a_broken_apt_source_of_somebody_else_is_no_reason_to_stop(self):
        self.conf["update_exit"] = 100
        self.check_success(self.run_script())
        self.assertEqual(self.installed(), "1:4.32.1")

    def test_removed_package_with_settings_left_is_not_installed(self):
        (self.root / "installed/orchestrator").write_text("1:4.32.1")
        self.conf["deb_status"] = "config-files"
        self.run_script()
        self.assertTrue(self.calls("apt-get"), "apt should install it again")


class DnfTests(InstallTests):
    managers = ("rpm", "dnf", "yum")
    arch = "x86_64"

    def test_dnf_is_used_before_yum(self):
        self.check_success(self.run_script())
        self.assertTrue(self.calls("dnf"))
        self.assertEqual(self.calls("yum"), [])


class DnfArm64Tests(InstallTestCase):
    managers = ("rpm", "dnf")
    arch = "aarch64"

    def test_it_downloads_the_aarch64_package(self):
        self.check_success(self.run_script())
        self.assertTrue(self.calls("curl")[1][-1].endswith("/orchestrator-4.32.1-1.aarch64.rpm"))


class StrangeVersionTests(InstallTestCase):
    managers = ("rpm", "dnf")
    arch = "x86_64"

    def test_a_version_that_could_run_as_code_never_reaches_rpm(self):
        """rpm --eval runs its text as Lua, so a quote in a version could end it."""
        for version in ('1") os.execute("id', "1%{lua:os.exit(0)}", "1 2", "1\n2"):
            with self.subTest(version=version):
                (self.root / "installed/orchestrator").write_text(version)
                self.check_refused(self.run_script(), 1, "unexpected version")
                evaluated = [call for call in self.calls("rpm") if "vercmp" in str(call)]
                self.assertEqual(evaluated, [], "rpm should not be asked to compare it")


class YumTests(InstallTests):
    managers = ("rpm", "yum")
    arch = "x86_64"


class ZypperTests(InstallTestCase):
    managers = ("rpm", "zypper")
    arch = "x86_64"

    def test_zypper_is_not_supported(self):
        self.check_refused(self.run_script(), 2, "tar.gz")


class DocumentationTests(unittest.TestCase):
    def test_every_documented_command_runs_this_script(self):
        script = "https://raw.githubusercontent.com/ProxySQL/orchestrator/master/script/install.sh"
        for page in ("docs/install.md", "docs/orchestrator-client.md"):
            with self.subTest(page=page):
                urls = re.findall(r"curl -fsSL (https://\S+/install\.sh)", (ROOT / page).read_text())
                self.assertTrue(urls, "the page should show the install command")
                self.assertEqual(set(urls), {script})


if __name__ == "__main__":
    unittest.main()
