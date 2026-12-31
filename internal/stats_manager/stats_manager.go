// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package stats_manager

import (
	"bufio"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal/monitoripc"
	"golang.org/x/sys/unix"
)

type StatsCollector struct {
	channel    chan ChannelMsg
	workerDone sync.WaitGroup
	compIdx    int
	name       string
	send       func([]byte) error
}

type PipeMsg struct {
	Timestamp     string         `json:"timestamp"`
	ComponentName string         `json:"componentName,omitempty"`
	Operation     string         `json:"operation,omitempty"`
	Path          string         `json:"path,omitempty"`
	Value         map[string]any `json:"value,omitempty"`
}

type Events struct {
	Timestamp string
	Operation string
	Path      string
	Value     map[string]any
}

type Stats struct {
	Timestamp string
	Operation string
	Key       string
	Value     any
}

type ChannelMsg struct {
	IsEvent bool
	CompMsg any
}

type statsManagerOpt struct {
	statsList []*PipeMsg
	// map to store the last updated timestamp of component's stats
	// This way a component's stat which was not updated is not pushed to the transfer pipe
	cmpTimeMap map[string]string
	statsMtx   sync.Mutex
	send       func([]byte) error
}

var stMgrOpt statsManagerOpt

func StartMonitoring(pid int) (func() error, error) {
	server, err := monitoripc.Create(pid)
	if err != nil {
		return nil, err
	}
	var transferMtx sync.Mutex
	closed := false
	send := func(msg []byte) error {
		transferMtx.Lock()
		defer transferMtx.Unlock()
		if closed {
			return os.ErrClosed
		}
		return server.Send(msg)
	}
	stMgrOpt.send = send
	done := make(chan struct{})
	go func() {
		defer close(done)
		statsPolling(server.Poll, send)
	}()
	return func() error {
		transferMtx.Lock()
		closed = true
		err := server.Close()
		transferMtx.Unlock()
		<-done
		return err
	}, nil
}

func NewStatsCollector(componentName string) *StatsCollector {
	sc := &StatsCollector{}

	if common.MonitorBfs() {
		sc.channel = make(chan ChannelMsg, 10000)
		sc.name = componentName
		sc.send = stMgrOpt.send

		stMgrOpt.statsMtx.Lock()

		sc.compIdx = len(stMgrOpt.statsList)
		cmpSt := PipeMsg{
			Timestamp:     time.Now().Format(time.RFC3339),
			ComponentName: componentName,
			Operation:     "",
			Value:         make(map[string]any),
		}
		stMgrOpt.statsList = append(stMgrOpt.statsList, &cmpSt)

		stMgrOpt.cmpTimeMap[componentName] = cmpSt.Timestamp

		stMgrOpt.statsMtx.Unlock()

		sc.Init()
		log.Debug("stats_manager::NewStatsCollector : %v", componentName)
	}

	return sc
}

func (sc *StatsCollector) Init() {
	sc.workerDone.Add(1)
	go sc.statsDumper()
}

func (sc *StatsCollector) Destroy() {
	if sc != nil && sc.channel != nil {
		close(sc.channel)
		sc.workerDone.Wait()
	}
}

func (sc *StatsCollector) PushEvents(op string, path string, mp map[string]any) {
	if sc != nil && sc.channel != nil {
		event := Events{
			Timestamp: time.Now().Format(time.RFC3339),
			Operation: op,
			Path:      path,
		}

		if mp != nil {
			event.Value = make(map[string]any)
			maps.Copy(event.Value, mp)
		}

		sc.enqueue(ChannelMsg{
			IsEvent: true,
			CompMsg: event,
		})
	}
}

func (sc *StatsCollector) UpdateStats(op string, key string, val any) {
	if sc != nil && sc.channel != nil {
		st := Stats{
			Timestamp: time.Now().Format(time.RFC3339),
			Operation: op,
			Key:       key,
			Value:     val,
		}

		sc.enqueue(ChannelMsg{
			IsEvent: false,
			CompMsg: st,
		})
	}
}

func (sc *StatsCollector) enqueue(msg ChannelMsg) {
	select {
	case sc.channel <- msg:
		return
	default:
	}
	select {
	case <-sc.channel:
	default:
	}
	select {
	case sc.channel <- msg:
	default:
	}
}

func (sc *StatsCollector) statsDumper() {
	defer sc.workerDone.Done()

	for st := range sc.channel {
		// log.Debug("stats_manager::statsDumper : stats: %v", st)

		idx := sc.compIdx
		if st.IsEvent {
			if sc.send == nil {
				continue
			}
			event := st.CompMsg.(Events)
			pipeMsg := PipeMsg{
				Timestamp:     event.Timestamp,
				ComponentName: sc.name,
				Operation:     event.Operation,
				Path:          event.Path,
				Value:         event.Value,
			}

			msg, err := json.Marshal(pipeMsg)
			if err != nil {
				log.Err("stats_manager::statsDumper : Unable to marshal [%v]", err)
				continue
			}

			if err := sc.send(append(msg, '\n')); err != nil && !peerUnavailable(err) {
				log.Err("stats_manager::statsDumper : Unable to write to pipe [%v]", err)
			}

		} else {
			// accumulate component level stats
			stat := st.CompMsg.(Stats)

			// TODO: check if this lock can be removed
			stMgrOpt.statsMtx.Lock()

			_, isPresent := stMgrOpt.statsList[idx].Value[stat.Key]
			if !isPresent {
				stMgrOpt.statsList[idx].Value[stat.Key] = (int64)(0)
			}

			switch stat.Operation {
			case Increment:
				stMgrOpt.statsList[idx].Value[stat.Key] = stMgrOpt.statsList[idx].Value[stat.Key].(int64) + stat.Value.(int64)

			case Decrement:
				stMgrOpt.statsList[idx].Value[stat.Key] = stMgrOpt.statsList[idx].Value[stat.Key].(int64) - stat.Value.(int64)
				if stMgrOpt.statsList[idx].Value[stat.Key].(int64) < 0 {
					log.Err("stats_manager::statsDumper : Negative value %v after decrement of %v for component %v",
						stMgrOpt.statsList[idx].Value[stat.Key], stat.Key, stMgrOpt.statsList[idx].ComponentName)
				}

			case Replace:
				stMgrOpt.statsList[idx].Value[stat.Key] = stat.Value

			default:
				log.Debug("stats_manager::statsDumper : Incorrect operation for stats collection")
				stMgrOpt.statsMtx.Unlock()
				continue
			}
			stMgrOpt.statsList[idx].Timestamp = stat.Timestamp

			stMgrOpt.statsMtx.Unlock()
		}
	}
}

func statsPolling(pf *os.File, send func([]byte) error) {
	reader := bufio.NewReader(pf)
	for {
		// read the polling message sent by stats monitor
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				log.Err("stats_manager::statsPolling : Unable to read from pipe [%v]", err)
			}
			return
		}

		// validating poll message
		if !strings.Contains(string(line), "Poll at") {
			continue
		}

		type pendingStat struct {
			component, timestamp string
			data                 []byte
		}
		var pending []pendingStat
		stMgrOpt.statsMtx.Lock()
		for _, cmpSt := range stMgrOpt.statsList {
			if len(cmpSt.Value) == 0 {
				continue
			}

			if cmpSt.Timestamp == stMgrOpt.cmpTimeMap[cmpSt.ComponentName] {
				log.Debug("stats_manager::statsPolling : Skipping as there is no change in stats collected for %v", cmpSt.ComponentName)
				continue
			}

			msg, err := json.Marshal(cmpSt)
			if err != nil {
				log.Err("stats_manager::statsPolling : Unable to marshal [%v]", err)
				continue
			}

			pending = append(pending, pendingStat{cmpSt.ComponentName, cmpSt.Timestamp, append(msg, '\n')})
		}
		stMgrOpt.statsMtx.Unlock()

		for _, stat := range pending {
			if err := send(stat.data); err != nil {
				if !peerUnavailable(err) {
					log.Err("stats_manager::statsPolling : Unable to write to pipe [%v]", err)
				}
				break
			}
			stMgrOpt.statsMtx.Lock()
			stMgrOpt.cmpTimeMap[stat.component] = stat.timestamp
			stMgrOpt.statsMtx.Unlock()
		}
	}
}

func peerUnavailable(err error) bool {
	return errors.Is(err, unix.ENXIO) || errors.Is(err, unix.EPIPE) || errors.Is(err, os.ErrClosed)
}

func init() {
	stMgrOpt = statsManagerOpt{}
	stMgrOpt.cmpTimeMap = make(map[string]string)
}
