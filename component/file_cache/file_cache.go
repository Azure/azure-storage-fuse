// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"context"
	"errors"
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

	options fileCacheConfigSnapshot // mount-time settings for comparison on reload

	lazyWrite bool
	workMu    sync.Mutex
	stopping  bool
	work      sync.WaitGroup
	stopOnce  sync.Once
	stopErr   error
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
		return errors.Join(fmt.Errorf("start %s cache policy: %w", fc.Name(), err), fc.local.root.Close())
	}

	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (fc *FileCache) Stop() error {
	fc.stopOnce.Do(func() { fc.stopErr = fc.stop() })
	return fc.stopErr
}

func (fc *FileCache) stop() error {
	log.Trace("Stopping component : %s", fc.Name())

	fc.workMu.Lock()
	fc.stopping = true
	fc.workMu.Unlock()
	// Drain admitted uploads and directory invalidations before stopping eviction.
	fc.work.Wait()

	var err error
	if fc.policy != nil {
		err = fc.policy.ShutdownPolicy()
	}
	if fc.local != nil {
		err = errors.Join(err, common.CleanCacheRoot(fc.local.root), fc.local.root.Close())
	}

	if fc.statsMgr != nil {
		fc.statsMgr.Destroy()
		fc.statsMgr = nil
	}

	return err
}

func (fc *FileCache) admitWork() bool {
	fc.workMu.Lock()
	defer fc.workMu.Unlock()
	if fc.stopping {
		return false
	}
	fc.work.Add(1)
	return true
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

	usage, _ := common.CacheRootUsage(fc.local.root)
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

func (fc *FileCache) logCacheReuse() {
	empty, err := common.CacheDirEmpty(fc.local.root)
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
