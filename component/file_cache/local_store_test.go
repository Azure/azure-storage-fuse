// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type localStoreTestSuite struct {
	suite.Suite
	store *localStore
}

func (suite *localStoreTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	suite.Require().NoError(err)
	suite.store = newTestLocalStore(suite.T())
}

func newTestLocalStore(t *testing.T) *localStore {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	root, err := common.OpenCacheRoot(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return &localStore{dir: dir, root: root, dirPerm: 0755}
}

func (suite *localStoreTestSuite) TestDeleteMissingFile() {
	suite.NoError(suite.store.deleteFile("missing"))
}

func (suite *localStoreTestSuite) TestDeletePermissionErrorPreservesMode() {
	dir := filepath.Join(suite.store.dir, "locked")
	suite.Require().NoError(os.Mkdir(dir, 0700))
	path := filepath.Join(dir, "file")
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0600))
	suite.Require().NoError(os.Symlink("missing", filepath.Join(dir, "link")))
	probe := filepath.Join(dir, "probe")
	suite.Require().NoError(os.WriteFile(probe, nil, 0600))

	suite.Require().NoError(os.Chmod(dir, 0500))
	suite.T().Cleanup(func() {
		suite.NoError(os.Chmod(dir, 0700))
	})
	err := os.Remove(probe)
	if err == nil {
		suite.T().Skip("ordinary removal succeeded; directory permission denial cannot be exercised")
	}
	suite.Require().ErrorIs(err, fs.ErrPermission)

	for _, name := range []string{"locked/file", "locked/link"} {
		suite.ErrorIs(suite.store.deleteFile(name), fs.ErrPermission)
	}

	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0600), info.Mode().Perm(), "failed deletion must not widen file permissions")
	_, err = os.Lstat(filepath.Join(dir, "link"))
	suite.NoError(err)
}

func (suite *localStoreTestSuite) TestOpenForUploadRestoresMode() {
	path := filepath.Join(suite.store.dir, "file")
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0200))
	cached, err := suite.store.openFile("file", os.O_WRONLY, 0)
	suite.Require().NoError(err)
	defer cached.Close()

	ordinary, err := os.Open(path)
	if err == nil {
		suite.Require().NoError(ordinary.Close())
		suite.T().Skip("ordinary open succeeded; permission fallback cannot be exercised")
	}
	suite.Require().ErrorIs(err, fs.ErrPermission)

	f, finishUpload, err := suite.store.openForUpload("file", cached)
	suite.Require().NoError(err)
	defer f.Close()

	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0644), info.Mode().Perm())

	data, err := io.ReadAll(f)
	suite.NoError(err)
	suite.Equal("data", string(data))

	suite.NoError(finishUpload())
	info, err = os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0200), info.Mode().Perm())
}

func (suite *localStoreTestSuite) TestOpenForUploadRestoresModeOnReopenFailure() {
	path := filepath.Join(suite.store.dir, "file")
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0200))
	cached, err := suite.store.openFile("file", os.O_WRONLY, 0)
	suite.Require().NoError(err)
	defer cached.Close()

	attempts := 0
	f, finishUpload, err := suite.store.openForUploadWith("file", cached, func(path string) (*os.File, error) {
		attempts++
		if attempts == 1 {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
		info, err := os.Stat(path)
		suite.Require().NoError(err)
		suite.Equal(fs.FileMode(0644), info.Mode().Perm())
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
	})
	suite.ErrorIs(err, syscall.EMFILE)
	suite.Nil(f)
	suite.Nil(finishUpload)

	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0200), info.Mode().Perm())
}

func (suite *localStoreTestSuite) TestOpenForUploadRestoresModeWithoutParentSearch() {
	for _, reopenFails := range []bool{false, true} {
		name := "after-upload"
		if reopenFails {
			name = "reopen-failure"
		}
		suite.Run(name, func() {
			dir := filepath.Join(suite.store.dir, name)
			suite.Require().NoError(os.Mkdir(dir, 0700))
			path := filepath.Join(dir, "file")
			cached, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0200)
			suite.Require().NoError(err)
			defer cached.Close()
			defer func() { suite.NoError(os.Chmod(dir, 0700)) }()

			denySearch := func() {
				suite.Require().NoError(os.Chmod(dir, 0600))
				_, err := os.Stat(path)
				if err == nil {
					suite.T().Skip("path lookup succeeded; parent search denial cannot be exercised")
				}
				suite.Require().ErrorIs(err, fs.ErrPermission)
			}
			attempts := 0
			upload, finishUpload, err := suite.store.openForUploadWith(name+"/file", cached, func(path string) (*os.File, error) {
				attempts++
				if attempts == 1 {
					return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
				}
				if reopenFails {
					denySearch()
				}
				return os.Open(path)
			})
			if reopenFails {
				suite.ErrorIs(err, fs.ErrPermission)
				suite.Nil(upload)
				suite.Nil(finishUpload)
			} else {
				suite.Require().NoError(err)
				defer upload.Close()
				denySearch()
				suite.NoError(finishUpload())
			}
			info, err := cached.Stat()
			suite.Require().NoError(err)
			suite.Equal(fs.FileMode(0200), info.Mode().Perm())
		})
	}
}

func (suite *localStoreTestSuite) TestOpenForUploadReopenFailureIncludesRestoreError() {
	cached, err := suite.store.createFile("file", os.O_CREATE|os.O_RDWR, 0200)
	suite.Require().NoError(err)
	defer cached.Close()

	attempts := 0
	upload, finishUpload, err := suite.store.openForUploadWith("file", cached, func(path string) (*os.File, error) {
		attempts++
		if attempts == 1 {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
		suite.Require().NoError(cached.Close())
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
	})
	suite.ErrorIs(err, syscall.EMFILE)
	suite.ErrorIs(err, os.ErrClosed)
	suite.Nil(upload)
	suite.Nil(finishUpload)
}

// After a rename, the file at the handle's name can be a different file. Neither file's mode may change then.
func (suite *localStoreTestSuite) TestOpenForUploadLeavesRenamedFile() {
	cached, err := suite.store.createFile("renamed", os.O_CREATE|os.O_RDWR, 0200)
	suite.Require().NoError(err)
	defer cached.Close()
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.store.dir, "reused"), []byte("new"), 0200))

	attempts := 0
	upload, finishUpload, err := suite.store.openForUploadWith("reused", cached, func(path string) (*os.File, error) {
		attempts++
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
	})
	suite.ErrorIs(err, syscall.EACCES)
	suite.Nil(upload)
	suite.Nil(finishUpload)
	suite.Equal(1, attempts, "the upload must not retry after changing the mode of another file")
	for _, name := range []string{"renamed", "reused"} {
		info, err := os.Stat(filepath.Join(suite.store.dir, name))
		suite.Require().NoError(err)
		suite.Equal(fs.FileMode(0200), info.Mode().Perm(), name)
	}
}

func (suite *localStoreTestSuite) TestWalkPassesObjectNames() {
	for _, name := range []string{"dir/x", "dir/sub/y"} {
		f, err := suite.store.createFile(name, os.O_RDWR|os.O_CREATE, 0644)
		suite.Require().NoError(err)
		suite.Require().NoError(f.Close())
	}

	var names []string
	err := suite.store.walk("dir", func(name string, _ fs.DirEntry, err error) error {
		names = append(names, name)
		return err
	})
	suite.NoError(err)
	suite.Equal([]string{"dir", "dir/sub", "dir/sub/y", "dir/x"}, names)
}

func (suite *localStoreTestSuite) TestOperationsRejectLinksOutsideStore() {
	dir := suite.T().TempDir()
	protected := filepath.Join(dir, "protected")
	suite.Require().NoError(os.WriteFile(protected, []byte("original"), 0600))
	suite.Require().NoError(os.Symlink(protected, filepath.Join(suite.store.dir, "leaf")))
	suite.Require().NoError(os.Symlink(dir, filepath.Join(suite.store.dir, "subdir")))

	for _, name := range []string{"leaf", "subdir/protected"} {
		_, err := suite.store.createFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
		suite.Error(err)
		_, err = suite.store.openFile(name, os.O_RDONLY, 0)
		suite.Error(err)
		suite.Error(suite.store.chmod(name, 0777))
		suite.Error(suite.store.truncate(name, 0))
		suite.Error(suite.store.rename(name, "new"))
	}
	suite.Error(suite.store.deleteFile("subdir/protected"))
	suite.NoError(suite.store.deleteFile("leaf"))
	data, err := os.ReadFile(protected)
	suite.Require().NoError(err)
	suite.Equal("original", string(data))
	info, err := os.Stat(protected)
	suite.Require().NoError(err)
	suite.Equal(os.FileMode(0600), info.Mode().Perm())
}

func TestLocalStoreTestSuite(t *testing.T) {
	suite.Run(t, new(localStoreTestSuite))
}
