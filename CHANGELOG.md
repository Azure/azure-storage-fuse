## 2.5.7 (Unreleased)
This release includes all changes of [2.5.7-preview.1](https://github.com/Azure/azure-storage-fuse/releases/tag/blobfuse2-2.5.7-preview.1), listed below.

**Breaking Changes**
- `azstorage.block-size-mb` now rejects negative values and values above 4,000 MiB at mount time and on reload. If a previously accepted configuration exceeds that limit, lower it before upgrading. ([PR #2625](https://github.com/Azure/azure-storage-fuse/pull/2625))
- Always disable HTTP transport-layer decompression in `azstorage`, so blobs with `Content-Encoding` (such as `gzip`) are always read as their exact stored bytes across whole, ranged, retried, and cached reads on both block blob and ADLS Gen2 mounts. Previously, Go's HTTP transport negotiated and applied `gzip` decompression per ranged `206 Partial Content` response when `disable-compression` was `false` (the default), returning inconsistent decompressed slices depending on read or block size and failing or crashing `file_cache` downloads on `gzip`-encoded blobs. `azstorage.disable-compression` and `--disable-compression` now default to `true` and are deprecated; setting `false` logs a warning and is ignored. ([PR #2558](https://github.com/Azure/azure-storage-fuse/pull/2558))
- With libfuse 3.12 and later, `max-fuse-threads` in the `libfuse` section now sets the maximum number of libfuse threads (default 128), and the kernel's `max_background`, the number of background reads and writes in flight, to 3/4 of it (96 by default). It used to set only `max_background`. Each thread that has served a write keeps a 1 MiB buffer, up to about 140 MB with 128 threads, so lower `max-fuse-threads` on systems with little memory. With older libfuse and fuse2, it still sets only `max_background`. ([Issue #2513](https://github.com/Azure/azure-storage-fuse/issues/2513), [PR #2530](https://github.com/Azure/azure-storage-fuse/pull/2530))
- Changes to `file_cache` settings, including `timeout-sec` and `max-size-mb`, no longer take effect on a running mount. Blobfuse2 logs a warning when these settings change; remount to apply them. Changes to `logging` still take effect immediately. ([PR #2615](https://github.com/Azure/azure-storage-fuse/pull/2615))

**Features**
- Add the `--max-fuse-threads` mount option, which sets `libfuse.max-fuse-threads` on the command line, for example in the mount options of the Azure Blob CSI driver. ([PR #2531](https://github.com/Azure/azure-storage-fuse/pull/2531))

**Bug Fixes**
- Look up `.Trash`, `.Trash-1000`, `.xdg-volume-info` and `autorun.inf` in the root of a mount like any other name. Previously, `stat` and `open` of these files or directories failed with `ENOENT`, even when they were in the container and `ls` listed them. Creating one also failed with `ENOENT`, after it had been created in the container. As a result, moving a file to the trash in a desktop file manager failed and left an empty `.Trash-1000` directory. Moving a file to the trash now works, and keeps the file in the `.Trash-<uid>` directory in the container until the trash is emptied. ([PR #2632](https://github.com/Azure/azure-storage-fuse/pull/2632))
- Apply reloaded `block-size-mb` and `max-concurrency` values to subsequent downloads without changing in-flight downloads. ([PR #2625](https://github.com/Azure/azure-storage-fuse/pull/2625))
- Rotate SAS on reload when the mode is inferred. Reject authentication mode changes on reload and tell users to remount. ([PR #2624](https://github.com/Azure/azure-storage-fuse/pull/2624))
- Preserve `user-assertion` in YAML written during configuration conversion. ([PR #2628](https://github.com/Azure/azure-storage-fuse/pull/2628))
- Prevent in-flight `attr_cache` lookups from caching stale attributes or `ENOENT` after a successful same-mount mutation invalidates or replaces the entry. Previously, a concurrent truncate could restore an old size, or a create could remain hidden until the stale negative entry expired. Also invalidate cached child attributes and `ENOENT` entries when syncing the mount's root directory, consistently with in-flight lookups. ([PR #2582](https://github.com/Azure/azure-storage-fuse/pull/2582))
- Invalidate a file's cached attributes in `attr_cache` when `open()` with `O_TRUNC` truncates it. Previously, when `attr_cache` was directly below `libfuse` and the component below it, such as a custom component, truncated the file on open, `stat` and `fstat` reported the old size until the entry expired or a later write or close invalidated it. ([PR #2612](https://github.com/Azure/azure-storage-fuse/pull/2612))
- Accept case-insensitive HTTP byte range units when calculating download bandwidth limits. ([CodeQL alert #19](https://github.com/Azure/azure-storage-fuse/security/code-scanning/19))
- Apply ingress bandwidth throttling to ranged downloads regardless of the casing of the `x-ms-range` or `Range` header. ([CodeQL alert #18](https://github.com/Azure/azure-storage-fuse/security/code-scanning/18))
- Fix `update-md5` storing an invalid 1-byte MD5 for a file whose MD5 could not be computed, and uploads sending an empty `x-ms-blob-content-md5` header. ([PR #2603](https://github.com/Azure/azure-storage-fuse/pull/2603))
- Set the content type of `.mid` files to `audio/midi`. ([PR #2627](https://github.com/Azure/azure-storage-fuse/pull/2627))
- Fix `cap-mbps-read` failing downloads larger than the bandwidth limiter's burst. BlobFuse2 now throttles response bytes as they are read, including for whole-blob and open-ended downloads, instead of charging the entire range before contacting storage. ([PR #2604](https://github.com/Azure/azure-storage-fuse/pull/2604))
- Fix `rmdir` on ADLS accounts deleting a directory together with its children when they were created after the directory was found empty, or were missing from a cached listing. `rmdir` now fails with `ENOTEMPTY` if the directory has children, leaving them intact in storage. With `file_cache`, a directory delete that storage refuses, for example with `ENOTEMPTY` or `EACCES`, also no longer removes the cached copies of its files. ([PR #2523](https://github.com/Azure/azure-storage-fuse/pull/2523))
- Preserve cached attributes when closing files on read-only `xload` mounts. Flushes now stop in `xload` instead of needlessly invalidating downstream attribute-cache entries and causing storage lookups before their TTL expires. ([PR #2576](https://github.com/Azure/azure-storage-fuse/pull/2576))
- Improve stability when handling malformed input and error conditions. ([PR #2573](https://github.com/Azure/azure-storage-fuse/pull/2573))
- Forward every FUSE flush to the pipeline, including clean Go handles, so custom components that track pending writes independently can wait for persistence and report failures from `close()` without requiring `fsync()` first. Native-write dirty tracking and explicitly configured lazy-write behavior are unchanged. ([PR #2572](https://github.com/Azure/azure-storage-fuse/pull/2572))
- Fix mounts on libfuse 3.12 and later, such as Ubuntu 24.04 and 26.04, Debian 12, RHEL 10 and Azure Linux 3.0, serving at most 10 requests at a time. While writes waited for slow uploads, `ls`, `stat` and reads of other files stalled for seconds to minutes. Workloads with many parallel reads could be several times slower than on Ubuntu 22.04. ([Issue #2513](https://github.com/Azure/azure-storage-fuse/issues/2513), [PR #2530](https://github.com/Azure/azure-storage-fuse/pull/2530))
- Disable FUSE 3 writeback caching on read-only mounts so Linux can accept corrected file sizes when attributes refresh. Read caching and the read-write mount default are unchanged. ([PR #2534](https://github.com/Azure/azure-storage-fuse/pull/2534))
- Fix read-only opens with `O_APPEND` failing with `EIO` on read-only block-cache mounts when the blob's block size differs from the configured one. The append flag, which has no effect on reads, is now ignored there. ([PR #2534](https://github.com/Azure/azure-storage-fuse/pull/2534))
- Fix the file mode with `honour-acl` of paths whose ACL has no entry for the configured object ID, or no `mask` entry. ([PR #2520](https://github.com/Azure/azure-storage-fuse/pull/2520))
- On `adls` mounts, `stat` of a path without permissions in its properties, for example on an account without a hierarchical namespace mounted with `skip-mount-validation`, now fails with an error that points at the account type. ([PR #2520](https://github.com/Azure/azure-storage-fuse/pull/2520))
- A truncate that needs another block for a blob that already has 50,000 blocks, the most that a blob can have, now fails with an error. ([PR #2520](https://github.com/Azure/azure-storage-fuse/pull/2520))
- Fix the health monitor counting failed symlink reads instead of successful ones. ([PR #2520](https://github.com/Azure/azure-storage-fuse/pull/2520))
- Fix pipeline startup continuing to mount FUSE after a lower component fails to start, and make `BaseLogger` teardown safe against concurrent or post-destroy log calls and duplicate `Destroy` calls. Also fix daemonized mounts to preserve and clean up the exact parent-created `.trace` file, propagate startup failures as non-zero exit codes, and stop the dynamic pprof HTTP server on exit. ([PR #2535](https://github.com/Azure/azure-storage-fuse/pull/2535))
- At mount startup, log whether a file cache configured for reuse is empty or reusing existing files, and whether `cleanup-on-start` is enabled for file cache, disk-backed block cache, or xload. ([PR #2533](https://github.com/Azure/azure-storage-fuse/pull/2533))
- With `file_cache`, `chmod` no longer reports success (updating only the local cached file, or doing nothing when uncached) when changing permissions in storage fails with `EIO`. ([PR #2542](https://github.com/Azure/azure-storage-fuse/pull/2542))
- Fix `file_cache` unmounts hanging when the cache validation queue fills up during shutdown, wait for in-flight directory cache invalidations before stopping the eviction policy, and avoid a panic on config reload when `file_cache` is not configured. ([PR #2542](https://github.com/Azure/azure-storage-fuse/pull/2542))
- With `file_cache` and `timeout-sec: 0`, closing a file left an entry for it in the eviction list after the cached file was deleted, so blobfuse2's memory use grew with the number of distinct files opened during the mount. Concurrent cache misses now also share one eviction entry per file instead of leaving duplicate entries behind. ([PR #2547](https://github.com/Azure/azure-storage-fuse/pull/2547))
- With `file_cache`, evictions that `max-eviction` limited, and the second and third rounds of evictions when the cache used more than `high-threshold` of `max-size-mb`, removed the most recently used files first, so applications downloaded files that they were still using again. The least recently used files are now evicted first. Using a file while blobfuse2 was removing it from the cache, for example by renaming another file over it, could also make blobfuse2 delete the file's new local copy, so the next open downloaded the file again. ([PR #2606](https://github.com/Azure/azure-storage-fuse/pull/2606))
- `blobfuse2 mount --help` showed 90 and 80 as the defaults of `--high-disk-threshold` and `--low-disk-threshold`, which set `file_cache`'s `high-threshold` and `low-threshold`, but the defaults that apply are 80 and 60. ([PR #2619](https://github.com/Azure/azure-storage-fuse/pull/2619))
- Reject noncanonical object names in `file_cache` so path aliases cannot bypass the lock protecting an open cached file during eviction. Reject `.` and `./` root aliases so they cannot list a different storage prefix from the local cache root; the root name remains empty. Directory listings still accept the single trailing slash supplied by libfuse, so listing subdirectories continues to work. ([PR #2547](https://github.com/Azure/azure-storage-fuse/pull/2547))
- With `file_cache`, when storage failed to list a directory, for example because of a network error, the listing still asked storage about each of the directory's files in the local cache, one request per file, before it failed. ([PR #2621](https://github.com/Azure/azure-storage-fuse/pull/2621))
- With `file_cache`, restore the original permissions when opening a write-only cached file for upload fails after temporarily adding read access. ([PR #2548](https://github.com/Azure/azure-storage-fuse/pull/2548))
- With `file_cache`, a failed local cache deletion no longer changes the file's permissions to `0666` or replaces the original removal error with a chmod error. ([PR #2548](https://github.com/Azure/azure-storage-fuse/pull/2548))
- Restore `file_cache`'s temporary upload permissions through its cached-file descriptor even when the parent directory becomes inaccessible, and return restoration errors instead of reporting a successful flush. ([PR #2548](https://github.com/Azure/azure-storage-fuse/pull/2548))
- With `file_cache` on a mount that doesn't run as root, a `chmod` of a file without read permission while the file was uploaded was undone when the upload finished. If storage didn't have the file yet, storage got the old mode too. ([PR #2590](https://github.com/Azure/azure-storage-fuse/pull/2590))
- With the libfuse 2 build (`fuse2` packages), programs that blobfuse2 started, such as `du` for the file cache usage, kept the mount connected. If blobfuse2 exited while one of them ran, file operations on the mount hung instead of failing with `Transport endpoint is not connected`. ([PR #2559](https://github.com/Azure/azure-storage-fuse/pull/2559))
- With `file_cache`, blobfuse2 kept about 240 bytes of memory, until unmount, for every file that it opened, created, renamed, deleted or evicted: about 2.4 GB for a mount that went through 10 million files. ([PR #2555](https://github.com/Azure/azure-storage-fuse/pull/2555))
- With `file_cache` and `refresh-sec`, opening a file that another handle was writing could download the file from storage again and replace the local copy, losing what the handle had written but not yet uploaded. This could happen once `refresh-sec` had passed since the file was downloaded, and right away for a file created with `create-empty-file`. Like `timeout-sec`, `refresh-sec` now applies to a file only while it has no open handles. ([PR #2555](https://github.com/Azure/azure-storage-fuse/pull/2555))
- With `file_cache`, opening a file that had to be downloaded succeeded with an empty file when storage couldn't be asked for the file's size, for example after a network error. The open now fails with that error. A local copy of a file that isn't in storage, for example because its upload failed, was replaced with an empty file when it was opened after `timeout-sec` had passed; it is now kept. ([PR #2589](https://github.com/Azure/azure-storage-fuse/pull/2589))
- With `file_cache`, when the local copy of an empty file had to be downloaded again but couldn't be deleted, for example because of the permissions of the cache directory, reads still returned the old copy's content, and `stat` showed its size. ([PR #2617](https://github.com/Azure/azure-storage-fuse/pull/2617))
- With `file_cache` and `refresh-sec`, once `refresh-sec` had passed since a file was downloaded, every later open of the unchanged file asked storage for its attributes, instead of once per `refresh-sec`. ([PR #2589](https://github.com/Azure/azure-storage-fuse/pull/2589))
- With `file_cache`, while a file was uploaded, `stat` showed the size and modification time that the file had in storage before the upload, and directory listings left out a new file that wasn't in storage yet. With `lazy-write`, the upload runs after `close()` returns, so programs saw this right after writing a file. ([PR #2556](https://github.com/Azure/azure-storage-fuse/pull/2556))
- With `file_cache` above `attr_cache`, `stat` of a cached file wrote the local copy's size and modification time into the storage attributes that `attr_cache` keeps. `file_cache` then used them when opening the file to decide whether `refresh-sec` required downloading it again, and how many bytes to download. ([PR #2556](https://github.com/Azure/azure-storage-fuse/pull/2556))
- With `file_cache` above `attr_cache`, renaming a cached file whose local copy didn't match storage made `attr_cache` keep a wrong size for the new name: the local copy's size, for example after the upload of a shortened file failed, or the size from before an upload that the rename waited for. After the local copy was evicted, opening the renamed file downloaded only that many bytes, and saving a change to it lost the rest of the file. ([PR #2556](https://github.com/Azure/azure-storage-fuse/pull/2556))
- With `file_cache`, closing a file that had been renamed while it was open didn't upload its changes to the new name. The close failed with `ENOENT`, or, if a new file had taken the old name, as when a log is rotated, uploaded that file instead. Closing a file that had been deleted, or replaced by a rename, while it was open failed with `ENOENT` too; it now succeeds without uploading, as on a local file system. ([PR #2592](https://github.com/Azure/azure-storage-fuse/pull/2592))
- With `file_cache`, a change to the config file of a running mount, for example to set a new log level, set `timeout-sec` to 0 unless it was set with `timeout-sec` or `--file-cache-timeout`, so every later open of a file downloaded it again. A timeout set with the v1 option `file-cache-timeout-in-seconds` was lost too. Running `blobfuse2 mount all` again, which rewrites the config files of the containers that are already mounted, and sending `SIGUSR1` to a mount that runs in the background did the same. ([PR #2615](https://github.com/Azure/azure-storage-fuse/pull/2615))
- Fix listing a directory of more than 5,000 entries on a flat namespace (non-HNS) account sending a request for each subdirectory without a marker blob. A listing now looks up only directories whose marker blob can be on an earlier page, usually at most one per page. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))
- Fix such listings on `subdirectory` mounts looking up the marker blob of a directory at a wrong path, with the subdirectory in it twice, which listed the directory twice when its marker blob was on the previous page. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))
- Fix getting the attributes of a directory without a marker blob, or of a missing name, that many blobs start with, for example `data` next to `data-0001` to `data-9999`, listing all of these blobs two at a time when `virtual-directory` is enabled, the default. It now makes at most two list requests unless Azure returns empty pages with continuation tokens. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))
- Fix `stat` of a directory failing with `ENOENT` when a blob filter does not match the name of the directory, although listings show it. Filters apply to files only, as in listings. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))
- Fix a file and a virtual directory of the same name both being listed on a flat namespace account. Only the file is listed, which is what `stat` returns for the name, unless a blob filter leaves the file out. If a page-boundary lookup fails, the listing returns the error rather than guessing which entry to show. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))
- Fix a data race between directory listings while `block-list-on-mount-sec` blocks them after the mount. ([PR #2630](https://github.com/Azure/azure-storage-fuse/pull/2630))

**Other Changes**

## 2.5.7-preview.1 (2026-12-01)
**Breaking Changes**
- Remove obsolete Azure Data Lake Storage Gen1 support: the `mountgen1` command and the `mountv1 --enable-gen1` and `--required-free-space-mb` options. Azure Blob Storage and ADLS Gen2 mounts and v1 configuration conversion remain supported.

**Bug Fixes**
- Fix xload/preload writing outside its local path. Remote files and directories whose names contain `.` or `..` segments, repeated slashes or a leading `/` are now skipped, and all files are created, written and removed through a handle on the configured `xload.path` so that symlinks in it cannot redirect them elsewhere. ([PR #2480](https://github.com/Azure/azure-storage-fuse/pull/2480))
- Fix blobfuse2 crashing when a rename cannot read the attributes of its source for a reason other than the source not existing, such as a permission error or a network failure. The rename now fails with that error (`EACCES`, `EINVAL` or `EIO`), also when the attributes of an existing destination cannot be read. ([PR #2450](https://github.com/Azure/azure-storage-fuse/pull/2450))
- Fix directory listings of more than 5,000 entries that skipped entries or ended early after `rewinddir()` or `seekdir()`. Listing a directory again from its start no longer continues with the next page, and seeking back no longer ends the listing. ([PR #2451](https://github.com/Azure/azure-storage-fuse/pull/2451))
- Apply `max-fuse-threads` even if the current user cannot be looked up at mount time, and show files as owned by the uid and gid of the blobfuse2 process instead of root in that case. ([PR #2452](https://github.com/Azure/azure-storage-fuse/pull/2452))
- Return the error of a failed file operation instead of `EIO` when a component wraps or joins it, for example `EACCES` when creating a file on an HNS account fails to set its permissions. ([PR #2448](https://github.com/Azure/azure-storage-fuse/pull/2448))
- Follow listing continuation tokens when checking whether a directory is empty. An empty page with more results must not allow removal of a non-empty directory, especially on ADLS accounts where directory deletion is recursive. ([PR #2440](https://github.com/Azure/azure-storage-fuse/pull/2440))
- Free file handle on close even when upload fails, to prevent a memory leak, avoid pinning files in file_cache, and free pool buffers in block_cache. ([PR #2427](https://github.com/Azure/azure-storage-fuse/pull/2427))

**Other Changes**
- Use SemVer `-preview.N` in new preview binaries while retaining `~preview.N` in DEB/RPM package versions. Release builds validate the application version and release tag; historical preview versions remain supported. See the [versioning README](doc/versioning/README.md). ([PR #2507](https://github.com/Azure/azure-storage-fuse/pull/2507))
- Defensively handle identical-path renames in FUSE2 and FUSE3 callbacks without invoking cache or storage renames, while preserving source errors and `RENAME_NOREPLACE` semantics. Linux normally handles these requests before FUSE; this protects direct callback invocations.
- Build with Microsoft Go 1.26.11 to fix build-time code-execution and file-write vulnerabilities in the Go toolchain (CVE-2026-97033 through CVE-2026-97043). ([PR #2491](https://github.com/Azure/azure-storage-fuse/pull/2491))
- libfuse no longer stores Go pointers in the file handles it gives libfuse, which broke cgo's pointer rules and made blobfuse2 builds with the Go race detector abort. ([PR #2449](https://github.com/Azure/azure-storage-fuse/pull/2449))
- Test helpers of libfuse are no longer compiled into the blobfuse2 binary. ([PR #2447](https://github.com/Azure/azure-storage-fuse/pull/2447))
- Publish stable releases to Azure Linux 4 production repositories for x86_64 and aarch64. Preview releases skip these production targets and retain existing distribution publishing. ([PR #2443](https://github.com/Azure/azure-storage-fuse/pull/2443))
- Publish `ghcr.io/azure/blobfuse2` by copying the release images from `blobfuse2containers.azurecr.io` instead of building blobfuse2 separately, so that the image contains the signed release binary and is available for arm64 as well as x86_64. Releases are tagged with their version, such as `2.5.7`, their major and minor version, such as `2.5`, and `latest`; older releases and previews don't move `2.5` or `latest`. Existing `blobfuse2-<version>` tags remain. ([PR #2505](https://github.com/Azure/azure-storage-fuse/pull/2505))
- Build with `golang.org/x/crypto` 0.59.0, `golang.org/x/net` 0.63.0, and `github.com/klauspost/compress` 1.20.4 to fix CVE-2026-116591 in the `zstd` decoder of `github.com/klauspost/compress` and to clear reports of GO-2026-5932 in `golang.org/x/crypto`, whose affected `openpgp` packages blobfuse2 doesn't use. ([PR #2485](https://github.com/Azure/azure-storage-fuse/pull/2485))
- Publish the `azure-blobfuse2-x86_64` and `azure-blobfuse2-arm64` container images to `blobfuse2containers.azurecr.io` again. They now contain the signed blobfuse2 binary of the release instead of a separate build. The CBL-Mariner 2.0 image (`azure-blobfuse2-mariner-x86_64`) is no longer published. ([PR #2504](https://github.com/Azure/azure-storage-fuse/pull/2504))

## 2.5.6 (2026-10-23)
**Breaking Changes**
- File and directory names that contain a backslash (`\`) are now rejected with `EINVAL`. Azure Storage treats `\` as `/`, so earlier versions created a different path than the one requested: for example, `touch 'a\b'` created a directory `a` containing a file `b`. ([PR #2395](https://github.com/Azure/azure-storage-fuse/pull/2395))

**Features**
- **Preview:** Add a `distributed_cache` component that shares a read cache across nodes through [DACS](https://github.com/Azure/dacs) (Distributed Accelerator for Cloud Storage) cache servers. Cache hits are served from the cache servers; misses are read from Azure Storage and added to the shared cache in the background. Configure it in the `distributed_cache` section of the config file or with the `--distributed-cache-*` mount options. It works only with read-only mounts and isn't supported with `mount all`. If no cache servers are found, the mount still succeeds and reads go to Azure Storage. Configuration and behavior may change while the feature is in preview. ([PR #2398](https://github.com/Azure/azure-storage-fuse/pull/2398))

**Bug Fixes**
- On HNS accounts, attempt an ETag-conditional rollback if setting permissions after file creation fails, without deleting a pre-existing or concurrently replaced blob. Return `EINVAL` for DFS `InvalidUri` or `OutOfRangeInput` during file creation instead of `EIO`; no client-side name limit is imposed. ([PR #2369](https://github.com/Azure/azure-storage-fuse/pull/2369))
- Return `EINVAL` instead of `EIO` when Azure Storage rejects an attribute lookup with `InvalidUri` or `InvalidQueryParameterValue`, such as for an unsupported blob or path name. ([PR #2342](https://github.com/Azure/azure-storage-fuse/pull/2342))
- Fix an out-of-bounds write in `readlink` when a symlink blob's content is longer than the buffer supplied by libfuse. Symlink targets longer than 4095 bytes now fail with `ENAMETOOLONG`, and no more than 4095 bytes of a symlink blob are downloaded. Custom components that call `ReadLink` must set `ReadLinkOptions.Size` to the target length from `GetAttr`, because a size of 0 now means an empty target instead of reading the whole blob. ([PR #2367](https://github.com/Azure/azure-storage-fuse/pull/2367))
- Fix a file-cache hang under highly concurrent file closes and renames, most likely with `direct_io` or a file-cache timeout of 0. Queuing local cache cleanup no longer blocks file operations, and the cleanup worker retries busy files instead of waiting for their locks. ([PR #2383](https://github.com/Azure/azure-storage-fuse/pull/2383))
- Fix `close()` failing with `EIO`, and the file not being uploaded, when an fsynced file is renamed and its name is reused right away. The first file's delayed release no longer deletes the new file's local copy. ([PR #2383](https://github.com/Azure/azure-storage-fuse/pull/2383))
- Fix file-cache eviction after a single expiry pass stops at `max-eviction` (5,000 files by default), which can happen with a nonzero file-cache timeout. The files left in the LRU list could lose their links, so recently used files could be evicted early, older files could stop being evicted, and `policy-trace` could loop forever while printing the list. ([PR #2384](https://github.com/Azure/azure-storage-fuse/pull/2384))
- Health monitor: count successful file creations in the `CreateFile` operation counter of the `libfuse` and `azstorage` aggregate statistics. Before, they were reported only as individual events. ([Issue #2330](https://github.com/Azure/azure-storage-fuse/issues/2330))
- Fix `fsync()` with `sync-to-flush` returning success without uploading the file's latest writes when file-cache serves its reads and writes natively (`offload-io: false`, the default). ([PR #2387](https://github.com/Azure/azure-storage-fuse/pull/2387))
- Fix file-cache committing a stale copy of a file, while `close()` reports success, when the file is flushed while the application is still writing to it. This can happen when a process with the file open starts a child process, such as an encoder, or duplicates the file descriptor. The blob could be truncated or, for a file sized up front, keep its full size but contain zeros from the middle to the end. Changes made while the file is being uploaded, such as writes or `ftruncate()`, now trigger another upload. ([Issue #2348](https://github.com/Azure/azure-storage-fuse/issues/2348))
- Reject file and directory names that contain a backslash (`\`) before they reach any component. Azure Storage treats `\` as `/`, so such a name could resolve to a path outside the mounted container or subdirectory. Names that would resolve outside the local file-cache directory are also rejected. ([PR #2354](https://github.com/Azure/azure-storage-fuse/pull/2354), [PR #2395](https://github.com/Azure/azure-storage-fuse/pull/2395))
- Fix ADLS file and directory renames with azdatalake v1.7.0 by letting the SDK escape source paths once, preserving nested paths, spaces, Unicode, and literal percent characters. ([PR #2413](https://github.com/Azure/azure-storage-fuse/pull/2413))
- Return only the bytes actually downloaded when a blob is shorter than its recorded size, such as after it was truncated or overwritten while open. Previously, reads with only `libfuse` and `azstorage` in the pipeline could return stale buffer contents past the end of the blob. A download that is cut off before the end of the response now fails instead of returning the partial data. Truncates, and writes with only `libfuse` and `azstorage` in the pipeline, now fail instead of uploading zeros in place of existing data that could not be read. ([PR #2368](https://github.com/Azure/azure-storage-fuse/pull/2368))

**Other Changes**
- Run the ADLS DFS and Blob pre-mount validation concurrently to reduce mount latency ([PR #2341](https://github.com/Azure/azure-storage-fuse/pull/2341))
- Verify release binaries' embedded security metadata and reachable vulnerabilities before packaging ([Issue #2350](https://github.com/Azure/azure-storage-fuse/issues/2350))
- Build with Microsoft Go 1.26.10, `golang.org/x/crypto` 0.58.0, and `golang.org/x/net` 0.61.0 to fix vulnerabilities reported by `govulncheck` in the Go standard library (`crypto/tls`, `crypto/x509`, `html/template`, `net/http`, `net/textproto`, `os`) and in `golang.org/x/net` ([Issue #2350](https://github.com/Azure/azure-storage-fuse/issues/2350), [PR #2419](https://github.com/Azure/azure-storage-fuse/pull/2419))
- Serve reads and writes of files created through a fuse3 mount natively in C, like files opened with `open()` and like fuse2 builds. Until now, every read and write to a newly created file went through Go, which costs more CPU and throughput. ([PR #2387](https://github.com/Azure/azure-storage-fuse/pull/2387))

## 2.5.6~preview.1 (2026-09-25)
**Bug Fixes**
- Return `EINVAL` instead of `EIO` when Azure Storage rejects an attribute lookup with `InvalidUri` or `InvalidQueryParameterValue`, such as for an unsupported blob or path name.

**Other Changes**
- Run the ADLS DFS and Blob pre-mount validation concurrently to reduce mount latency ([PR #2341](https://github.com/Azure/azure-storage-fuse/pull/2341))
- Build release binaries with Microsoft Go 1.26.8 and `golang.org/x/crypto` 0.56.0, and verify their embedded security metadata and reachable vulnerabilities before packaging ([Issue #2350](https://github.com/Azure/azure-storage-fuse/issues/2350))

## 2.5.5 (2026-08-11)
**Features**
- Added support for Ubuntu 26.04 on both AMD64 and ARM64 architectures.
- Add gzip compression of rolled-over log files for the base logger. Enable with `compress: true` under the `logging` section in config, or via the `--log-compress` CLI flag.

**Bug Fixes**
- Correct kernel list cache compatibility detection. Libfuse 3.5 through 3.15 expose `cache_readdir`, but versions before 3.16.1 do not forward it through the high-level `opendir` path used by blobfuse2. Blobfuse2 now enables the feature only when it was built with compatible headers, the loaded libfuse runtime is 3.16.1 or newer, and the kernel supports FUSE protocol 7.28 or newer. Stock Ubuntu 20.04, 22.04, and 24.04 ship older libfuse runtimes, so kernel list caching remains disabled there. Unsupported environments receive a warning identifying the failing compatibility layer.

**Other Changes**
- Reduce Azure Storage REST calls for single-page directory listings by avoiding per-directory marker lookups for markerless virtual directories.

## 2.5.4 (2026-07-08)
**Features**
- Make Blobfuse2 binary FIPS compliant by building with the Microsoft Go toolchain (`systemcrypto` GOEXPERIMENT) and `CGO_ENABLED=1`, routing all `crypto/*` calls through the system OpenSSL FIPS provider ([PR #2226](https://github.com/Azure/azure-storage-fuse/pull/2226))
- Attribute cache is now memory-bounded. The cache uses a least-recently-used (LRU) eviction policy and a background sweeper that reclaims memory from TTL-expired entries when the cache is idle. A new `max-size-mb` config parameter (or `--attr-cache-max-size-mb` CLI flag) controls the memory limit. By default the limit is auto-tuned to 1% of total system RAM, clamped to [64 MB, 1 GB] (~70 K–1.1 M file entries depending on machine size). Omitting `max-size-mb` or setting it to `0` both use the auto-tuned value. Increase the limit for workloads with large directory trees or many distinct file paths. Example configuration:
  ```yaml
  attr_cache:
    timeout-sec: 120
    max-size-mb: 256   # set explicitly to override auto-tuning
  ```
- Kernel directory-listing cache (fuse3 only). When `kernel-list-cache-expiration-sec` is set in the `libfuse` config section, blobfuse2 instructs the kernel to cache `readdir` results for that many seconds. Repeat `ls` calls within the TTL are served entirely from the kernel's page cache without any userspace round-trip, significantly reducing latency and backend API traffic for read-heavy workloads. After the TTL expires the next `opendir` call signals the kernel to discard the stale listing and issue a fresh `READDIRPLUS`. A background sweeper proactively invalidates entries that were never re-opened, keeping kernel memory usage bounded. The default TTL is **120 seconds** (matching the other libfuse timeouts); set to `0` to disable. Example configuration:
  ```yaml
  libfuse:
    kernel-list-cache-expiration-sec: 120   # 0 disables kernel list caching
  ```
  Alternatively, pass `--kernel-list-cache-timeout=<seconds>` on the `mount` command line.

**Bug Fixes**
- Fix CPK-encrypted blob attribute lookup duplicating the prefix path when subdirectory is configured ([PR #2199](https://github.com/Azure/azure-storage-fuse/pull/2199))
- Return `ENAMETOOLONG` instead of `EIO` when creating a directory path that exceeds the ADLS depth limit of 63 segments ([PR #2221](https://github.com/Azure/azure-storage-fuse/pull/2221))
- Return `ENAMETOOLONG` instead of `EIO` when renaming a directory to an ADLS path that exceeds the depth limit of 63 segments ([PR #2251](https://github.com/Azure/azure-storage-fuse/pull/2251))
- Fix Debian 13 (trixie) release by publishing a dedicated package built against `libfuse3.so.4` (libfuse 3.17+) ([PR #2264](https://github.com/Azure/azure-storage-fuse/pull/2264))
- Fixed filtering of blobs by blob index tags via the `azstorage.filter` (`--filter`) option. ([PR #2261](https://github.com/Azure/azure-storage-fuse/pull/2261))

**Other Changes**
- CBL-Mariner 2.0 has reached end-of-life; Blobfuse2 packages will no longer be published to Mariner 2.0 repositories.
- Reduce the default block-cache memory pool size from 80% of free memory to 60% of available memory when `block_cache.mem-size-mb` is not configured. This change improves mountpoint resilience by leaving more memory headroom for system processes, reducing the risk of out-of-memory conditions when concurrent workloads compete for memory resources. Users can continue to set the block-cache memory limit explicitly with `block_cache.mem-size-mb` or the `--block-cache-pool-size` CLI option. ([PR #2260](https://github.com/Azure/azure-storage-fuse/pull/2260)).
- Mirror Go runtime panic/fatal stack traces to the Blobfuse2 log file in addition to the existing per-mount `.trace` file.

## 2.5.3 (2026-03-25)
**Features**
- Add rate limit functionality for ingress bandwidth (bytes downloaded per second) and operations per second ([PR #2093](https://github.com/Azure/azure-storage-fuse/pull/2093))

**Bug Fixes**
- Fix panic while reading an archived blob using file cache ([PR #2127](https://github.com/Azure/azure-storage-fuse/pull/2127))
- Ensure logger is properly deinitialized on mount failures ([PR #2125](https://github.com/Azure/azure-storage-fuse/pull/2125))
- Fix InvalidBlockList error caused by parallel flush file calls in file cache ([PR #2136](https://github.com/Azure/azure-storage-fuse/pull/2136))

## 2.5.2 (2026-01-19)
**Features**
- Add Build Support for arm 32bit.([PR #2068](https://github.com/Azure/azure-storage-fuse/pull/2068))
- Added Debian 13 (trixie) support for package installation.([#2064](https://github.com/Azure/azure-storage-fuse/issues/2064))
- Added RHEL 10.0 package distribution support for x86_64 and aarch64 architectures. ([PR #2066](https://github.com/Azure/azure-storage-fuse/pull/2066))

**Bug Fixes**
- Print error to the StdErr when incorrect command line options are passed, Removed custom cobra fork dependency. ([PR #2079](https://github.com/Azure/azure-storage-fuse/pull/2079))
- Change the --hard-limit flag in file_cache to false by default, In 2.5.1 this caused a regression after converting this flag to true by default. ([PR #2086](https://github.com/Azure/azure-storage-fuse/pull/2086))

## 2.5.1 (2025-10-15)
**Bug Fixes**
- Fail file open operation if the file being downloaded by file-cache can not fit in available disk space (either configured by user or computed implicitly by blobfuse). User application will receive ENOSPC (no space left on device) in response to file open call. ([PR #1870](https://github.com/Azure/azure-storage-fuse/pull/1870))
- Mount will fail if FNS account is mounted as HNS account. ([PR #1925](https://github.com/Azure/azure-storage-fuse/pull/1925))
- Redirect Stack trace to log file (WORK_DIR/mount_path.pid.trace) instead of console in case of panic for better debuggability. ([PR #1939](https://github.com/Azure/azure-storage-fuse/pull/1939))
- Truncating the file in file_cache resulting in OOM panic by go-runtime in some scenarios. ([PR #2003](https://github.com/Azure/azure-storage-fuse/pull/2003))
- Open file error(No BlockList error) in block_cache when file is truncated before to less than 256MiB. ([PR #2003](https://github.com/Azure/azure-storage-fuse/pull/2003)) ([GH Issue #1951](https://github.com/Azure/azure-storage-fuse/issues/1951))
- Prevent reusing the same block ID in truncate operation which could lead to issues. ([PR #2003](https://github.com/Azure/azure-storage-fuse/pull/2003))

## 2.5.0 (2025-07-17)
**Bug Fixes**
- Mount on already mounted path resulting in unmount and remount, instead of failure.
- Added support for listing directories and files on HNS accounts mounted as FNS account by customers.
- Fixed bug where preload feature used to continue to download even after unmount was successful.
- [#1765](https://github.com/Azure/azure-storage-fuse/issues/1765) Make `cleanup-on-start` CLI flag common for file-cache, block-cache, xload components.
- [#1808](https://github.com/Azure/azure-storage-fuse/issues/1808) Fixed memory leak in attribute cache by periodic cleanup of cached entries.
- Fixed a crash in blobfuse2 triggered by throttling events in the block-cache component.
- Ensured block-cache correctly enforces the memory limit specified in the configuration.

## 2.5.0~preview.1 (2025-04-30)
**Features**
- Preload feature added to download entire dataset on mount, to accelerate model training.
- Added support for lazy unmounts. Lazy unmount will wait for device to be free and unmount automatically, instead of giving "device or resource busy" on executing unmount. `--lazy` CLI option in unmount command will enable lazy unmount.

**Bug Fixes**
- [#1687](https://github.com/Azure/azure-storage-fuse/issues/1687) `rmdir` will not allow to delete non-empty directories.

## 2.4.2 (2025-04-08)
**Bug Fixes**
- [#1630](https://github.com/Azure/azure-storage-fuse/issues/1426) Added support to mount special containers in `mount all` command.
- [#1647](https://github.com/Azure/azure-storage-fuse/issues/1647) Provide detailed error when authentication fails.

**Features**
- Added `Client Assertion` based authentication for containers. Configure `tenant-id, client-id, aad-application-id and security scope` with `authMode` set to `workloadidentity`.
- Use `AZURE_STORAGE_SERVICE_API_VERSION` to override the `x-ms-version` parameter in REST calls.
- Auto detection of account-type (block/adls) when user has not provided the type explicitly.

## 2.4.1 (2025-02-18)
**Bug Fixes**
- Create block pool only in the child process.
- Prevent the block cache to truncate the file size to zero when the file is opened in O_WRONLY mode when writebackcache is disabled.
- Correct statFS results to reflect block-cache in memory cache status.
- Do not wipeout temp-cache on start after a un-graceful unmount, if `cleanup-on-start` is not configured in file-cache.
- When the subdirectory is mounted and there is some file/folder operation, remove only the subdirectory path from the file paths.
- Enable atomic_o_trunc flag in libfuse to allow O_TRUNC flag to come in the open call for fuse2.
- In file-cache, when the O_TRUNC flag is passed to the open call and no modifications were done to the file before closing it then update the file in the Azure Storage to size 0.

**Other Changes**
- Optimized listing operation on HNS account to support symlinks.
- Optimized Rename operation to do less number of REST calls.
- Add documentation on usage of Private Endpoints with HNS-Enabled Storage Accounts

**Features**
- Mount container or directory but restrict the view of blobs that you can see. This feature is available only in read-only mount.
- To protect against accidental overwrites on data stored by block-cache on temp path, crc64 hash will be validated on read. This feature can be enabled by using `--block-cache-strong-consistency` cli flag.
- To provide strong consistency check, ETAG of the file will be preserved on open. For any subsequent block download, with block-cache, ETAG will be verified and if the blob has changed in container the download will be declare failure resulting into read failure.

## 2.4.0 (2024-12-03)
**Features**
- Added 'gen-config' command to auto generate the recommended blobfuse2 config file based on computing resources and memory available on the node. Command details can be found with `blobfuse2 gen-config --help`.
- Added option to set Entry cache to hold directory listing results in cache for a given timeout. This will reduce REST calls going to storage and enables faster access across multiple applications that use Blobfuse on the same node.

**Bug Fixes**
- [#1426](https://github.com/Azure/azure-storage-fuse/issues/1426) Read panic in block-cache due to boundary conditions.
- Do not allow mount path and temp-cache path to be same when using block-cache.
- Do not allow to mount with non-empty directory provided for disk persistence in block-cache.
- Rename file was calling an additional getProperties call.
- Delete empty directories from local cache on rmdir operation.
- [#1547](https://github.com/Azure/azure-storage-fuse/issues/1547) Truncate logic of file cache is modified to prevent downloading and uploading the entire file.
- Updating a file via Blobfuse2 was resetting the ACLs and Permissions applied to file in Datalake.

**Other Changes**
- `Stream` option automatically replaced with "Stream with Block-cache" internally for optimized performance.
- Login via Managed Identify is supported with Object-ID for all versions of blobfuse except 2.3.0 and 2.3.2.To use Object-ID for these two versions, use AzCLI or utilize Application/Client-ID or Resource ID base authentication..
- Version check is now moved to a static website hosted on a public container.
- 'df' command output will present memory availability in case of block-cache if disk is not configured.

## 2.3.2 (2024-09-03)
**Bug Fixes**
- Fixed the case where file creation using SAS on HNS accounts was returning back wrong error code.
- [#1402](https://github.com/Azure/azure-storage-fuse/issues/1402) Fixed proxy URL parsing.
- In flush operation, the blocks will be committed only if the handle is dirty.
- Fixed an issue in File-Cache that caused upload to fail due to insufficient permissions.

**Data Integrity Fixes**
- Fixed block-cache read of small files in direct-io mode, where file size is not multiple of kernel buffer size.
- Fixed race condition in block-cache random write flow where a block is being uploaded and written to in parallel.
- Fixed issue in block-cache random read/write flow where a uncommitted block, which is deleted from local cache, is reused.
- Sparse file data integrity issues fixed.

**Other Changes**
- LFU policy in file cache has been removed.
- Default values, if not assigned in config, for the following parameters in block-cache are calculated as follows:
    - Memory preallocated for Block-Cache is 80% of free memory
    - Disk Cache Size is 80% of free disk space
    - Prefetch is 2 times number of CPU cores
    - Parallelism is 3 times the number of CPU cores
- Default value of Disk Cache Size in File Cache is 80% of free disk space

## 2.3.0 (2024-05-16)
**Bug Fixes**
- For fuse minor version check rely on the fusermount3 command output rather then one exposed from fuse_common.
- Fixed large number of threads from TLRU causing crash during disk eviction in block-cache.
- Fixed issue where get attributes was failing for directories in blob accounts when CPK flag was enabled.

**Features**
- Added support for authentication using Azure CLI.

**Other Changes**
- Added support in
    - Ubuntu 24.04 (x86_64 and ARM64)
    - Rocky Linux 8 and 9
    - Alma Linux 8 and 9
- Added support for FIPS based Linux systems.
- Updated dependencies to address security vulnerabilities.

## 2.3.0~preview.1 (2024-04-04)
**Bug Fixes**
- [#1057](https://github.com/Azure/azure-storage-fuse/issues/1057) Fixed the issue where user-assigned identity is not used to authenticate when system-assigned identity is enabled.
- Listing blobs is now supported for blob names that contain characters that aren't valid in XML (U+FFFE or U+FFFF).
- [#1359](https://github.com/Azure/azure-storage-fuse/issues/1359), [#1368](https://github.com/Azure/azure-storage-fuse/issues/1368) Fixed RHEL 8.6 mount failure

**Features**
- Migrated to the latest [azblob SDK](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/storage/azblob).
- Migrated to the latest [azdatalake SDK](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake).
- Migrated from deprecated ADAL to MSAL through the latest [azidentity SDK](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/azidentity).
- Added support for uploading blobs in cold and premium tier.
- Support CPK for adls storage accounts.
- Lazy-write support for async flush and close file call. Actual upload will be scheduled in background when this feature is enabled.

## 2.2.1 (2024-02-28)
**Bug Fixes**
- Fixed panic while truncating a file to a very large size.
- Fixed block-cache panic on flush of a file which has no active changeset
- Fixed block-cache panic on renaming a file and then flushing older handle
- Fixed block-cache flush resulting in invalid-block-list error

## 2.2.0 (2024-01-24)
**Bug Fixes**
- Invalidate attribute cache entry on `PathAlreadyExists` error in create directory operation.
- When `$HOME` environment variable is not present, use the current directory.
- Fixed mount failure on nonempty mount path for fuse3.

**Features**
- Support CPK for block storage accounts.
- Added support to write files using block-cache
    - Optimized for sequential writing
    - Editing/Appending existing files works only if files were originally created using block-cache with the same block size

## 2.1.2 (2023-11-17)
**Bug Fixes**
- [#1243](https://github.com/Azure/azure-storage-fuse/issues/1243) Fixed issue where symlink was not working for ADLS accounts.
- [#1259](https://github.com/Azure/azure-storage-fuse/issues/1259) sync-to-flush will force upload the file contents to container.
- [#1285](https://github.com/Azure/azure-storage-fuse/issues/1285) Rename directory fails for blob accounts when marker blob does not exist for source directory.
- [#1284](https://github.com/Azure/azure-storage-fuse/issues/1284) Fixed truncate behaviour for streaming write.
- [#1142](https://github.com/Azure/azure-storage-fuse/issues/1142) Fixed truncate behaviour for streaming write.
- Randomize token refresh interval for MSI and SPN to support multi-instance deployment.

## 2.1.1 (2023-10-31)
**Bug Fixes**
- [#1237](https://github.com/Azure/azure-storage-fuse/issues/1237) Fixed the case sensitivity of content type for file extensions.
- [#1230](https://github.com/Azure/azure-storage-fuse/issues/1230) Disable deletion of files from local-cache on sync. Use `--ignore-sync` cli option to enable this.
- Rename API for HNS account now works with user delegation SAS
- SAS token is redacted in logs for rename api over dfs endpoint
- Allow user to configure custom AAD endpoint using MSI_ENPOINT environment variable for MSI based authentication
- Fail mount if block-cache prefetch count exceeds the defined memory limits.
- uid/gid supplied as CLI parameters will be shown as actual user/group while listing files.
- Corrected handling of `umask` libfuse option.

**Optimizations**
- Optimized file-cache to skip download when O_TRUNC flag is provided in open call.
- Refresh token 5 minutes before the expiry instead of last 10 seconds.

**Features**
- Sync in stream mode will force upload the file to storage container.
- Fail `Open` and `Write` operations with file-cache if the file size exceeds the high threshold set with local cache limits.

## 2.1.0 (2023-08-31)
**Features**
- Added support for ARM64 architecture.
- Block cache component added to support faster serial reads of large files with prefetching of blocks
    - As of now only one file single threaded read is faster
    - Only read-only mounts will support block-cache
- Adaptive prefetching to support random reads without incurring extra network cost
- Block cache with disk backup to reduce network cost if same blocks are read again
- On AML compute cluster MSI authentication is now supported (this will use the identity assigned to compute cluster) 

**Bug Fixes**
- Fix to evict the destination file from local cache post rename file operation.
- If `$PATH` is not populated correctly, find out correct path for `du` command.
- Disable `kernel_cache` and `writeback_cache` when `direct_io` is set.
- Fix FUSE CLI parameter parsing, where CLI overrides parameters provided in config file.
- [#1226](https://github.com/Azure/azure-storage-fuse/issues/1226) If max disk-cache size is not configured, check the available disk space to kick-in early eviction.
- [#1230](https://github.com/Azure/azure-storage-fuse/issues/1230) Truncate file locally and then upload instead of downloading it again.

## 2.0.5 (2023-08-02)
**Features**
- In case of MSI based authentication, user shall provide object-id of the identity and honour-acl flag for file-system to work with ACLs assigned to the given identity instead of permissions.
- Added support to read OAuth token from a user given file.

**Bug Fixes**
- Fixed priority level check of components to reject invalid pipeline entries.
- [#1196](https://github.com/Azure/azure-storage-fuse/issues/1196) 100% CPU usage in 2.0.4 fixed.
- [#1207](https://github.com/Azure/azure-storage-fuse/issues/1207) Fix log-rotate script.
- Unmount command was looking for `fusermount` while on fuse3 systems it should be looking for `fusermount3`.
- If `du` command is not found skip checking for disk usage in LRU cache-eviction policy.
- V1 flag of `file-cache-timeout-in-seconds` not interpreted correctly by V2 and causing eviction policy to assume its 0. 
- If `du` is not found on standard path try paths where it can potentially be found.
- Fix uid/gid marshalling for `mountv1` command, which was resulting in panic.

## 2.0.4 (2023-07-03)
**Features**
- Added new config parameter "max-fuse-threads" under "libfuse" config to control max threads allowed at libfuse layer.
- Added new config parameter 'refresh-sec' in 'file-cache'. When file-cache-timeout is set to a large value, this field can control when to refresh the file if file in container has changed.
- Added FUSE option `direct_io` to bypass the kernel cache and perform direct I/O operations.


**Bug Fixes**
- [#1116](https://github.com/Azure/azure-storage-fuse/issues/1116) Relative path for tmp-cache is resulting into file read-write failure.
- [#1151](https://github.com/Azure/azure-storage-fuse/issues/1151) Reason for unmount failure is not displayed in the console output.
- Remove leading slashes from subdirectory name.
- [#1156](https://github.com/Azure/azure-storage-fuse/issues/1156) Reuse 'auth-resource' config to alter scope of SPN token.
- [#1175](https://github.com/Azure/azure-storage-fuse/issues/1175) Divide by 0 exception in Stream in case of direct streaming option.
- [#1161](https://github.com/Azure/azure-storage-fuse/issues/1161) Add more verbose logs for pipeline init failures
- Return permission denied error for `AuthorizationPermissionMismatch` error from service.
- [#1187](https://github.com/Azure/azure-storage-fuse/issues/1187) File-cache path will be created recursively, if it does not exist.
- Resolved bug related to constant 5% CPU usage even where there is no activity on the blobfuse2 mounted path.

## 2.0.3 (2023-04-26)
**Bug Fixes**
- [#1080](https://github.com/Azure/azure-storage-fuse/issues/1080) HNS rename flow does not encode source path correctly.
- [#1081](https://github.com/Azure/azure-storage-fuse/issues/1081) Blobfuse will exit with non-zero status code if allow_other option is used but not enabled in fuse config.
- [#1079](https://github.com/Azure/azure-storage-fuse/issues/1079) Shell returns before child process mounts the container and if user tries to bind the mount it leads to inconsistent state.
- If mount fails in forked child, blobfuse2 will return back with status error code.
- [#1100](https://github.com/Azure/azure-storage-fuse/issues/1100) If content-encoding is set in blob then transport layer compression shall be disabled.
- Subdir mount is not able to list blobs correctly when virtual-directory is turned on.
- Adding support to pass down uid/gid values supplied in mount to libfuse.
- [#1102](https://github.com/Azure/azure-storage-fuse/issues/1102) Remove nanoseconds from file times as storage does not provide that  granularity.
- [#1113](https://github.com/Azure/azure-storage-fuse/issues/1113) Allow-root option is not sent down to libfuse.

**Features**
- Added new CLI parameter "--sync-to-flush". Once configured sync() call on file will force upload a file to storage container. As this is file handle based api, if file was not in file-cache it will first download and then upload the file. 
- Added new CLI parameter "--disable-compression". Disables content compression at transport layer. Required when content-encoding is set to 'gzip' in blob.
- Added new config "max-results-for-list" that allow users to change maximum results returned as part of list calls during getAttr.
- Added new config "max-files" that allows users to change maximum files attributes that can be cached in attribute cache.
- Ensures all panic errors are logged before blobfuse crashes. 

## 2.0.2 (2023-02-23)
**Bug Fixes**
- [#999](https://github.com/Azure/azure-storage-fuse/issues/999) Upgrade dependencies to resolve known CVEs.
- [#1002](https://github.com/Azure/azure-storage-fuse/issues/1002) In case version check fails to connect to public container, dump a log to check network and proxy settings.
- [#1006](https://github.com/Azure/azure-storage-fuse/issues/1006) Remove user and group config from logrotate file.
- [csi-driver #809](https://github.com/kubernetes-sigs/blob-csi-driver/issues/809) Fail to mount when uid/gid are provided on command line.
- [#1032](https://github.com/Azure/azure-storage-fuse/issues/1032) `mount all` CLI params parsing fix when no `config-file` and `tmp-path` is provided.
- [#1015](https://github.com/Azure/azure-storage-fuse/issues/1015) Default value of `ignore-open-flags` config parameter changed to `true`.
- [#1038](https://github.com/Azure/azure-storage-fuse/issues/1038) Changing default daemon permissions.
- [#1036](https://github.com/Azure/azure-storage-fuse/issues/1036) Fix to avoid panic when $HOME dir is not set.
- [#1036](https://github.com/Azure/azure-storage-fuse/issues/1036) Respect --default-working-dir cli param and use it as default log file path.
- If version check fails due to network issues, mount/mountall/mountv1 command used to terminate. From this release it will just emit an error log and mount will continue.
- If default work directory does not exists, mount shall create it before daemonizing.
- Default value of 'virtual-directory' is changed to true. If your data is created using Blobfuse or AzCopy pass this flag as false in mount command.

## 2.0.1 (2022-12-02)
- Copy of GA release of Blobfuse2. This release was necessary to ensure the GA version resolves ahead of the preview versions.

## 2.0.0 (2022-11-30) (GA release)
**Bug Fixes**
- [#968](https://github.com/Azure/azure-storage-fuse/issues/968) Duplicate directory listing
- [#964](https://github.com/Azure/azure-storage-fuse/issues/964) Rename for FNS account failing with source does not exists error
- [#972](https://github.com/Azure/azure-storage-fuse/issues/972) Mount all fails 
- Added support for "-o nonempty" to mount on a non-empty mount path
- [#985](https://github.com/Azure/azure-storage-fuse/pull/985) fuse required when installing blobfuse2 on a fuse3 supported system

**Breaking Changes**
- Defaults for retry policy changed. Max retries: 3 to 5, Retry delay: 3600 to 900 seconds, Max retry delay: 4 to 60 seconds

**Features**
- Added new CLI parameter "--subdirectory=" to mount only a subdirectory from given container 


## 2.0.0-preview.4 (2022-11-03)
**Breaking Changes**
- Renamed ignore-open-flag config parameter to ignore-open-flags to match CLI parameter
- Renamed health-monitor section in config file to health_monitor

**Features**
- Added support for health-monitor stop --pid=<pid> and health-monitor stop all commands
- Added support to work with virtual directories without special marker directory using the virtual-directory config option.
- Added support for object ID support for MSI credentials
- Added support for system assigned IDs for MSI credentials

**Bug Fixes**
- Auto detect auth mode based on storage config
- Auto correct endpoint for public cloud
- In case of invalid option or failure CLI to return non-zero return code
- ignore-open-flags CLI parameter is now correctly read
- [#921](https://github.com/Azure/azure-storage-fuse/issues/921): Mount using /etc/fstab fixed
- Fixed a bug where mount all required a config file
- [#942](https://github.com/Azure/azure-storage-fuse/issues/942): List api failing when backend does not return any item but only a valid token
- Fix bug in SDK trace logging which prints (MISSING) in log entries

## 2.0.0-preview.3  (2022-09-02)
**Features**
- Added support for directory level SAS while mounting a subdirectory
- Added support for displaying mount space utilization based on file cache consumption (for example when doing `df`)
- Added support for updating MD5 sum on file upload
- Added support for validating MD5 sum on download
- Added backwards compatibility support for all blobfuse v1 CLI options
- Added support to allow disabling writeback cache if a customer is opening a file with O_APPEND
- Added support to ignore append flag on open when writeback cache is on

**Bug Fixes**
- Fixed a bug in parsing output of disk utilization summary
- Fixed a bug in parsing SAS token not having '?' as first character
- Fixed a bug in append file flow resolving data corruption
- Fixed a bug in MSI auth to send correct resource string
- Fixed a bug in OAuth token parsing when expires_on denotes numbers of seconds
- Fixed a bug in rmdir flow. Dont allow directory deletion if local cache says its empty. On container it might still have files.
- Fixed a bug in background mode where auth validation would be run twice
- Fixed a bug in content type parsing for a 7z compressed file
- Fixed a bug in retry logic to retry in case of server timeout errors

## 2.0.0-preview.2 (2022-05-31)
**Performance Improvements**
- fio: Outperforms blobfuse by 10% in sequential reads

**Features**
- Added support for Debian 11 and Mariner OS
- Added support to load an external extension library
- Added support to mount without a config file
- Added support to preserve file metadata 
- Added support to preserve additional principals added to the ACL
- Added support to stream writes (without caching)
- Added support to warn customers if using a vulnerable version of Blobfuse2
- Added support to warn customers if using an older version of Blobfuse2
- Added support for . and .. in listing

**Breaking Changes**
- Changed default logging to syslog if the syslog service is running, otherwise file based 

**Bug Fixes**
- Fixed a bug that caused reads to be shorter than expected
- Fixed bug where remount on empty containers was not throwing error when the mount path has trailing '/'
- Fixed a bug where the DIRECT flag was not masked out
- Fixed a bug where files > 80GB would fail to upload when block size is not explicitly set
- Fixed a bug where the exit status was 0 despite invalid flags being passed
- Fixed bug where endpoint would be populated incorrectly when passed as environment variable
- Fixed a bug where mounting to an already mounted path would not fail 
- Fixed a bug where newly created datalake files > 256MB would fail to upload
- Fixed a bug that caused parameters explicitly set to 0 to be the default value
- Fixed a bug where `df` command showed root stats rather than Blobfuse mount file cache stats

## 2.0.0-preview.1 (2022-02-14)
- First Release

**Top Features**
- Compatibility with libfuse3, including libfuse2 compatibility for OSes that do not support libfuse3
- Service version upgrade from "2018-11-09" to "2020-04-08" (STG77) through the azure-go-sdk
- Maximum blob size in a single write 64MB -> 5000MB
- Maximum block size 100MB -> 4000MB
- Maximum file size supported 4.77TB -> 196TB
- File creation time and last access time now pulled from service 
- Passthrough directly from filesystem calls to Azure Storage APIs
- Read streaming (helpful for large files that cannot fit on disk)
- Logging to syslog or a file
- Mount a subdirectory in a container
- Mount all containers in an account
- Automatic blobfuse2 version checking and prompt for users to upgrade
- Encrypted config support 
- Present custom default permissions for files in block blob accounts
- Attribute cache invalidation based on timeout
- Set custom default blob tier while uploading files to container
- Pluggable cache eviction policies for file cache and streaming 

**User Experience**

Blobfuse2 supports a special command that will accept the v1 CLI parameters and v1 config file format, convert it to a v2 config format and mount with v2. 

Blobfuse2 exposes all supported options in a clean yaml formatted configuration file in addition to a few common options exposed as CLI parameters. In contrast, Blobfuse exposes most of its options as CLI parameters and a few others in a key-value configuration file. 

**Validation**
Extensive suite of validation run with focus on scale and compatibility.

Various improvements/parity to existing blobfuse validated like

- Listing of >1M files: Parity under the same mount conditions.
- Git clone: Outperforms blobfuse by 20% in git clone (large repo, with over 1 million objects).
- resnet-50: Parity at 32 threads.
