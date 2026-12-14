//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package loopback_e2e

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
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
		waits := m.kernelWaits()
		summary := m.dumpAndStop()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Log("workload goroutines are still blocked after blobfuse2 exited and its FUSE connection was aborted")
		}
		t.Logf("blobfuse2 output:\n%s", readOutput(m.output))
		t.Fatalf("no file operation completed for %v after %d operations; blobfuse2 appears hung.\n%s\n%s",
			*stallTimeout, w.progress.Load(), waits, summary)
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

// TestFuseDeviceIsCloseOnExec checks that programs blobfuse2 starts, such as du to measure the cache, do not inherit
// the FUSE device. The kernel aborts a mount's requests only when the last descriptor of its device is closed, so a
// program holding it would make applications hang after blobfuse2 exits instead of failing with ENOTCONN.
func TestFuseDeviceIsCloseOnExec(t *testing.T) {
	m := mountLoopback(t, true)
	// The mount serves requests once blobfuse2 has handled the kernel's first request, INIT.
	if _, err := os.Stat(m.dir); err != nil {
		t.Fatal(err)
	}

	pid := m.cmd.Process.Pid
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		t.Fatal(err)
	}
	var devices int
	for _, fd := range fds {
		if target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name())); err != nil || target != "/dev/fuse" {
			continue
		}
		devices++
		flags, err := fdFlags(pid, fd.Name())
		if err != nil {
			t.Fatal(err)
		}
		if flags&syscall.O_CLOEXEC == 0 {
			t.Errorf("descriptor %s of /dev/fuse in blobfuse2 is not close-on-exec (flags %#o)", fd.Name(), flags)
		}
	}
	if devices == 0 {
		t.Fatalf("blobfuse2 (pid %d) has no descriptor of /dev/fuse", pid)
	}
}

// fdFlags returns the open flags of a descriptor of a process, as /proc/<pid>/fdinfo reports them.
func fdFlags(pid int, fd string) (uint64, error) {
	path := fmt.Sprintf("/proc/%d/fdinfo/%s", pid, fd)
	for _, line := range strings.Split(readOutput(path), "\n") {
		if value, found := strings.CutPrefix(line, "flags:"); found {
			return strconv.ParseUint(strings.TrimSpace(value), 8, 64)
		}
	}
	return 0, fmt.Errorf("no flags in %s", path)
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
			decision := strings.Index(log, fmt.Sprintf("cleanup-on-start enabled: %t for file_cache [%s]", cleanup, cache))
			if decision < 0 || decision >= ready {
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
	device     string // major:minor of the mount, which names its FUSE connection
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
	for {
		if device, found := m.mountDevice(); found {
			m.device = device
			break
		}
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

// mountDevice returns the device number (major:minor) of the mount point from the mount table. It reads the mount
// table instead of touching the mount point, which could block on a hung mount.
func (m *loopbackMount) mountDevice() (string, bool) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[4] == m.dir {
			return fields[2], true
		}
	}
	return "", false
}

func (m *loopbackMount) mounted() bool {
	_, found := m.mountDevice()
	return found
}

// connection returns the fusectl directory of the mount's FUSE connection, named after the minor device number.
func (m *loopbackMount) connection() string {
	major, minor, _ := strings.Cut(m.device, ":")
	if major != "0" || minor == "" {
		return ""
	}
	return filepath.Join("/sys/fs/fuse/connections", minor)
}

// abort aborts the mount's FUSE connection, which fails its waiting and future requests with an error. The exit of
// blobfuse2 does that only once no process holds the FUSE device anymore. The connection is aborted only while the
// mount is still in the mount table, as its number can be reused once the mount is gone.
func (m *loopbackMount) abort() {
	if device, found := m.mountDevice(); !found || device != m.device || m.connection() == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(m.connection(), "abort"), []byte("1"), 0)
}

// unmount ends the mount after a test. A mount that cannot be unmounted, for example because blobfuse2 hangs, is
// aborted and detached, so that the test does not hang.
func (m *loopbackMount) unmount() {
	if m.mounted() && m.runFusermount("-u") != nil {
		m.abort()
		m.detach()
	}
	m.waitForExit(15 * time.Second)
}

// detach lazily unmounts so that a busy or hung mount is still removed.
func (m *loopbackMount) detach() {
	if m.mounted() {
		_ = m.runFusermount("-u", "-z")
	}
}

// runFusermount runs fusermount with args on the mount point, and stops waiting for it after a minute so that a
// hung fusermount cannot hang the test.
func (m *loopbackMount) runFusermount(args ...string) error {
	cmd := exec.Command(m.fusermount, append(args, m.dir)...)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		_ = cmd.Process.Kill()
		return fmt.Errorf("%s %s %s did not exit within a minute", m.fusermount, strings.Join(args, " "), m.dir)
	}
}

// waitForExit waits for blobfuse2 to exit and kills it after the timeout. It stops waiting after another timeout,
// because a process cannot exit while one of its threads waits for a FUSE request that is never answered.
func (m *loopbackMount) waitForExit(timeout time.Duration) {
	select {
	case <-m.exited:
		return
	case <-time.After(timeout):
	}
	_ = m.cmd.Process.Kill()
	select {
	case <-m.exited:
	case <-time.After(timeout):
	}
}

// dumpAndStop makes the hung daemon print its goroutines and exit, then aborts its FUSE connection, which releases
// the workload goroutines blocked in file system calls. The exit alone does not release them while a process that
// blobfuse2 started still holds the FUSE device. Abort before running fusermount: a new process closes the test's
// open files on the mount when it starts the program, and closing a file of a hung mount waits for the daemon.
func (m *loopbackMount) dumpAndStop() string {
	_ = m.cmd.Process.Signal(syscall.SIGQUIT)
	m.waitForExit(30 * time.Second)
	m.abort()
	m.detach()
	return summarizeDump(m.output)
}

// kernelWaits reports the requests waiting on the mount's FUSE connection, and where the threads of the test,
// blobfuse2 and the processes blobfuse2 started wait in the kernel. File system calls waiting for blobfuse2 to
// answer wait in request_wait_answer; other waits point at something outside blobfuse2.
func (m *loopbackMount) kernelWaits() string {
	var b strings.Builder
	if connection := m.connection(); connection != "" {
		if waiting, err := os.ReadFile(filepath.Join(connection, "waiting")); err == nil {
			fmt.Fprintf(&b, "Requests waiting on the FUSE connection: %s", waiting)
		}
	}
	fmt.Fprintf(&b, "Test threads: %s\n", threadWaits(os.Getpid()))
	pid := m.cmd.Process.Pid
	fmt.Fprintf(&b, "blobfuse2 threads: %s\n", threadWaits(pid))
	for _, child := range childProcesses(pid) {
		fmt.Fprintf(&b, "blobfuse2 child %d %s threads: %s\n", child, strings.TrimSpace(readOutput(fmt.Sprintf("/proc/%d/comm", child))),
			threadWaits(child))
	}
	return b.String()
}

// threadWaits counts the threads of a process by the kernel function that they wait in.
func threadWaits(pid int) string {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return err.Error()
	}
	counts := map[string]int{}
	for _, task := range tasks {
		wchan, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/wchan", pid, task.Name()))
		if err != nil || len(wchan) == 0 || string(wchan) == "0" {
			wchan = []byte("running")
		}
		counts[string(wchan)]++
	}
	waits := make([]string, 0, len(counts))
	for wchan, count := range counts {
		waits = append(waits, fmt.Sprintf("%s: %d", wchan, count))
	}
	sort.Strings(waits)
	return strings.Join(waits, ", ")
}

// childProcesses returns the processes whose parent is pid.
func childProcesses(pid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var children []int
	for _, entry := range entries {
		child, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		// The parent PID is the second field after the command name, which can contain spaces and parentheses.
		stat := readOutput(fmt.Sprintf("/proc/%d/stat", child))
		if end := strings.LastIndexByte(stat, ')'); end >= 0 {
			if fields := strings.Fields(stat[end+1:]); len(fields) > 1 && fields[1] == strconv.Itoa(pid) {
				children = append(children, child)
			}
		}
	}
	return children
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
