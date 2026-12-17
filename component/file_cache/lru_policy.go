// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

type lruNode struct {
	next    *lruNode
	prev    *lruNode
	usage   int
	deleted bool
	name    string
}

type lruPolicy struct {
	sync.Mutex

	// wait group for stopping the go-routines gracefully.
	wg sync.WaitGroup

	cachePolicyConfig

	nodeMap sync.Map

	head       *lruNode
	currMarker *lruNode
	lastMarker *lruNode

	// Closed once to stop background goroutines.
	done     chan struct{}
	stopOnce sync.Once

	// Files waiting to be deleted. Queuing never blocks, so callers may hold file locks.
	purgeLock    sync.Mutex
	purgePending map[string]struct{}
	purgeSignal  chan struct{}

	// Channel to contain files that are in use so push them up in lru list
	validateChan chan string

	// Ticker to check disk usage is within the limits configured or not
	diskUsageTicker *time.Ticker

	// Ticker to check for file eviction based on file-cache timeout
	cacheTimeoutTicker *time.Ticker

	// DU utility was found on the path or not
	duPresent bool
}

const (
	// Check for file expiry in below number of seconds
	CacheTimeoutCheckInterval = 5

	// Check for disk usage in below number of minutes
	DiskUsageCheckInterval = 1
)

// Retry deleting files whose lock was busy. This is a variable so tests can change it.
var purgeRetryInterval = 250 * time.Millisecond

var _ cachePolicy = &lruPolicy{}

func NewLRUPolicy(cfg cachePolicyConfig) cachePolicy {
	obj := &lruPolicy{
		cachePolicyConfig: cfg,
		head:              nil,
		currMarker: &lruNode{
			name:  "__",
			usage: -1,
		},
		lastMarker: &lruNode{
			name:  "##",
			usage: -1,
		},
		duPresent: false,
	}

	return obj
}

func (p *lruPolicy) StartPolicy() error {
	log.Trace("lruPolicy::StartPolicy")
	p.currMarker.prev = nil
	p.currMarker.next = p.lastMarker
	p.lastMarker.prev = p.currMarker
	p.lastMarker.next = nil
	p.head = p.currMarker

	p.done = make(chan struct{})
	p.stopOnce = sync.Once{}
	p.diskUsageTicker = nil
	p.cacheTimeoutTicker = nil

	p.purgePending = make(map[string]struct{})
	p.purgeSignal = make(chan struct{}, 1)
	p.validateChan = make(chan string, 10000)

	_, err := common.GetUsage(p.local.dir)
	if err == nil {
		p.duPresent = true
	} else {
		log.Err("lruPolicy::StartPolicy : 'du' command not found, disabling disk usage checks")
	}

	if p.duPresent {
		p.diskUsageTicker = time.NewTicker(DiskUsageCheckInterval * time.Minute)
	}

	// Only start the timeoutTicker if cacheTimeout is non-zero.
	// If cacheTimeout=0, we delete on invalidate so there is no need for a timeout monitor signal to be sent.
	log.Info("lruPolicy::StartPolicy : Policy set with %v timeout", p.cacheTimeout)

	if p.cacheTimeout != 0 {
		p.cacheTimeoutTicker = time.NewTicker(time.Duration(p.cacheTimeout) * time.Second)
	}

	p.wg.Add(2)
	go p.clearCache()
	go p.asyncCacheValid()

	return nil

}

func (p *lruPolicy) ShutdownPolicy() error {
	log.Trace("lruPolicy::ShutdownPolicy")
	p.stopOnce.Do(func() {
		if p.done != nil {
			close(p.done)
		}
		if p.diskUsageTicker != nil {
			p.diskUsageTicker.Stop()
		}
		if p.cacheTimeoutTicker != nil {
			p.cacheTimeoutTicker.Stop()
		}
	})
	// wait for all go-routines to stop.
	p.wg.Wait()
	return nil
}

func (p *lruPolicy) UpdateConfig(c cachePolicyConfig) error {
	log.Trace("lruPolicy::UpdateConfig")
	p.maxSizeMB = c.maxSizeMB
	p.highThreshold = c.highThreshold
	p.lowThreshold = c.lowThreshold
	p.maxEviction = c.maxEviction
	p.policyTrace = c.policyTrace
	return nil
}

func (p *lruPolicy) CacheValid(name string) {
	_, found := p.nodeMap.Load(name)
	if !found || p.validateChan == nil {
		p.cacheValidate(name)
		return
	}
	select {
	case p.validateChan <- name:
	case <-p.done:
	}
}

func (p *lruPolicy) CacheInvalidate(name string) {
	log.Trace("lruPolicy::CacheInvalidate : %s", name)

	// We check if the file is not in the nodeMap to deal with the case
	// where timeout is 0 and there are multiple handles open to the file.
	// When the first close comes, we will remove the entry from the map
	// and attempt to delete the file. This deletion will fail (and be skipped)
	// since there are other open handles. When the last close comes in, the map
	// will be clean so we we need to try deleting the file.
	_, found := p.nodeMap.Load(name)
	if p.cacheTimeout == 0 || !found {
		p.CachePurge(name)
	}
}

func (p *lruPolicy) CachePurge(name string) {
	log.Trace("lruPolicy::CachePurge : %s", name)

	p.removeNode(name)
	p.queuePurge(name)
}

func (p *lruPolicy) queuePurge(name string) {
	p.purgeLock.Lock()
	p.purgePending[name] = struct{}{}
	p.purgeLock.Unlock()

	select {
	case p.purgeSignal <- struct{}{}:
	default:
	}
}

// takePurges returns the files queued for deletion since the last call.
func (p *lruPolicy) takePurges() map[string]struct{} {
	p.purgeLock.Lock()
	defer p.purgeLock.Unlock()

	batch := p.purgePending
	p.purgePending = make(map[string]struct{})
	return batch
}

func (p *lruPolicy) IsCached(name string) bool {
	log.Trace("lruPolicy::IsCached : %s", name)

	p.Lock()
	defer p.Unlock()

	val, found := p.nodeMap.Load(name)
	if found {
		node := val.(*lruNode)
		log.Debug("lruPolicy::IsCached : %s, deleted:%t", name, node.deleted)
		if !node.deleted {
			return true
		}
	}
	log.Trace("lruPolicy::IsCached : %s, found %t", name, found)
	return false
}

func (p *lruPolicy) Name() string {
	return "lru"
}

// On validate name of the file was pushed on this channel so now update the LRU list
func (p *lruPolicy) asyncCacheValid() {
	defer p.wg.Done()
	for {
		select {
		case name := <-p.validateChan:
			p.refresh(name)

		case <-p.done:
			return
		}
	}
}

// refresh handles a hit that CacheValid queued for a file in the list. A file purged since then is
// skipped, so the late hit does not add it back.
func (p *lruPolicy) refresh(name string) {
	if val, found := p.nodeMap.Load(name); found {
		p.moveToFront(val.(*lruNode))
	}
}

func (p *lruPolicy) cacheValidate(name string) {
	val, found := p.nodeMap.Load(name)
	if !found {
		val, _ = p.nodeMap.LoadOrStore(name, &lruNode{name: name})
	}

	p.moveToFront(val.(*lruNode))
}

// moveToFront marks the file used and moves it to the head of the list.
func (p *lruPolicy) moveToFront(node *lruNode) {
	p.Lock()
	defer p.Unlock()

	// removeNode deletes the map entry before it takes the lock, so the node may have been removed
	// since the caller looked it up.
	if val, found := p.nodeMap.Load(node.name); !found || val != node {
		return
	}

	node.deleted = false

	if node == p.head {
		return
	}

	if node.next != nil {
		node.next.prev = node.prev
	}

	if node.prev != nil {
		node.prev.next = node.next
	}

	node.prev = nil
	node.next = p.head

	p.head.prev = node
	p.head = node
	node.usage++

}

// For all other timer based activities we check the stuff here
func (p *lruPolicy) clearCache() {
	log.Trace("lruPolicy::ClearCache")
	defer p.wg.Done()

	// Files whose lock was busy wait here and are retried only when the timer fires, so new
	// requests do not rescan them. The timer runs only while files are waiting.
	busy := make(map[string]struct{})
	var retry <-chan time.Time

	var diskUsageMonitor <-chan time.Time
	if p.diskUsageTicker != nil {
		diskUsageMonitor = p.diskUsageTicker.C
	}
	var cacheTimeoutMonitor <-chan time.Time
	if p.cacheTimeoutTicker != nil {
		cacheTimeoutMonitor = p.cacheTimeoutTicker.C
	}

	for {
		select {
		case <-p.purgeSignal:
			for name := range p.takePurges() {
				if _, waiting := busy[name]; !waiting && !p.deleteItem(name) {
					busy[name] = struct{}{}
				}
			}

		case <-retry:
			retry = nil
			for name := range busy {
				if p.deleteItem(name) {
					delete(busy, name)
				}
			}

		case <-cacheTimeoutMonitor:
			log.Trace("lruPolicy::Clear-timeout monitor")
			// File cache timeout has hit so delete all unused files for past N seconds
			p.updateMarker()
			p.printNodes()
			p.deleteExpiredNodes()

		case <-diskUsageMonitor:
			// File cache timeout has not occurred so just monitor the cache usage
			cleanupCount := 0
			pUsage := getUsagePercentage(p.local.dir, p.maxSizeMB, p.statsFn)
			if pUsage > p.highThreshold {
				continueDeletion := true
				for continueDeletion {
					log.Info("lruPolicy::ClearCache : High threshold reached %f > %f", pUsage, p.highThreshold)

					cleanupCount++
					p.updateMarker()
					p.printNodes()
					p.deleteExpiredNodes()

					pUsage := getUsagePercentage(p.local.dir, p.maxSizeMB, p.statsFn)
					if pUsage < p.lowThreshold || cleanupCount >= 3 {
						log.Info("lruPolicy::ClearCache : Threshold stabilized %f > %f", pUsage, p.lowThreshold)
						continueDeletion = false
					}
				}
			}

		case <-p.done:
			return
		}

		if len(busy) > 0 && retry == nil {
			retry = time.After(purgeRetryInterval)
		}
	}
}

func (p *lruPolicy) removeNode(name string) {
	log.Trace("lruPolicy::removeNode : %s", name)

	var node *lruNode = nil

	val, found := p.nodeMap.Load(name)
	if !found || val == nil {
		return
	}

	p.nodeMap.Delete(name)

	p.Lock()
	defer p.Unlock()

	node = val.(*lruNode)
	node.deleted = true

	if node == p.head {
		p.head = node.next
		p.head.prev = nil
		node.next = nil
		return
	}

	if node.next != nil {
		node.next.prev = node.prev
	}

	if node.prev != nil {
		node.prev.next = node.next
	}
	node.prev = nil
	node.next = nil
}

func (p *lruPolicy) updateMarker() {
	log.Trace("lruPolicy::updateMarker")

	p.Lock()
	node := p.lastMarker
	if node.next != nil {
		node.next.prev = node.prev
	}

	if node.prev != nil {
		node.prev.next = node.next
	}
	node.prev = nil
	node.next = p.head
	p.head.prev = node
	p.head = node

	p.lastMarker = p.currMarker
	p.currMarker = node

	p.Unlock()
}

func (p *lruPolicy) deleteExpiredNodes() {
	log.Debug("lruPolicy::deleteExpiredNodes : Starts")

	if p.lastMarker.next == nil {
		return
	}

	delItems := make([]*lruNode, 0)
	count := uint32(0)

	p.Lock()
	node := p.lastMarker.next
	p.lastMarker.next = nil

	if node != nil {
		node.prev = nil
	}

	for ; node != nil && count < p.maxEviction; node = node.next {
		delItems = append(delItems, node)
		node.deleted = true
		count++
	}

	if count >= p.maxEviction {
		log.Debug("lruPolicy::DeleteExpiredNodes : Max deletion count hit")
	}

	p.lastMarker.next = node
	if node != nil {
		node.prev = p.lastMarker
	}
	// Detach the evicted batch from the nodes that remain. Otherwise, removing the last evicted
	// node below would clear the back link of the first remaining node.
	if len(delItems) > 0 {
		delItems[len(delItems)-1].next = nil
	}
	p.Unlock()

	log.Debug("lruPolicy::deleteExpiredNodes : List generated %d items", count)

	for _, item := range delItems {
		if item.deleted {
			p.removeNode(item.name)
			if !p.deleteItem(item.name) {
				p.queuePurge(item.name)
			}
		}
	}

	log.Debug("lruPolicy::deleteExpiredNodes : Ends")
}

// deleteItem never waits for a file lock. It returns false if the lock is busy and deletion must be retried.
func (p *lruPolicy) deleteItem(name string) bool {
	log.Trace("lruPolicy::deleteItem : Deleting %s", name)

	// Delete only files below the cache directory, never the directory itself.
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." {
		log.Err("lruPolicy::DeleteItem : invalid file name [%s]", name)
		return true
	}

	entry, ok := p.files.tryLock(name)
	if !ok {
		log.Debug("lruPolicy::DeleteItem : File is busy %s", name)
		return false
	}
	defer p.files.unlock(entry)

	// Check if there are any open handles to this file or not
	inUse, err := p.files.localCopyOpen(entry, p.local)
	if err != nil {
		log.Err("lruPolicy::DeleteItem : failed to check local file %s [%s]", name, err.Error())
		p.CacheValid(name)
		return true
	}
	if inUse {
		log.Warn("lruPolicy::DeleteItem : File in use %s", name)
		p.CacheValid(name)
		return true
	}

	// There are no open handles for this file so its safe to remove this
	err = p.files.deleteLocalCopy(entry, p.local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("lruPolicy::DeleteItem : failed to delete local file %s [%s]", name, err.Error())
	}

	// File was deleted so try clearing its parent directory
	// TODO: Delete directories up the path recursively that are "safe to delete". Ensure there is no race between this code and code that creates directories (like OpenFile)
	// This might require something like hierarchical locking.
	return true
}

func (p *lruPolicy) printNodes() {
	if !p.policyTrace {
		return
	}

	node := p.head

	var count = 0
	log.Debug("lruPolicy::printNodes : Starts")

	for ; node != nil; node = node.next {
		log.Debug(" ==> (%d) %s", count, node.name)
		count++
	}

	log.Debug("lruPolicy::printNodes : Ends")
}
