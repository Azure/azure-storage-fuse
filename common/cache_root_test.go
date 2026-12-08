// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type cacheRootTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (suite *cacheRootTestSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
}

func (suite *cacheRootTestSuite) TestRejectUnsafeRoots() {
	base := suite.T().TempDir()
	target := filepath.Join(base, "target")
	suite.Require().NoError(os.Mkdir(target, 0700))
	link := filepath.Join(base, "link")
	suite.Require().NoError(os.Symlink(target, link))
	for _, path := range []string{link, filepath.Join(link, "child"), ""} {
		root, err := OpenCacheRoot(path, true)
		suite.Error(err, path)
		suite.Nil(root)
	}
	suite.NoDirExists(filepath.Join(target, "child"))

	writable := filepath.Join(base, "writable")
	suite.Require().NoError(os.Mkdir(writable, 0700))
	suite.Require().NoError(os.Chmod(writable, 0777))
	root, err := OpenCacheRoot(writable, false)
	suite.Error(err)
	suite.Nil(root)
	root, err = OpenCacheRoot(filepath.Join(writable, "child"), true)
	suite.Error(err)
	suite.Nil(root)
	suite.NoDirExists(filepath.Join(writable, "child"))

	file := filepath.Join(base, "file")
	suite.Require().NoError(os.WriteFile(file, nil, 0600))
	root, err = OpenCacheRoot(file, false)
	suite.Error(err)
	suite.Nil(root)
}

func (suite *cacheRootTestSuite) TestNativeModesAndDirectoryOrderPreserved() {
	root, err := OpenCacheRoot(filepath.Join(suite.T().TempDir(), "cache"), true)
	suite.Require().NoError(err)
	defer root.Close()
	suite.Require().NoError(root.MkdirAll("z", os.FileMode(syscall.S_IFDIR|0700)))
	f, err := root.OpenFile("a", os.O_CREATE|os.O_RDWR, os.FileMode(syscall.S_IFREG|0600))
	suite.Require().NoError(err)
	suite.Require().NoError(f.Close())
	suite.Require().NoError(root.Chmod("a", os.FileMode(syscall.S_IFREG|0640)))
	info, err := root.Stat("a")
	suite.Require().NoError(err)
	suite.Equal(os.FileMode(0640), info.Mode().Perm())
	entries, err := root.ReadDir(".")
	suite.Require().NoError(err)
	suite.Require().Len(entries, 2)
	suite.Equal("a", entries[0].Name())
	suite.Equal("z", entries[1].Name())
}

func (suite *cacheRootTestSuite) TestRejectSymlinkEntries() {
	root, err := OpenCacheRoot(filepath.Join(suite.T().TempDir(), "cache"), true)
	suite.Require().NoError(err)
	defer root.Close()
	outside := suite.T().TempDir()
	victim := filepath.Join(outside, "marker")
	original := []byte("outside contents must not change")
	suite.Require().NoError(os.WriteFile(victim, original, 0600))
	suite.Require().NoError(os.Symlink(victim, filepath.Join(root.path, "leaf")))
	suite.Require().NoError(os.Symlink(outside, filepath.Join(root.path, "dir")))
	suite.Require().NoError(os.WriteFile(filepath.Join(root.path, "source"), nil, 0600))

	for _, name := range []string{"leaf", "dir/marker"} {
		f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
		suite.ErrorIs(err, syscall.ELOOP)
		suite.Nil(f)
		_, err = root.Stat(name)
		suite.ErrorIs(err, syscall.ELOOP)
		suite.ErrorIs(root.Chmod(name, 0777), syscall.ELOOP)
		suite.ErrorIs(root.Chown(name, os.Geteuid(), os.Getegid()), syscall.ELOOP)
		suite.ErrorIs(root.Chtimes(name, time.Now(), time.Now()), syscall.ELOOP)
		suite.ErrorIs(root.Truncate(name, 0), syscall.ELOOP)
		suite.ErrorIs(root.Remove(name), syscall.ELOOP)
		suite.ErrorIs(root.RemoveAll(name), syscall.ELOOP)
		suite.ErrorIs(root.Rename("source", name), syscall.ELOOP)
		suite.ErrorIs(root.Rename(name, "destination"), syscall.ELOOP)
	}
	suite.ErrorIs(root.MkdirAll("dir/child", 0755), syscall.ELOOP)
	_, err = root.ReadDir("dir")
	suite.ErrorIs(err, syscall.ELOOP)
	suite.NoDirExists(filepath.Join(outside, "child"))
	data, err := os.ReadFile(victim)
	suite.Require().NoError(err)
	suite.Equal(sha256.Sum256(original), sha256.Sum256(data))
	info, err := os.Stat(victim)
	suite.Require().NoError(err)
	suite.Equal(os.FileMode(0600), info.Mode().Perm())
}

func (suite *cacheRootTestSuite) TestPinnedRootSurvivesReplacementAndCleanup() {
	path := filepath.Join(suite.T().TempDir(), "cache")
	root, err := OpenCacheRoot(path, true)
	suite.Require().NoError(err)
	defer root.Close()
	outside := suite.T().TempDir()
	victim := filepath.Join(outside, "marker")
	suite.Require().NoError(os.WriteFile(victim, []byte("keep"), 0600))
	suite.Require().NoError(os.Mkdir(filepath.Join(path, "child"), 0700))
	suite.Require().NoError(os.Symlink(outside, filepath.Join(path, "child", "link")))
	moved := path + "-pinned"
	suite.Require().NoError(os.Rename(path, moved))
	suite.Require().NoError(os.Symlink(outside, path))
	f, err := root.OpenFile(filepath.Join(path, "new"), os.O_CREATE|os.O_RDWR, 0600)
	suite.Require().NoError(err)
	suite.Require().NoError(f.Close())
	suite.FileExists(filepath.Join(moved, "new"))
	suite.NoFileExists(filepath.Join(outside, "new"))
	suite.NoError(root.Cleanup())
	entries, err := os.ReadDir(moved)
	suite.Require().NoError(err)
	suite.Empty(entries)
	data, err := os.ReadFile(victim)
	suite.Require().NoError(err)
	suite.Equal("keep", string(data))
	suite.Error(TempCacheCleanup(path))
}

func (suite *cacheRootTestSuite) TestConcurrentEntryReplacement() {
	path := filepath.Join(suite.T().TempDir(), "cache")
	root, err := OpenCacheRoot(path, true)
	suite.Require().NoError(err)
	defer root.Close()
	outside := suite.T().TempDir()
	victim := filepath.Join(outside, "marker")
	original := []byte("outside")
	suite.Require().NoError(os.WriteFile(victim, original, 0600))
	dir := filepath.Join(path, "dir")
	parked := filepath.Join(path, "parked")
	suite.Require().NoError(os.Mkdir(dir, 0700))
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for range 200 {
			_ = os.Rename(dir, parked)
			_ = os.Symlink(outside, dir)
			_ = os.Remove(dir)
			_ = os.Rename(parked, dir)
		}
	})
	close(start)
	for range 200 {
		f, err := root.OpenFile("dir/marker", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
		if err == nil {
			_, _ = f.Write([]byte("cached"))
			_ = f.Close()
		}
		_ = root.Chmod("dir/marker", 0644)
		_ = root.Truncate("dir/marker", 1)
	}
	wg.Wait()
	data, err := os.ReadFile(victim)
	suite.Require().NoError(err)
	suite.Equal(sha256.Sum256(original), sha256.Sum256(data))
	info, err := os.Stat(victim)
	suite.Require().NoError(err)
	suite.Equal(os.FileMode(0600), info.Mode().Perm())
}

func (suite *cacheRootTestSuite) TestCleanupRejectsUnsafeRootAndPreservesNormalBehavior() {
	outside := suite.T().TempDir()
	victim := filepath.Join(outside, "marker")
	suite.Require().NoError(os.WriteFile(victim, []byte("keep"), 0600))
	link := filepath.Join(suite.T().TempDir(), "cache")
	suite.Require().NoError(os.Symlink(outside, link))
	suite.Error(TempCacheCleanup(link))
	suite.FileExists(victim)
	suite.NoError(TempCacheCleanup(filepath.Join(suite.T().TempDir(), "missing")))
	suite.NoError(TempCacheCleanup(""))

	path := filepath.Join(suite.T().TempDir(), "cache")
	suite.Require().NoError(os.MkdirAll(filepath.Join(path, "child"), 0700))
	suite.Require().NoError(os.WriteFile(filepath.Join(path, "child", "file"), nil, 0600))
	suite.Require().NoError(os.Symlink(outside, filepath.Join(path, "link")))
	suite.NoError(TempCacheCleanup(path))
	entries, err := os.ReadDir(path)
	suite.Require().NoError(err)
	suite.Empty(entries)
	suite.FileExists(victim)
}

func TestCacheRootTestSuite(t *testing.T) {
	suite.Run(t, new(cacheRootTestSuite))
}
