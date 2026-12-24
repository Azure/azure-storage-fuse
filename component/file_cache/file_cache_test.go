// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/attr_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/golang/mock/gomock"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type fileCacheTestSuite struct {
	suite.Suite
	assert            *assert.Assertions
	fileCache         *FileCache
	loopback          internal.Component
	cache_path        string
	fake_storage_path string
	configString      string
}

func newLoopbackFS() internal.Component {
	loopback := loopback.NewLoopbackFSComponent()
	_ = loopback.Configure(true)

	return loopback
}

func newTestFileCache(next internal.Component) *FileCache {
	fileCache := NewFileCacheComponent()
	fileCache.SetNextComponent(next)
	err := fileCache.Configure(true)
	if err != nil {
		panic("Unable to configure file cache.")
	}

	return fileCache.(*FileCache)
}

func (suite *fileCacheTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	base := suite.T().TempDir()
	suite.cache_path = filepath.Join(base, "file_cache")
	suite.fake_storage_path = filepath.Join(base, "fake_storage")
	defaultConfig := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 0\n\nloopbackfs:\n  path: %s", suite.cache_path, suite.fake_storage_path)
	log.Debug("%s", defaultConfig)

	suite.setupTestHelper(defaultConfig)
}

func (suite *fileCacheTestSuite) setupTestHelper(configuration string) {
	if suite.fileCache != nil {
		_ = suite.fileCache.Stop()
		suite.fileCache = nil
	}
	if suite.loopback != nil {
		_ = suite.loopback.Stop()
		suite.loopback = nil
	}

	suite.assert = assert.New(suite.T())
	suite.configString = configuration

	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	suite.loopback = newLoopbackFS()
	suite.fileCache = newTestFileCache(suite.loopback)
	err = suite.loopback.Start(context.Background())
	suite.assert.NoError(err)
	err = suite.fileCache.Start(context.Background())
	if err != nil {
		panic(fmt.Sprintf("Unable to start file cache [%s]", err.Error()))
	}
}

func (suite *fileCacheTestSuite) TearDownTest() {
	suite.cleanupTest()
}

func (suite *fileCacheTestSuite) cleanupTest() {
	if suite.loopback != nil {
		err := suite.loopback.Stop()
		suite.assert.NoError(err)
		suite.loopback = nil
	}
	if suite.fileCache != nil {
		err := suite.fileCache.Stop()
		if err != nil {
			panic(fmt.Sprintf("Unable to stop file cache [%s]", err.Error()))
		}
		suite.fileCache = nil
	}

	// Delete the temp directories created
	os.RemoveAll(suite.cache_path)
	os.RemoveAll(suite.fake_storage_path)
}

// Tests the default configuration of file cache
func (suite *fileCacheTestSuite) TestEmpty() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	emptyConfig := fmt.Sprintf("file_cache:\n  path: %s\n\n  offload-io: true\n\nloopbackfs:\n  path: %s", suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(emptyConfig) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal("lru", suite.fileCache.policy.Name())

	suite.assert.EqualValues(defaultMaxEviction, suite.fileCache.policy.(*lruPolicy).maxEviction)
	suite.assert.Equal(defaultMaxThreshold, int(suite.fileCache.policy.(*lruPolicy).highThreshold))
	suite.assert.Equal(defaultMinThreshold, int(suite.fileCache.policy.(*lruPolicy).lowThreshold))

	suite.assert.False(suite.fileCache.createEmptyFile)
	suite.assert.False(suite.fileCache.allowNonEmpty)
	suite.assert.Equal(120, int(suite.fileCache.cacheTimeout))
}

// The eviction flags override the config only when they are given, so their defaults only show in the help. They must
// be the defaults that apply without the flags.
func (suite *fileCacheTestSuite) TestEvictionFlagDefaults() {
	defer suite.cleanupTest()
	// The mount command shows the flags of the components in its help, see config.AttachToFlagSet in cmd/mount.go
	flags := pflag.NewFlagSet("mount", pflag.ContinueOnError)
	config.AttachToFlagSet(flags)
	policy := suite.fileCache.policy.(*lruPolicy) // SetupTest's config doesn't set the options
	for name, value := range map[string]any{
		"high-disk-threshold": policy.highThreshold,
		"low-disk-threshold":  policy.lowThreshold,
		"max-eviction":        policy.maxEviction,
	} {
		suite.Equal(fmt.Sprint(value), flags.Lookup(name).DefValue, name)
	}
}

// Tests configuration of file cache
func (suite *fileCacheTestSuite) TestConfig() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 60
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path, policy, maxSizeMb, cacheTimeout, maxDeletion, highThreshold, lowThreshold, createEmptyFile, allowNonEmptyTemp, cleanupOnStart)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.EqualValues(suite.fileCache.policy.(*lruPolicy).maxEviction, maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func TestIsLocalDirEmptyRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, syscall.Mkfifo(path, 0600))

	done := make(chan error, 1)
	go func() {
		_, err := isLocalDirEmpty(path)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, syscall.ENOTDIR)
	case <-time.After(2 * time.Second):
		// Release a reader stuck in open so it doesn't outlive the failed test.
		writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)
		defer writer.Close()
		t.Fatal("cache inspection waited for a FIFO writer")
	}
}

func (suite *fileCacheTestSuite) TestStartupLogging() {
	suite.cleanupTest()

	for _, tc := range []struct {
		name      string
		populated bool
		missing   bool
		trace     bool
		message   string
	}{
		{name: "empty cache", message: "cache directory is empty"},
		{name: "reused cache", populated: true, message: "reusing non-empty cache directory"},
		{name: "before eviction policy startup", populated: true, trace: true, message: "reusing non-empty cache directory"},
		{name: "cache directory removed before start", missing: true, message: "unable to inspect cache directory"},
	} {
		suite.Run(tc.name, func() {
			t := suite.T()
			cachePath := t.TempDir()
			if tc.populated {
				require.NoError(t, os.WriteFile(filepath.Join(cachePath, "cached"), nil, 0600))
			}

			require.NoError(t, config.ReadConfigFromReader(strings.NewReader(fmt.Sprintf(
				"file_cache:\n  path: %q\n  allow-non-empty-temp: true\n", cachePath))))

			logPath := filepath.Join(t.TempDir(), "blobfuse2.log")
			func() {
				level := common.ELogLevel.LOG_CRIT()
				if tc.trace {
					level = common.ELogLevel.LOG_TRACE()
				}
				require.NoError(t, log.SetDefaultLogger("base", common.LogConfig{
					FilePath: logPath,
					Level:    level,
				}))
				defer func() {
					assert.NoError(t, log.Destroy())
					assert.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))
				}()

				fc := &FileCache{}
				require.NoError(t, fc.Configure(true))
				if tc.missing {
					require.NoError(t, os.Remove(cachePath))
				}
				require.NoError(t, fc.Start(context.Background()))
				assert.NoError(t, fc.Stop())
			}()
			output, err := os.ReadFile(logPath)
			require.NoError(t, err)
			message := fmt.Sprintf("FileCache::Start : %s [%s]", tc.message, cachePath)
			require.Contains(t, string(output), message)
			if tc.trace {
				assert.Greater(t, strings.Index(string(output), "lruPolicy::StartPolicy"), strings.Index(string(output), message),
					"cache reuse should be reported before the eviction policy starts its disk-usage scan")
			}
		})
	}
}

func (suite *fileCacheTestSuite) TestNegativeCacheSize() {
	var cacheSize float64 = -100

	configStr := fmt.Sprintf("file_cache:\n  path: %s\n  max-size-mb: %f\n", suite.cache_path, cacheSize)

	err := config.ReadConfigFromReader(strings.NewReader(configStr))
	suite.assert.NoError(err)

	fc := NewFileCacheComponent()
	err = fc.Configure(true)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), fmt.Sprintf("max-size-mb: %f must be greater than 0", cacheSize))
}

func (suite *fileCacheTestSuite) TestDefaultCacheSize() {
	defer suite.cleanupTest()
	// Setup
	config := fmt.Sprintf("file_cache:\n  path: %s\n", suite.cache_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	cmd := exec.Command("bash", "-c", fmt.Sprintf("df -B1 %s | awk 'NR==2{print $4}'", suite.cache_path))
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	suite.assert.NoError(err)
	freeDisk, err := strconv.Atoi(strings.TrimSpace(out.String()))
	suite.assert.NoError(err)
	expected := uint64(0.8 * float64(freeDisk))
	actual := suite.fileCache.maxCacheSizeMB * MB
	difference := math.Abs(float64(actual) - float64(expected))
	tolerance := 0.10 * float64(math.Max(float64(actual), float64(expected)))
	suite.assert.LessOrEqual(difference, tolerance, "mssg:", actual, expected)
}

func (suite *fileCacheTestSuite) TestConfigPolicyTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 60
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path, policy, maxSizeMb, cacheTimeout, maxDeletion, highThreshold, lowThreshold, createEmptyFile, allowNonEmptyTemp, cleanupOnStart)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).cacheTimeout), cacheTimeout)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func (suite *fileCacheTestSuite) TestConfigPolicyDefaultTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := defaultFileCacheTimeout
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path, policy, maxSizeMb, maxDeletion, highThreshold, lowThreshold, createEmptyFile, allowNonEmptyTemp, cleanupOnStart)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).cacheTimeout), cacheTimeout)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func (suite *fileCacheTestSuite) TestConfigZero() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 0
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path, policy, maxSizeMb, cacheTimeout, maxDeletion, highThreshold, lowThreshold, createEmptyFile, allowNonEmptyTemp, cleanupOnStart)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

// Tests CreateDir
func (suite *fileCacheTestSuite) TestCreateDir() {
	defer suite.cleanupTest()
	path := "a"
	options := internal.CreateDirOptions{Name: path}
	err := suite.fileCache.CreateDir(options)
	suite.assert.NoError(err)

	// Path should not be added to the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestDeleteDir() {
	defer suite.cleanupTest()
	// Setup
	// Configure to create empty files so we create the file in storage
	createEmptyFile := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path, createEmptyFile, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	dir := "dir"
	path := fmt.Sprintf("%s/file", dir)
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	// The file (and directory) is in the cache and storage (see TestCreateFileInDirCreateEmptyFile)
	// Delete the file since we can only delete empty directories
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Delete the directory
	err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: dir})
	suite.assert.NoError(err)
	suite.assert.False(suite.fileCache.policy.IsCached(dir)) // Directory should not be cached
}

func (suite *fileCacheTestSuite) TestDirectoryOperationsPurgeObjectNames() {
	for _, operation := range []string{"delete", "rename"} {
		suite.Run(operation, func() {
			cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 3600\n\nloopbackfs:\n  path: %s",
				suite.cache_path, suite.fake_storage_path)
			suite.setupTestHelper(cfg)
			defer suite.cleanupTest()

			for _, dir := range []string{"dir", "dir/sub"} {
				suite.Require().NoError(suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0755}))
			}
			const name = "dir/sub/file"
			handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0600})
			suite.Require().NoError(err)
			suite.Require().NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
			suite.Require().True(suite.fileCache.policy.IsCached(name))
			path := filepath.Join(suite.cache_path, name)
			suite.Require().FileExists(path)

			if operation == "delete" {
				suite.Require().NoError(suite.loopback.DeleteFile(internal.DeleteFileOptions{Name: name}))
				suite.Require().NoError(suite.loopback.DeleteDir(internal.DeleteDirOptions{Name: "dir/sub"}))
				err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: "dir"})
			} else {
				err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: "dir", Dst: "renamed"})
			}
			suite.Require().NoError(err)

			suite.Eventually(func() bool {
				_, err := os.Stat(path)
				return !suite.fileCache.policy.IsCached(name) && os.IsNotExist(err)
			}, 5*time.Second, time.Millisecond)
		})
	}
}

// deleteDirFailingStorage is storage whose directory deletes fail with err.
type deleteDirFailingStorage struct {
	internal.Component
	err error
}

func (s *deleteDirFailingStorage) DeleteDir(internal.DeleteDirOptions) error {
	return s.err
}

// A directory that storage didn't delete still has its children, so their local copies must stay cached. Only a
// directory that storage doesn't have is cleaned up locally.
func (suite *fileCacheTestSuite) TestDeleteDirFailureKeepsCache() {
	for _, tt := range []struct {
		name        string
		err         error
		invalidated bool
	}{
		{name: "not empty", err: syscall.ENOTEMPTY},
		{name: "permission denied", err: syscall.EACCES},
		{name: "wrapped I/O error", err: fmt.Errorf("delete failed: %w", syscall.EIO)},
		{name: "missing in storage", err: syscall.ENOENT, invalidated: true},
	} {
		suite.Run(tt.name, func() {
			cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 3600\n\nloopbackfs:\n  path: %s",
				suite.cache_path, suite.fake_storage_path)
			suite.setupTestHelper(cfg)
			defer suite.cleanupTest()
			suite.Require().NoError(suite.fileCache.Stop())
			suite.fileCache = newTestFileCache(&deleteDirFailingStorage{Component: suite.loopback, err: tt.err})
			suite.Require().NoError(suite.fileCache.Start(context.Background()))

			suite.Require().NoError(suite.fileCache.CreateDir(internal.CreateDirOptions{Name: "dir", Mode: 0755}))
			const name = "dir/file"
			handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0600})
			suite.Require().NoError(err)
			suite.Require().NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
			path := filepath.Join(suite.cache_path, name)
			suite.Require().FileExists(path)

			err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: "dir"})
			suite.Require().ErrorIs(err, tt.err)

			if tt.invalidated {
				suite.Eventually(func() bool {
					_, err := os.Stat(path)
					return !suite.fileCache.policy.IsCached(name) && os.IsNotExist(err)
				}, 5*time.Second, time.Millisecond)
				return
			}
			suite.fileCache.bgWG.Wait()
			suite.True(suite.fileCache.policy.IsCached(name))
			suite.FileExists(path)
		})
	}
}

func (suite *fileCacheTestSuite) TestReadDirCase1() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1")
	file2 := filepath.Join(name, "file2")
	file3 := filepath.Join(name, "file3")
	// Create files directly in "fake_storage"
	err := suite.loopback.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file1})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file2})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3})
	suite.assert.NoError(err)

	// Read the Directory
	dir, err := suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.Equal(subdir, dir[3].Path)
}

func (suite *fileCacheTestSuite) TestReadDirCase2() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1")
	file2 := filepath.Join(name, "file2")
	file3 := filepath.Join(name, "file3")
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	dir, err := suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(subdir, dir[0].Path)
	suite.assert.Equal(file1, dir[1].Path)
	suite.assert.Equal(file2, dir[2].Path)
	suite.assert.Equal(file3, dir[3].Path)
}

func (suite *fileCacheTestSuite) TestReadDirCase3() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1")
	file2 := filepath.Join(name, "file2")
	file3 := filepath.Join(name, "file3")
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file1, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file2, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file3, NewSize: 1024})
	suite.assert.NoError(err)
	// Create the files in fake_storage and simulate different sizes
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777}) // Length is default 0
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	dir, err := suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.EqualValues(1024, dir[0].Size)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.EqualValues(1024, dir[1].Size)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.EqualValues(1024, dir[2].Size)
	suite.assert.Equal(subdir, dir[3].Path)
}

func pos(s []*internal.ObjAttr, e string) int {
	for i, v := range s {
		if v.Path == e {
			return i
		}
	}
	return -1
}

func (suite *fileCacheTestSuite) TestReadDirMixed() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1") // case 1
	file2 := filepath.Join(name, "file2") // case 2
	file3 := filepath.Join(name, "file3") // case 3
	file4 := filepath.Join(name, "file4") // case 4

	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)

	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file2, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file3, NewSize: 1024})
	suite.assert.NoError(err)

	// Create the files in fake_storage and simulate different sizes
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777}) // Length is default 0
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)

	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file4, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file4, NewSize: 1024})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file4, NewSize: 0})
	suite.assert.NoError(err)

	// Read the Directory
	dir, err := suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)

	var i int
	i = pos(dir, file1)
	suite.assert.EqualValues(0, dir[i].Size)

	i = pos(dir, file3)
	suite.assert.EqualValues(1024, dir[i].Size)

	i = pos(dir, file2)
	suite.assert.EqualValues(1024, dir[i].Size)

	i = pos(dir, file4)
	suite.assert.EqualValues(0, dir[i].Size)
}

func (suite *fileCacheTestSuite) TestReadDirError() {
	defer suite.cleanupTest()
	// Setup
	name := "dir" // Does not exist in cache or storage

	dir, err := suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
	suite.assert.NoError(err) // This seems wrong, I feel like we should return ENOENT? But then again, see the comment in BlockBlob List.
	suite.assert.Empty(dir)
}

func (suite *fileCacheTestSuite) TestStreamDirCase1() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1")
	file2 := filepath.Join(name, "file2")
	file3 := filepath.Join(name, "file3")
	// Create files directly in "fake_storage"
	err := suite.loopback.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file1})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file2})
	suite.assert.NoError(err)
	_, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3})
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.Equal(subdir, dir[3].Path)
}

// TODO: case3 requires more thought due to the way loopback fs is designed, specifically getAttr and streamDir
func (suite *fileCacheTestSuite) TestStreamDirCase2() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := filepath.Join(name, "subdir")
	file1 := filepath.Join(name, "file1")
	file2 := filepath.Join(name, "file2")
	file3 := filepath.Join(name, "file3")
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(subdir, dir[0].Path)
	suite.assert.Equal(file1, dir[1].Path)
	suite.assert.Equal(file2, dir[2].Path)
	suite.assert.Equal(file3, dir[3].Path)
}

// When storage fails to list a directory, StreamDir returns the error without asking storage about the local files.
func (suite *fileCacheTestSuite) TestStreamDirStorageError() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	suite.Require().NoError(os.Mkdir(filepath.Join(cachePath, "dir"), 0755))
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, "dir", "file"), []byte("data"), 0644))
	// The mock fails the test if StreamDir calls GetAttr for the local file.
	mockComponent.EXPECT().StreamDir(internal.StreamDirOptions{Name: "dir"}).Return(nil, "", syscall.EIO)

	_, _, err := fc.StreamDir(internal.StreamDirOptions{Name: "dir"})
	suite.ErrorIs(err, syscall.EIO)
}

func (suite *fileCacheTestSuite) TestDirectoryListingsAllowTrailingSlash() {
	const dir = "dir/nested"
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.fake_storage_path, dir), 0755))
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, dir, "remote"), []byte("remote"), 0600))
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.cache_path, dir), 0755))
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.cache_path, dir, "local"), []byte("local"), 0600))

	for _, method := range []string{"ReadDir", "StreamDir"} {
		suite.Run(method, func() {
			var attrs []*internal.ObjAttr
			var err error
			if method == "ReadDir" {
				attrs, err = suite.fileCache.ReadDir(internal.ReadDirOptions{Name: dir + "/"})
			} else {
				var token string
				attrs, token, err = suite.fileCache.StreamDir(internal.StreamDirOptions{Name: dir + "/"})
				suite.Empty(token)
			}
			suite.Require().NoError(err)
			var names []string
			for _, attr := range attrs {
				names = append(names, attr.Path)
			}
			suite.ElementsMatch([]string{dir + "/remote", dir + "/local"}, names)
		})
	}
}

func (suite *fileCacheTestSuite) TestRootDirectoryListingsRejectDotAliases() {
	fc, next, _, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()
	want := []*internal.ObjAttr{{Path: "remote", Name: "remote"}}
	next.EXPECT().ReadDir(internal.ReadDirOptions{Name: ""}).Return(want, nil)
	next.EXPECT().StreamDir(internal.StreamDirOptions{Name: ""}).Return(want, "", nil)

	attrs, err := fc.ReadDir(internal.ReadDirOptions{Name: ""})
	suite.Require().NoError(err)
	suite.Equal(want, attrs)
	attrs, token, err := fc.StreamDir(internal.StreamDirOptions{Name: ""})
	suite.Require().NoError(err)
	suite.Equal(want, attrs)
	suite.Empty(token)

	for _, name := range []string{".", "./"} {
		_, err := fc.ReadDir(internal.ReadDirOptions{Name: name})
		suite.ErrorIs(err, syscall.EINVAL)
		_, _, err = fc.StreamDir(internal.StreamDirOptions{Name: name})
		suite.ErrorIs(err, syscall.EINVAL)
	}
}

func (suite *fileCacheTestSuite) TestFileUsed() {
	defer suite.cleanupTest()
	err := suite.fileCache.FileUsed("temp")
	suite.assert.NoError(err)
	suite.assert.True(suite.fileCache.policy.IsCached("temp"))
}

// File cache does not have CreateDir Method implemented hence results are undefined here
func (suite *fileCacheTestSuite) TestIsDirEmpty() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.True(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyRootKeepsCacheDirectory() {
	child := filepath.Join(suite.cache_path, "empty", "nested")
	suite.Require().NoError(os.MkdirAll(child, 0755))

	suite.True(suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: ""}))
	suite.DirExists(suite.cache_path)
	suite.NoDirExists(filepath.Join(suite.cache_path, "empty"))
}

func (suite *fileCacheTestSuite) TestIsDirEmptyWithCachePathInName() {
	defer suite.cleanupTest()

	name := "prefix" + suite.cache_path + "/empty"
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.cache_path, name, "child"), 0755))
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.fake_storage_path, name), 0755))

	suite.assert.True(suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: name}))
	_, err := os.Stat(filepath.Join(suite.cache_path, name))
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestIsDirEmptyFalse() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	subdir := filepath.Join(path, "subdir")
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyFalseInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	file := filepath.Join(path, "file")
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestRenameDir() {
	defer suite.cleanupTest()
	// Setup
	// Configure to create empty files so we create the file in storage
	createEmptyFile := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path, createEmptyFile, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	src := "src"
	dst := "dst"
	path := fmt.Sprintf("%s/file", src)
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: src, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	// The file (and directory) is in the cache and storage (see TestCreateFileInDirCreateEmptyFile)
	// Delete the file since we can only delete empty directories
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Delete the directory
	err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	suite.assert.False(suite.fileCache.policy.IsCached(src)) // Directory should not be cached
}

func (suite *fileCacheTestSuite) TestRenameDirFailureInvalidatesCleanFilesAndPreservesUnuploadedFile() {
	defer suite.cleanupTest()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()
	fc.cacheTimeout = 3600

	retained := filepath.Join("dst", "unuploaded")
	data := []byte("only copy")
	suite.failUpload(fc, mockComponent, retained, data)
	name := filepath.Join("dst", "jan.pdf")
	srcName := filepath.Join("src", "jan.pdf")
	src, dst := filepath.Join(cachePath, srcName), filepath.Join(cachePath, name)
	for _, entry := range []string{srcName, name} {
		suite.cacheFile(fc, cachePath, entry, "old")
	}

	options := internal.RenameDirOptions{Src: "src", Dst: "dst"}
	mockComponent.EXPECT().RenameDir(options).Return(syscall.EIO)
	func() {
		// Block queued purges so a background deletion cannot satisfy the assertion.
		policy := fc.policy.(*lruPolicy)
		policy.purgeLock.Lock()
		defer policy.purgeLock.Unlock()
		suite.Require().ErrorIs(fc.RenameDir(options), syscall.EIO)
		suite.NoFileExists(src)
		suite.NoFileExists(dst)
	}()
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: srcName}).Return(nil, syscall.ENOENT)
	_, err := fc.GetAttr(internal.GetAttrOptions{Name: srcName})
	suite.ErrorIs(err, syscall.ENOENT)

	got, err := os.ReadFile(filepath.Join(cachePath, retained))
	suite.Require().NoError(err)
	suite.Equal(data, got)

	suite.expectFreshDownload(fc, mockComponent, name, "new")
}

func (suite *fileCacheTestSuite) cacheFile(fc *FileCache, cachePath, name, contents string) string {
	path := filepath.Join(cachePath, name)
	suite.Require().NoError(os.MkdirAll(filepath.Dir(path), 0700))
	suite.Require().NoError(os.WriteFile(path, []byte(contents), 0600))
	fc.policy.CacheValid(name)
	return path
}

func (suite *fileCacheTestSuite) expectFreshDownload(fc *FileCache, mock *internal.MockComponent, name, contents string) {
	mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).
		Return(&internal.ObjAttr{Path: name, Size: int64(len(contents)), Mode: 0600, Flags: internal.NewFileBitMap()}, nil)
	mock.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(opts internal.CopyToFileOptions) error {
		suite.Equal(name, opts.Name)
		_, err := opts.File.WriteString(contents)
		return err
	})
	handle, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0600})
	suite.Require().NoError(err)
	defer func() { suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})) }()
	got, err := io.ReadAll(handle.GetFileObject())
	suite.Require().NoError(err)
	suite.Equal(contents, string(got))
}

// failUpload creates name with data whose upload fails on close, leaving the local file as the only copy.
func (suite *fileCacheTestSuite) failUpload(fc *FileCache, mock *internal.MockComponent, name string, data []byte) {
	handle := suite.createFileForFlush(fc, name)
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.Require().NoError(err)
	mock.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.EIO)
	suite.Require().ErrorIs(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}), syscall.EIO)
}

func (suite *fileCacheTestSuite) expectRetainedData(fc *FileCache, name string, data []byte) {
	handle, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0600})
	suite.Require().NoError(err)
	got, err := io.ReadAll(handle.GetFileObject())
	suite.NoError(err)
	suite.Equal(data, got)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	suite.True(suite.retainedUpload(fc, name))
}

func (suite *fileCacheTestSuite) retainedUpload(fc *FileCache, name string) bool {
	entry, exists := fc.files.entries.Load(name)
	return exists && entry.(*fileEntry).failedUpload.Load()
}

func (suite *fileCacheTestSuite) TestFailedFlushRetainsFileWithoutParentSearchPermission() {
	fc, _, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	const name = "drafts/report.pdf"
	data := []byte("unuploaded edits")
	handle := suite.createFileForFlush(fc, name)
	defer handle.GetFileObject().Close()
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.Require().NoError(err)

	parent := filepath.Join(cachePath, "drafts")
	defer func() { suite.NoError(os.Chmod(parent, 0700)) }()
	suite.Require().NoError(os.Chmod(parent, 0600))
	if _, err := os.Lstat(filepath.Join(cachePath, name)); err == nil {
		suite.T().Skip("path lookup succeeded; parent search denial cannot be exercised")
	} else {
		suite.Require().ErrorIs(err, fs.ErrPermission)
	}
	suite.Require().ErrorIs(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}), fs.ErrPermission)
	suite.Require().NoError(os.Chmod(parent, 0700))
	suite.expectRetainedData(fc, name, data)
}

func (suite *fileCacheTestSuite) TestRenameDirAfterDirtyFileDeleted() {
	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	name := "drafts/report.pdf"
	handle := suite.createFileForFlush(fc, name)
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: []byte("dirty data")})
	suite.Require().NoError(err)

	deleteOpts := internal.DeleteFileOptions{Name: name}
	mockComponent.EXPECT().DeleteFile(deleteOpts).Return(nil)
	suite.Require().NoError(fc.DeleteFile(deleteOpts))
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	renameOpts := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	mockComponent.EXPECT().RenameDir(renameOpts).Return(nil)
	suite.NoError(fc.RenameDir(renameOpts))
}

func (suite *fileCacheTestSuite) TestFailedFlushAfterRenameLeavesReusedPathMarkerAlone() {
	for _, replacementFailed := range []bool{false, true} {
		suite.Run(fmt.Sprintf("replacementFailed=%t", replacementFailed), func() {
			fc, mock, _, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
			defer cleanup()

			rename := internal.RenameFileOptions{Src: "report.txt", Dst: "renamed.txt"}
			original := suite.createFileForFlush(fc, rename.Src)
			defer original.GetFileObject().Close()
			_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: original, Data: []byte("original")})
			suite.Require().NoError(err)
			mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: rename.Src}).Return(nil, syscall.ENOENT)
			mock.EXPECT().RenameFile(rename).Return(nil)
			suite.Require().NoError(fc.RenameFile(rename))

			data := []byte("replacement")
			if replacementFailed {
				suite.failUpload(fc, mock, rename.Src, data)
			} else {
				replacement := suite.createFileForFlush(fc, rename.Src)
				_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: replacement, Data: data})
				suite.Require().NoError(err)
				mock.EXPECT().CopyFromFile(gomock.Any()).Return(nil)
				suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: replacement}))
			}

			mock.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(opts internal.CopyFromFileOptions) error {
				suite.Equal(rename.Dst, opts.Name)
				return syscall.EIO
			})
			suite.Require().ErrorIs(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: original}), syscall.EIO)
			suite.expectRetainedData(fc, rename.Dst, []byte("original"))
			if replacementFailed {
				suite.expectRetainedData(fc, rename.Src, data)
				return
			}

			const updated = "updated in storage"
			mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: rename.Src}).
				Return(&internal.ObjAttr{Path: rename.Src, Size: int64(len(updated)), Mode: 0600, Flags: internal.NewFileBitMap()}, nil)
			mock.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(opts internal.CopyToFileOptions) error {
				_, err := opts.File.WriteString(updated)
				return err
			})
			reader, err := fc.OpenFile(internal.OpenFileOptions{Name: rename.Src, Flags: os.O_RDONLY, Mode: 0600})
			suite.Require().NoError(err)
			got, err := io.ReadAll(reader.GetFileObject())
			suite.NoError(err)
			suite.Equal(updated, string(got))
			suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: reader}))
		})
	}
}

func (suite *fileCacheTestSuite) TestRenameUncachedFileOverFailedUploadRefreshesReplacement() {
	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	options := internal.RenameFileOptions{Src: "incoming.txt", Dst: "current.txt"}
	suite.failUpload(fc, mockComponent, options.Dst, []byte("unuploaded edits"))
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: options.Src}).Return(nil, syscall.ENOENT)
	mockComponent.EXPECT().RenameFile(options).Return(nil)
	suite.Require().NoError(fc.RenameFile(options))

	for _, contents := range []string{"remote-v1", "remote-v2"} {
		suite.expectFreshDownload(fc, mockComponent, options.Dst, contents)
	}
}

func (suite *fileCacheTestSuite) TestRenameDirMovesUnuploadedFile() {
	defer suite.cleanupTest()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	data := []byte("only copy")
	src, dst := filepath.Join("drafts", "report.pdf"), filepath.Join("published", "report.pdf")
	suite.failUpload(fc, mockComponent, src, data)
	chmod := internal.ChmodOptions{Name: src, Mode: 0600}
	mockComponent.EXPECT().Chmod(chmod).Return(syscall.ENOENT)
	suite.Require().NoError(fc.Chmod(chmod))
	stale := filepath.Join(cachePath, dst)
	suite.Require().NoError(os.MkdirAll(filepath.Dir(stale), 0700))
	suite.Require().NoError(os.WriteFile(stale, []byte("old"), 0600))

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	mockComponent.EXPECT().RenameDir(options).Return(nil)
	suite.Require().NoError(fc.RenameDir(options))
	fc.bgWG.Wait()

	suite.NoFileExists(filepath.Join(cachePath, src))
	suite.False(chmodPending(fc, src))
	suite.True(chmodPending(fc, dst))
	suite.expectRetainedData(fc, dst, data)
}

func (suite *fileCacheTestSuite) TestRenameFileRetainedUpload() {
	for _, obstructed := range []bool{false, true} {
		suite.Run(fmt.Sprintf("obstructed=%t", obstructed), func() {
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
			defer cleanup()

			options := internal.RenameFileOptions{Src: "report.pdf", Dst: "published/report.pdf"}
			data := []byte("only copy")
			suite.failUpload(fc, mockComponent, options.Src, data)
			localDst := filepath.Join(cachePath, options.Dst)
			if obstructed {
				suite.Require().NoError(os.MkdirAll(localDst, 0700))
			}
			mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: options.Src}).Return(nil, syscall.ENOENT)
			mockComponent.EXPECT().RenameFile(options).Return(nil)

			err := fc.RenameFile(options)
			if obstructed {
				suite.Require().ErrorIs(err, syscall.EIO)
				_, err := os.Stat(localDst)
				suite.ErrorIs(err, os.ErrNotExist)
				suite.expectRetainedData(fc, options.Src, data)
			} else {
				suite.Require().NoError(err)
				suite.NoFileExists(filepath.Join(cachePath, options.Src))
				suite.expectRetainedData(fc, options.Dst, data)
			}
		})
	}
}

func (suite *fileCacheTestSuite) TestRenameFileRejectsOpenRetainedUpload() {
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	options := internal.RenameFileOptions{Src: "report.pdf", Dst: "published/report.pdf"}
	data := []byte("only copy")
	suite.failUpload(fc, mockComponent, options.Src, data)
	handle, err := fc.OpenFile(internal.OpenFileOptions{Name: options.Src, Flags: os.O_RDONLY, Mode: 0600})
	suite.Require().NoError(err)

	// No storage rename is expected while the reopened handle still uses the source name.
	suite.ErrorIs(fc.RenameFile(options), syscall.EBUSY)
	suite.NoFileExists(filepath.Join(cachePath, options.Dst))

	suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	suite.expectRetainedData(fc, options.Src, data)

	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: options.Src}).Return(nil, syscall.ENOENT)
	mockComponent.EXPECT().RenameFile(options).Return(syscall.EBUSY)
	err = fc.RenameFile(options)
	suite.ErrorIs(err, syscall.EIO)
	suite.NotErrorIs(err, syscall.EBUSY)
}

func (suite *fileCacheTestSuite) TestRenameDirFailureKeepsRetainedFileAtSource() {
	defer suite.cleanupTest()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	src := filepath.Join(options.Src, "report.pdf")
	dst := filepath.Join(options.Dst, "report.pdf")
	data := []byte("never uploaded")
	suite.failUpload(fc, mockComponent, src, data)
	mockComponent.EXPECT().RenameDir(options).Return(syscall.EBUSY)
	err := fc.RenameDir(options)
	suite.Require().ErrorIs(err, syscall.EIO)
	suite.Require().NotErrorIs(err, syscall.EBUSY)
	fc.bgWG.Wait()

	suite.NoFileExists(filepath.Join(cachePath, dst))
	suite.expectRetainedData(fc, src, data)
}

// A rename that would separate unuploaded data from its name fails before storage changes, since no mock call is set.
func (suite *fileCacheTestSuite) TestRenameDirRejectedBeforeStorageForRetainedFiles() {
	for _, tc := range []string{"open", "conflict"} {
		suite.Run(tc, func() {
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
			defer cleanup()

			options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
			src := filepath.Join(options.Src, "report.pdf")
			dst := filepath.Join(options.Dst, "report.pdf")
			suite.failUpload(fc, mockComponent, src, []byte("source edits"))
			if tc == "open" {
				handle, err := fc.OpenFile(internal.OpenFileOptions{Name: src, Flags: os.O_RDONLY, Mode: 0600})
				suite.Require().NoError(err)
				defer handle.GetFileObject().Close()
			} else {
				suite.failUpload(fc, mockComponent, dst, []byte("destination edits"))
			}

			suite.Require().ErrorIs(fc.RenameDir(options), syscall.EBUSY)
			fc.bgWG.Wait()
			got, err := os.ReadFile(filepath.Join(cachePath, src))
			suite.Require().NoError(err)
			suite.Equal([]byte("source edits"), got)
			suite.True(suite.retainedUpload(fc, src))
			if tc == "conflict" {
				suite.True(suite.retainedUpload(fc, dst))
			}
		})
	}
}

func (suite *fileCacheTestSuite) TestRenameDirKeepsLateFailedUploadAtSource() {
	defer suite.cleanupTest()
	mockComponent := internal.NewMockComponent(gomock.NewController(suite.T()))
	ac := attr_cache.NewAttrCacheComponent()
	ac.SetNextComponent(mockComponent)
	suite.Require().NoError(ac.Configure(true))
	fc, cachePath, cleanup := suite.setupFileCacheForFlush(ac, 0)
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	nested := filepath.Join(options.Src, "nested")
	src := filepath.Join(nested, "late.pdf")
	data := []byte("late edits")
	mockComponent.EXPECT().RenameDir(options).DoAndReturn(func(internal.RenameDirOptions) error {
		mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: src, RetrieveMetadata: true}).Return(nil, syscall.ENOENT)
		suite.failUpload(fc, mockComponent, src, data)
		return nil
	})
	err := fc.RenameDir(options)
	suite.Require().ErrorIs(err, syscall.EIO)
	suite.Require().NotErrorIs(err, syscall.EBUSY)
	fc.bgWG.Wait()

	suite.NoFileExists(filepath.Join(cachePath, options.Dst, "nested", "late.pdf"))
	suite.Require().NoError(os.Mkdir(filepath.Join(cachePath, "draft"), 0700))
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: "draft"}).Return(nil, syscall.ENOENT)
	_, err = fc.GetAttr(internal.GetAttrOptions{Name: "draft"})
	suite.ErrorIs(err, syscall.ENOENT)

	for _, path := range []string{options.Src, nested} {
		getOptions := internal.GetAttrOptions{Name: path}
		if path != options.Src {
			mockComponent.EXPECT().GetAttr(getOptions).Return(nil, syscall.ENOENT)
		}
		attr, err := fc.GetAttr(getOptions)
		suite.Require().NoError(err)
		suite.True(attr.IsDir())
		_, err = ac.GetAttr(getOptions)
		suite.ErrorIs(err, syscall.ENOENT)

		parent := filepath.Dir(path)
		if parent == "." {
			parent = ""
		}
		streamOptions := internal.StreamDirOptions{Name: parent}
		var storageErr error
		if parent != "" {
			storageErr = syscall.ENOENT
		}
		mockComponent.EXPECT().StreamDir(streamOptions).Return(nil, "", storageErr)
		attrs, token, err := fc.StreamDir(streamOptions)
		suite.Require().NoError(err)
		suite.Empty(token)
		suite.Require().Len(attrs, 1)
		suite.Equal(path, attrs[0].Path)
	}

	streamOptions := internal.StreamDirOptions{Name: nested}
	mockComponent.EXPECT().StreamDir(streamOptions).Return(nil, "", syscall.ENOENT)
	attrs, _, err := fc.StreamDir(streamOptions)
	suite.Require().NoError(err)
	suite.Require().Len(attrs, 1)
	suite.Equal(src, attrs[0].Path)
	suite.expectRetainedData(fc, src, data)
}

func (suite *fileCacheTestSuite) TestRenameDirFailurePurgesOpenCleanCopiesOnLastClose() {
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlushWithTimeout(gomock.NewController(suite.T()), 120)
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	name := filepath.Join(options.Src, "report.txt")
	path := suite.cacheFile(fc, cachePath, name, "cached")
	open := internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY}
	first, err := fc.OpenFile(open)
	suite.Require().NoError(err)
	mockComponent.EXPECT().RenameDir(options).Return(syscall.EIO)
	suite.Require().ErrorIs(fc.RenameDir(options), syscall.EIO)

	// A second open can cache the name again but must not cancel the pending purge.
	second, err := fc.OpenFile(open)
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: first}))
	data, err := io.ReadAll(second.GetFileObject())
	suite.Require().NoError(err)
	suite.Equal("cached", string(data))
	suite.FileExists(path)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: second}))
	suite.NoFileExists(path)

	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, syscall.ENOENT)
	_, err = fc.GetAttr(internal.GetAttrOptions{Name: name})
	suite.ErrorIs(err, syscall.ENOENT)
}

func (suite *fileCacheTestSuite) TestRenameDirFailureInvalidationSurvivesDownload() {
	fc, mock, cachePath, cleanup := suite.setupMockFileCacheForFlushWithTimeout(gomock.NewController(suite.T()), 120)
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	name := "drafts/report.txt"
	get := internal.GetAttrOptions{Name: name}
	mock.EXPECT().GetAttr(get).Return(&internal.ObjAttr{Path: name, Size: 5, Mode: 0600}, nil)
	started := make(chan struct{})
	resume := make(chan struct{})
	finishDownload := sync.OnceFunc(func() { close(resume) })
	defer finishDownload()
	mock.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(opts internal.CopyToFileOptions) error {
		_, err := opts.File.WriteString("stale")
		close(started)
		<-resume
		return err
	})
	type openResult struct {
		handle *handlemap.Handle
		err    error
	}
	opened := make(chan openResult, 1)
	go func() {
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY})
		opened <- openResult{h, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		suite.FailNow("download did not start")
	}
	mock.EXPECT().RenameDir(options).Return(syscall.EIO)
	suite.ErrorIs(fc.RenameDir(options), syscall.EIO)
	finishDownload()
	result := <-opened
	suite.Require().NoError(result.err)

	mock.EXPECT().GetAttr(get).Return(nil, syscall.ENOENT)
	_, err := fc.GetAttr(get)
	suite.ErrorIs(err, syscall.ENOENT)
	fc.policy.CacheValid(name) // A revalidated cache entry must still be purged at last close.
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: result.handle}))
	suite.NoFileExists(filepath.Join(cachePath, name))
}

func (suite *fileCacheTestSuite) TestRenameDirFailureHidesCleanCopyWhenDeletionFails() {
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlushWithTimeout(gomock.NewController(suite.T()), 120)
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	name := filepath.Join(options.Src, "report.txt")
	path := suite.cacheFile(fc, cachePath, name, "cached")
	parent := filepath.Dir(path)
	probe := filepath.Join(parent, "probe")
	suite.Require().NoError(os.WriteFile(probe, nil, 0600))
	defer func() { suite.NoError(os.Chmod(parent, 0700)) }()
	suite.requireDirectoryPermissionDenied(parent, 0500, func() error { return os.Remove(probe) })
	mockComponent.EXPECT().RenameDir(options).Return(syscall.EIO)
	suite.Require().ErrorIs(fc.RenameDir(options), syscall.EIO)
	suite.FileExists(path)

	suite.expectMissingCachedFile(fc, mockComponent, name)

	stream := internal.StreamDirOptions{Name: options.Src}
	mockComponent.EXPECT().StreamDir(stream).Return(nil, "", nil)
	attrs, _, err := fc.StreamDir(stream)
	suite.NoError(err)
	suite.Empty(attrs)

	// If storage still has a child at the source, a later rename must not make the stale bytes current again.
	suite.Require().NoError(os.Chmod(parent, 0700))
	rename := internal.RenameFileOptions{Src: name, Dst: "report.txt"}
	stored := &internal.ObjAttr{Path: name, Size: 3, Mode: 0600}
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(stored, nil)
	withAttr := rename
	withAttr.SrcAttr = stored
	mockComponent.EXPECT().RenameFile(withAttr).Return(nil)
	suite.Require().NoError(fc.RenameFile(rename))

	dstAttr := &internal.ObjAttr{Path: rename.Dst, Size: 3, Mode: 0600}
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: rename.Dst}).Return(dstAttr, nil)
	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: rename.Dst})
	suite.Require().NoError(err)
	suite.Equal(int64(3), attr.Size)
	suite.expectFreshDownload(fc, mockComponent, rename.Dst, "new")
}

func (suite *fileCacheTestSuite) TestRenameDirFailureInvalidatesKnownFilesInUnreadableDirectory() {
	fc, mock, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	options := internal.RenameDirOptions{Src: "drafts", Dst: "published"}
	name := "drafts/nested/report.txt"
	retained := "drafts/nested/edited.txt"
	data := []byte("unuploaded edits")
	suite.failUpload(fc, mock, retained, data)
	path := suite.cacheFile(fc, cachePath, name, "stale")
	dir := filepath.Dir(path)
	defer func() { suite.NoError(os.Chmod(dir, 0700)) }()
	suite.requireDirectoryPermissionDenied(dir, 0111, func() error {
		_, err := os.ReadDir(dir)
		return err
	})
	suite.Require().FileExists(path)

	mock.EXPECT().RenameDir(options).Return(syscall.EIO)
	suite.Require().ErrorIs(fc.RenameDir(options), syscall.EIO)
	suite.Require().FileExists(path)
	suite.expectMissingCachedFile(fc, mock, name)
	suite.expectRetainedData(fc, retained, data)
}

func (suite *fileCacheTestSuite) requireDirectoryPermissionDenied(dir string, mode fs.FileMode, probe func() error) {
	suite.Require().NoError(os.Chmod(dir, mode))
	err := probe()
	if err == nil {
		suite.T().Skip("operation succeeded; directory permission denial cannot be exercised")
	}
	suite.Require().ErrorIs(err, fs.ErrPermission)
}

func (suite *fileCacheTestSuite) expectMissingCachedFile(fc *FileCache, mock *internal.MockComponent, name string) {
	opts := internal.GetAttrOptions{Name: name}
	mock.EXPECT().GetAttr(opts).Return(nil, syscall.ENOENT).Times(2)
	_, err := fc.GetAttr(opts)
	suite.ErrorIs(err, syscall.ENOENT)
	_, err = fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY})
	suite.ErrorIs(err, syscall.ENOENT)
}

func (suite *fileCacheTestSuite) TestRenameDirFailureDuringFailedUpload() {
	defer suite.cleanupTest()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
	defer cleanup()

	name := filepath.Join("dst", "unuploaded")
	handle := suite.createFileForFlush(fc, name)
	data := []byte("only copy")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.Require().NoError(err)

	started, finish := make(chan struct{}), make(chan struct{})
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(internal.CopyFromFileOptions) error {
		close(started)
		<-finish
		return syscall.EIO
	})
	released := make(chan error, 1)
	go func() { released <- fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}) }()

	<-started
	options := internal.RenameDirOptions{Src: "src", Dst: "dst"}
	mockComponent.EXPECT().RenameDir(options).Return(syscall.EACCES)
	renamed := make(chan error, 1)
	go func() { renamed <- fc.RenameDir(options) }()
	select {
	case err = <-renamed:
	case <-time.After(time.Second):
		close(finish)
		<-released
		<-renamed
		suite.FailNow("rename waited for destination upload")
	}
	close(finish)
	suite.Require().ErrorIs(err, syscall.EACCES)
	suite.Require().ErrorIs(<-released, syscall.EIO)

	local := filepath.Join(cachePath, name)
	suite.Require().Eventually(func() bool { return fc.policy.IsCached(name) }, time.Second, 5*time.Millisecond)
	got, err := os.ReadFile(local)
	suite.Require().NoError(err)
	suite.assert.Equal(data, got)
}

func (suite *fileCacheTestSuite) TestCreateFile() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file1"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

	// Path should be added to the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestCreateFileWithNoPerm() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file1"
	options := internal.CreateFileOptions{Name: path, Mode: 0000}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

	// Path should be added to the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)
	info, err := os.Stat(suite.cache_path + "/" + path)
	// Since the default config has timeout-sec as 0 there is a chance that the file gets evicted before we stat the file.
	if err == nil && info != nil {
		suite.assert.Equal(info.Mode(), os.FileMode(0000))
	}
}

func (suite *fileCacheTestSuite) TestCreateFileWithWritePerm() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file1"
	options := internal.CreateFileOptions{Name: path, Mode: 0222}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

	err = os.Chmod(suite.cache_path+"/"+path, 0331)
	suite.assert.NoError(err)

	// Path should be added to the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)
	info, _ := os.Stat(suite.cache_path + "/" + path)
	if info != nil {
		suite.assert.Equal(info.Mode(), fs.FileMode(0331))
	}
}

func (suite *fileCacheTestSuite) TestCreateFileInDir() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	dir := "dir"
	path := fmt.Sprintf("%s/file", dir)
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

	// Path should be added to the file cache, including directory
	_, err = os.Stat(suite.cache_path + "/" + dir)
	suite.assert.True(err == nil || os.IsExist(err))
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestCreateFileCreateEmptyFile() {
	defer suite.cleanupTest()
	// Configure to create empty files so we create the file in storage
	createEmptyFile := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path, createEmptyFile, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file2"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty()) // Handle should not be dirty since it was written to storage

	// Path should be added to the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestCreateFileInDirCreateEmptyFile() {
	defer suite.cleanupTest()
	// Configure to create empty files so we create the file in storage
	createEmptyFile := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path, createEmptyFile, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	dir := "dir"
	path := fmt.Sprintf("%s/file", dir)
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0777})
	suite.assert.NoError(err)
	f, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty()) // Handle should be dirty since it was not created in storage

	// Path should be added to the file cache, including directory
	_, err = os.Stat(suite.cache_path + "/" + dir)
	suite.assert.True(err == nil || os.IsExist(err))
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage, including directory
	_, err = os.Stat(suite.fake_storage_path + "/" + dir)
	suite.assert.True(err == nil || os.IsExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestSyncFile() {
	defer suite.cleanupTest()
	path := "file3"

	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// On a sync we open, sync, flush and close
	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777, Flags: os.O_RDWR})
	suite.assert.NoError(err)
	err = suite.fileCache.SyncFile(internal.SyncFileOptions{Handle: handle})
	suite.assert.NoError(err)
	testData := "test data"
	data := []byte(testData)
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Path should not be in file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))

	path = "file.fsync"
	suite.fileCache.syncToFlush = true
	handle, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())
	err = suite.fileCache.SyncFile(internal.SyncFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.fileCache.syncToFlush = false
}

func (suite *fileCacheTestSuite) TestDeleteFile() {
	defer suite.cleanupTest()
	path := "file4"

	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Path should not be in file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
}

// Case 2 Test cover when the file does not exist in storage but it exists in the local cache.
// This can happen if createEmptyFile is false and the file hasn't been flushed yet.
func (suite *fileCacheTestSuite) TestDeleteFileCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file5"
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)

	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.Error(err)
	suite.assert.Equal(syscall.EIO, err)

	// Path should not be in local cache (since we failed the operation)
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestDeleteFileError() {
	defer suite.cleanupTest()
	path := "file6"
	err := suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.ENOENT, err)
}

// isDownloadRequired decides whether OpenFile downloads a file: when it has no local copy, when the cache policy
// doesn't know the local copy or timeout-sec has passed, and, once refresh-sec has passed since the download, when
// storage has a newer time or another size; when storage has the same, refresh-sec starts over. A file with open
// handles keeps its local copy, and so does a file that storage doesn't have. Storage is asked only when a download may
// follow, and the local copy counts as stale when it is to be replaced.
func (suite *fileCacheTestSuite) TestIsDownloadRequired() {
	const name = "file"
	localData := []byte("local copy")
	localTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	storageAttr := func(mtime time.Time, size int64) *internal.ObjAttr {
		return &internal.ObjAttr{Path: name, Name: name, Mtime: mtime, Size: size, Mode: 0644}
	}
	unchanged := storageAttr(localTime, int64(len(localData)))

	tests := []struct {
		name          string
		local         bool          // the file has a local copy
		notInPolicy   bool          // the cache policy doesn't know the file
		expired       bool          // timeout-sec has passed since the local copy changed
		handles       int           // open handles
		refreshSec    uint32        // refresh-sec
		sinceDownload time.Duration // time since the local copy was downloaded; zero: it has no download time
		asksStorage   bool          // isDownloadRequired calls GetAttr, which returns storageAttr and storageErr
		storageAttr   *internal.ObjAttr
		storageErr    error
		required      bool
		restarts      bool // refresh-sec starts over: the local copy counts as downloaded now
	}{
		{name: "no local copy", asksStorage: true, storageAttr: unchanged, required: true},
		{name: "local copy", local: true},
		{name: "local copy not in cache policy", local: true, notInPolicy: true, asksStorage: true, storageAttr: unchanged, required: true},
		{name: "expired local copy", local: true, expired: true, asksStorage: true, storageAttr: unchanged, required: true},
		{name: "expired local copy with open handles", local: true, expired: true, handles: 1},
		{name: "refresh not due", local: true, refreshSec: 60, sinceDownload: time.Second},
		{name: "refresh due, unchanged in storage", local: true, refreshSec: 60, sinceDownload: time.Hour, asksStorage: true,
			storageAttr: unchanged, restarts: true},
		{name: "refresh due, newer in storage", local: true, refreshSec: 60, sinceDownload: time.Hour, asksStorage: true,
			storageAttr: storageAttr(localTime.Add(time.Minute), int64(len(localData))), required: true},
		{name: "refresh due, other size in storage", local: true, refreshSec: 60, sinceDownload: time.Hour, asksStorage: true,
			storageAttr: storageAttr(localTime, 2*int64(len(localData))), required: true},
		{name: "refresh due with open handles", local: true, handles: 1, refreshSec: 60, sinceDownload: time.Hour},
		{name: "refresh due without download time", local: true, refreshSec: 60, asksStorage: true, storageAttr: unchanged,
			restarts: true},
		{name: "storage lookup fails", asksStorage: true, storageErr: syscall.EIO, required: true},
		{name: "storage denies access", local: true, expired: true, asksStorage: true, storageErr: syscall.EACCES, required: true},
		{name: "refresh lookup fails", local: true, refreshSec: 60, sinceDownload: time.Hour, asksStorage: true,
			storageErr: syscall.EIO},
		{name: "not in storage", asksStorage: true, storageErr: syscall.ENOENT, required: true},
		// The local copy is all there is, for example because its upload failed.
		{name: "expired local copy not in storage", local: true, expired: true, asksStorage: true, storageErr: syscall.ENOENT},
		// attr_cache returns empty attributes with ENOENT, which aren't the file's.
		{name: "refresh due, not in storage", local: true, refreshSec: 60, sinceDownload: time.Hour, asksStorage: true,
			storageAttr: &internal.ObjAttr{}, storageErr: syscall.ENOENT},
	}

	for _, tt := range tests {
		suite.Run(tt.name, func() {
			mockCtrl := gomock.NewController(suite.T())
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
			defer cleanup()
			fc.cacheTimeout = 3600
			if tt.expired {
				fc.cacheTimeout = 0
			}
			fc.refreshSec = tt.refreshSec

			// Hold the file's lock, as OpenFile does.
			entry := fc.files.lock(name)
			defer fc.files.unlock(entry)
			if tt.local {
				path := filepath.Join(cachePath, name)
				suite.Require().NoError(os.WriteFile(path, localData, 0644))
				suite.Require().NoError(os.Chtimes(path, localTime, localTime))
			}
			if !tt.notInPolicy {
				fc.policy.CacheValid(name)
			}
			for range tt.handles {
				entry.addHandle(&openFile{})
			}
			if tt.sinceDownload != 0 {
				entry.downloadTime = time.Now().Add(-tt.sinceDownload)
			}
			downloadTime := entry.downloadTime
			// gomock fails the test on a GetAttr that the case doesn't expect.
			if tt.asksStorage {
				mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(tt.storageAttr, tt.storageErr)
			}

			decision, err := fc.isDownloadRequired(name, entry)
			wantAttr := tt.storageAttr
			if tt.storageErr != nil {
				suite.ErrorIs(err, tt.storageErr)
				wantAttr = nil
			} else {
				suite.NoError(err)
			}
			suite.Equal(tt.required, decision.required, "required")
			suite.Equal(tt.local, decision.localExists, "localExists")
			suite.Same(wantAttr, decision.attr, "attr")
			suite.Equal(tt.required, entry.localStale.Load(), "localStale")
			if tt.restarts {
				suite.WithinDuration(time.Now(), entry.downloadTime, time.Minute, "downloadTime")
			} else {
				suite.Equal(downloadTime, entry.downloadTime, "downloadTime")
			}
		})
	}
}

func (suite *fileCacheTestSuite) TestOpenFileNotInCache() {
	defer suite.cleanupTest()
	path := "file7"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// loop until file does not exist - done due to async nature of eviction
	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	// Download is required
	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())

	// File should exist in cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestOpenFileInCache() {
	defer suite.cleanupTest()
	path := "file8"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Download is required
	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())

	// File should exist in cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

// Tests for GetProperties in OpenFile should be done in E2E tests
// - there is no good way to test it here with a loopback FS without a mock component.

func (suite *fileCacheTestSuite) TestCloseFile() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file9"

	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	// The file is in the cache but not in storage (see TestCreateFileInDirCreateEmptyFile)

	// CloseFile
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// loop until file does not exist - done due to async nature of eviction
	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	suite.assert.False(suite.fileCache.policy.IsCached(path)) // File should be invalidated
	// File should not be in cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
	// File should be in storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestCloseFileTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	cacheTimeout := 5
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path, cacheTimeout, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file10"

	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	// The file is in the cache but not in storage (see TestCreateFileInDirCreateEmptyFile)

	// CloseFile
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.True(suite.fileCache.policy.IsCached(path)) // File stays cached until the timeout expires

	// File should be in cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// File should be in storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// loop until file does not exist - done due to async nature of eviction
	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < (cacheTimeout*3) && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}

	// File should not be in cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))

	// File should be in storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestReadFileEmpty() {
	defer suite.cleanupTest()
	// Setup
	file := "file11"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	d, err := suite.fileCache.ReadFile(internal.ReadFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.Empty(d)
}

func (suite *fileCacheTestSuite) TestReadFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file12"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	d, err := suite.fileCache.ReadFile(internal.ReadFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestReadFileNoFlush() {
	defer suite.cleanupTest()
	// Setup
	file := "file13"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	d, err := suite.fileCache.ReadFile(internal.ReadFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestReadFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file14"
	handle := handlemap.NewHandle(file)
	data, err := suite.fileCache.ReadFile(internal.ReadFileOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Nil(data)
}

func (suite *fileCacheTestSuite) TestReadInBufferEmpty() {
	defer suite.cleanupTest()
	// Setup
	file := "file15"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	data := make([]byte, 0)
	length, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(0, length)
	suite.assert.Empty(data)
}

func (suite *fileCacheTestSuite) TestReadInBufferNoFlush() {
	defer suite.cleanupTest()
	// Setup
	file := "file16"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	length, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output})
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)
}

func (suite *fileCacheTestSuite) TestReadInBuffer() {
	defer suite.cleanupTest()
	// Setup
	file := "file17"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	length, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output})
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)
}

func (suite *fileCacheTestSuite) TestReadInBufferErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file18"
	handle := handlemap.NewHandle(file)
	length, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, length)
}

func (suite *fileCacheTestSuite) TestWriteFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file19"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	handle.Flags.Clear(handlemap.HandleFlagDirty) // Technically create file will mark it as dirty, we just want to check write file updates the dirty flag, so temporarily set this to false
	testData := "test data"
	data := []byte(testData)
	length, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})

	suite.assert.NoError(err)
	suite.assert.Equal(len(data), length)
	// Check that the local cache updated with data
	d, _ := os.ReadFile(suite.cache_path + "/" + file)
	suite.assert.Equal(data, d)
	suite.assert.True(handle.Dirty())
}

func (suite *fileCacheTestSuite) TestWriteFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file20"
	handle := handlemap.NewHandle(file)
	bytesWritten, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, bytesWritten)
}

func (suite *fileCacheTestSuite) TestFlushFileEmpty() {
	defer suite.cleanupTest()
	// Setup
	file := "file21"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	// Path should not be in fake storage
	_, err := os.Stat(suite.fake_storage_path + "/" + file)
	suite.assert.True(os.IsNotExist(err))

	// Flush the Empty File
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + file)
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestFlushFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file22"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + file)
	suite.assert.True(os.IsNotExist(err))

	// Flush the Empty File
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + file)
	suite.assert.True(err == nil || os.IsExist(err))
	// Check that fake_storage updated with data
	d, _ := os.ReadFile(suite.fake_storage_path + "/" + file)
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestFlushFileRestoresUploadMode() {
	for _, tc := range []struct {
		name      string
		uploadErr error
	}{
		{name: "success"},
		{name: "failure", uploadErr: syscall.EIO},
	} {
		suite.Run(tc.name, func() {
			mockCtrl := gomock.NewController(suite.T())
			defer mockCtrl.Finish()
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
			defer cleanup()

			const name = "upload"
			handle := suite.createFileForFlush(fc, name)
			defer handle.GetFileObject().Close()
			_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: []byte("data")})
			suite.Require().NoError(err)
			path := filepath.Join(cachePath, name)
			suite.Require().NoError(os.Chmod(path, 0200))

			ordinary, err := os.Open(path)
			if err == nil {
				suite.Require().NoError(ordinary.Close())
				suite.T().Skip("ordinary open succeeded; permission fallback cannot be exercised")
			}
			suite.Require().ErrorIs(err, fs.ErrPermission)

			mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(opts internal.CopyFromFileOptions) error {
				info, err := opts.File.Stat()
				suite.Require().NoError(err)
				suite.Equal(fs.FileMode(0644), info.Mode().Perm(), "read permission must remain during upload")
				data, err := io.ReadAll(opts.File)
				suite.NoError(err)
				suite.Equal("data", string(data))
				return tc.uploadErr
			})

			err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
			if tc.uploadErr != nil {
				suite.ErrorIs(err, tc.uploadErr)
			} else {
				suite.NoError(err)
			}
			info, err := os.Stat(path)
			suite.Require().NoError(err)
			suite.Equal(fs.FileMode(0200), info.Mode().Perm())
			suite.Equal(tc.uploadErr != nil, handle.Dirty())
		})
	}
}

func (suite *fileCacheTestSuite) TestFlushFileReportsModeRestoreFailure() {
	for _, tc := range []struct {
		name      string
		uploadErr error
	}{
		{name: "uploaded"},
		{name: "upload-failed", uploadErr: syscall.EIO},
	} {
		suite.Run(tc.name, func() {
			fc, next, cachePath, cleanup := suite.setupMockFileCacheForFlush(gomock.NewController(suite.T()))
			defer cleanup()
			handle := suite.createFileForFlush(fc, "upload")
			cached := handle.GetFileObject()
			defer cached.Close()
			suite.Require().NoError(cached.Chmod(0200))
			ordinary, err := os.Open(filepath.Join(cachePath, "upload"))
			if err == nil {
				suite.Require().NoError(ordinary.Close())
				suite.T().Skip("ordinary open succeeded; permission fallback cannot be exercised")
			}
			suite.Require().ErrorIs(err, fs.ErrPermission)

			var upload *os.File
			next.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(opts internal.CopyFromFileOptions) error {
				upload = opts.File
				suite.Require().NoError(cached.Close())
				return tc.uploadErr
			})
			err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
			suite.ErrorIs(err, os.ErrClosed, "restoration errors must reach the flush caller")
			if tc.uploadErr != nil {
				suite.ErrorIs(err, tc.uploadErr, "cleanup must not hide an upload failure")
			}
			suite.True(handle.Dirty())
			suite.False(handle.Flags.IsSet(handlemap.HandleFlagFlushing))
			_, err = upload.Stat()
			suite.ErrorIs(err, os.ErrClosed, "cleanup must still close the upload descriptor")
		})
	}
}

func (suite *fileCacheTestSuite) TestFlushFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file23"
	handle := handlemap.NewHandle(file)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	err := suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
}

// setupMockFileCacheForFlush creates a file cache backed by a gomock NextComponent
// and returns (fileCache, mockComponent, cachePath, cleanup).
// The caller must defer cleanup() to stop the independent file cache and remove its temp dir.
// The suite-level loopback and fileCache are left running throughout and are not affected.
func (suite *fileCacheTestSuite) setupMockFileCacheForFlush(mockCtrl *gomock.Controller) (*FileCache, *internal.MockComponent, string, func()) {
	return suite.setupMockFileCacheForFlushWithTimeout(mockCtrl, 0)
}

func (suite *fileCacheTestSuite) setupMockFileCacheForFlushWithTimeout(mockCtrl *gomock.Controller, timeout int) (*FileCache, *internal.MockComponent, string, func()) {
	mockComponent := internal.NewMockComponent(mockCtrl)
	mockComponent.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	mockComponent.EXPECT().Stop().Return(nil).Times(1)
	fc, cachePath, cleanup := suite.setupFileCacheForFlush(mockComponent, timeout)
	return fc, mockComponent, cachePath, cleanup
}

func (suite *fileCacheTestSuite) setupFileCacheForFlush(next internal.Component, timeout int) (*FileCache, string, func()) {
	cachePath := filepath.Join(suite.T().TempDir(), "file_cache")
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: %d", cachePath, timeout)

	// Overwrite global config to configure the independent FileCache, then immediately
	// restore the original config so the suite-level components are unaffected.
	err := config.ReadConfigFromReader(strings.NewReader(cfg))
	suite.assert.NoError(err)

	fcComp := NewFileCacheComponent()
	fcComp.SetNextComponent(next)
	err = fcComp.Configure(true)
	suite.assert.NoError(err)

	// Restore the suite's original config so subsequent suite-level operations work correctly.
	err = config.ReadConfigFromReader(strings.NewReader(suite.configString))
	suite.assert.NoError(err)

	err = next.Start(context.Background())
	suite.assert.NoError(err)
	err = fcComp.Start(context.Background())
	suite.assert.NoError(err)

	fc := fcComp.(*FileCache)

	cleanup := func() {
		_ = fc.Stop()
		_ = next.Stop()
		os.RemoveAll(cachePath)
	}

	return fc, cachePath, cleanup
}

// addOpenHandle makes fc count one more open handle for the named file, as OpenFile does.
func addOpenHandle(fc *FileCache, name string) {
	entry := fc.files.lock(name)
	entry.addHandle(&openFile{})
	fc.files.unlock(entry)
}

// trackHandle makes fc count a handle that the test made for the file of its name, as if OpenFile had returned it.
func trackHandle(fc *FileCache, handle *handlemap.Handle) {
	entry := fc.files.lock(handle.Path)
	of := &openFile{}
	entry.addHandle(of)
	handle.SetValue(openFileKey, of)
	fc.files.unlock(entry)
}

// openHandles returns the number of open handles that fc counts for the named file.
func openHandles(fc *FileCache, name string) int {
	entry := fc.files.lock(name)
	defer fc.files.unlock(entry)
	return len(entry.handles)
}

// chmodPending reports whether fc has to set the named file's mode in storage after its next upload.
func chmodPending(fc *FileCache, name string) bool {
	v, ok := fc.files.entries.Load(name)
	return ok && v.(*fileEntry).chmodPending.Load()
}

// downloadTime returns when fc downloaded the named file's local copy, or zero.
func downloadTime(fc *FileCache, name string) time.Time {
	entry := fc.files.lock(name)
	defer fc.files.unlock(entry)
	return entry.downloadTime
}

// TestFlushFileConcurrent verifies that concurrent FlushFile calls for the same file
// are serialized by the per-file lock.
//
// The mock NextComponent's CopyFromFile tracks the number of concurrent in-flight
// uploads via an atomic counter and sleeps briefly to widen the race window.
// If two uploads ever overlap (counter > 1), the mock returns an error that mimics
// the Azure Storage InvalidBlockList failure.
// With the per-file lock this can never happen; without it, the overlapping calls
// would cause the test to fail.
func (suite *fileCacheTestSuite) TestFlushFileConcurrent() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// Create a real local file in the cache (createEmptyFile=false means no NextComponent call).
	path := "concurrent_flush.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("concurrent flush test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	trackHandle(fc, handle)

	// Track concurrent in-flight CopyFromFile calls.
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	// The mock CopyFromFile blocks briefly so that without serialization,
	// multiple goroutines would be inside it at the same time.
	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			// Record the high-water mark of concurrent callers.
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}

			// Hold the "upload" open long enough for other goroutines to arrive.
			time.Sleep(50 * time.Millisecond)

			inFlight.Add(-1)

			if cur > 1 {
				// This is what Azure Storage would return when two PutBlockList calls race.
				return fmt.Errorf("InvalidBlockList: concurrent upload detected (%d in-flight)", cur)
			}
			return nil
		}).
		AnyTimes()

	// Launch concurrent flushes (simulating multiple libfuse_flush calls from dup'd fds).
	concurrency := 5
	var wg sync.WaitGroup
	errs := make([]error, concurrency)
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func(idx int) {
			defer wg.Done()
			// Re-dirty the handle before each flush so that the fast-path dirty check
			// doesn't skip the upload. In the real world each fd's close sets dirty via
			// libfuse_flush (fileHandle.dirty != 0).
			handle.Flags.Set(handlemap.HandleFlagDirty)
			errs[idx] = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		suite.assert.NoError(e, "FlushFile goroutine %d returned error: %v", i, e)
	}

	// The per-file lock must have serialized all uploads; at no point should more
	// than one CopyFromFile have been in-flight simultaneously.
	suite.assert.EqualValues(1, maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized", maxInFlight.Load())

	f.Close()
}

// TestFlushFileConcurrentWithRelease verifies that a concurrent FlushFile call
// (from libfuse_flush) and ReleaseFile (close) are properly serialized so that
// CopyFromFile never runs in parallel.
func (suite *fileCacheTestSuite) TestFlushFileConcurrentWithRelease() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	path := "concurrent_flush_release.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("concurrent flush release test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	trackHandle(fc, handle)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			if cur > 1 {
				return fmt.Errorf("InvalidBlockList: concurrent upload detected (%d in-flight)", cur)
			}
			return nil
		}).
		AnyTimes()

	// Start a concurrent flush to simulate libfuse_flush from a dup'd fd.
	var wg sync.WaitGroup
	var flushErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		flushErr = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()

	// ReleaseFile on the same handle races with the flush above.
	// releaseFileInternal calls FlushFile internally, so both paths compete.
	releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})

	wg.Wait()
	suite.assert.NoError(flushErr, "concurrent FlushFile should not fail")
	suite.assert.NoError(releaseErr, "ReleaseFile should not fail")
	suite.assert.EqualValues(1, maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized", maxInFlight.Load())
}

// TestFlushFileSyncFileConcurrent verifies that SyncFile (which calls FlushFile internally
// when syncToFlush is enabled) and a direct FlushFile call are serialized so that
// CopyFromFile never runs concurrently.
func (suite *fileCacheTestSuite) TestFlushFileSyncFileConcurrent() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()
	fc.syncToFlush = true

	path := "sync_flush_concurrent.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("sync flush concurrent test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	trackHandle(fc, handle)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			if cur > 1 {
				return fmt.Errorf("InvalidBlockList: concurrent upload detected (%d in-flight)", cur)
			}
			return nil
		}).
		AnyTimes()

	// Launch concurrent SyncFile (calls FlushFile internally) and direct FlushFile.
	var wg sync.WaitGroup
	var syncErr, flushErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		syncErr = fc.SyncFile(internal.SyncFileOptions{Handle: handle})
	}()
	go func() {
		defer wg.Done()
		flushErr = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()
	wg.Wait()

	suite.assert.NoError(syncErr, "SyncFile should not fail")
	suite.assert.NoError(flushErr, "FlushFile should not fail")
	suite.assert.EqualValues(1, maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized", maxInFlight.Load())

	f.Close()
}

// expectBlockingUploads makes the mock CopyFromFile read the file it is asked to upload and report that snapshot.
// The first upload then waits for finishFirstUpload to be closed, so the test can act while it is in progress.
func expectBlockingUploads(mockComponent *internal.MockComponent, times int) (snapshots chan []byte, finishFirstUpload chan struct{}) {
	snapshots = make(chan []byte, times)
	finishFirstUpload = make(chan struct{})
	uploads := 0
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(opts internal.CopyFromFileOptions) error {
		data, err := io.ReadAll(opts.File)
		if err != nil {
			return err
		}
		snapshots <- data
		// Uploads of a file are serialized by FlushFile, so this counter needs no locking.
		uploads++
		if uploads == 1 {
			<-finishFirstUpload
		}
		return nil
	}).Times(times)
	return snapshots, finishFirstUpload
}

// createFileForFlush creates a file through the file cache, with default permissions so no chmod is replayed on upload
func (suite *fileCacheTestSuite) createFileForFlush(fc *FileCache, name string) *handlemap.Handle {
	handle, err := fc.CreateFile(internal.CreateFileOptions{Name: name, Mode: common.DefaultFilePermissionBits})
	suite.Require().NoError(err)
	return handle
}

// flushAsync runs FlushFile in the background. The result is delivered even if FlushFile does not return normally
// (e.g. on an unexpected mock call), so that the test fails instead of hanging.
func flushAsync(fc *FileCache, handle *handlemap.Handle) <-chan error {
	done := make(chan error, 1)
	go func() {
		err := fmt.Errorf("FlushFile of %s did not return", handle.Path)
		defer func() { done <- err }()
		err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()
	return done
}

// nextUpload waits for the next upload to read the file and returns the data it read
func (suite *fileCacheTestSuite) nextUpload(snapshots chan []byte) []byte {
	select {
	case data := <-snapshots:
		return data
	case <-time.After(30 * time.Second):
		suite.FailNow("timed out waiting for the file to be uploaded")
		return nil
	}
}

// assertUploaded checks the content sent to storage by the next upload, which must have happened already.
func (suite *fileCacheTestSuite) assertUploaded(snapshots chan []byte, want []byte) {
	select {
	case got := <-snapshots:
		suite.assert.Equal(want, got)
	default:
		suite.Fail("file was not uploaded again, storage keeps a stale copy")
	}
}

// TestFlushFileWriteDuringUpload: a flush (e.g. a forked child closing its copy of the fd) uploads a snapshot of the
// file while the application keeps writing through the same handle. The flush on close must upload those writes too,
// instead of finding the handle clean and leaving the stale snapshot in storage (issue #2348).
func (suite *fileCacheTestSuite) TestFlushFileWriteDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "write_during_upload.mp3")
	defer handle.GetFileObject().Close()

	first, second := []byte("first half,"), []byte("second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: first})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(first, suite.nextUpload(snapshots))

	// The application writes the rest of the file while the snapshot is uploaded, then closes the file.
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: int64(len(first)), Data: second})
	suite.assert.NoError(err)
	finalFlush := flushAsync(fc, handle)

	// Give the final flush time to queue up behind the upload in progress.
	time.Sleep(50 * time.Millisecond)
	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.NoError(<-finalFlush)

	suite.assertUploaded(snapshots, append(first, second...))
	suite.assert.False(handle.Dirty())
}

// TestReleaseFileAfterWriteDuringUpload: same as above, but the file is closed only after the earlier upload completed.
// The writes that landed during that upload must keep the handle dirty, so that release uploads them.
func (suite *fileCacheTestSuite) TestReleaseFileAfterWriteDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "release_after_write_during_upload.mp3")

	first, second := []byte("first half,"), []byte("second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: first})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(first, suite.nextUpload(snapshots))

	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: int64(len(first)), Data: second})
	suite.assert.NoError(err)

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.True(handle.Dirty(), "write made during the upload must keep the handle dirty")

	err = fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assertUploaded(snapshots, append(first, second...))
	suite.assert.False(handle.Dirty())
}

// TestFlushFileTruncateDuringUpload: same as TestFlushFileWriteDuringUpload, but the application truncates the file
// through its open handle (ftruncate) while the snapshot is uploaded. The truncation must reach storage as well.
func (suite *fileCacheTestSuite) TestFlushFileTruncateDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "truncate_during_upload.mp3")
	defer handle.GetFileObject().Close()

	data := []byte("first half,second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(data, suite.nextUpload(snapshots))

	err = fc.TruncateFile(internal.TruncateFileOptions{Handle: handle, Name: handle.Path, OldSize: -1, NewSize: 10})
	suite.assert.NoError(err)

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.True(handle.Dirty(), "truncation made during the upload must keep the handle dirty")

	err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assertUploaded(snapshots, data[:10])
	suite.assert.False(handle.Dirty())
}

// TestFlushFileWaitsForUploadInProgress: a flush with nothing new to upload must not return while another flush of
// the same handle is still uploading, so that close() only succeeds once the data is in storage. It must not upload
// the file again either.
func (suite *fileCacheTestSuite) TestFlushFileWaitsForUploadInProgress() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "flush_waits_for_upload.mp3")
	defer handle.GetFileObject().Close()

	data := []byte("complete file")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 1)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(data, suite.nextUpload(snapshots))
	suite.assert.True(handle.Dirty(), "handle must not look clean while its data is being uploaded")

	secondFlush := flushAsync(fc, handle)
	select {
	case <-secondFlush:
		suite.Fail("flush returned while the upload of the file was still in progress")
	case <-time.After(100 * time.Millisecond):
	}

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.NoError(<-secondFlush)
	suite.assert.False(handle.Dirty())
}

// TestFlushFileUploadFailureKeepsDirty: a failed upload must leave the handle dirty, so the next flush retries it.
func (suite *fileCacheTestSuite) TestFlushFileUploadFailureKeepsDirty() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "flush_upload_failure.mp3")
	defer handle.GetFileObject().Close()

	gomock.InOrder(
		mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.EIO),
		mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(nil),
	)

	err := fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.Equal(syscall.EIO, err)
	suite.assert.True(handle.Dirty())
	suite.assert.False(handle.Flags.IsSet(handlemap.HandleFlagFlushing))

	err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
}

// TestReleaseFileUploadFailureFreesHandle: don't leak the handle on failed upload
func (suite *fileCacheTestSuite) TestReleaseFileUploadFailureFreesHandle() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	name := "release_upload_failure.mp3"
	handle := suite.createFileForFlush(fc, name)
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.EIO)

	err := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.Equal(syscall.EIO, err)
	suite.assert.ErrorIs(handle.GetFileObject().Close(), os.ErrClosed, "local file must be closed")
	suite.assert.Zero(openHandles(fc, name))
}

func (suite *fileCacheTestSuite) TestGetAttrCase1() {
	defer suite.cleanupTest()
	// Setup
	file := "file24"
	// Create files directly in "fake_storage"
	_, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
}

func (suite *fileCacheTestSuite) TestGetAttrCase2() {
	defer suite.cleanupTest()
	// Setup
	file := "file25"
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
}

func (suite *fileCacheTestSuite) TestGetAttrCase3() {
	defer suite.cleanupTest()
	// Setup
	file := "file26"
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file, NewSize: 1024})
	suite.assert.NoError(err)
	// Create the files in fake_storage and simulate different sizes
	//suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777}) // Length is default 0

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(1024, attr.Size)
}

func (suite *fileCacheTestSuite) TestGetAttrCase4() {
	defer suite.cleanupTest()
	// Setup
	file := "file27"
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	createHandle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(createHandle)

	size := (100 * 1024 * 1024)
	data := make([]byte, size)

	written, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: createHandle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(size, written)

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Wait  file is evicted
	_, err = os.Stat(suite.cache_path + "/" + file)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + file)
	}
	suite.assert.True(os.IsNotExist(err))

	// open the file in parallel and try getting the size of file while open is ongoing
	var (
		openWG     sync.WaitGroup
		openHandle *handlemap.Handle
		openErr    error
	)
	fc := suite.fileCache
	openWG.Add(1)
	go func() {
		defer openWG.Done()
		openHandle, openErr = fc.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0666})
	}()

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(size, attr.Size)

	openWG.Wait()
	suite.assert.NoError(openErr)
	if openHandle != nil {
		suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle}))
	}
}

// func (suite *fileCacheTestSuite) TestGetAttrError() {
// defer suite.cleanupTest()
// 	// Setup
// 	name := "file"
// 	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: name})
// 	suite.assert.NotNil(err)
// 	suite.assert.EqualValues(syscall.ENOENT, err)
// 	suite.assert.EqualValues("", attr.Name)
// }

func (suite *fileCacheTestSuite) TestRenameFileNotInCache() {
	defer suite.cleanupTest()
	// Setup
	src := "source1"
	dst := "destination1"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	_, err = os.Stat(suite.cache_path + "/" + src)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + src)
	}
	suite.assert.True(os.IsNotExist(err))

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	_, err = os.Stat(suite.fake_storage_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + dst) // Dst does exist
	suite.assert.True(err == nil || os.IsExist(err))
}

func (suite *fileCacheTestSuite) TestRenameFileInCache() {
	defer suite.cleanupTest()
	// Setup
	src := "source2"
	dst := "destination2"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: src, Mode: 0666})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	_, err = os.Stat(suite.cache_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + dst) // Dst does exist
	suite.assert.True(err == nil || os.IsExist(err))

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)

	// With a zero timeout, rename queues the cached destination for deletion.
	suite.assert.Eventually(func() bool {
		_, err := os.Stat(suite.cache_path + "/" + dst)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
}

// TestValidateObjectName checks containment and canonical names, so policy and lock keys agree.
func (suite *fileCacheTestSuite) TestValidateObjectName() {
	defer suite.cleanupTest()

	// Canonical names within the cache root must be accepted.
	validNames := []string{
		"",
		"file",
		"dir/file",
		"a/b/c/file.txt",
		"a..b",
		"..file",
	}
	for _, name := range validNames {
		suite.assert.NoError(suite.fileCache.validateObjectName(name), "expected %q to be valid", name)
	}

	// Reject aliases as well as escaping paths and backslashes, which Azure treats as '/'.
	invalidNames := []string{
		".",
		"./",
		"..",
		"../file",
		"../../etc/crontab",
		"a/../../escape",
		"a/b/../../../escape",
		"../" + filepath.Base(suite.cache_path) + "/file",
		"/etc/crontab",
		`../dir\file`,
		`..\..\etc\crontab`,
		`dir\file`,
		"./file",
		"a/./b",
		"dir//file",
		"dir/file/",
		"dir/../file",
	}
	for _, name := range invalidNames {
		suite.assert.Equal(syscall.EINVAL, suite.fileCache.validateObjectName(name), "expected %q to be rejected", name)
	}
}

// TestRenameFilePathTraversal verifies that a rename cannot overwrite a file
// outside the cache, whether the destination uses "/" or "\" separators.
func (suite *fileCacheTestSuite) TestRenameFilePathTraversal() {
	defer suite.cleanupTest()

	// Create a canary file outside the cache root that must not be overwritten.
	victim := filepath.Join(filepath.Dir(suite.cache_path), "file_cache_victim")
	err := os.WriteFile(victim, []byte("original"), 0644)
	suite.assert.NoError(err)
	defer os.Remove(victim)

	src := "payload"
	createHandle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Build a destination that escapes the cache root and lands on the victim.
	rel, err := filepath.Rel(suite.cache_path, victim)
	suite.assert.NoError(err)
	suite.assert.True(strings.HasPrefix(rel, ".."))

	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: rel})
	suite.assert.Error(err)
	suite.assert.Equal(syscall.EINVAL, err)

	// Azure Storage treats '\' as '/', so a backslash name is rejected and never reaches storage.
	backslash := `..\` + filepath.Base(victim)
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: backslash})
	suite.assert.Equal(syscall.EINVAL, err)
	_, err = os.Stat(filepath.Join(suite.fake_storage_path, backslash))
	suite.assert.True(os.IsNotExist(err))

	// The victim file must remain untouched.
	data, err := os.ReadFile(victim)
	suite.assert.NoError(err)
	suite.assert.Equal("original", string(data))
}

// TestFileCachePathTraversalRejected verifies that all name-taking file-cache
// operations reject paths that escape the cache root, covering ".." traversal
// and absolute-path results.
func (suite *fileCacheTestSuite) TestFileCachePathTraversalRejected() {
	defer suite.cleanupTest()

	escapingNames := []string{
		".",
		"./",
		"../escape",
		"../../etc/crontab",
		"a/../../escape",
		"../" + filepath.Base(suite.cache_path) + "/file",
		"/",
		"/absolute",
		`../dir\file`,
		"./file",
		"dir/./file",
		"dir//file",
		"dir/file//",
		"dir/./file/",
		"dir//file/",
		"dir/../file",
	}

	for _, name := range escapingNames {
		_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "CreateFile should reject %s", name)

		_, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "OpenFile should reject %s", name)

		err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "DeleteFile should reject %s", name)

		err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "DeleteDir should reject %s", name)

		err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: name, NewSize: 0})
		suite.assert.Equal(syscall.EINVAL, err, "TruncateFile should reject %s", name)

		err = suite.fileCache.Chmod(internal.ChmodOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "Chmod should reject %s", name)

		err = suite.fileCache.Chown(internal.ChownOptions{Name: name, Owner: 0, Group: 0})
		suite.assert.Equal(syscall.EINVAL, err, "Chown should reject %s", name)

		_, err = suite.fileCache.GetAttr(internal.GetAttrOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "GetAttr should reject %s", name)

		_, err = suite.fileCache.ReadDir(internal.ReadDirOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "ReadDir should reject %s", name)

		_, _, err = suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "StreamDir should reject %s", name)

		suite.assert.False(suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: name}),
			"IsDirEmpty should report not empty for %s", name)

		err = suite.fileCache.FileUsed(name)
		suite.assert.Equal(syscall.EINVAL, err, "FileUsed should reject %s", name)

		err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: name, Dst: "safe"})
		suite.assert.Equal(syscall.EINVAL, err, "RenameFile should reject src %s", name)

		err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: "safe", Dst: name})
		suite.assert.Equal(syscall.EINVAL, err, "RenameFile should reject dst %s", name)

		err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: name, Dst: "safe"})
		suite.assert.Equal(syscall.EINVAL, err, "RenameDir should reject src %s", name)

		err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: "safe", Dst: name})
		suite.assert.Equal(syscall.EINVAL, err, "RenameDir should reject dst %s", name)
	}
}

func (suite *fileCacheTestSuite) TestRenameFileCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	src := "source3"
	dst := "destination3"
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0777})
	suite.assert.NoError(err)

	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.Error(err)
	suite.assert.Equal(syscall.EIO, err)

	// Src should be in local cache (since we failed the operation)
	_, err = os.Stat(suite.cache_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))
	// Src should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + src)
	suite.assert.True(os.IsNotExist(err))
	// Dst should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + dst)
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestRenameFileAndCacheCleanup() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 10\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	src := "source4"
	dst := "destination4"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: src, Mode: 0666})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	_, err = os.Stat(suite.cache_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.cache_path + "/" + dst) // Dst shall exists in cache
	suite.assert.True(err == nil || os.IsExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + dst) // Dst does exist
	suite.assert.True(err == nil || os.IsExist(err))

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)

	time.Sleep(5 * time.Second)                    // Check once before the cache cleanup that file exists
	_, err = os.Stat(suite.cache_path + "/" + dst) // Dst shall exists in cache
	suite.assert.True(err == nil || os.IsExist(err))

	time.Sleep(8 * time.Second)                    // Wait for the cache cleanup to occur
	_, err = os.Stat(suite.cache_path + "/" + dst) // Dst shall not exists in cache
	suite.assert.True(err == nil || os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestRenameFileAndCacheCleanupWithNoTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 0\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	src := "source5"
	dst := "destination5"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: src, Mode: 0666})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + src)
	suite.assert.True(err == nil || os.IsExist(err))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	_, err = os.Stat(suite.cache_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + src) // Src does not exist
	suite.assert.True(os.IsNotExist(err))
	_, err = os.Stat(suite.fake_storage_path + "/" + dst) // Dst does exist
	suite.assert.True(err == nil || os.IsExist(err))

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)

	// With a zero timeout, rename queues the cached destination for deletion.
	suite.assert.Eventually(func() bool {
		_, err := os.Stat(suite.cache_path + "/" + dst)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
}

// TestLateFsyncedReleaseKeepsReusedFile covers the kernel delivering a release after the application has
// renamed the fsynced file and created a new file with the same name.
func (suite *fileCacheTestSuite) TestLateFsyncedReleaseKeepsReusedFile() {
	defer suite.cleanupTest()
	fc := suite.fileCache
	tmp, final := "file_temp", "file"

	h0, err := fc.CreateFile(internal.CreateFileOptions{Name: tmp, Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h0, Data: []byte("round 1")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.SyncFile(internal.SyncFileOptions{Handle: h0}))
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h0}))
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: tmp, Dst: final}))

	h1, err := fc.CreateFile(internal.CreateFileOptions{Name: tmp, Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h1, Data: []byte("round 2")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h0}))
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h1}))

	for name, want := range map[string]string{final: "round 1", tmp: "round 2"} {
		data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, name))
		suite.NoError(err)
		suite.Equal(want, string(data), name)
	}
}

// A handle keeps its local copy open when RenameFile renames the copy, and closing the handle uploads what it wrote
// under the new name, also when a new file has reused the old name meanwhile, as when a log is rotated.
func (suite *fileCacheTestSuite) TestWritesAfterRenameReachNewName() {
	defer suite.cleanupTest()
	fc := suite.fileCache

	rotated, err := fc.CreateFile(internal.CreateFileOptions{Name: "log", Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: rotated, Data: []byte("before ")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: rotated}))
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "log", Dst: "log.1"}))

	reused, err := fc.CreateFile(internal.CreateFileOptions{Name: "log", Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: reused, Data: []byte("new log")})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: rotated, Offset: 7, Data: []byte("after rename")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: rotated}))
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: reused}))

	for name, want := range map[string]string{"log.1": "before after rename", "log": "new log"} {
		data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, name))
		suite.NoError(err)
		suite.Equal(want, string(data), name)
	}
}

// A file can be renamed into a directory that the cache has no local directory for, because none of its files are
// cached: the local copy moves there with its open handles, which upload what they write under the new name.
func (suite *fileCacheTestSuite) TestRenameIntoUncachedDirectory() {
	defer suite.cleanupTest()
	fc := suite.fileCache
	suite.Require().NoError(os.Mkdir(filepath.Join(suite.fake_storage_path, "archive"), 0755))

	h, err := fc.CreateFile(internal.CreateFileOptions{Name: "log", Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("before ")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h}))
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "log", Dst: "archive/log.1"}))
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: 7, Data: []byte("after rename")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))

	data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, "archive", "log.1"))
	suite.Require().NoError(err)
	suite.Equal("before after rename", string(data))
}

// libfuse doesn't delete a file that is open, or replace it with a rename: it renames the file to a hidden name in its
// directory, and deletes that name after the last handle closed. The handles follow the copy to the hidden name, which
// keeps it from eviction and lets GetAttr report its size, but what they write isn't uploaded under that name.
func (suite *fileCacheTestSuite) TestHandleOfHiddenCopyUploadsNothing() {
	defer suite.cleanupTest()
	fc := suite.fileCache
	const hidden = ".fuse_hidden0000000200000001"

	h, err := fc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("uploaded")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h}))

	// What libfuse does for unlink("file") while h is open:
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "file", Dst: hidden}))
	suite.Equal(1, openHandles(fc, hidden))
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: 8, Data: []byte(" and more")})
	suite.Require().NoError(err)
	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: hidden})
	suite.Require().NoError(err)
	suite.EqualValues(len("uploaded and more"), attr.Size)
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h}))
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))

	data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, hidden))
	suite.Require().NoError(err)
	suite.Equal("uploaded", string(data), "the hidden file must not get what the handle wrote after the deletion")
	suite.NoError(fc.DeleteFile(internal.DeleteFileOptions{Name: hidden}))
}

// Only libfuse's own hidden names count as hidden, so that files with similar names are uploaded as usual.
func (suite *fileCacheTestSuite) TestIsFuseHiddenName() {
	for name, hidden := range map[string]bool{
		".fuse_hidden0000000200000001":       true,
		"dir/.fuse_hidden000000020000000a":   true,
		".fuse_hidden":                       false,
		".fuse_hidden00000002000000011":      false,
		".fuse_hidden000000020000000A":       false, // libfuse writes lowercase hex digits
		".fuse_hidden00000002000000g1":       false,
		"report.fuse_hidden0000000200000001": false,
	} {
		suite.Equal(hidden, isFuseHiddenName(name), name)
	}
}

// setupReplacedLocalCopy opens report.txt for writing, and then renames new-report.txt over it. new-report.txt has a
// local copy too if srcCached is set. It returns the handle, which keeps report.txt's replaced copy open.
func (suite *fileCacheTestSuite) setupReplacedLocalCopy(srcCached bool) *handlemap.Handle {
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 3600\n  refresh-sec: 60\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	for name, data := range map[string]string{"report.txt": "old", "new-report.txt": "new"} {
		suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, name), []byte(data), 0644))
	}
	replaced, err := fc.OpenFile(internal.OpenFileOptions{Name: "report.txt", Flags: os.O_RDWR, Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: replaced, Data: []byte("changed")})
	suite.Require().NoError(err)
	if srcCached {
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: "new-report.txt", Flags: os.O_RDONLY, Mode: 0644})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	}

	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "new-report.txt", Dst: "report.txt"}))
	return replaced
}

// A handle of a local copy that a rename replaced doesn't count for the name: refresh-sec applies to the replacement
// while the handle is open. libfuse hides an open destination before such a rename, see
// TestHandleOfHiddenCopyUploadsNothing, but other callers replace it.
func (suite *fileCacheTestSuite) TestHandleOfReplacedCopyDoesntCount() {
	defer suite.cleanupTest()
	replaced := suite.setupReplacedLocalCopy(true)
	fc := suite.fileCache
	suite.Zero(openHandles(fc, "report.txt"))

	// Another client changes the file, and refresh-sec has passed since the replacement was downloaded.
	update := []byte("from another client")
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "report.txt"), update, 0644))
	entry := fc.files.lock("report.txt")
	entry.downloadTime = time.Now().Add(-time.Hour)
	fc.files.unlock(entry)

	h, err := fc.OpenFile(internal.OpenFileOptions{Name: "report.txt", Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	data := make([]byte, 2*len(update))
	n, err := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: data})
	suite.Require().NoError(err)
	suite.Equal(update, data[:n])
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: replaced}))
}

// Closing a handle of a local copy that a rename replaced uploads nothing: what it wrote belongs to no file, as on a
// local file system, and uploading the file of the name would replace what another client wrote since.
func (suite *fileCacheTestSuite) TestHandleOfReplacedCopyUploadsNothing() {
	defer suite.cleanupTest()
	replaced := suite.setupReplacedLocalCopy(true)

	update := []byte("from another client")
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "report.txt"), update, 0644))
	suite.Require().NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: replaced}))
	data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, "report.txt"))
	suite.Require().NoError(err)
	suite.Equal(update, data)
}

// When RenameFile can't rename the source's local copy, because the source has none, it deletes the destination's
// instead. A handle of the deleted copy doesn't count for the name either, and closing it uploads nothing.
func (suite *fileCacheTestSuite) TestHandleOfCopyDeletedByRenameUploadsNothing() {
	defer suite.cleanupTest()
	replaced := suite.setupReplacedLocalCopy(false)
	suite.Zero(openHandles(suite.fileCache, "report.txt"))

	suite.Require().NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: replaced}))
	data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, "report.txt"))
	suite.Require().NoError(err)
	suite.Equal("new", string(data))
}

// Closing a handle of a deleted file uploads nothing and succeeds, as on a local file system. libfuse hides an open
// file instead of deleting it, see TestHandleOfHiddenCopyUploadsNothing, but other callers delete it.
func (suite *fileCacheTestSuite) TestHandleOfDeletedCopyUploadsNothing() {
	defer suite.cleanupTest()
	fc := suite.fileCache

	h, err := fc.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("uploaded")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h}))
	suite.Require().NoError(fc.DeleteFile(internal.DeleteFileOptions{Name: "file"}))

	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: 8, Data: []byte(" and more")})
	suite.Require().NoError(err)
	suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	_, err = os.Stat(filepath.Join(suite.fake_storage_path, "file"))
	suite.ErrorIs(err, fs.ErrNotExist)
}

// ReleaseFile can wait for the lock of a handle's name while RenameFile renames the handle's local copy. It then
// stops counting the handle under the new name, so that no handle stays counted after it closed.
func (suite *fileCacheTestSuite) TestReleaseRacingRename() {
	defer suite.cleanupTest()
	fc := suite.fileCache

	for round := 0; round < 200; round++ {
		src, dst := fmt.Sprintf("src-%d", round), fmt.Sprintf("dst-%d", round)
		h, err := fc.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0644})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h})) // storage can rename only what it has

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			suite.NoError(fc.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst}))
		}()
		go func() {
			defer wg.Done()
			<-start
			suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		}()
		close(start)
		wg.Wait()
		suite.Require().Zero(openHandles(fc, src), "round %d", round)
		suite.Require().Zero(openHandles(fc, dst), "round %d", round)
	}
}

func (suite *fileCacheTestSuite) TestConcurrentCloseRenamePurge() {
	defer suite.cleanupTest()

	fc := suite.fileCache
	const closeCount = 1050
	const renameWorkers = 8
	const renameRounds = 12
	const openWorkers = 12

	stable := "stable"
	handle, err := fc.CreateFile(internal.CreateFileOptions{Name: stable, Mode: 0600})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: []byte("stable")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	handles := make([]*handlemap.Handle, closeCount)
	for i := range handles {
		handles[i], err = fc.OpenFile(internal.OpenFileOptions{Name: stable, Flags: os.O_RDONLY, Mode: 0600})
		suite.Require().NoError(err)
	}

	// Queue a backlog first so cleanup is still busy when the burst of closes and renames starts.
	for i := 0; i < 1000; i++ {
		fc.policy.CachePurge(fmt.Sprintf("unused-%d", i))
	}

	start := make(chan struct{})
	errs := make(chan error, closeCount+renameWorkers+openWorkers)
	var wg sync.WaitGroup
	run := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := fn(); err != nil {
				errs <- err
			}
		}()
	}

	for _, h := range handles {
		h := h
		run(func() error {
			return fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
		})
	}

	for worker := 0; worker < renameWorkers; worker++ {
		src := fmt.Sprintf("file_temp_%d", worker)
		dst := fmt.Sprintf("file_%d", worker)
		run(func() error {
			for round := 0; round < renameRounds; round++ {
				data := []byte(fmt.Sprintf("small file %d/%d", worker, round))
				h, err := fc.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0600})
				if err != nil {
					return fmt.Errorf("create %s: %w", src, err)
				}
				if _, err := fc.WriteFile(&internal.WriteFileOptions{Handle: h, Data: data}); err != nil {
					return fmt.Errorf("write %s: %w", src, err)
				}
				if err := fc.FlushFile(internal.FlushFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("flush %s: %w", src, err)
				}
				if err := fc.SyncFile(internal.SyncFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("sync %s: %w", src, err)
				}
				if err := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("release %s: %w", src, err)
				}
				if err := fc.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst}); err != nil {
					return fmt.Errorf("rename %s to %s: %w", src, dst, err)
				}
				h, err = fc.OpenFile(internal.OpenFileOptions{Name: dst, Flags: os.O_RDONLY, Mode: 0600})
				if err != nil {
					return fmt.Errorf("open %s: %w", dst, err)
				}
				buf := make([]byte, len(data))
				n, readErr := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: buf})
				releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
				if readErr != nil || n != len(data) || !bytes.Equal(buf, data) {
					return fmt.Errorf("read %s: got %q (%d bytes), error %v", dst, buf, n, readErr)
				}
				if releaseErr != nil {
					return fmt.Errorf("release %s: %w", dst, releaseErr)
				}
			}
			return nil
		})
	}

	for worker := 0; worker < openWorkers; worker++ {
		run(func() error {
			for i := 0; i < renameRounds; i++ {
				h, err := fc.OpenFile(internal.OpenFileOptions{Name: stable, Flags: os.O_RDONLY, Mode: 0600})
				if err != nil {
					return err
				}
				buf := make([]byte, len("stable"))
				n, readErr := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: buf})
				releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
				if readErr != nil || n != len(buf) || string(buf) != "stable" {
					return fmt.Errorf("stable read: got %q (%d bytes), error %v", buf, n, readErr)
				}
				if releaseErr != nil {
					return releaseErr
				}
			}
			return nil
		})
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	close(start)
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		suite.FailNow("close, rename, or open blocked behind cache eviction")
	}
	close(errs)
	for err := range errs {
		suite.NoError(err)
	}

	suite.Zero(openHandles(fc, stable))
	suite.Eventually(func() bool {
		_, err := os.Stat(filepath.Join(suite.cache_path, stable))
		return os.IsNotExist(err)
	}, 10*time.Second, 10*time.Millisecond)
}

func (suite *fileCacheTestSuite) TestTruncateFileNotInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file30"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chmod
	size := 1024
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: path, NewSize: int64(size)})
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	info, _ := os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.EqualValues(info.Size(), size)
}

func (suite *fileCacheTestSuite) TestTruncateFileInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file31"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0666})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chmod
	size := 1024
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: path, NewSize: int64(size)})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	info, _ := os.Stat(suite.cache_path + "/" + path)
	suite.assert.EqualValues(info.Size(), size)
	info, _ = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.EqualValues(info.Size(), size)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestTruncateFileCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file32"
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	suite.assert.NoError(err)

	size := 1024
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: path, NewSize: int64(size)})
	suite.assert.NoError(err)

	// Path should be in the file cache and size should be updated
	info, err := os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.EqualValues(info.Size(), size)

	// Path should not be in fake storage
	// With new changes we always download and then truncate so file will exists in local path
	// _, err = os.Stat(suite.fake_storage_path + "/" + path)
	// suite.assert.True(os.IsNotExist(err))
}

// Chmod must not wait for an upload of the same file, which can take minutes for a large file.
func (suite *fileCacheTestSuite) TestChmodDuringUpload() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	const name = "uploading"
	handle := suite.createFileForFlush(fc, name)
	uploading, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	release := func() { finishOnce.Do(func() { close(finish) }) }
	defer release()
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(internal.CopyFromFileOptions) error {
		close(uploading)
		<-finish
		return nil
	})
	opts := internal.ChmodOptions{Name: name, Mode: 0600}
	mockComponent.EXPECT().Chmod(opts).Return(nil)

	flushed := flushAsync(fc, handle)
	select {
	case <-uploading:
	case <-time.After(5 * time.Second):
		suite.FailNow("FlushFile did not start uploading")
	}
	chmodDone := make(chan error, 1)
	go func() { chmodDone <- fc.Chmod(opts) }()
	var err error
	select {
	case err = <-chmodDone:
	case <-time.After(5 * time.Second):
		suite.Fail("chmod waited for the upload of the same file")
		release()
		err = <-chmodDone
	}
	suite.NoError(err)

	release()
	suite.NoError(<-flushed)
	suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

// The upload of a local copy without read permission adds read permission until it is done. A Chmod during the
// upload, which doesn't wait for it, sets the mode that the copy keeps: the upload mustn't put back the mode it found,
// and the pending chmod that FlushFile sends to storage after the upload must have the mode that Chmod set.
func (suite *fileCacheTestSuite) TestChmodDuringUploadOfUnreadableFile() {
	// The upload adds read permission only when the process can't read the copy without it, which root can.
	probe := filepath.Join(suite.T().TempDir(), "probe")
	suite.Require().NoError(os.WriteFile(probe, nil, 0200))
	if f, err := os.Open(probe); err == nil {
		suite.Require().NoError(f.Close())
		suite.T().Skip("the process can read a file without read permission, as root can")
	}

	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// A mode other than the default records a pending chmod, for storage, which doesn't have the file yet.
	const name = "write-only"
	handle, err := fc.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0200})
	suite.Require().NoError(err)

	uploading, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	release := func() { finishOnce.Do(func() { close(finish) }) }
	defer release()
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(internal.CopyFromFileOptions) error {
		close(uploading)
		<-finish
		return nil
	})
	storageModes := make(chan fs.FileMode, 2) // Chmod's, then the pending chmod's
	mockComponent.EXPECT().Chmod(gomock.Any()).DoAndReturn(func(o internal.ChmodOptions) error {
		storageModes <- o.Mode
		return nil
	}).Times(2)

	flushed := flushAsync(fc, handle)
	select {
	case <-uploading:
	case <-time.After(5 * time.Second):
		suite.FailNow("FlushFile did not start uploading")
	}
	suite.Require().NoError(fc.Chmod(internal.ChmodOptions{Name: name, Mode: 0600}))
	release()
	suite.Require().NoError(<-flushed)

	info, err := os.Stat(filepath.Join(cachePath, name))
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0600), info.Mode().Perm(), "the local copy must keep the mode that Chmod set")
	suite.Equal(fs.FileMode(0600), <-storageModes)
	suite.Equal(fs.FileMode(0600), <-storageModes, "the pending chmod must send the mode that Chmod set")
	suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

// While chmod of a new file waits for storage, listing its directory must still show the file.
func (suite *fileCacheTestSuite) TestStreamDirDuringChmod() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	const name = "dir/new"
	suite.Require().NoError(os.Mkdir(filepath.Join(cachePath, "dir"), 0755))
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), []byte("data"), 0644))
	chmodStarted, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	release := func() { finishOnce.Do(func() { close(finish) }) }
	defer release()
	opts := internal.ChmodOptions{Name: name, Mode: 0600}
	mockComponent.EXPECT().Chmod(opts).DoAndReturn(func(internal.ChmodOptions) error {
		close(chmodStarted)
		<-finish
		return syscall.ENOENT // the new file isn't in storage yet
	})
	mockComponent.EXPECT().StreamDir(internal.StreamDirOptions{Name: "dir"}).Return(nil, "", nil)
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, syscall.ENOENT)

	chmodDone := make(chan error, 1)
	go func() { chmodDone <- fc.Chmod(opts) }()
	select {
	case <-chmodStarted:
	case <-time.After(5 * time.Second):
		suite.FailNow("Chmod did not reach storage")
	}

	attrs, _, err := fc.StreamDir(internal.StreamDirOptions{Name: "dir"})
	suite.NoError(err)
	suite.Require().Len(attrs, 1, "the listing must include the new file")
	suite.Equal(name, attrs[0].Path)

	release()
	suite.NoError(<-chmodDone)
}

func (suite *fileCacheTestSuite) TestChmodNotInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file33"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chmod
	err = suite.fileCache.Chmod(internal.ChmodOptions{Name: path, Mode: os.FileMode(0666)})
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	info, _ := os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.EqualValues(0666, info.Mode())
}

func (suite *fileCacheTestSuite) TestChmodInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file34"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0666})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chmod
	err = suite.fileCache.Chmod(internal.ChmodOptions{Name: path, Mode: os.FileMode(0755)})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	info, _ := os.Stat(suite.cache_path + "/" + path)
	suite.assert.EqualValues(0755, info.Mode())
	info, _ = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.EqualValues(0755, info.Mode())

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestChmodCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file35"
	oldMode := os.FileMode(0511)

	createHandle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: oldMode})
	suite.assert.NoError(err)

	newMode := os.FileMode(0666)
	err = suite.fileCache.Chmod(internal.ChmodOptions{Name: path, Mode: newMode})
	suite.assert.NoError(err)

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Path should be in the file cache with old mode (since we failed the operation)
	info, err := os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.Equal(info.Mode(), newMode)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// loop until file does not exist - done due to async nature of eviction
	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	// Get the attributes and now and check file mode is set correctly or not
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: path})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(path, attr.Path)
	suite.assert.Equal(attr.Mode, newMode)
}

func (suite *fileCacheTestSuite) TestChownNotInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file36"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	_, err = os.Stat(suite.cache_path + "/" + path)
	for i := 0; i < 10 && !os.IsNotExist(err); i++ {
		time.Sleep(time.Second)
		_, err = os.Stat(suite.cache_path + "/" + path)
	}
	suite.assert.True(os.IsNotExist(err))

	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chown
	owner := os.Getuid()
	group := os.Getgid()
	err = suite.fileCache.Chown(internal.ChownOptions{Name: path, Owner: owner, Group: group})
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	info, err := os.Stat(suite.fake_storage_path + "/" + path)
	stat := info.Sys().(*syscall.Stat_t)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.EqualValues(owner, stat.Uid)
	suite.assert.EqualValues(group, stat.Gid)
}

func (suite *fileCacheTestSuite) TestChownInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file37"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)
	openHandle, _ := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})

	// Path should be in the file cache
	_, err = os.Stat(suite.cache_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))
	// Path should be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(err == nil || os.IsExist(err))

	// Chown
	owner := os.Getuid()
	group := os.Getgid()
	err = suite.fileCache.Chown(internal.ChownOptions{Name: path, Owner: owner, Group: group})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	info, err := os.Stat(suite.cache_path + "/" + path)
	stat := info.Sys().(*syscall.Stat_t)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.EqualValues(owner, stat.Uid)
	suite.assert.EqualValues(group, stat.Gid)
	info, err = os.Stat(suite.fake_storage_path + "/" + path)
	stat = info.Sys().(*syscall.Stat_t)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.EqualValues(owner, stat.Uid)
	suite.assert.EqualValues(group, stat.Gid)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestChownCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file38"
	oldMode := os.FileMode(0511)
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: oldMode})
	suite.assert.NoError(err)
	info, _ := os.Stat(suite.cache_path + "/" + path)
	stat := info.Sys().(*syscall.Stat_t)
	oldOwner := stat.Uid
	oldGroup := stat.Gid

	owner := os.Getuid()
	group := os.Getgid()
	err = suite.fileCache.Chown(internal.ChownOptions{Name: path, Owner: owner, Group: group})
	suite.assert.Error(err)
	suite.assert.Equal(syscall.EIO, err)

	// Path should be in the file cache with old group and owner (since we failed the operation)
	info, err = os.Stat(suite.cache_path + "/" + path)
	stat = info.Sys().(*syscall.Stat_t)
	suite.assert.True(err == nil || os.IsExist(err))
	suite.assert.Equal(oldOwner, stat.Uid)
	suite.assert.Equal(oldGroup, stat.Gid)
	// Path should not be in fake storage
	_, err = os.Stat(suite.fake_storage_path + "/" + path)
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestZZMountPathConflict() {
	defer suite.cleanupTest()
	cacheTimeout := 1
	configuration := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path, cacheTimeout, suite.fake_storage_path)

	fileCache := NewFileCacheComponent()
	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	config.Set("mount-path", suite.cache_path)
	err = fileCache.Configure(true)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "[tmp-path is same as mount path]")
}

func (suite *fileCacheTestSuite) TestCachePathSymlink() {
	defer suite.cleanupTest()
	// Setup
	suite.cleanupTest()
	err := os.Mkdir(suite.cache_path, 0777)
	defer os.RemoveAll(suite.cache_path)
	suite.assert.NoError(err)
	symlinkPath := suite.cache_path + ".lnk"
	err = os.Symlink(suite.cache_path, symlinkPath)
	defer os.Remove(symlinkPath)
	suite.assert.NoError(err)
	configuration := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		symlinkPath, suite.fake_storage_path)
	suite.setupTestHelper(configuration)

	file := "file39"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	d, err := suite.fileCache.ReadFile(internal.ReadFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestZZOffloadIO() {
	defer suite.cleanupTest()
	configuration := fmt.Sprintf("file_cache:\n  path: %s\n  timeout-sec: 0\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)

	suite.setupTestHelper(configuration)

	file := "file40"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)
	suite.assert.True(handle.Cached())

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestZZZZLazyWrite() {
	defer suite.cleanupTest()
	configuration := fmt.Sprintf("file_cache:\n  path: %s\n  timeout-sec: 0\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)

	suite.setupTestHelper(configuration)
	suite.fileCache.lazyWrite = true

	file := "file101"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	data := make([]byte, 10*1024*1024)
	_, _ = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	_ = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})

	// As lazy write is enabled flush shall not upload the file
	suite.assert.True(handle.Dirty())

	_ = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	time.Sleep(5 * time.Second)
	suite.fileCache.lazyWrite = false

	// As lazy write is enabled flush shall not upload the file
	suite.assert.False(handle.Dirty())
}

func (suite *fileCacheTestSuite) TestStatFS() {
	defer suite.cleanupTest()
	cacheTimeout := 5
	maxSizeMb := 2
	config := fmt.Sprintf("file_cache:\n  path: %s\n  max-size-mb: %d\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path, maxSizeMb, cacheTimeout, suite.fake_storage_path)
	_ = os.Mkdir(suite.cache_path, 0777)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	file := "file41"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	data := make([]byte, 1024*1024)
	_, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	stat, ret, err := suite.fileCache.StatFs()
	suite.assert.True(ret)
	suite.assert.NoError(err)
	suite.assert.NotEqual(&syscall.Statfs_t{}, stat)
}

func (suite *fileCacheTestSuite) TestReadFileWithRefresh() {
	defer suite.cleanupTest()
	// Configure to create empty files so we create the file in storage
	createEmptyFile := true
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n  timeout-sec: 1000\n  refresh-sec: 10\n\nloopbackfs:\n  path: %s",
		suite.cache_path, createEmptyFile, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file42"
	err := os.WriteFile(suite.fake_storage_path+"/"+path, []byte("test data"), 0777)
	suite.assert.NoError(err)

	data := make([]byte, 20)
	options := internal.OpenFileOptions{Name: path, Mode: 0777}

	// Read file once and we shall get the same data
	f, err := suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty())
	n, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(9, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// Modify the fil ein background but we shall still get the old data
	err = os.WriteFile(suite.fake_storage_path+"/"+path, []byte("test data1"), 0777)
	suite.assert.NoError(err)
	f, err = suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty())
	n, err = suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(9, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// Now wait for 5 seconds and we shall get the updated content on next read
	err = os.WriteFile(suite.fake_storage_path+"/"+path, []byte("test data123456"), 0777)
	suite.assert.NoError(err)
	time.Sleep(12 * time.Second)
	f, err = suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty())
	n, err = suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(15, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestHardLimitOnSize() {
	defer suite.cleanupTest()
	// Configure to create empty files so we create the file in storage
	config := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  hard-limit: true\n  max-size-mb: 2\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	data := make([]byte, 3*MB)
	pathbig := "filebig"
	err := os.WriteFile(suite.fake_storage_path+"/"+pathbig, data, 0777)
	suite.assert.NoError(err)

	data = make([]byte, 1*MB)
	pathsmall := "filesmall"
	err = os.WriteFile(suite.fake_storage_path+"/"+pathsmall, data, 0777)
	suite.assert.NoError(err)

	// try opening small file
	options := internal.OpenFileOptions{Name: pathsmall, Mode: 0777}
	f, err := suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty())
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try opening bigger file which shall fail due to hardlimit
	options = internal.OpenFileOptions{Name: pathbig, Mode: 0777}
	f, err = suite.fileCache.OpenFile(options)
	suite.assert.Error(err)
	suite.assert.Nil(f)
	suite.assert.Equal(syscall.ENOSPC, err)

	// try writing a small file
	options1 := internal.CreateFileOptions{Name: pathsmall + "_new", Mode: 0777}
	f, err = suite.fileCache.CreateFile(options1)
	suite.assert.NoError(err)
	data = make([]byte, 1*MB)
	n, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.NoError(err)
	suite.assert.Equal(1*MB, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try writing a bigger file
	options1 = internal.CreateFileOptions{Name: pathbig + "_new", Mode: 0777}
	f, err = suite.fileCache.CreateFile(options1)
	suite.assert.NoError(err)
	data = make([]byte, 3*MB)
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.Error(err)
	suite.assert.Equal(0, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try opening small file
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: pathsmall, NewSize: 1 * MB})
	suite.assert.NoError(err)

	// try opening small file
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: pathsmall, NewSize: 3 * MB})
	suite.assert.Error(err)
}

// create a list of empty directories in local and storage and then try to delete those to validate empty directories
// are allowed be to deleted but non empty are not
func (suite *fileCacheTestSuite) TestDeleteDirectory() {
	defer suite.cleanupTest()

	config := fmt.Sprintf("file_cache:\n  path: %s\n  timeout-sec: 1000\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(config) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	// Create local and remote dir structures
	suite.createLocalDirectoryStructure()
	suite.createRemoteDirectoryStructure()

	// Create a file in the some random directories
	file := "file43"
	h, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join("a", "b", "c", "d", file), Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	h, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join("a", "b", file), Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	h, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join("h", "l", "m", file), Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	// Check directories are counted as non empty right now
	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("a")})
	suite.assert.False(empty)

	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("a", "b", "c", "d")})
	suite.assert.False(empty)

	// Validate one empty directory as well
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("a", "b", "e", "f")})
	suite.assert.True(empty)

	// Delete file from one of the directory and validate its empty now, but its parent is not empty
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: filepath.Join("a", "b", "c", "d", file)})
	suite.assert.NoError(err)

	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("a", "b", "c", "d")})
	suite.assert.True(empty)
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("a", "b", "c")})
	suite.assert.False(empty)

	// Delete file only locally and not on remote and validate the directory is still not empty
	h, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join("h", "l", "m", "n", file), Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.False(empty)

	os.Remove(filepath.Join(suite.cache_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.False(empty)
	os.Remove(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.True(empty)

	// Delete file only on remote and not on local and validate the directory is still not empty
	h, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join("h", "l", "m", "n", file), Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.False(empty)

	os.Remove(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.False(empty)
	os.Remove(filepath.Join(suite.cache_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: filepath.Join("h", "l", "m", "n")})
	suite.assert.True(empty)
}

func (suite *fileCacheTestSuite) createLocalDirectoryStructure() {
	err := os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "c", "d"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "e", "f"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "e", "g"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "h", "l", "m", "n"), 0777)
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) createRemoteDirectoryStructure() {
	err := os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "c", "d"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "e", "f"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "e", "g"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "h", "i", "j", "k"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n"), 0777)
	suite.assert.NoError(err)
}

// TestOpenFileDownloadFailure tests that when CopyToFile fails during OpenFile,
// the correct download error is returned (not the cleanup error) and the
// partially downloaded file is removed from the cache.
func (suite *fileCacheTestSuite) TestOpenFileDownloadFailure() {
	// Create a mock controller and component
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	mockComponent := internal.NewMockComponent(mockCtrl)

	// Create a new file cache with the mock component
	// First, stop the default file cache
	suite.cleanupTest()

	cachePath := filepath.Join(suite.T().TempDir(), "file_cache")
	defaultConfig := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 0", cachePath)

	err := config.ReadConfigFromReader(strings.NewReader(defaultConfig))
	suite.assert.NoError(err)

	fileCache := NewFileCacheComponent()
	fileCache.SetNextComponent(mockComponent)
	err = fileCache.Configure(true)
	suite.assert.NoError(err)

	// Expect Start and Stop calls
	mockComponent.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	mockComponent.EXPECT().Stop().Return(nil).Times(1)

	err = mockComponent.Start(context.Background())
	suite.assert.NoError(err)

	err = fileCache.Start(context.Background())
	suite.assert.NoError(err)

	fc := fileCache.(*FileCache)

	// Test file path
	path := "test_download_failure.txt"
	localPath := filepath.Join(cachePath, path)

	// Set up expectations for GetAttr to return a valid file that exists in storage
	mockComponent.EXPECT().
		GetAttr(gomock.Any()).
		Return(&internal.ObjAttr{
			Path:  path,
			Name:  filepath.Base(path),
			Size:  1024,
			Mode:  0644,
			Flags: internal.NewFileBitMap(),
		}, nil).
		Times(1)

	// Set up expectation for CopyToFile to fail with a download error
	downloadErr := fmt.Errorf("simulated download failure")
	mockComponent.EXPECT().
		CopyToFile(gomock.Any()).
		Return(downloadErr).
		Times(1)

	// Attempt to open the file - this should fail
	handle, err := fc.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0644})

	// Assert that the error returned is the download error, not a cleanup error
	suite.assert.Error(err)
	suite.assert.Equal(downloadErr, err)
	suite.assert.Nil(handle)

	// Verify that the partially downloaded file was cleaned up from the cache
	_, statErr := os.Stat(localPath)
	suite.assert.True(os.IsNotExist(statErr), "Partially downloaded file should be cleaned up from cache")

	// Clean up
	err = fc.Stop()
	suite.assert.NoError(err)
	err = mockComponent.Stop()
	suite.assert.NoError(err)
	os.RemoveAll(cachePath)
}

// When storage can't be asked for a file's attributes, a download wouldn't know the file's size, so OpenFile fails
// instead of opening an empty local copy, and an expired local copy stays for a later open. An open that truncates
// the file doesn't need its size.
func (suite *fileCacheTestSuite) TestOpenFileWhenStorageLookupFails() {
	tests := []struct {
		name  string
		local bool // the file has a local copy, which has expired
		flags int
		fails bool
	}{
		{name: "no local copy", flags: os.O_RDONLY, fails: true},
		{name: "expired local copy", local: true, flags: os.O_RDWR, fails: true},
		{name: "truncating open", flags: os.O_RDWR | os.O_TRUNC},
	}
	for _, tt := range tests {
		suite.Run(tt.name, func() {
			mockCtrl := gomock.NewController(suite.T())
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
			defer cleanup()

			// With timeout-sec 0, a local copy has expired.
			const name = "file"
			localData := []byte("expired copy")
			if tt.local {
				suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), localData, 0644))
			}
			mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, syscall.EIO)

			h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: tt.flags, Mode: 0644})
			if !tt.fails {
				suite.Require().NoError(err)
				suite.Zero(h.Size)
				mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(nil) // the truncation is uploaded on close
				suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
				return
			}
			suite.ErrorIs(err, syscall.EIO)
			suite.Nil(h)
			local, err := os.ReadFile(filepath.Join(cachePath, name))
			if tt.local {
				suite.Require().NoError(err)
				suite.Equal(localData, local, "the expired local copy must stay")
			} else {
				suite.ErrorIs(err, fs.ErrNotExist, "OpenFile must not create a local copy")
			}
		})
	}
}

// A local copy of a file that storage doesn't have is all there is of the file, for example because its upload
// failed. So opening it after timeout-sec keeps it, instead of replacing it with an empty file.
func (suite *fileCacheTestSuite) TestOpenFileKeepsLocalCopyNotInStorage() {
	mockCtrl := gomock.NewController(suite.T())
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// With timeout-sec 0, the local copy has expired.
	const name = "unsaved"
	data := []byte("only in the local cache")
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), data, 0644))
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, syscall.ENOENT)

	h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	defer func() { suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})) }()
	buf := make([]byte, len(data)+1)
	n, err := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Offset: 0, Data: buf})
	suite.Require().NoError(err)
	suite.Equal(data, buf[:n])
}

type blockingPurgePolicy struct {
	cachePolicy
	purgeEntered chan struct{}
	allowPurge   chan struct{}
	shutdown     atomic.Bool
	purgedAfter  atomic.Bool
	once         sync.Once
	allowOnce    sync.Once
}

func (p *blockingPurgePolicy) unblock() {
	p.allowOnce.Do(func() { close(p.allowPurge) })
}

func (p *blockingPurgePolicy) CachePurge(name string) {
	p.once.Do(func() { close(p.purgeEntered) })
	<-p.allowPurge
	if p.shutdown.Load() {
		p.purgedAfter.Store(true)
	}
	p.cachePolicy.CachePurge(name)
}

func (p *blockingPurgePolicy) ShutdownPolicy() error {
	p.shutdown.Store(true)
	return p.cachePolicy.ShutdownPolicy()
}

func (suite *fileCacheTestSuite) TestStopWaitsForDirectoryInvalidation() {
	for _, op := range []string{"delete", "rename"} {
		func() {
			cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 120\n\nloopbackfs:\n  path: %s",
				suite.cache_path, suite.fake_storage_path)
			suite.setupTestHelper(cfg)

			dir := "dir_to_" + op
			suite.Require().NoError(suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0755}))
			h, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filepath.Join(dir, "f"), Mode: 0644})
			suite.Require().NoError(err)
			suite.Require().NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))

			bp := &blockingPurgePolicy{
				cachePolicy:  suite.fileCache.policy,
				purgeEntered: make(chan struct{}),
				allowPurge:   make(chan struct{}),
			}
			defer bp.unblock()
			suite.fileCache.policy = bp

			if op == "delete" {
				suite.Require().NoError(os.Remove(filepath.Join(suite.fake_storage_path, dir, "f")))
				suite.Require().NoError(suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: dir}))
			} else {
				suite.Require().NoError(suite.fileCache.RenameDir(internal.RenameDirOptions{Src: dir, Dst: dir + "_dst"}))
			}

			select {
			case <-bp.purgeEntered:
			case <-time.After(5 * time.Second):
				suite.FailNow("timed out waiting for invalidateDirectory to reach CachePurge")
			}

			stopDone := make(chan error, 1)
			fc := suite.fileCache
			suite.fileCache = nil
			go func() {
				stopDone <- fc.Stop()
			}()

			suite.Never(func() bool {
				select {
				case <-stopDone:
					return true
				default:
					return bp.shutdown.Load()
				}
			}, 100*time.Millisecond, 10*time.Millisecond, "Stop must wait for invalidateDirectory before shutting down policy")

			bp.unblock()
			select {
			case stopErr := <-stopDone:
				suite.assert.NoError(stopErr)
			case <-time.After(5 * time.Second):
				suite.FailNow("timed out waiting for Stop to finish")
			}
			suite.assert.False(bp.purgedAfter.Load(), "CachePurge must finish before ShutdownPolicy")
			suite.cleanupTest()
		}()
	}
}

func (suite *fileCacheTestSuite) TestOnConfigChangeUnconfiguredDoesNotPanic() {
	fc := NewFileCacheComponent().(*FileCache)
	suite.assert.NotPanics(func() {
		fc.OnConfigChange()
	})
}

func TestConfigChangeRestartWarning(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		wantWarning         bool
	}{
		{"explicit zero timeout", "", "  timeout-sec: 0\n", true},
		{"removed zero timeout", "  timeout-sec: 0\n", "", true},
		{"legacy timeout takes precedence", "  timeout-sec: 300\n", "  timeout-sec: 300\n  file-cache-timeout-in-seconds: 0\n", true},
		{"explicit false legacy directory check", "", "  empty-dir-check: false\n", true},
		{"logging only", "  timeout-sec: 0\n", "  timeout-sec: 0\nlogging:\n  level: log_debug\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logConfig := common.LogConfig{Level: common.ELogLevel.LOG_WARNING(), FilePath: filepath.Join(t.TempDir(), "reload.log")}
			require.NoError(t, log.SetDefaultLogger("silent", logConfig))
			cfg := fmt.Sprintf("file_cache:\n  path: %q\n", t.TempDir())
			require.NoError(t, config.ReadConfigFromReader(strings.NewReader(cfg+tc.before)))
			fc := NewFileCacheComponent().(*FileCache)
			require.NoError(t, fc.Configure(true))
			mountTimeout, mountAllowNonEmpty := fc.cacheTimeout, fc.allowNonEmpty

			require.NoError(t, config.ReadConfigFromReader(strings.NewReader(cfg+tc.after)))
			require.NoError(t, log.SetDefaultLogger("base", logConfig))
			fc.OnConfigChange()
			require.NoError(t, log.Destroy())
			require.NoError(t, log.SetDefaultLogger("silent", logConfig))

			data, err := os.ReadFile(logConfig.FilePath)
			require.NoError(t, err)
			const warning = "restart required to apply new file_cache settings"
			if tc.wantWarning {
				assert.Contains(t, string(data), warning)
			} else {
				assert.NotContains(t, string(data), warning)
			}
			assert.InDelta(t, mountTimeout, fc.cacheTimeout, 0)
			assert.Equal(t, mountAllowNonEmpty, fc.allowNonEmpty)
		})
	}
}

// A change to the config file of a running mount, such as a new log level, doesn't change file_cache's settings. It
// used to set timeout-sec to 0 when the file didn't set it, so every open downloaded the file again.
func (suite *fileCacheTestSuite) TestConfigChangeKeepsSettings() {
	defer suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	read := func() string {
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: "file", Flags: os.O_RDONLY, Mode: 0644})
		suite.Require().NoError(err)
		data := make([]byte, 64)
		n, err := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: data})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		return string(data[:n])
	}
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "file"), []byte("cached"), 0644))
	suite.Equal("cached", read())

	// Another client changes the file. The local copy stays valid for timeout-sec, 120 seconds by default.
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "file"), []byte("changed in storage"), 0644))
	suite.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg + "\nlogging:\n  level: log_debug\n")))
	fc.OnConfigChange()
	suite.Equal("cached", read())
}

func (suite *fileCacheTestSuite) TestChmodPropagatesStorageIOError() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	cachedName := "cached_io_err"
	localCached := filepath.Join(cachePath, cachedName)
	suite.Require().NoError(os.WriteFile(localCached, []byte("data"), 0644))
	suite.Require().NoError(os.Chmod(localCached, 0644))

	for _, tc := range []struct {
		name       string
		target     string
		storageErr error
	}{
		{
			name:       "wrapped EIO on cached file",
			target:     cachedName,
			storageErr: &os.PathError{Op: "chmod", Path: cachedName, Err: syscall.EIO},
		},
		{
			name:       "bare EIO on cached file",
			target:     cachedName,
			storageErr: syscall.EIO,
		},
		{
			name:       "wrapped EIO on uncached file",
			target:     "uncached_io_err",
			storageErr: &os.PathError{Op: "chmod", Path: "uncached_io_err", Err: syscall.EIO},
		},
	} {
		opts := internal.ChmodOptions{Name: tc.target, Mode: 0600}
		mockComponent.EXPECT().Chmod(opts).Return(tc.storageErr).Times(1)

		err := fc.Chmod(opts)
		suite.assert.ErrorIs(err, syscall.EIO, tc.name)

		queued := chmodPending(fc, tc.target)
		suite.assert.False(queued, "%s must not queue deferred chmod on storage I/O failure", tc.name)

		info, statErr := os.Stat(localCached)
		suite.Require().NoError(statErr)
		suite.assert.Equal(os.FileMode(0644), info.Mode().Perm(), "%s must not mutate local permissions when storage chmod fails", tc.name)
	}
}

// file_cache must not keep state for files that are no longer open or cached.
func (suite *fileCacheTestSuite) TestFileTableForgetsFilesThatLeaveTheCache() {
	defer suite.cleanupTest()
	fc := suite.fileCache

	for i := 0; i < 10; i++ {
		downloaded := fmt.Sprintf("downloaded%d", i)
		suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, downloaded), []byte("data"), 0644))
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: downloaded, Flags: os.O_RDONLY, Mode: 0644})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))

		created := fmt.Sprintf("created%d", i)
		h, err = fc.CreateFile(internal.CreateFileOptions{Name: created, Mode: 0644})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: created, Dst: created + ".renamed"}))
		suite.Require().NoError(fc.DeleteFile(internal.DeleteFileOptions{Name: created + ".renamed"}))
	}

	// With timeout-sec 0, closing a file evicts it in the background. While the purge worker deletes a file it holds
	// the file's entry, so the table is empty only once the worker is done.
	suite.EventuallyWithT(func(c *assert.CollectT) {
		assert.Zero(c, tableSize(fc.files), "entries left")
	}, 5*time.Second, 10*time.Millisecond)
}

// A pending chmod belongs to the file: DeleteFile drops it and RenameFile moves it to the new name.
func (suite *fileCacheTestSuite) TestPendingChmodFollowsFile() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: true\n  timeout-sec: 120\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	// The handles aren't dirty with create-empty-file, so closing them doesn't upload or set the mode in storage.
	for _, name := range []string{"deleted", "renamed"} {
		h, err := fc.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0600})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		suite.Require().True(chmodPending(fc, name), name)
	}

	suite.Require().NoError(fc.DeleteFile(internal.DeleteFileOptions{Name: "deleted"}))
	suite.False(chmodPending(fc, "deleted"))

	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "renamed", Dst: "renamed.new"}))
	suite.False(chmodPending(fc, "renamed"))
	suite.True(chmodPending(fc, "renamed.new"))
}

// With create-empty-file, closing a created file that wasn't written doesn't upload it, so its mode doesn't reach
// storage. Evicting the local copy must forget that mode with the copy, and the file's entry with it.
func (suite *fileCacheTestSuite) TestEvictionForgetsPendingChmod() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: true\n  timeout-sec: 0\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	for i := 0; i < 10; i++ {
		h, err := fc.CreateFile(internal.CreateFileOptions{Name: fmt.Sprintf("touched%d", i), Mode: 0600})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	}

	// With timeout-sec 0, closing a file evicts it in the background.
	suite.EventuallyWithT(func(c *assert.CollectT) {
		assert.Zero(c, tableSize(fc.files), "entries left")
	}, 5*time.Second, 10*time.Millisecond)
}

// An eviction pass decides to delete a file without the file's lock, and gets the lock later. A rename of another file
// over the file meanwhile puts a new local copy at its name, and caches it: the pass must keep that copy.
func (suite *fileCacheTestSuite) TestEvictionKeepsCopyRenamedOverIt() {
	defer suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 3600\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache
	policy := fc.policy.(*lruPolicy)

	cache := func(name, data string) {
		suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, name), []byte(data), 0644))
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
		suite.Require().NoError(err)
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	}
	cache("log", "old log")
	taken := policy.files.takeUnused(later(time.Now()), defaultMaxEviction) // what a pass does first
	suite.Require().Equal([]string{"log"}, taken)
	cache("log.new", "new log")
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "log.new", Dst: "log"}))

	suite.True(policy.deleteItem("log")) // the pass gets the lock only now
	data, err := os.ReadFile(filepath.Join(suite.cache_path, "log"))
	suite.Require().NoError(err)
	suite.Equal("new log", string(data))
	suite.True(policy.IsCached("log"))
}

// With timeout-sec 0, closing or renaming a file purges its local copy, and the purge is retried while the file's lock
// is busy. A chmod meanwhile, which doesn't take the lock, must not cache the file again: the purge would then keep the
// copy, and with timeout-sec 0 nothing would evict it later.
func (suite *fileCacheTestSuite) TestChmodDoesntCancelPurge() {
	defer suite.cleanupTest()
	fc := suite.fileCache // the suite's default configuration has timeout-sec 0
	const name = "file"
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, name), []byte("data"), 0644))
	path := filepath.Join(suite.cache_path, name)
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0644))

	entry := fc.files.lock(name) // as ReleaseFile and RenameFile hold it when they purge the file
	fc.policy.CachePurge(name)
	suite.Require().NoError(fc.Chmod(internal.ChmodOptions{Name: name, Mode: 0600}))
	fc.files.unlock(entry)

	suite.Eventually(func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond, "the purge kept the local copy")
	suite.False(fc.policy.IsCached(name))
}

// A flush, read or write refreshes the file through the handle's name, which it reads without the file's lock, so
// the refresh can reach the policy after a rename or a delete purged the name. It must not cache the name again: the
// purge would then keep the local copy, and with timeout-sec 0 nothing would delete it.
func (suite *fileCacheTestSuite) TestStaleRefreshDoesntCancelPurge() {
	defer suite.cleanupTest()
	fc := suite.fileCache // the suite's default configuration has timeout-sec 0
	const name = "file"
	path := filepath.Join(suite.cache_path, name)
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0644))

	entry := fc.files.lock(name) // as RenameFile holds it when it purges the name
	fc.policy.CachePurge(name)
	stale := handlemap.NewHandle(name) // a handle whose name the rename hasn't changed yet
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: stale}))
	fc.files.unlock(entry)

	suite.Eventually(func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond, "the purge kept the local copy")
	suite.False(fc.policy.IsCached(name))
}

// With refresh-sec, opening a file that another handle is writing must not download it again: that would replace
// the local copy, and lose what the handle wrote. A file created with create-empty-file has no download time and an
// empty blob in storage, also when it reuses the name of a file that was downloaded and renamed.
func (suite *fileCacheTestSuite) TestRefreshSkipsFileWithOpenHandles() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: true\n  timeout-sec: 3600\n  refresh-sec: 3600\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "reused"), []byte("old"), 0644))
	h, err := fc.OpenFile(internal.OpenFileOptions{Name: "reused", Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "reused", Dst: "moved"}))

	data := []byte("not uploaded yet")
	for _, name := range []string{"reused", "new"} {
		writer, err := fc.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0644})
		suite.Require().NoError(err)
		_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: writer, Offset: 0, Data: data})
		suite.Require().NoError(err)

		reader, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
		suite.Require().NoError(err)
		local, err := os.ReadFile(filepath.Join(suite.cache_path, name))
		suite.Require().NoError(err)
		suite.Equal(data, local, "%s: the local copy must keep what the open handle wrote", name)

		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: reader}))
		suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: writer}))
	}
}

// Opening a file that already has open handles doesn't refresh it, so it mustn't ask storage for the file's
// attributes either: the answer would be ignored, and an error such as EACCES would fail the open.
func (suite *fileCacheTestSuite) TestRefreshSkipsStorageForFileWithOpenHandles() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, _, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()
	fc.refreshSec = 3600

	// The mock expects no GetAttr, so gomock fails the test if OpenFile asks storage.
	const name = "file"
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), []byte("data"), 0644))
	addOpenHandle(fc, name)
	h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

// When a download fails, OpenFile deletes the partial local copy with deleteLocalCopy, so that a pending chmod that a
// Chmod recorded for the copy meanwhile goes away with it, instead of keeping the file's entry.
func (suite *fileCacheTestSuite) TestFailedDownloadForgetsPendingChmod() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	const name = "file"
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).
		Return(&internal.ObjAttr{Path: name, Name: name, Size: 8, Mode: 0644}, nil).AnyTimes()
	mockComponent.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(internal.CopyToFileOptions) error {
		fc.files.setChmodPending(name, fc.local) // as a Chmod of the file during the download does
		return syscall.EIO
	})

	_, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().ErrorIs(err, syscall.EIO)
	suite.False(chmodPending(fc, name), "the pending chmod must go away with the partial copy")

	// OpenFile counted the file as cached before the download. Once it leaves the cache, nothing keeps its entry.
	fc.policy.CachePurge(name)
	suite.EventuallyWithT(func(c *assert.CollectT) {
		assert.Zero(c, tableSize(fc.files), "a failed download must leave no entry behind")
	}, 5*time.Second, 10*time.Millisecond)
}

// When DeleteFile can't delete the local copy, the copy keeps its pending chmod: a handle that is still open uploads
// the copy to storage again when it's flushed, and storage has to get its mode then.
func (suite *fileCacheTestSuite) TestDeleteFileKeepsPendingChmodOfRemainingCopy() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: true\n  timeout-sec: 120\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	h, err := fc.CreateFile(internal.CreateFileOptions{Name: "kept", Mode: 0600})
	suite.Require().NoError(err)
	defer func() { suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})) }()
	suite.Require().True(chmodPending(fc, "kept"))

	// Files can't be deleted from a directory without write permission, unless the process overrides permissions.
	suite.Require().NoError(os.Chmod(suite.cache_path, 0555))
	defer func() { suite.NoError(os.Chmod(suite.cache_path, 0755)) }()
	if probe, err := os.Create(filepath.Join(suite.cache_path, "probe")); err == nil {
		_ = probe.Close()
		suite.T().Skip("the process can write to a directory without write permission")
	}

	suite.Require().NoError(fc.DeleteFile(internal.DeleteFileOptions{Name: "kept"}))
	suite.FileExists(filepath.Join(suite.cache_path, "kept"))
	suite.True(chmodPending(fc, "kept"), "the local copy is still there, and so is its pending chmod")
}

// Storage can return less data than the file's size that it reported, when the file shrank meanwhile. The local copy
// then has what storage returned, without zeros up to the reported size.
func (suite *fileCacheTestSuite) TestShortDownloadIsntPadded() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	const name = "file"
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).
		Return(&internal.ObjAttr{Path: name, Name: name, Size: 8, Mode: 0644}, nil).AnyTimes()
	mockComponent.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(o internal.CopyToFileOptions) error {
		_, err := o.File.WriteAt([]byte("short"), 0)
		return err
	})

	h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	defer func() { suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})) }()
	data := make([]byte, 16)
	n, err := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: data})
	suite.Require().NoError(err)
	suite.Equal("short", string(data[:n]))
}

// When the local copy of a file that has to be downloaded again can't be deleted, the download replaces all of its
// content, including what was after the end of the downloaded data. azstorage cuts the copy to the downloaded size
// itself, but downloads nothing for an empty file.
func (suite *fileCacheTestSuite) TestDownloadReplacesCopyThatCantBeDeleted() {
	defer suite.cleanupTest()
	fc := suite.fileCache // timeout-sec 0: local copies are out of date
	for _, inStorage := range []string{"short", ""} {
		suite.Run(fmt.Sprintf("%d bytes in storage", len(inStorage)), func() {
			name := fmt.Sprintf("file%d", len(inStorage))
			suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, name), []byte(inStorage), 0644))
			suite.Require().NoError(os.WriteFile(filepath.Join(suite.cache_path, name), []byte("much longer old content"), 0644))

			// Files can't be deleted from a directory without write permission, unless the process overrides
			// permissions.
			suite.Require().NoError(os.Chmod(suite.cache_path, 0555))
			defer func() { suite.NoError(os.Chmod(suite.cache_path, 0755)) }()
			if probe, err := os.Create(filepath.Join(suite.cache_path, "probe")); err == nil {
				_ = probe.Close()
				suite.T().Skip("the process can write to a directory without write permission")
			}

			h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
			suite.Require().NoError(err)
			defer func() { suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})) }()
			data := make([]byte, 64)
			n, err := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: data})
			suite.Require().NoError(err)
			suite.Equal(inStorage, string(data[:n]))
		})
	}
}

// RenameFile moves what file_cache knows about the local copy along with it: when it was downloaded, which refresh-sec
// needs, and a pending chmod. A pending chmod of the destination stays, because a Chmod of the destination can record
// one for the renamed copy before RenameFile moves the source's state.
func (suite *fileCacheTestSuite) TestRenameFileMovesLocalCopyState() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 120\n  refresh-sec: 3600\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(cfg)
	fc := suite.fileCache

	suite.Require().NoError(os.WriteFile(filepath.Join(suite.fake_storage_path, "src"), []byte("data"), 0644))
	h, err := fc.OpenFile(internal.OpenFileOptions{Name: "src", Flags: os.O_RDONLY, Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	downloaded := downloadTime(fc, "src")
	suite.Require().False(downloaded.IsZero())

	suite.Require().NoError(os.WriteFile(filepath.Join(suite.cache_path, "dst"), nil, 0600))
	fc.files.setChmodPending("dst", fc.local)

	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}))
	suite.Equal(downloaded, downloadTime(fc, "dst"))
	suite.True(chmodPending(fc, "dst"))
}

// While FlushFile uploads files, GetAttr and ReadDir must report the local copies, which have the data being uploaded,
// instead of what storage had before, and StreamDir must list a new file that isn't in storage yet.
func (suite *fileCacheTestSuite) TestAttributesWhileUploading() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// Storage has 3 bytes of "dir/old" and no "dir/new". Both have 8 bytes to upload.
	var handles []*handlemap.Handle
	for _, name := range []string{"dir/old", "dir/new"} {
		localPath := filepath.Join(cachePath, name)
		suite.Require().NoError(os.MkdirAll(filepath.Dir(localPath), 0755))
		f, err := os.Create(localPath)
		suite.Require().NoError(err)
		defer f.Close()
		_, err = f.WriteString("new data")
		suite.Require().NoError(err)

		h := handlemap.NewHandle(name)
		h.UnixFD = uint64(f.Fd())
		h.SetFileObject(f)
		h.Flags.Set(handlemap.HandleFlagDirty)
		trackHandle(fc, h)
		handles = append(handles, h)
	}

	uploading := make(chan struct{}, len(handles))
	finish := make(chan struct{})
	mockComponent.EXPECT().CopyFromFile(gomock.Any()).DoAndReturn(func(internal.CopyFromFileOptions) error {
		uploading <- struct{}{}
		<-finish
		return nil
	}).Times(len(handles))
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: "dir/old"}).
		Return(&internal.ObjAttr{Path: "dir/old", Name: "old", Size: 3}, nil).AnyTimes()
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: "dir/new"}).Return(nil, syscall.ENOENT).AnyTimes()
	mockComponent.EXPECT().StreamDir(internal.StreamDirOptions{Name: "dir"}).
		Return([]*internal.ObjAttr{{Path: "dir/old", Name: "old", Size: 3}}, "", nil)
	mockComponent.EXPECT().ReadDir(internal.ReadDirOptions{Name: "dir"}).
		Return([]*internal.ObjAttr{{Path: "dir/old", Name: "old", Size: 3}}, nil)

	var wg sync.WaitGroup
	var finishOnce sync.Once
	defer func() {
		finishOnce.Do(func() { close(finish) })
		wg.Wait()
	}()
	for _, h := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			suite.NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h}))
		}()
	}
	for range handles {
		select {
		case <-uploading:
		case <-time.After(5 * time.Second):
			suite.FailNow("FlushFile didn't start uploading")
		}
	}

	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: "dir/old"})
	suite.Require().NoError(err)
	suite.EqualValues(8, attr.Size, "GetAttr must report the local copy being uploaded")

	attrs, _, err := fc.StreamDir(internal.StreamDirOptions{Name: "dir"})
	suite.Require().NoError(err)
	var listed []string
	for _, a := range attrs {
		listed = append(listed, a.Path)
	}
	suite.ElementsMatch([]string{"dir/old", "dir/new"}, listed, "StreamDir must list the new file being uploaded")

	attrs, err = fc.ReadDir(internal.ReadDirOptions{Name: "dir"})
	suite.Require().NoError(err)
	sizes := map[string]int64{}
	for _, a := range attrs {
		sizes[a.Path] = a.Size
	}
	suite.Equal(map[string]int64{"dir/old": 8, "dir/new": 8}, sizes, "ReadDir must report the local copies being uploaded")
}

// While OpenFile downloads a file, GetAttr and ReadDir must report storage's size instead of the part downloaded so far.
func (suite *fileCacheTestSuite) TestAttributesWhileDownloading() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	const name = "file"
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).
		Return(&internal.ObjAttr{Path: name, Name: name, Size: 8, Mode: 0644}, nil).AnyTimes()
	mockComponent.EXPECT().ReadDir(internal.ReadDirOptions{Name: ""}).
		Return([]*internal.ObjAttr{{Path: name, Name: name, Size: 8, Mode: 0644}}, nil)
	downloading := make(chan struct{})
	finish := make(chan struct{})
	mockComponent.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(o internal.CopyToFileOptions) error {
		if _, err := o.File.WriteAt([]byte("part"), 0); err != nil {
			return err
		}
		close(downloading)
		<-finish
		_, err := o.File.WriteAt([]byte("data"), 4)
		return err
	})

	opened := make(chan *handlemap.Handle, 1)
	var finishOnce sync.Once
	defer func() {
		finishOnce.Do(func() { close(finish) })
		if h := <-opened; h != nil {
			suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		}
	}()
	go func() {
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
		suite.NoError(err)
		opened <- h
	}()
	select {
	case <-downloading:
	case <-time.After(5 * time.Second):
		suite.FailNow("OpenFile didn't start downloading")
	}

	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: name})
	suite.Require().NoError(err)
	suite.EqualValues(8, attr.Size, "GetAttr must not report the part downloaded so far")

	attrs, err := fc.ReadDir(internal.ReadDirOptions{Name: ""})
	suite.Require().NoError(err)
	suite.Require().Len(attrs, 1)
	suite.EqualValues(8, attrs[0].Size, "ReadDir must not report the part downloaded so far")
}

// While OpenFile asks storage about an expired local copy, which it may replace, GetAttr must report storage's size.
func (suite *fileCacheTestSuite) TestAttributesWhileRevalidating() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// The local copy has 3 bytes and storage has 8. With timeout-sec 0, the copy has expired.
	const name = "file"
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), []byte("old"), 0644))
	revalidating := make(chan struct{})
	finish := make(chan struct{})
	var calls atomic.Int32
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).
		DoAndReturn(func(internal.GetAttrOptions) (*internal.ObjAttr, error) {
			if calls.Add(1) == 1 { // OpenFile's
				close(revalidating)
				<-finish
			}
			return &internal.ObjAttr{Path: name, Name: name, Size: 8, Mode: 0644}, nil
		}).AnyTimes()
	mockComponent.EXPECT().CopyToFile(gomock.Any()).DoAndReturn(func(o internal.CopyToFileOptions) error {
		_, err := o.File.WriteAt([]byte("new data"), 0)
		return err
	})

	opened := make(chan *handlemap.Handle, 1)
	var release sync.Once
	defer func() {
		release.Do(func() { close(finish) })
		if h := <-opened; h != nil {
			suite.NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		}
	}()
	go func() {
		h, err := fc.OpenFile(internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0644})
		suite.NoError(err)
		opened <- h
	}()
	select {
	case <-revalidating:
	case <-time.After(5 * time.Second):
		suite.FailNow("OpenFile didn't ask storage")
	}

	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: name})
	suite.Require().NoError(err)
	suite.EqualValues(8, attr.Size, "GetAttr must not report the expired local copy")
}

// GetAttr and ReadDir report the local copy's size and time on a copy of storage's attributes. The next component
// can keep the attributes that it returns, as attr_cache does, and OpenFile relies on them being storage's.
func (suite *fileCacheTestSuite) TestLocalAttributesDontChangeStorageAttributes() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	suite.Require().NoError(os.MkdirAll(filepath.Join(cachePath, "dir"), 0755))
	suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, "dir", "file"), []byte("new data"), 0644))
	stored := &internal.ObjAttr{Path: "dir/file", Name: "file", Size: 3}
	mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: "dir/file"}).Return(stored, nil)
	mockComponent.EXPECT().ReadDir(internal.ReadDirOptions{Name: "dir"}).Return([]*internal.ObjAttr{stored}, nil)

	attr, err := fc.GetAttr(internal.GetAttrOptions{Name: "dir/file"})
	suite.Require().NoError(err)
	suite.EqualValues(8, attr.Size)
	attrs, err := fc.ReadDir(internal.ReadDirOptions{Name: "dir"})
	suite.Require().NoError(err)
	suite.Require().Len(attrs, 1)
	suite.EqualValues(8, attrs[0].Size)
	suite.EqualValues(3, stored.Size, "the attributes that storage returned must not change")
}

// GetAttr reports a cached file's local size and time, which aren't storage's while the local copy has changes that
// aren't uploaded, or whose upload failed. RenameFile passes storage's attributes down as SrcAttr instead, because the
// next component can keep SrcAttr as the destination's attributes, as attr_cache does. It does so also when eviction
// deleted the local copy after GetAttr.
func (suite *fileCacheTestSuite) TestRenameFilePassesStorageAttributes() {
	for _, evicted := range []bool{false, true} {
		suite.Run(fmt.Sprintf("evicted=%t", evicted), func() {
			mockCtrl := gomock.NewController(suite.T())
			defer mockCtrl.Finish()
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
			defer cleanup()

			// Storage has 8 bytes of "src", and its local copy was shortened to 3, whose upload failed.
			localPath := filepath.Join(cachePath, "src")
			suite.Require().NoError(os.WriteFile(localPath, []byte("ori"), 0644))
			stored := &internal.ObjAttr{Path: "src", Name: "src", Size: 8, Mode: 0644}
			mockComponent.EXPECT().GetAttr(internal.GetAttrOptions{Name: "src"}).Return(stored, nil).AnyTimes()
			srcAttr, err := fc.GetAttr(internal.GetAttrOptions{Name: "src"}) // as libfuse does before it renames a file
			suite.Require().NoError(err)
			suite.Require().EqualValues(3, srcAttr.Size)
			if evicted {
				suite.Require().NoError(os.Remove(localPath))
			}

			var passed *internal.ObjAttr
			mockComponent.EXPECT().RenameFile(gomock.Any()).DoAndReturn(func(o internal.RenameFileOptions) error {
				passed = o.SrcAttr
				return nil
			})
			suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst", SrcAttr: srcAttr}))
			suite.Require().NotNil(passed)
			suite.EqualValues(8, passed.Size, "RenameFile must pass storage's size, not the local copy's")
			suite.NotSame(stored, passed, "storage changes SrcAttr, so it must not be the attributes that the next component keeps")
		})
	}
}

// While a new file uploads, attr_cache can report that the file doesn't exist after storage has committed it and
// lists it. StreamDir must not add the local copy of a file that storage listed in the same page.
func (suite *fileCacheTestSuite) TestStreamDirListsCommittedFileOnce() {
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()
	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	for _, name := range []string{"committed", "local-only"} {
		suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, name), []byte("data"), 0644))
	}
	mockComponent.EXPECT().StreamDir(internal.StreamDirOptions{Name: ""}).
		Return([]*internal.ObjAttr{{Path: "committed", Name: "committed", Size: 4}}, "", nil)
	mockComponent.EXPECT().GetAttr(gomock.Any()).Return(nil, syscall.ENOENT).AnyTimes()

	attrs, _, err := fc.StreamDir(internal.StreamDirOptions{Name: ""})
	suite.Require().NoError(err)
	var listed []string
	for _, a := range attrs {
		listed = append(listed, a.Path)
	}
	suite.ElementsMatch([]string{"committed", "local-only"}, listed)
}

func BenchmarkStreamDirWithCachedSubdirectories(b *testing.B) {
	require.NoError(b, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	mockComponent := internal.NewMockComponent(gomock.NewController(b))
	fc := &FileCache{local: &localStore{dir: b.TempDir()}, files: newFileTable()}
	fc.SetNextComponent(mockComponent)
	for i := range 1000 {
		name := strconv.Itoa(i)
		require.NoError(b, os.Mkdir(filepath.Join(fc.local.dir, name), 0700))
		fc.files.used(name + "/cached")
	}
	opts := internal.StreamDirOptions{}
	mockComponent.EXPECT().StreamDir(opts).Return(nil, "", nil).AnyTimes()
	for b.Loop() {
		_, _, err := fc.StreamDir(opts)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// DeleteFile, RenameFile and TruncateFile change a file in storage before they change its local copy to match. Until
// they're done, the local copy is stale, so that GetAttr, ReadDir and StreamDir don't use it.
func (suite *fileCacheTestSuite) TestLocalCopyStaleWhileStorageChanges() {
	for _, tc := range []struct {
		op    string
		stale []string // the files whose local copies are stale during the operation
		block func(m *internal.MockComponent, wait func() error)
		run   func(fc *FileCache) error
	}{
		{
			op:    "DeleteFile",
			stale: []string{"file"},
			block: func(m *internal.MockComponent, wait func() error) {
				m.EXPECT().DeleteFile(gomock.Any()).DoAndReturn(func(internal.DeleteFileOptions) error { return wait() })
			},
			run: func(fc *FileCache) error { return fc.DeleteFile(internal.DeleteFileOptions{Name: "file"}) },
		},
		{
			op:    "RenameFile",
			stale: []string{"file", "renamed"},
			block: func(m *internal.MockComponent, wait func() error) {
				// RenameFile looks the source up in storage before it renames it.
				m.EXPECT().GetAttr(gomock.Any()).Return(&internal.ObjAttr{Path: "file", Name: "file", Size: 4}, nil).AnyTimes()
				m.EXPECT().RenameFile(gomock.Any()).DoAndReturn(func(internal.RenameFileOptions) error { return wait() })
			},
			run: func(fc *FileCache) error {
				return fc.RenameFile(internal.RenameFileOptions{Src: "file", Dst: "renamed"})
			},
		},
		{
			op:    "TruncateFile",
			stale: []string{"file"},
			block: func(m *internal.MockComponent, wait func() error) {
				m.EXPECT().TruncateFile(gomock.Any()).DoAndReturn(func(internal.TruncateFileOptions) error { return wait() })
			},
			run: func(fc *FileCache) error {
				return fc.TruncateFile(internal.TruncateFileOptions{Name: "file", NewSize: 2})
			},
		},
	} {
		suite.Run(tc.op, func() {
			mockCtrl := gomock.NewController(suite.T())
			defer mockCtrl.Finish()
			fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
			defer cleanup()
			suite.Require().NoError(os.WriteFile(filepath.Join(cachePath, "file"), []byte("data"), 0644))
			// An open handle keeps the file's entry after the operation, so that unlock has to clear the flag.
			addOpenHandle(fc, "file")

			started := make(chan struct{})
			finish := make(chan struct{})
			var release sync.Once
			tc.block(mockComponent, func() error {
				close(started)
				<-finish
				return nil
			})
			var wg sync.WaitGroup
			var runErr error
			defer func() {
				release.Do(func() { close(finish) })
				wg.Wait()
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				runErr = tc.run(fc)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				suite.FailNow(tc.op + " didn't call storage")
			}

			for _, name := range tc.stale {
				suite.True(fc.files.localStale(name), "%s: the local copy of %s must be stale", tc.op, name)
			}
			release.Do(func() { close(finish) })
			wg.Wait()
			suite.Require().NoError(runErr)
			// Eviction, which the operation can schedule, also marks a copy stale while it deletes it.
			for _, name := range tc.stale {
				suite.Eventually(func() bool { return !fc.files.localStale(name) }, 5*time.Second, 10*time.Millisecond,
					"%s: %s must not stay stale", tc.op, name)
			}
		})
	}
}

// In order for 'go test' to run this suite, we need to create
// a normal test function and pass our suite.Run
func TestFileCacheTestSuite(t *testing.T) {
	suite.Run(t, new(fileCacheTestSuite))
}
