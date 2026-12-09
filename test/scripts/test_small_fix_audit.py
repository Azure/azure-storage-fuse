# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock


SCRIPT = Path(__file__).resolve().parents[2] / ".github/scripts/small_fix_audit.py"
SPEC = importlib.util.spec_from_file_location("small_fix_audit", SCRIPT)
audit = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(audit)
REPOSITORY = "Azure/azure-storage-fuse"


def pull(number, branch=None, repository=REPOSITORY, draft=False):
    return {
        "number": number,
        "title": f"Fix {number}",
        "draft": draft,
        "head": {
            "ref": branch or f"{audit.BRANCH_PREFIX}{number}",
            "repo": {"full_name": repository},
        },
    }


class AdmissionTest(unittest.TestCase):
    def test_paginates_and_counts_drafts_without_counting_other_prs(self):
        pages = [[pull(1), pull(2, draft=True), pull(3, branch="manual")],
                 [pull(4), pull(5, repository="someone/fork")]]
        with mock.patch.object(subprocess, "check_output", return_value=json.dumps(pages).encode()) as run:
            self.assertEqual([pr["number"] for pr in audit.audit_prs(REPOSITORY)], [1, 2, 4])
        self.assertIn("--paginate", run.call_args.args[0])
        self.assertIn("--slurp", run.call_args.args[0])

    def test_api_failure_is_not_an_empty_pr_list(self):
        with mock.patch.object(subprocess, "check_output", side_effect=subprocess.CalledProcessError(1, "gh")):
            with self.assertRaises(subprocess.CalledProcessError):
                audit.audit_prs(REPOSITORY)

    def test_three_prs_stop_before_discovery(self):
        with mock.patch.dict(os.environ, GITHUB_REPOSITORY=REPOSITORY, GITHUB_RUN_ID="9"):
            with mock.patch.object(audit, "audit_prs", return_value=[pull(1), pull(2), pull(3)]):
                with mock.patch.object(audit, "output") as output, mock.patch.object(audit, "git") as git:
                    with contextlib.redirect_stdout(io.StringIO()):
                        audit.preflight()
                    output.assert_called_once_with(admitted="false")
                    git.assert_not_called()

    def test_two_prs_admit_a_free_batch(self):
        env = {
            "GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "9",
            "GITHUB_RUN_NUMBER": "1",
        }
        with mock.patch.dict(os.environ, env):
            with mock.patch.object(audit, "audit_prs", return_value=[pull(1), pull(2)]):
                with mock.patch.object(audit, "branch_exists", return_value=False):
                    with mock.patch.object(audit, "git", return_value="common/example.go\0"):
                        with mock.patch.object(audit, "api", return_value=[]):
                            with mock.patch.object(audit, "output") as output:
                                audit.preflight()
        self.assertEqual(output.call_args.kwargs["admitted"], "true")
        self.assertEqual(output.call_args.kwargs["files"], ["common/example.go"])

    def test_rotates_bounded_single_directory_batches_without_excluded_files(self):
        files = [f"common/file{i}.go" for i in range(7)] + [
            "cmd/mount.go", "common/file_test.go", "internal/component.go",
            "component/file_cache/file.go", "component/block_cache/block.go",
        ]
        batches = [audit.select_batch(files, i) for i in range(1, 4)]
        self.assertEqual([len(batch) for batch in batches], [1, 5, 2])
        self.assertEqual(audit.select_batch(files, 4), batches[0])
        self.assertEqual(set(sum(batches, [])), {f"common/file{i}.go" for i in range(7)} | {"cmd/mount.go"})


class PatchTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.old_cwd = Path.cwd()
        os.chdir(self.root)
        self.addCleanup(os.chdir, self.old_cwd)
        self.run_git("init", "-q")
        self.run_git("config", "user.name", "Test")
        self.run_git("config", "user.email", "test@example.invalid")
        self.write("common/example.go", "package common\n")
        self.write("component/file_cache/original.go", "package file_cache\n")
        self.write("component/block_cache/original.go", "package block_cache\n")
        self.run_git("add", ".")
        self.run_git("commit", "-qm", "base")
        self.base = self.run_git("rev-parse", "HEAD").strip()
        self.files = ["common/example.go"]

    def run_git(self, *args):
        return subprocess.check_output(["git", *args], stderr=subprocess.PIPE).decode()

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")

    def stage_tree(self):
        self.run_git("add", "--all")
        return self.run_git("write-tree").strip()

    def validate(self):
        audit.validate_tree(self.base, self.stage_tree(), self.files)

    def test_accepts_exact_source_line_limit_with_related_tests(self):
        self.write("common/example.go", "package common\n" + "// line\n" * 150)
        self.write("common/example_test.go", "package common\n")
        self.validate()

    def test_rejects_source_line_limit_plus_one(self):
        self.write("common/example.go", "package common\n" + "// line\n" * 151)
        with self.assertRaisesRegex(ValueError, "Patch too large"):
            self.validate()

    def test_total_line_limit_counts_tests_and_documentation(self):
        self.write("common/example.go", "package common\n// improvement\n")
        self.write("common/example_test.go", "// test line\n" * 399)
        self.validate()
        self.write("doc/extra.md", "one line too many\n")
        with self.assertRaisesRegex(ValueError, "Patch too large"):
            self.validate()

    def test_rejects_binary_source_changes(self):
        (self.root / "common/example.go").write_bytes(b"binary\0content")
        with self.assertRaisesRegex(ValueError, "Binary"):
            self.validate()

    def test_rejects_excluded_edits_deletions_and_renames(self):
        for directory in ("file_cache", "block_cache"):
            original = self.root / f"component/{directory}/original.go"
            for operation in ("edit", "delete", "rename"):
                with self.subTest(directory=directory, operation=operation):
                    self.run_git("restore", "--source", self.base, "--staged", "--worktree", ".")
                    renamed = self.root / "common/renamed_test.go"
                    if renamed.exists():
                        renamed.unlink()
                    self.write("common/example.go", "package common\n// improvement\n")
                    if operation == "edit":
                        original.write_text("package changed\n", encoding="utf-8")
                    elif operation == "delete":
                        original.unlink()
                    else:
                        original.rename(renamed)
                    with self.assertRaisesRegex(ValueError, "Excluded"):
                        self.validate()

    def test_rejects_out_of_batch_source_and_automation_controls(self):
        for name in ("common/other.go", "cmd/outside_test.go", ".github/workflows/escape.yml"):
            with self.subTest(name=name):
                self.write(name, "unrelated\n")
                with self.assertRaisesRegex(ValueError, "outside the selected batch"):
                    self.validate()
                (self.root / name).unlink()
                self.run_git("add", "--all")

    def test_rejects_symlink_even_when_its_name_is_allowed(self):
        (self.root / "common/example.go").unlink()
        (self.root / "common/example.go").symlink_to("../Makefile")
        with self.assertRaisesRegex(ValueError, "Symlinks"):
            self.validate()

    def test_captured_mail_patch_must_equal_the_validated_tree(self):
        self.write("common/example.go", "package common\n// improvement\n")
        tree = self.stage_tree()
        self.run_git("commit", "-qm", "improvement")
        patch = self.root / "candidate.patch"
        patch.write_text(self.run_git("format-patch", "--stdout", "-1"), encoding="utf-8")
        self.assertEqual(audit.patch_tree(self.base, patch), tree)
        receipt = self.root / "receipt.json"
        receipt.write_text(json.dumps({"base": self.base, "tree": tree}), encoding="utf-8")
        env = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "9"}
        with mock.patch.dict(os.environ, env), mock.patch.object(audit, "audit_prs", return_value=[]):
            with mock.patch.object(audit, "branch_exists", return_value=False):
                audit.publish_check(self.base, self.files, patch, receipt)
                self.write("common/example.go", "package common\n// later, untested change\n")
                receipt.write_text(json.dumps({"base": self.base, "tree": self.stage_tree()}), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "does not match"):
                    audit.publish_check(self.base, self.files, patch, receipt)

    def test_rechecks_capacity_and_refuses_retry_after_publication(self):
        self.write("common/example.go", "package common\n// improvement\n")
        tree = self.stage_tree()
        self.run_git("commit", "-qm", "improvement")
        patch = self.root / "candidate.patch"
        patch.write_text(self.run_git("format-patch", "--stdout", "-1"), encoding="utf-8")
        receipt = self.root / "receipt.json"
        receipt.write_text(json.dumps({"base": self.base, "tree": tree}), encoding="utf-8")
        env = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "9"}
        with mock.patch.dict(os.environ, env), mock.patch.object(audit, "audit_prs") as pulls:
            pulls.return_value = [pull(1), pull(2), pull(3, draft=True)]
            with self.assertRaisesRegex(ValueError, "Three automation PRs"):
                audit.publish_check(self.base, self.files, patch, receipt)
            pulls.return_value = []
            with mock.patch.object(audit, "branch_exists", return_value=True):
                with self.assertRaisesRegex(ValueError, "already exists"):
                    audit.publish_check(self.base, self.files, patch, receipt)


if __name__ == "__main__":
    unittest.main()
