// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package stats_manager

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

var errCollectorStopped = errors.New("stats collector stopped")

const (
	fifoOpenInitialBackoff = 10 * time.Millisecond
	fifoOpenMaxBackoff     = 500 * time.Millisecond
)

type StatsCollector struct {
	channel          chan ChannelMsg
	stopCh           chan struct{}
	transferPipe     string
	chMu             sync.RWMutex
	closed           bool
	destroyOnce      sync.Once
	workerDone       sync.WaitGroup
	compIdx          int
	waitingForReader atomic.Bool

	pipeMu       sync.Mutex
	pipeFile     *os.File
	pipeIsFIFO   bool
	pipeCanceled bool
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
	cmpTimeMap  map[string]string
	pollStarted bool
	transferSem chan struct{}
	pollMtx     sync.Mutex
	statsMtx    sync.Mutex
}

var stMgrOpt statsManagerOpt

func acquireTransferLock(stopCh <-chan struct{}) bool {
	if stopCh == nil {
		stMgrOpt.transferSem <- struct{}{}
		return true
	}
	// Fast path: acquire immediately if uncontended.
	select {
	case stMgrOpt.transferSem <- struct{}{}:
		return true
	default:
	}
	select {
	case stMgrOpt.transferSem <- struct{}{}:
		return true
	case <-stopCh:
		return false
	}
}

func releaseTransferLock() {
	<-stMgrOpt.transferSem
}

func isStopped(stopCh <-chan struct{}) bool {
	if stopCh == nil {
		return false
	}
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

func NewStatsCollector(componentName string) *StatsCollector {
	sc := &StatsCollector{}

	if common.MonitorBfs() {
		sc.channel = make(chan ChannelMsg, 10000)
		sc.stopCh = make(chan struct{})
		sc.transferPipe = common.TransferPipe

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
	if sc.stopCh == nil {
		sc.stopCh = make(chan struct{})
	}
	if sc.transferPipe == "" {
		sc.transferPipe = common.TransferPipe
	}
	sc.workerDone.Add(1)
	go sc.statsDumper()

	stMgrOpt.pollMtx.Lock()
	defer stMgrOpt.pollMtx.Unlock()
	if !stMgrOpt.pollStarted {
		stMgrOpt.pollStarted = true
		go statsPolling()
	}
}

func (sc *StatsCollector) Destroy() {
	if sc == nil {
		return
	}
	sc.destroyOnce.Do(func() {
		sc.chMu.Lock()
		sc.closed = true
		if sc.stopCh != nil {
			close(sc.stopCh)
		}
		if sc.channel == nil {
			sc.chMu.Unlock()
			return
		}
		close(sc.channel)
		sc.chMu.Unlock()

		sc.cancelPipeWrite()
		sc.workerDone.Wait()
	})
}

func (sc *StatsCollector) setPipeFile(f *os.File, isFIFO bool) {
	sc.pipeMu.Lock()
	sc.pipeFile = f
	sc.pipeIsFIFO = isFIFO
	if isFIFO && sc.pipeCanceled {
		_ = f.SetWriteDeadline(time.Now())
	}
	sc.pipeMu.Unlock()
}

func (sc *StatsCollector) clearPipeFile() {
	sc.pipeMu.Lock()
	sc.pipeFile = nil
	sc.pipeIsFIFO = false
	sc.pipeMu.Unlock()
}

func (sc *StatsCollector) cancelPipeWrite() {
	sc.pipeMu.Lock()
	sc.pipeCanceled = true
	if sc.pipeFile != nil && sc.pipeIsFIFO {
		_ = sc.pipeFile.SetWriteDeadline(time.Now())
	}
	sc.pipeMu.Unlock()
}

func (sc *StatsCollector) openTransferPipe(pipePath string) (*os.File, bool, error) {
	backoff := fifoOpenInitialBackoff
	defer sc.waitingForReader.Store(false)
	for {
		// O_NONBLOCK avoids blocking forever in open(2) when no reader (bfusemon) has opened the
		// FIFO yet, and ensures Go registers the FIFO fd with the runtime poller so SetWriteDeadline
		// can interrupt a blocked write during Destroy.
		f, err := os.OpenFile(pipePath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			fi, statErr := f.Stat()
			isFIFO := statErr == nil && fi.Mode()&os.ModeNamedPipe != 0
			return f, isFIFO, nil
		}
		if !errors.Is(err, syscall.ENXIO) {
			return nil, false, err
		}

		if isStopped(sc.stopCh) {
			return nil, false, errCollectorStopped
		}

		sc.waitingForReader.Store(true)
		timer := time.NewTimer(backoff)
		select {
		case <-sc.stopCh:
			timer.Stop()
			return nil, false, errCollectorStopped
		case <-timer.C:
		}

		if backoff < fifoOpenMaxBackoff {
			backoff = min(backoff*2, fifoOpenMaxBackoff)
		}
	}
}

func (sc *StatsCollector) enqueue(msg ChannelMsg) {
	if sc == nil {
		return
	}
	sc.chMu.RLock()
	defer sc.chMu.RUnlock()
	if sc.closed || sc.channel == nil {
		return
	}
	select {
	case sc.channel <- msg:
	default:
		// Channel is full: drop one oldest entry and retry without blocking the caller.
		select {
		case <-sc.channel:
		default:
		}
		select {
		case sc.channel <- msg:
		default:
		}
	}
}

func (sc *StatsCollector) PushEvents(op string, path string, mp map[string]any) {
	if sc == nil || !common.MonitorBfs() {
		return
	}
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

func (sc *StatsCollector) UpdateStats(op string, key string, val any) {
	if sc == nil || !common.MonitorBfs() {
		return
	}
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

func (sc *StatsCollector) statsDumper() {
	defer sc.workerDone.Done()

	err := createPipe(sc.transferPipe)
	if err != nil {
		log.Err("stats_manager::statsDumper : [%v]", err)
		disableMonitoring()
		return
	}

	f, isFIFO, err := sc.openTransferPipe(sc.transferPipe)
	if err != nil {
		if errors.Is(err, errCollectorStopped) {
			return
		}
		log.Err("stats_manager::statsDumper : unable to open pipe file [%v]", err)
		disableMonitoring()
		return
	}
	sc.setPipeFile(f, isFIFO)
	defer func() {
		sc.clearPipeFile()
		_ = f.Close()
	}()

	log.Info("stats_manager::statsDumper : opened transfer pipe file")

	var lockStopCh <-chan struct{}
	if isFIFO {
		lockStopCh = sc.stopCh
	}

	for st := range sc.channel {
		// log.Debug("stats_manager::statsDumper : stats: %v", st)

		idx := sc.compIdx
		if st.IsEvent {
			event := st.CompMsg.(Events)
			pipeMsg := PipeMsg{
				Timestamp:     event.Timestamp,
				ComponentName: stMgrOpt.statsList[idx].ComponentName,
				Operation:     event.Operation,
				Path:          event.Path,
				Value:         event.Value,
			}

			msg, err := json.Marshal(pipeMsg)
			if err != nil {
				log.Err("stats_manager::statsDumper : Unable to marshal [%v]", err)
				continue
			}

			// log.Debug("stats_manager::statsDumper : stats: %v", string(msg))

			if !acquireTransferLock(lockStopCh) {
				return
			}
			_, err = f.Write(append(msg, '\n'))
			releaseTransferLock()
			if err != nil {
				if isFIFO && isStopped(sc.stopCh) {
					return
				}
				log.Err("stats_manager::statsDumper : Unable to write to pipe [%v]", err)
				disableMonitoring()
				break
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

func statsPolling() {
	// create polling pipe
	err := createPipe(common.PollingPipe)
	if err != nil {
		log.Err("stats_manager::statsPolling : [%v]", err)
		disableMonitoring()
		return
	}

	// open polling pipe
	pf, err := os.OpenFile(common.PollingPipe, os.O_RDONLY, os.ModeNamedPipe)
	if err != nil {
		fmt.Printf("stats_manager::statsPolling : unable to open pipe file [%v]", err)
		return
	}
	defer pf.Close()

	log.Info("stats_manager::statsPolling : opened polling pipe file")

	reader := bufio.NewReader(pf)

	// create transfer pipe
	err = createPipe(common.TransferPipe)
	if err != nil {
		log.Err("stats_manager::statsPolling : [%v]", err)
		disableMonitoring()
		return
	}

	// open transfer pipe
	tf, err := os.OpenFile(common.TransferPipe, os.O_CREATE|os.O_WRONLY, 0777)
	if err != nil {
		log.Err("stats_manager::statsPolling : unable to open pipe file [%v]", err)
		disableMonitoring()
		return
	}
	defer tf.Close()

	log.Info("stats_manager::statsPolling : opened transfer pipe file")

	for {
		// read the polling message sent by stats monitor
		line, err := reader.ReadBytes('\n')
		if err != nil {
			log.Err("stats_manager::statsPolling : Unable to read from pipe [%v]", err)
			disableMonitoring()
			break
		}

		// validating poll message
		if !strings.Contains(string(line), "Poll at") {
			continue
		}

		// TODO: check if this lock can be removed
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

			// log.Debug("stats_manager::statsPolling : stats: %v", string(msg))

			// send the stats collected so far to transfer pipe
			acquireTransferLock(nil)
			_, err = fmt.Fprintf(tf, "%v\n", string(msg))
			releaseTransferLock()
			if err != nil {
				log.Err("stats_manager::statsDumper : Unable to write to pipe [%v]", err)
				disableMonitoring()
				break
			}

			stMgrOpt.cmpTimeMap[cmpSt.ComponentName] = cmpSt.Timestamp
		}
		stMgrOpt.statsMtx.Unlock()
	}
}

func createPipe(pipe string) error {
	stMgrOpt.pollMtx.Lock()
	defer stMgrOpt.pollMtx.Unlock()

	_, err := os.Stat(pipe)
	if os.IsNotExist(err) {
		err = syscall.Mkfifo(pipe, 0666)
		if err != nil {
			log.Err("stats_manager::createPipe : unable to create pipe %v [%v]", pipe, err)
			return err
		}
	} else if err != nil {
		log.Err("stats_manager::createPipe : [%v]", err)
		return err
	}
	return nil
}

func disableMonitoring() {
	common.EnableMonitoring = false
	log.Debug("stats_manager::disableMonitoring : disabling monitoring flag")
}

func init() {
	stMgrOpt = statsManagerOpt{
		cmpTimeMap:  make(map[string]string),
		transferSem: make(chan struct{}, 1),
	}
}
