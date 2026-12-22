// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package attr_cache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type attrCacheTestSuite struct {
	suite.Suite
	assert    *assert.Assertions
	attrCache *AttrCache
	mockCtrl  *gomock.Controller
	mock      *internal.MockComponent
}

var emptyConfig = ""
var defaultSize = int64(0)
var defaultMode = 0777

func newTestAttrCache(next internal.Component, configuration string) *AttrCache {
	_ = config.ReadConfigFromReader(strings.NewReader(configuration))
	attrCache := NewAttrCacheComponent()
	attrCache.SetNextComponent(next)
	_ = attrCache.Configure(true)

	return attrCache.(*AttrCache)
}

func getPathAttr(path string, size int64, mode os.FileMode, metadata bool) *internal.ObjAttr {
	flags := internal.NewFileBitMap()
	return &internal.ObjAttr{
		Path:     path,
		Name:     filepath.Base(path),
		Size:     size,
		Mode:     mode,
		Mtime:    time.Now(),
		Atime:    time.Now(),
		Ctime:    time.Now(),
		Crtime:   time.Now(),
		Flags:    flags,
		Metadata: nil,
	}
}

// getCacheItem returns the cached item for path without altering LRU order.
func getCacheItem(ac *AttrCache, path string) *attrCacheItem {
	item, ok := ac.lru.Peek(path)
	if !ok {
		return nil
	}
	return item
}

func addPathToCache(assert *assert.Assertions, attrCache *AttrCache, path string, metadata bool) {
	path = internal.TruncateDirName(path)
	item := &attrCacheItem{attr: getPathAttr(path, defaultSize, fs.FileMode(defaultMode), metadata), exists: true, cachedAt: time.Now()}
	attrCache.lru.Put(path, item)
	assert.True(attrCache.lru.Has(path))
}

func assertDeleted(suite *attrCacheTestSuite, path string) {
	item := getCacheItem(suite.attrCache, path)
	suite.assert.NotNil(item)
	suite.assert.Nil(item.attr)
	suite.assert.False(item.exists)
}

func assertInvalid(suite *attrCacheTestSuite, path string) {
	item := getCacheItem(suite.attrCache, path)
	suite.assert.Nil(item)
}

func assertUntouched(suite *attrCacheTestSuite, path string) {
	item := getCacheItem(suite.attrCache, path)
	suite.assert.NotNil(item)
	suite.assert.NotEqual(&internal.ObjAttr{}, item.attr)
	suite.assert.Equal(item.attr.Size, defaultSize)
	suite.assert.EqualValues(item.attr.Mode, defaultMode)
	suite.assert.True(item.exists)
}

// assertAttributesTransferred checks that dst has the same attrs as src and is valid/exists.
func assertAttributesTransferred(suite *attrCacheTestSuite, srcAttr *internal.ObjAttr, dstAttr *internal.ObjAttr) {
	suite.assert.Equal(srcAttr.Size, dstAttr.Size)
	suite.assert.Equal(srcAttr.Mode, dstAttr.Mode)
	suite.assert.Equal(srcAttr.Atime, dstAttr.Atime)
	suite.assert.Equal(srcAttr.Mtime, dstAttr.Mtime)
	suite.assert.Equal(srcAttr.Ctime, dstAttr.Ctime)
	dstItem := getCacheItem(suite.attrCache, dstAttr.Path)
	suite.assert.NotNil(dstItem)
	suite.assert.True(dstItem.exists)
}

// If next component changes the times of the attribute.
func assertSrcAttributeTimeChanged(suite *attrCacheTestSuite, srcAttr *internal.ObjAttr, srcAttrCopy internal.ObjAttr) {
	suite.assert.NotEqualValues(suite, srcAttr.Atime, srcAttrCopy.Atime)
	suite.assert.NotEqualValues(suite, srcAttr.Mtime, srcAttrCopy.Mtime)
	suite.assert.NotEqualValues(suite, srcAttr.Ctime, srcAttrCopy.Ctime)
}

// Directory structure
// a/
//
//	 a/c1/
//	  a/c1/gc1
//		a/c2
//
// ab/
//
//	ab/c1
//
// ac
func generateNestedDirectory(path string) (*list.List, *list.List, *list.List) {
	aPaths := list.New()
	aPaths.PushBack(internal.TruncateDirName(path))

	aPaths.PushBack(filepath.Join(path, "c1"))
	aPaths.PushBack(filepath.Join(path, "c2"))
	aPaths.PushBack(filepath.Join(filepath.Join(path, "c1"), "gc1"))

	abPaths := list.New()
	path = internal.TruncateDirName(path)
	abPaths.PushBack(path + "b")
	abPaths.PushBack(filepath.Join(path+"b", "c1"))

	acPaths := list.New()
	acPaths.PushBack(path + "c")

	return aPaths, abPaths, acPaths
}

func generateNestedPathAttr(path string, size int64, mode os.FileMode) []*internal.ObjAttr {
	a, _, _ := generateNestedDirectory(path)
	pathAttrs := make([]*internal.ObjAttr, 0)
	i := 0
	for p := a.Front(); p != nil; p = p.Next() {
		pathAttrs = append(pathAttrs, getPathAttr(p.Value.(string), size, mode, false))
		i++
	}
	return pathAttrs
}

func addDirectoryToCache(assert *assert.Assertions, attrCache *AttrCache, path string, metadata bool) (*list.List, *list.List, *list.List) {
	aPaths, abPaths, acPaths := generateNestedDirectory(path)

	for p := aPaths.Front(); p != nil; p = p.Next() {
		addPathToCache(assert, attrCache, p.Value.(string), metadata)
	}
	for p := abPaths.Front(); p != nil; p = p.Next() {
		addPathToCache(assert, attrCache, p.Value.(string), metadata)
	}
	for p := acPaths.Front(); p != nil; p = p.Next() {
		addPathToCache(assert, attrCache, p.Value.(string), metadata)
	}

	return aPaths, abPaths, acPaths
}

func (suite *attrCacheTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	suite.setupTestHelper(emptyConfig)
}

func (suite *attrCacheTestSuite) setupTestHelper(config string) {
	suite.assert = assert.New(suite.T())

	suite.mockCtrl = gomock.NewController(suite.T())
	suite.mock = internal.NewMockComponent(suite.mockCtrl)
	suite.attrCache = newTestAttrCache(suite.mock, config)
	_ = suite.attrCache.Start(context.Background())
}

func (suite *attrCacheTestSuite) cleanupTest() {
	_ = suite.attrCache.Stop()
	suite.mockCtrl.Finish()
}

// Tests the default configuration of attribute cache
func (suite *attrCacheTestSuite) TestDefault() {
	defer suite.cleanupTest()
	suite.assert.Equal("attr_cache", suite.attrCache.Name())
	suite.assert.Equal(120*time.Second, suite.attrCache.cacheTimeout)
	// suite.assert.Equal(suite.attrCache.noSymlinks, false)
}

// Tests configuration
func (suite *attrCacheTestSuite) TestConfig() {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default attr cache generated
	config := "attr_cache:\n  timeout-sec: 60\n  no-cache-on-list: true\n  no-symlinks: true"
	suite.setupTestHelper(config) // setup a new attr cache with a custom config (clean up will occur after the test as usual)

	suite.assert.Equal("attr_cache", suite.attrCache.Name())
	suite.assert.Equal(60*time.Second, suite.attrCache.cacheTimeout)
	suite.assert.True(suite.attrCache.noSymlinks)
}

// Tests max-size-mb config
func (suite *attrCacheTestSuite) TestConfigMaxSizeMB() {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default attr cache generated
	cacheTimeout := 1
	maxSizeMB := 256
	config := fmt.Sprintf("attr_cache:\n  timeout-sec: %d\n  max-size-mb: %d", cacheTimeout, maxSizeMB)
	suite.setupTestHelper(config) // setup a new attr cache with a custom config (clean up will occur after the test as usual)
	suite.assert.Equal(suite.attrCache.maxSizeBytes, int64(maxSizeMB)*1024*1024)
}

func (suite *attrCacheTestSuite) TestConfigZero() {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default attr cache generated
	config := "attr_cache:\n  timeout-sec: 0\n  no-cache-on-list: true\n  no-symlinks: true"
	suite.setupTestHelper(config) // setup a new attr cache with a custom config (clean up will occur after the test as usual)

	suite.assert.Equal("attr_cache", suite.attrCache.Name())
	suite.assert.EqualValues(0, suite.attrCache.cacheTimeout)
	suite.assert.True(suite.attrCache.noSymlinks)
}

// Tests Create Directory
func (suite *attrCacheTestSuite) TestCreateDir() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		log.Debug("%s", path)
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.CreateDirOptions{Name: path}

			// Error
			suite.mock.EXPECT().CreateDir(options).Return(errors.New("Failed"))

			err := suite.attrCache.CreateDir(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().CreateDir(options).Return(nil)

			err = suite.attrCache.CreateDir(options)
			suite.assert.NoError(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Entry Already Exists
			addPathToCache(suite.assert, suite.attrCache, path, false)
			suite.mock.EXPECT().CreateDir(options).Return(nil)

			err = suite.attrCache.CreateDir(options)
			suite.assert.NoError(err)
			assertInvalid(suite, truncatedPath)
		})
	}
}

// Tests Delete Directory
func (suite *attrCacheTestSuite) TestDeleteDir() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.DeleteDirOptions{Name: path}

			// Error
			suite.mock.EXPECT().DeleteDir(options).Return(errors.New("Failed"))

			err := suite.attrCache.DeleteDir(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().DeleteDir(options).Return(nil)

			err = suite.attrCache.DeleteDir(options)
			suite.assert.NoError(err)
			assertDeleted(suite, truncatedPath)

			// Entry Already Exists
			a, ab, ac := addDirectoryToCache(suite.assert, suite.attrCache, path, false)

			suite.mock.EXPECT().DeleteDir(options).Return(nil)

			err = suite.attrCache.DeleteDir(options)
			suite.assert.NoError(err)
			// a paths should be deleted
			for p := a.Front(); p != nil; p = p.Next() {
				truncatedPath = internal.TruncateDirName(p.Value.(string))
				assertDeleted(suite, truncatedPath)
			}
			ab.PushBackList(ac) // ab and ac paths should be untouched
			for p := ab.Front(); p != nil; p = p.Next() {
				truncatedPath = internal.TruncateDirName(p.Value.(string))
				assertUntouched(suite, truncatedPath)
			}
		})
	}
}

// Tests Read Directory
func (suite *attrCacheTestSuite) TestReadDirDoesNotExist() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}
	size := int64(1024)
	mode := os.FileMode(0)

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			aAttr := generateNestedPathAttr(path, size, mode)

			options := internal.ReadDirOptions{Name: path}

			// Success
			// Entries Do Not Already Exist
			suite.mock.EXPECT().ReadDir(options).Return(aAttr, nil)

			suite.assert.Zero(suite.attrCache.lru.Len()) // cache should be empty before call
			returnedAttr, err := suite.attrCache.ReadDir(options)
			suite.assert.NoError(err)
			suite.assert.Equal(aAttr, returnedAttr)
			suite.assert.Len(aAttr, suite.attrCache.lru.Len())

			// Entries should now be in the cache
			for _, p := range aAttr {
				item := getCacheItem(suite.attrCache, p.Path)
				suite.assert.NotNil(item)
				suite.assert.NotEqual(&internal.ObjAttr{}, item.attr)
				suite.assert.Equal(item.attr.Size, size) // new size should be set
				suite.assert.Equal(item.attr.Mode, mode) // new mode should be set
				suite.assert.True(item.exists)
			}
		})
	}
}

func (suite *attrCacheTestSuite) TestReadDirExists() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}
	size := int64(1024)
	mode := os.FileMode(0)

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			aAttr := generateNestedPathAttr(path, size, mode)

			options := internal.ReadDirOptions{Name: path}

			// Success
			// Entries Already Exist
			a, ab, ac := addDirectoryToCache(suite.assert, suite.attrCache, path, false)

			suite.assert.NotZero(suite.attrCache.lru.Len()) // cache should NOT be empty before read dir call and values should be untouched
			for _, p := range aAttr {
				assertUntouched(suite, p.Path)
			}
			suite.mock.EXPECT().ReadDir(options).Return(aAttr, nil)
			returnedAttr, err := suite.attrCache.ReadDir(options)
			suite.assert.NoError(err)
			suite.assert.Equal(aAttr, returnedAttr)

			// a paths should now be updated in the cache
			for p := a.Front(); p != nil; p = p.Next() {
				pString := p.Value.(string)
				item := getCacheItem(suite.attrCache, pString)
				suite.assert.NotNil(item)
				suite.assert.NotEqual(&internal.ObjAttr{}, item.attr)
				suite.assert.Equal(item.attr.Size, size) // new size should be set
				suite.assert.Equal(item.attr.Mode, mode) // new mode should be set
				suite.assert.True(item.exists)
			}

			// ab and ac paths should be untouched
			ab.PushBackList(ac)
			for p := ab.Front(); p != nil; p = p.Next() {
				assertUntouched(suite, p.Value.(string))
			}
		})
	}
}

func (suite *attrCacheTestSuite) TestReadDirError() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "ab", "ab/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.ReadDirOptions{Name: path}

			// Error
			suite.mock.EXPECT().ReadDir(options).Return(make([]*internal.ObjAttr, 0), errors.New("Failed to read a directory"))

			_, err := suite.attrCache.ReadDir(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))
		})
	}
}

// Tests Rename Directory
func (suite *attrCacheTestSuite) TestRenameDir() {
	defer suite.cleanupTest()
	var inputs = []struct {
		src string
		dst string
	}{
		{src: "a", dst: "ab"},
		{src: "a/", dst: "ab"},
		{src: "a", dst: "ab/"},
		{src: "a/", dst: "ab/"},
	}

	for _, input := range inputs {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(input.src+"->"+input.dst, func() {
			truncatedSrc := internal.TruncateDirName(input.src)
			truncatedDst := internal.TruncateDirName(input.dst)
			options := internal.RenameDirOptions{Src: input.src, Dst: input.dst}

			// Error
			suite.mock.EXPECT().RenameDir(options).Return(errors.New("Failed to rename a directory"))

			err := suite.attrCache.RenameDir(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedSrc))
			suite.assert.False(suite.attrCache.lru.Has(truncatedDst))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().RenameDir(options).Return(nil)

			err = suite.attrCache.RenameDir(options)
			suite.assert.NoError(err)
			assertDeleted(suite, truncatedSrc)
			suite.assert.False(suite.attrCache.lru.Has(truncatedDst))

			// Entry Already Exists
			a, ab, ac := addDirectoryToCache(suite.assert, suite.attrCache, input.src, false)

			suite.mock.EXPECT().RenameDir(options).Return(nil)

			err = suite.attrCache.RenameDir(options)
			suite.assert.NoError(err)
			// a paths should be deleted
			for p := a.Front(); p != nil; p = p.Next() {
				truncatedPath := internal.TruncateDirName(p.Value.(string))
				assertDeleted(suite, truncatedPath)
			}
			// ab paths should be invalidated
			for p := ab.Front(); p != nil; p = p.Next() {
				truncatedPath := internal.TruncateDirName(p.Value.(string))
				assertInvalid(suite, truncatedPath)
			}
			// ac paths should be untouched
			for p := ac.Front(); p != nil; p = p.Next() {
				truncatedPath := internal.TruncateDirName(p.Value.(string))
				assertUntouched(suite, truncatedPath)
			}
		})
	}
}

func (suite *attrCacheTestSuite) TestSyncRootInvalidatesCachedEntries() {
	defer suite.cleanupTest()
	paths := []struct {
		name string
		err  error
	}{
		{name: ""},
		{name: "cached.txt"},
		{name: "reports/file.txt"},
		{name: "reports/published.txt", err: syscall.ENOENT},
	}
	for _, path := range paths {
		options := internal.GetAttrOptions{Name: path.name}
		suite.mock.EXPECT().GetAttr(options).Return(getPathAttr(path.name, 11, 0644, false), path.err)
		_, err := suite.attrCache.GetAttr(options)
		suite.Require().ErrorIs(err, path.err)
	}

	options := internal.SyncDirOptions{}
	suite.mock.EXPECT().SyncDir(options).Return(nil)
	suite.Require().NoError(suite.attrCache.SyncDir(options))

	for _, path := range paths {
		options := internal.GetAttrOptions{Name: path.name}
		suite.mock.EXPECT().GetAttr(options).Return(getPathAttr(path.name, 3, 0644, false), nil)
		for range 2 {
			attr, err := suite.attrCache.GetAttr(options)
			if suite.assert.NoError(err, path.name) {
				suite.assert.Equal(int64(3), attr.Size, path.name)
			}
		}
	}
}

// Tests Create File
func (suite *attrCacheTestSuite) TestCreateFile() {
	defer suite.cleanupTest()
	path := "a"

	options := internal.CreateFileOptions{Name: path}

	// Error
	suite.mock.EXPECT().CreateFile(options).Return(nil, errors.New("Failed to create a file"))

	_, err := suite.attrCache.CreateFile(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, nil)

	_, err = suite.attrCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, false)
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, nil)

	_, err = suite.attrCache.CreateFile(options)
	suite.assert.NoError(err)
	assertInvalid(suite, path)
}

// Tests Open File
func (suite *attrCacheTestSuite) TestOpenFile() {
	defer suite.cleanupTest()
	path := "a"
	addPathToCache(suite.assert, suite.attrCache, path, false)
	truncate := internal.OpenFileOptions{Name: path, Flags: os.O_WRONLY | os.O_TRUNC}

	// Error
	suite.mock.EXPECT().OpenFile(truncate).Return(nil, errors.New("Failed to open a file"))

	_, err := suite.attrCache.OpenFile(truncate)
	suite.assert.Error(err)
	assertUntouched(suite, path)

	// Success without O_TRUNC
	options := internal.OpenFileOptions{Name: path, Flags: os.O_RDWR}
	suite.mock.EXPECT().OpenFile(options).Return(handlemap.NewHandle(path), nil)

	_, err = suite.attrCache.OpenFile(options)
	suite.assert.NoError(err)
	assertUntouched(suite, path)

	// Success with O_TRUNC
	suite.mock.EXPECT().OpenFile(truncate).Return(handlemap.NewHandle(path), nil)

	_, err = suite.attrCache.OpenFile(truncate)
	suite.assert.NoError(err)
	assertInvalid(suite, path)
}

// Tests Delete File
func (suite *attrCacheTestSuite) TestDeleteFile() {
	defer suite.cleanupTest()
	path := "a"

	options := internal.DeleteFileOptions{Name: path}

	// Error
	suite.mock.EXPECT().DeleteFile(options).Return(errors.New("Failed to delete a file"))

	err := suite.attrCache.DeleteFile(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().DeleteFile(options).Return(nil)

	err = suite.attrCache.DeleteFile(options)
	suite.assert.NoError(err)
	assertDeleted(suite, path)

	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, false)
	suite.mock.EXPECT().DeleteFile(options).Return(nil)

	err = suite.attrCache.DeleteFile(options)
	suite.assert.NoError(err)
	assertDeleted(suite, path)
}

// Tests Sync File
func (suite *attrCacheTestSuite) TestSyncFile() {
	defer suite.cleanupTest()
	path := "a"
	handle := handlemap.Handle{
		Path: path,
	}

	options := internal.SyncFileOptions{Handle: &handle}

	// Error
	suite.mock.EXPECT().SyncFile(options).Return(errors.New("Failed to sync a file"))

	err := suite.attrCache.SyncFile(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().SyncFile(options).Return(nil)

	err = suite.attrCache.SyncFile(options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, false)
	suite.mock.EXPECT().SyncFile(options).Return(nil)

	err = suite.attrCache.SyncFile(options)
	suite.assert.NoError(err)
	assertInvalid(suite, path)
}

// Tests Sync Directory
func (suite *attrCacheTestSuite) TestSyncDir() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.SyncDirOptions{Name: path}

			// Error
			suite.mock.EXPECT().SyncDir(options).Return(errors.New("Failed"))

			err := suite.attrCache.SyncDir(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().SyncDir(options).Return(nil)

			err = suite.attrCache.SyncDir(options)
			suite.assert.NoError(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Entry Already Exists
			a, ab, ac := addDirectoryToCache(suite.assert, suite.attrCache, path, false)

			suite.mock.EXPECT().SyncDir(options).Return(nil)

			err = suite.attrCache.SyncDir(options)
			suite.assert.NoError(err)
			// a paths should be deleted
			for p := a.Front(); p != nil; p = p.Next() {
				truncatedPath = internal.TruncateDirName(p.Value.(string))
				assertInvalid(suite, truncatedPath)
			}
			ab.PushBackList(ac) // ab and ac paths should be untouched
			for p := ab.Front(); p != nil; p = p.Next() {
				truncatedPath = internal.TruncateDirName(p.Value.(string))
				assertUntouched(suite, truncatedPath)
			}
		})
	}
}

// Tests Rename File
func (suite *attrCacheTestSuite) TestRenameFile() {
	defer suite.cleanupTest()
	src := "a"
	dst := "b"

	options := internal.RenameFileOptions{Src: src, Dst: dst}

	// Error
	suite.mock.EXPECT().RenameFile(options).Return(errors.New("Failed to rename a file"))

	err := suite.attrCache.RenameFile(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(src))
	suite.assert.False(suite.attrCache.lru.Has(dst))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().RenameFile(options).Return(nil)

	err = suite.attrCache.RenameFile(options)
	suite.assert.NoError(err)
	assertDeleted(suite, src)
	suite.assert.False(suite.attrCache.lru.Has(dst))

	// Src, Dst Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, src, false)
	addPathToCache(suite.assert, suite.attrCache, dst, false)
	options.SrcAttr = getCacheItem(suite.attrCache, src).attr
	options.SrcAttr.Size = 1
	options.SrcAttr.Mode = 2
	options.DstAttr = getCacheItem(suite.attrCache, dst).attr
	options.DstAttr.Size = 3
	options.DstAttr.Mode = 4
	srcAttrCopy := *options.SrcAttr

	suite.mock.EXPECT().RenameFile(options).Return(nil)
	err = suite.attrCache.RenameFile(options)
	suite.assert.NoError(err)
	assertDeleted(suite, src)
	modifiedDstAttr := getCacheItem(suite.attrCache, dst).attr
	assertSrcAttributeTimeChanged(suite, options.SrcAttr, srcAttrCopy)
	// Check the attributes of the dst are same as the src.
	assertAttributesTransferred(suite, options.SrcAttr, modifiedDstAttr)

	// Src Entry Exist and Dst Entry Don't Exist
	addPathToCache(suite.assert, suite.attrCache, src, false)
	// Add negative entry to cache for Dst
	suite.attrCache.lru.Put(dst, &attrCacheItem{cachedAt: time.Now()})
	options.SrcAttr = getCacheItem(suite.attrCache, src).attr
	options.DstAttr = getCacheItem(suite.attrCache, dst).attr
	options.SrcAttr.Size = 1
	options.SrcAttr.Mode = 2
	suite.mock.EXPECT().RenameFile(options).Return(nil)
	err = suite.attrCache.RenameFile(options)
	suite.assert.NoError(err)
	assertDeleted(suite, src)
	modifiedDstAttr = getCacheItem(suite.attrCache, dst).attr
	assertSrcAttributeTimeChanged(suite, options.SrcAttr, srcAttrCopy)
	assertAttributesTransferred(suite, options.SrcAttr, modifiedDstAttr)
}

// Tests Write File
func (suite *attrCacheTestSuite) TestWriteFileError() {
	defer suite.cleanupTest()
	path := "a"
	handle := handlemap.Handle{
		Path: path,
	}

	options := internal.WriteFileOptions{Handle: &handle, Metadata: nil}

	// Error
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: path, RetrieveMetadata: true}).Return(nil, nil)
	suite.mock.EXPECT().WriteFile(&options).Return(0, errors.New("Failed to write a file"))

	_, err := suite.attrCache.WriteFile(&options)
	suite.assert.Error(err)
	suite.assert.True(suite.attrCache.lru.Has(path)) // GetAttr call will add this to the cache
}

func (suite *attrCacheTestSuite) TestWriteFileDoesNotExist() {
	defer suite.cleanupTest()
	path := "a"
	handle := handlemap.Handle{
		Path: path,
	}

	options := internal.WriteFileOptions{Handle: &handle, Metadata: nil}
	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: path, RetrieveMetadata: true}).Return(nil, nil)
	suite.mock.EXPECT().WriteFile(&options).Return(0, nil)

	_, err := suite.attrCache.WriteFile(&options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(path)) // invalidated by WriteFile
}

func (suite *attrCacheTestSuite) TestWriteFileExists() {
	defer suite.cleanupTest()
	path := "a"
	handle := handlemap.Handle{
		Path: path,
	}

	options := internal.WriteFileOptions{Handle: &handle, Metadata: nil}
	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, true)
	suite.mock.EXPECT().WriteFile(&options).Return(0, nil)

	_, err := suite.attrCache.WriteFile(&options)
	suite.assert.NoError(err)
	assertInvalid(suite, path)
}

// Tests Truncate File
func (suite *attrCacheTestSuite) TestTruncateFile() {
	defer suite.cleanupTest()
	path := "a"
	size := 1024

	options := internal.TruncateFileOptions{Name: path, NewSize: int64(size)}

	// Error
	suite.mock.EXPECT().TruncateFile(options).Return(errors.New("Failed to truncate a file"))

	err := suite.attrCache.TruncateFile(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().TruncateFile(options).Return(nil)

	err = suite.attrCache.TruncateFile(options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, false)
	suite.mock.EXPECT().TruncateFile(options).Return(nil)

	err = suite.attrCache.TruncateFile(options)
	suite.assert.NoError(err)
	item := getCacheItem(suite.attrCache, path)
	suite.assert.Nil(item)
}

// Tests CopyFromFile
func (suite *attrCacheTestSuite) TestCopyFromFileError() {
	defer suite.cleanupTest()
	path := "a"

	options := internal.CopyFromFileOptions{Name: path, File: nil, Metadata: nil}
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: path, RetrieveMetadata: true}).Return(nil, nil)
	// Error
	suite.mock.EXPECT().CopyFromFile(options).Return(errors.New("Failed to copy from file"))

	err := suite.attrCache.CopyFromFile(options)
	suite.assert.Error(err)
	suite.assert.True(suite.attrCache.lru.Has(path)) // GetAttr call will add this to the cache
}

func (suite *attrCacheTestSuite) TestCopyFromFileDoesNotExist() {
	defer suite.cleanupTest()
	path := "a"

	options := internal.CopyFromFileOptions{Name: path, File: nil, Metadata: nil}
	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: path, RetrieveMetadata: true}).Return(nil, nil)
	suite.mock.EXPECT().CopyFromFile(options).Return(nil)

	err := suite.attrCache.CopyFromFile(options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(path)) // invalidated by CopyFromFile
}

func (suite *attrCacheTestSuite) TestCopyFromFileExists() {
	defer suite.cleanupTest()
	path := "a"

	options := internal.CopyFromFileOptions{Name: path, File: nil, Metadata: nil}
	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, path, true)
	suite.mock.EXPECT().CopyFromFile(options).Return(nil)

	err := suite.attrCache.CopyFromFile(options)
	suite.assert.NoError(err)
	assertInvalid(suite, path)
}

// GetAttr
func (suite *attrCacheTestSuite) TestGetAttrExistsDeleted() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "a/c1", "a/c1/", "a/c2", "a/c1/gc1", "ac"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {

			addDirectoryToCache(suite.assert, suite.attrCache, "a", false)
			// delete directory a and file ac
			suite.mock.EXPECT().DeleteDir(gomock.Any()).Return(nil)
			suite.mock.EXPECT().DeleteFile(gomock.Any()).Return(nil)
			_ = suite.attrCache.DeleteDir(internal.DeleteDirOptions{Name: "a"})
			_ = suite.attrCache.DeleteFile(internal.DeleteFileOptions{Name: "ac"})

			options := internal.GetAttrOptions{Name: path}

			result, err := suite.attrCache.GetAttr(options)
			suite.assert.Equal(syscall.ENOENT, err)
			suite.assert.Equal(&internal.ObjAttr{}, result)
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrExistsWithMetadata() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "a/c1", "a/c1/", "a/c2", "a/c1/gc1", "ab", "ab/", "ab/c1", "ac"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			addDirectoryToCache(suite.assert, suite.attrCache, "a", true) // add the paths to the cache with IsMetadataRetrived=true

			options := internal.GetAttrOptions{Name: path}
			// no call to mock component since attributes are accessible

			_, err := suite.attrCache.GetAttr(options)
			suite.assert.NoError(err)
			assertUntouched(suite, truncatedPath)
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrExistsWithoutMetadataNoSymlinks() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "a/c1", "a/c1/", "a/c2", "a/c1/gc1", "ab", "ab/", "ab/c1", "ac"}

	noSymlinks := true
	config := fmt.Sprintf("attr_cache:\n  no-symlinks: %t", noSymlinks)

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.setupTestHelper(config) // setup a new attr cache with a custom config (clean up will occur after the test as usual)
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			addDirectoryToCache(suite.assert, suite.attrCache, "a", true) // add the paths to the cache with IsMetadataRetrived=true

			options := internal.GetAttrOptions{Name: path}
			// no call to mock component since metadata is not needed in noSymlinks mode

			_, err := suite.attrCache.GetAttr(options)
			suite.assert.NoError(err)
			assertUntouched(suite, truncatedPath)
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrExistsWithoutMetadata() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "a/c1", "a/c1/", "a/c2", "a/c1/gc1", "ab", "ab/", "ab/c1", "ac"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			addDirectoryToCache(suite.assert, suite.attrCache, "a", false) // add the paths to the cache with IsMetadataRetrived=false

			options := internal.GetAttrOptions{Name: path}

			_, err := suite.attrCache.GetAttr(options)
			suite.assert.NoError(err)
			assertUntouched(suite, truncatedPath)
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrDoesNotExist() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/", "a/c1", "a/c1/", "a/c2", "a/c1/gc1", "ab", "ab/", "ab/c1", "ac"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)

			options := internal.GetAttrOptions{Name: path}
			// attributes should not be accessible so call the mock
			suite.mock.EXPECT().GetAttr(options).Return(getPathAttr(path, defaultSize, fs.FileMode(defaultMode), false), nil)

			suite.assert.Zero(suite.attrCache.lru.Len()) // cache should be empty before call
			_, err := suite.attrCache.GetAttr(options)
			suite.assert.NoError(err)
			assertUntouched(suite, truncatedPath) // item added to cache after
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrOtherError() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)

			someErr := errors.New("some unexpected error")
			options := internal.GetAttrOptions{Name: path}
			suite.mock.EXPECT().GetAttr(options).Return(&internal.ObjAttr{}, someErr)

			result, err := suite.attrCache.GetAttr(options)
			suite.assert.Equal(err, someErr)
			suite.assert.Equal(&internal.ObjAttr{}, result)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrEnonetError() {
	defer suite.cleanupTest()
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)

			options := internal.GetAttrOptions{Name: path}
			suite.mock.EXPECT().GetAttr(options).Return(&internal.ObjAttr{}, syscall.ENOENT)

			result, err := suite.attrCache.GetAttr(options)
			suite.assert.Equal(syscall.ENOENT, err)
			suite.assert.Equal(&internal.ObjAttr{}, result)
			item := getCacheItem(suite.attrCache, truncatedPath)
			suite.assert.NotNil(item)
			suite.assert.Nil(item.attr)
			suite.assert.False(item.exists)
			suite.assert.False(item.cachedAt.IsZero())
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrBareErrNotExistCachesNegativeEntry() {
	defer suite.cleanupTest()
	path := "a"
	options := internal.GetAttrOptions{Name: path}
	suite.mock.EXPECT().GetAttr(options).Return(&internal.ObjAttr{}, os.ErrNotExist)

	_, err := suite.attrCache.GetAttr(options)
	suite.assert.Equal(os.ErrNotExist, err)
	item := getCacheItem(suite.attrCache, path)
	suite.assert.NotNil(item)
	suite.assert.True(item.isNegativeEntry())
}

func (suite *attrCacheTestSuite) TestGetAttrPathErrorCachesNegativeEntry() {
	defer suite.cleanupTest()
	path := "a"
	pathErr := &fs.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
	options := internal.GetAttrOptions{Name: path}
	suite.mock.EXPECT().GetAttr(options).Return(&internal.ObjAttr{}, pathErr)

	_, err := suite.attrCache.GetAttr(options)
	suite.assert.Equal(pathErr, err)
	item := getCacheItem(suite.attrCache, path)
	suite.assert.NotNil(item)
	suite.assert.True(item.isNegativeEntry())
}

func (suite *attrCacheTestSuite) TestGetAttrSyscallEnoentCachesNegativeEntry() {
	defer suite.cleanupTest()
	path := "a"
	options := internal.GetAttrOptions{Name: path}
	suite.mock.EXPECT().GetAttr(options).Return(&internal.ObjAttr{}, syscall.ENOENT)

	_, err := suite.attrCache.GetAttr(options)
	suite.assert.Equal(syscall.ENOENT, err)
	item := getCacheItem(suite.attrCache, path)
	suite.assert.NotNil(item)
	suite.assert.True(item.isNegativeEntry())
}

func (suite *attrCacheTestSuite) TestGetAttrInvalidatedDuringFetch() {
	defer suite.cleanupTest()
	for _, test := range []struct {
		name       string
		lookupErr  error
		freshErr   error
		negative   bool
		invalidate func(string) error
	}{
		{name: "truncate", invalidate: func(path string) error {
			options := internal.TruncateFileOptions{Name: path, NewSize: 3}
			suite.mock.EXPECT().TruncateFile(options).Return(nil)
			return suite.attrCache.TruncateFile(options)
		}},
		{name: "open-truncate", invalidate: func(path string) error {
			options := internal.OpenFileOptions{Name: path, Flags: os.O_WRONLY | os.O_TRUNC}
			suite.mock.EXPECT().OpenFile(options).Return(handlemap.NewHandle(path), nil)
			_, err := suite.attrCache.OpenFile(options)
			return err
		}},
		{name: "create-after-enoent", lookupErr: syscall.ENOENT, invalidate: func(path string) error {
			options := internal.CreateFileOptions{Name: path}
			suite.mock.EXPECT().CreateFile(options).Return(handlemap.NewHandle(path), nil)
			_, err := suite.attrCache.CreateFile(options)
			return err
		}},
		{name: "delete", negative: true, invalidate: func(path string) error {
			options := internal.DeleteFileOptions{Name: path}
			suite.mock.EXPECT().DeleteFile(options).Return(nil)
			return suite.attrCache.DeleteFile(options)
		}},
		{name: "delete-directory", freshErr: syscall.ENOENT, invalidate: func(path string) error {
			options := internal.DeleteDirOptions{Name: filepath.Dir(path)}
			suite.mock.EXPECT().DeleteDir(options).Return(nil)
			return suite.attrCache.DeleteDir(options)
		}},
		{name: "sync-directory", invalidate: func(path string) error {
			options := internal.SyncDirOptions{Name: filepath.Dir(path)}
			suite.mock.EXPECT().SyncDir(options).Return(nil)
			return suite.attrCache.SyncDir(options)
		}},
		{name: "sync-root", invalidate: func(string) error {
			options := internal.SyncDirOptions{}
			suite.mock.EXPECT().SyncDir(options).Return(nil)
			return suite.attrCache.SyncDir(options)
		}},
		{name: "chmod", invalidate: func(path string) error {
			options := internal.ChmodOptions{Name: path, Mode: 0600}
			suite.mock.EXPECT().Chmod(options).Return(nil)
			return suite.attrCache.Chmod(options)
		}},
		{name: "rename-destination", lookupErr: syscall.ENOENT, invalidate: func(path string) error {
			options := internal.RenameFileOptions{Src: "source", Dst: path, SrcAttr: makeAttr("source")}
			suite.mock.EXPECT().RenameFile(options).Return(nil)
			return suite.attrCache.RenameFile(options)
		}},
	} {
		suite.Run(test.name, func() {
			check := assert.New(suite.T())
			path := filepath.Join(test.name, "file")
			options := internal.GetAttrOptions{Name: path}
			stale := getPathAttr(path, 11, 0644, false)
			started, resume := make(chan struct{}), make(chan struct{})
			done := make(chan struct{})
			suite.mock.EXPECT().GetAttr(options).DoAndReturn(func(internal.GetAttrOptions) (*internal.ObjAttr, error) {
				close(started)
				<-resume
				return stale, test.lookupErr
			})
			var firstAttr *internal.ObjAttr
			var firstErr error
			go func() {
				defer close(done)
				firstAttr, firstErr = suite.attrCache.GetAttr(options)
			}()
			<-started
			err := test.invalidate(path)
			close(resume)
			<-done
			suite.Require().NoError(err)
			check.Same(stale, firstAttr)
			check.ErrorIs(firstErr, test.lookupErr)

			if test.negative {
				_, err = suite.attrCache.GetAttr(options)
				check.ErrorIs(err, syscall.ENOENT)
			} else {
				fresh := getPathAttr(path, 3, 0600, false)
				suite.mock.EXPECT().GetAttr(options).Return(fresh, test.freshErr)
				attr, err := suite.attrCache.GetAttr(options)
				check.ErrorIs(err, test.freshErr)
				check.Same(fresh, attr)
				attr, err = suite.attrCache.GetAttr(options)
				check.ErrorIs(err, test.freshErr)
				if test.freshErr == nil {
					check.Same(fresh, attr)
				}
			}
			check.Empty(suite.attrCache.lru.inFlight, "finished lookups must not retain generation state")
		})
	}
}

func (suite *attrCacheTestSuite) TestGetAttrFillSurvivesUnrelatedInvalidation() {
	defer suite.cleanupTest()
	options := internal.GetAttrOptions{Name: "parent/file"}
	attr := makeAttr(options.Name)
	suite.mock.EXPECT().GetAttr(options).DoAndReturn(func(internal.GetAttrOptions) (*internal.ObjAttr, error) {
		suite.attrCache.lru.invalidatePath("parent/other")
		suite.attrCache.lru.invalidateDirectory("par")
		truncate := internal.TruncateFileOptions{Name: options.Name, NewSize: 0}
		suite.mock.EXPECT().TruncateFile(truncate).Return(syscall.EACCES)
		suite.assert.ErrorIs(suite.attrCache.TruncateFile(truncate), syscall.EACCES)
		return attr, nil
	})
	_, err := suite.attrCache.GetAttr(options)
	suite.Require().NoError(err)
	cached, err := suite.attrCache.GetAttr(options)
	suite.assert.NoError(err)
	suite.assert.Same(attr, cached)
}

func (suite *attrCacheTestSuite) TestGetAttrOverlappingInvalidatedFills() {
	defer suite.cleanupTest()
	options := internal.GetAttrOptions{Name: "file"}
	stale := getPathAttr(options.Name, 11, 0644, false)
	firstStarted, firstResume, firstDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	secondStarted, secondResume, secondDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	suite.mock.EXPECT().GetAttr(options).DoAndReturn(func(internal.GetAttrOptions) (*internal.ObjAttr, error) {
		close(firstStarted)
		<-firstResume
		return stale, nil
	})
	go func() {
		defer close(firstDone)
		_, _ = suite.attrCache.GetAttr(options)
	}()
	<-firstStarted
	suite.mock.EXPECT().GetAttr(options).DoAndReturn(func(internal.GetAttrOptions) (*internal.ObjAttr, error) {
		close(secondStarted)
		<-secondResume
		return stale, nil
	})
	go func() {
		defer close(secondDone)
		_, _ = suite.attrCache.GetAttr(options)
	}()
	<-secondStarted
	suite.attrCache.lru.invalidatePath(options.Name)
	close(firstResume)
	<-firstDone

	fresh := getPathAttr(options.Name, 3, 0644, false)
	suite.mock.EXPECT().GetAttr(options).Return(fresh, nil)
	_, err := suite.attrCache.GetAttr(options)
	close(secondResume)
	<-secondDone
	suite.Require().NoError(err)
	attr, err := suite.attrCache.GetAttr(options)
	suite.assert.NoError(err)
	suite.assert.Same(fresh, attr)
	suite.assert.Empty(suite.attrCache.lru.inFlight, "all overlapping lookups have finished")
}

// pauseListing starts a listing of dir through attr_cache and returns once the next component received it. The next
// component returns page when resume is called, and resume returns what the listing returned.
func (suite *attrCacheTestSuite) pauseListing(kind, dir string, page []*internal.ObjAttr) (resume func() ([]*internal.ObjAttr, error)) {
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var listed []*internal.ObjAttr
	var err error
	if kind == "StreamDir" {
		// libfuse lists a directory by its name with a trailing slash
		options := internal.StreamDirOptions{Name: dir + "/"}
		suite.mock.EXPECT().StreamDir(options).DoAndReturn(func(internal.StreamDirOptions) ([]*internal.ObjAttr, string, error) {
			close(started)
			<-release
			return page, "", nil
		})
		go func() {
			defer close(done)
			listed, _, err = suite.attrCache.StreamDir(options)
		}()
	} else {
		options := internal.ReadDirOptions{Name: dir}
		suite.mock.EXPECT().ReadDir(options).DoAndReturn(func(internal.ReadDirOptions) ([]*internal.ObjAttr, error) {
			close(started)
			<-release
			return page, nil
		})
		go func() {
			defer close(done)
			listed, err = suite.attrCache.ReadDir(options)
		}()
	}
	<-started
	return func() ([]*internal.ObjAttr, error) {
		close(release)
		<-done
		return listed, err
	}
}

func (suite *attrCacheTestSuite) TestListingInvalidatedDuringFetch() {
	defer suite.cleanupTest()
	for _, test := range []struct {
		name       string
		freshErr   error
		negative   bool
		invalidate func(dir, path string) error
	}{
		{name: "open-truncate", invalidate: func(_, path string) error {
			options := internal.OpenFileOptions{Name: path, Flags: os.O_WRONLY | os.O_TRUNC}
			suite.mock.EXPECT().OpenFile(options).Return(handlemap.NewHandle(path), nil)
			_, err := suite.attrCache.OpenFile(options)
			return err
		}},
		{name: "truncate", invalidate: func(_, path string) error {
			options := internal.TruncateFileOptions{Name: path, NewSize: 3}
			suite.mock.EXPECT().TruncateFile(options).Return(nil)
			return suite.attrCache.TruncateFile(options)
		}},
		{name: "delete", negative: true, invalidate: func(_, path string) error {
			options := internal.DeleteFileOptions{Name: path}
			suite.mock.EXPECT().DeleteFile(options).Return(nil)
			return suite.attrCache.DeleteFile(options)
		}},
		{name: "rename-source", negative: true, invalidate: func(_, path string) error {
			options := internal.RenameFileOptions{Src: path, Dst: "renamed/" + path}
			suite.mock.EXPECT().RenameFile(options).Return(nil)
			return suite.attrCache.RenameFile(options)
		}},
		{name: "rename-destination", invalidate: func(dir, path string) error {
			options := internal.RenameFileOptions{Src: dir + "/source", Dst: path, SrcAttr: makeAttr(dir + "/source")}
			suite.mock.EXPECT().RenameFile(options).Return(nil)
			return suite.attrCache.RenameFile(options)
		}},
		{name: "chmod", invalidate: func(_, path string) error {
			options := internal.ChmodOptions{Name: path, Mode: 0600}
			suite.mock.EXPECT().Chmod(options).Return(nil)
			return suite.attrCache.Chmod(options)
		}},
		{name: "delete-directory", freshErr: syscall.ENOENT, invalidate: func(dir, _ string) error {
			options := internal.DeleteDirOptions{Name: dir}
			suite.mock.EXPECT().DeleteDir(options).Return(nil)
			return suite.attrCache.DeleteDir(options)
		}},
		{name: "sync-directory", invalidate: func(dir, _ string) error {
			options := internal.SyncDirOptions{Name: dir}
			suite.mock.EXPECT().SyncDir(options).Return(nil)
			return suite.attrCache.SyncDir(options)
		}},
		{name: "sync-root", invalidate: func(string, string) error {
			options := internal.SyncDirOptions{}
			suite.mock.EXPECT().SyncDir(options).Return(nil)
			return suite.attrCache.SyncDir(options)
		}},
	} {
		for _, kind := range []string{"StreamDir", "ReadDir"} {
			suite.Run(kind+"-"+test.name, func() {
				check := assert.New(suite.T())
				dir := kind + "-" + test.name
				path := dir + "/file"
				page := []*internal.ObjAttr{getPathAttr(path, 11, 0644, false), getPathAttr(dir+"/other", 5, 0644, false)}
				resume := suite.pauseListing(kind, dir, page)
				err := test.invalidate(dir, path)
				listed, listErr := resume()
				suite.Require().NoError(err)
				check.NoError(listErr)
				check.Equal(page, listed, "the caller gets the listing even when it isn't cached")

				options := internal.GetAttrOptions{Name: path}
				if test.negative {
					_, err = suite.attrCache.GetAttr(options)
					check.ErrorIs(err, syscall.ENOENT)
				} else {
					fresh := getPathAttr(path, 3, 0600, false)
					suite.mock.EXPECT().GetAttr(options).Return(fresh, test.freshErr)
					attr, err := suite.attrCache.GetAttr(options)
					check.ErrorIs(err, test.freshErr)
					check.Same(fresh, attr)
				}
				check.Empty(suite.attrCache.lru.listings, "finished listings must not retain generation state")
			})
		}
	}
}

func (suite *attrCacheTestSuite) TestListingFillSurvivesUnrelatedInvalidation() {
	defer suite.cleanupTest()
	page := []*internal.ObjAttr{getPathAttr("dir/file", 11, 0644, false)}
	resume := suite.pauseListing("StreamDir", "dir", page)
	suite.attrCache.lru.invalidatePath("dirx/file")
	suite.attrCache.lru.invalidateDirectory("dirx")
	suite.attrCache.lru.deleteDirectory("di", time.Now())
	truncate := internal.TruncateFileOptions{Name: "dir/file", NewSize: 0}
	suite.mock.EXPECT().TruncateFile(truncate).Return(syscall.EACCES)
	suite.assert.ErrorIs(suite.attrCache.TruncateFile(truncate), syscall.EACCES)
	_, err := resume()
	suite.Require().NoError(err)

	attr, err := suite.attrCache.GetAttr(internal.GetAttrOptions{Name: "dir/file"})
	suite.assert.NoError(err)
	suite.assert.Same(page[0], attr)
}

// Tests Cache Timeout
func (suite *attrCacheTestSuite) TestCacheTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default attr cache generated
	cacheTimeout := 1
	config := fmt.Sprintf("attr_cache:\n  timeout-sec: %d", cacheTimeout)
	suite.setupTestHelper(config) // setup a new attr cache with a custom config (clean up will occur after the test as usual)
	suite.assert.Equal(time.Duration(cacheTimeout)*time.Second, suite.attrCache.cacheTimeout)

	path := "a"
	options := internal.GetAttrOptions{Name: path}
	// attributes should not be accessible so call the mock
	suite.mock.EXPECT().GetAttr(options).Return(getPathAttr(path, defaultSize, fs.FileMode(defaultMode), true), nil)

	suite.assert.Zero(suite.attrCache.lru.Len()) // cache should be empty before call
	_, err := suite.attrCache.GetAttr(options)
	suite.assert.NoError(err)
	assertUntouched(suite, path) // item added to cache after

	// Before cache timeout elapses, subsequent get attr should work without calling next component
	_, err = suite.attrCache.GetAttr(options)
	suite.assert.NoError(err)

	// Wait for cache timeout
	time.Sleep(time.Second * time.Duration(cacheTimeout))

	// After cache timeout elapses, subsequent get attr should need to call next component
	suite.mock.EXPECT().GetAttr(options).Return(getPathAttr(path, defaultSize, fs.FileMode(defaultMode), true), nil)
	_, err = suite.attrCache.GetAttr(options)
	suite.assert.NoError(err)
}

// Tests CreateLink
func (suite *attrCacheTestSuite) TestCreateLink() {
	defer suite.cleanupTest()
	link := "a.lnk"
	path := "a"

	options := internal.CreateLinkOptions{Name: link, Target: path}

	// Error
	suite.mock.EXPECT().CreateLink(options).Return(errors.New("Failed to create a link to a file"))

	err := suite.attrCache.CreateLink(options)
	suite.assert.Error(err)
	suite.assert.False(suite.attrCache.lru.Has(link))
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Success
	// Entry Does Not Already Exist
	suite.mock.EXPECT().CreateLink(options).Return(nil)

	err = suite.attrCache.CreateLink(options)
	suite.assert.NoError(err)
	suite.assert.False(suite.attrCache.lru.Has(link))
	suite.assert.False(suite.attrCache.lru.Has(path))

	// Entry Already Exists
	addPathToCache(suite.assert, suite.attrCache, link, false)
	addPathToCache(suite.assert, suite.attrCache, path, false)
	suite.mock.EXPECT().CreateLink(options).Return(nil)

	err = suite.attrCache.CreateLink(options)
	suite.assert.NoError(err)
	assertInvalid(suite, link)
	assertInvalid(suite, path)
}

// Tests Chmod
func (suite *attrCacheTestSuite) TestChmod() {
	defer suite.cleanupTest()
	mode := fs.FileMode(0)
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.ChmodOptions{Name: path, Mode: mode}

			// Error
			suite.mock.EXPECT().Chmod(options).Return(errors.New("Failed to chmod"))

			err := suite.attrCache.Chmod(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().Chmod(options).Return(nil)

			err = suite.attrCache.Chmod(options)
			suite.assert.NoError(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Entry Already Exists
			addPathToCache(suite.assert, suite.attrCache, path, false)
			suite.mock.EXPECT().Chmod(options).Return(nil)

			err = suite.attrCache.Chmod(options)
			suite.assert.NoError(err)
			item := getCacheItem(suite.attrCache, truncatedPath)
			suite.assert.NotNil(item)
			suite.assert.NotEqual(&internal.ObjAttr{}, item.attr)
			suite.assert.Equal(item.attr.Size, defaultSize)
			suite.assert.Equal(item.attr.Mode, mode) // new mode should be set
			suite.assert.True(item.exists)
		})
	}
}

// Tests Chown
func (suite *attrCacheTestSuite) TestChown() {
	defer suite.cleanupTest()
	// TODO: Implement when datalake chown is supported.
	owner := 0
	group := 0
	var paths = []string{"a", "a/"}

	for _, path := range paths {
		// This is a little janky but required since testify suite does not support running setup or clean up for subtests.
		suite.cleanupTest()
		suite.SetupTest()
		suite.Run(path, func() {
			truncatedPath := internal.TruncateDirName(path)
			options := internal.ChownOptions{Name: path, Owner: owner, Group: group}

			// Error
			suite.mock.EXPECT().Chown(options).Return(errors.New("Failed to chown"))

			err := suite.attrCache.Chown(options)
			suite.assert.Error(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Success
			// Entry Does Not Already Exist
			suite.mock.EXPECT().Chown(options).Return(nil)

			err = suite.attrCache.Chown(options)
			suite.assert.NoError(err)
			suite.assert.False(suite.attrCache.lru.Has(truncatedPath))

			// Entry Already Exists
			addPathToCache(suite.assert, suite.attrCache, path, false)
			suite.mock.EXPECT().Chown(options).Return(nil)

			err = suite.attrCache.Chown(options)
			suite.assert.NoError(err)
			assertUntouched(suite, truncatedPath)
		})
	}
}

// TestLRUEvictionOnMemoryLimit verifies that the LRU evicts the least-recently-used entry
// when the cache exceeds its configured memory limit.
func (suite *attrCacheTestSuite) TestLRUEvictionOnMemoryLimit() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	// setupTestHelper creates and starts the cache.
	suite.setupTestHelper(emptyConfig)

	// Insert one entry to measure its cost, then rebuild the LRU capped at 2 entries.
	path0 := "measure"
	item0 := &attrCacheItem{attr: getPathAttr(path0, defaultSize, fs.FileMode(defaultMode), false), exists: true, cachedAt: time.Now()}
	suite.attrCache.lru.Put(path0, item0)
	singleEntrySize := suite.attrCache.lru.Size()
	// Set max to exactly 2 entries.
	suite.attrCache.lru = newAttrCacheLRU(singleEntrySize * 2)

	// Add 3 entries (A, B, C in insertion order: A is LRU).
	pathA, pathB, pathLast := "lru_a", "lru_b", "lru_c"
	for _, p := range []string{pathA, pathB, pathLast} {
		item := &attrCacheItem{attr: getPathAttr(p, defaultSize, fs.FileMode(defaultMode), false), exists: true, cachedAt: time.Now()}
		suite.attrCache.lru.Put(p, item)
	}

	// Only 2 entries should remain, and A (the LRU) should have been evicted.
	suite.assert.Equal(2, suite.attrCache.lru.Len())
	suite.assert.False(suite.attrCache.lru.Has(pathA), "LRU entry should have been evicted")
	suite.assert.True(suite.attrCache.lru.Has(pathB))
	suite.assert.True(suite.attrCache.lru.Has(pathLast))
	suite.assert.LessOrEqual(suite.attrCache.lru.Size(), singleEntrySize*2)
}

// TestLRUOrderPreservesRecentlyAccessed verifies that a recently-accessed entry
// survives eviction over an older, less-recently-used entry.
func (suite *attrCacheTestSuite) TestLRUOrderPreservesRecentlyAccessed() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	suite.setupTestHelper(emptyConfig)

	// Measure single entry size and set limit to exactly 2 entries.
	path0 := "measure"
	item0 := &attrCacheItem{attr: getPathAttr(path0, defaultSize, fs.FileMode(defaultMode), false), exists: true, cachedAt: time.Now()}
	suite.attrCache.lru.Put(path0, item0)
	singleEntrySize := suite.attrCache.lru.Size()
	suite.attrCache.lru = newAttrCacheLRU(singleEntrySize * 2)

	// Insert A, then B.  Order: B (MRU) → A (LRU).
	pathA, pathB := "ord_a", "ord_b"
	for _, p := range []string{pathA, pathB} {
		item := &attrCacheItem{attr: getPathAttr(p, defaultSize, fs.FileMode(defaultMode), false), exists: true, cachedAt: time.Now()}
		suite.attrCache.lru.Put(p, item)
	}

	// Access A via GetAttr — this promotes A to MRU.  Order: A (MRU) → B (LRU).
	// pathA is valid in cache; GetAttr serves it without calling the mock.
	_, err := suite.attrCache.GetAttr(internal.GetAttrOptions{Name: pathA})
	suite.assert.NoError(err)

	// Add C — this should evict B (now LRU), not A.
	pathLast := "ord_c"
	itemLast := &attrCacheItem{attr: getPathAttr(pathLast, defaultSize, fs.FileMode(defaultMode), false), exists: true, cachedAt: time.Now()}
	suite.attrCache.lru.Put(pathLast, itemLast)

	suite.assert.Equal(2, suite.attrCache.lru.Len())
	suite.assert.True(suite.attrCache.lru.Has(pathA), "A was recently accessed and should survive")
	suite.assert.False(suite.attrCache.lru.Has(pathB), "B should be evicted (LRU)")
	suite.assert.True(suite.attrCache.lru.Has(pathLast))
}

// In order for 'go test' to run this suite, we need to create
// a normal test function and pass our suite to suite.Run
func TestAttrCacheTestSuite(t *testing.T) {
	suite.Run(t, new(attrCacheTestSuite))
}

// ---- TTL sweeper tests ----

type sweeperTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *sweeperTestSuite) SetupTest() {
	s.assert = assert.New(s.T())
}

// newSweeperCache builds a minimal AttrCache with no mock next-component,
// suitable for testing sweepExpired directly.
func newSweeperCache(timeout time.Duration) *AttrCache {
	ac := &AttrCache{cacheTimeout: timeout}
	ac.lru = newAttrCacheLRU(1 * 1024 * 1024)
	return ac
}

func expiredItem() *attrCacheItem {
	return &attrCacheItem{cachedAt: time.Now().Add(-1 * time.Hour), exists: true, attr: makeAttr("x")}
}

func freshItem() *attrCacheItem {
	return &attrCacheItem{cachedAt: time.Now(), exists: true, attr: makeAttr("x")}
}

// TestSweepExpiredRemovesExpiredEntries verifies that entries past their TTL are deleted
// and fresh entries within TTL are kept.
func (s *sweeperTestSuite) TestSweepExpiredRemovesExpiredEntries() {
	ac := newSweeperCache(100 * time.Millisecond)
	ac.lru.Put("expired", &attrCacheItem{cachedAt: time.Now().Add(-200 * time.Millisecond), exists: true, attr: makeAttr("expired")})
	ac.lru.Put("fresh", freshItem())

	ac.sweepExpired()

	s.assert.Equal(1, ac.lru.Len())
	_, ok := ac.lru.Peek("expired")
	s.assert.False(ok)
	_, ok = ac.lru.Peek("fresh")
	s.assert.True(ok)
}

// TestSweepExpiredKeepsFreshEntries verifies that no entries are removed when none have expired.
func (s *sweeperTestSuite) TestSweepExpiredKeepsFreshEntries() {
	ac := newSweeperCache(1 * time.Hour)
	ac.lru.Put("a", freshItem())
	ac.lru.Put("b", freshItem())

	ac.sweepExpired()

	s.assert.Equal(2, ac.lru.Len())
}

// TestSweepExpiredRemovesNegativeEntries verifies that expired tombstones are swept too.
func (s *sweeperTestSuite) TestSweepExpiredRemovesNegativeEntries() {
	ac := newSweeperCache(100 * time.Millisecond)
	ac.lru.Put("tombstone", &attrCacheItem{cachedAt: time.Now().Add(-200 * time.Millisecond), exists: false})

	ac.sweepExpired()

	s.assert.Equal(0, ac.lru.Len())
}

// TestSweepExpiredSkipsWhenCacheIsActive verifies the idle gate: if lastOp is recent
// (within cacheTimeout/2), the sweep is skipped entirely.
func (s *sweeperTestSuite) TestSweepExpiredSkipsWhenCacheIsActive() {
	ac := newSweeperCache(1 * time.Hour)
	ac.lru.Put("expired", expiredItem())

	// Simulate recent cache activity — well within the cacheTimeout/2 idle gate.
	ac.lru.lastOp.Store(time.Now().Unix())

	ac.sweepExpired()

	s.assert.Equal(1, ac.lru.Len(), "sweep must be skipped when cache is active")
}

// TestSweepExpiredRunsWhenCacheIsIdle verifies that entries are swept when lastOp
// indicates the cache has been idle for longer than cacheTimeout/2.
func (s *sweeperTestSuite) TestSweepExpiredRunsWhenCacheIsIdle() {
	ac := newSweeperCache(100 * time.Millisecond)
	ac.lru.Put("expired", &attrCacheItem{cachedAt: time.Now().Add(-200 * time.Millisecond)})

	// Simulate the cache being idle for 2 hours.
	ac.lru.lastOp.Store(time.Now().Add(-2 * time.Hour).Unix())

	ac.sweepExpired()

	s.assert.Equal(0, ac.lru.Len())
}

// TestSweepExpiredNoopWhenTimeoutZero verifies that sweep is a no-op when cacheTimeout == 0,
// preventing all entries from being treated as instantly expired.
func (s *sweeperTestSuite) TestSweepExpiredNoopWhenTimeoutZero() {
	ac := newSweeperCache(0)
	ac.lru.Put("entry", freshItem())

	ac.sweepExpired()

	s.assert.Equal(1, ac.lru.Len())
}

// TestSweeperGoroutineEvictsEntries is an integration test that starts the sweeper goroutine
// and verifies it removes expired entries within a few sweep cycles.
func (s *sweeperTestSuite) TestSweeperGoroutineEvictsEntries() {
	const timeout = 50 * time.Millisecond
	ac := &AttrCache{cacheTimeout: timeout}
	_ = ac.Start(context.Background())
	defer func() { _ = ac.Stop() }()

	ac.lru.cachePositiveEntry("file", makeAttr("file"))

	// Wait for the entry to expire and at least two sweep cycles to complete.
	time.Sleep(4 * timeout)

	s.assert.Equal(0, ac.lru.Len(), "sweeper goroutine must have removed the expired entry")
}

// TestGetAttrUpdatesLastOp verifies that GetAttr refreshes the idle-gate timestamp,
// preventing the sweeper from running during active lookup traffic.
func (s *sweeperTestSuite) TestGetAttrUpdatesLastOp() {
	ac := newSweeperCache(1 * time.Hour)
	ac.SetNextComponent(&attrCacheNoopNext{})

	before := time.Now()
	_, _ = ac.GetAttr(internal.GetAttrOptions{Name: "any"})

	stored := ac.lru.lastOp.Load()
	s.assert.NotZero(stored)
	s.assert.GreaterOrEqual(stored, before.Unix(), "lastOp must be updated by GetAttr")
}

// attrCacheNoopNext is a minimal Component stub used by sweeper tests that need
// a non-nil next component but don't care about its behaviour.
type attrCacheNoopNext struct{ internal.BaseComponent }

func (n *attrCacheNoopNext) GetAttr(_ internal.GetAttrOptions) (*internal.ObjAttr, error) {
	return nil, os.ErrNotExist
}

func TestSweeperTestSuite(t *testing.T) {
	suite.Run(t, new(sweeperTestSuite))
}
