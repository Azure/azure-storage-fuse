//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type shutdownTestBackend struct {
	internal.BaseComponent
	files        sync.Map
	writeEntered chan struct{}
	writeGate    chan struct{}
	enterOnce    sync.Once
	flushes      atomic.Int32
	releases     atomic.Int32
}

func newShutdownTestBackend() *shutdownTestBackend {
	return &shutdownTestBackend{
		writeEntered: make(chan struct{}),
		writeGate:    make(chan struct{}),
	}
}

func (b *shutdownTestBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	if sizeVal, ok := b.files.Load(options.Name); ok {
		return &internal.ObjAttr{
			Path:  options.Name,
			Name:  options.Name,
			Size:  sizeVal.(int64),
			Mode:  0644,
			Mtime: time.Unix(1700000000, 0),
		}, nil
	}
	return nil, syscall.ENOENT
}

func (b *shutdownTestBackend) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	b.files.Store(options.Name, int64(0))
	return handlemap.NewHandle(options.Name), nil
}

func (b *shutdownTestBackend) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	sizeVal, ok := b.files.Load(options.Name)
	if !ok {
		return nil, syscall.ENOENT
	}
	h := handlemap.NewHandle(options.Name)
	h.Size = sizeVal.(int64)
	return h, nil
}

func (b *shutdownTestBackend) WriteFile(options *internal.WriteFileOptions) (int, error) {
	b.enterOnce.Do(func() { close(b.writeEntered) })
	<-b.writeGate
	end := options.Offset + int64(len(options.Data))
	b.files.Store(options.Handle.Path, end)
	options.Handle.Flags.Set(handlemap.HandleFlagDirty)
	return len(options.Data), nil
}

func (b *shutdownTestBackend) FlushFile(_ internal.FlushFileOptions) error {
	b.flushes.Add(1)
	return nil
}

func (b *shutdownTestBackend) ReleaseFile(_ internal.ReleaseFileOptions) error {
	b.releases.Add(1)
	return nil
}

func waitForUnmount(mountDir string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile("/proc/mounts")
		if !strings.Contains(string(data), mountDir) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

type shutdownIntegrationSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *shutdownIntegrationSuite) SetupSuite() {
	if err := log.SetDefaultLogger("silent", common.LogConfig{}); err != nil {
		s.T().Fatal(err)
	}
	s.T().Logf("libfuse %s", libfuseVersion())
}

func (s *shutdownIntegrationSuite) SetupTest() {
	s.assert = assert.New(s.T())
	handlemap.GetHandles().Range(func(key, _ any) bool {
		handlemap.Delete(key.(handlemap.HandleID))
		return true
	})
}

func trackUnmountAttempts(lf *Libfuse) *atomic.Int32 {
	var attempts atomic.Int32
	lf.unmountFn = func(mountPath string, lazy bool) error {
		attempts.Add(1)
		return common.UnmountFuse(mountPath, lazy)
	}
	return &attempts
}

// TestIdleMountCancelsCleanly verifies that cancelling ctx on an idle mount unmounts it cleanly,
// and that Libfuse.Start returns nil without ending the FUSE session.
func (s *shutdownIntegrationSuite) TestIdleMountCancelsCleanly() {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "")
	h.start(s.T())
	defer h.stop(s.T())

	h.cancel()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not return within 5s after ctx cancel (libfuse %s)", libfuseVersion())
	}

	s.assert.Nil(h.startErr.Load())
	s.assert.False(h.lf.forcedShutdown.Load())
	s.assert.True(waitForUnmount(h.MountDir, 2*time.Second), "mountpoint should be unmounted")
}

// TestBusyMountDrainsWhenHandleClosesWithinTimeout verifies that when an open file keeps the mount
// busy at ctx cancel time, shutdown retries the unmount until the writer flushes and closes the
// file, without ending the FUSE session or losing writes.
func (s *shutdownIntegrationSuite) TestBusyMountDrainsWhenHandleClosesWithinTimeout() {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "libfuse:\n  direct-io: true\n")
	h.lf.shutdownTimeout = 5 * time.Second
	h.lf.shutdownPoll = 25 * time.Millisecond
	attempts := trackUnmountAttempts(h.lf)
	h.start(s.T())
	defer h.stop(s.T())

	f, err := os.OpenFile(filepath.Join(h.MountDir, "active.txt"), os.O_CREATE|os.O_RDWR, 0644)
	s.Require().NoError(err)
	defer func() { _ = f.Close() }()

	// Cancel ctx while f is open (mount is EBUSY) and wait until shutdown retries the unmount.
	h.cancel()
	s.Require().Eventually(func() bool {
		return attempts.Load() >= 2
	}, 2*time.Second, 10*time.Millisecond)

	_, err = f.WriteString("graceful-payload")
	s.assert.NoError(err)
	s.assert.NoError(f.Close())

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not exit after open file closed (libfuse %s)", libfuseVersion())
	}

	s.assert.Nil(h.startErr.Load())
	s.assert.False(h.lf.forcedShutdown.Load(), "mount should drain cleanly without ending the FUSE session")
	s.assert.GreaterOrEqual(backend.flushes.Load(), int32(1))
	s.assert.Equal(int32(1), backend.releases.Load())
	s.assert.True(waitForUnmount(h.MountDir, 2*time.Second))
}

// TestInFlightWriteCompletesDuringDrain verifies that cancelling ctx while a synchronous
// write is blocked in the backend waits for the write and close to complete cleanly.
func (s *shutdownIntegrationSuite) TestInFlightWriteCompletesDuringDrain() {
	backend := newShutdownTestBackend()

	h := newIntegrationHarness(s.T(), backend, "libfuse:\n  direct-io: true\n")
	h.lf.shutdownTimeout = 5 * time.Second
	h.lf.shutdownPoll = 25 * time.Millisecond
	attempts := trackUnmountAttempts(h.lf)
	h.start(s.T())
	defer h.stop(s.T())

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- os.WriteFile(filepath.Join(h.MountDir, "inflight.txt"), []byte("inflight-data"), 0644)
	}()

	select {
	case <-backend.writeEntered:
	case <-time.After(5 * time.Second):
		s.T().Fatal("write never reached backend")
	}

	// Cancel ctx while WriteFile is blocked on a FUSE worker thread, wait until
	// the first unmount hits EBUSY, then release the backend write.
	h.cancel()
	s.Require().Eventually(func() bool {
		return attempts.Load() >= 1
	}, 2*time.Second, 10*time.Millisecond)
	close(backend.writeGate)

	select {
	case err := <-writeDone:
		s.assert.NoError(err)
	case <-time.After(5 * time.Second):
		s.T().Fatal("in-flight WriteFile did not complete")
	}

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not return after in-flight write finished (libfuse %s)", libfuseVersion())
	}

	s.assert.Nil(h.startErr.Load())
	s.assert.False(h.lf.forcedShutdown.Load())
	s.assert.Equal(int32(1), backend.releases.Load())
}

// TestBusyMountTimeoutForcesGracefulExit verifies with every libfuse version (3.10–3.18) that when a
// file stays open past shutdownTimeout, shutdown ends the FUSE session: fuse_exit and statfs probes
// make fuse_main return, libfuse detaches the mountpoint, and the remaining handles are cleaned up.
func (s *shutdownIntegrationSuite) TestBusyMountTimeoutForcesGracefulExit() {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "libfuse:\n  direct-io: true\n")
	h.lf.shutdownTimeout = 200 * time.Millisecond
	h.lf.shutdownPoll = 50 * time.Millisecond
	h.start(s.T())
	defer h.stop(s.T())

	f, err := os.OpenFile(filepath.Join(h.MountDir, "lingering.txt"), os.O_CREATE|os.O_RDWR, 0644)
	s.Require().NoError(err)
	defer func() { _ = f.Close() }()

	s.Require().Positive(countOpenHandles())

	// Keep f open past shutdownTimeout.
	h.cancel()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Ending the FUSE session of a busy mount hung on libfuse %s", libfuseVersion())
	}

	s.assert.Nil(h.startErr.Load())
	s.assert.True(h.lf.forcedShutdown.Load())
	s.assert.Equal(0, countOpenHandles(), "remaining unclosed handles must be cleaned from handlemap")
	s.assert.True(waitForUnmount(h.MountDir, 2*time.Second), "mountpoint should be lazily detached by fuse_unmount")

	_ = f.Close()
}

// TestBusyMountForceShutdownEscalatesImmediately verifies that ForceShutdownDone(ctx)
// (used for a second SIGTERM/SIGINT) skips the busy-mount drain timeout immediately.
func (s *shutdownIntegrationSuite) TestBusyMountForceShutdownEscalatesImmediately() {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "libfuse:\n  direct-io: true\n")
	forceCtx, force := common.WithForceShutdown(context.Background())
	ctx, cancel := context.WithCancel(forceCtx)
	h.ctx = ctx
	h.cancel = cancel
	h.lf.shutdownTimeout = 30 * time.Second
	h.lf.shutdownPoll = 50 * time.Millisecond
	attempts := trackUnmountAttempts(h.lf)
	h.start(s.T())
	defer h.stop(s.T())

	f, err := os.OpenFile(filepath.Join(h.MountDir, "stuck.txt"), os.O_CREATE|os.O_RDWR, 0644)
	s.Require().NoError(err)
	defer func() { _ = f.Close() }()

	start := time.Now()
	h.cancel()
	s.Require().Eventually(func() bool {
		return attempts.Load() >= 1
	}, 2*time.Second, 10*time.Millisecond)
	force()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("forced escalation hung on libfuse %s", libfuseVersion())
	}

	s.assert.Less(time.Since(start), 3*time.Second, "force escalation must not wait for 30s drain timeout")
	s.assert.Nil(h.startErr.Load())
	s.assert.True(h.lf.forcedShutdown.Load())
	s.assert.Equal(0, countOpenHandles())

	_ = f.Close()
}

// TestUnmountedMountHeldElsewhereExits verifies that when another mount keeps the FUSE connection
// after the mountpoint is unmounted, as a bind mount or a copy in another mount namespace does,
// shutdown ends the connection after shutdownTimeout, so that Libfuse.Start returns with every
// libfuse version, also for a mountpoint given through a symlink. An open directory stands in for
// the other mount: the unmount detaches the mountpoint lazily, which leaves the connection to the
// open directory, and reports success.
func (s *shutdownIntegrationSuite) TestUnmountedMountHeldElsewhereExits() {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "")
	h.lf.shutdownTimeout = 100 * time.Millisecond
	h.lf.unmountFn = func(mountPath string, _ bool) error {
		err := common.UnmountFuse(mountPath, true)
		s.assert.NoError(err, "shutdown must unmount the path that libfuse mounted")
		return err
	}
	// Mount through a symlink: libfuse mounts at the path with symlinks resolved, which shutdown must
	// unmount, as fusermount3 doesn't resolve the last component, and find in mountinfo to reach the
	// FUSE connection through fusectl.
	link := filepath.Join(s.T().TempDir(), "mountpoint")
	s.Require().NoError(os.Symlink(h.MountDir, link))
	h.lf.mountPath = link
	h.start(s.T())
	defer h.stop(s.T())

	holder, err := os.Open(h.MountDir)
	s.Require().NoError(err)
	defer func() { _ = holder.Close() }()

	h.cancel()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not return while another mount kept the FUSE connection (libfuse %s)", libfuseVersion())
	}

	s.assert.Nil(h.startErr.Load())
	s.assert.True(h.lf.forcedShutdown.Load())
	s.assert.Equal(0, countOpenHandles(), "the directory handle of the other mount must be cleaned up")
	_, err = holder.Readdirnames(1)
	s.assert.Error(err, "the connection must end with the FUSE session")
}

// detachDuringDrain starts a mount with an open directory, cancels it, and lazily detaches the
// mountpoint from outside blobfuse2 once the busy-mount drain is polling, as fusermount3 -uz does.
// A directory has no dirty state that the kernel could write back, so no request reaches the FUSE
// loop on its own.
func (s *shutdownIntegrationSuite) detachDuringDrain(shutdownTimeout time.Duration) (*integrationHarness, *os.File) {
	backend := newShutdownTestBackend()
	close(backend.writeGate)

	h := newIntegrationHarness(s.T(), backend, "libfuse:\n  direct-io: true\n")
	h.lf.shutdownTimeout = shutdownTimeout
	h.lf.shutdownPoll = 25 * time.Millisecond
	attempts := trackUnmountAttempts(h.lf)
	h.start(s.T())

	f, err := os.Open(h.MountDir)
	s.Require().NoError(err)

	h.cancel()
	s.Require().Eventually(func() bool {
		return attempts.Load() >= 2
	}, 2*time.Second, 10*time.Millisecond)
	s.Require().NoError(common.UnmountFuse(h.MountDir, true))
	return h, f
}

// TestDetachedBusyMountDrainsWhenClosed verifies that when the mountpoint is detached from
// outside blobfuse2 during the busy-mount drain, the drain goes on for the files opened through it,
// which still work, and the mount ends cleanly once they close.
func (s *shutdownIntegrationSuite) TestDetachedBusyMountDrainsWhenClosed() {
	h, f := s.detachDuringDrain(5 * time.Second)
	defer h.stop(s.T())
	defer func() { _ = f.Close() }()

	select {
	case <-h.done:
		s.T().Fatalf("Libfuse.Start returned while an open directory kept the detached mount (libfuse %s)", libfuseVersion())
	case <-time.After(200 * time.Millisecond):
	}
	_, err := f.Readdirnames(-1)
	s.assert.NoError(err)
	s.assert.NoError(f.Close())

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not return after the directory closed (libfuse %s)", libfuseVersion())
	}
	s.assert.Nil(h.startErr.Load())
	s.assert.False(h.lf.forcedShutdown.Load())
}

// TestDetachedBusyMountExitsAfterDrainTimeout verifies that when a directory opened through a
// mountpoint that was detached from outside blobfuse2 stays open past shutdownTimeout, shutdown ends the FUSE
// connection, so that Libfuse.Start returns with every libfuse version, although no probe of the
// mountpoint can reach the FUSE loop.
func (s *shutdownIntegrationSuite) TestDetachedBusyMountExitsAfterDrainTimeout() {
	h, f := s.detachDuringDrain(200 * time.Millisecond)
	defer h.stop(s.T())
	defer func() { _ = f.Close() }()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		s.T().Fatalf("Libfuse.Start did not return while an open directory kept the detached mount (libfuse %s)", libfuseVersion())
	}
	s.assert.Nil(h.startErr.Load())
	s.assert.True(h.lf.forcedShutdown.Load())
	s.assert.Equal(0, countOpenHandles(), "the handle of the open directory must be cleaned up")
	_, err := f.Readdirnames(-1)
	s.assert.Error(err, "the connection must end with the FUSE session")
}

func TestShutdownIntegration(t *testing.T) {
	suite.Run(t, new(shutdownIntegrationSuite))
}
