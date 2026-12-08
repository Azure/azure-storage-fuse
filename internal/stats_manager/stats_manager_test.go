// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package stats_manager

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

func enableFIFOForTest(t testing.TB) string {
	t.Helper()

	fifoPath := filepath.Join(t.TempDir(), "transferPipe")
	if err := syscall.Mkfifo(fifoPath, 0666); err != nil {
		t.Fatalf("failed to create test FIFO %s: %v", fifoPath, err)
	}

	stMgrOpt.pollMtx.Lock()
	pollStarted := stMgrOpt.pollStarted
	stMgrOpt.pollStarted = true
	stMgrOpt.pollMtx.Unlock()

	enableMonitoring, bfsDisabled, transferPipe := common.EnableMonitoring, common.BfsDisabled, common.TransferPipe
	common.EnableMonitoring, common.BfsDisabled, common.TransferPipe = true, false, fifoPath

	t.Cleanup(func() {
		common.EnableMonitoring, common.BfsDisabled, common.TransferPipe = enableMonitoring, bfsDisabled, transferPipe

		stMgrOpt.pollMtx.Lock()
		stMgrOpt.pollStarted = pollStarted
		stMgrOpt.pollMtx.Unlock()
	})

	return fifoPath
}

func assertDestroyReturnsPromptly(t testing.TB, sc *StatsCollector, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		sc.Destroy()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("StatsCollector.Destroy did not return within %v", timeout)
	}
}

type statsManagerTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *statsManagerTestSuite) SetupTest() {
	s.assert = assert.New(s.T())
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	s.assert.NoError(err)
}

func (s *statsManagerTestSuite) TestDestroyNilAndUninitialized() {
	var nilCollector *StatsCollector
	s.assert.NotPanics(func() {
		nilCollector.Destroy()
		nilCollector.PushEvents("op", "path", nil)
		nilCollector.UpdateStats(Increment, "key", int64(1))
	})

	uninit := &StatsCollector{}
	s.assert.NotPanics(func() {
		uninit.Destroy()
		uninit.Destroy()
	})
}

func (s *statsManagerTestSuite) TestDestroyIdempotentAndSafeWithConcurrentWrites() {
	EnableForTest(s.T())

	sc := NewStatsCollector("test_component")

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 200 {
				sc.PushEvents("open", "file", map[string]any{"id": id, "n": j})
				sc.UpdateStats(Increment, "opens", int64(1))
			}
		}(i)
	}

	var destroyWg sync.WaitGroup
	for range 3 {
		destroyWg.Add(1)
		go func() {
			defer destroyWg.Done()
			sc.Destroy()
		}()
	}

	destroyWg.Wait()
	wg.Wait()

	// Post-destroy writes and repeated Destroy calls must be no-ops.
	s.assert.NotPanics(func() {
		sc.PushEvents("open", "after_destroy", nil)
		sc.UpdateStats(Increment, "opens", int64(1))
		sc.Destroy()
	})
}

func (s *statsManagerTestSuite) TestDestroyDrainsEvenAfterMonitoringDisabled() {
	EnableForTest(s.T())

	sc := NewStatsCollector("test_disabled_component")
	sc.UpdateStats(Increment, "reads", int64(1))

	// Simulate monitoring being disabled dynamically (e.g. broken pipe) before Destroy runs.
	common.EnableMonitoring = false

	sc.Destroy()

	// Verify channel was actually closed (a second close would panic if not guarded, and reading returns ok==false).
	_, ok := <-sc.channel
	s.assert.False(ok, "collector channel should be closed even if monitoring was disabled before Destroy")
}

func (s *statsManagerTestSuite) TestDestroyWithFIFONoReaderDoesNotHang() {
	fifoPath := filepath.Join(s.T().TempDir(), "transferPipe")

	stMgrOpt.pollMtx.Lock()
	pollStarted := stMgrOpt.pollStarted
	stMgrOpt.pollStarted = true
	stMgrOpt.pollMtx.Unlock()

	enableMonitoring, bfsDisabled, transferPipe := common.EnableMonitoring, common.BfsDisabled, common.TransferPipe
	common.EnableMonitoring, common.BfsDisabled, common.TransferPipe = true, false, fifoPath
	s.T().Cleanup(func() {
		common.EnableMonitoring, common.BfsDisabled, common.TransferPipe = enableMonitoring, bfsDisabled, transferPipe
		stMgrOpt.pollMtx.Lock()
		stMgrOpt.pollStarted = pollStarted
		stMgrOpt.pollMtx.Unlock()
	})

	sc := NewStatsCollector("fifo_no_reader")
	sc.PushEvents("open", "file", nil)
	sc.UpdateStats(Increment, "opens", int64(1))

	// Wait until statsDumper has created the real FIFO, hit ENXIO, and is waiting for a reader.
	s.Require().Eventually(func() bool {
		return sc.waitingForReader.Load()
	}, 2*time.Second, 5*time.Millisecond)

	fi, err := os.Stat(fifoPath)
	s.Require().NoError(err)
	s.assert.NotZero(fi.Mode() & os.ModeNamedPipe)

	// Simulate bfusemon failing to launch after the collector starts: monitoring is disabled
	// and no reader ever opens the transfer FIFO.
	common.EnableMonitoring = false

	assertDestroyReturnsPromptly(s.T(), sc, 2*time.Second)
}

func (s *statsManagerTestSuite) TestDestroyWithFIFOBlockedWriterDoesNotHang() {
	fifoPath := enableFIFOForTest(s.T())

	// Open the read end non-blocking so the writer's open succeeds, but never read from it so
	// the kernel pipe buffer fills and blocks subsequent writes.
	reader, err := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	s.Require().NoError(err)
	defer reader.Close()

	sc1 := NewStatsCollector("fifo_blocked_writer_1")
	sc2 := NewStatsCollector("fifo_blocked_writer_2")

	// Wait until both workers have opened the FIFO.
	s.Require().Eventually(func() bool {
		sc1.pipeMu.Lock()
		open1 := sc1.pipeFile != nil
		sc1.pipeMu.Unlock()
		sc2.pipeMu.Lock()
		open2 := sc2.pipeFile != nil
		sc2.pipeMu.Unlock()
		return open1 && open2
	}, 2*time.Second, 5*time.Millisecond)

	// Push more data than a Linux pipe buffer (64 KiB default) to force sc1 to block inside
	// f.Write while holding the transfer lock, and queue events on sc2 so it contends on it.
	payload := strings.Repeat("a", 4096)
	const totalEvents = 128
	for range totalEvents {
		sc1.PushEvents("write", payload, nil)
	}
	s.Require().Eventually(func() bool {
		return len(sc1.channel) < totalEvents
	}, 2*time.Second, 5*time.Millisecond)

	for range 4 {
		sc2.PushEvents("write", payload, nil)
	}

	// Destroying sc2 first must not deadlock behind sc1's blocked FIFO write, and destroying
	// sc1 must interrupt its blocked FIFO write promptly.
	assertDestroyReturnsPromptly(s.T(), sc2, 2*time.Second)
	assertDestroyReturnsPromptly(s.T(), sc1, 2*time.Second)
}

func (s *statsManagerTestSuite) TestFIFODeliversEventsWhenReaderAttachesLater() {
	fifoPath := enableFIFOForTest(s.T())

	// Start collector before any reader exists so openTransferPipe exercises ENXIO retry.
	sc := NewStatsCollector("fifo_late_reader")
	sc.PushEvents("open", "hello.txt", nil)

	s.Require().Eventually(func() bool {
		return sc.waitingForReader.Load()
	}, 2*time.Second, 5*time.Millisecond)

	// Attach a reader like bfusemon after openTransferPipe has entered its retry loop.
	readResult := make(chan string, 1)
	readErr := make(chan error, 1)
	eofCh := make(chan error, 1)
	go func() {
		rf, err := os.OpenFile(fifoPath, os.O_RDONLY, os.ModeNamedPipe)
		if err != nil {
			readErr <- err
			return
		}
		defer rf.Close()
		br := bufio.NewReader(rf)
		line, err := br.ReadString('\n')
		if err != nil {
			readErr <- err
			return
		}
		readResult <- line
		_, err = br.ReadString('\n')
		eofCh <- err
	}()

	select {
	case err := <-readErr:
		s.T().Fatalf("FIFO reader failed: %v", err)
	case line := <-readResult:
		var msg PipeMsg
		s.Require().NoError(json.Unmarshal([]byte(line), &msg))
		s.assert.Equal("fifo_late_reader", msg.ComponentName)
		s.assert.Equal("open", msg.Operation)
		s.assert.Equal("hello.txt", msg.Path)
	case <-time.After(2 * time.Second):
		s.T().Fatal("timed out waiting for event over FIFO")
	}

	assertDestroyReturnsPromptly(s.T(), sc, 2*time.Second)

	select {
	case err := <-eofCh:
		s.assert.ErrorIs(err, io.EOF)
	case <-time.After(2 * time.Second):
		s.T().Fatal("timed out waiting for FIFO reader EOF after Destroy")
	}
}

func TestStatsManagerTestSuite(t *testing.T) {
	suite.Run(t, new(statsManagerTestSuite))
}
