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
	calls int
	err   error
}

func (f *flushFileConn) StageAndCommit(_ string, _ *common.BlockOffsetList) error {
	f.calls++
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

func TestFlushFile(t *testing.T) {
	suite.Run(t, new(flushFileTestSuite))
}
