// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

// Common structure for Component
type FileCache struct {
	internal.BaseComponent

	tmpPath  string
	local    *localStore
	files    *fileTable
	policy   cachePolicy
	statsMgr *stats_manager.StatsCollector

	createEmptyFile bool
	allowNonEmpty   bool
	cacheTimeout    float64
	policyTrace     bool
	mountPath       string
	allowOther      bool
	offloadIO       bool
	syncToFlush     bool
	syncToDelete    bool
	maxCacheSizeMB  float64

	defaultPermission os.FileMode

	refreshSec        uint32
	hardLimit         bool
	diskHighWaterMark float64

	lazyWrite    bool
	fileCloseOpt sync.WaitGroup
	bgWG         sync.WaitGroup
}

const (
	compName = "file_cache"
	MB       = 1024 * 1024
)

// Verification to check satisfaction criteria with Component Interface
var _ internal.Component = &FileCache{}

func (fc *FileCache) Name() string {
	return compName
}

func (fc *FileCache) SetName(name string) {
	fc.BaseComponent.SetName(name)
}

func (fc *FileCache) SetNextComponent(nc internal.Component) {
	fc.BaseComponent.SetNextComponent(nc)
}

func (fc *FileCache) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.LevelMid()
}

// Start : Pipeline calls this method to start the component functionality
//
//	this shall not block the call otherwise pipeline will not start
func (fc *FileCache) Start(ctx context.Context) error {
	log.Trace("Starting component : %s", fc.Name())

	if fc.policy == nil {
		return fmt.Errorf("config error in %s error [cache policy missing]", fc.Name())
	}

	if fc.allowNonEmpty {
		fc.logCacheReuse()
	}

	// Create stats collector before starting background policy goroutines so policy reads see it without races.
	fc.statsMgr = stats_manager.NewStatsCollector(fc.Name())

	err := fc.policy.StartPolicy()
	if err != nil {
		fc.statsMgr.Destroy()
		fc.statsMgr = nil
		return fmt.Errorf("config error in %s error [fail to start policy]", fc.Name())
	}

	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (fc *FileCache) Stop() error {
	log.Trace("Stopping component : %s", fc.Name())

	// Wait for all async upload to complete if any
	if fc.lazyWrite {
		log.Info("FileCache::Stop : Waiting for async close to complete")
		fc.fileCloseOpt.Wait()
	}

	fc.bgWG.Wait()

	if fc.policy != nil {
		_ = fc.policy.ShutdownPolicy()
	}
	_ = common.TempCacheCleanup(fc.tmpPath)

	if fc.statsMgr != nil {
		fc.statsMgr.Destroy()
		fc.statsMgr = nil
	}

	return nil
}

func (fc *FileCache) updateStats(op string, key string, val any) {
	if fc.statsMgr != nil {
		fc.statsMgr.UpdateStats(op, key, val)
	}
}

func (fc *FileCache) StatFs() (*syscall.Statfs_t, bool, error) {
	// cache_size = f_blocks * f_frsize/1024
	// cache_size - used = f_frsize * f_bavail/1024
	// cache_size - used = vfs.f_bfree * vfs.f_frsize / 1024
	// if cache size is set to 0 then we have the root mount usage
	maxCacheSize := fc.maxCacheSizeMB * MB
	if maxCacheSize == 0 {
		return nil, false, nil
	}

	usage, _ := common.GetUsage(fc.tmpPath)
	usage = usage * MB

	available := maxCacheSize - usage
	statfs := &syscall.Statfs_t{}
	err := syscall.Statfs("/", statfs)
	if err != nil {
		log.Debug("FileCache::StatFs : statfs err [%s].", err.Error())
		return nil, false, err
	}
	statfs.Blocks = uint64(maxCacheSize) / uint64(statfs.Frsize)
	statfs.Bavail = uint64(math.Max(0, available)) / uint64(statfs.Frsize)
	statfs.Bfree = statfs.Bavail

	return statfs, true, nil
}

// exceedsHardLimit reports whether hard-limit keeps the cache from growing by size bytes, for the named file: when
// the cache's usage would pass the high threshold of max-size-mb. It reports false when the usage can't be measured.
func (fc *FileCache) exceedsHardLimit(method, name string, size int64) bool {
	if fc.diskHighWaterMark == 0 || size <= 0 {
		return false
	}
	usage, err := common.GetUsage(fc.tmpPath)
	if err != nil {
		log.Err("FileCache::%s : error getting current usage of cache [%s]", method, err.Error())
		return false
	}
	usage = usage * MB // GetUsage reports MB, and diskHighWaterMark is in bytes
	if usage+float64(size) > fc.diskHighWaterMark {
		log.Err("FileCache::%s : cache size limit reached [%.0f bytes used], %s needs %d more bytes", method, usage, name, size)
		return true
	}
	return false
}

func (fc *FileCache) logCacheReuse() {
	empty, err := isLocalDirEmpty(fc.tmpPath)
	if err != nil {
		log.Crit("FileCache::Start : unable to inspect cache directory [%s]: %v", fc.tmpPath, err)
		return
	}
	if empty {
		log.Crit("FileCache::Start : cache directory is empty [%s]", fc.tmpPath)
		return
	}
	log.Crit("FileCache::Start : reusing non-empty cache directory [%s]", fc.tmpPath)
}

// validateObjectName requires canonical names so file locks and cache policy keys agree.
func (fc *FileCache) validateObjectName(name string) error {
	if name == "." || !common.IsValidObjectName(name) || (name != "" && filepath.Clean(name) != name) {
		return syscall.EINVAL
	}
	return nil
}

// Directory listings may include the trailing slash that libfuse adds to non-root names.
func (fc *FileCache) validateDirListName(name string) error {
	if !common.IsValidObjectName(name) {
		return syscall.EINVAL
	}
	return fc.validateObjectName(strings.TrimSuffix(name, "/"))
}

func (fc *FileCache) FileUsed(name string) error {
	if err := fc.validateObjectName(name); err != nil {
		log.Err("FileCache::FileUsed : invalid path %s", name)
		return err
	}
	// Mark the file as recently used in the cache policy
	fc.policy.CacheValid(name)
	return nil
}

// ------------------------- Factory -------------------------------------------

// Pipeline will call this method to create your object, initialize your variables here
// << DO NOT DELETE ANY AUTO GENERATED CODE HERE >>
func NewFileCacheComponent() internal.Component {
	comp := &FileCache{
		files: newFileTable(),
	}
	comp.SetName(compName)
	config.AddConfigChangeEventListener(comp)
	return comp
}
