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

// fakeFuseConnection stands in for the fusectl files of a FUSE connection.
type fakeFuseConnection struct {
	isAlive bool
	checked chan struct{}
	onAbort func()
	aborts  atomic.Int32
	closed  atomic.Bool
}

func (c *fakeFuseConnection) alive() bool {
	close(c.checked)
	return c.isAlive
}

func (c *fakeFuseConnection) abort() error {
	c.aborts.Add(1)
	if c.onAbort != nil {
		c.onAbort()
	}
	return nil
}

func (c *fakeFuseConnection) close() {
	c.closed.Store(true)
}

func (suite *libfuseTestSuite) TestShutdownMountWaitsForLoopAfterCleanUnmount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	// The unmount ended the FUSE connection, and fuse_main still serves a callback.
	conn := &fakeFuseConnection{checked: make(chan struct{})}

	lf := &Libfuse{
		mountPath:    "/mnt/slow-exit",
		mountReady:   make(chan struct{}),
		fuseExitWait: 10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy, "no lazy unmount after a clean unmount")
			return nil
		},
		exitLoopFn: func() bool {
			suite.T().Error("no exit request after a clean unmount ended the connection")
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no wakeup probes after a clean unmount")
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}
	lf.markMountReady()

	done := make(chan struct{})
	go func() {
		lf.shutdownMount(context.Background(), fuseDone)
		close(done)
	}()

	select {
	case <-conn.checked:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not check the FUSE connection")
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
	suite.assert.Equal(int32(0), conn.aborts.Load())
	suite.assert.True(conn.closed.Load())
	suite.assert.False(lf.forcedShutdown.Load(), "a clean unmount is not a forced shutdown")
}

// heldElsewhereLibfuse returns a Libfuse whose clean unmount succeeds while another mount, such as a
// bind mount, keeps the FUSE connection, which conn aborts.
func (suite *libfuseTestSuite) heldElsewhereLibfuse(fuseDone chan struct{}, shutdownTimeout time.Duration,
	conn *fakeFuseConnection) *Libfuse {
	conn.isAlive = true
	conn.onAbort = func() { close(fuseDone) }
	lf := &Libfuse{
		mountPath:       "/mnt/held",
		mountReady:      make(chan struct{}),
		shutdownTimeout: shutdownTimeout,
		fuseExitWait:    10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy, "the mountpoint is already unmounted")
			return nil
		},
		exitLoopFn: func() bool {
			suite.T().Error("the aborted connection ends the FUSE loop")
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no path probes once the mountpoint is unmounted")
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}
	lf.markMountReady()
	return lf
}

func (suite *libfuseTestSuite) TestShutdownMountAbortsConnectionHeldByAnotherMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := &fakeFuseConnection{checked: make(chan struct{})}
	lf := suite.heldElsewhereLibfuse(fuseDone, 50*time.Millisecond, conn)

	start := time.Now()
	done := make(chan struct{})
	go func() {
		lf.shutdownMount(context.Background(), fuseDone)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("shutdownMount did not end a FUSE connection that another mount keeps")
	}
	suite.assert.GreaterOrEqual(time.Since(start), 50*time.Millisecond, "the other mount gets shutdownTimeout to go away")
	suite.assert.Equal(int32(1), conn.aborts.Load())
	suite.assert.True(lf.forcedShutdown.Load(), "handles opened through the other mount are never released")
}

func (suite *libfuseTestSuite) TestShutdownMountForceAbortsConnectionHeldByAnotherMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := &fakeFuseConnection{checked: make(chan struct{})}
	lf := suite.heldElsewhereLibfuse(fuseDone, time.Hour, conn)
	ctx, force := common.WithForceShutdown(context.Background())

	done := make(chan struct{})
	go func() {
		lf.shutdownMount(ctx, fuseDone)
		close(done)
	}()

	<-conn.checked
	select {
	case <-done:
		suite.T().Fatal("shutdownMount ended the connection before shutdownTimeout or a forced shutdown")
	case <-time.After(50 * time.Millisecond):
	}
	force()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("a forced shutdown did not end the wait for the other mount")
	}
	suite.assert.Equal(int32(1), conn.aborts.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountWithoutFusectlRequestsLoopExit() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var exitCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/no-fusectl",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 20 * time.Millisecond,
		fuseExitWait:    10 * time.Millisecond,
		unmountFn: func(_ string, _ bool) error {
			return nil
		},
		exitLoopFn: func() bool {
			if exitCalls.Add(1) == 1 {
				close(fuseDone)
			}
			return true
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return nil, os.ErrNotExist
		},
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestMountDevice() {
	defer suite.cleanupTest()

	mountinfo := `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
46 31 0:37 / /sys/fs/fuse/connections rw,nosuid,nodev,noexec,relatime shared:19 - fusectl fusectl rw
300 22 0:61 / /mnt/blob\040data rw,nosuid,nodev,relatime shared:200 - fuse blobfuse2 rw,user_id=1000,group_id=1000
301 300 0:62 / /mnt/blob\040data rw,nosuid,nodev,relatime shared:201 - fuse blobfuse2 rw,user_id=1000,group_id=1000
302 22 259:3 / /mnt/blk rw,relatime shared:202 - fuseblk /dev/nvme0n1p3 rw,user_id=0,group_id=0
`
	dev, err := mountDevice(strings.NewReader(mountinfo), "/mnt/blob data")
	suite.assert.NoError(err)
	suite.assert.Equal(uint64(62), dev, "the last mount at a path is on top")

	dev, err = mountDevice(strings.NewReader(mountinfo), "/mnt/blk")
	suite.assert.NoError(err)
	suite.assert.Equal(uint64(259<<20|3), dev)

	_, err = mountDevice(strings.NewReader(mountinfo), "/mnt/blob")
	suite.assert.Error(err)
}

func (suite *libfuseTestSuite) TestShutdownMountStopsKernelListCacheTrackerFirst() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	lf := &Libfuse{
		mountPath:  "/mnt/tracker",
		mountReady: make(chan struct{}),
		unmountFn: func(_ string, _ bool) error {
			close(fuseDone)
			return nil
		},
	}
	tracker := newKernelListCacheTracker(1)
	tracker.start()
	lf.kernelListCacheTracker.Store(tracker)
	lf.markMountReady()
	unmountFn := lf.unmountFn
	lf.unmountFn = func(mountPath string, lazy bool) error {
		suite.assert.Nil(lf.kernelListCacheTracker.Load(), "the TTL sweeper must stop before the FUSE loop can end")
		return unmountFn(mountPath, lazy)
	}

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Nil(lf.kernelListCacheTracker.Load())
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
