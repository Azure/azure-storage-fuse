// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package block_cache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"golang.org/x/sys/unix"
)

type blockCacheRootTestSuite struct {
	suite.Suite
	assert  *assert.Assertions
	bc      *BlockCache
	hooks   *cacheStageHooks
	storage string
	stopped bool
}

type cacheStageHooks struct {
	internal.Component
	stage func(internal.StageDataOptions) error
}

func (h *cacheStageHooks) StageData(options internal.StageDataOptions) error {
	if h.stage != nil {
		return h.stage(options)
	}
	return h.Component.StageData(options)
}

func (suite *blockCacheRootTestSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
	suite.stopped = false
	suite.Require().NoError(log.SetDefaultLogger("silent", common.LogConfig{}))
	base := suite.T().TempDir()
	suite.storage = filepath.Join(base, "storage")
	cfg := fmt.Sprintf("block_cache:\n  path: %s\n  block-size-mb: 1\n  mem-size-mb: 8\n  prefetch: 0\n  parallelism: 2\n  disk-size-mb: 10\n  consistency: true\nloopbackfs:\n  path: %s\n", filepath.Join(base, "cache"), suite.storage)
	config.ResetConfig()
	suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))
	next := loopback.NewLoopbackFSComponent()
	suite.Require().NoError(next.Configure(true))
	suite.hooks = &cacheStageHooks{Component: next}
	suite.bc = NewBlockCacheComponent().(*BlockCache)
	suite.bc.SetNextComponent(suite.hooks)
	suite.Require().NoError(suite.bc.Configure(true))
	suite.Require().NoError(suite.bc.Start(context.Background()))
}

func (suite *blockCacheRootTestSuite) TearDownTest() {
	if !suite.stopped {
		suite.NoError(suite.bc.Stop())
	}
	suite.bc.blockPool.Terminate()
	config.ResetConfig()
}

func (suite *blockCacheRootTestSuite) outsideMarker() (string, []byte) {
	path := filepath.Join(suite.T().TempDir(), "marker")
	data := []byte("outside file must remain intact")
	suite.Require().NoError(os.WriteFile(path, data, 0600))
	return path, data
}

func (suite *blockCacheRootTestSuite) assertMarker(path string, original []byte) {
	data, err := os.ReadFile(path)
	suite.Require().NoError(err)
	suite.Equal(sha256.Sum256(original), sha256.Sum256(data))
}

func (suite *blockCacheRootTestSuite) TestConfigureRejectsSymlinkRoots() {
	target := suite.T().TempDir()
	link := filepath.Join(suite.T().TempDir(), "link")
	suite.Require().NoError(os.Symlink(target, link))
	for _, path := range []string{link, filepath.Join(link, "child")} {
		cfg := fmt.Sprintf("block_cache:\n  path: %s\n  block-size-mb: 1\n  mem-size-mb: 8\n  prefetch: 0\n", path)
		suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))
		bc := NewBlockCacheComponent().(*BlockCache)
		suite.Error(bc.Configure(true))
	}
	suite.NoDirExists(filepath.Join(target, "child"))
}

func (suite *blockCacheRootTestSuite) TestDiskWritesAndEvictionRejectSymlinkEntries() {
	victim, original := suite.outsideMarker()
	suite.Require().NoError(os.Symlink(victim, filepath.Join(suite.bc.tmpPath, "leaf::0")))
	suite.Require().NoError(os.Symlink(filepath.Dir(victim), filepath.Join(suite.bc.tmpPath, "dir")))
	suite.Error(suite.bc.writeDiskBlock("leaf::0", []byte("cached")))
	suite.Error(suite.bc.writeDiskBlock("dir/marker", []byte("cached")))
	suite.bc.diskEvict(&list.Element{Value: "dir/marker"})
	suite.bc.invalidateDirectory("dir")
	suite.assertMarker(victim, original)
}

func (suite *blockCacheRootTestSuite) TestUnsafeDiskEntryFallsBackWithoutHangingDownload() {
	victim, original := suite.outsideMarker()
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.storage, "file"), []byte("remote"), 0600))
	suite.Require().NoError(os.Symlink(victim, filepath.Join(suite.bc.tmpPath, "file::0")))
	h, err := suite.bc.OpenFile(internal.OpenFileOptions{Name: "file", Flags: os.O_RDONLY})
	suite.Require().NoError(err)
	data := make([]byte, 6)
	n, _ := suite.bc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: data})
	suite.Equal(6, n)
	suite.Equal("remote", string(data))
	suite.NoError(suite.bc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	suite.assertMarker(victim, original)
}

func (suite *blockCacheRootTestSuite) TestPinnedRootSurvivesReplacementAndStop() {
	victim, original := suite.outsideMarker()
	path := suite.bc.tmpPath
	suite.Require().NoError(os.Rename(path, path+"-pinned"))
	suite.Require().NoError(os.Symlink(filepath.Dir(victim), path))
	suite.NoError(suite.bc.writeDiskBlock("marker", []byte("cached")))
	suite.FileExists(filepath.Join(path+"-pinned", "marker"))
	suite.bc.diskEvict(&list.Element{Value: "marker"})
	suite.NoFileExists(filepath.Join(path+"-pinned", "marker"))
	suite.NoError(suite.bc.writeDiskBlock("another", []byte("cached")))
	suite.NoError(suite.bc.Stop())
	suite.stopped = true
	entries, err := os.ReadDir(path + "-pinned")
	suite.Require().NoError(err)
	suite.Empty(entries)
	suite.assertMarker(victim, original)
}

func (suite *blockCacheRootTestSuite) TestDiskWriteAndChecksumStayOnOpenedFileDuringSwaps() {
	victim, original := suite.outsideMarker()
	checksum := []byte("outside checksum")
	suite.Require().NoError(unix.Setxattr(victim, "user.md5sum", checksum, 0))
	path := filepath.Join(suite.bc.tmpPath, "file::0")
	parked := path + "-parked"
	suite.Require().NoError(os.WriteFile(path, nil, 0600))
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for range 200 {
			_ = os.Rename(path, parked)
			_ = os.Symlink(victim, path)
			_ = os.Remove(path)
			_ = os.Rename(parked, path)
		}
	})
	close(start)
	for range 200 {
		_ = suite.bc.writeDiskBlock("file::0", []byte("cached"))
	}
	wg.Wait()
	suite.assertMarker(victim, original)
	actual := make([]byte, len(checksum))
	_, err := unix.Getxattr(victim, "user.md5sum", actual)
	suite.Require().NoError(err)
	suite.Equal(checksum, actual)
}

func (suite *blockCacheRootTestSuite) TestBlockNamesAreLiteralDuringRenameAndDelete() {
	for _, name := range []string{"name[1]", "name1"} {
		suite.Require().NoError(os.WriteFile(filepath.Join(suite.storage, name), nil, 0600))
		suite.Require().NoError(suite.bc.writeDiskBlock(name+"::0", []byte(name)))
	}
	suite.NoError(suite.bc.RenameFile(internal.RenameFileOptions{Src: "name[1]", Dst: "renamed"}))
	suite.FileExists(filepath.Join(suite.bc.tmpPath, "renamed::0"))
	suite.FileExists(filepath.Join(suite.bc.tmpPath, "name1::0"))
	suite.NoError(suite.bc.DeleteFile(internal.DeleteFileOptions{Name: "renamed"}))
	suite.NoFileExists(filepath.Join(suite.bc.tmpPath, "renamed::0"))
	suite.FileExists(filepath.Join(suite.bc.tmpPath, "name1::0"))
}

func (suite *blockCacheRootTestSuite) checkReleaseDrains(lazy bool) {
	suite.bc.lazyWrite = lazy
	h, err := suite.bc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0600})
	suite.Require().NoError(err)
	_, err = suite.bc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("cached")})
	suite.Require().NoError(err)
	late, err := suite.bc.CreateFile(internal.CreateFileOptions{Name: "late", Mode: 0600})
	suite.Require().NoError(err)
	// A late release must also free prefetch buffers left queued at shutdown,
	// without waiting for a worker that has already stopped.
	block := suite.bc.blockPool.TryGet()
	suite.Require().NotNil(block)
	late.Buffers.Cooking.PushBack(block)
	entered, proceed := make(chan struct{}), make(chan struct{})
	suite.hooks.stage = func(options internal.StageDataOptions) error {
		close(entered)
		<-proceed
		return suite.hooks.Component.StageData(options)
	}
	released, stopped := make(chan error, 1), make(chan error, 1)
	go func() { released <- suite.bc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}) }()
	<-entered
	go func() { stopped <- suite.bc.Stop() }()
	suite.Require().Eventually(func() bool {
		suite.bc.closeMu.Lock()
		defer suite.bc.closeMu.Unlock()
		return suite.bc.stopping
	}, 5*time.Second, time.Millisecond)
	_, err = suite.bc.root.Stat(".")
	suite.NoError(err)
	select {
	case <-stopped:
		suite.FailNow("Stop returned during an admitted upload")
	default:
	}
	close(proceed)
	suite.NoError(<-released)
	suite.NoError(<-stopped)
	suite.stopped = true
	suite.ErrorIs(suite.bc.ReleaseFile(internal.ReleaseFileOptions{Handle: late}), syscall.EBADF)
	suite.Nil(late.Buffers.Cooking)
	suite.Nil(late.Buffers.Cooked)
}

func (suite *blockCacheRootTestSuite) TestSynchronousReleaseDrainsBeforeStop() {
	suite.checkReleaseDrains(false)
}

func (suite *blockCacheRootTestSuite) TestAsynchronousReleaseDrainsBeforeStop() {
	suite.checkReleaseDrains(true)
}

func TestBlockCacheRootTestSuite(t *testing.T) {
	suite.Run(t, new(blockCacheRootTestSuite))
}
