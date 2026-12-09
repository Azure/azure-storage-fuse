// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package log

import (
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
)

// LogConfig : Configuration to be provided to logging infra
type LogFileConfig struct {
	LogFile        string
	LogSize        uint64
	LogFileCount   int
	LogLevel       common.LogLevel
	LogTag         string
	LogGoroutineID bool
	LogCompress    bool

	currentLogSize uint64
}

type BaseLogger struct {
	logCh  chan string
	stopCh chan struct{}
	// fullSendMu is held for reading by senders blocked on a full logCh and for writing by
	// Destroy while it closes stopCh, see blockingSend.
	fullSendMu  sync.RWMutex
	destroyOnce sync.Once
	destroyErr  error
	dumperWg    sync.WaitGroup

	logger        *log.Logger
	logFileHandle io.WriteCloser
	procPID       int

	// streamOutput is true when the log destination is the process stdout/stderr rather than a
	// regular file. Such destinations must never be rotated or closed.
	streamOutput bool

	fileConfig LogFileConfig
	compressWg sync.WaitGroup
	rotateMu   sync.Mutex
	rotationID uint64
}

// isStreamDestination reports whether the configured log destination refers to the process
// stdout/stderr instead of a regular file. These cannot be rotated (renaming /dev/stdout replaces
// the symlink with a regular file, which silently detaches the logs from the container runtime)
// and must not be closed, since the file descriptors are owned by the process.
func isStreamDestination(name string) bool {
	switch name {
	case "", "stdout", "stderr", "/dev/stdout", "/dev/stderr":
		return true
	default:
		return false
	}
}

// streamHandle returns the process stream matching the configured destination.
func streamHandle(name string) io.WriteCloser {
	if name == "stderr" || name == "/dev/stderr" {
		return os.Stderr
	}
	return os.Stdout
}

func newBaseLogger(config LogFileConfig) (*BaseLogger, error) {
	l := &BaseLogger{fileConfig: config}
	err := l.init()
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (l *BaseLogger) GetLoggerObj() *log.Logger {
	return l.logger
}

func (l *BaseLogger) GetType() string {
	return "base"
}

func (l *BaseLogger) GetLogLevel() common.LogLevel {
	return l.fileConfig.LogLevel
}

func (l *BaseLogger) Debug(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_DEBUG() {
		l.logEvent(common.ELogLevel.LOG_DEBUG().String(), format, args...)
	}
}

func (l *BaseLogger) Trace(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_TRACE() {
		l.logEvent(common.ELogLevel.LOG_TRACE().String(), format, args...)
	}
}

func (l *BaseLogger) Info(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_INFO() {
		l.logEvent(common.ELogLevel.LOG_INFO().String(), format, args...)
	}
}

func (l *BaseLogger) Warn(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_WARNING() {
		l.logEvent(common.ELogLevel.LOG_WARNING().String(), format, args...)
	}
}

func (l *BaseLogger) Err(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_ERR() {
		l.logEvent(common.ELogLevel.LOG_ERR().String(), format, args...)
	}
}

func (l *BaseLogger) Crit(format string, args ...any) {
	if l.fileConfig.LogLevel >= common.ELogLevel.LOG_CRIT() {
		l.logEvent(common.ELogLevel.LOG_CRIT().String(), format, args...)
	}
}

func (l *BaseLogger) SetLogFile(name string) error {
	l.fileConfig.LogFile = name
	l.streamOutput = isStreamDestination(name)
	if l.logFileHandle != nil {
		if l.streamOutput {
			l.logFileHandle = streamHandle(name)
		} else {
			f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				l.logFileHandle = os.Stdout
				l.streamOutput = true
				return err
			}
			l.logFileHandle = f
			fi, e := f.Stat()
			if e == nil {
				l.fileConfig.currentLogSize = uint64(fi.Size())
			}
		}
	}
	return nil
}

func (l *BaseLogger) SetMaxLogSize(size int) {
	l.fileConfig.LogSize = uint64(size) * 1024 * 1024
}

func (l *BaseLogger) SetLogFileCount(count int) {
	l.fileConfig.LogFileCount = count
}

func (l *BaseLogger) SetLogLevel(level common.LogLevel) {
	l.fileConfig.LogLevel = level
	l.logEvent(common.ELogLevel.LOG_CRIT().String(), "Log level reset to : %s", level.String())
}

func (l *BaseLogger) init() error {
	l.procPID = os.Getpid()

	// Set default for config
	if l.fileConfig.LogFile == "" {
		err := l.SetLogFile("stdout")
		if err != nil {
			return err
		}
	}
	if l.fileConfig.LogLevel == common.ELogLevel.INVALID() {
		l.fileConfig.LogLevel = common.ELogLevel.LOG_DEBUG()
	}
	if l.fileConfig.LogSize == 0 {
		l.SetMaxLogSize(common.DefaultMaxLogFileSize)
	}
	if l.fileConfig.LogFileCount == 0 {
		l.SetLogFileCount(common.DefaultLogFileCount)
	}

	l.streamOutput = isStreamDestination(l.fileConfig.LogFile)
	if l.streamOutput {
		l.logFileHandle = streamHandle(l.fileConfig.LogFile)
	} else {
		fi, e := os.Stat(l.fileConfig.LogFile)
		if e == nil {
			l.fileConfig.currentLogSize = uint64(fi.Size())
		}
		var err error
		l.logFileHandle, err = os.OpenFile(l.fileConfig.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			l.logFileHandle = os.Stdout
			l.streamOutput = true
		}
	}

	// init the log
	l.logger = log.New(l.logFileHandle, "", 0)

	// create channels for the dumper goroutine and start it
	l.logCh = make(chan string, 100000)
	l.stopCh = make(chan struct{})
	l.dumperWg.Add(1)
	go l.logDumper()

	return nil
}

func (l *BaseLogger) Destroy() error {
	l.destroyOnce.Do(func() {
		if l.stopCh != nil {
			// Waits for senders blocked on a full logCh; the dumper serves them until stopCh closes.
			l.fullSendMu.Lock()
			close(l.stopCh)
			l.fullSendMu.Unlock()
		}

		l.dumperWg.Wait()

		// wait for any in-flight async compression to finish before closing the handle
		l.compressWg.Wait()

		// Never close os.Stdout/os.Stderr; the descriptors are owned by the process.
		if l.streamOutput || l.logFileHandle == nil {
			return
		}

		l.destroyErr = l.logFileHandle.Close()
	})
	return l.destroyErr
}

// logEvent : Enqueue the log to the channel
func (l *BaseLogger) logEvent(lvl string, format string, args ...any) {
	if l.logCh == nil {
		return
	}

	// Fast lock-free check: skip formatting and enqueueing once Destroy has signaled shutdown.
	select {
	case <-l.stopCh:
		return
	default:
	}

	// Only log if the log level matches the log request
	_, fn, ln, _ := runtime.Caller(3)
	msg := fmt.Sprintf(format, args...)

	base := fmt.Sprintf("%s : %s[%d] : ",
		time.Now().Format(common.UnixDateMillis),
		l.fileConfig.LogTag,
		l.procPID)

	remaining := fmt.Sprintf("[%s] %s [%s (%d)]: %s",
		common.MountPath,
		lvl,
		filepath.Base(fn), ln,
		msg)

	if l.fileConfig.LogGoroutineID {
		msg = fmt.Sprintf("%s[%d]%s", base, common.GetGoroutineID(), remaining)
	} else {
		msg = fmt.Sprintf("%s%s", base, remaining)
	}

	// Takes no lock while logCh has space.
	select {
	case l.logCh <- msg:
	default:
		l.blockingSend(msg)
	}
}

// blockingSend waits for space in a full logCh. It uses a plain send under the read lock of
// fullSendMu: a select on logCh and stopCh would make every waiting sender also contend on
// stopCh, which halved the logging throughput while the buffer stayed full. Destroy takes the
// write lock before it closes stopCh, so the dumper serves every waiting sender first, and a
// sender that gets here after Destroy sees stopCh closed and returns.
func (l *BaseLogger) blockingSend(msg string) {
	l.fullSendMu.RLock()
	defer l.fullSendMu.RUnlock()

	select {
	case <-l.stopCh:
		return
	default:
	}
	l.logCh <- msg
}

// logDumper : logEvent just enqueues an event in the channel, this thread dumps that log to the file
func (l *BaseLogger) logDumper() {
	defer l.dumperWg.Done()

	for {
		// While messages are queued, receive without the costlier select on two channels.
		select {
		case msg := <-l.logCh:
			l.writeLog(msg)
			continue
		default:
		}

		select {
		case msg := <-l.logCh:
			l.writeLog(msg)
		case <-l.stopCh:
			for {
				select {
				case msg := <-l.logCh:
					l.writeLog(msg)
				default:
					return
				}
			}
		}
	}
}

func (l *BaseLogger) writeLog(msg string) {
	l.logger.Println(msg)

	l.fileConfig.currentLogSize += uint64(len(msg))
	if !l.streamOutput && l.fileConfig.currentLogSize > l.fileConfig.LogSize {
		_ = l.LogRotate()
	}
}

func (l *BaseLogger) LogRotate() error {
	// Skip rotation when logging to the process stdout/stderr. Renaming /dev/stdout would replace
	// the symlink with a regular file and detach the logs from the container runtime.
	if l.streamOutput {
		return nil
	}

	l.rotateMu.Lock()
	defer l.rotateMu.Unlock()

	if err := l.logFileHandle.Close(); err != nil {
		return err
	}

	l.rotationID++
	rotationID := l.rotationID
	logFile := l.fileConfig.LogFile
	fileCount := l.fileConfig.LogFileCount

	// Delete the oldest file, then shift each completed archive independently.
	os.Remove(fmt.Sprintf("%s.%d.gz", logFile, fileCount-1))
	os.Remove(fmt.Sprintf("%s.%d", logFile, fileCount-1))

	for i := fileCount - 2; i > 0; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d.gz", logFile, i), fmt.Sprintf("%s.%d.gz", logFile, i+1))
		_ = os.Rename(fmt.Sprintf("%s.%d", logFile, i), fmt.Sprintf("%s.%d", logFile, i+1))
	}

	rotatedFile := logFile + ".1"
	if l.fileConfig.LogCompress {
		rotatedFile = fmt.Sprintf("%s.%d.%d.tmp", logFile, l.procPID, rotationID)
	}
	rotateErr := os.Rename(logFile, rotatedFile)

	var err error
	l.logFileHandle, err = os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		l.logFileHandle = os.Stdout
		l.streamOutput = true
	}

	l.logger.SetOutput(l.logFileHandle)
	l.fileConfig.currentLogSize = 0

	// Notify post-rotation hooks (e.g. runtime crash output) that the underlying file has changed.
	invokeRotateHooks()

	if l.fileConfig.LogCompress && rotateErr == nil {
		l.compressWg.Add(1)
		go l.compressRotatedFile(rotatedFile, logFile, rotationID, fileCount)
	}

	return nil
}

func (l *BaseLogger) compressRotatedFile(fname string, logFile string, rotationID uint64, fileCount int) {
	defer l.compressWg.Done()

	if err := l.compressFile(fname); err != nil {
		l.rotateMu.Lock()
		l.logger.Printf("Failed to compress rotated log file %s: %v", fname, err)
		l.rotateMu.Unlock()
		return
	}

	l.rotateMu.Lock()
	defer l.rotateMu.Unlock()

	age := l.rotationID - rotationID + 1
	compressedFile := fname + ".gz"
	if fileCount > 1 && age >= uint64(fileCount) {
		_ = os.Remove(compressedFile)
		return
	}

	destination := fmt.Sprintf("%s.%d.gz", logFile, age)
	if err := os.Rename(compressedFile, destination); err != nil {
		l.logger.Printf("Failed to finalize compressed log file %s: %v", fname, err)
	}
}

// compressFile gzip-compresses src to src+".gz" and removes src on success.
func (l *BaseLogger) compressFile(fname string) error {
	src, err := os.Open(fname)
	if err != nil {
		return err
	}
	dst, err := os.Create(fname + ".gz")
	if err != nil {
		src.Close()
		return err
	}
	gz := gzip.NewWriter(dst)
	_, err = io.Copy(gz, src)
	src.Close()
	if err != nil {
		gz.Close()
		dst.Close()
		os.Remove(fname + ".gz")
		return err
	}
	if err = gz.Close(); err != nil {
		dst.Close()
		os.Remove(fname + ".gz")
		return err
	}
	if err = dst.Close(); err != nil {
		os.Remove(fname + ".gz")
		return err
	}
	os.Remove(fname)
	return nil
}
