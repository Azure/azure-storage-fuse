// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package blobfuse_stats

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal/monitoripc"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
	hmcommon "github.com/Azure/azure-storage-fuse/v2/tools/health-monitor/common"
	hminternal "github.com/Azure/azure-storage-fuse/v2/tools/health-monitor/internal"
)

type BlobfuseStats struct {
	name         string
	pollInterval int
}

func (bfs *BlobfuseStats) GetName() string {
	return bfs.name
}

func (bfs *BlobfuseStats) SetName(name string) {
	bfs.name = name
}

func (bfs *BlobfuseStats) Monitor() error {
	err := bfs.Validate()
	if err != nil {
		log.Err("StatsReader::Monitor : [%v]", err)
		return err
	}
	log.Debug("StatsReader::Monitor : started")

	pid, err := strconv.Atoi(hmcommon.Pid)
	if err != nil {
		return fmt.Errorf("invalid blobfuse2 PID: %w", err)
	}
	transfer, poll, err := monitoripc.Connect(pid)
	if err != nil {
		log.Err("StatsReader::Monitor : unable to connect to blobfuse2 IPC [%v]", err)
		return err
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		defer transfer.Close()
		defer poll.Close()
		bfs.statsPoll(poll, done)
	}()
	err = bfs.statsReader(transfer)
	close(done)
	<-stopped
	return err
}

func (bfs *BlobfuseStats) ExportStats(timestamp string, st any) {
	se, err := hminternal.NewStatsExporter()
	if err != nil || se == nil {
		log.Err("StatsReader::ExportStats : Error in creating stats exporter instance [%v]", err)
		return
	}

	se.AddMonitorStats(bfs.GetName(), timestamp, st)
}

func (bfs *BlobfuseStats) Validate() error {
	if bfs.pollInterval <= 0 {
		return fmt.Errorf("blobfuse-poll-interval must be positive")
	}

	err := hmcommon.CheckProcessStatus(hmcommon.Pid)
	if err != nil {
		return err
	}

	return nil
}

func (bfs *BlobfuseStats) statsReader(f *os.File) error {
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				return nil
			}
			log.Err("StatsReader::statsReader : [%v]", err)
			return err
		}

		// log.Debug("StatsReader::statsReader : Line: %v", string(line))

		st := stats_manager.PipeMsg{}
		err = json.Unmarshal(line, &st)
		if err != nil {
			log.Err("StatsReader::statsReader : Unable to unmarshal json [%v]", err)
			continue
		}
		bfs.ExportStats(st.Timestamp, st)
	}

}

func (bfs *BlobfuseStats) statsPoll(pf *os.File, done <-chan struct{}) {
	ticker := time.NewTicker(time.Duration(bfs.pollInterval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case t := <-ticker.C:
			if err := pf.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				log.Err("StatsReader::statsPoll : unable to set pipe deadline [%v]", err)
				return
			}
			if _, err := fmt.Fprintf(pf, "Poll at %v\n", t.Format(time.RFC3339)); err != nil {
				log.Err("StatsReader::statsPoll : [%v]", err)
				return
			}
		}
	}
}

func NewBlobfuseStatsMonitor() hminternal.Monitor {
	bfs := &BlobfuseStats{
		pollInterval: hmcommon.BfsPollInterval,
	}

	bfs.SetName(hmcommon.BlobfuseStats)

	return bfs
}

func init() {
	hminternal.AddMonitor(hmcommon.BlobfuseStats, NewBlobfuseStatsMonitor)
}
