// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package stats_manager

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
)

// EnableForTest turns on blobfuse stats collection for the duration of a unit test.
// Events are written to a regular file in a temporary directory instead of the health-monitor pipe,
// and the polling loop that waits for the health monitor is not started.
// The previous monitoring settings are restored when the test finishes.
func EnableForTest(t testing.TB) {
	t.Helper()

	transferFile := filepath.Join(t.TempDir(), "transferPipe")
	f, err := os.Create(transferFile)
	if err != nil {
		t.Fatalf("stats_manager::EnableForTest : unable to create transfer file [%v]", err)
	}
	enableMonitoring, bfsDisabled, send := common.EnableMonitoring, common.BfsDisabled, stMgrOpt.send
	common.EnableMonitoring, common.BfsDisabled = true, false
	stMgrOpt.send = func(message []byte) error {
		_, err := f.Write(message)
		return err
	}

	t.Cleanup(func() {
		common.EnableMonitoring, common.BfsDisabled, stMgrOpt.send = enableMonitoring, bfsDisabled, send
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
}

// StopAndGetStats stops the collector once it has processed every queued update and returns a copy of its
// aggregate stats. It returns nil if the collector was created while monitoring was disabled.
// The collector must not be used after this call.
func (sc *StatsCollector) StopAndGetStats() map[string]any {
	if sc == nil || sc.channel == nil {
		return nil
	}

	sc.Destroy()

	stMgrOpt.statsMtx.Lock()
	defer stMgrOpt.statsMtx.Unlock()
	return maps.Clone(stMgrOpt.statsList[sc.compIdx].Value)
}
