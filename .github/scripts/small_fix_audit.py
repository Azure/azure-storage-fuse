# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""Deterministic admission and patch checks for the small-fix audit."""

import argparse
import collections
import json
import os
from pathlib import Path, PurePosixPath
import subprocess
import sys
import tempfile


BRANCH_PREFIX = "syeleti/auto-audit/"
EXCLUDED = ("component/file_cache/", "component/block_cache/")
SOURCE_ROOTS = ("cmd/", "common/", "component/", "internal/", "tools/health-monitor/")
INTERFACE_FILES = {"internal/component.go", "internal/mock_component.go"}
MAX_OPEN_PRS = 3
BATCH_SIZE = 5
MAX_FILES = 8
MAX_SOURCE_LINES = 150
MAX_TOTAL_LINES = 400


def git(*args, env=None):
    return subprocess.check_output(
        ["git", "-c", "core.hooksPath=/dev/null", *args], env=env
    ).decode("utf-8")


def api(endpoint, paginate=False):
    command = ["gh", "api", endpoint]
    if paginate:
        command.extend(["--paginate", "--slurp"])
    result = json.loads(subprocess.check_output(command))
    if paginate:
        if not isinstance(result, list) or not all(isinstance(p, list) for p in result):
            raise ValueError("Expected paginated GitHub API arrays")
        return [item for page in result for item in page]
    return result


def audit_prs(repository):
    pulls = api(f"repos/{repository}/pulls?state=open&per_page=100", paginate=True)
    return [
        pr
        for pr in pulls
        if pr["head"]["repo"] is not None
        and pr["head"]["repo"]["full_name"].casefold() == repository.casefold()
        and pr["head"]["ref"].startswith(BRANCH_PREFIX)
    ]


def branch_exists(repository, branch):
    refs = api(f"repos/{repository}/git/matching-refs/heads/{branch}")
    return any(ref["ref"] == f"refs/heads/{branch}" for ref in refs)


def source_file(name):
    return (
        name.startswith(SOURCE_ROOTS)
        and not name.startswith(EXCLUDED)
        and name.endswith(".go")
        and not name.endswith("_test.go")
        and "_test_" not in name
        and "mock" not in PurePosixPath(name).name
        and name not in INTERFACE_FILES
    )


def select_batch(names, run_number):
    packages = collections.defaultdict(list)
    for name in sorted(names):
        if source_file(name):
            packages[str(PurePosixPath(name).parent)].append(name)
    batches = [
        files[start : start + BATCH_SIZE]
        for files in packages.values()
        for start in range(0, len(files), BATCH_SIZE)
    ]
    return batches[(run_number - 1) % len(batches)] if batches else []


def output(**values):
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as stream:
        for key, value in values.items():
            stream.write(f"{key}={json.dumps(value) if not isinstance(value, str) else value}\n")


def preflight():
    repository = os.environ["GITHUB_REPOSITORY"]
    branch = BRANCH_PREFIX + os.environ["GITHUB_RUN_ID"]
    pulls = audit_prs(repository)
    if len(pulls) >= MAX_OPEN_PRS:
        print(f"::notice::Audit paused: {len(pulls)} automation PRs are open (limit 3).")
        output(admitted="false")
        return
    if branch_exists(repository, branch):
        print(f"::notice::Run already published {branch}; inspect it before retrying.")
        output(admitted="false")
        return

    files = select_batch(
        git("ls-files", "-z", "*.go").rstrip("\0").split("\0"),
        int(os.environ["GITHUB_RUN_NUMBER"]),
    )
    occupied = {
        str(PurePosixPath(item["filename"]).parent)
        for pr in pulls
        for item in api(
            f"repos/{repository}/pulls/{pr['number']}/files?per_page=100", paginate=True
        )
    }
    if not files or str(PurePosixPath(files[0]).parent) in occupied:
        print("::notice::No free batch this run; the next run rotates to the next batch.")
        output(admitted="false")
        return
    output(
        admitted="true",
        files=files,
        existing=[{"number": pr["number"], "title": pr["title"][:200]} for pr in pulls],
    )


def validate_tree(base, tree, files):
    if not files or len(files) > BATCH_SIZE or not all(source_file(p) for p in files):
        raise ValueError("Invalid audit batch")
    parents = {str(PurePosixPath(name).parent) for name in files}
    stats = git("diff", "--numstat", "--no-renames", "-z", base, tree)
    changes = [entry.split("\t", 2) for entry in stats.rstrip("\0").split("\0") if entry]
    if not changes or len(changes) > MAX_FILES:
        raise ValueError(f"Expected 1-{MAX_FILES} changed files")
    source_lines = 0
    total_lines = 0
    for added, deleted, name in changes:
        if any(ord(char) < 32 for char in name) or name.startswith(EXCLUDED):
            raise ValueError(f"Excluded or invalid path: {name!r}")
        is_test = name.endswith("_test.go") and str(PurePosixPath(name).parent) in parents
        is_doc = name == "CHANGELOG.md" or (name.startswith("doc/") and name.endswith(".md"))
        if name not in files and not is_test and not is_doc:
            raise ValueError(f"Change outside the selected batch and its tests/docs: {name}")
        if added == "-" or deleted == "-":
            raise ValueError(f"Binary changes are not allowed: {name}")
        lines = int(added) + int(deleted)
        total_lines += lines
        if name in files:
            source_lines += lines
    if not any(name in files for _, _, name in changes):
        raise ValueError("The patch must improve a selected source file")
    if source_lines > MAX_SOURCE_LINES or total_lines > MAX_TOTAL_LINES:
        raise ValueError(
            f"Patch too large: {source_lines}/{MAX_SOURCE_LINES} source lines, "
            f"{total_lines}/{MAX_TOTAL_LINES} total lines"
        )
    modes = git("diff", "--raw", "--no-renames", base, tree)
    if any(line.split()[1] not in {"100644", "000000"} for line in modes.splitlines()):
        raise ValueError("Symlinks, executable files, and submodules are not allowed")


def snapshot(base, files):
    git("add", "--all")
    tree = git("write-tree").strip()
    if tree == git("rev-parse", f"{base}^{{tree}}").strip():
        return None
    validate_tree(base, tree, files)
    return tree


def patch_tree(base, patch):
    if Path(patch).is_symlink():
        raise ValueError("Patch must not be a symlink")
    with tempfile.TemporaryDirectory() as directory:
        env = dict(os.environ, GIT_INDEX_FILE=str(Path(directory) / "index"))
        git("read-tree", base, env=env)
        git("apply", "--cached", "--whitespace=error-all", str(Path(patch).resolve()), env=env)
        return git("write-tree", env=env).strip()


def publish_check(base, files, patch, receipt_path):
    receipt = json.loads(Path(receipt_path).read_text(encoding="utf-8"))
    tree = patch_tree(base, patch)
    if receipt != {"base": base, "tree": tree}:
        raise ValueError("Captured PR patch does not match the tree that passed validation")
    validate_tree(base, tree, files)
    repository = os.environ["GITHUB_REPOSITORY"]
    if len(audit_prs(repository)) >= MAX_OPEN_PRS:
        raise ValueError("Three automation PRs are already open; publication blocked")
    if branch_exists(repository, BRANCH_PREFIX + os.environ["GITHUB_RUN_ID"]):
        raise ValueError("This run's branch already exists; reconcile it instead of republishing")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["preflight", "snapshot", "record", "publish-check"])
    parser.add_argument("--patch")
    parser.add_argument("--receipt")
    args = parser.parse_args()
    if args.command == "preflight":
        preflight()
        return
    if args.command == "record" and not args.receipt:
        parser.error("record requires --receipt")
    base = os.environ["GITHUB_SHA"]
    files = json.loads(os.environ["AUDIT_FILES"])
    if args.command == "publish-check":
        if not args.patch or not args.receipt:
            parser.error("publish-check requires --patch and --receipt")
        publish_check(base, files, args.patch, args.receipt)
        return
    tree = snapshot(base, files)
    if args.command == "snapshot":
        output(changed="true" if tree else "false", tree=tree or "")
    elif tree is None or tree != os.environ["AUDIT_VALIDATED_TREE"]:
        raise ValueError("Tests changed the candidate tree; refusing to publish")
    else:
        Path(args.receipt).write_text(json.dumps({"base": base, "tree": tree}), encoding="utf-8")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        print(f"::error::Small-fix audit: {error}", file=sys.stderr)
        sys.exit(1)
