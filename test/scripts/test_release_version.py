# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

import os
import shlex
import subprocess
import tempfile
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
PACKAGE_VERSION = ROOT / "tools/package-version.sh"
RELEASE_IMAGE = ROOT / "docker/release-image.sh"


class PackageVersionTest(unittest.TestCase):
    def convert(self, version, *tags):
        return subprocess.run(
            ["bash", str(PACKAGE_VERSION), version, *tags],
            capture_output=True,
            text=True,
            check=False,
        )

    def test_converts_versions_and_checks_matching_tags(self):
        for version, expected in (
            ("2.5.7", "2.5.7"),
            ("2.5.7-preview.0", "2.5.7~preview.0"),
            ("2.5.7-preview.1", "2.5.7~preview.1"),
            ("2.5.7-preview.10", "2.5.7~preview.10"),
        ):
            for tags in ((), ("blobfuse2-" + version,)):
                with self.subTest(version=version, tags=tags):
                    result = self.convert(version, *tags)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout, expected + "\n")

    def test_rejects_noncanonical_application_versions(self):
        for version in (
            "2.5.7~preview.1",
            "2.5.7.preview.1",
            "02.5.7",
            "2.05.7",
            "2.5.07",
            "2.5.7-preview.01",
            "2.5.7-preview",
            "2.5.7-preview.x",
            "2.5.7-preview.1.2",
            "2.5",
        ):
            with self.subTest(version=version):
                result = self.convert(version)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Invalid application version", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_rejects_mismatching_release_tags(self):
        for tag in (
            "",
            "blobfuse2-",
            "blobfuse2-2.5.7",
            "blobfuse2-2.5.7~preview.1",
            "blobfuse2-2.5.7-preview.2",
            "2.5.7-preview.1",
        ):
            with self.subTest(tag=tag):
                result = self.convert("2.5.7-preview.1", tag)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("does not match application version", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_package_previews_sort_before_final(self):
        versions = []
        for version in ("2.5.7-preview.2", "2.5.7-preview.10", "2.5.7"):
            result = self.convert(version)
            self.assertEqual(result.returncode, 0, result.stderr)
            versions.append(result.stdout.strip())
        for older, newer in zip(versions, versions[1:]):
            with self.subTest(older=older, newer=newer):
                subprocess.run(
                    ["dpkg", "--compare-versions", older, "lt", newer], check=True
                )


class ReleaseImageVersionTest(unittest.TestCase):
    def build(self, package_version, binary_version, log_line=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            package_root = root / "package"
            files = {
                "DEBIAN/control": (
                    "Package: blobfuse2\n"
                    f"Version: {package_version}\n"
                    "Architecture: amd64\n"
                    "Maintainer: Blobfuse2\n"
                    "Description: Release version test\n"
                ),
                "usr/bin/blobfuse2": (
                    "#!/bin/sh\n"
                    + (
                        f"printf '%s\\n' {shlex.quote(log_line)}\n"
                        if log_line
                        else ""
                    )
                    + "printf '%s\\n' "
                    + shlex.quote("blobfuse2 version " + binary_version)
                    + "\n"
                ),
                "etc/rsyslog.d/11-blobfuse2.conf": "",
                "etc/logrotate.d/blobfuse2": "",
            }
            for name, content in files.items():
                path = package_root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content, encoding="utf-8")
            (package_root / "usr/bin/blobfuse2").chmod(0o755)
            # dpkg-deb rejects a control directory outside 0755-0775, which the umask can cause.
            (package_root / "DEBIAN").chmod(0o755)
            package = root / "blobfuse2.deb"
            subprocess.run(
                ["dpkg-deb", "--build", str(package_root), str(package)],
                capture_output=True,
                text=True,
                check=True,
            )

            commands = root / "bin"
            commands.mkdir()
            docker = commands / "docker"
            docker.write_text(
                "#!/bin/bash\n"
                "set -euo pipefail\n"
                "printf '%s\\n' \"$*\" >> \"$DOCKER_LOG\"\n"
                "case $1 in\n"
                "  build) cp \"${@: -1}/blobfuse2\" \"$BUILT_BINARY\" ;;\n"
                "  run) \"$BUILT_BINARY\" --version ;;\n"
                "  *) echo \"Unexpected docker command: $*\" >&2; exit 1 ;;\n"
                "esac\n",
                encoding="utf-8",
            )
            docker.chmod(0o755)
            log = root / "docker.log"
            result = subprocess.run(
                ["bash", str(RELEASE_IMAGE), "build", "x86_64", str(package)],
                env={
                    **os.environ,
                    "PATH": str(commands) + os.pathsep + os.environ["PATH"],
                    "DOCKER_LOG": str(log),
                    "BUILT_BINARY": str(root / "built-blobfuse2"),
                },
                capture_output=True,
                text=True,
                check=False,
            )
            return result, log.read_text(encoding="utf-8")

    def test_accepts_stable_canonical_and_legacy_preview_binaries(self):
        for package_version, binary_version, image_version in (
            ("2.5.7", "2.5.7", "2.5.7"),
            ("2.5.7~preview.1", "2.5.7-preview.1", "2.5.7-preview.1"),
            ("2.5.6~preview.1", "2.5.6~preview.1", "2.5.6-preview.1"),
        ):
            with self.subTest(binary_version=binary_version):
                result, commands = self.build(package_version, binary_version)
                self.assertEqual(
                    result.returncode, 0, result.stdout + result.stderr
                )
                self.assertIn(
                    f"--tag blobfuse2containers.azurecr.io/"
                    f"azure-blobfuse2-x86_64.{image_version}:latest",
                    commands,
                )

    def test_ignores_log_lines_printed_without_syslog(self):
        result, _ = self.build(
            "2.5.7~preview.1",
            "2.5.7-preview.1",
            "Tue Dec  1 05:16:48.246 UTC 2026 : blobfuse2[1] : [] LOG_DEBUG "
            "[custom.go (24)]: initializePlugins: No plugins to load.",
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_rejects_a_binary_from_a_different_release(self):
        result, _ = self.build("2.5.7~preview.1", "2.5.7-preview.2")
        self.assertNotEqual(result.returncode, 0)
        # Under Azure Pipelines (TF_BUILD=True) release-image.sh reports failures on stdout.
        self.assertIn(
            "instead of 'blobfuse2 version 2.5.7-preview.1'",
            result.stdout + result.stderr,
        )


if __name__ == "__main__":
    unittest.main()
