#!/usr/bin/env python3

import argparse
import copy
import hashlib
import json
import os
import platform
import shutil
import stat
import statistics
import subprocess
import sys
import time
import urllib.request
from contextlib import contextmanager
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


REPO_ROOT = Path(__file__).resolve().parents[2]
BENCHMARK_CONFIG_DIR = REPO_ROOT / "perf_testing" / "config" / "benchmark"
SUITE_MANIFEST = BENCHMARK_CONFIG_DIR / "suites.json"
GIB = 1024**3

FIXTURE_LAYOUTS = {
    "setup/max_read.fio": [(f"max-read.{index}", 8 * GIB) for index in range(16)],
    "setup/warm_read.fio": [("warm-read.data", 512 * 1024**2)],
    "setup/public_single_read.fio": [("public-single-read.data", 320 * GIB)],
    "setup/public_multi_read.fio": [
        (f"public-multi-read.{index}", 80 * GIB) for index in range(4)
    ],
}


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def log(message: str) -> None:
    print(f"[{datetime.now().strftime('%H:%M:%S')}] {message}", flush=True)


def run_command(
    command: list[str],
    *,
    cwd: Path | None = None,
    env: dict[str, str] | None = None,
    timeout: int = 300,
    check: bool = True,
) -> subprocess.CompletedProcess[str]:
    result = subprocess.run(
        command,
        cwd=cwd,
        env=env,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        timeout=timeout,
        check=False,
    )
    if check and result.returncode != 0:
        output = result.stdout.strip()
        raise RuntimeError(
            f"Command failed with exit code {result.returncode}: {' '.join(command)}\n{output}"
        )
    return result


def load_manifest() -> dict[str, Any]:
    with SUITE_MANIFEST.open(encoding="utf-8") as manifest_file:
        manifest = json.load(manifest_file)
    if manifest.get("schema_version") != 1:
        raise ValueError("Unsupported benchmark suite manifest schema")
    return manifest


def load_suite(name: str) -> tuple[dict[str, Any], str]:
    manifest = load_manifest()
    suites = manifest["suites"]
    if name not in suites:
        raise ValueError(f"Unknown benchmark suite: {name}")

    suite = copy.deepcopy(suites[name])
    if any("ref" in workload for workload in suite["workloads"]):
        referenced = {
            workload["id"]: workload for workload in suites["regression"]["workloads"]
        }
        resolved_workloads = []
        for index, workload in enumerate(suite["workloads"]):
            reference = workload.get("ref")
            if reference is None:
                resolved_workloads.append(workload)
                continue
            if reference not in referenced:
                raise ValueError(
                    f"Suite {name!r} references unknown regression workload "
                    f"{reference!r} at index {index}"
                )
            resolved_workloads.append(copy.deepcopy(referenced[reference]))
        suite["workloads"] = resolved_workloads
    return suite, manifest["fixture_version"]


def percentile_value(stats: dict[str, Any], percentile: str) -> float | None:
    percentile_map = stats.get("percentile", {})
    value = percentile_map.get(percentile)
    if value is None:
        return None
    return float(value) / 1_000_000


def direction_stats(job: dict[str, Any], direction: str) -> list[dict[str, Any]]:
    if direction == "mixed":
        return [job[item] for item in ("read", "write") if job.get(item, {}).get("total_ios", 0)]
    stats = job.get(direction, {})
    if stats.get("total_ios", 0) or stats.get("iops", 0):
        return [stats]
    return []


def config_option_enabled(config_text: str, section: str, option: str) -> bool:
    in_section = False
    for raw_line in config_text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if raw_line == raw_line.lstrip():
            in_section = line == f"{section}:"
            continue
        if in_section and ":" in line:
            key, value = line.split(":", 1)
            if key.strip() == option:
                return value.strip().lower() == "true"
    return False


def parse_fio_result(result_path: Path, direction: str, wall_seconds: float) -> dict[str, float]:
    with result_path.open(encoding="utf-8") as result_file:
        fio_result = json.load(result_file)

    jobs = fio_result.get("jobs", [])
    if not jobs:
        raise ValueError(f"FIO produced no jobs in {result_path}")

    errors = [int(job.get("error", 0)) for job in jobs]
    if any(errors):
        raise RuntimeError(f"FIO reported job errors in {result_path}: {errors}")

    io_bytes = 0.0
    fio_bandwidth_mib = 0.0
    iops = 0.0
    completed_operations = 0.0
    latency_sum = 0.0
    latency_count = 0.0
    latency_percentiles: dict[str, list[float]] = {"50.000000": [], "95.000000": [], "99.000000": [], "99.900000": []}
    sync_percentiles: list[float] = []

    for job in jobs:
        stats_groups = direction_stats(job, direction)
        if not stats_groups:
            raise ValueError(f"FIO job {job.get('jobname')} has no {direction} statistics")
        for stats in stats_groups:
            completed_operations += float(stats.get("total_ios", 0))
            io_bytes += float(stats.get("io_bytes", 0))
            if "bw_bytes" in stats:
                fio_bandwidth_mib += float(stats["bw_bytes"]) / 1024**2
            else:
                fio_bandwidth_mib += float(stats.get("bw", 0)) / 1024
            iops += float(stats.get("iops", 0))

            latency = stats.get("lat_ns", {})
            count = float(latency.get("N", stats.get("total_ios", 0)))
            if count > 0 and latency.get("mean") is not None:
                latency_sum += float(latency["mean"]) * count
                latency_count += count

            if count > 0:
                completion = stats.get("lat_ns", {}).get("percentile", {})
                if not completion:
                    completion = stats.get("clat_ns", {}).get("percentile", {})
                for percentile in latency_percentiles:
                    if percentile in completion:
                        latency_percentiles[percentile].append(float(completion[percentile]) / 1_000_000)

        sync_p99 = percentile_value(job.get("sync", {}).get("lat_ns", {}), "99.000000")
        if sync_p99 is not None:
            sync_percentiles.append(sync_p99)

    end_to_end_throughput_mib_s = (
        (io_bytes / 1024**2) / wall_seconds if io_bytes and wall_seconds else 0.0
    )
    metrics = {
        "io_gib": io_bytes / GIB,
        "elapsed_seconds": wall_seconds,
        "end_to_end_seconds": wall_seconds,
        "throughput_mib_s": end_to_end_throughput_mib_s,
        "end_to_end_throughput_mib_s": end_to_end_throughput_mib_s,
        "fio_throughput_mib_s": fio_bandwidth_mib,
        "iops": iops,
        "completed_operations": completed_operations,
        "operations_per_second": iops,
        "operation_duration_seconds": completed_operations / iops if iops else 0.0,
    }
    if latency_count:
        metrics["latency_mean_ms"] = (latency_sum / latency_count) / 1_000_000
    for percentile, values in latency_percentiles.items():
        if values:
            label = percentile.split(".")[0]
            if percentile == "99.900000":
                label = "99_9"
            metrics[f"latency_p{label}_ms"] = max(values)
    if sync_percentiles:
        metrics["sync_latency_p99_ms"] = max(sync_percentiles)
    return metrics


def summarize_samples(samples: list[dict[str, Any]]) -> dict[str, dict[str, float]]:
    metric_names = sorted(
        {
            metric
            for sample in samples
            for metric, value in sample["metrics"].items()
            if isinstance(value, (int, float))
        }
    )
    summary: dict[str, dict[str, float]] = {}
    for metric in metric_names:
        values = [float(sample["metrics"][metric]) for sample in samples if metric in sample["metrics"]]
        median = statistics.median(values)
        absolute_deviations = [abs(value - median) for value in values]
        summary[metric] = {
            "median": median,
            "mad": statistics.median(absolute_deviations),
            "min": min(values),
            "max": max(values),
        }
    return summary


def validate_operation_metrics(workload: dict[str, Any], metrics: dict[str, float]) -> None:
    expected_operations = workload.get("parameters", {}).get("operations")
    if expected_operations is None:
        return

    completed_operations = int(metrics.get("completed_operations", 0))
    if completed_operations != int(expected_operations):
        raise RuntimeError(
            f"Operation count invariant failed for {workload['id']}: "
            f"completed {completed_operations}, expected {expected_operations}"
        )
    if metrics.get("operations_per_second", 0) <= 0:
        raise RuntimeError(
            f"Operation rate invariant failed for {workload['id']}: "
            f"{metrics.get('operations_per_second', 0)} ops/s"
        )


def network_to_io_ratio(direction: str, rx_mib: float, tx_mib: float, io_gib: float) -> float:
    if io_gib <= 0:
        return 0.0
    if direction == "read":
        network_mib = rx_mib
    elif direction == "write":
        network_mib = tx_mib
    else:
        network_mib = rx_mib + tx_mib
    return network_mib / (io_gib * 1024)


def azure_instance_metadata(opener: Any | None = None) -> dict[str, str]:
    if opener is None:
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    request = urllib.request.Request(
        "http://169.254.169.254/metadata/instance/compute?api-version=2021-02-01",
        headers={"Metadata": "true"},
    )
    try:
        with opener.open(request, timeout=2) as response:
            payload = json.load(response)
    except (OSError, ValueError):
        return {}
    return {
        key: str(payload[source])
        for key, source in (("vm_size", "vmSize"), ("azure_region", "location"))
        if payload.get(source)
    }


def compute_profile(environment: dict[str, Any]) -> str:
    vm_size = environment.get("vm_size")
    if vm_size:
        return str(vm_size)
    cpu_count = environment.get("cpu_count", "unknown")
    memory_gib = environment.get("memory_gib", "unknown")
    return f"{cpu_count} CPUs / {memory_gib} GiB"


def remove_trial_data(work_dir: Path, target: str, keep_data: bool) -> None:
    if target == "ephemeral" and not keep_data and work_dir.exists():
        shutil.rmtree(work_dir)


def paths_overlap(first: Path, second: Path) -> bool:
    return first == second or first in second.parents or second in first.parents


def validate_cache_path(
    cache_dir: Path,
    *,
    mount_dir: Path,
    output_dir: Path,
    binary: Path,
    config: Path,
) -> None:
    cache_dir = cache_dir.resolve()
    protected_paths = {
        "mount directory": mount_dir.resolve(),
        "output directory": output_dir.resolve(),
        "repository checkout": REPO_ROOT,
        "current working directory": Path.cwd().resolve(),
        "Blobfuse2 binary": binary.resolve(),
        "mount config": config.resolve(),
    }
    for label, protected_path in protected_paths.items():
        if paths_overlap(cache_dir, protected_path):
            raise ValueError(
                f"Unsafe cache directory {cache_dir}: it overlaps the {label} "
                f"{protected_path}"
            )
    if cache_dir == Path(cache_dir.anchor) or len(cache_dir.parts) < 4:
        raise ValueError(
            f"Unsafe cache directory {cache_dir}: use a dedicated directory at least "
            "three levels below the filesystem root"
        )
    if not any(part.startswith("blobfuse-") for part in cache_dir.parts):
        raise ValueError(
            f"Unsafe cache directory {cache_dir}: a dedicated path component must "
            "begin with 'blobfuse-'"
        )


@contextmanager
def open_private_cache(cache_dir: Path, *, create: bool = False):
    parts = cache_dir.absolute().parts[1:]
    if not parts or ".." in parts:
        raise ValueError(f"Unsafe cache directory {cache_dir}")
    flags = os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW
    uid = os.geteuid()
    fd = os.open("/", flags)
    try:
        for i, part in enumerate(parts):
            try:
                child = os.open(part, flags, dir_fd=fd)
            except FileNotFoundError:
                if not create:
                    yield None
                    return
                os.mkdir(part, mode=0o700, dir_fd=fd)
                child = os.open(part, flags, dir_fd=fd)
            os.close(fd)
            fd = child
            info = os.fstat(fd)
            if i == len(parts) - 1:
                if info.st_uid != uid or info.st_mode & 0o077:
                    raise ValueError(
                        f"Cache directory {cache_dir} is not private; use a fresh directory "
                        "owned by the benchmark account with mode 0700"
                    )
            elif info.st_uid not in (0, uid) or (
                info.st_mode & 0o022 and not info.st_mode & stat.S_ISVTX
            ):
                raise ValueError(f"Unsafe cache directory {cache_dir}: untrusted ancestor {part!r}")
        yield fd
    finally:
        os.close(fd)


class BenchmarkRunner:
    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        self.binary = Path(args.binary).resolve()
        self.mount_dir = Path(args.mount_dir).resolve()
        self.cache_dir = Path(args.cache_dir).absolute()
        self.config = Path(args.config).resolve()
        self.output_dir = Path(args.output_dir).resolve()
        self.raw_dir = self.output_dir / "raw"
        self.blobfuse_log_path = self.output_dir / "blobfuse2.log"
        self.blobfuse_work_dir = self.output_dir / "blobfuse-work"
        pid_name = str(self.mount_dir).replace("/", "_") + ".pid"
        self.blobfuse_pid_path = self.blobfuse_work_dir / pid_name
        self.suite, fixture_version = load_suite(args.suite)
        self.suite["workloads"] = [
            workload
            for workload in self.suite["workloads"]
            if args.cache_mode in workload.get("cache_modes", ("block_cache", "file_cache"))
        ]
        self.fixture_dir_name = f".blobfuse-benchmark-fixtures/{fixture_version}"
        self.run_dir_name = f".blobfuse-benchmark-runs/{args.run_id}/{args.label}/{args.suite}"
        self.network_interface = self.find_network_interface()
        self.mounted = False

    def validate(self) -> None:
        validate_cache_path(
            self.cache_dir,
            mount_dir=self.mount_dir,
            output_dir=self.output_dir,
            binary=self.binary,
            config=self.config,
        )
        with open_private_cache(self.cache_dir):
            pass
        if not self.binary.is_file():
            raise FileNotFoundError(f"Blobfuse2 binary not found: {self.binary}")
        if not self.config.is_file():
            raise FileNotFoundError(f"Mount config not found: {self.config}")
        if shutil.which("fio") is None:
            raise RuntimeError("fio is not installed")
        config_text = self.config.read_text(encoding="utf-8")
        if "direct-io: true" in config_text:
            raise ValueError("Benchmark mount config must not enable mount-wide libfuse direct-io")
        if self.args.cache_mode == "file_cache" and not config_option_enabled(
            config_text, "file_cache", "sync-to-flush"
        ):
            raise ValueError("File-cache benchmark config must enable file_cache.sync-to-flush")
        for workload in self.suite["workloads"]:
            for field in ("job_file", "prepare_job"):
                if field in workload and not (BENCHMARK_CONFIG_DIR / workload[field]).is_file():
                    raise FileNotFoundError(f"Missing FIO job: {workload[field]}")
            job_lines = (BENCHMARK_CONFIG_DIR / workload["job_file"]).read_text().splitlines()
            job_options = {
                line.strip()
                for line in job_lines
                if line.strip() and not line.strip().startswith("[")
            }
            if (
                workload.get("parameters", {}).get("durability") == "end fsync"
                and "end_fsync=1" not in job_options
            ):
                raise ValueError(
                    f"Durable workload {workload['id']} must set FIO end_fsync=1"
                )
            if self.args.suite == "public":
                if not any(line.strip() == "direct=1" for line in job_lines):
                    raise ValueError(
                        f"Public workload {workload['id']} must open files with FIO direct=1"
                    )
        for fixture_job in self.suite.get("fixture_jobs", []):
            if fixture_job not in FIXTURE_LAYOUTS:
                raise ValueError(f"No fixture layout declared for {fixture_job}")

    def find_network_interface(self) -> str:
        route = run_command(["ip", "-j", "route", "show", "default"], check=False)
        if route.returncode != 0:
            raise RuntimeError(f"Unable to inspect the default network route: {route.stdout.strip()}")
        try:
            routes = json.loads(route.stdout)
        except json.JSONDecodeError as error:
            raise RuntimeError("Unable to parse the default network route") from error
        candidates = sorted(
            (
                item
                for item in routes
                if item.get("dev") and (Path("/sys/class/net") / item["dev"]).is_dir()
            ),
            key=lambda item: int(item.get("metric", 0)),
        )
        if not candidates:
            raise RuntimeError("No valid default-route interface found for benchmark validation")
        return str(candidates[0]["dev"])

    def network_bytes(self) -> tuple[int, int]:
        base = Path("/sys/class/net") / self.network_interface / "statistics"
        return int((base / "rx_bytes").read_text()), int((base / "tx_bytes").read_text())

    def clear_local_state(self) -> None:
        validate_cache_path(
            self.cache_dir,
            mount_dir=self.mount_dir,
            output_dir=self.output_dir,
            binary=self.binary,
            config=self.config,
        )
        if not shutil.rmtree.avoids_symlink_attacks:
            raise RuntimeError("Cache cleanup requires descriptor-based shutil.rmtree")
        with open_private_cache(self.cache_dir, create=True) as cache_fd:
            # Use procfs to anchor rmtree on Python 3.10, before it gained dir_fd.
            cache = Path(f"/proc/self/fd/{cache_fd}")
            for child in cache.iterdir():
                if stat.S_ISDIR(child.lstat().st_mode):
                    shutil.rmtree(child)
                else:
                    child.unlink()
        drop = run_command(
            ["sudo", "-n", "sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches"],
            timeout=60,
            check=False,
        )
        if drop.returncode != 0:
            raise RuntimeError(f"Unable to clear kernel page cache: {drop.stdout.strip()}")

    def is_mounted(self) -> bool:
        result = run_command(["findmnt", "-rn", "-T", str(self.mount_dir)], check=False)
        return result.returncode == 0 and str(self.mount_dir) in result.stdout

    def wait_for_blobfuse_exit(self, timeout: int = 120) -> None:
        deadline = time.monotonic() + timeout
        while self.blobfuse_pid_path.exists():
            if time.monotonic() >= deadline:
                raise RuntimeError(
                    f"Blobfuse2 did not finish shutdown for {self.mount_dir}; "
                    f"PID file remains at {self.blobfuse_pid_path}"
                )
            time.sleep(0.2)

    def unmount(self) -> None:
        if not self.is_mounted():
            self.mounted = False
            self.wait_for_blobfuse_exit()
            return
        run_command([str(self.binary), "unmount", str(self.mount_dir)], timeout=90, check=False)
        for _ in range(30):
            if not self.is_mounted():
                self.mounted = False
                self.wait_for_blobfuse_exit()
                return
            time.sleep(1)
        run_command(["fusermount3", "-u", "-z", str(self.mount_dir)], timeout=30, check=False)
        if self.is_mounted():
            raise RuntimeError(f"Unable to unmount {self.mount_dir}")
        self.mounted = False
        self.wait_for_blobfuse_exit()

    def mount(self) -> None:
        self.unmount()
        self.clear_local_state()
        self.mount_dir.mkdir(parents=True, exist_ok=True)
        self.blobfuse_work_dir.mkdir(parents=True, exist_ok=True)
        result = run_command(
            [
                str(self.binary),
                "mount",
                str(self.mount_dir),
                f"--config-file={self.config}",
                f"--log-file-path={self.blobfuse_log_path}",
                f"--default-working-dir={self.blobfuse_work_dir}",
            ],
            cwd=self.output_dir,
            timeout=120,
            check=False,
        )
        if result.returncode != 0:
            raise RuntimeError(f"Blobfuse2 mount failed: {result.stdout.strip()}")
        for _ in range(30):
            if self.is_mounted():
                self.mounted = True
                return
            time.sleep(1)
        raise RuntimeError(f"Blobfuse2 mount did not become ready: {result.stdout.strip()}")

    def run_fio(self, job_file: str, work_dir: Path, result_path: Path, timeout: int = 1200) -> float:
        work_dir.mkdir(parents=True, exist_ok=True)
        result_path.parent.mkdir(parents=True, exist_ok=True)
        command = [
            "fio",
            "--thread",
            "--eta=never",
            "--output-format=json+",
            f"--output={result_path}",
            f"--directory={work_dir}",
            str(BENCHMARK_CONFIG_DIR / job_file),
        ]
        start = time.monotonic()
        result = run_command(command, cwd=self.output_dir, timeout=timeout, check=False)
        elapsed = time.monotonic() - start
        if result.returncode != 0:
            raise RuntimeError(
                f"FIO job {job_file} failed with exit code {result.returncode}: {result.stdout.strip()}"
            )
        return elapsed

    def fixtures_ready(self, fixture_job: str, fixture_path: Path) -> bool:
        for relative_path, expected_size in FIXTURE_LAYOUTS[fixture_job]:
            path = fixture_path / relative_path
            try:
                if path.stat().st_size != expected_size:
                    return False
            except FileNotFoundError:
                return False
        return True

    def ensure_fixtures(self) -> None:
        fixture_jobs = self.suite.get("fixture_jobs", [])
        if not fixture_jobs:
            return
        log("Checking immutable read fixtures")
        self.mount()
        fixture_path = self.mount_dir / self.fixture_dir_name
        fixture_path.mkdir(parents=True, exist_ok=True)
        for fixture_job in fixture_jobs:
            if self.fixtures_ready(fixture_job, fixture_path):
                log(f"Fixture is ready: {fixture_job}")
                continue
            log(f"Preparing fixture: {fixture_job}")
            for relative_path, _ in FIXTURE_LAYOUTS[fixture_job]:
                path = fixture_path / relative_path
                if path.exists():
                    path.unlink()
            self.run_fio(
                fixture_job,
                fixture_path,
                self.raw_dir / "fixtures" / f"{Path(fixture_job).stem}.json",
                timeout=3600,
            )
            if not self.fixtures_ready(fixture_job, fixture_path):
                raise RuntimeError(f"Fixture validation failed after running {fixture_job}")
        self.unmount()

    def trial_work_dir(self, workload: dict[str, Any], trial: int) -> Path:
        if workload["target"] == "fixture":
            return self.mount_dir / self.fixture_dir_name
        return self.mount_dir / self.run_dir_name / workload["id"] / f"trial-{trial}"

    def run_trial(self, workload: dict[str, Any], trial: int) -> dict[str, Any]:
        self.mount()
        try:
            work_dir = self.trial_work_dir(workload, trial)
            work_dir.mkdir(parents=True, exist_ok=True)

            if workload.get("prepare_job"):
                prepare_path = self.raw_dir / workload["id"] / f"trial-{trial}-prepare.json"
                self.run_fio(workload["prepare_job"], work_dir, prepare_path)

            if workload.get("warmup"):
                warmup_path = self.raw_dir / workload["id"] / f"trial-{trial}-warmup.json"
                self.run_fio(workload["job_file"], work_dir, warmup_path)

            start_rx, start_tx = self.network_bytes()
            result_path = self.raw_dir / workload["id"] / f"trial-{trial}.json"
            wall_seconds = self.run_fio(workload["job_file"], work_dir, result_path)
            end_rx, end_tx = self.network_bytes()

            metrics = parse_fio_result(result_path, workload["direction"], wall_seconds)
            validate_operation_metrics(workload, metrics)
            metrics["network_rx_mib"] = (end_rx - start_rx) / 1024**2
            metrics["network_tx_mib"] = (end_tx - start_tx) / 1024**2
            metrics["network_to_io_ratio"] = network_to_io_ratio(
                workload["direction"],
                metrics["network_rx_mib"],
                metrics["network_tx_mib"],
                metrics["io_gib"],
            )

            minimum_ratio = workload.get("expected_network_ratio")
            if minimum_ratio is not None and metrics.get("network_to_io_ratio", 0) < minimum_ratio:
                raise RuntimeError(
                    f"Network transfer invariant failed for {workload['id']}: network/io ratio "
                    f"{metrics.get('network_to_io_ratio', 0):.3f} < {minimum_ratio:.3f}"
                )

            remove_trial_data(work_dir, workload["target"], self.args.keep_data)

            return {
                "trial": trial,
                "metrics": metrics,
            }
        finally:
            self.unmount()

    def cleanup_remote_run(self) -> None:
        if self.args.keep_data:
            return
        try:
            self.mount()
            run_path = self.mount_dir / self.run_dir_name
            if run_path.exists():
                shutil.rmtree(run_path)
            self.unmount()
        except Exception as error:
            log(f"Remote cleanup warning: {error}")
            self.unmount()

    def environment(self) -> dict[str, Any]:
        cpu_model = "unknown"
        cpuinfo = Path("/proc/cpuinfo")
        if cpuinfo.exists():
            for line in cpuinfo.read_text(errors="replace").splitlines():
                if line.startswith(("model name", "Model")) and ":" in line:
                    cpu_model = line.split(":", 1)[1].strip()
                    break
        memory_kib = 0
        for line in Path("/proc/meminfo").read_text().splitlines():
            if line.startswith("MemTotal:"):
                memory_kib = int(line.split()[1])
                break

        fio_version = run_command(["fio", "--version"]).stdout.strip()
        blobfuse_version = run_command([str(self.binary), "--version"]).stdout.strip()
        instance_metadata = azure_instance_metadata()
        if os.environ.get("AZURE_VM_SIZE"):
            instance_metadata["vm_size"] = os.environ["AZURE_VM_SIZE"]
        if os.environ.get("AZURE_REGION"):
            instance_metadata["azure_region"] = os.environ["AZURE_REGION"]
        sanitized_config = "\n".join(
            "  account-key: <redacted>" if line.lstrip().startswith("account-key:") else line
            for line in self.config.read_text(encoding="utf-8").splitlines()
        )
        environment = {
            "architecture": self.args.architecture,
            "account_type": self.args.account_type,
            "cache_mode": self.args.cache_mode,
            "runner": platform.node(),
            "kernel": platform.release(),
            "cpu_model": cpu_model,
            "cpu_count": os.cpu_count(),
            "memory_gib": round(memory_kib / 1024**2, 2),
            "network_interface": self.network_interface,
            "fio_version": fio_version,
            "blobfuse_version": blobfuse_version,
            "config_sha256": hashlib.sha256(sanitized_config.encode()).hexdigest(),
            **instance_metadata,
        }
        environment["compute_profile"] = compute_profile(environment)
        return environment

    def run(self) -> dict[str, Any]:
        self.validate()
        self.output_dir.mkdir(parents=True, exist_ok=True)
        self.raw_dir.mkdir(parents=True, exist_ok=True)
        environment = self.environment()
        if self.args.validate_only:
            return {"environment": environment, "validated": True}
        if self.args.prepare_only:
            try:
                self.ensure_fixtures()
            finally:
                self.unmount()
            return {"environment": environment, "prepared": True}

        trials = self.args.trials or int(self.suite["trials"])
        benchmarks = []
        try:
            self.ensure_fixtures()
            for workload in self.suite["workloads"]:
                log(f"Running {workload['name']} ({trials} trials)")
                samples = []
                for trial in range(1, trials + 1):
                    log(f"  trial {trial}/{trials}")
                    samples.append(self.run_trial(workload, trial))
                metrics = summarize_samples(samples)
                primary = workload["primary_metric"]
                if primary not in metrics:
                    raise RuntimeError(f"Primary metric {primary} missing for {workload['id']}")
                benchmarks.append(
                    {
                        "id": workload["id"],
                        "name": workload["name"],
                        "direction": workload["direction"],
                        "primary_metric": primary,
                        "higher_is_better": workload["higher_is_better"],
                        "parameters": workload["parameters"],
                        "metrics": metrics,
                        "samples": samples,
                    }
                )
        finally:
            self.unmount()
            self.cleanup_remote_run()

        return {
            "schema_version": 1,
            "generated_at": utc_now(),
            "run": {
                "id": self.args.run_id,
                "label": self.args.label,
                "suite": self.args.suite,
                "commit": self.args.commit,
                "ref": self.args.ref,
                "architecture": self.args.architecture,
                "account_type": self.args.account_type,
                "cache_mode": self.args.cache_mode,
                "compute_profile": environment["compute_profile"],
                "trials": trials,
            },
            "environment": environment,
            "benchmarks": benchmarks,
        }


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Run reproducible Blobfuse2 FIO benchmarks")
    parser.add_argument("--binary", required=True, help="Blobfuse2 binary to benchmark")
    parser.add_argument("--config", required=True, help="Generated Blobfuse2 mount configuration")
    parser.add_argument("--suite", choices=("public", "regression", "quick"), required=True)
    parser.add_argument("--mount-dir", required=True)
    parser.add_argument("--cache-dir", required=True)
    parser.add_argument("--output-dir", required=True)
    parser.add_argument("--run-id", required=True)
    parser.add_argument("--label", default="main")
    parser.add_argument("--commit", required=True)
    parser.add_argument("--ref", required=True)
    parser.add_argument("--architecture", required=True)
    parser.add_argument("--account-type", required=True)
    parser.add_argument("--cache-mode", choices=("block_cache", "file_cache"), required=True)
    parser.add_argument("--trials", type=int)
    parser.add_argument("--keep-data", action="store_true")
    parser.add_argument("--validate-only", action="store_true")
    parser.add_argument("--prepare-only", action="store_true")
    return parser.parse_args()


def main() -> int:
    args = parse_args()
    runner = BenchmarkRunner(args)
    try:
        result = runner.run()
        if args.validate_only or args.prepare_only:
            log("Benchmark configuration validated")
            return 0
        output_path = Path(args.output_dir) / "summary.json"
        temporary_path = output_path.with_suffix(".json.tmp")
        temporary_path.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
        temporary_path.replace(output_path)
        log(f"Benchmark summary written to {output_path}")
        return 0
    except Exception as error:
        Path(args.output_dir).mkdir(parents=True, exist_ok=True)
        failure = {
            "schema_version": 1,
            "generated_at": utc_now(),
            "run_id": args.run_id,
            "suite": args.suite,
            "label": args.label,
            "error": str(error),
        }
        (Path(args.output_dir) / "failure.json").write_text(
            json.dumps(failure, indent=2) + "\n", encoding="utf-8"
        )
        print(f"Benchmark failed: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
