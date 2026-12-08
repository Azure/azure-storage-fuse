// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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
)

type fileCacheRootTestSuite struct {
	suite.Suite
	assert  *assert.Assertions
	fc      *FileCache
	hooks   *cacheCopyHooks
	storage string
	stopped bool
}

func (suite *fileCacheRootTestSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
	suite.stopped = false
	suite.Require().NoError(log.SetDefaultLogger("silent", common.LogConfig{}))
	base := suite.T().TempDir()
	suite.storage = filepath.Join(base, "storage")
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  timeout-sec: 120\nloopbackfs:\n  path: %s\n", filepath.Join(base, "cache"), suite.storage)
	config.ResetConfig()
	suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))
	next := loopback.NewLoopbackFSComponent()
	suite.Require().NoError(next.Configure(true))
	suite.fc = NewFileCacheComponent().(*FileCache)
	suite.hooks = &cacheCopyHooks{Component: next}
	suite.fc.SetNextComponent(suite.hooks)
	suite.Require().NoError(suite.fc.Configure(true))
	suite.Require().NoError(suite.fc.Start(context.Background()))
}

func (suite *fileCacheRootTestSuite) TearDownTest() {
	if !suite.stopped {
		suite.NoError(suite.fc.Stop())
	}
	config.ResetConfig()
}

func (suite *fileCacheRootTestSuite) outsideMarker() (string, []byte) {
	path := filepath.Join(suite.T().TempDir(), "marker")
	data := []byte("outside file must remain intact")
	suite.Require().NoError(os.WriteFile(path, data, 0600))
	return path, data
}

func (suite *fileCacheRootTestSuite) assertMarker(path string, original []byte) {
	data, err := os.ReadFile(path)
	suite.Require().NoError(err)
	suite.Equal(sha256.Sum256(original), sha256.Sum256(data))
	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(os.FileMode(0600), info.Mode().Perm())
}

func (suite *fileCacheRootTestSuite) TestConfigureRejectsSymlinkRoots() {
	base := suite.T().TempDir()
	target := filepath.Join(base, "target")
	suite.Require().NoError(os.Mkdir(target, 0700))
	link := filepath.Join(base, "link")
	suite.Require().NoError(os.Symlink(target, link))
	for _, path := range []string{link, filepath.Join(link, "child")} {
		cfg := fmt.Sprintf("file_cache:\n  path: %s\n  allow-non-empty-temp: true\n", path)
		suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))
		fc := NewFileCacheComponent().(*FileCache)
		suite.Error(fc.Configure(true))
	}
	suite.NoDirExists(filepath.Join(target, "child"))
}

func (suite *fileCacheRootTestSuite) TestSymlinkEntriesCannotRedirectOperations() {
	victim, original := suite.outsideMarker()
	suite.Require().NoError(os.Symlink(victim, filepath.Join(suite.fc.tmpPath, "leaf")))
	suite.Require().NoError(os.Symlink(filepath.Dir(victim), filepath.Join(suite.fc.tmpPath, "dir")))
	for _, name := range []string{"leaf", "dir/marker"} {
		h, err := suite.fc.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0600})
		suite.Error(err)
		suite.Nil(h)
		h, err = suite.fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDWR | os.O_TRUNC})
		suite.Error(err)
		suite.Nil(h)
		suite.Error(suite.fc.TruncateFile(internal.TruncateFileOptions{Name: name, NewSize: 0}))
		suite.Error(suite.fc.Chmod(internal.ChmodOptions{Name: name, Mode: 0777}))
		suite.Error(suite.fc.Chown(internal.ChownOptions{Name: name, Owner: os.Geteuid(), Group: os.Getegid()}))
		suite.Error(suite.fc.RenameFile(internal.RenameFileOptions{Src: name, Dst: "renamed"}))
		suite.True(suite.fc.policy.(*lruPolicy).deleteItem(filepath.Join(suite.fc.tmpPath, name)))
	}
	_, err := suite.fc.ReadDir(internal.ReadDirOptions{Name: "dir"})
	suite.NoError(err) // The backend directory listing remains authoritative.
	suite.False(suite.fc.IsDirEmpty(internal.IsDirEmptyOptions{Name: "dir"}))
	suite.fc.invalidateDirectory("dir")
	suite.assertMarker(victim, original)
}

type cacheCopyHooks struct {
	internal.Component
	download func(internal.CopyToFileOptions) error
	upload   func(internal.CopyFromFileOptions) error
}

func (h *cacheCopyHooks) CopyToFile(options internal.CopyToFileOptions) error {
	if h.download != nil {
		return h.download(options)
	}
	return h.Component.CopyToFile(options)
}

func (h *cacheCopyHooks) CopyFromFile(options internal.CopyFromFileOptions) error {
	if h.upload != nil {
		return h.upload(options)
	}
	return h.Component.CopyFromFile(options)
}

func (suite *fileCacheRootTestSuite) TestDownloadSwapCannotRedirectReopenOrMetadata() {
	victim, original := suite.outsideMarker()
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.storage, "file"), []byte("remote"), 0600))
	path := filepath.Join(suite.fc.tmpPath, "file")
	suite.hooks.download = func(options internal.CopyToFileOptions) error {
		if _, err := options.File.Write([]byte("remote")); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Symlink(victim, path)
	}
	h, err := suite.fc.OpenFile(internal.OpenFileOptions{Name: "file", Flags: os.O_RDWR, Mode: 0600})
	suite.Error(err)
	suite.Nil(h)
	suite.assertMarker(victim, original)
}

func (suite *fileCacheRootTestSuite) TestFlushRejectsReplacedEntry() {
	victim, original := suite.outsideMarker()
	h, err := suite.fc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0600})
	suite.Require().NoError(err)
	suite.Require().NoError(os.Remove(filepath.Join(suite.fc.tmpPath, "file")))
	suite.Require().NoError(os.Symlink(victim, filepath.Join(suite.fc.tmpPath, "file")))
	suite.Error(suite.fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	suite.assertMarker(victim, original)
}

func (suite *fileCacheRootTestSuite) TestUploadUsesOpenedDescriptorAfterSwap() {
	victim, original := suite.outsideMarker()
	h, err := suite.fc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0600})
	suite.Require().NoError(err)
	_, err = suite.fc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("cached")})
	suite.Require().NoError(err)
	var uploaded []byte
	suite.hooks.upload = func(options internal.CopyFromFileOptions) error {
		if err := os.Remove(filepath.Join(suite.fc.tmpPath, "file")); err != nil {
			return err
		}
		if err := os.Symlink(victim, filepath.Join(suite.fc.tmpPath, "file")); err != nil {
			return err
		}
		var err error
		uploaded, err = io.ReadAll(options.File)
		return err
	}
	suite.NoError(suite.fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	suite.Equal("cached", string(uploaded))
	suite.assertMarker(victim, original)
}

func (suite *fileCacheRootTestSuite) TestStopCleansPinnedRoot() {
	victim, original := suite.outsideMarker()
	path := suite.fc.tmpPath
	suite.Require().NoError(os.WriteFile(filepath.Join(path, "cached"), nil, 0600))
	suite.Require().NoError(os.Rename(path, path+"-pinned"))
	suite.Require().NoError(os.Symlink(filepath.Dir(victim), path))
	suite.NoError(suite.fc.Stop())
	suite.stopped = true
	entries, err := os.ReadDir(path + "-pinned")
	suite.Require().NoError(err)
	suite.Empty(entries)
	suite.assertMarker(victim, original)
}

func (suite *fileCacheRootTestSuite) waitForStopGate() {
	suite.Require().Eventually(func() bool {
		suite.fc.closeMu.Lock()
		defer suite.fc.closeMu.Unlock()
		return suite.fc.stopping
	}, 5*time.Second, time.Millisecond)
}

func (suite *fileCacheRootTestSuite) TestReleaseDrainsBeforeStopAndLateReleaseClosesHandle() {
	h, err := suite.fc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0600})
	suite.Require().NoError(err)
	late, err := suite.fc.CreateFile(internal.CreateFileOptions{Name: "late", Mode: 0600})
	suite.Require().NoError(err)
	entered, proceed := make(chan struct{}), make(chan struct{})
	suite.hooks.upload = func(internal.CopyFromFileOptions) error {
		close(entered)
		<-proceed
		return nil
	}
	released, stopped := make(chan error, 1), make(chan error, 1)
	go func() { released <- suite.fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}) }()
	<-entered
	go func() { stopped <- suite.fc.Stop() }()
	suite.waitForStopGate()
	_, err = suite.fc.root.Stat(".")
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
	suite.ErrorIs(suite.fc.ReleaseFile(internal.ReleaseFileOptions{Handle: late}), syscall.EBADF)
	_, err = late.GetFileObject().Stat()
	suite.Error(err)
}

type blockedPurgePolicy struct {
	cachePolicy
	entered chan struct{}
	proceed chan struct{}
}

func (p *blockedPurgePolicy) CachePurge(name string) {
	close(p.entered)
	<-p.proceed
	p.cachePolicy.CachePurge(name)
}

func (suite *fileCacheRootTestSuite) checkInvalidationDrains(rename bool) {
	suite.Require().NoError(os.Mkdir(filepath.Join(suite.fc.tmpPath, "dir"), 0700))
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fc.tmpPath, "dir", "file"), nil, 0600))
	p := &blockedPurgePolicy{
		cachePolicy: suite.fc.policy,
		entered:     make(chan struct{}),
		proceed:     make(chan struct{}),
	}
	suite.fc.policy = p
	// No backend directory is needed: DeleteDir still invalidates after ENOENT.
	if rename {
		suite.Require().NoError(os.Mkdir(filepath.Join(suite.storage, "dir"), 0700))
		suite.Require().NoError(suite.fc.RenameDir(internal.RenameDirOptions{Src: "dir", Dst: "renamed"}))
	} else {
		_ = suite.fc.DeleteDir(internal.DeleteDirOptions{Name: "dir"})
	}
	<-p.entered
	stopped := make(chan error, 1)
	go func() { stopped <- suite.fc.Stop() }()
	suite.waitForStopGate()
	_, err := suite.fc.root.Stat(".")
	suite.NoError(err)
	select {
	case <-stopped:
		suite.FailNow("Stop returned during directory invalidation")
	default:
	}
	close(p.proceed)
	suite.NoError(<-stopped)
	suite.stopped = true
}

func (suite *fileCacheRootTestSuite) TestDeleteDirInvalidationDrainsBeforeStop() {
	suite.checkInvalidationDrains(false)
}

func (suite *fileCacheRootTestSuite) TestRenameDirInvalidationDrainsBeforeStop() {
	suite.checkInvalidationDrains(true)
}

func TestFileCacheRootTestSuite(t *testing.T) {
	suite.Run(t, new(fileCacheRootTestSuite))
}
