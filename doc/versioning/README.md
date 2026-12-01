# Release versioning

Application versions and Linux package versions represent the same release using
different formats:

| Context | Stable | Preview |
| --- | --- | --- |
| Source, binary output, new changelog entries | `2.5.7` | `2.5.7-preview.1` |
| GitHub release tag | `blobfuse2-2.5.7` | `blobfuse2-2.5.7-preview.1` |
| Container version | `2.5.7` | `2.5.7-preview.1` |
| DEB/RPM package version | `2.5.7` | `2.5.7~preview.1` |

[SemVer](https://semver.org/#spec-item-9) uses `-` for prereleases; `~` is not valid
SemVer. Linux packages use `~` so that a preview sorts before the final release.
A hyphen separates a Debian package revision or an RPM release component instead:

- [Debian Policy, Version](https://www.debian.org/doc/debian-policy/ch-controlfields.html#s-f-version):
  a tilde sorts before everything, including the end of a version.
- [RPM version documentation](https://rpm.org/docs/latest/man/rpm-version.7):
  tilde denotes prereleases; a hyphen is not allowed inside VERSION or RELEASE.

## Preparing a release

1. Set `blobfuse2Version_` in [common/types.go](../../common/types.go) to `X.Y.Z`
   or `X.Y.Z-preview.N`. Numeric fields must not have leading zeroes.
2. Use `blobfuse2-<application-version>` as the release pipeline's tag, and select
   **Post as PreRelease** for a preview. The pipeline checks the version format
   and tag before packaging. The default `blobfuse2-` placeholder is allowed only
   when **Post Release on Github** is disabled.
3. [package-version.sh](../../tools/package-version.sh) converts the preview
   suffix only at the packaging boundary. Package metadata and artifact filenames
   retain `~preview.N`; binary output and container versions use `-preview.N`.

For example:

```bash
bash tools/package-version.sh 2.5.7-preview.1 blobfuse2-2.5.7-preview.1
# 2.5.7~preview.1
```

Existing published releases and changelog entries must not be renamed or replaced.
The runtime parser and release-container checks continue to accept historical
binaries reporting `~preview.N`.

Run the focused checks from the repository root (Bash, Python 3 and dpkg required):

```bash
python3 -m unittest discover -s test/scripts -p 'test_release_version.py'
go test -tags=unittest,fuse3 -timeout=2m ./common -run '^TestVersionTestSuite$'
```
