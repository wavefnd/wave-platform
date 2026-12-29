#!/usr/bin/env python3
"""Exercise transfer scripts with temporary installations and a fake Docker CLI."""
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

REPOSITORY = Path(__file__).resolve().parents[1]


class ServerTransferTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="wave-transfer-test-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        (self.root / "bin").mkdir()
        self.command("docker", """
echo "$*" >> "$TRANSFER_TEST_LOG"
case "$*" in
  "compose ps -q wave-platform") echo "$RUNNING" ;;
  "compose start wave-platform") exit "$START_STATUS" ;;
esac
""")
        self.log = self.root / "docker.log"
        self.environment = {**os.environ, "PATH": f"{self.root / 'bin'}:{os.environ['PATH']}",
                            "TRANSFER_TEST_LOG": str(self.log), "RUNNING": "", "START_STATUS": "0",
                            "REAL_TAR": shutil.which("tar")}

    running_calls = ["compose ps -q wave-platform", "compose stop wave-platform",
                     "compose start wave-platform"]

    def command(self, name, script):
        path = self.root / "bin" / name
        path.write_text("#!/usr/bin/env bash\nset -eu\n" + script)
        path.chmod(0o755)

    def installation(self, name):
        destination = self.root / name
        destination.mkdir()
        for script in ("export-server.sh", "import-server.sh"):
            shutil.copy2(REPOSITORY / script, destination / script)
        return destination

    def run_script(self, installation, script, archive):
        return subprocess.run(["bash", str(installation / script), str(archive)],
                              env=self.environment, capture_output=True, text=True)

    def source(self, with_toolchains=False):
        source = self.installation("source")
        (source / ".env").write_text("TRANSFER_TEST_ONLY=1\n")
        (source / "data").mkdir()
        (source / "data" / "record").write_text("private fixture")
        if with_toolchains:
            (source / "toolchains").mkdir()
            (source / "toolchains" / "index.json").write_text('{"schema_version":1,"bundles":[]}')
            (source / "toolchains" / "sdk.tar.xz").write_bytes(b"SDK fixture")
        return source

    def export(self, with_toolchains):
        source = self.source(with_toolchains)
        archive = self.root / "transfer.tar.gz"
        result = self.run_script(source, "export-server.sh", archive)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(archive.stat().st_mode & 0o777, 0o600)
        return archive

    def test_missing_data_preserves_last_good_backup(self):
        archive = self.export(with_toolchains=False)
        original = archive.read_bytes()
        source = self.root / "source"
        (source / "data").rename(source / "missing")
        result = self.run_script(source, "export-server.sh", archive)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(archive.read_bytes(), original)
        self.assertEqual(self.log.read_text().splitlines(), ["compose ps -q wave-platform"])

    def test_private_staging_and_replacement(self):
        source = self.source(with_toolchains=True)
        archive = self.root / "backup dir" / "latest backup.tar.gz"
        trace = self.root / "staging.log"
        self.environment.update(RUNNING="container", TRACE=str(trace))
        self.command("tar", """
if [[ $1 == -czf ]]; then
  [[ -f $2 && $(stat -c %a "$2") == 600 ]]
  echo "$2" >> "$TRACE"
fi
exec "$REAL_TAR" "$@"
""")
        for record in (b"one", b"two"):
            (source / "data" / "record").write_bytes(record)
            result = self.run_script(source, "export-server.sh", archive)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(archive.stat().st_mode & 0o777, 0o600)
            with tarfile.open(archive) as contents:
                for key in (".env", "data/record", "toolchains/sdk.tar.xz"):
                    self.assertEqual(contents.extractfile(key).read(), (source / key).read_bytes())
            self.assertEqual(list(archive.parent.iterdir()), [archive])
        names = trace.read_text().splitlines()
        self.assertEqual(len(set(names)), 2)
        for path in map(Path, names):
            self.assertEqual(path.parent, archive.parent)
            self.assertNotEqual(path, archive)
        self.assertEqual(self.log.read_text().splitlines(), self.running_calls * 2)

    def test_staging_failure_leaves_backup_and_service_alone(self):
        source = self.source()
        archive = self.root / "backup.tar.gz"
        archive.write_bytes(b"previous")
        self.command("mktemp", "exit 44")
        result = self.run_script(source, "export-server.sh", archive)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(archive.read_bytes(), b"previous")
        self.assertFalse(self.log.exists())

    def test_export_failures_preserve_destination_and_service_state(self):
        source = self.source()
        folder = self.root / "backups"
        folder.mkdir()
        archive = folder / "backup.tar.gz"
        self.command("tar", """
if [[ $1 == -czf ]]; then
  case "$FAIL" in
    write) echo partial > "$2"; exit 42 ;;
    invalid) echo partial > "$2"; exit 0 ;;
    HUP|INT|TERM) "$REAL_TAR" "$@"; kill -s "$FAIL" "$PPID"; exit 0 ;;
  esac
fi
exec "$REAL_TAR" "$@"
""")
        self.command("mv", 'echo "publish failed" >&2; exit 43\n')
        for exists in (False, True):
            for running in ("", "container"):
                for failure in ("write", "invalid", "publish", "HUP", "INT", "TERM"):
                    with self.subTest(exists=exists, running=running, failure=failure):
                        self.log.write_text("")
                        if exists:
                            archive.write_bytes(b"last good backup")
                        self.environment.update(FAIL=failure, RUNNING=running)
                        result = self.run_script(source, "export-server.sh", archive)
                        self.assertNotEqual(result.returncode, 0)
                        signals = {"HUP": 129, "INT": 130, "TERM": 143}
                        if failure in signals:
                            self.assertEqual(result.returncode, signals[failure])
                        if failure == "publish":
                            self.assertIn("publish failed", result.stderr)
                        else:
                            self.assertNotIn("publish failed", result.stderr)
                        self.assertEqual(list(folder.iterdir()), [archive] if exists else [])
                        if exists:
                            self.assertEqual(archive.read_bytes(), b"last good backup")
                        calls = self.running_calls if running else ["compose ps -q wave-platform"]
                        self.assertEqual(self.log.read_text().splitlines(), calls)

    def test_restart_failure_is_reported_once_without_publishing(self):
        source = self.source()
        self.environment.update(RUNNING="container", START_STATUS="7")
        archive = self.root / "previous.tar.gz"
        archive.write_bytes(b"previous")
        result = self.run_script(source, "export-server.sh", archive)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("restart", result.stderr.lower())
        self.assertEqual(archive.read_bytes(), b"previous")
        self.assertEqual(self.log.read_text().splitlines(), self.running_calls)

    def test_destination_cannot_be_an_input(self):
        source = self.source(with_toolchains=True)
        (source / "alias").symlink_to(source / "data", target_is_directory=True)
        for name in (".env", "missing/../.env", "data/save.tar.gz", "toolchains/save.tar.gz",
                     "alias/save.tar.gz", "data/../data/save.tar.gz"):
            with self.subTest(name=name):
                result = self.run_script(source, "export-server.sh", name)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.log.exists())
        self.assertEqual((source / ".env").read_text(), "TRANSFER_TEST_ONLY=1\n")

    def test_round_trip_includes_public_downloads(self):
        archive = self.export(with_toolchains=True)
        with tarfile.open(archive) as contents:
            self.assertIn("toolchains/sdk.tar.xz", contents.getnames())
        destination = self.installation("destination")
        (destination / "toolchains").mkdir()
        (destination / "toolchains" / ".gitkeep").touch()
        result = self.run_script(destination, "import-server.sh", archive)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((destination / "toolchains" / "sdk.tar.xz").read_bytes(), b"SDK fixture")
        self.assertEqual((destination / "data" / "record").read_text(), "private fixture")
        self.assertEqual((destination / ".env").stat().st_mode & 0o777, 0o600)

    def test_legacy_archive_without_downloads(self):
        archive = self.export(with_toolchains=False)
        destination = self.installation("destination")
        result = self.run_script(destination, "import-server.sh", archive)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((destination / "data" / "record").is_file())

    def test_fresh_clone_with_tracked_downloads(self):
        archive = self.export(with_toolchains=True)
        destination = self.installation("destination")
        (destination / "toolchains").mkdir()
        (destination / "toolchains" / "sdk.tar.xz").write_bytes(b"SDK fixture")
        subprocess.run(["git", "init", "-q", str(destination)], check=True)
        subprocess.run(["git", "-C", str(destination), "add", "toolchains"], check=True)
        subprocess.run(["git", "-C", str(destination), "-c", "user.name=Transfer Test",
                        "-c", "user.email=test@example.invalid", "commit", "-qm", "Fixture"], check=True)
        result = self.run_script(destination, "import-server.sh", archive)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((destination / "toolchains" / "sdk.tar.xz").read_bytes(), b"SDK fixture")

    def test_existing_downloads_are_not_overwritten(self):
        archive = self.export(with_toolchains=True)
        destination = self.installation("destination")
        (destination / "toolchains").mkdir()
        existing = destination / "toolchains" / "sdk.tar.xz"
        existing.write_bytes(b"existing download")
        previous_calls = self.log.read_text()
        result = self.run_script(destination, "import-server.sh", archive)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("existing toolchain downloads", result.stderr)
        self.assertEqual(existing.read_bytes(), b"existing download")
        self.assertFalse((destination / ".env").exists())
        self.assertEqual(self.log.read_text(), previous_calls)


if __name__ == "__main__":
    unittest.main()
