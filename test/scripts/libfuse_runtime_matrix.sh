#!/bin/bash
# Runs the libfuse worker thread and shutdown integration tests and benchmarks
# (component/libfuse/worker_threads_integration_test.go, component/libfuse/shutdown_integration_test.go) with the
# libfuse versions of the distributions blobfuse2 supports. Fails if a test fails with any version, or if the read
# throughput with a version is below MIN_RATIO of the best version's.
#
# Usage: test/scripts/libfuse_runtime_matrix.sh
#
# Environment:
#   LIBFUSE_VERSIONS  libfuse versions to run with (default "3.10.5 3.14.0 3.16.2 3.18.2": Ubuntu 22.04 and SLES 15,
#                     Ubuntu 24.04 and Debian 12, RHEL 10 and Azure Linux 3.0, Ubuntu 26.04). Each needs a checksum
#                     pinned below.
#   COUNT             runs of every benchmark per version (default 3)
#   MIN_RATIO         lowest median throughput of a version, as a fraction of the best version's (default 0.5)
#   CACHE_DIR         where the built libfuse versions and build tools are kept between runs (default .bin/libfuse)
#   OUT_DIR           where to put the results (default: a temporary directory)
#
# Which libfuse serves a mount is decided when blobfuse2 starts, by the dynamic linker, so the worker threads of a
# mount depend on the distribution rather than on the build. libfuse 3.12 and later cap them, for example, and served
# blobfuse2 with 10 workers until it passed "-o max_threads". CI agents run Ubuntu 22.04 and its libfuse 3.10, which
# does not cap, so this script builds every version from its release tarball, with the fixes that distributions apply
# to it (see libfuse_patches), and loads it with LD_LIBRARY_PATH. The kernel and fusermount3 of the machine serve all
# versions. As in the release packages, one test binary built against the oldest libfuse3.so.3 version (up to 3.16)
# runs with all of those, and one built against the oldest libfuse3.so.4 version (3.17 and later) with those.
#
# Needs /dev/fuse, fusermount3, gcc, curl and python3. Without root, the tests mount through fusermount3.

set -euo pipefail

versions="$(tr ' ' '\n' <<< "${LIBFUSE_VERSIONS:-3.10.5 3.14.0 3.16.2 3.18.2}" | grep . | sort -uV)"
count="${COUNT:-3}"
min_ratio="${MIN_RATIO:-0.5}"
repo="$(git rev-parse --show-toplevel)"
cache_dir="${CACHE_DIR:-$repo/.bin/libfuse}"
out_dir="${OUT_DIR:-$(mktemp -d)}"
mkdir -p "$cache_dir" "$out_dir"
cache_dir="$(cd "$cache_dir" && pwd)"
out_dir="$(cd "$out_dir" && pwd)"
export CGO_ENABLED=1 GOTOOLCHAIN=local

# Release tarballs of https://github.com/libfuse/libfuse/releases: file name and sha256
declare -A libfuse_tarball=(
    [3.10.5]="fuse-3.10.5.tar.xz b2e283485d47404ac896dd0bb7f7ba81e1470838e677e45f659804c3a3b69666"
    [3.14.0]="fuse-3.14.0.tar.xz 96115b2a8ff34bd1e0c7b00c5dfd8297571d7e165042b94498c9a26356a9a70a"
    [3.16.2]="fuse-3.16.2.tar.gz f797055d9296b275e981f5f62d4e32e089614fc253d1ef2985851025b8a0ce87"
    [3.17.2]="fuse-3.17.2.tar.gz 3d932431ad94e86179e5265cddde1d67aa3bb2fb09a5bd35c641f86f2b5ed06f"
    [3.18.2]="fuse-3.18.2.tar.gz f01de85717e20adf5f98aff324acd85dd73d61a5ca3834d573dcf0bd6e54a298"
)
# Fixes that distributions apply to their package of a libfuse version, by libfuse commit, see apply_patch. Debian 12
# and Ubuntu 24.04 ship 3.14.0 with ab5ca07af0 of 3.14.1, without which fuse_main() ignores "-o max_threads" and
# mounts keep 10 worker threads.
declare -A libfuse_patches=(
    [3.14.0]="ab5ca07af0"
)
# Build tools, downloaded if meson 0.60 or newer (needed by libfuse 3.18) and ninja are not installed
meson_version=1.5.2
meson_sha256=f955e09ab0d71ef180ae85df65991d58ed8430323de7d77a37e11c9ea630910b
ninja_version=1.12.1
declare -A ninja_zip=(
    [x86_64]="ninja-linux.zip 6f98805688d19672bd699fbbfa2c2cf0fc054ac3df1f0e6a47664d963d530255"
    [aarch64]="ninja-linux-aarch64.zip 5c25c6570b0155e95fce5918cb95f1ad9870df5768653afe128db822301a05a1"
)

# The tests mount in a directory of their own, the TMPDIR they get below, so that the cleanup can unmount what they left
# mounted if they were killed, for example by -test.timeout, without touching the mounts of other test runs
mount_dir="$(mktemp -d --tmpdir libfuse-runtimes.XXXXXX)"
mount_dir="$(cd "$mount_dir" && pwd -P)"
cleanup() {
    for mount in $(awk -v dir="$mount_dir/" 'index($5, dir) == 1 {print $5}' /proc/self/mountinfo); do
        fusermount3 -u -z "$mount" || true
    done
    # --one-file-system: never delete files through a mount that could not be unmounted
    rm -rf --one-file-system "$mount_dir"
}
trap cleanup EXIT

# download <url> <sha256> <file>
download() {
    if [[ -f "$3" ]] && sha256sum --check --status <<< "$2  $3"; then
        return
    fi
    curl -sSfL --retry 3 -o "$3.part" "$1"
    if ! sha256sum --check --status <<< "$2  $3.part"; then
        echo "Checksum mismatch for $1" >&2
        exit 1
    fi
    mv "$3.part" "$3"
}

meson=(meson)
setup_build_tools() {
    if command -v meson >/dev/null && command -v ninja >/dev/null &&
        python3 -c 'import sys; sys.exit(tuple(map(int, sys.argv[1].split(".")[:2])) < (0, 60))' "$(meson --version)"; then
        return
    fi

    local tools="$cache_dir/tools" arch zip sha
    arch="$(uname -m)"
    if [[ -z "${ninja_zip[$arch]:-}" ]]; then
        echo "Install meson 0.60 or newer and ninja, no ninja download is pinned for $arch" >&2
        exit 1
    fi
    read -r zip sha <<< "${ninja_zip[$arch]}"
    mkdir -p "$tools/bin"
    download "https://github.com/mesonbuild/meson/releases/download/$meson_version/meson-$meson_version.tar.gz" \
        "$meson_sha256" "$tools/meson-$meson_version.tar.gz"
    download "https://github.com/ninja-build/ninja/releases/download/v$ninja_version/$zip" "$sha" "$tools/$zip"
    tar -xzf "$tools/meson-$meson_version.tar.gz" -C "$tools"
    python3 -m zipfile -e "$tools/$zip" "$tools/bin"
    chmod +x "$tools/bin/ninja"
    meson=(python3 "$tools/meson-$meson_version/meson.py")
    export PATH="$tools/bin:$PATH"
}

# apply_patch <libfuse commit> <source dir>: applies a fix from libfuse_patches to the source of an older version
apply_patch() {
    case "$1" in
    ab5ca07af0)
        # fuse_main_real() also passes the max_threads parsed from the command line to the loop
        sed -i 's/^\([[:space:]]*\)fuse_loop_cfg_set_idle_threads(loop_config, opts\.max_idle_threads);$/&\n\1fuse_loop_cfg_set_max_threads(loop_config, opts.max_threads);/' \
            "$2/lib/helper.c"
        grep -q 'fuse_loop_cfg_set_max_threads(loop_config, opts\.max_threads);' "$2/lib/helper.c"
        ;;
    *)
        return 1
        ;;
    esac
}

# build_libfuse <version>: builds libfuse into $cache_dir/<version>, unless it is there already
build_libfuse() {
    local version="$1" prefix="$cache_dir/$1" tarball sha work log patch
    local recipe="$1${libfuse_patches[$1]:+ with libfuse commit ${libfuse_patches[$1]}}"
    # .complete holds the version and the patches it was built with
    if [[ -f "$prefix/.complete" && "$(< "$prefix/.complete")" == "$recipe" ]]; then
        return
    fi
    if [[ -z "${libfuse_tarball[$version]:-}" ]]; then
        echo "No tarball checksum pinned for libfuse $version in $0" >&2
        exit 1
    fi
    read -r tarball sha <<< "${libfuse_tarball[$version]}"

    echo "Building libfuse $recipe"
    download "https://github.com/libfuse/libfuse/releases/download/fuse-$version/$tarball" "$sha" "$cache_dir/$tarball"
    work="$(mktemp -d)"
    log="$out_dir/build-libfuse-$version.log"
    tar -xf "$cache_dir/$tarball" -C "$work"
    for patch in ${libfuse_patches[$version]:-}; do
        if ! apply_patch "$patch" "$work/fuse-$version"; then
            echo "Failed to apply libfuse commit $patch to libfuse $version" >&2
            exit 1
        fi
    done
    rm -rf "$prefix"
    if ! { "${meson[@]}" setup "$work/build" "$work/fuse-$version" --prefix="$prefix" --libdir=lib \
        -Dutils=false -Dexamples=false -Dtests=false && ninja -C "$work/build" install; } > "$log" 2>&1; then
        cat "$log" >&2
        echo "Failed to build libfuse $version" >&2
        exit 1
    fi
    rm -rf "$work"
    echo "$recipe" > "$prefix/.complete"
}

# soname of a libfuse version: libfuse3.so.3 up to 3.16, libfuse3.so.4 from 3.17
soname_of() {
    if [[ -e "$cache_dir/$1/lib/libfuse3.so.4" ]]; then
        echo libfuse3.so.4
    else
        echo libfuse3.so.3
    fi
}

setup_build_tools
for version in $versions; do
    build_libfuse "$version"
done

declare -A test_binary
for version in $versions; do
    soname="$(soname_of "$version")"
    if [[ -z "${test_binary[$soname]:-}" ]]; then
        echo "Building the tests against libfuse $version for $soname"
        test_binary[$soname]="$out_dir/$soname.test"
        (cd "$repo" && CGO_CFLAGS="-O2 -g -I$cache_dir/$version/include" CGO_LDFLAGS="-L$cache_dir/$version/lib" \
            go test -c -tags=integration -o "${test_binary[$soname]}" ./component/libfuse)
    fi
done

failed=()
for version in $versions; do
    binary="${test_binary[$(soname_of "$version")]}"
    export LD_LIBRARY_PATH="$cache_dir/$version/lib"

    echo "=== libfuse $version: tests"
    if ! TMPDIR="$mount_dir" "$binary" -test.run '^(TestWorkerThreadsIntegration|TestShutdownIntegration)$' -test.v -test.count 1 -test.timeout 10m 2>&1 |
        tee "$out_dir/$version-tests.txt"; then
        failed+=("libfuse $version: tests failed")
    elif grep -q -- '--- SKIP' "$out_dir/$version-tests.txt"; then
        failed+=("libfuse $version: tests were skipped")
    fi

    echo "=== libfuse $version: benchmarks"
    # libfuse logs to stderr, which is kept apart so that it cannot break up the result lines of the benchmarks
    if ! TMPDIR="$mount_dir" "$binary" -test.run '^$' -test.bench '^BenchmarkLatencyBoundReads$' -test.count "$count" -test.timeout 20m \
        2> "$out_dir/$version-bench-stderr.txt" | tee "$out_dir/$version-bench.txt"; then
        failed+=("libfuse $version: benchmarks failed")
    fi
    if [[ -s "$out_dir/$version-bench-stderr.txt" ]]; then
        echo "stderr:"
        cat "$out_dir/$version-bench-stderr.txt"
    fi

    # The tests and benchmarks log the version of the libfuse they loaded
    if ! grep -qE "libfuse ${version//./\\.}\$" "$out_dir/$version-tests.txt" "$out_dir/$version-bench.txt"; then
        failed+=("libfuse $version: the tests did not load libfuse $version")
    fi
done
unset LD_LIBRARY_PATH

# Median of every benchmark metric per version, and the versions whose throughput is missing or below min_ratio of the
# best
if ! python3 - "$out_dir" "$min_ratio" $versions <<'EOF' | tee "$out_dir/summary.txt"; then
import collections, re, statistics, sys

out_dir, min_ratio, versions = sys.argv[1], float(sys.argv[2]), sys.argv[3:]
throughput = {"reads/s", "MiB/s"}
# Checked even without results, so that a benchmark that was skipped, renamed or not run fails instead of passing
required = {("LatencyBoundReads/direct", "reads/s"), ("LatencyBoundReads/buffered", "MiB/s")}
# BenchmarkLatencyBoundReads/direct-32   14025   84782 ns/op   128.0 reads-in-flight   11795 reads/s
result = re.compile(r"^Benchmark(\S+?)(-\d+)?\s+\d+\s+(.+)$")
samples = collections.defaultdict(list)  # (benchmark, metric, version) -> values
for version in versions:
    for line in open(f"{out_dir}/{version}-bench.txt"):
        match = result.match(line)
        if not match:
            continue
        fields = match.group(3).split()
        for value, metric in zip(fields[0::2], fields[1::2]):
            try:
                samples[(match.group(1), metric, version)].append(float(value))
            except ValueError:
                pass

rows = sorted(required | {(name, metric) for name, metric, _ in samples if metric not in ("ns/op", "B/op", "allocs/op")})
print(f"{'benchmark':32} {'metric':16}" + "".join(f"{v:>12}" for v in versions))
slow = []
for name, metric in rows:
    medians = {v: statistics.median(samples[(name, metric, v)]) for v in versions if samples[(name, metric, v)]}
    print(f"{name:32} {metric:16}" + "".join(f"{medians[v]:12.1f}" if v in medians else f"{'-':>12}" for v in versions))
    if metric in throughput and len(medians) == len(versions):
        best = max(medians.values())
        slow += [f"{name} {metric} with libfuse {v}: {m:.1f}, below {min_ratio} of {best:.1f}"
                 for v, m in medians.items() if m < min_ratio * best]
    elif metric in throughput:
        missing = " ".join(v for v in versions if v not in medians)
        slow.append(f"{name} {metric}: no result with libfuse {missing}")

if slow:
    print("\nThroughput too low or missing:\n" + "\n".join(slow))
    sys.exit(1)
EOF
    failed+=("throughput is missing or differs too much between libfuse versions")
fi

echo "Results are in $out_dir"
if (( ${#failed[@]} > 0 )); then
    printf 'FAILED: %s\n' "${failed[@]}"
    exit 1
fi
echo "PASSED with libfuse $(tr '\n' ' ' <<< "$versions")"
