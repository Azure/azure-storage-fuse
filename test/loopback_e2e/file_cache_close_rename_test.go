//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package loopback_e2e

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	blobfuseBinary = flag.String("blobfuse2", "../../blobfuse2", "Path to the blobfuse2 binary to mount")
	runDuration    = flag.Duration("duration", 30*time.Second, "How long to run the file workload")
	stallTimeout   = flag.Duration("stall-timeout", 20*time.Second, "Fail if no file operation completes for this long")
)

const (
	burstWorkers  = 2
	burstHandles  = 256
	openWorkers   = 32
	renameWorkers = 16
	stableData    = "stable"
)

const configTemplate = `logging:
  type: base
  level: log_warning
  file-path: %s
components:
  - libfuse
  - file_cache
  - loopbackfs
libfuse:
  direct-io: %t
  attribute-expiration-sec: 0
  entry-expiration-sec: 0
  negative-entry-expiration-sec: 0
file_cache:
  path: %s
  timeout-sec: 0
  cleanup-on-start: %t
loopbackfs:
  path: %s
`

// TestFileCacheCloseRenameDoesNotHang mounts blobfuse2 over loopbackfs with direct_io and a zero
// file-cache timeout, matching the AKS workload that deadlocked file_cache: bursts of closes on a
// shared file, concurrent opens, and small files that are written, fsynced, closed and renamed over
// reused names. Every close and rename queues local cache cleanup. The test fails if file operations
// stop making progress, and reports the hung daemon's file-cache goroutines.
func TestFileCacheCloseRenameDoesNotHang(t *testing.T) {
	m := mountLoopback(t, true)

	w := &workload{root: m.dir, stable: filepath.Join(m.dir, "stable"), stop: make(chan struct{})}
	if err := os.WriteFile(w.stable, []byte(stableData), 0644); err != nil {
		t.Fatalf("failed to create %s: %v", w.stable, err)
	}

	var wg sync.WaitGroup
	start := func(count int, run func(id int)) {
		for id := 0; id < count; id++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				run(id)
			}()
		}
	}
	start(burstWorkers, func(int) { w.releaseBursts() })
	start(openWorkers, func(int) { w.openAndRead() })
	start(renameWorkers, w.writeAndRename)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	if !w.monitor(done) {
		summary := m.dumpAndStop()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Log("workload goroutines are still blocked after blobfuse2 exited")
		}
		t.Fatalf("no file operation completed for %v after %d operations; blobfuse2 appears hung.\n%s",
			*stallTimeout, w.progress.Load(), summary)
	}

	for _, err := range w.errors() {
		t.Error(err)
	}
	t.Logf("completed %d file operations in %v", w.progress.Load(), *runDuration)
}

func TestFileCacheListsSubdirectory(t *testing.T) {
	m := mountLoopback(t, true)
	dir := filepath.Join("parent", "child")
	if err := os.MkdirAll(filepath.Join(m.storage, dir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.storage, dir, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Join(m.dir, dir))
	if err != nil {
		t.Fatalf("listing a subdirectory through file_cache: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "file" {
		t.Fatalf("subdirectory listing: got %v, want only file", entries)
	}
}

// TestFuseDeviceIsCloseOnExec checks that programs blobfuse2 starts, such as du, do not inherit the FUSE device. While
// a program holds it, the mount hangs after blobfuse2 exits instead of failing.
func TestFuseDeviceIsCloseOnExec(t *testing.T) {
	m := mountLoopback(t, true)
	// Wait for the mount to serve requests: blobfuse2 sets the flag when it handles the first one, INIT.
	if _, err := os.Stat(m.dir); err != nil {
		t.Fatal(err)
	}

	proc := fmt.Sprintf("/proc/%d", m.cmd.Process.Pid)
	fds, err := os.ReadDir(proc + "/fd")
	if err != nil {
		t.Fatal(err)
	}
	devices := 0
	for _, fd := range fds {
		if target, _ := os.Readlink(proc + "/fd/" + fd.Name()); target != "/dev/fuse" {
			continue
		}
		devices++
		var pos, flags uint64
		info := readOutput(proc + "/fdinfo/" + fd.Name())
		if _, err := fmt.Sscanf(info, "pos: %d\nflags: %o", &pos, &flags); err != nil {
			t.Fatalf("parsing flags of /dev/fuse descriptor %s: %v\n%s", fd.Name(), err, info)
		}
		if flags&syscall.O_CLOEXEC == 0 {
			t.Errorf("/dev/fuse descriptor %s of blobfuse2 is not close-on-exec", fd.Name())
		}
	}
	if devices == 0 {
		t.Fatal("blobfuse2 has no /dev/fuse descriptor")
	}
}

func TestReadOnlyMountRefreshesFileSize(t *testing.T) {
	m := mountLoopback(t, false, "--read-only")
	backendPath := filepath.Join(m.storage, "data")
	mountPath := filepath.Join(m.dir, "data")
	if err := os.WriteFile(backendPath, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	checkSize := func(want int64) {
		t.Helper()
		info, err := os.Stat(mountPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != want {
			t.Fatalf("stat through read-only mount: got %d bytes, want %d", info.Size(), want)
		}
	}
	checkSize(5)
	if err := os.Truncate(backendPath, 20); err != nil {
		t.Fatal(err)
	}
	checkSize(20)
}

func TestFileCacheStartupDiagnostics(t *testing.T) {
	t.Run("reuse", func(t *testing.T) {
		checkFileCacheStartupLogs(t, mountLoopbackWithCache(t, true, true, false), false)
	})
	t.Run("cleanup from CLI", func(t *testing.T) {
		checkFileCacheStartupLogs(t, mountLoopbackWithCache(t, true, true, false, "--cleanup-on-start=true"), true)
	})
	t.Run("cleanup from component config", func(t *testing.T) {
		checkFileCacheStartupLogs(t, mountLoopbackWithCache(t, true, true, true), true)
	})
}

func checkFileCacheStartupLogs(t *testing.T, m *loopbackMount, cleanup bool) {
	t.Helper()
	cache := filepath.Join(filepath.Dir(m.dir), "cache")
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()

	for {
		log := readOutput(m.log)
		if ready := strings.Index(log, "Notifying parent for successful mount"); ready >= 0 {
			decision := strings.Index(log, "FileCache::Start : create-empty")
			line, _, _ := strings.Cut(log[max(decision, 0):], "\n")
			if decision < 0 || decision >= ready || !strings.Contains(line, "tmp-path "+cache+",") ||
				!strings.Contains(line, fmt.Sprintf("cleanup-on-start %t,", cleanup)) {
				t.Fatalf("expected the cleanup decision before the mount notification:\n%s", log)
			}
			reuse := strings.Index(log, "reusing non-empty cache directory ["+cache+"]")
			state := reuse
			if cleanup {
				if reuse >= 0 {
					t.Fatalf("unexpected cache reuse after startup cleanup:\n%s", log)
				}
				state = strings.Index(log, "cache directory is empty ["+cache+"]")
			}
			if state <= decision || state >= ready {
				t.Fatalf("expected cache state after the cleanup decision and before mount notification:\n%s", log)
			}
			if cleanup {
				if _, err := os.Stat(filepath.Join(cache, "cached")); !os.IsNotExist(err) {
					t.Fatalf("expected startup cleanup to remove the cached file, got %v", err)
				}
			}
			return
		}
		select {
		case <-m.exited:
			t.Fatalf("blobfuse2 exited before logging mount notification:\n%s\n%s", readOutput(m.output), log)
		case <-deadline.C:
			t.Fatalf("timed out waiting for mount notification:\n%s", log)
		case <-ticker.C:
		}
	}
}

func TestUnmountSucceedsWhenFileCacheCleanupFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a user that cannot remove files from a read-only directory")
	}
	m := mountLoopback(t, false)
	cache := filepath.Join(filepath.Dir(m.dir), "cache")
	for _, name := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(cache, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.Open(cache)
	if err != nil {
		t.Fatal(err)
	}
	names, err := dir.Readdirnames(-1)
	closeErr := dir.Close()
	if err != nil || closeErr != nil || len(names) != 2 {
		t.Fatalf("expected two cache entries: %v (read: %v, close: %v)", names, err, closeErr)
	}
	// Block the first entry in directory order so the second proves cleanup continues.
	blocked, removable := filepath.Join(cache, names[0]), filepath.Join(cache, names[1])
	marker := filepath.Join(blocked, "cached")
	if err := os.WriteFile(marker, []byte(stableData), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(blocked, 0700); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, *blobfuseBinary, "unmount", m.dir).CombinedOutput(); err != nil {
		t.Fatalf("unmount failed: %v\n%s", err, out)
	}
	if m.mounted() {
		t.Fatal("unmount returned success but the mount is still present")
	}
	m.waitForExit(15 * time.Second)
	if code := m.cmd.ProcessState.ExitCode(); code <= 0 {
		t.Fatalf("expected the mount process to exit with a cleanup error, got %d:\n%s", code, readOutput(m.output))
	}
	log := readOutput(m.log)
	for _, want := range []string{"unable to stop pipeline", "clean file cache directory", cache, "permission denied"} {
		if !strings.Contains(log, want) {
			t.Fatalf("mount log does not contain %q:\n%s", want, log)
		}
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != stableData {
		t.Fatalf("expected the file that couldn't be removed to remain: %q, %v", data, err)
	}
	if _, err := os.Stat(removable); !os.IsNotExist(err) {
		t.Fatalf("expected cleanup to remove the other cache entry, got %v", err)
	}
}

func TestDaemonMountReportsNonEmptyFileCache(t *testing.T) {
	base := t.TempDir()
	m := &loopbackMount{dir: filepath.Join(base, "mnt"), storage: filepath.Join(base, "storage")}
	cache := filepath.Join(base, "cache")
	for _, dir := range []string{m.dir, m.storage, cache} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(cache, "cached")
	if err := os.WriteFile(marker, []byte(stableData), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "config.yaml")
	cfg := fmt.Sprintf(configTemplate, filepath.Join(base, "blobfuse2.log"), false, cache, false, m.storage)
	if err := os.WriteFile(configPath, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Cleanup(func() {
		if m.mounted() {
			if out, err := exec.Command(*blobfuseBinary, "unmount", m.dir, "--lazy").CombinedOutput(); err != nil {
				t.Errorf("could not unmount unexpected mount: %v\n%s", err, out)
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, *blobfuseBinary, "mount", m.dir,
		"--config-file="+configPath, "--default-working-dir="+work, "--foreground=false",
		"--cleanup-on-start=false", "--empty-dir-check=true", "--disable-version-check=true",
		"--wait-for-mount=15s").CombinedOutput()
	if _, ok := err.(*exec.ExitError); !ok || ctx.Err() != nil {
		t.Fatalf("expected the launcher to exit nonzero before the deadline: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "temp directory not empty: "+cache) {
		t.Fatalf("launcher did not report the non-empty cache path:\n%s", out)
	}
	if m.mounted() {
		t.Fatal("mount succeeded despite a non-empty cache")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != stableData {
		t.Fatalf("failed mount changed the cache: %q, %v", data, err)
	}

	t.Run("working directory overlaps cache", func(t *testing.T) {
		nested := filepath.Join(cache, "work")
		if err := os.Mkdir(nested, 0700); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(base, "work-alias")
		if err := os.Symlink(nested, alias); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ name, workDir string }{
			{"same directory", cache},
			{"nested directory", nested},
			{"symlink to nested directory", alias},
		} {
			if !t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				out, err := exec.CommandContext(ctx, *blobfuseBinary, "mount", m.dir,
					"--config-file="+configPath, "--default-working-dir="+tc.workDir, "--foreground=false",
					"--cleanup-on-start=true", "--disable-version-check=true", "--wait-for-mount=15s").CombinedOutput()
				if _, ok := err.(*exec.ExitError); !ok || ctx.Err() != nil ||
					!strings.Contains(string(out), "must be outside file cache") || m.mounted() {
					t.Fatalf("expected overlapping working directory to prevent mount: %v\n%s", err, out)
				}
				if data, err := os.ReadFile(marker); err != nil || string(data) != stableData {
					t.Fatalf("failed mount changed the cache: %q, %v", data, err)
				}
			}) {
				break
			}
		}
	})
}

func TestDaemonMountRejectsBusyFileCache(t *testing.T) {
	owner := mountLoopback(t, false)
	base := filepath.Dir(owner.dir)
	marker := filepath.Join(base, "cache", "cached")
	if err := os.WriteFile(marker, []byte(stableData), 0600); err != nil {
		t.Fatal(err)
	}

	second := &loopbackMount{dir: filepath.Join(t.TempDir(), "mnt"), fusermount: owner.fusermount}
	if err := os.Mkdir(second.dir, 0755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	pidPath := filepath.Join(work, strings.ReplaceAll(second.dir, "/", "_")+".pid")
	t.Cleanup(func() {
		if !second.mounted() {
			return
		}
		if err := exec.Command(second.fusermount, "-u", second.dir).Run(); err != nil {
			second.detach()
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat(pidPath); os.IsNotExist(err) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("daemon did not release its PID file after unmounting %s", second.dir)
	})
	mount := func() ([]byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "sh", "-c", `umask 077; exec "$@"`, "sh", *blobfuseBinary, "mount", second.dir,
			"--config-file="+filepath.Join(base, "config.yaml"), "--default-working-dir="+work,
			"--cleanup-on-start=true", "--disable-version-check=true", "--wait-for-mount=15s").CombinedOutput()
	}

	out, err := mount()
	if err == nil || !strings.Contains(string(out), "is already in use") || second.mounted() {
		t.Fatalf("expected cache ownership failure without a mount: %v\n%s", err, out)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != stableData {
		t.Fatalf("contending mount changed the live cache: %q, %v", data, err)
	}

	owner.unmount()
	pidFile, err := os.OpenFile(pidPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer pidFile.Close()
	if err := syscall.Flock(int(pidFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	pidInfo, err := pidFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	out, err = mount()
	if err == nil || !strings.Contains(string(out), "PID file is locked") || second.mounted() {
		t.Fatalf("expected PID ownership failure without a mount: %v\n%s", err, out)
	}
	if info, err := os.Stat(pidPath); err != nil || !os.SameFile(pidInfo, info) {
		t.Fatalf("contending mount replaced the locked PID file: %v", err)
	}
	if err := syscall.Flock(int(pidFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(base, "cache")
	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	out, err = mount()
	if err != nil || !second.mounted() {
		t.Fatalf("replacement should mount once both locks are available: %v\n%s", err, out)
	}
	cache, err := os.Open(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	info, err := cache.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("cache directory created with mode %04o under umask 077; want 0700", got)
	}
	if err := syscall.Flock(int(cache.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
		t.Fatalf("daemon should still own its cache after the launcher exits; flock returned %v", err)
	}
}

type workload struct {
	root     string
	stable   string
	stop     chan struct{}
	stopOnce sync.Once
	aborted  atomic.Bool
	progress atomic.Int64

	mu   sync.Mutex
	errs []error
}

func (w *workload) stopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

func (w *workload) halt() {
	w.stopOnce.Do(func() { close(w.stop) })
}

func (w *workload) fail(format string, args ...any) {
	// Errors are expected while a hung mount is torn down.
	if w.aborted.Load() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.errs) < 20 {
		w.errs = append(w.errs, fmt.Errorf(format, args...))
	}
}

func (w *workload) errors() []error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]error(nil), w.errs...)
}

// monitor stops the workload after the configured duration. It returns false if no file operation
// completes within the stall timeout.
func (w *workload) monitor(done <-chan struct{}) bool {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	end := time.After(*runDuration)
	last, lastChange := w.progress.Load(), time.Now()

	for {
		select {
		case <-done:
			return true
		case <-end:
			w.halt()
			end = nil
		case now := <-ticker.C:
			if p := w.progress.Load(); p != last {
				last, lastChange = p, now
			} else if now.Sub(lastChange) > *stallTimeout {
				w.aborted.Store(true)
				w.halt()
				return false
			}
		}
	}
}

// releaseBursts opens many handles to one file and closes them together, so many releases contend
// for the same file lock while queuing cache cleanup.
func (w *workload) releaseBursts() {
	for !w.stopped() {
		files := make([]*os.File, 0, burstHandles)
		var openErr error
		for len(files) < burstHandles && !w.stopped() {
			f, err := os.Open(w.stable)
			if err != nil {
				openErr = err
				break
			}
			files = append(files, f)
		}

		var closeErrs atomic.Int32
		var wg sync.WaitGroup
		for _, f := range files {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := f.Close(); err != nil {
					closeErrs.Add(1)
				}
			}()
		}
		wg.Wait()

		if openErr != nil || closeErrs.Load() != 0 {
			w.fail("burst on %s: open error %v, %d close errors", w.stable, openErr, closeErrs.Load())
			return
		}
		w.progress.Add(1)
	}
}

// openAndRead repeatedly opens and reads the shared file.
func (w *workload) openAndRead() {
	buf := make([]byte, len(stableData))
	for !w.stopped() {
		f, err := os.Open(w.stable)
		if err != nil {
			w.fail("open %s: %v", w.stable, err)
			return
		}
		n, readErr := io.ReadFull(f, buf)
		closeErr := f.Close()
		if readErr != nil || closeErr != nil || string(buf[:n]) != stableData {
			w.fail("read %s: got %q, read error %v, close error %v", w.stable, buf[:n], readErr, closeErr)
			return
		}
		w.progress.Add(1)
	}
}

// writeAndRename follows the incident's synchronization pattern: write a small temporary file,
// fsync and close it, rename it over the final name, then read the result back.
func (w *workload) writeAndRename(id int) {
	tmp := filepath.Join(w.root, fmt.Sprintf("file_%d_temp", id))
	final := filepath.Join(w.root, fmt.Sprintf("file_%d", id))
	for round := 0; !w.stopped(); round++ {
		data := []byte(fmt.Sprintf("worker %d round %d", id, round))
		if err := writeSynced(tmp, data); err != nil {
			w.fail("write %s: %v", tmp, err)
			return
		}
		if err := os.Rename(tmp, final); err != nil {
			w.fail("rename %s: %v", tmp, err)
			return
		}
		got, err := os.ReadFile(final)
		if err != nil || !bytes.Equal(got, data) {
			w.fail("read %s: got %q, want %q: %v", final, got, data, err)
			return
		}
		w.progress.Add(1)
	}
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

type loopbackMount struct {
	dir        string
	storage    string
	output     string
	log        string
	fusermount string
	cmd        *exec.Cmd
	exited     chan struct{}
}

// mountLoopback runs blobfuse2 in the foreground over a temporary loopbackfs directory.
func mountLoopback(t *testing.T, directIO bool, mountArgs ...string) *loopbackMount {
	t.Helper()
	return mountLoopbackWithCache(t, directIO, false, false, mountArgs...)
}

func mountLoopbackWithCache(t *testing.T, directIO, prepopulateCache, cleanupOnStart bool, mountArgs ...string) *loopbackMount {
	t.Helper()
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skipf("FUSE is not available: %v", err)
	}
	fusermount, err := exec.LookPath("fusermount3")
	if err != nil {
		if fusermount, err = exec.LookPath("fusermount"); err != nil {
			t.Skip("fusermount is not installed")
		}
	}
	bin, err := filepath.Abs(*blobfuseBinary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("blobfuse2 binary not found at %s; run ./build.sh or pass -args -blobfuse2=<path>", bin)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &loopbackMount{
		dir:        filepath.Join(base, "mnt"),
		storage:    filepath.Join(base, "storage"),
		output:     filepath.Join(base, "blobfuse2.out"),
		log:        filepath.Join(base, "blobfuse2.log"),
		fusermount: fusermount,
		exited:     make(chan struct{}),
	}
	cache := filepath.Join(base, "cache")
	for _, dir := range []string{m.dir, cache, m.storage} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(base, "config.yaml")
	config := fmt.Sprintf(configTemplate, m.log, directIO, cache, cleanupOnStart, m.storage)
	if err := os.WriteFile(configPath, []byte(config), 0644); err != nil {
		t.Fatal(err)
	}

	args := []string{"mount", m.dir, "--config-file=" + configPath, "--foreground=true", "--disable-version-check=true"}
	if prepopulateCache {
		if err := os.WriteFile(filepath.Join(cache, "cached"), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--empty-dir-check=false", "--log-level=LOG_INFO")
	}

	out, err := os.Create(m.output)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, mountArgs...)
	m.cmd = exec.Command(bin, args...)
	m.cmd.Stdout, m.cmd.Stderr = out, out
	m.cmd.Env = append(os.Environ(), "GOTRACEBACK=all")
	if err := m.cmd.Start(); err != nil {
		_ = out.Close()
		t.Fatalf("failed to start blobfuse2: %v", err)
	}
	go func() {
		_ = m.cmd.Wait()
		_ = out.Close()
		close(m.exited)
	}()
	t.Cleanup(func() {
		m.unmount()
		if t.Failed() {
			t.Logf("blobfuse2 errors:\n%s", errorLines(m.log, 20))
		}
	})

	deadline := time.Now().Add(30 * time.Second)
	for !m.mounted() {
		select {
		case <-m.exited:
			t.Fatalf("blobfuse2 exited before mounting:\n%s", readOutput(m.output))
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for blobfuse2 to mount %s:\n%s", m.dir, readOutput(m.output))
		}
	}
	return m
}

// mounted reads the mount table instead of touching the mount point, which could block on a hung mount.
func (m *loopbackMount) mounted() bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[4] == m.dir {
			return true
		}
	}
	return false
}

func (m *loopbackMount) unmount() {
	if m.mounted() && exec.Command(m.fusermount, "-u", m.dir).Run() != nil {
		m.detach()
	}
	m.waitForExit(15 * time.Second)
}

// detach lazily unmounts so that a busy or hung mount is still removed.
func (m *loopbackMount) detach() {
	if m.mounted() {
		_ = exec.Command(m.fusermount, "-u", "-z", m.dir).Run()
	}
}

func (m *loopbackMount) waitForExit(timeout time.Duration) {
	select {
	case <-m.exited:
	case <-time.After(timeout):
		_ = m.cmd.Process.Kill()
		<-m.exited
	}
}

// dumpAndStop makes the hung daemon print its goroutines and exit. Its exit aborts the FUSE
// connection, which releases workload goroutines blocked in file system calls.
func (m *loopbackMount) dumpAndStop() string {
	_ = m.cmd.Process.Signal(syscall.SIGQUIT)
	m.waitForExit(30 * time.Second)
	m.detach()
	return summarizeDump(m.output)
}

// summarizeDump reports file-cache goroutines from a SIGQUIT dump. The original deadlock shows
// close and rename goroutines blocked queuing cache cleanup while the cleanup worker waits for a file lock.
func summarizeDump(path string) string {
	var queued, waiting int
	var blocks []string
	for _, block := range strings.Split(readOutput(path), "\n\n") {
		if !strings.Contains(block, "component/file_cache.") {
			continue
		}
		if strings.Contains(block, "[chan send") && strings.Contains(block, "lruPolicy).CachePurge") {
			queued++
		}
		if strings.Contains(block, "[sync.Mutex.Lock") && strings.Contains(block, "lruPolicy).deleteItem") {
			waiting++
		}
		if len(blocks) < 8 {
			blocks = append(blocks, block)
		}
	}
	return fmt.Sprintf("File operations blocked queuing cache cleanup: %d\nCleanup worker waiting for a file lock: %d\n\n%s",
		queued, waiting, strings.Join(blocks, "\n\n"))
}

func readOutput(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("failed to read %s: %v", path, err)
	}
	return string(data)
}

// errorLines returns the first file-cache errors from the blobfuse2 log.
func errorLines(path string, limit int) string {
	var lines []string
	for _, line := range strings.Split(readOutput(path), "\n") {
		if strings.Contains(line, "LOG_ERR") && (strings.Contains(line, "FileCache::") || strings.Contains(line, "lruPolicy::")) &&
			len(lines) < limit {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
