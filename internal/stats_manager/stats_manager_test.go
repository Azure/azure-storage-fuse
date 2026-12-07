// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package stats_manager

import (
	"sync"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type statsManagerTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *statsManagerTestSuite) SetupTest() {
	s.assert = assert.New(s.T())
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	s.assert.NoError(err)
}

func (s *statsManagerTestSuite) TestDestroyNilAndUninitialized() {
	var nilCollector *StatsCollector
	s.assert.NotPanics(func() {
		nilCollector.Destroy()
		nilCollector.PushEvents("op", "path", nil)
		nilCollector.UpdateStats(Increment, "key", int64(1))
	})

	uninit := &StatsCollector{}
	s.assert.NotPanics(func() {
		uninit.Destroy()
		uninit.Destroy()
	})
}

func (s *statsManagerTestSuite) TestDestroyIdempotentAndSafeWithConcurrentWrites() {
	EnableForTest(s.T())

	sc := NewStatsCollector("test_component")

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 200 {
				sc.PushEvents("open", "file", map[string]any{"id": id, "n": j})
				sc.UpdateStats(Increment, "opens", int64(1))
			}
		}(i)
	}

	var destroyWg sync.WaitGroup
	for range 3 {
		destroyWg.Add(1)
		go func() {
			defer destroyWg.Done()
			sc.Destroy()
		}()
	}

	destroyWg.Wait()
	wg.Wait()

	// Post-destroy writes and repeated Destroy calls must be no-ops.
	s.assert.NotPanics(func() {
		sc.PushEvents("open", "after_destroy", nil)
		sc.UpdateStats(Increment, "opens", int64(1))
		sc.Destroy()
	})
}

func (s *statsManagerTestSuite) TestDestroyDrainsEvenAfterMonitoringDisabled() {
	EnableForTest(s.T())

	sc := NewStatsCollector("test_disabled_component")
	sc.UpdateStats(Increment, "reads", int64(1))

	// Simulate monitoring being disabled dynamically (e.g. broken pipe) before Destroy runs.
	common.EnableMonitoring = false

	sc.Destroy()

	// Verify channel was actually closed (a second close would panic if not guarded, and reading returns ok==false).
	_, ok := <-sc.channel
	s.assert.False(ok, "collector channel should be closed even if monitoring was disabled before Destroy")
}

func TestStatsManagerTestSuite(t *testing.T) {
	suite.Run(t, new(statsManagerTestSuite))
}
