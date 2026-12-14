// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type cachePolicyTestSuite struct {
	suite.Suite
	assert    *assert.Assertions
	cachePath string
}

func (suite *cachePolicyTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	suite.assert = assert.New(suite.T())
	suite.cachePath = filepath.Join(suite.T().TempDir(), "file_cache")
	err = os.Mkdir(suite.cachePath, fs.FileMode(0777))
	suite.assert.NoError(err)
}

func (suite *cachePolicyTestSuite) cleanupTest() {
	os.RemoveAll(suite.cachePath)
}

func (suite *cachePolicyTestSuite) TestGetUsage() {
	defer suite.cleanupTest()
	f, _ := os.Create(filepath.Join(suite.cachePath, "test"))
	data := make([]byte, 1024*1024)
	_, err := f.Write(data)
	suite.assert.NoError(err)
	result, _ := common.GetUsage(suite.cachePath)
	suite.assert.InEpsilon(float64(1), math.Floor(result), 0.1)
	f.Close()
}

func (suite *cachePolicyTestSuite) TestGetUsagePercentage() {
	defer suite.cleanupTest()
	data := make([]byte, 1024*1024)

	f, _ := os.Create(filepath.Join(suite.cachePath, "test"))
	_, err := f.Write(data)
	suite.assert.NoError(err)
	recorded := make(map[string]any)
	result := getUsagePercentage(suite.cachePath, 4, func(_ string, key string, val any) {
		recorded[key] = val
	})
	// since the value might defer a little distro to distro
	suite.assert.GreaterOrEqual(result, float64(25))
	suite.assert.LessOrEqual(result, float64(30))
	suite.assert.Contains(recorded, cacheUsage)
	suite.assert.Contains(recorded, usgPer)
	f.Close()

	result = getUsagePercentage("/", 0, nil)
	// since the value might defer a little distro to distro
	suite.assert.GreaterOrEqual(result, float64(0))
	suite.assert.LessOrEqual(result, float64(90))
}

func (suite *cachePolicyTestSuite) TestDeleteFile() {
	defer suite.cleanupTest()
	f, _ := os.Create(filepath.Join(suite.cachePath, "test"))
	result := deleteFile(f.Name() + "not_exist")
	suite.assert.NoError(result)
	f.Close()
}

func TestCachePolicyTestSuite(t *testing.T) {
	suite.Run(t, new(cachePolicyTestSuite))
}
