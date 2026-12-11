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

	"github.com/stretchr/testify/suite"
)

type localStoreTestSuite struct {
	suite.Suite
	store *localStore
}

func (suite *localStoreTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	suite.Require().NoError(err)
	suite.store = &localStore{dir: suite.T().TempDir(), dirPerm: 0755}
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

	ordinary, err := os.Open(path)
	if err == nil {
		suite.Require().NoError(ordinary.Close())
		suite.T().Skip("ordinary open succeeded; permission fallback cannot be exercised")
	}
	suite.Require().ErrorIs(err, fs.ErrPermission)

	f, finishUpload, err := suite.store.openForUpload("file")
	suite.Require().NoError(err)
	defer f.Close()

	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0644), info.Mode().Perm())

	data, err := io.ReadAll(f)
	suite.NoError(err)
	suite.Equal("data", string(data))

	finishUpload()
	info, err = os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0200), info.Mode().Perm())
}

func (suite *localStoreTestSuite) TestOpenForUploadRestoresModeOnReopenFailure() {
	path := filepath.Join(suite.store.dir, "file")
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0200))

	attempts := 0
	f, finishUpload, err := suite.store.openForUploadWith("file", func(path string) (*os.File, error) {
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

func TestLocalStoreTestSuite(t *testing.T) {
	suite.Run(t, new(localStoreTestSuite))
}
