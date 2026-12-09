//go:build unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

func (suite *libfuseTestSuite) TestStopBeforeStartAndIdempotent() {
	defer suite.cleanupTest()
	stats_manager.EnableForTest(suite.T())

	lf := newTestLibfuse(suite.mock, emptyConfig)
	// Stop before Start must be a safe no-op.
	suite.assert.NoError(lf.Stop())

	// Start failing on a missing mountpoint must clean up statsCollector and allow repeated Stop calls.
	missing := filepath.Join(suite.T().TempDir(), "missing")
	suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(fmt.Sprintf("mount-path: %s\n", missing))))
	suite.Require().NoError(lf.Configure(true))
	suite.Require().ErrorContains(lf.Start(context.Background()), "failed to mount fuse")

	suite.assert.NoError(lf.Stop())
	suite.assert.NoError(lf.Stop())
}

func (suite *libfuseTestSuite) TestStartWithCancelledContextSkipsMount() {
	defer suite.cleanupTest()

	lf := newTestLibfuse(suite.mock, emptyConfig)
	// Point at a missing mount directory: if Start tried to mount, initFuse would fail.
	lf.mountPath = filepath.Join(suite.T().TempDir(), "missing")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	suite.assert.NoError(lf.Start(ctx))
	suite.assert.NoError(lf.Stop())
}

func (suite *libfuseTestSuite) TestExitFuseLoopWithoutActiveMount() {
	defer suite.cleanupTest()
	suite.assert.False(exitFuseLoop())
}

func (suite *libfuseTestSuite) TestShutdownMountStage1CleanUnmount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var unmountCalls atomic.Int32
	var exitCalls atomic.Int32

	lf := &Libfuse{
		mountPath:  "/mnt/stage1",
		mountReady: make(chan struct{}),
		unmountFn: func(mountPath string, lazy bool) error {
			suite.assert.Equal("/mnt/stage1", mountPath)
			suite.assert.False(lazy)
			unmountCalls.Add(1)
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
	}
	lf.markMountReady()
	lf.markMountReady() // idempotent

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), unmountCalls.Load())
	suite.assert.Equal(int32(0), exitCalls.Load())
	suite.assert.False(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountStage2DrainsBusyMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var unmountCalls atomic.Int32
	var exitCalls atomic.Int32

	lf := &Libfuse{
		mountPath:       "/mnt/stage2",
		mountReady:      make(chan struct{}),
		shutdownTimeout: time.Second,
		shutdownPoll:    10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy)
			if unmountCalls.Add(1) < 3 {
				return fmt.Errorf("busy: %w", syscall.EBUSY)
			}
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.GreaterOrEqual(unmountCalls.Load(), int32(3))
	suite.assert.Equal(int32(0), exitCalls.Load())
	suite.assert.False(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountStage3TimeoutForcesExitAndProbe() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var exitCalls atomic.Int32
	var probeCalls atomic.Int32

	lf := &Libfuse{
		mountPath:       "/mnt/stage3",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 35 * time.Millisecond,
		shutdownPoll:    10 * time.Millisecond,
		fuseExitWait:    time.Second,
		unmountFn: func(_ string, lazy bool) error {
			if lazy {
				suite.T().Error("lazy unmount fallback should not run when exitLoop + probe exits FUSE")
			}
			return fmt.Errorf("busy: %w", syscall.EBUSY)
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		probeMountFn: func(mountPath string) {
			suite.assert.Equal("/mnt/stage3", mountPath)
			if probeCalls.Add(1) == 1 {
				close(fuseDone)
			}
		},
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.GreaterOrEqual(probeCalls.Load(), int32(1))
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountForceShutdownEscalatesImmediately() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	ctx, force := common.WithForceShutdown(context.Background())

	var exitCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/force",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 30 * time.Second,
		shutdownPoll:    time.Second,
		fuseExitWait:    time.Second,
		unmountFn: func(_ string, _ bool) error {
			// Escalate as soon as Stage 1 sees EBUSY so Stage 2 does not wait 30s.
			force()
			return fmt.Errorf("busy: %w", syscall.EBUSY)
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		probeMountFn: func(_ string) {
			close(fuseDone)
		},
	}
	lf.markMountReady()

	start := time.Now()
	lf.shutdownMount(ctx, fuseDone)

	suite.assert.Less(time.Since(start), 2*time.Second)
	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountLazyUnmountFallback() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var lazyCalls atomic.Int32

	lf := &Libfuse{
		mountPath:       "/mnt/fallback",
		mountReady:      make(chan struct{}),
		shutdownTimeout: -1, // skip Stage 2 wait
		fuseExitWait:    25 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			if lazy {
				lazyCalls.Add(1)
				close(fuseDone)
				return nil
			}
			return fmt.Errorf("busy: %w", syscall.EBUSY)
		},
		exitLoopFn: func() bool {
			return false
		},
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), lazyCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountRetriesWhenMountIsReadyAfterTeardown() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	fallbackTried := make(chan struct{})
	var mounted atomic.Bool
	var fallbackOnce sync.Once

	lf := &Libfuse{
		mountPath:      "/mnt/slow-init",
		mountReady:     make(chan struct{}),
		mountReadyWait: time.Hour, // only the forced shutdown or libfuse_init can end the wait
		fuseExitWait:   10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			if !mounted.Load() {
				if lazy {
					fallbackOnce.Do(func() { close(fallbackTried) })
				}
				return errors.New("fusermount3: entry for /mnt/slow-init not found in /etc/mtab")
			}
			suite.assert.False(lazy, "a mount that libfuse has finished should be unmounted cleanly")
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			return mounted.Load()
		},
	}
	ctx, force := common.WithForceShutdown(context.Background())
	force()

	done := make(chan struct{})
	go func() {
		lf.shutdownMount(ctx, fuseDone)
		close(done)
	}()

	select {
	case <-fallbackTried:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not try the lazy unmount fallback")
	}

	// libfuse finishes mounting after every teardown step failed.
	mounted.Store(true)
	lf.markMountReady()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not retry the teardown after libfuse mounted")
	}
	suite.assert.False(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountWaitsForLoopAfterCleanUnmount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	exitRequested := make(chan struct{})
	var exitOnce sync.Once

	lf := &Libfuse{
		mountPath:    "/mnt/slow-exit",
		mountReady:   make(chan struct{}),
		fuseExitWait: 10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy, "no lazy unmount after a clean unmount")
			return nil
		},
		exitLoopFn: func() bool {
			exitOnce.Do(func() { close(exitRequested) })
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no wakeup probes after a clean unmount")
		},
	}
	lf.markMountReady()

	done := make(chan struct{})
	go func() {
		lf.shutdownMount(context.Background(), fuseDone)
		close(done)
	}()

	// fuse_main is still serving a callback after the clean unmount, longer than fuseExitWait.
	select {
	case <-exitRequested:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not ask the FUSE loop to exit")
	}
	select {
	case <-done:
		suite.T().Fatal("shutdownMount returned before fuse_main")
	default:
	}

	close(fuseDone)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not return after fuse_main")
	}
	suite.assert.False(lf.forcedShutdown.Load(), "a clean unmount is not a forced shutdown")
}

func (suite *libfuseTestSuite) TestCleanupRemainingHandlesClosesFilesAndClearsMap() {
	defer suite.cleanupTest()

	f, err := os.CreateTemp(suite.T().TempDir(), "unclosed-*")
	suite.Require().NoError(err)

	h := handlemap.NewHandle("unclosed.txt")
	h.SetFileObject(f)
	h.Flags.Set(handlemap.HandleFlagDirty)
	id := handlemap.Add(h)
	suite.T().Cleanup(func() {
		_ = f.Close()
		handlemap.Delete(id)
	})

	suite.libfuse.cleanupRemainingHandles()

	_, found := handlemap.Load(id)
	suite.assert.False(found, "unclosed handle must be removed from handlemap")
	suite.assert.ErrorIs(f.Close(), os.ErrClosed, "local OS file handle must be closed")
}
