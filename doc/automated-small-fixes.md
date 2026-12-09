# Automated small-fix audit

The [small-fix audit](../.github/workflows/small-fix-audit.md) runs on GitHub-hosted
Linux runners every two hours, at minute 23 UTC, and can also be dispatched manually.
It needs no running developer machine. Merge this setup before enabling it.
GitHub schedules are best-effort, not exact-time guarantees.

## One-time enablement

1. Enable GitHub Actions and the organization's **Allow use of Copilot CLI billed
   to the organization** policy. Inference uses `copilot-requests: write` and the
   per-run Actions token. Copilot inference is billed to the organization; the
   workflow limits each agent to 40 turns, 80 tool calls, and a 60-minute job.
2. Install a dedicated GitHub App on **only Azure/azure-storage-fuse**, with
   **Contents: read and write**, **Issues: read and write**, and **Pull requests:
   read and write** (the pinned publisher requests all three). Allow this
   App under the repository's Actions/PR policies, but do not grant it a branch-rule
   bypass or administrator access. Its installation token is minted only in the
   trusted publishing jobs, not supplied to the audit agent. Using an App also
   allows published PRs to trigger ordinary downstream CI instead of being
   suppressed by Actions' `GITHUB_TOKEN` recursion protection.
3. Add repository Actions variable `BLOBFUSE_AUDIT_APP_ID` with the App's client ID,
   and secret `BLOBFUSE_AUDIT_APP_PRIVATE_KEY` with its private key.
4. Set repository Actions variable `BLOBFUSE_AUDIT_ENABLED` to `true`. To pause new
   runs, set it to `false` or disable **Small-fix audit** in Actions. This does not
   cancel an already-running workflow; cancel that run separately if necessary.

Only the upstream repository's `main` branch is admitted. Forks and manual
dispatches on other branches cannot run the audit.

## Review load and failure behavior

- At most **three open automation PRs**, including drafts. Ordinary PRs do not
  consume these slots. PRs are identified by their same-repository
  `syeleti/auto-audit/` source branch, not by a removable label.
- One workflow-wide concurrency group serializes admission, agent execution,
  validation, and publication. Do not add a separate publisher using this branch
  namespace without sharing the same concurrency group and capacity checks.
- Admission and publication query all pages of GitHub's open-PR API. An API error
  blocks progress; it is not interpreted as an empty list.
- Each run uses its run ID as a stable branch suffix. Re-running after a branch was
  published stops rather than opening a duplicate. If a failed publication leaves
  a branch without a PR, inspect that branch and reconcile it manually before
  retrying. Existing branches are never force-recreated.
- Each PR targets `main`, requests review from `syeleti-msft`, and contains only one
  concern. There is no auto-merge, stacked PR, issue fallback, or failure-issue spam.
- Scope, size, test, or detection failures prevent publication. Inspect the Actions
  run for diagnostics. A run finding nothing suitable creates no PR.

## Bounded context and patch scope

Before spending inference tokens, a Python controller chooses at most five
production Go files from one directory. The monotonically increasing GitHub
workflow run number rotates sorted batches; this is a durable cursor without a
growing conversation, an audit-report commit, or an external database. A batch
whose directory is already covered by an open audit PR is skipped.

Every run gets a fresh agent session. The prompt requires targeted file sections,
bounded searches, and on-demand caller/test reads rather than a codebase dump.
These reading budgets are prompt guidance, not a filesystem read sandbox.
Both `component/file_cache/` and `component/block_cache/` are excluded from
discovery and edits; full validation can still execute their tests.

Publication independently rejects edits outside the selected source batch, its
same-directory `*_test.go` files, `CHANGELOG.md`, and directly related Markdown
under `doc/`. It also rejects excluded paths (including deletions/renames), binary
files, symlinks, executable files, more than eight changed files, more than 150
added/deleted production lines, or more than 400 total added/deleted lines.
It rejects the entire patch, rather than silently dropping disallowed files.
Public component interfaces and generated mocks are not discovery candidates.

After the agent finishes, fixed workflow steps run `make verify`. Changes to
libfuse or handlemap also require the callback benchmark, fuse2 libfuse tests, and
FUSE integration tests. The agent must additionally run required regression,
race/hang, and mount-visible checks or decline to propose the fix. No Azure
credentials are available or needed.

The successful validation records an exact Git tree ID. The trusted publisher
reconstructs the captured mail patch in a temporary Git index and requires the
same tree before rechecking capacity. An early PR request followed by more edits
cannot publish an untested snapshot.

## Maintaining the workflow

Edit the Markdown source, not the generated `.lock.yml`. Compile with the pinned
version and commit both files:

```bash
gh extension install github/gh-aw --pin v1.4.8
gh aw compile small-fix-audit --no-check-update
python3 -m unittest discover -s test/scripts -p 'test_small_fix_audit.py' -v
```

The dedicated check workflow runs these tests and detects stale generated YAML.
Compiler upgrades need explicit review, including the thin adapter to the pinned
runtime's `resolve_transport_paths.cjs` helper and mail-patch transport.

References:

- [GitHub Agentic Workflows](https://github.github.com/gh-aw/)
- [Copilot CLI organization authentication](https://docs.github.com/en/copilot/how-tos/copilot-cli/use-copilot-cli-in-actions)
- [Safe-output PR publishing](https://github.github.com/gh-aw/reference/safe-outputs-pull-requests/)
