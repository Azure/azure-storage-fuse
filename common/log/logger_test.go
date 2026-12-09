// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package log

import (
	"compress/gzip"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type LoggerTestSuite struct {
	suite.Suite
	log_rotate_test_count int
}

func fastTestDebug(lts *LoggerTestSuite) {
	for i := 0; i < lts.log_rotate_test_count; i++ {
		Debug("hello %d", i)
	}
}

func fastTestCrit(lts *LoggerTestSuite) {
	for i := 0; i < lts.log_rotate_test_count; i++ {
		Crit("hello %d", i)
	}
}

func simpleTest(lts *LoggerTestSuite) {
	Crit("Running Simple Test")
	for l := range 3 {
		switch l {
		case 0:
			SetLogLevel(common.ELogLevel.LOG_DEBUG())
		case 1:
			SetLogLevel(common.ELogLevel.LOG_INFO())
		case 2:
			SetLogLevel(common.ELogLevel.LOG_WARNING())
		default:
			SetLogLevel(common.ELogLevel.LOG_ERR())
		}

		Debug("hello %d", l)
		Trace("hello %d", l)
		Info("hello %d", l)
		Warn("hello %d", l)
		Err("hello %d", l)
		Crit("hello %d", l)
	}
}

func (lts *LoggerTestSuite) SetupTest() {
	lts.log_rotate_test_count = (10 * 1000 * 10)
}

func (lts *LoggerTestSuite) TestBaseLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{
		FilePath:    "./logfile.txt",
		MaxFileSize: 10,
		FileCount:   10,
		Level:       common.ELogLevel.LOG_DEBUG(),
	}
	err := SetDefaultLogger("base", cfg)
	assert.NoError(err, "Failed to set base logger")

	simpleTest(lts)

	SetLogLevel(common.ELogLevel.LOG_DEBUG())
	fastTestDebug(lts)

	SetLogLevel(common.ELogLevel.LOG_CRIT())
	fastTestCrit(lts)

	err = Destroy()
	assert.NoError(err, "Failed to release base logger")
}

func (lts *LoggerTestSuite) TestSilentLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{}

	err := SetDefaultLogger("silent", cfg)
	assert.NoError(err, "Failed to set silent logger")

	simpleTest(lts)
}

func (lts *LoggerTestSuite) TestSysLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{
		Level: common.ELogLevel.LOG_DEBUG(),
	}

	err := SetDefaultLogger("syslog", cfg)
	assert.NoError(err, "Failed to set silent logger")

	simpleTest(lts)
}

func (lts *LoggerTestSuite) TestNegative() {
	assert := assert.New(lts.T())
	cfg := common.LogConfig{
		Level: common.ELogLevel.LOG_DEBUG(),
	}

	err := SetDefaultLogger("negative", cfg)
	assert.Error(err, "Negative : did not get logger object")
}

// resetCrashOutputState clears process-global state used by the crash-output / rotation-hook
// machinery so each test starts from a known baseline. logObj is swapped for a fresh silent logger
// because earlier tests may have called Destroy() on a base logger, which closes its channel and
// would cause subsequent Warn/Info calls (e.g. from setCrashOutput) to panic.
//
// The previously-installed SIGHUP listener goroutine (if any) is stopped: signal.Stop unregisters
// the channel from the runtime signal dispatch, and closing the channel lets the "for range"
// goroutine drain the buffer and exit. Without this, tests that call SetupCrashOutput repeatedly
// would leak goroutines still registered for SIGHUP, and future SIGHUPs would fan out to all of
// them, making later tests flaky.
func resetCrashOutputState() {
	rotateHooksMu.Lock()
	rotateHooks = nil
	rotateHooksMu.Unlock()

	if sighupInstalled.Load() && sighupCh != nil {
		signal.Stop(sighupCh)
		close(sighupCh)
		sighupCh = nil
	}
	sighupOnce = sync.Once{}
	sighupInstalled.Store(false)
	sighupHandled.Store(0)
	setupCrashOutputOnce = sync.Once{}

	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
	logObj = &SilentLogger{}
}

func hookCount() int {
	rotateHooksMu.Lock()
	defer rotateHooksMu.Unlock()
	return len(rotateHooks)
}

func (lts *LoggerTestSuite) TestRegisterLogRotateHook() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	// nil hook must be a no-op.
	registerLogRotateHook(nil)
	assert.Equal(0, hookCount())

	var order []int
	registerLogRotateHook(func() { order = append(order, 1) })
	registerLogRotateHook(func() { order = append(order, 2) })
	registerLogRotateHook(func() { order = append(order, 3) })
	assert.Equal(3, hookCount())

	invokeRotateHooks()
	assert.Equal([]int{1, 2, 3}, order, "hooks must fire in registration order")

	// Re-invocation must re-run all hooks (they are not one-shot).
	invokeRotateHooks()
	assert.Equal([]int{1, 2, 3, 1, 2, 3}, order)
}

// TestInvokeRotateHooksIsolatesPanics validates that a panicking hook does not prevent later
// hooks from running and does not propagate out of invokeRotateHooks. This matters because
// invokeRotateHooks runs inline on BaseLogger's log-rotation path; a bare panic there would
// take down the log-dumper goroutine and effectively break logging.
func (lts *LoggerTestSuite) TestInvokeRotateHooksIsolatesPanics() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	var ran []int
	registerLogRotateHook(func() { ran = append(ran, 1) })
	registerLogRotateHook(func() { panic("hook 2 exploded") })
	registerLogRotateHook(func() { ran = append(ran, 3) })

	assert.NotPanics(invokeRotateHooks, "invokeRotateHooks must swallow per-hook panics")
	assert.Equal([]int{1, 3}, ran, "hooks after a panicking hook must still run")
}

func (lts *LoggerTestSuite) TestBaseLoggerRotateInvokesHook() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	tmpDir := lts.T().TempDir()
	cfg := common.LogConfig{
		FilePath:    filepath.Join(tmpDir, "rotate.log"),
		MaxFileSize: 1,
		FileCount:   3,
		Level:       common.ELogLevel.LOG_DEBUG(),
	}
	err := SetDefaultLogger("base", cfg)
	assert.NoError(err)
	defer func() { _ = Destroy() }()

	var fired int32
	registerLogRotateHook(func() { atomic.AddInt32(&fired, 1) })

	assert.NoError(LogRotate())
	assert.Equal(int32(1), atomic.LoadInt32(&fired))

	assert.NoError(LogRotate())
	assert.Equal(int32(2), atomic.LoadInt32(&fired))
}

func (lts *LoggerTestSuite) TestSetCrashOutput() {
	assert := assert.New(lts.T())

	// "base" with a real, writable file -- success path; runtime crash output is updated.
	resetCrashOutputState()
	tmp, err := os.CreateTemp("", "blobfuse2-crash-base-*.log")
	assert.NoError(err)
	defer os.Remove(tmp.Name())
	assert.NoError(tmp.Close())
	assert.NotPanics(func() { setCrashOutput("base", tmp.Name()) })

	// "base" with empty path or "stdout" -- early no-op, no panic.
	assert.NotPanics(func() { setCrashOutput("base", "") })
	assert.NotPanics(func() { setCrashOutput("base", "stdout") })

	// "silent" and unknown logger types -- early no-op, no panic.
	assert.NotPanics(func() { setCrashOutput("silent", "ignored") })
	assert.NotPanics(func() { setCrashOutput("not-a-real-type", "ignored") })

	// "base" pointing at a non-existent path -- must Warn and return (no panic, no crash).
	// O_CREATE is intentionally not used, so missing files are tolerated.
	assert.NotPanics(func() {
		setCrashOutput("base", filepath.Join(lts.T().TempDir(), "does-not-exist.log"))
	})

	// "syslog"/""/"default" branches all target common.SyslogFilePath. In a test environment that
	// file is usually not writable; the call must still not panic and must not return an error.
	assert.NotPanics(func() { setCrashOutput("", "") })
	assert.NotPanics(func() { setCrashOutput("default", "") })
	assert.NotPanics(func() { setCrashOutput("syslog", "") })
}

func (lts *LoggerTestSuite) TestCrashOutputTarget() {
	assert := assert.New(lts.T())

	// "base" with a real path returns that path.
	assert.Equal("/tmp/blobfuse2.log", crashOutputTarget("base", "/tmp/blobfuse2.log"))

	// "base" with empty / stdout returns "" (no file to mirror to).
	assert.Empty(crashOutputTarget("base", ""))
	assert.Empty(crashOutputTarget("base", "stdout"))

	// syslog family always routes to common.SyslogFilePath regardless of logFilePath.
	assert.Equal(common.SyslogFilePath, crashOutputTarget("", ""))
	assert.Equal(common.SyslogFilePath, crashOutputTarget("default", ""))
	assert.Equal(common.SyslogFilePath, crashOutputTarget("syslog", ""))
	assert.Equal(common.SyslogFilePath, crashOutputTarget("syslog", "/ignored"))

	// silent and unknown types -- no target.
	assert.Empty(crashOutputTarget("silent", "ignored"))
	assert.Empty(crashOutputTarget("not-a-real-type", "ignored"))
}

// TestSetCrashOutputPanicSafeAfterDestroy validates the defer/recover guard in setCrashOutput:
// the SIGHUP handler goroutine outlives Destroy(), which closes BaseLogger's channel. Any Warn()
// from setCrashOutput after Destroy would panic on send-to-closed-channel; the recover swallows
// it so a SIGHUP during teardown cannot crash the process.
func (lts *LoggerTestSuite) TestSetCrashOutputPanicSafeAfterDestroy() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	// Install a base logger and immediately destroy it -- the channel is now closed.
	cfg := common.LogConfig{
		FilePath:    filepath.Join(lts.T().TempDir(), "destroyed.log"),
		MaxFileSize: 10,
		FileCount:   3,
		Level:       common.ELogLevel.LOG_DEBUG(),
	}
	assert.NoError(SetDefaultLogger("base", cfg))
	assert.NoError(Destroy())

	// setCrashOutput's error path calls Warn() -- which would attempt to send on the closed
	// channel. Point it at a non-existent file so the error path is exercised. The deferred
	// recover inside setCrashOutput must absorb the panic.
	assert.NotPanics(func() {
		setCrashOutput("base", filepath.Join(lts.T().TempDir(), "does-not-exist.log"))
	})

	// Restore a healthy logger so subsequent tests are not affected.
	logObj = &SilentLogger{}
}

// TestSetupCrashOutputSkipsUnsupportedConfigs validates that SetupCrashOutput does not register
// a rotate hook and does not install the SIGHUP handler for logger configurations that have no
// meaningful file target to mirror crash dumps to.
func (lts *LoggerTestSuite) TestSetupCrashOutputSkipsUnsupportedConfigs() {
	assert := assert.New(lts.T())

	cases := []struct {
		loggerType, logFilePath string
	}{
		{"silent", "ignored"},
		{"base", ""},
		{"base", "stdout"},
		{"unknown-logger", "/tmp/x"},
	}
	for _, c := range cases {
		resetCrashOutputState()
		before := hookCount()
		SetupCrashOutput(c.loggerType, c.logFilePath)
		assert.Equalf(before, hookCount(),
			"SetupCrashOutput must not register a rotate hook for (%q, %q)", c.loggerType, c.logFilePath)
		assert.Falsef(sighupInstalled.Load(),
			"SetupCrashOutput must not install SIGHUP handler for (%q, %q)", c.loggerType, c.logFilePath)
	}
}

// TestSetupCrashOutputBaseSkipsSighupHandler validates that "base" mode registers the in-process
// rotate hook but does not install the SIGHUP handler: BaseLogger owns its file and rotates in
// process, so hijacking SIGHUP would be inappropriate.
func (lts *LoggerTestSuite) TestSetupCrashOutputBaseSkipsSighupHandler() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	tmp, err := os.CreateTemp("", "blobfuse2-crash-base-nosighup-*.log")
	assert.NoError(err)
	defer os.Remove(tmp.Name())
	assert.NoError(tmp.Close())

	before := hookCount()
	SetupCrashOutput("base", tmp.Name())
	assert.Equal(before+1, hookCount(), "base mode must register exactly one rotate hook")
	assert.False(sighupInstalled.Load(), "base mode must not install SIGHUP handler")

	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
}

func (lts *LoggerTestSuite) TestSetupCrashOutputRegistersHookAndHandler() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	tmp, err := os.CreateTemp("", "blobfuse2-crash-setup-*.log")
	assert.NoError(err)
	defer os.Remove(tmp.Name())
	assert.NoError(tmp.Close())

	// Pre-arm a sentinel SIGHUP listener so the test can confirm signal delivery without risk of
	// the default SIGHUP action (process termination) firing if installation somehow failed.
	sentinel := make(chan os.Signal, 1)
	signal.Notify(sentinel, syscall.SIGHUP)
	defer signal.Stop(sentinel)

	before := hookCount()
	// Use "syslog" so SetupCrashOutput actually installs the SIGHUP handler (base mode skips it).
	SetupCrashOutput("syslog", tmp.Name())
	assert.Equal(before+1, hookCount(), "SetupCrashOutput must register exactly one rotate hook")
	assert.True(sighupInstalled.Load(), "syslog mode must install SIGHUP handler")

	// Invoking rotate hooks must not panic (the registered closure re-runs setCrashOutput).
	assert.NotPanics(invokeRotateHooks)

	// Idempotence: a second call must not register another rotate hook and must not panic. The
	// outer sync.Once in SetupCrashOutput ensures repeated invocations are cheap no-ops.
	hooksAfterFirst := hookCount()
	assert.NotPanics(func() { SetupCrashOutput("syslog", tmp.Name()) })
	assert.Equal(hooksAfterFirst, hookCount(), "second SetupCrashOutput must not register another rotate hook")

	// Signal delivery sanity check: SIGHUP reaches the process (proving signal.Notify was wired).
	handledBefore := sighupHandled.Load()
	assert.NoError(syscall.Kill(syscall.Getpid(), syscall.SIGHUP))
	select {
	case <-sentinel:
		// delivered to the sentinel; our listener may or may not have run yet
	case <-time.After(2 * time.Second):
		lts.T().Fatal("SIGHUP was not delivered to the process within 2s")
	}

	// Also verify that the installed crash-output handler goroutine actually ran, not just that
	// the signal reached the process. Poll the counter since the handler runs asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for sighupHandled.Load() == handledBefore {
		if time.Now().After(deadline) {
			lts.T().Fatalf("crash-output SIGHUP handler did not execute within 2s (before=%d, after=%d)",
				handledBefore, sighupHandled.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.Greater(sighupHandled.Load(), handledBefore, "SIGHUP handler goroutine must run at least once")

	// Clean up runtime crash output so it doesn't leak to other tests.
	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
}

func TestLoggerTestSuite(t *testing.T) {
	suite.Run(t, new(LoggerTestSuite))
}

func newCompressionTestLogger(t *testing.T, compress bool) (*BaseLogger, string) {
	t.Helper()

	logFile := filepath.Join(t.TempDir(), "blobfuse2.log")
	logger, err := newBaseLogger(LogFileConfig{
		LogFile:      logFile,
		LogSize:      1024 * 1024,
		LogFileCount: 3,
		LogLevel:     common.ELogLevel.LOG_DEBUG(),
		LogCompress:  compress,
	})
	if err != nil {
		t.Fatalf("newBaseLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := logger.Destroy(); err != nil {
			t.Errorf("Destroy: %v", err)
		}
	})

	return logger, logFile
}

func readCompressedLog(t *testing.T, path string) string {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open compressed log: %v", err)
	}
	defer file.Close()

	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("create gzip reader: %v", err)
	}
	defer reader.Close()

	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read compressed log: %v", err)
	}
	return string(content)
}

func TestBaseLoggerCompressesRotatedFile(t *testing.T) {
	logger, logFile := newCompressionTestLogger(t, true)
	logger.logger.Println("compressed-entry")

	if err := logger.LogRotate(); err != nil {
		t.Fatalf("LogRotate: %v", err)
	}
	logger.compressWg.Wait()

	if content := readCompressedLog(t, logFile+".1.gz"); !strings.Contains(content, "compressed-entry") {
		t.Fatalf("compressed log does not contain entry: %q", content)
	}
	if _, err := os.Stat(logFile + ".1"); !os.IsNotExist(err) {
		t.Fatalf("plain rotated log still exists: %v", err)
	}
}

func TestBaseLoggerPreservesOrderAcrossRapidCompressedRotations(t *testing.T) {
	logger, logFile := newCompressionTestLogger(t, true)

	logger.logger.Println("first-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("first LogRotate: %v", err)
	}
	logger.logger.Println("second-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("second LogRotate: %v", err)
	}
	logger.logger.Println("third-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("third LogRotate: %v", err)
	}
	logger.compressWg.Wait()

	if content := readCompressedLog(t, logFile+".1.gz"); !strings.Contains(content, "third-rotation") {
		t.Fatalf("newest compressed log has wrong content: %q", content)
	}
	if content := readCompressedLog(t, logFile+".2.gz"); !strings.Contains(content, "second-rotation") {
		t.Fatalf("older compressed log has wrong content: %q", content)
	}
	if _, err := os.Stat(logFile + ".3.gz"); !os.IsNotExist(err) {
		t.Fatalf("compressed log retention exceeded file count: %v", err)
	}
}

func TestLogRotateDoesNotWaitForCompression(t *testing.T) {
	logger, _ := newCompressionTestLogger(t, false)
	logger.compressWg.Add(1)

	rotationDone := make(chan error, 1)
	go func() {
		rotationDone <- logger.LogRotate()
	}()

	select {
	case err := <-rotationDone:
		logger.compressWg.Done()
		if err != nil {
			t.Fatalf("LogRotate: %v", err)
		}
	case <-time.After(time.Second):
		logger.compressWg.Done()
		if err := <-rotationDone; err != nil {
			t.Fatalf("LogRotate after compression release: %v", err)
		}
		t.Fatal("LogRotate waited for in-flight compression")
	}
}

func TestBaseLoggerDestroyIsIdempotentAndSafeWithConcurrentLogs(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "concurrent.log")
	logger, err := newBaseLogger(LogFileConfig{
		LogFile:      logFile,
		LogSize:      10 * 1024 * 1024,
		LogFileCount: 2,
		LogLevel:     common.ELogLevel.LOG_DEBUG(),
		LogTag:       "test",
	})
	assert.NoError(t, err)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 200 {
				logger.Info("worker %d message %d", id, j)
			}
		}(i)
	}

	// Destroy concurrently from multiple goroutines while writers are still active.
	var destroyWg sync.WaitGroup
	for range 3 {
		destroyWg.Add(1)
		go func() {
			defer destroyWg.Done()
			assert.NoError(t, logger.Destroy())
		}()
	}

	destroyWg.Wait()
	wg.Wait()

	// Post-destroy log calls and extra Destroy calls must be safe no-ops.
	logger.Crit("after destroy")
	assert.NoError(t, logger.Destroy())
}

func TestBaseLoggerDestroyFlushesBufferedLogs(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "flushed.log")
	logger, err := newBaseLogger(LogFileConfig{
		LogFile:      logFile,
		LogSize:      10 * 1024 * 1024,
		LogFileCount: 2,
		LogLevel:     common.ELogLevel.LOG_DEBUG(),
		LogTag:       "test",
	})
	assert.NoError(t, err)

	logger.Info("first buffered entry")
	logger.Crit("final buffered entry")
	assert.NoError(t, logger.Destroy())

	data, err := os.ReadFile(logFile)
	assert.NoError(t, err)
	assert.Contains(t, string(data), "first buffered entry")
	assert.Contains(t, string(data), "final buffered entry")
}

func TestBaseLoggerInitWithInvalidLevelDoesNotBlock(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "invalid_level.log")
	logger, err := newBaseLogger(LogFileConfig{
		LogFile:      logFile,
		LogSize:      1024 * 1024,
		LogFileCount: 2,
		LogLevel:     common.ELogLevel.INVALID(),
		LogTag:       "test",
	})
	assert.NoError(t, err)
	assert.Equal(t, common.ELogLevel.LOG_DEBUG(), logger.GetLogLevel())
	assert.NoError(t, logger.Destroy())
}

// gatedWriter records the lines the dumper writes and holds every write until release is closed.
type gatedWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	lines   []string
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	w.lines = append(w.lines, strings.TrimSuffix(string(p), "\n"))
	w.mu.Unlock()
	return len(p), nil
}

func (w *gatedWriter) Close() error {
	return nil
}

func TestBaseLoggerDestroyWritesEntriesOfBlockedSenders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &gatedWriter{entered: make(chan struct{}), release: make(chan struct{})}
		logger := &BaseLogger{
			logCh:         make(chan string, 1),
			stopCh:        make(chan struct{}),
			logger:        log.New(w, "", 0),
			logFileHandle: w,
			streamOutput:  true,
			fileConfig: LogFileConfig{
				LogLevel: common.ELogLevel.LOG_DEBUG(),
				LogTag:   "test",
			},
		}
		logger.dumperWg.Add(1)
		go logger.logDumper()

		// The dumper takes the first entry and waits in Write, and the second fills logCh.
		logger.Info("first")
		<-w.entered
		logger.Info("second")

		senderDone := make(chan struct{})
		go func() {
			logger.Info("third")
			close(senderDone)
		}()
		synctest.Wait()
		select {
		case <-senderDone:
			t.Fatal("logEvent returned while logCh was full")
		default:
		}

		destroyDone := make(chan error, 1)
		go func() {
			destroyDone <- logger.Destroy()
		}()
		// RLock fails once Destroy waits for the write lock, which it can't get while the sender is blocked.
		for i := 0; logger.fullSendMu.TryRLock(); i++ {
			logger.fullSendMu.RUnlock()
			if i == 100000 {
				t.Fatal("Destroy did not wait for the sender blocked on a full logCh")
			}
			runtime.Gosched()
		}
		select {
		case <-destroyDone:
			t.Fatal("Destroy returned while a sender was blocked on a full logCh")
		default:
		}
		close(w.release)

		assert.NoError(t, <-destroyDone)
		<-senderDone

		w.mu.Lock()
		defer w.mu.Unlock()
		if assert.Len(t, w.lines, 3) {
			for i, want := range []string{"first", "second", "third"} {
				assert.True(t, strings.HasSuffix(w.lines[i], want), "line %d is %q", i, w.lines[i])
			}
		}
	})
}

// destroyingStringer destroys the logger while logEvent formats its message, after logEvent has
// checked for shutdown.
type destroyingStringer struct {
	logger *BaseLogger
}

func (s destroyingStringer) String() string {
	_ = s.logger.Destroy()
	return "logged during Destroy"
}

func TestBaseLoggerFullChannelAfterDestroyDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &BaseLogger{
			logCh:        make(chan string, 1),
			stopCh:       make(chan struct{}),
			streamOutput: true,
			fileConfig: LogFileConfig{
				LogLevel: common.ELogLevel.LOG_DEBUG(),
				LogTag:   "test",
			},
		}
		logger.logCh <- "buffer-full"

		done := make(chan struct{})
		go func() {
			logger.Info("%s", destroyingStringer{logger: logger})
			close(done)
		}()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Fatal("logEvent blocked on a full logCh after Destroy")
		}
	})
}
