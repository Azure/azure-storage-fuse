// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package xload

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/attr_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type xloadTestSuite struct {
	suite.Suite
	assert            *assert.Assertions
	xload             *Xload
	loopback          internal.Component
	local_path        string
	fake_storage_path string
}

// var home_dir, _ = os.UserHomeDir()

func newLoopbackFS() internal.Component {
	loopback := loopback.NewLoopbackFSComponent()
	_ = loopback.Configure(true)

	return loopback
}

func newTestXload(next internal.Component) (*Xload, error) {
	xload := NewXloadComponent()
	xload.SetNextComponent(next)
	err := xload.Configure(true)
	if err != nil {
		return nil, err
	}

	return xload.(*Xload), nil
}

func (suite *xloadTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	rand := randomString(8)
	suite.local_path = filepath.Join("/tmp/", "xload_"+rand)
	suite.fake_storage_path = filepath.Join("/tmp/", "fake_storage_"+rand)
	defaultConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, suite.fake_storage_path)
	log.Debug("%s", defaultConfig)

	// Delete the temp directories created
	os.RemoveAll(suite.local_path)
	os.RemoveAll(suite.fake_storage_path)
	err = suite.setupTestHelper(defaultConfig, false)
	suite.assert.NoError(err)
}

func (suite *xloadTestSuite) setupTestHelper(configuration string, startComponents bool) error {
	suite.assert = assert.New(suite.T())

	var err error
	err = config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	suite.loopback = newLoopbackFS()
	suite.xload, err = newTestXload(suite.loopback)
	if err != nil {
		return err
	}

	if startComponents {
		err = suite.loopback.Start(context.Background())
		if err != nil {
			return err
		}
		err := suite.xload.Start(context.Background())
		if err != nil {
			return err
		}
	}

	return nil
}

func (suite *xloadTestSuite) cleanupTest(stopComp bool) {
	config.ResetConfig()
	if stopComp {
		err := suite.loopback.Stop()
		suite.assert.NoError(err)

		err = suite.xload.Stop()
		suite.assert.NoError(err)
	}

	// Delete the temp directories created
	os.RemoveAll(suite.local_path)
	os.RemoveAll(suite.fake_storage_path)
}

func (suite *xloadTestSuite) TestConfigEmpty() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated
	emptyConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, suite.fake_storage_path)
	err := suite.setupTestHelper(emptyConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)

	suite.assert.Equal(compName, suite.xload.Name())
	suite.assert.Equal(suite.xload.path, suite.local_path)
	suite.assert.Equal(suite.xload.blockSize, uint64(defaultBlockSize*float64(MB)))
	suite.assert.Equal(suite.xload.mode, EMode.PRELOAD())
	suite.assert.False(suite.xload.exportProgress)
	suite.assert.Equal(common.DefaultFilePermissionBits, suite.xload.defaultPermission)
	suite.assert.NotEqual(uint32(0), suite.xload.workerCount)
	suite.assert.Nil(suite.xload.blockPool)
	suite.assert.Nil(suite.xload.statsMgr)
	suite.assert.NotNil(suite.xload.fileLocks)
	suite.assert.Empty(suite.xload.comps)
}

func (suite *xloadTestSuite) TestConfigNotReadOnly() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated
	testConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s", suite.local_path, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "should be used in only in read-only mode")
}

func (suite *xloadTestSuite) TestConfigBlockSize() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	blockSize := (float64)(5.5)
	testConfig := fmt.Sprintf("xload:\n  path: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)
	suite.assert.Equal(suite.xload.path, suite.local_path)
	suite.assert.Equal(suite.xload.blockSize, uint64(blockSize*float64(MB)))
}

func (suite *xloadTestSuite) TestConfigBlockSizeInCLI() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	blockSize := 4.8
	testConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, suite.fake_storage_path)
	err := config.ReadConfigFromReader(strings.NewReader(testConfig))
	suite.assert.NoError(err)

	config.Set("stream.block-size-mb", fmt.Sprintf("%v", blockSize))

	xload := (NewXloadComponent()).(*Xload)
	err = xload.Configure(true)
	suite.assert.NoError(err)
	suite.assert.Equal(xload.path, suite.local_path)
	suite.assert.Equal(xload.blockSize, uint64(blockSize*float64(MB)))
}

func (suite *xloadTestSuite) TestConfigNoPath() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	blockSize := (float64)(5.5)
	testConfig := fmt.Sprintf("xload:\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "path not given")
}

func (suite *xloadTestSuite) TestConfigPathInCLI() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	blockSize := (float64)(4)
	testConfig := fmt.Sprintf("xload:\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", blockSize, suite.fake_storage_path)
	err := config.ReadConfigFromReader(strings.NewReader(testConfig))
	suite.assert.NoError(err)

	config.Set("file_cache.path", suite.local_path)

	xload := (NewXloadComponent()).(*Xload)
	err = xload.Configure(true)
	suite.assert.NoError(err)
	suite.assert.Equal(xload.path, suite.local_path)
	suite.assert.Equal(xload.blockSize, uint64(blockSize*float64(MB)))
}

func (suite *xloadTestSuite) TestConfigPathSameAsMountPath() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	testConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, suite.fake_storage_path)
	err := config.ReadConfigFromReader(strings.NewReader(testConfig))
	suite.assert.NoError(err)

	config.Set("mount-path", suite.local_path)

	xload := (NewXloadComponent()).(*Xload)
	err = xload.Configure(true)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "xload path is same as mount path")
}

func (suite *xloadTestSuite) TestConfigPathNotEmpty() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	// create file in local path
	err := os.Mkdir(suite.local_path, 0755)
	suite.assert.NoError(err)
	_, err = os.Create(filepath.Join(suite.local_path, "testFile"))
	suite.assert.NoError(err)

	testConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, suite.fake_storage_path)
	err = suite.setupTestHelper(testConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "temp directory not empty")
}

func (suite *xloadTestSuite) TestConfigMode() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	modes := []struct {
		val  string
		mode Mode
	}{
		{val: "preload", mode: EMode.PRELOAD()},
		{val: "upload", mode: EMode.UPLOAD()},
		{val: "sync", mode: EMode.SYNC()},
		{val: "PRELOAD", mode: EMode.PRELOAD()},
		{val: "UpLoad", mode: EMode.UPLOAD()},
		{val: "sYNC", mode: EMode.SYNC()},
		{val: "invalid_mode", mode: EMode.INVALID_MODE()},
		{val: "Invalid_MODE", mode: EMode.INVALID_MODE()},
		{val: "invalid", mode: EMode.INVALID_MODE()},
		{val: "RANDOM", mode: EMode.INVALID_MODE()},
	}

	for i, m := range modes {
		testConfig := fmt.Sprintf("xload:\n  path: %s\n  mode: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, m.val, suite.fake_storage_path)
		err := suite.setupTestHelper(testConfig, false)
		if i < len(modes)-4 {
			suite.assert.NoError(err)
			suite.assert.Equal(suite.xload.path, suite.local_path)
			suite.assert.Equal(suite.xload.mode, m.mode)
		} else {
			suite.assert.Error(err)
		}
	}
}

func (suite *xloadTestSuite) TestConfigAllowOther() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	testConfig := fmt.Sprintf("xload:\n  path: %s\n\nloopbackfs:\n  path: %s\n\nread-only: true\n\nallow-other: true", suite.local_path, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, false) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)
	suite.assert.Equal(common.DefaultAllowOtherPermissionBits, suite.xload.defaultPermission)
}

func (suite *xloadTestSuite) TestUnsupportedModes() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	modes := []string{"upload", "sync", "invalid_mode"}
	blockSize := float64(0.001)
	for _, m := range modes {
		testConfig := fmt.Sprintf("xload:\n  path: %s\n  mode: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, m, blockSize, suite.fake_storage_path)
		err := suite.setupTestHelper(testConfig, true)
		suite.assert.Error(err)
	}

	testConfig := fmt.Sprintf("xload:\n  path: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, false)
	suite.assert.NoError(err)

	suite.xload.mode = EMode.INVALID_MODE()
	err = suite.xload.Start(context.Background())
	suite.assert.Error(err)
}

func (suite *xloadTestSuite) TestPriority() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	xl := &Xload{}
	suite.assert.Equal(xl.Priority(), internal.EComponentPriority.LevelMid())
}

func (suite *xloadTestSuite) TestBlockPoolError() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	xl := &Xload{}
	err := xl.Start(context.Background())
	suite.assert.Error(err)
}

func (suite *xloadTestSuite) TestXComponentDefault() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	type testCmp struct {
		XBase
	}

	t := &testCmp{}

	err := t.Schedule(nil)
	suite.assert.NoError(err)

	n, err := t.Process(nil)
	suite.assert.NoError(err)
	suite.assert.Equal(0, n)
}

func (suite *xloadTestSuite) TestCreateDownloader() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	xl := &Xload{}
	err := xl.createDownloader()
	suite.assert.ErrorIs(err, os.ErrNotExist)
	suite.assert.Empty(xl.comps)
	suite.assert.Nil(xl.root)

	suite.assert.NoError(os.MkdirAll(suite.local_path, 0777))
	xl.path = suite.local_path
	err = xl.createDownloader()
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "invalid parameters sent to create remote lister")
	suite.assert.Empty(xl.comps)
	suite.assert.Nil(xl.root)

	xl.workerCount = 4
	xl.SetNextComponent(xl)
	xl.statsMgr = &StatsManager{}
	err = xl.createDownloader()
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "invalid parameters sent to create download splitter")
	suite.assert.Empty(xl.comps)

	xl.blockPool = &BlockPool{}
	xl.fileLocks = common.NewLockMap()
	err = xl.createDownloader()
	suite.assert.NoError(err)
	suite.assert.Len(xl.comps, 3)
	suite.assert.NotNil(xl.root)
	suite.assert.NoError(xl.root.Close())
}

func (suite *xloadTestSuite) TestCreateChain() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated
	suite.assert.NoError(os.MkdirAll(suite.local_path, 0777))

	xl := &Xload{
		path:        suite.local_path,
		statsMgr:    &StatsManager{},
		blockPool:   &BlockPool{},
		fileLocks:   common.NewLockMap(),
		workerCount: 4,
	}
	xl.SetNextComponent(xl)

	err := xl.createChain()
	suite.assert.Error(err)

	err = xl.startComponents()
	suite.assert.Error(err)

	err = xl.createDownloader()
	suite.assert.NoError(err)
	suite.assert.Len(xl.comps, 3)

	err = xl.createChain()
	suite.assert.NoError(err)
	suite.assert.NotNil(xl.comps[0].GetNext())
	suite.assert.NotNil(xl.comps[1].GetNext())
	suite.assert.Nil(xl.comps[2].GetNext())
}

func (suite *xloadTestSuite) TestDownloadFileError() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated

	xl := &Xload{}
	err := xl.downloadFile("file0")
	suite.assert.Error(err)
}

func (suite *xloadTestSuite) TestDownloadFileGetAttrError() {
	defer suite.cleanupTest(false)
	suite.cleanupTest(false) // teardown the default xload generated
	suite.assert.NoError(os.MkdirAll(suite.local_path, 0777))

	xl := &Xload{
		path:        suite.local_path,
		statsMgr:    &StatsManager{},
		blockPool:   &BlockPool{},
		fileLocks:   common.NewLockMap(),
		workerCount: 4,
	}

	cfg := fmt.Sprintf("loopbackfs:\n  path: %s\n", suite.fake_storage_path)
	err := config.ReadConfigFromReader(strings.NewReader(cfg))
	suite.assert.NoError(err)
	loopback := newLoopbackFS()

	xl.SetNextComponent(loopback)

	err = xl.createDownloader()
	suite.assert.NoError(err)
	suite.assert.Len(xl.comps, 3)

	err = xl.createChain()
	suite.assert.NoError(err)

	err = xl.downloadFile("file0")
	suite.assert.Error(err)
}

func (suite *xloadTestSuite) TestXloadStartStop() {
	defer suite.cleanupTest(true)
	config.ResetConfig()

	createTestDirsAndFiles(suite.fake_storage_path, suite.assert)

	blockSize := (float64)(0.00001)
	testConfig := fmt.Sprintf("xload:\n  path: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, true) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)
	suite.assert.Equal(suite.xload.path, suite.local_path)
	suite.assert.Equal(suite.xload.blockSize, uint64(blockSize*float64(MB)))

	time.Sleep(5 * time.Second)

	validateMD5(suite.local_path, suite.fake_storage_path, suite.assert)
}

func (suite *xloadTestSuite) TestFlushPreservesAttrCache() {
	defer suite.cleanupTest(false)
	cachePath := suite.T().TempDir()
	cfg := fmt.Sprintf("read-only: true\nxload:\n  path: %s\nattr_cache:\n  timeout-sec: 60\n  no-cache-on-list: true\n", cachePath)
	suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))

	storage := internal.NewMockComponent(gomock.NewController(suite.T()))
	cache := attr_cache.NewAttrCacheComponent()
	cache.SetNextComponent(storage)
	suite.Require().NoError(cache.Configure(true))
	suite.Require().NoError(cache.Start(context.Background()))
	defer func() { suite.assert.NoError(cache.Stop()) }()
	xl, err := newTestXload(cache)
	suite.Require().NoError(err)
	defer xl.poolCancelFunc()

	data := []byte("read-only data")
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, "file"), data, 0600))
	xl.root, err = os.OpenRoot(cachePath)
	suite.Require().NoError(err)
	defer func() { suite.assert.NoError(xl.root.Close()) }()

	options := internal.GetAttrOptions{Name: "file"}
	attr := &internal.ObjAttr{Path: "file", Name: "file", Size: int64(len(data)), Mode: 0600}
	storage.EXPECT().GetAttr(options).Return(attr, nil)
	storage.EXPECT().FlushFile(gomock.Any()).Return(nil).AnyTimes()
	_, err = xl.GetAttr(options)
	suite.Require().NoError(err)
	handle, err := xl.OpenFile(internal.OpenFileOptions{Name: "file", Flags: os.O_RDONLY})
	suite.Require().NoError(err)
	defer handle.GetFileObject().Close()
	read, err := io.ReadAll(handle.GetFileObject())
	suite.Require().NoError(err)
	suite.assert.Equal(data, read)

	for range 2 {
		suite.Require().NoError(xl.FlushFile(internal.FlushFileOptions{Handle: handle}))
		cached, err := xl.GetAttr(options)
		suite.Require().NoError(err)
		suite.assert.Same(attr, cached)
	}
	suite.Require().NoError(xl.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	cached, err := xl.GetAttr(options)
	suite.Require().NoError(err)
	suite.assert.Same(attr, cached)
}

func (suite *xloadTestSuite) TestOpenFileAlreadyDownloaded() {
	defer suite.cleanupTest(true)
	config.ResetConfig()

	createTestDirsAndFiles(suite.fake_storage_path, suite.assert)

	blockSize := (float64)(0.00001)
	testConfig := fmt.Sprintf("xload:\n  path: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, true) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)
	suite.assert.Equal(suite.xload.path, suite.local_path)
	suite.assert.Equal(suite.xload.blockSize, uint64(blockSize*float64(MB)))

	time.Sleep(5 * time.Second)

	fh, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: "file_4"})
	suite.assert.NoError(err)
	suite.assert.NotNil(fh)
	suite.assert.Equal((int64)(36), fh.Size)

	err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh})
	suite.assert.NoError(err)

	fh2, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: "dir_0/file_3"})
	suite.assert.NoError(err)
	suite.assert.NotNil(fh2)
	suite.assert.Equal((int64)(27), fh2.Size)

	err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh2})
	suite.assert.NoError(err)

	validateMD5(suite.local_path, suite.fake_storage_path, suite.assert)
}

func (suite *xloadTestSuite) TestOpenFileWithDownload() {
	defer suite.cleanupTest(true)
	config.ResetConfig()

	blockSize := (float64)(0.00001)
	testConfig := fmt.Sprintf("xload:\n  path: %s\n  block-size-mb: %v\n\nloopbackfs:\n  path: %s\n\nread-only: true", suite.local_path, blockSize, suite.fake_storage_path)
	err := suite.setupTestHelper(testConfig, true) // setup a new xload with a custom config (teardown will occur after the test as usual)
	suite.assert.NoError(err)
	suite.assert.Equal(suite.xload.path, suite.local_path)
	suite.assert.Equal(suite.xload.blockSize, uint64(blockSize*float64(MB)))

	time.Sleep(5 * time.Second)

	createTestDirsAndFiles(suite.fake_storage_path, suite.assert)

	// open file error
	fh, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: "dir_1/file_0"})
	suite.assert.NoError(err)
	suite.assert.NotNil(fh)
	suite.assert.Equal((int64)(0), fh.Size)

	err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh})
	suite.assert.NoError(err)

	fh1, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: "file_4", Flags: os.O_RDONLY, Mode: common.DefaultFilePermissionBits})
	suite.assert.NoError(err)
	suite.assert.NotNil(fh1)
	suite.assert.Equal((int64)(36), fh1.Size)

	err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh1})
	suite.assert.NoError(err)

	// libfuse passes default-permission as the mode, which may include special bits such as sticky
	fh2, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: "dir_0/file_3", Flags: os.O_RDONLY, Mode: os.ModeSticky | 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(fh2)
	suite.assert.Equal((int64)(27), fh2.Size)

	err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh2})
	suite.assert.NoError(err)

	suite.validateMD5WithOpenFile(suite.local_path, suite.fake_storage_path)
}

func (suite *xloadTestSuite) validateMD5WithOpenFile(localPath string, remotePath string) {
	entries, err := os.ReadDir(remotePath)
	suite.assert.NoError(err)

	for _, entry := range entries {
		localFilePath := filepath.Join(localPath, entry.Name())
		remoteFilePath := filepath.Join(remotePath, entry.Name())

		if entry.IsDir() {
			suite.validateMD5WithOpenFile(localFilePath, remoteFilePath)
		} else {
			relPath := strings.TrimPrefix(localFilePath, suite.local_path+"/")
			fh, err := suite.xload.OpenFile(internal.OpenFileOptions{Name: relPath, Flags: os.O_RDONLY, Mode: common.DefaultFilePermissionBits})
			suite.assert.NoError(err)
			suite.assert.NotNil(fh)

			localMD5, err := computeMD5(localFilePath)
			suite.assert.NoError(err)

			remoteMD5, err := computeMD5(remoteFilePath)
			suite.assert.NoError(err)

			suite.assert.Equal(localMD5, remoteMD5)

			err = suite.xload.ReleaseFile(internal.ReleaseFileOptions{Handle: fh})
			suite.assert.NoError(err)
		}
	}
}

func TestXloadTestSuite(t *testing.T) {
	suite.Run(t, new(xloadTestSuite))
}
