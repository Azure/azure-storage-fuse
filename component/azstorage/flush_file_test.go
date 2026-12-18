// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"syscall"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type flushFileConn struct {
	AzConnection
	calls     int
	path      string
	blockList *common.BlockOffsetList
	err       error
}

func (f *flushFileConn) StageAndCommit(path string, blockList *common.BlockOffsetList, _ map[string]*string, _ *internal.BlobProperties) error {
	f.calls++
	f.path = path
	f.blockList = blockList
	return f.err
}

type flushFileTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *flushFileTestSuite) SetupTest() {
	s.assert = assert.New(s.T())
	s.Require().NoError(log.SetDefaultLogger("silent", common.LogConfig{}))
}

func (s *flushFileTestSuite) TestCleanHandleWithoutCache() {
	az := &AzStorage{}
	handle := handlemap.NewHandle("file")
	s.assert.NoError(az.FlushFile(internal.FlushFileOptions{Handle: handle}))
}

func (s *flushFileTestSuite) TestDirtyHandleStillCommitsAndReportsErrors() {
	for _, commitErr := range []error{nil, syscall.EIO} {
		conn := &flushFileConn{err: commitErr}
		az := &AzStorage{storage: conn}
		handle := handlemap.NewHandle("file")
		handle.CacheObj = &handlemap.Cache{BlockOffsetList: &common.BlockOffsetList{}}
		handle.Flags.Set(handlemap.HandleFlagDirty)

		err := az.FlushFile(internal.FlushFileOptions{Handle: handle})
		s.assert.ErrorIs(err, commitErr)
		s.assert.Equal(1, conn.calls)
	}
}

func (s *flushFileTestSuite) TestCachedChangesWithoutHandleDirty() {
	for _, test := range []struct {
		name        string
		listChanged bool
	}{
		{name: "dirty block"},
		{name: "modified block list", listChanged: true},
	} {
		s.Run(test.name, func() {
			check := assert.New(s.T())
			for _, commitErr := range []error{nil, syscall.EIO} {
				conn := &flushFileConn{err: commitErr}
				az := &AzStorage{storage: conn}
				handle := handlemap.NewHandle("file")
				blockList := &common.BlockOffsetList{
					BlockList: []*common.Block{{Id: "block", EndIndex: 4, Data: []byte("data")}},
				}
				if test.listChanged {
					blockList.Flags.Set(common.BlobFlagBlockListModified)
				} else {
					blockList.BlockList[0].Flags.Set(common.DirtyBlock)
				}
				handle.CacheObj = &handlemap.Cache{BlockOffsetList: blockList}
				s.Require().False(handle.Dirty())

				err := az.FlushFile(internal.FlushFileOptions{Handle: handle})
				check.ErrorIs(err, commitErr)
				check.Equal(1, conn.calls)
				check.Equal(handle.Path, conn.path)
				check.Same(blockList, conn.blockList)
				check.False(handle.Dirty())
			}
		})
	}
}

func TestFlushFile(t *testing.T) {
	suite.Run(t, new(flushFileTestSuite))
}
