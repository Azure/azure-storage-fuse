// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

// openForUpload must open a file whose mode denies reading, and restore the mode before it returns.
func (suite *localStoreTestSuite) TestOpenForUploadRestoresMode() {
	path := filepath.Join(suite.store.dir, "file")
	suite.Require().NoError(os.WriteFile(path, []byte("data"), 0200))

	f, err := suite.store.openForUpload("file")
	suite.Require().NoError(err)
	defer f.Close()

	info, err := os.Stat(path)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0200), info.Mode().Perm())

	data, err := io.ReadAll(f)
	suite.NoError(err)
	suite.Equal("data", string(data))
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
