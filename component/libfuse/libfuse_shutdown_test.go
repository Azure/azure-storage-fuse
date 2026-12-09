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

// noFusectl stands in for openFuseConnection without fusectl.
func noFusectl(_ string) (fuseConnection, error) {
	return nil, os.ErrNotExist
}

var errBusy = fmt.Errorf("busy: %w", syscall.EBUSY)

// runShutdown runs shutdownMount in a goroutine and returns a channel that closes when it returns.
func runShutdown(ctx context.Context, lf *Libfuse, fuseDone <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		lf.shutdownMount(ctx, fuseDone)
		close(done)
	}()
	return done
}

func (suite *libfuseTestSuite) waitClosed(ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		suite.T().Fatal(what)
	}
}

func (suite *libfuseTestSuite) assertOpen(ch <-chan struct{}, what string) {
	select {
	case <-ch:
		suite.T().Fatal(what)
	default:
	}
}

func (suite *libfuseTestSuite) TestShutdownMountUnmountsIdleMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var unmountCalls, exitCalls atomic.Int32
	lf := &Libfuse{
		mountPath:  "/mnt/idle",
		mountReady: make(chan struct{}),
		unmountFn: func(mountPath string, lazy bool) error {
			suite.assert.Equal("/mnt/idle", mountPath)
			suite.assert.False(lazy)
			unmountCalls.Add(1)
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		openConnFn: noFusectl,
	}
	lf.markMountReady()
	lf.markMountReady() // idempotent

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), unmountCalls.Load())
	suite.assert.Equal(int32(0), exitCalls.Load())
	suite.assert.False(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountWaitsForBusyMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var unmountCalls, exitCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/busy",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 5 * time.Second,
		shutdownPoll:    10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy)
			if unmountCalls.Add(1) < 3 {
				return errBusy
			}
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		openConnFn: noFusectl,
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(3), unmountCalls.Load())
	suite.assert.Equal(int32(0), exitCalls.Load())
	suite.assert.False(lf.forcedShutdown.Load())
}

// busyLibfuse returns a Libfuse whose mountpoint stays busy, and whose FUSE loop ends at the first
// probe after an exit request.
func (suite *libfuseTestSuite) busyLibfuse(fuseDone chan struct{}, shutdownTimeout time.Duration,
	exitCalls, probeCalls *atomic.Int32) *Libfuse {
	lf := &Libfuse{
		mountPath:       "/mnt/stays-busy",
		mountReady:      make(chan struct{}),
		shutdownTimeout: shutdownTimeout,
		shutdownPoll:    10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy, "libfuse unmounts the mountpoint once the FUSE loop has ended")
			return errBusy
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		probeMountFn: func(mountPath string) {
			suite.assert.Equal("/mnt/stays-busy", mountPath)
			if probeCalls.Add(1) == 1 {
				suite.assert.Equal(int32(1), exitCalls.Load(), "probes follow the exit request")
				close(fuseDone)
			}
		},
		openConnFn: noFusectl,
	}
	lf.markMountReady()
	return lf
}

func (suite *libfuseTestSuite) TestShutdownMountEndsSessionOfBusyMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var exitCalls, probeCalls atomic.Int32
	lf := suite.busyLibfuse(fuseDone, 50*time.Millisecond, &exitCalls, &probeCalls)

	start := time.Now()
	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.GreaterOrEqual(time.Since(start), 50*time.Millisecond, "applications get shutdownTimeout")
	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.GreaterOrEqual(probeCalls.Load(), int32(1))
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountForcedShutdownEndsSessionImmediately() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var exitCalls, probeCalls atomic.Int32
	lf := suite.busyLibfuse(fuseDone, time.Hour, &exitCalls, &probeCalls)
	ctx, force := common.WithForceShutdown(context.Background())
	force()

	lf.shutdownMount(ctx, fuseDone)

	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountWithoutSessionDetachesMountpoint() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var lazyCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/no-session",
		mountReady:      make(chan struct{}), // an extension that doesn't call libfuse_init
		mountReadyWait:  10 * time.Millisecond,
		shutdownTimeout: -1,
		shutdownPoll:    10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			if !lazy {
				return errBusy
			}
			// The kernel ends the connection once the files open in the filesystem close.
			lazyCalls.Add(1)
			close(fuseDone)
			return nil
		},
		exitLoopFn: func() bool {
			return false
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no probes without a FUSE session")
		},
		openConnFn: noFusectl,
	}

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), lazyCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountRetriesUntilLibfuseHasMounted() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var mounted atomic.Bool
	var lazyCalls atomic.Int32
	var lf *Libfuse
	lf = &Libfuse{
		mountPath:      "/mnt/slow-mount",
		mountReady:     make(chan struct{}),
		mountReadyWait: 10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			if mounted.Load() {
				suite.assert.False(lazy, "a mount that libfuse has finished is unmounted cleanly")
				close(fuseDone)
				return nil
			}
			if lazy && lazyCalls.Add(1) == 1 {
				// libfuse finishes mounting after every step of the shutdown failed.
				defer func() {
					mounted.Store(true)
					lf.markMountReady()
				}()
			}
			return errors.New("fusermount3: entry for /mnt/slow-mount not found in /etc/mtab")
		},
		exitLoopFn: func() bool {
			return mounted.Load()
		},
		openConnFn: noFusectl,
	}

	done := runShutdown(context.Background(), lf, fuseDone)
	suite.waitClosed(done, "shutdownMount did not retry after libfuse mounted")
	suite.assert.Equal(int32(1), lazyCalls.Load())
	suite.assert.False(lf.forcedShutdown.Load())
}

// fakeFuseConnection stands in for the fusectl files of a FUSE connection.
type fakeFuseConnection struct {
	isAlive   atomic.Bool
	isMounted atomic.Bool
	waiting   atomic.Int32
	checked   chan struct{} // closed at the first call of state
	checkOnce sync.Once
	onAbort   func()
	aborts    atomic.Int32
	closed    atomic.Bool
}

func newFakeFuseConnection(alive, mounted bool) *fakeFuseConnection {
	c := &fakeFuseConnection{checked: make(chan struct{})}
	c.isAlive.Store(alive)
	c.isMounted.Store(mounted)
	return c
}

func (c *fakeFuseConnection) state() (bool, int) {
	c.checkOnce.Do(func() { close(c.checked) })
	return c.isAlive.Load(), int(c.waiting.Load())
}

func (c *fakeFuseConnection) mounted() bool {
	return c.isMounted.Load()
}

func (c *fakeFuseConnection) abort() error {
	if c.aborts.Add(1) == 1 && c.onAbort != nil {
		c.onAbort()
	}
	return nil
}

func (c *fakeFuseConnection) close() {
	c.closed.Store(true)
}

func (suite *libfuseTestSuite) TestShutdownMountWaitsForCallbacksAfterUnmount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	// The unmount ended the FUSE connection, and fuse_main still serves a callback.
	conn := newFakeFuseConnection(false, true)
	lf := &Libfuse{
		mountPath:       "/mnt/slow-callback",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 10 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy)
			return nil
		},
		exitLoopFn: func() bool {
			suite.T().Error("no exit request once the connection has ended")
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no probes once the connection has ended")
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}
	lf.markMountReady()

	done := runShutdown(context.Background(), lf, fuseDone)
	suite.waitClosed(conn.checked, "shutdownMount did not check the FUSE connection")
	time.Sleep(50 * time.Millisecond) // past shutdownTimeout
	suite.assertOpen(done, "shutdownMount returned before fuse_main")

	close(fuseDone)
	suite.waitClosed(done, "shutdownMount did not return after fuse_main")
	suite.assert.Equal(int32(0), conn.aborts.Load())
	suite.assert.True(conn.closed.Load())
	suite.assert.False(lf.forcedShutdown.Load(), "a clean unmount is not a forced shutdown")
}

// heldElsewhereLibfuse returns a Libfuse whose unmount succeeds while another mount, such as a bind
// mount, keeps the FUSE connection, which ends when conn aborts it.
func (suite *libfuseTestSuite) heldElsewhereLibfuse(fuseDone chan struct{}, shutdownTimeout time.Duration,
	conn *fakeFuseConnection, exitCalls *atomic.Int32) *Libfuse {
	conn.isAlive.Store(true)
	conn.onAbort = func() { close(fuseDone) }
	lf := &Libfuse{
		mountPath:       "/mnt/held",
		mountReady:      make(chan struct{}),
		shutdownTimeout: shutdownTimeout,
		shutdownPoll:    5 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			suite.assert.False(lazy)
			conn.isMounted.Store(false)
			return nil
		},
		exitLoopFn: func() bool {
			exitCalls.Add(1)
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no probes once the mountpoint is unmounted")
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}
	lf.markMountReady()
	return lf
}

func (suite *libfuseTestSuite) TestShutdownMountEndsConnectionHeldByAnotherMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	var exitCalls atomic.Int32
	lf := suite.heldElsewhereLibfuse(fuseDone, 50*time.Millisecond, conn, &exitCalls)

	start := time.Now()
	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.GreaterOrEqual(time.Since(start), 50*time.Millisecond, "the other mount gets shutdownTimeout to go away")
	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.Equal(int32(1), conn.aborts.Load())
	suite.assert.True(lf.forcedShutdown.Load(), "handles opened through the other mount are never released")
}

func (suite *libfuseTestSuite) TestShutdownMountForcedShutdownEndsConnectionHeldByAnotherMount() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	var exitCalls atomic.Int32
	lf := suite.heldElsewhereLibfuse(fuseDone, time.Hour, conn, &exitCalls)
	ctx, force := common.WithForceShutdown(context.Background())

	done := runShutdown(ctx, lf, fuseDone)
	suite.waitClosed(conn.checked, "shutdownMount did not check the FUSE connection")
	time.Sleep(50 * time.Millisecond)
	suite.assertOpen(done, "shutdownMount ended the connection before shutdownTimeout or a forced shutdown")

	force()
	suite.waitClosed(done, "a forced shutdown did not end the wait for the other mount")
	suite.assert.Equal(int32(1), conn.aborts.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountDoesNotFailRequestsInFlight() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	conn.waiting.Store(1) // a request through the other mount, served by a slow callback
	var exitCalls atomic.Int32
	lf := suite.heldElsewhereLibfuse(fuseDone, 10*time.Millisecond, conn, &exitCalls)

	done := runShutdown(context.Background(), lf, fuseDone)
	suite.Require().Eventually(func() bool { return exitCalls.Load() == 1 }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	suite.assert.Equal(int32(0), conn.aborts.Load(), "a request in flight must not fail")

	conn.waiting.Store(0)
	suite.waitClosed(done, "shutdownMount did not end the connection once no request was in flight")
	suite.assert.Equal(int32(1), conn.aborts.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountWithoutFusectlRequestsLoopExit() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	var exitCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/no-fusectl",
		mountReady:      make(chan struct{}),
		shutdownTimeout: 20 * time.Millisecond,
		unmountFn: func(_ string, _ bool) error {
			return nil
		},
		exitLoopFn: func() bool {
			// libfuse 3.18 and later end the FUSE loop at an exit request.
			if exitCalls.Add(1) == 1 {
				close(fuseDone)
			}
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no probes once the mountpoint is unmounted")
		},
		openConnFn: noFusectl,
	}
	lf.markMountReady()

	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), exitCalls.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

// detachedLibfuse returns a Libfuse whose mountpoint is busy at the first unmount, and then unmounted
// outside blobfuse2, as by fusermount3 -uz, while files open in the filesystem keep the FUSE
// connection. Something else may be mounted there by then, so it must not be unmounted by path.
func (suite *libfuseTestSuite) detachedLibfuse(conn *fakeFuseConnection, shutdownTimeout time.Duration,
	unmountCalls *atomic.Int32) *Libfuse {
	lf := &Libfuse{
		mountPath:       "/mnt/detached",
		mountReady:      make(chan struct{}),
		shutdownTimeout: shutdownTimeout,
		shutdownPoll:    5 * time.Millisecond,
		unmountFn: func(_ string, _ bool) error {
			if unmountCalls.Add(1) > 1 {
				suite.T().Error("the mountpoint was unmounted by path after it was detached")
			}
			conn.isMounted.Store(false)
			return errBusy
		},
		exitLoopFn: func() bool {
			return true
		},
		probeMountFn: func(_ string) {
			suite.T().Error("no probes of a detached mountpoint")
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}
	lf.markMountReady()
	return lf
}

func (suite *libfuseTestSuite) TestShutdownMountWaitsForFilesOpenInDetachedMountpoint() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	var unmountCalls atomic.Int32
	lf := suite.detachedLibfuse(conn, time.Hour, &unmountCalls)

	done := runShutdown(context.Background(), lf, fuseDone)
	suite.waitClosed(conn.checked, "shutdownMount did not check the FUSE connection")
	time.Sleep(50 * time.Millisecond)
	suite.assertOpen(done, "shutdownMount returned while files kept the connection")

	// The last file closes, which ends the connection and the FUSE loop.
	conn.isAlive.Store(false)
	close(fuseDone)
	suite.waitClosed(done, "shutdownMount did not return after fuse_main")
	suite.assert.Equal(int32(1), unmountCalls.Load())
	suite.assert.Equal(int32(0), conn.aborts.Load())
	suite.assert.False(lf.forcedShutdown.Load())
	suite.assert.True(conn.closed.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountEndsConnectionOfDetachedMountpoint() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	conn.onAbort = func() { close(fuseDone) }
	var unmountCalls atomic.Int32
	lf := suite.detachedLibfuse(conn, 50*time.Millisecond, &unmountCalls)

	// A file open in the filesystem stays open past shutdownTimeout.
	lf.shutdownMount(context.Background(), fuseDone)

	suite.assert.Equal(int32(1), unmountCalls.Load())
	suite.assert.Equal(int32(1), conn.aborts.Load())
	suite.assert.True(lf.forcedShutdown.Load())
}

func (suite *libfuseTestSuite) TestShutdownMountEndsConnectionWithoutSession() {
	defer suite.cleanupTest()

	fuseDone := make(chan struct{})
	conn := newFakeFuseConnection(true, true)
	conn.waiting.Store(1) // FUSE_INIT waits for its reply
	conn.onAbort = func() { close(fuseDone) }
	var lazyCalls atomic.Int32
	lf := &Libfuse{
		mountPath:       "/mnt/no-init",
		mountReady:      make(chan struct{}), // libfuse_init doesn't run in this test
		mountReadyWait:  10 * time.Millisecond,
		shutdownTimeout: -1,
		shutdownPoll:    5 * time.Millisecond,
		unmountFn: func(_ string, lazy bool) error {
			if !lazy {
				return errBusy
			}
			lazyCalls.Add(1)
			conn.isMounted.Store(false)
			return nil
		},
		exitLoopFn: func() bool {
			return false
		},
		openConnFn: func(_ string) (fuseConnection, error) {
			return conn, nil
		},
	}

	done := runShutdown(context.Background(), lf, fuseDone)
	suite.Require().Eventually(func() bool { return lazyCalls.Load() == 1 }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	suite.assert.Equal(int32(0), conn.aborts.Load(), "no abort while a request waits for its reply")

	conn.waiting.Store(0)
	suite.waitClosed(done, "shutdownMount did not end the connection of a mount without a FUSE session")
	suite.assert.Equal(int32(1), conn.aborts.Load())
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
		openConnFn: noFusectl,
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
