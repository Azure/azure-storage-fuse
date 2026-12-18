// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

// lruPolicy evicts cached files in the background: those that weren't used for a while, the least recently used ones
// when the cache gets too big, and those that CachePurge asks for. The fileTable keeps the cached files in the order
// of their last use.
type lruPolicy struct {
	// wait group for stopping the go-routines gracefully.
	wg sync.WaitGroup

	cachePolicyConfig

	// Closed once to stop background goroutines.
	done     chan struct{}
	stopOnce sync.Once

	// Files waiting to be deleted. Queuing never blocks, so callers may hold file locks.
	purgeLock    sync.Mutex
	purgePending map[string]struct{}
	purgeSignal  chan struct{}

	// When the previous eviction pass ran: a pass evicts the files that weren't used since. After StartPolicy, only
	// clearCache uses it.
	lastPass time.Time

	// Ticker to check disk usage is within the limits configured or not
	diskUsageTicker *time.Ticker

	// Ticker to check for file eviction based on file-cache timeout
	cacheTimeoutTicker *time.Ticker

	// DU utility was found on the path or not
	duPresent bool
}

const (
	// Check for disk usage in below number of minutes
	DiskUsageCheckInterval = 1
)

// Retry deleting files whose lock was busy. This is a variable so tests can change it.
var purgeRetryInterval = 250 * time.Millisecond

var _ cachePolicy = &lruPolicy{}

func NewLRUPolicy(cfg cachePolicyConfig) cachePolicy {
	return &lruPolicy{cachePolicyConfig: cfg}
}

func (p *lruPolicy) StartPolicy() error {
	log.Trace("lruPolicy::StartPolicy")

	p.done = make(chan struct{})
	p.stopOnce = sync.Once{}
	p.diskUsageTicker = nil
	p.cacheTimeoutTicker = nil

	p.purgePending = make(map[string]struct{})
	p.purgeSignal = make(chan struct{}, 1)
	p.lastPass = time.Now()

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

	p.wg.Add(1)
	go p.clearCache()

	if p.reuse {
		p.wg.Add(1)
		go func(start time.Time) {
			defer p.wg.Done()
			p.cacheEarlierFiles(p.findEarlierFiles(start))
		}(p.lastPass)
	}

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
	p.files.used(name)
}

func (p *lruPolicy) CacheInvalidate(name string) {
	log.Trace("lruPolicy::CacheInvalidate : %s", name)

	// We check if the file is not cached to deal with the case
	// where timeout is 0 and there are multiple handles open to the file.
	// When the first close comes, we will remove the file from the cached files
	// and attempt to delete it. This deletion will fail (and be skipped)
	// since there are other open handles. When the last close comes in, the file
	// won't be cached so we need to try deleting it.
	if p.cacheTimeout == 0 || !p.files.isCached(name) {
		p.CachePurge(name)
	}
}

func (p *lruPolicy) CachePurge(name string) {
	log.Trace("lruPolicy::CachePurge : %s", name)

	p.files.uncache(name)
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
	cached := p.files.isCached(name)
	log.Trace("lruPolicy::IsCached : %s, cached %t", name, cached)
	return cached
}

func (p *lruPolicy) Name() string {
	return "lru"
}

// earlierFile is a file that the cache directory had when the policy started, from an earlier mount. The cache
// directory keeps such files after an unclean exit, or when it was filled before the mount.
type earlierFile struct {
	name    string
	changed time.Time
}

// findEarlierFiles returns the files in the cache directory that last changed before start, most recently changed
// first.
func (p *lruPolicy) findEarlierFiles(start time.Time) []earlierFile {
	var files []earlierFile
	_ = p.local.walk("", func(name string, d fs.DirEntry, err error) error {
		select {
		case <-p.done:
			return fs.SkipAll
		default:
		}
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		stat := info.Sys().(*syscall.Stat_t)
		if changed := time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec)); changed.Before(start) {
			files = append(files, earlierFile{name: name, changed: changed})
		}
		return nil
	})
	slices.SortFunc(files, func(a, b earlierFile) int { return b.changed.Compare(a.changed) })
	return files
}

// cacheEarlierFiles adds files of an earlier mount, most recently changed first, to the cached files, so that passes
// evict them too: the least recently changed first. A file that an operation holds is left to the operation.
func (p *lruPolicy) cacheEarlierFiles(files []earlierFile) {
	cached := 0
	for _, f := range files {
		select {
		case <-p.done:
			return
		default:
		}
		entry, ok := p.files.tryLock(f.name)
		if !ok {
			continue
		}
		if _, err := p.local.lstat(f.name); err == nil && p.files.cacheAt(entry, f.changed) {
			cached++
		}
		p.files.unlock(entry)
	}
	log.Info("lruPolicy::cacheEarlierFiles : cached %d of %d files that the cache directory had", cached, len(files))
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
			p.evictUnused()

		case <-diskUsageMonitor:
			// File cache timeout has not occurred so just monitor the cache usage
			cleanupCount := 0
			pUsage := getUsagePercentage(p.local.dir, p.maxSizeMB, p.statsFn)
			if pUsage > p.highThreshold {
				continueDeletion := true
				for continueDeletion {
					log.Info("lruPolicy::ClearCache : High threshold reached %f > %f", pUsage, p.highThreshold)

					cleanupCount++
					p.evictUnused()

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

// evictUnused evicts the files that weren't used since the previous pass, least recently used first, up to
// max-eviction of them.
func (p *lruPolicy) evictUnused() {
	log.Debug("lruPolicy::evictUnused : Starts")

	cutoff := p.lastPass
	p.lastPass = time.Now()
	p.printNodes()

	names := p.files.takeUnused(cutoff, p.maxEviction)
	if uint32(len(names)) >= p.maxEviction {
		log.Debug("lruPolicy::evictUnused : Max deletion count hit")
	}
	log.Debug("lruPolicy::evictUnused : List generated %d items", len(names))
	p.evict(names)

	log.Debug("lruPolicy::evictUnused : Ends")
}

// evict deletes the local copies of files that a pass took from the cached files. A file that was used again since
// stays cached.
func (p *lruPolicy) evict(names []string) {
	for _, name := range names {
		if p.files.isCached(name) {
			continue
		}
		if !p.deleteItem(name) {
			p.queuePurge(name)
		}
	}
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
	if len(entry.handles) > 0 {
		log.Warn("lruPolicy::DeleteItem : File in use %s", name)
		p.CacheValid(name)
		return true
	}

	// There are no open handles for this file so its safe to remove this
	err := p.files.deleteLocalCopy(entry, p.local)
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

	log.Debug("lruPolicy::printNodes : Starts")

	for count, name := range p.files.cachedNames() {
		log.Debug(" ==> (%d) %s", count, name)
	}

	log.Debug("lruPolicy::printNodes : Ends")
}
