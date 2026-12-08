// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"

	"github.com/spf13/cobra"
)

// Common structure for Component
type FileCache struct {
	internal.BaseComponent

	tmpPath        string
	cacheDir       *lockedCacheDirectory
	startupOptions FileCacheOptions
	fileLocks      *common.LockMap
	policy         cachePolicy

	createEmptyFile bool
	allowNonEmpty   bool
	cacheTimeout    float64
	policyTrace     bool
	missedChmodList sync.Map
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
}

type lockedCacheDirectory struct {
	*os.File
	root *os.Root
}

func (dir *lockedCacheDirectory) Close() error {
	return errors.Join(dir.root.Close(), dir.File.Close())
}

// Structure defining your config parameters
type FileCacheOptions struct {
	// e.g. var1 uint32 `config:"var1"`
	TmpPath string `config:"path" yaml:"path,omitempty"`
	Policy  string `config:"policy" yaml:"policy,omitempty"`

	Timeout     uint32 `config:"timeout-sec" yaml:"timeout-sec,omitempty"`
	MaxEviction uint32 `config:"max-eviction" yaml:"max-eviction,omitempty"`

	MaxSizeMB     float64 `config:"max-size-mb" yaml:"max-size-mb,omitempty"`
	HighThreshold uint32  `config:"high-threshold" yaml:"high-threshold,omitempty"`
	LowThreshold  uint32  `config:"low-threshold" yaml:"low-threshold,omitempty"`

	CreateEmptyFile bool `config:"create-empty-file" yaml:"create-empty-file,omitempty"`
	AllowNonEmpty   bool `config:"allow-non-empty-temp" yaml:"allow-non-empty-temp,omitempty"`
	CleanupOnStart  bool `config:"cleanup-on-start" yaml:"cleanup-on-start,omitempty"`

	EnablePolicyTrace bool `config:"policy-trace" yaml:"policy-trace,omitempty"`
	OffloadIO         bool `config:"offload-io" yaml:"offload-io,omitempty"`

	// v1 support
	V1Timeout     uint32 `config:"file-cache-timeout-in-seconds" yaml:"-"`
	EmptyDirCheck bool   `config:"empty-dir-check" yaml:"-"`
	SyncToFlush   bool   `config:"sync-to-flush" yaml:"sync-to-flush,omitempty"`
	SyncNoOp      bool   `config:"ignore-sync" yaml:"ignore-sync,omitempty"`

	RefreshSec uint32 `config:"refresh-sec" yaml:"refresh-sec,omitempty"`
	HardLimit  bool   `config:"hard-limit" yaml:"hard-limit,omitempty"`
}

const (
	compName                = "file_cache"
	defaultMaxEviction      = 5000
	defaultMaxThreshold     = 80
	defaultMinThreshold     = 60
	defaultFileCacheTimeout = 120
	defaultCacheUpdateCount = 100
	MB                      = 1024 * 1024
)

// Verification to check satisfaction criteria with Component Interface
var _ internal.Component = &FileCache{}

var fileCacheStatsCollector *stats_manager.StatsCollector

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

	dir, err := fc.lockCacheDirectory()
	if err != nil {
		return err
	}
	if err := fc.prepareCache(dir); err != nil {
		return errors.Join(err, dir.Close())
	}
	if err := fc.policy.StartPolicy(); err != nil {
		return errors.Join(fmt.Errorf("start file cache policy: %w", err), dir.Close())
	}
	fc.cacheDir = dir

	// create stats collector for file cache
	fileCacheStatsCollector = stats_manager.NewStatsCollector(fc.Name())

	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (fc *FileCache) Stop() error {
	log.Trace("Stopping component : %s", fc.Name())
	if fc.cacheDir == nil {
		return nil
	}

	// Wait for all async upload to complete if any
	if fc.lazyWrite {
		log.Info("FileCache::Stop : Waiting for async close to complete")
		fc.fileCloseOpt.Wait()
	}

	policyErr := fc.policy.ShutdownPolicy()
	cleanupErr := fc.clearCacheDirectory(fc.cacheDir)

	fileCacheStatsCollector.Destroy()

	closeErr := fc.cacheDir.Close()
	fc.cacheDir = nil
	return errors.Join(policyErr, cleanupErr, closeErr)
}

// GenConfig : Generate default config for the component
func (fc *FileCache) GenConfig() string {
	log.Info("FileCache::Configure : config generation started")

	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%s:", fc.Name())

	tmpPath := ""
	_ = config.UnmarshalKey("tmp-path", &tmpPath)

	directIO := false
	_ = config.UnmarshalKey("direct-io", &directIO)

	timeout := defaultFileCacheTimeout
	if directIO {
		timeout = 0
	}

	fmt.Fprintf(&sb, "\n  path: %v", common.ExpandPath(tmpPath))
	fmt.Fprintf(&sb, "\n  timeout-sec: %v", timeout)

	return sb.String()
}

// Configure : Pipeline will call this method after constructor so that you can read config and initialize yourself
//
//	Return failure if any config is not valid to exit the process
func (fc *FileCache) Configure(_ bool) error {
	log.Trace("FileCache::Configure : %s", fc.Name())

	conf := FileCacheOptions{}
	err := config.UnmarshalKey(compName, &conf)
	if err != nil {
		log.Err("FileCache: config error [invalid config attributes]")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), err.Error())
	}

	fc.createEmptyFile = conf.CreateEmptyFile
	if config.IsSet(compName + ".file-cache-timeout-in-seconds") {
		fc.cacheTimeout = float64(conf.V1Timeout)
	} else if config.IsSet(compName + ".timeout-sec") {
		fc.cacheTimeout = float64(conf.Timeout)
	} else {
		fc.cacheTimeout = float64(defaultFileCacheTimeout)
	}

	directIO := false
	_ = config.UnmarshalKey("direct-io", &directIO)

	if directIO {
		fc.cacheTimeout = 0
		log.Crit("FileCache::Configure : Direct IO mode enabled, cache timeout is set to 0")
	}

	if config.IsSet(compName + ".empty-dir-check") {
		fc.allowNonEmpty = !conf.EmptyDirCheck
	} else {
		fc.allowNonEmpty = conf.AllowNonEmpty
	}
	fc.policyTrace = conf.EnablePolicyTrace
	fc.offloadIO = conf.OffloadIO
	fc.syncToFlush = conf.SyncToFlush
	fc.syncToDelete = !conf.SyncNoOp
	fc.refreshSec = conf.RefreshSec
	fc.hardLimit = conf.HardLimit

	err = config.UnmarshalKey("lazy-write", &fc.lazyWrite)
	if err != nil {
		log.Err("FileCache: config error [unable to obtain lazy-write]")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), err.Error())
	}

	var cleanupOnStart bool
	if err := config.UnmarshalKey("cleanup-on-start", &cleanupOnStart); err != nil {
		return fmt.Errorf("read cleanup-on-start: %w", err)
	}
	conf.CleanupOnStart = conf.CleanupOnStart || cleanupOnStart
	fc.tmpPath = common.ExpandPath(conf.TmpPath)
	if fc.tmpPath == "" {
		log.Err("FileCache: config error [tmp-path not set]")
		return fmt.Errorf("config error in %s error [tmp-path not set]", fc.Name())
	}

	err = config.UnmarshalKey("mount-path", &fc.mountPath)
	if err != nil {
		log.Err("FileCache: config error [unable to obtain Mount Path]")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), err.Error())
	}
	if fc.mountPath == fc.tmpPath {
		log.Err("FileCache: config error [tmp-path is same as mount path]")
		return fmt.Errorf("config error in %s error [tmp-path is same as mount path]", fc.Name())
	}

	fc.startupOptions = conf
	if err := config.UnmarshalKey("allow-other", &fc.allowOther); err != nil {
		return fmt.Errorf("read allow-other: %w", err)
	}
	fc.defaultPermission = common.DefaultFilePermissionBits
	if fc.allowOther {
		fc.defaultPermission = common.DefaultAllowOtherPermissionBits
	}
	// Configure runs before daemonization sets its own umask.
	if err := os.MkdirAll(fc.tmpPath, 0755); err != nil {
		return fmt.Errorf("create file cache directory %q: %w", fc.tmpPath, err)
	}
	// Match the path used for the daemon's PID and trace files.
	workDir, err := filepath.Abs(os.ExpandEnv(common.DefaultWorkDir))
	if err != nil {
		return fmt.Errorf("resolve BlobFuse2 working directory: %w", err)
	}
	cacheInfo, err := os.Stat(fc.tmpPath)
	if err != nil {
		return fmt.Errorf("check file cache directory %q: %w", fc.tmpPath, err)
	}
	if conf.CleanupOnStart && conf.TmpPath != fc.tmpPath {
		// The old startup cleanup used the literal config path. Do not extend
		// deletion to a different directory just because the cache path expands.
		literalInfo, err := os.Stat(conf.TmpPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check literal file cache directory %q: %w", conf.TmpPath, err)
		}
		if err != nil || !os.SameFile(literalInfo, cacheInfo) {
			return fmt.Errorf("startup cleanup requires an explicit file cache path: %q resolves to %q", conf.TmpPath, fc.tmpPath)
		}
	}
	ancestor, err := findCacheAncestor(cacheInfo, workDir)
	if err != nil {
		// The CLI creates its working directory before constructing the pipeline.
		// Other pipeline users may not have a working directory.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("check BlobFuse2 working directory %q: %w", workDir, err)
	}
	if ancestor != "" {
		return fmt.Errorf("BlobFuse2 working directory %q must be outside file cache %q", workDir, fc.tmpPath)
	}
	return nil
}

func (fc *FileCache) lockCacheDirectory() (*lockedCacheDirectory, error) {
	root, err := os.OpenRoot(fc.tmpPath)
	if err != nil {
		return nil, fmt.Errorf("open file cache directory %q: %w", fc.tmpPath, err)
	}
	file, err := root.Open(".")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open file cache directory %q: %w", fc.tmpPath, err), root.Close())
	}
	dir := &lockedCacheDirectory{File: file, root: root}
	// Lock the directory inode, and use the same root for cleanup even if a
	// symlink in the configured path is later changed.
	fd := int(dir.Fd())
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errors.Join(fmt.Errorf("file cache directory %q is already in use: %w", fc.tmpPath, err), dir.Close())
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock file cache directory %q: %w", fc.tmpPath, err), dir.Close())
	}
	return dir, nil
}

func (fc *FileCache) validateMountOutsideCache(dir *lockedCacheDirectory) error {
	cacheInfo, err := dir.Stat()
	if err != nil {
		return fmt.Errorf("check file cache directory %q: %w", fc.tmpPath, err)
	}
	ancestor, err := findCacheAncestor(cacheInfo, fc.mountPath)
	if err != nil {
		return fmt.Errorf("check mount directory %q: %w", fc.mountPath, err)
	}
	if ancestor == fc.mountPath {
		return fmt.Errorf("config error in %s [tmp-path is same as mount path]", fc.Name())
	}
	if ancestor != "" {
		return fmt.Errorf("file cache %q contains the mount directory %q or a directory used to reach it", fc.tmpPath, fc.mountPath)
	}
	return nil
}

func findCacheAncestor(cacheInfo fs.FileInfo, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if os.SameFile(cacheInfo, info) {
		return path, nil
	}
	pending, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	const root = string(filepath.Separator)
	rootInfo, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if os.SameFile(cacheInfo, rootInfo) {
		return root, nil
	}

	// Walk each link target instead of retaining only the final resolved path.
	// Cleanup can delete links in the middle of an otherwise external path.
	dir := root
	links := 0
	for pending != "" {
		var name string
		name, pending, _ = strings.Cut(pending, root)
		switch name {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, name)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if os.SameFile(cacheInfo, info) {
			return next, nil
		}
		if info.Mode()&os.ModeSymlink == 0 {
			dir = next
			continue
		}
		links++
		if links > 40 {
			return "", &os.PathError{Op: "resolve", Path: path, Err: syscall.ELOOP}
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			dir = root
		}
		// Don't clean the target: a ".." after a symlink applies to its resolved location.
		pending = target + root + pending
	}
	return "", nil
}

func (fc *FileCache) prepareCache(dir *lockedCacheDirectory) error {
	if fc.mountPath != "" {
		err := fc.validateMountOutsideCache(dir)
		if err != nil {
			return err
		}
	}

	conf := fc.startupOptions
	explicitSize := config.IsSet(compName+".max-size-mb") && conf.MaxSizeMB != 0
	if conf.CleanupOnStart && !explicitSize {
		// Automatic sizing uses the free space after cleanup.
		if err := fc.clearCacheDirectory(dir); err != nil {
			return err
		}
	} else if !conf.CleanupOnStart && !fc.allowNonEmpty {
		_, err := dir.Readdirnames(1)
		if err == nil {
			return fmt.Errorf("config error in %s [temp directory not empty: %s]", fc.Name(), fc.tmpPath)
		}
		if !errors.Is(err, io.EOF) {
			return fmt.Errorf("read file cache directory %q: %w", fc.tmpPath, err)
		}
	}

	if explicitSize {
		fc.maxCacheSizeMB = conf.MaxSizeMB
	} else {
		var stat syscall.Statfs_t
		if err := syscall.Fstatfs(int(dir.Fd()), &stat); err != nil {
			log.Err("FileCache::prepareCache : failed to read filesystem capacity for %q; using the default cache size [%s]", fc.tmpPath, err.Error())
			fc.maxCacheSizeMB = 4192
		} else {
			fc.maxCacheSizeMB = (0.8 * float64(stat.Bavail) * float64(stat.Bsize)) / MB
		}
	}

	if fc.maxCacheSizeMB <= 0 {
		log.Err("FileCache: config error [max-size-mb must be greater than 0]")
		return fmt.Errorf("config error in %s error [max-size-mb: %f must be greater than 0]", fc.Name(), fc.maxCacheSizeMB)
	}
	if conf.CleanupOnStart && explicitSize {
		if err := fc.clearCacheDirectory(dir); err != nil {
			return err
		}
	}

	cacheConfig := fc.GetPolicyConfig(conf)
	fc.policy = NewLRUPolicy(cacheConfig)

	if config.IsSet(compName + ".background-download") {
		log.Warn("unsupported v1 CLI parameter: background-download is not supported in blobfuse2. Consider using the streaming component.")
	}
	if config.IsSet(compName + ".cache-poll-timeout-msec") {
		log.Warn("unsupported v1 CLI parameter: cache-poll-timeout-msec is not supported in blobfuse2. Polling occurs every timeout interval.")
	}
	if config.IsSet(compName + ".upload-modified-only") {
		log.Warn("unsupported v1 CLI parameter: upload-modified-only is always true in blobfuse2.")
	}
	if config.IsSet(compName + ".sync-to-flush") {
		log.Warn("Sync will upload current contents of file.")
	}

	fc.diskHighWaterMark = 0
	if fc.hardLimit && fc.maxCacheSizeMB != 0 {
		fc.diskHighWaterMark = (((fc.maxCacheSizeMB * MB) * float64(cacheConfig.highThreshold)) / 100)
	}

	log.Crit("FileCache::Start : create-empty %t, cache-timeout %d, tmp-path %s, max-size-mb %d, high-mark %d, "+
		"low-mark %d, refresh-sec %v, max-eviction %v, hard-limit %v, policy %s, allow-non-empty-temp %t, "+
		"cleanup-on-start %t, policy-trace %t, offload-io %t, sync-to-flush %t, ignore-sync %t, defaultPermission %v, "+
		"diskHighWaterMark %v, maxCacheSize %v, lazy-write %v, mountPath %v",
		fc.createEmptyFile, int(fc.cacheTimeout), fc.tmpPath, int(fc.maxCacheSizeMB), int(cacheConfig.highThreshold),
		int(cacheConfig.lowThreshold), fc.refreshSec, cacheConfig.maxEviction, fc.hardLimit, conf.Policy, fc.allowNonEmpty,
		conf.CleanupOnStart, fc.policyTrace, fc.offloadIO, fc.syncToFlush, fc.syncToDelete, fc.defaultPermission,
		fc.diskHighWaterMark, fc.maxCacheSizeMB, fc.lazyWrite, fc.mountPath)

	return nil
}

func (fc *FileCache) clearCacheDirectory(dir *lockedCacheDirectory) error {
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind file cache directory %q for cleanup: %w", fc.tmpPath, err)
	}
	names, err := dir.Readdirnames(-1)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // The directory itself was already removed.
	}
	if err != nil {
		return fmt.Errorf("read file cache directory %q for cleanup: %w", fc.tmpPath, err)
	}
	var errs []error
	for _, name := range names {
		if err := dir.root.RemoveAll(name); err != nil {
			errs = append(errs, fmt.Errorf("clean file cache directory %q, entry %q: %w", fc.tmpPath, name, err))
		}
	}
	return errors.Join(errs...)
}

// OnConfigChange : If component has registered, on config file change this method is called
func (fc *FileCache) OnConfigChange() {
	log.Trace("FileCache::OnConfigChange : %s", fc.Name())

	conf := FileCacheOptions{}
	err := config.UnmarshalKey(compName, &conf)
	if err != nil {
		log.Err("FileCache: config error [invalid config attributes]")
	}

	fc.createEmptyFile = conf.CreateEmptyFile
	fc.cacheTimeout = float64(conf.Timeout)
	fc.policyTrace = conf.EnablePolicyTrace
	fc.offloadIO = conf.OffloadIO
	if conf.MaxSizeMB > 0 {
		fc.maxCacheSizeMB = conf.MaxSizeMB
	}
	fc.syncToFlush = conf.SyncToFlush
	fc.syncToDelete = !conf.SyncNoOp
	if fc.policy != nil {
		_ = fc.policy.UpdateConfig(fc.GetPolicyConfig(conf))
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

func (fc *FileCache) GetPolicyConfig(conf FileCacheOptions) cachePolicyConfig {
	// A user provided value of 0 doesn't make sense for MaxEviction, HighThreshold or LowThreshold.
	if conf.MaxEviction == 0 {
		conf.MaxEviction = defaultMaxEviction
	}
	if conf.HighThreshold == 0 {
		conf.HighThreshold = defaultMaxThreshold
	}
	if conf.LowThreshold == 0 {
		conf.LowThreshold = defaultMinThreshold
	}

	cacheConfig := cachePolicyConfig{
		tmpPath:       fc.tmpPath,
		maxEviction:   conf.MaxEviction,
		highThreshold: float64(conf.HighThreshold),
		lowThreshold:  float64(conf.LowThreshold),
		cacheTimeout:  uint32(fc.cacheTimeout),
		maxSizeMB:     fc.maxCacheSizeMB,
		fileLocks:     fc.fileLocks,
		policyTrace:   conf.EnablePolicyTrace,
	}

	return cacheConfig
}

// validateObjectName rejects names that would resolve outside the cache directory.
func (fc *FileCache) validateObjectName(name string) error {
	if !common.IsValidObjectName(name) {
		return syscall.EINVAL
	}
	return nil
}

// invalidateDirectory: Recursively invalidates a directory in the file cache.
func (fc *FileCache) invalidateDirectory(name string) {
	log.Trace("FileCache::invalidateDirectory : %s", name)

	localPath := filepath.Join(fc.tmpPath, name)
	_, err := os.Stat(localPath)
	if os.IsNotExist(err) {
		log.Info("FileCache::invalidateDirectory : %s does not exist in local cache.", name)
		return
	} else if err != nil {
		log.Debug("FileCache::invalidateDirectory : %s stat err [%s].", name, err.Error())
		return
	}
	// TODO : wouldn't this cause a race condition? a thread might get the lock before we purge - and the file would be non-existent
	err = filepath.WalkDir(localPath, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d != nil {
			log.Debug("FileCache::invalidateDirectory : %s (%v) getting removed from cache", path, d.IsDir())
			if !d.IsDir() {
				fc.policy.CachePurge(path)
			} else {
				_ = deleteFile(path)
			}
		}
		return nil
	})

	if err != nil {
		log.Debug("FileCache::invalidateDirectory : Failed to iterate directory %s [%s].", localPath, err.Error())
		return
	}

	_ = deleteFile(localPath)
}

// Note: The primary purpose of the file cache is to keep track of files that are opened by the user.
// So we do not need to support some APIs like Create Directory since the file cache will manage
// creating local directories as needed.

// DeleteDir: Recursively invalidate the directory and its children
func (fc *FileCache) DeleteDir(options internal.DeleteDirOptions) error {
	log.Trace("FileCache::DeleteDir : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::DeleteDir : invalid path %s", options.Name)
		return err
	}

	err := fc.NextComponent().DeleteDir(options)
	if err != nil {
		log.Err("FileCache::DeleteDir : %s failed", options.Name)
		// There is a chance that meta file for directory was not created in which case
		// rest api delete will fail while we still need to cleanup the local cache for the same
	}

	go fc.invalidateDirectory(options.Name)
	return err
}

// Creates a new object attribute
func newObjAttr(path string, info fs.FileInfo) *internal.ObjAttr {
	stat := info.Sys().(*syscall.Stat_t)
	attrs := &internal.ObjAttr{
		Path:  path,
		Name:  info.Name(),
		Size:  info.Size(),
		Mode:  info.Mode(),
		Mtime: time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec)),
		Atime: time.Unix(int64(stat.Atim.Sec), int64(stat.Atim.Nsec)),
		Ctime: time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec)),
	}

	if info.Mode()&os.ModeSymlink != 0 {
		attrs.Flags.Set(internal.PropFlagSymlink)
	} else if info.IsDir() {
		attrs.Flags.Set(internal.PropFlagIsDir)
	}

	return attrs
}

// ReadDir: Consolidate entries in storage and local cache to return the children under this path.
func (fc *FileCache) ReadDir(options internal.ReadDirOptions) ([]*internal.ObjAttr, error) {
	log.Trace("FileCache::ReadDir : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::ReadDir : invalid path %s", options.Name)
		return nil, err
	}

	// For read directory, there are three different child path situations we have to potentially handle.
	// 1. Path in storage but not in local cache
	// 2. Path not in storage but in local cache (this could happen if we recently created the file [and are currently writing to it]) (also supports immutable containers)
	// 3. Path in storage and in local cache (this could result in dirty properties on the service if we recently wrote to the file)

	// To cover case 1, grab all entries from storage
	attrs, err := fc.NextComponent().ReadDir(options)
	if err != nil {
		log.Err("FileCache::ReadDir : error fetching storage attributes [%s]", err.Error())
		// TODO : Should we return here if the directory failed to be read from storage?
	}

	// Create a mapping from path to index in the storage attributes array, so we can handle case 3 (conflicting attributes)
	var pathToIndex = make(map[string]int)
	for i, attr := range attrs {
		pathToIndex[attr.Path] = i
	}

	// To cover cases 2 and 3, grab entries from the local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	dirents, err := os.ReadDir(localPath)

	// If the local ReadDir fails it means the directory falls under case 1.
	// The directory will not exist locally even if it exists in the container
	// if the directory was freshly created or no files have been updated in the directory recently.
	if err == nil {
		// Enumerate over the results from the local cache and update/add to attrs to return if necessary (to support case 2 and 3)
		for _, entry := range dirents {
			entryPath := filepath.Join(options.Name, entry.Name())
			entryCachePath := filepath.Join(fc.tmpPath, entryPath)

			info, err := os.Stat(entryCachePath) // Grab local cache attributes
			// All directory operations are guaranteed to be synced with storage so they cannot be in a case 2 or 3 state.
			if err == nil && !info.IsDir() {
				idx, ok := pathToIndex[filepath.Join(options.Name, entry.Name())] // Grab the index of the corresponding storage attributes

				if ok { // Case 3 (file in storage and in local cache) so update the relevant attributes
					// Return from local cache only if file is not under download or deletion
					// If file is under download then taking size or mod time from it will be incorrect.
					if !fc.fileLocks.Locked(entryPath) {
						log.Debug("FileCache::ReadDir : updating %s from local cache", entryPath)
						attrs[idx].Size = info.Size()
						attrs[idx].Mtime = info.ModTime()
					}
				} else if !fc.createEmptyFile { // Case 2 (file only in local cache) so create a new attributes and add them to the storage attributes
					log.Debug("FileCache::ReadDir : serving %s from local cache", entryPath)
					attr := newObjAttr(entryPath, info)
					attrs = append(attrs, attr)
					pathToIndex[attr.Path] = len(attrs) - 1 // append adds to the end of an array
				}
			}
		}
	} else {
		log.Debug("FileCache::ReadDir : error fetching local attributes [%s]", err.Error())
	}

	return attrs, nil
}

// StreamDir : Add local files to the list retrieved from storage container
func (fc *FileCache) StreamDir(options internal.StreamDirOptions) ([]*internal.ObjAttr, string, error) {
	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::StreamDir : invalid path %s", options.Name)
		return nil, "", err
	}

	attrs, token, err := fc.NextComponent().StreamDir(options)

	if token == "" {
		// This is the last set of objects retrieved from container so we need to add local files here
		localPath := filepath.Join(fc.tmpPath, options.Name)
		dirents, err := os.ReadDir(localPath)

		if err == nil {
			// Enumerate over the results from the local cache and add to attrs
			for _, entry := range dirents {
				entryPath := filepath.Join(options.Name, entry.Name())
				entryCachePath := filepath.Join(fc.tmpPath, entryPath)

				info, err := os.Stat(entryCachePath) // Grab local cache attributes
				// If local file is not locked then only use its attributes otherwise rely on container attributes
				if err == nil && !info.IsDir() &&
					!fc.fileLocks.Locked(entryPath) {

					// This is an overhead for streamdir for now
					// As list is paginated we have no way to know whether this particular item exists both in local cache
					// and container or not. So we rely on getAttr to tell if entry was cached then it exists in storage too
					// If entry does not exists on storage then only return a local item here.
					_, err := fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: entryPath})
					if err != nil && (err == syscall.ENOENT || os.IsNotExist(err)) {
						log.Debug("FileCache::StreamDir : serving %s from local cache", entryPath)
						attr := newObjAttr(entryPath, info)
						attrs = append(attrs, attr)
					}
				}
			}
		}
	}

	return attrs, token, err
}

// IsDirEmpty: Whether or not the directory is empty
func (fc *FileCache) IsDirEmpty(options internal.IsDirEmptyOptions) bool {
	log.Trace("FileCache::IsDirEmpty : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		// Fail safe: "not empty" stops callers from deleting. libfuse rejects such names first.
		log.Err("FileCache::IsDirEmpty : invalid path %s", options.Name)
		return false
	}

	// Check if directory is empty at remote or not, if container is not empty then return false
	emptyAtRemote := fc.NextComponent().IsDirEmpty(options)
	if !emptyAtRemote {
		log.Debug("FileCache::IsDirEmpty : %s is not empty at remote", options.Name)
		return emptyAtRemote
	}

	// Remote is empty so we need to check for the local directory
	// While checking local directory we need to ensure that we delete all empty directories and then
	// return the result.
	cleanup, err := fc.deleteEmptyDirs(internal.DeleteDirOptions(options))
	if err != nil {
		log.Debug("FileCache::IsDirEmpty : %s failed to delete empty directories [%s]", options.Name, err.Error())
		return false
	}

	return cleanup
}

// DeleteEmptyDirs: delete empty directories in local cache, return error if directory is not empty
func (fc *FileCache) deleteEmptyDirs(options internal.DeleteDirOptions) (bool, error) {
	localPath := filepath.Join(fc.tmpPath, options.Name)

	log.Trace("FileCache::DeleteEmptyDirs : %s", localPath)

	entries, err := os.ReadDir(localPath)
	if err != nil {
		if err == syscall.ENOENT || os.IsNotExist(err) {
			return true, nil
		}

		log.Debug("FileCache::DeleteEmptyDirs : Unable to read directory %s [%s]", localPath, err.Error())
		return false, err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			val, err := fc.deleteEmptyDirs(internal.DeleteDirOptions{
				Name: filepath.Join(options.Name, entry.Name()),
			})
			if err != nil {
				log.Err("FileCache::deleteEmptyDirs : Unable to delete directory %s [%s]", localPath, err.Error())
				return val, err
			}
		} else {
			log.Err("FileCache::deleteEmptyDirs : Directory %s is not empty, contains file %s", localPath, entry.Name())
			return false, fmt.Errorf("unable to delete directory %s, contains file %s", localPath, entry.Name())
		}
	}

	if !strings.EqualFold(fc.tmpPath, localPath) {
		err = os.Remove(localPath)
		if err != nil {
			return false, err
		}
	}

	return true, nil
}

// RenameDir: Recursively invalidate the source directory and its children
func (fc *FileCache) RenameDir(options internal.RenameDirOptions) error {
	log.Trace("FileCache::RenameDir : src=%s, dst=%s", options.Src, options.Dst)

	if err := fc.validateObjectName(options.Src); err != nil {
		log.Err("FileCache::RenameDir : invalid src path %s", options.Src)
		return err
	}
	if err := fc.validateObjectName(options.Dst); err != nil {
		log.Err("FileCache::RenameDir : invalid dst path %s", options.Dst)
		return err
	}

	err := fc.NextComponent().RenameDir(options)
	if err != nil {
		log.Err("FileCache::RenameDir : error %s [%s]", options.Src, err.Error())
		return err
	}

	go fc.invalidateDirectory(options.Src)
	// TLDR: Dst is guaranteed to be non-existent or empty.
	// Note: We do not need to invalidate Dst due to the logic in our FUSE connector, see comments there.
	return nil
}

// CreateFile: Create the file in local cache.
func (fc *FileCache) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::CreateFile")()
	log.Trace("FileCache::CreateFile : name=%s, mode=%d", options.Name, options.Mode)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::CreateFile : invalid path %s", options.Name)
		return nil, err
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	// createEmptyFile was added to optionally support immutable containers. If customers do not care about immutability they can set this to true.
	if fc.createEmptyFile {
		// We tried moving CreateFile to a separate thread for better perf.
		// However, before it is created in storage, if GetAttr is called, the call will fail since the file
		// does not exist in storage yet, failing the whole CreateFile sequence in FUSE.
		_, err := fc.NextComponent().CreateFile(options)
		if err != nil {
			log.Err("FileCache::CreateFile : Failed to create file %s", options.Name)
			return nil, err
		}
	}

	// Create the file in local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	fc.policy.CacheValid(localPath)

	err := os.MkdirAll(filepath.Dir(localPath), fc.defaultPermission)
	if err != nil {
		log.Err("FileCache::CreateFile : unable to create local directory %s [%s]", options.Name, err.Error())
		return nil, err
	}

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err := os.OpenFile(localPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, options.Mode)
	if err != nil {
		log.Err("FileCache::CreateFile : error opening local file %s [%s]", options.Name, err.Error())
		return nil, err
	}
	// The user might change permissions WHILE creating the file therefore we need to account for that
	if options.Mode != common.DefaultFilePermissionBits {
		fc.missedChmodList.LoadOrStore(options.Name, true)
	}

	// Increment the handle count in this lock item as there is one handle open for this now
	flock.Inc()

	handle := handlemap.NewHandle(options.Name)
	handle.UnixFD = uint64(f.Fd())

	if !fc.offloadIO {
		handle.Flags.Set(handlemap.HandleFlagCached)
	}
	log.Info("FileCache::CreateFile : file=%s, fd=%d", options.Name, f.Fd())

	handle.SetFileObject(f)

	// If an empty file is created in storage then there is no need to upload if FlushFile is called immediately after CreateFile.
	if !fc.createEmptyFile {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}

	return handle, nil
}

// Validate that storage 404 errors truly correspond to Does Not Exist.
// path: the storage path
// err: the storage error
// method: the caller method name
// recoverable: whether or not case 2 is recoverable on flush/close of the file
func (fc *FileCache) validateStorageError(path string, err error, method string, recoverable bool) error {
	// For methods that take in file name, the goal is to update the path in storage and the local cache.
	// See comments in GetAttr for the different situations we can run into. This specifically handles case 2.
	if err != nil {
		if err == syscall.ENOENT || os.IsNotExist(err) {
			log.Debug("FileCache::%s : %s does not exist in storage", method, path)
			if !fc.createEmptyFile {
				// Check if the file exists in the local cache
				// (policy might not think the file exists if the file is merely marked for evication and not actually evicted yet)
				localPath := filepath.Join(fc.tmpPath, path)
				_, err := os.Stat(localPath)
				if os.IsNotExist(err) { // If the file is not in the local cache, then the file does not exist.
					log.Err("FileCache::%s : %s does not exist in local cache", method, path)
					return syscall.ENOENT
				} else {
					if !recoverable {
						log.Err("FileCache::%s : %s has not been closed/flushed yet, unable to recover this operation on close", method, path)
						return syscall.EIO
					} else {
						log.Info("FileCache::%s : %s has not been closed/flushed yet, we can recover this operation on close", method, path)
						return nil
					}
				}
			}
		} else {
			return err
		}
	}
	return nil
}

// DeleteFile: Invalidate the file in local cache.
func (fc *FileCache) DeleteFile(options internal.DeleteFileOptions) error {
	log.Trace("FileCache::DeleteFile : name=%s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::DeleteFile : invalid path %s", options.Name)
		return err
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	err := fc.NextComponent().DeleteFile(options)
	err = fc.validateStorageError(options.Name, err, "DeleteFile", false)
	if err != nil {
		log.Err("FileCache::DeleteFile : error  %s [%s]", options.Name, err.Error())
		return err
	}

	localPath := filepath.Join(fc.tmpPath, options.Name)
	err = deleteFile(localPath)
	if err != nil && !os.IsNotExist(err) {
		log.Err("FileCache::DeleteFile : failed to delete local file %s [%s]", localPath, err.Error())
	}

	fc.policy.CachePurge(localPath)

	return nil
}

// isDownloadRequired: Whether or not the file needs to be downloaded to local cache.
func (fc *FileCache) isDownloadRequired(localPath string, blobPath string, flock *common.LockMapItem) (bool, bool, *internal.ObjAttr, error) {
	fileExists := false
	downloadRequired := false
	lmt := time.Time{}
	var stat *syscall.Stat_t = nil

	// The file is not cached then we need to download
	if !fc.policy.IsCached(localPath) {
		log.Debug("FileCache::isDownloadRequired : %s not present in local cache policy", localPath)
		downloadRequired = true
	}

	finfo, err := os.Stat(localPath)
	if err == nil {
		// The file exists in local cache
		// The file needs to be downloaded if the cacheTimeout elapsed (check last change time and last modified time)
		fileExists = true
		stat = finfo.Sys().(*syscall.Stat_t)

		// Deciding based on last modified time is not correct. Last modified time is based on the file was last written
		// so if file was last written back to container 2 days back then even downloading it now shall represent the same date
		// hence immediately after download it will become invalid. It shall be based on when the file was last downloaded.
		// We can rely on last change time because once file is downloaded we reset its last mod time (represent same time as
		// container on the local disk by resetting last mod time of local disk with utimens)
		// and hence last change time on local disk will then represent the download time.

		lmt = finfo.ModTime()
		if time.Since(finfo.ModTime()).Seconds() > fc.cacheTimeout &&
			time.Since(time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec))).Seconds() > fc.cacheTimeout {
			log.Debug("FileCache::isDownloadRequired : %s not valid as per time checks", localPath)
			downloadRequired = true
		}
	} else if os.IsNotExist(err) {
		// The file does not exist in the local cache so it needs to be downloaded
		log.Debug("FileCache::isDownloadRequired : %s not present in local cache", localPath)
		downloadRequired = true
	} else {
		// Catch all, the file needs to be downloaded
		log.Debug("FileCache::isDownloadRequired : error calling stat %s [%s]", localPath, err.Error())
		downloadRequired = true
	}

	if fileExists && flock.Count() > 0 {
		// file exists in local cache and there is already an handle open for it
		// In this case we can not redownload the file from container
		log.Info("FileCache::isDownloadRequired : Need to re-download %s, but skipping as handle is already open", blobPath)
		downloadRequired = false
	}

	err = nil // reset err variable
	var attr *internal.ObjAttr = nil
	if downloadRequired ||
		(fc.refreshSec != 0 && time.Since(flock.DownloadTime()).Seconds() > float64(fc.refreshSec)) {
		attr, err = fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: blobPath})
		if err != nil {
			log.Err("FileCache::isDownloadRequired : Failed to get attr of %s [%s]", blobPath, err.Error())
		}
	}

	if fc.refreshSec != 0 && !downloadRequired && attr != nil && stat != nil {
		// We decided that based on lmt of file file-cache-timeout has not expired
		// However, user has configured refresh time then check time has elapsed since last download time of file or not
		// If so, compare the lmt of file in local cache and once in container and redownload only if lmt of container is latest.
		// If time matches but size does not then still we need to redownlaod the file.
		if attr.Mtime.After(lmt) || stat.Size != attr.Size {
			// File has not been modified at storage yet so no point in redownloading the file
			log.Info("FileCache::isDownloadRequired : File is modified in container, so forcing redownload %s [A-%v : L-%v] [A-%v : L-%v]",
				blobPath, attr.Mtime, lmt, attr.Size, stat.Size)
			downloadRequired = true

			// As we have decided to continue using old file, we reset the timer to check again after refresh time interval
			flock.SetDownloadTime()
		} else {
			log.Info("FileCache::isDownloadRequired : File in container is not latest, skip redownload %s [A-%v : L-%v]", blobPath, attr.Mtime, lmt)
		}
	}

	return downloadRequired, fileExists, attr, err
}

// OpenFile: Makes the file available in the local cache for further file operations.
func (fc *FileCache) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	log.Trace("FileCache::OpenFile : name=%s, flags=%s, mode=%s",
		options.Name, common.PrettyOpenFlags(options.Flags), options.Mode)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::OpenFile : invalid path %s", options.Name)
		return nil, err
	}

	localPath := filepath.Join(fc.tmpPath, options.Name)
	var f *os.File
	var err error

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	fc.policy.CacheValid(localPath)
	downloadRequired, fileExists, attr, err := fc.isDownloadRequired(localPath, options.Name, flock)

	// return err in case of authorization permission mismatch
	if err != nil && err == syscall.EACCES {
		return nil, err
	}

	if downloadRequired {
		log.Debug("FileCache::OpenFile : Need to re-download %s", options.Name)

		fileSize := int64(0)
		if attr != nil {
			fileSize = int64(attr.Size)
		}

		if fileExists {
			log.Debug("FileCache::OpenFile : Delete cached file %s", options.Name)

			err := deleteFile(localPath)
			if err != nil && !os.IsNotExist(err) {
				log.Err("FileCache::OpenFile : Failed to delete old file %s", options.Name)
			}
		} else {
			// Create the file if if doesn't already exist.
			err := os.MkdirAll(filepath.Dir(localPath), fc.defaultPermission)
			if err != nil {
				log.Err("FileCache::OpenFile : error creating directory structure for file %s [%s]", options.Name, err.Error())
				return nil, err
			}
		}

		// Open the file in write mode.
		f, err = os.OpenFile(localPath, os.O_CREATE|os.O_RDWR, options.Mode)
		if err != nil {
			log.Err("FileCache::OpenFile : error creating new file %s [%s]", options.Name, err.Error())
			return nil, err
		}

		if options.Flags&os.O_TRUNC != 0 {
			fileSize = 0
		}

		if fileSize > 0 {
			if fc.diskHighWaterMark != 0 {
				currSize, err := common.GetUsage(fc.tmpPath)
				if err != nil {
					log.Err("FileCache::OpenFile : error getting current usage of cache [%s]", err.Error())
				} else {
					if (currSize + float64(fileSize)) > fc.diskHighWaterMark {
						log.Err("FileCache::OpenFile : cache size limit reached [%f] failed to open %s", currSize, options.Name)
						_ = f.Close()
						err = os.Remove(localPath)
						if err != nil {
							log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", localPath, err.Error())
						}
						return nil, syscall.ENOSPC
					}
				}

			}
			// Download/Copy the file from storage to the local file.
			err = fc.NextComponent().CopyToFile(
				internal.CopyToFileOptions{
					Name:   options.Name,
					Offset: 0,
					Count:  fileSize,
					File:   f,
				})
			if err != nil {
				// File was created locally and now download has failed so we need to delete it back from local cache
				log.Err("FileCache::OpenFile : error downloading file from storage %s [%s]", options.Name, err.Error())
				_ = f.Close()
				err2 := os.Remove(localPath)
				if err2 != nil {
					log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", localPath, err2.Error())
				}
				return nil, err
			}
		}

		// Update the last download time of this file
		flock.SetDownloadTime()

		log.Debug("FileCache::OpenFile : Download of %s is complete", options.Name)
		f.Close()

		// After downloading the file, update the modified times and mode of the file.
		fileMode := fc.defaultPermission
		if attr != nil && !attr.IsModeDefault() {
			fileMode = attr.Mode
		}

		// If user has selected some non default mode in config then every local file shall be created with that mode only
		err = os.Chmod(localPath, fileMode)
		if err != nil {
			log.Err("FileCache::OpenFile : Failed to change mode of file %s [%s]", options.Name, err.Error())
		}
		// TODO: When chown is supported should we update that?

		if attr != nil {
			// chtimes shall be the last api otherwise calling chmod/chown will update the last change time
			err = os.Chtimes(localPath, attr.Atime, attr.Mtime)
			if err != nil {
				log.Err("FileCache::OpenFile : Failed to change times of file %s [%s]", options.Name, err.Error())
			}
		}

		fileCacheStatsCollector.UpdateStats(stats_manager.Increment, dlFiles, (int64)(1))
	} else {
		log.Debug("FileCache::OpenFile : %s will be served from cache", options.Name)
		fileCacheStatsCollector.UpdateStats(stats_manager.Increment, cacheServed, (int64)(1))
	}

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err = os.OpenFile(localPath, options.Flags, options.Mode)
	if err != nil {
		log.Err("FileCache::OpenFile : error opening cached file %s [%s]", options.Name, err.Error())
		return nil, err
	}

	// Increment the handle count in this lock item as there is one handle open for this now
	flock.Inc()

	handle := handlemap.NewHandle(options.Name)
	if options.Flags&os.O_TRUNC != 0 {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}
	inf, err := f.Stat()
	if err == nil {
		handle.Size = inf.Size()
	}

	handle.UnixFD = uint64(f.Fd())
	if !fc.offloadIO {
		handle.Flags.Set(handlemap.HandleFlagCached)
	}

	log.Info("FileCache::OpenFile : file=%s, fd=%d", options.Name, f.Fd())
	handle.SetFileObject(f)

	return handle, nil
}

// ReleaseFile: Flush the file and invalidate it from the cache.
func (fc *FileCache) ReleaseFile(options internal.ReleaseFileOptions) error {
	log.Trace("FileCache::ReleaseFile : name=%s, handle=%d", options.Handle.Path, options.Handle.ID)

	// Async close is called so schedule the upload and return here
	fc.fileCloseOpt.Add(1)
	defer fc.fileCloseOpt.Done()

	localPath := filepath.Join(fc.tmpPath, options.Handle.Path)

	// FlushFile takes lock on the given file to ensure that while close is in progress no one can open the file again
	err := fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true}) //nolint
	if err != nil {
		log.Err("FileCache::releaseFileInternal : failed to flush file %s", options.Handle.Path)
	}

	// Take lock and decrement the handle count for this file.
	// We need to take lock here to make sure that cache policy does not delete
	// the file while we are in the middle of closing it and updating handle count.
	flock := fc.fileLocks.Get(options.Handle.Path)
	flock.Lock()
	defer flock.Unlock()

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::releaseFileInternal : error [missing fd in handle object] %s", options.Handle.Path)
		return syscall.EBADF
	}

	closeErr := f.Close()
	if closeErr != nil {
		log.Err("FileCache::releaseFileInternal : error closing file %s(%d) [%s]", options.Handle.Path, int(f.Fd()), closeErr.Error())
	}

	flock.Dec()

	if err != nil {
		// upload failed, so don't invalidate the local file
		return err
	}

	// If it is an fsync op then purge the file
	if options.Handle.Fsynced() {
		log.Trace("FileCache::releaseFileInternal : fsync/sync op, purging %s", options.Handle.Path)
		localPath := filepath.Join(fc.tmpPath, options.Handle.Path)

		// Another handle may still use this path, possibly for a new file created after a rename.
		// In that case, leave deletion to the cache policy, which skips files with open handles.
		if flock.Count() == 0 {
			err = deleteFile(localPath)
			if err != nil && !os.IsNotExist(err) {
				log.Err("FileCache::releaseFileInternal : failed to delete local file %s [%s]", localPath, err.Error())
			}
		}

		fc.policy.CachePurge(localPath)
		return nil
	}

	fc.policy.CacheInvalidate(localPath) // Invalidate the file from the local cache.
	return nil
}

// ReadFile: Read the local file
func (fc *FileCache) ReadFile(options internal.ReadFileOptions) ([]byte, error) {
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	localPath := filepath.Join(fc.tmpPath, options.Handle.Path)
	fc.policy.CacheValid(localPath)

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::ReadFile : error [couldn't find fd in handle] %s", options.Handle.Path)
		return nil, syscall.EBADF
	}

	// Get file info so we know the size of data we expect to read.
	info, err := f.Stat()
	if err != nil {
		log.Err("FileCache::ReadFile : error stat %s [%s] ", options.Handle.Path, err.Error())
		return nil, err
	}
	data := make([]byte, info.Size())
	bytesRead, err := f.Read(data)

	if int64(bytesRead) != info.Size() {
		log.Err("FileCache::ReadFile : error [couldn't read entire file] %s", options.Handle.Path)
		return nil, syscall.EIO
	}

	return data, err
}

// ReadInBuffer: Read the local file into a buffer
func (fc *FileCache) ReadInBuffer(options *internal.ReadInBufferOptions) (int, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::ReadInBuffer")()
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	// log.Debug("FileCache::ReadInBuffer : Reading %v bytes from %s", len(options.Data), options.Handle.Path)

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::ReadInBuffer : error [couldn't find fd in handle] %s", options.Handle.Path)
		return 0, syscall.EBADF
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	options.Handle.OptCnt++
	if (options.Handle.OptCnt % defaultCacheUpdateCount) == 0 {
		localPath := filepath.Join(fc.tmpPath, options.Handle.Path)
		fc.policy.CacheValid(localPath)
	}

	// Removing f.ReadAt as it involves lot of house keeping and then calls syscall.Pread
	// Instead we will call syscall directly for better perf
	return syscall.Pread(options.Handle.FD(), options.Data, options.Offset)
}

// WriteFile: Write to the local file
func (fc *FileCache) WriteFile(options *internal.WriteFileOptions) (int, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::WriteFile")()
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	//log.Debug("FileCache::WriteFile : Writing %v bytes from %s", len(options.Data), options.Handle.Path)

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::WriteFile : error [couldn't find fd in handle] %s", options.Handle.Path)
		return 0, syscall.EBADF
	}

	if fc.diskHighWaterMark != 0 {
		currSize, err := common.GetUsage(fc.tmpPath)
		if err != nil {
			log.Err("FileCache::WriteFile : error getting current usage of cache [%s]", err.Error())
		} else {
			if (currSize + float64(len(options.Data))) > fc.diskHighWaterMark {
				log.Err("FileCache::WriteFile : cache size limit reached [%f] failed to open %s", fc.maxCacheSizeMB, options.Handle.Path)
				return 0, syscall.ENOSPC
			}
		}
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	options.Handle.OptCnt++
	if (options.Handle.OptCnt % defaultCacheUpdateCount) == 0 {
		localPath := filepath.Join(fc.tmpPath, options.Handle.Path)
		fc.policy.CacheValid(localPath)
	}

	// Removing f.WriteAt as it involves lot of house keeping and then calls syscall.Pwrite
	// Instead we will call syscall directly for better perf
	bytesWritten, err := syscall.Pwrite(options.Handle.FD(), options.Data, options.Offset)

	if err == nil {
		// Mark the handle dirty so the file is written back to storage on FlushFile.
		options.Handle.Flags.Set(handlemap.HandleFlagDirty)
	} else {
		log.Err("FileCache::WriteFile : failed to write %s [%s]", options.Handle.Path, err.Error())
	}

	return bytesWritten, err
}

func (fc *FileCache) SyncFile(options internal.SyncFileOptions) error {
	log.Trace("FileCache::SyncFile : handle=%d, path=%s", options.Handle.ID, options.Handle.Path)
	if fc.syncToFlush {
		err := fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true}) //nolint
		if err != nil {
			log.Err("FileCache::SyncFile : failed to flush file %s", options.Handle.Path)
			return err
		}
	} else if fc.syncToDelete {
		err := fc.NextComponent().SyncFile(options)
		if err != nil {
			log.Err("FileCache::SyncFile : %s failed", options.Handle.Path)
			return err
		}

		options.Handle.Flags.Set(handlemap.HandleFlagFSynced)
	}

	return nil
}

// in SyncDir we're not going to clear the file cache for now
// on regular linux its fs responsibility
// func (fc *FileCache) SyncDir(options internal.SyncDirOptions) error {
// 	log.Trace("FileCache::SyncDir : %s", options.Name)

// 	err := fc.NextComponent().SyncDir(options)
// 	if err != nil {
// 		log.Err("FileCache::SyncDir : %s failed", options.Name)
// 		return err
// 	}
// 	// TODO: we can decide here if we want to flush all the files in the directory first or not. Currently I'm just invalidating files
// 	// within the dir
// 	go fc.invalidateDirectory(options.Name)
// 	return nil
// }

// FlushFile: Flush the local file to storage
// FlushFile can be called concurrently by multiple libfuse_flush calls for different file descriptors
// (e.g. due to dup(), dup2() or fork()) for the same file. Without serialization, each fd would independently
// call CopyFromFile (which does PutBlock + PutBlockList), leading to InvalidBlockList errors when
// concurrent PutBlockList calls race against each other.
// To prevent this, we acquire a per-file lock before uploading the file.
//
// Fast-path: If the handle is not dirty, or if lazyWrite defers the upload, we return immediately
// without acquiring the lock to avoid unnecessary contention on the hot flush path.
func (fc *FileCache) FlushFile(options internal.FlushFileOptions) error {
	//defer exectime.StatTimeCurrentBlock("FileCache::FlushFile")()
	log.Trace("FileCache::FlushFile : handle=%d, path=%s", options.Handle.ID, options.Handle.Path)

	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	localPath := filepath.Join(fc.tmpPath, options.Handle.Path)
	fc.policy.CacheValid(localPath)

	// Fast-path: skip the lock entirely when no upload will happen.
	// libfuse calls flush on every close() of a file descriptor, even when nothing was written,
	// so this avoids contention for the common read-only / clean-handle case.
	if !options.Handle.Dirty() {
		return nil
	}

	// Fast-path: if lazy-write is enabled and file is not being closed, the upload is deferred
	// to file close time. No lock needed since we are not touching storage.
	if fc.lazyWrite && !options.CloseInProgress {
		log.Info("FileCache::FlushFile : %s will be flushed when handle %d is closed", options.Handle.Path, options.Handle.ID)
		return nil
	}

	// Acquire per-file lock to serialize concurrent upload operations for the same file.
	// Multiple libfuse_flush calls (from dup'd fds) can arrive in parallel and each would
	// attempt PutBlock + PutBlockList, causing InvalidBlockList errors on the storage side.
	flock := fc.fileLocks.Get(options.Handle.Path)
	flock.Lock()
	defer flock.Unlock()

	// Re-check Dirty() after acquiring the lock.
	// Another goroutine that held the lock before us may have already uploaded the file
	// and cleared the dirty flag. Uploading again would be redundant (and the second
	// PutBlockList could race with the next write sequence, producing InvalidBlockList).
	if !options.Handle.Dirty() {
		log.Debug("FileCache::FlushFile : %s handle %d is no longer dirty after acquiring lock, skipping upload",
			options.Handle.Path, options.Handle.ID)
		return nil
	}

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::FlushFile : error [couldn't find fd in handle] %s", options.Handle.Path)
		return syscall.EBADF
	}

	// Flush all data to disk that has been buffered by the kernel.
	// We cannot close the incoming handle since the user called flush, note close and flush can be called on the same handle multiple times.
	// To ensure the data is flushed to disk before writing to storage, we duplicate the handle and close that handle.
	// f.fsync() is another option but dup+close does it quickly compared to sync
	dupFd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		log.Err("FileCache::FlushFile : error [couldn't duplicate the fd] %s", options.Handle.Path)
		return syscall.EIO
	}

	err = syscall.Close(dupFd)
	if err != nil {
		log.Err("FileCache::FlushFile : error [unable to close duplicate fd] %s", options.Handle.Path)
		return syscall.EIO
	}

	// The application can keep changing the file through this handle while it is uploaded, e.g. when this flush comes
	// from closing a dup'ed or inherited (fork) fd. Hand the dirty state over to Flushing before the snapshot is read,
	// instead of clearing the dirty flag once the upload completes. Writers change the file before they mark the
	// handle dirty, so a change marked before the hand-over is in the snapshot, and a change marked after it keeps the
	// handle dirty for the next flush or close. Dirty() reports Flushing too, so a concurrent flush waits for this
	// upload rather than returning before the data is in storage.
	options.Handle.Flags.Set(handlemap.HandleFlagFlushing)
	options.Handle.Flags.Clear(handlemap.HandleFlagDirty)
	uploaded := false
	defer func() {
		if !uploaded {
			options.Handle.Flags.Set(handlemap.HandleFlagDirty) // the next flush or close retries the upload
		}
		options.Handle.Flags.Clear(handlemap.HandleFlagFlushing)
	}()

	// Write to storage
	// Create a new handle for the SDK to use to upload (read local file)
	// The local handle can still be used for read and write.
	var orgMode fs.FileMode
	modeChanged := false

	uploadHandle, err := os.Open(localPath)
	if err != nil {
		if os.IsPermission(err) {
			info, _ := os.Stat(localPath)
			orgMode = info.Mode()
			newMode := orgMode | 0444
			err = os.Chmod(localPath, newMode)
			if err == nil {
				modeChanged = true
				uploadHandle, err = os.Open(localPath)
				log.Info("FileCache::FlushFile : read mode added to file %s", options.Handle.Path)
			}
		}

		if err != nil {
			log.Err("FileCache::FlushFile : error [unable to open upload handle] %s [%s]", options.Handle.Path, err.Error())
			return err
		}
	}
	err = fc.NextComponent().CopyFromFile(
		internal.CopyFromFileOptions{
			Name: options.Handle.Path,
			File: uploadHandle,
		})

	uploadHandle.Close()

	if modeChanged {
		err1 := os.Chmod(localPath, orgMode)
		if err1 != nil {
			log.Err("FileCache::FlushFile : Failed to remove read mode from file %s [%s]", options.Handle.Path, err1.Error())
		}
	}

	if err != nil {
		log.Err("FileCache::FlushFile : %s upload failed [%s]", options.Handle.Path, err.Error())
		return err
	}

	uploaded = true

	// If chmod was done on the file before it was uploaded to container then setting up mode would have been missed
	// Such file names are added to this map and here post upload we try to set the mode correctly
	_, found := fc.missedChmodList.Load(options.Handle.Path)
	if found {
		// If file is found in map it means last chmod was missed on this
		// Delete the entry from map so that any further flush do not try to update the mode again
		fc.missedChmodList.Delete(options.Handle.Path)

		// When chmod on container was missed, local file was updated with correct mode
		// Here take the mode from local cache and update the container accordingly
		localPath := filepath.Join(fc.tmpPath, options.Handle.Path)
		info, err := os.Lstat(localPath)
		if err == nil {
			err = fc.Chmod(internal.ChmodOptions{Name: options.Handle.Path, Mode: info.Mode()})
			if err != nil {
				// chmod was missed earlier for this file and doing it now also
				// resulted in error so ignore this one and proceed for flush handling
				log.Err("FileCache::FlushFile : %s chmod failed [%s]", options.Handle.Path, err.Error())
			}
		}
	}

	return nil
}

// GetAttr: Consolidate attributes from storage and local cache
func (fc *FileCache) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	log.Trace("FileCache::GetAttr : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::GetAttr : invalid path %s", options.Name)
		return &internal.ObjAttr{}, err
	}

	// For get attr, there are three different path situations we have to potentially handle.
	// 1. Path in storage but not in local cache
	// 2. Path not in storage but in local cache (this could happen if we recently created the file [and are currently writing to it]) (also supports immutable containers)
	// 3. Path in storage and in local cache (this could result in dirty properties on the service if we recently wrote to the file)

	// To cover case 1, get attributes from storage
	var exists bool
	attrs, err := fc.NextComponent().GetAttr(options)
	if err != nil {
		if err == syscall.ENOENT || os.IsNotExist(err) {
			log.Debug("FileCache::GetAttr : %s does not exist in storage", options.Name)
			exists = false
		} else {
			log.Err("FileCache::GetAttr : Failed to get attr of %s [%s]", options.Name, err.Error())
			return &internal.ObjAttr{}, err
		}
	} else {
		exists = true
	}

	// To cover cases 2 and 3, grab the attributes from the local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	info, err := os.Lstat(localPath)
	// All directory operations are guaranteed to be synced with storage so they cannot be in a case 2 or 3 state.
	if (err == nil || os.IsExist(err)) && !info.IsDir() {
		if exists { // Case 3 (file in storage and in local cache) so update the relevant attributes
			// Return from local cache only if file is not under download or deletion
			// If file is under download then taking size or mod time from it will be incorrect.
			if !fc.fileLocks.Locked(options.Name) {
				log.Debug("FileCache::GetAttr : updating %s from local cache", options.Name)
				attrs.Size = info.Size()
				attrs.Mtime = info.ModTime()
			} else {
				log.Debug("FileCache::GetAttr : %s is locked, use storage attributes", options.Name)
			}
		} else { // Case 2 (file only in local cache) so create a new attributes and add them to the storage attributes
			if !strings.Contains(localPath, fc.tmpPath) {
				// Here if the path is going out of the temp directory then return ENOENT
				exists = false
			} else {
				log.Debug("FileCache::GetAttr : serving %s attr from local cache", options.Name)
				exists = true
				attrs = newObjAttr(options.Name, info)
			}
		}
	}

	if !exists {
		return &internal.ObjAttr{}, syscall.ENOENT
	}

	return attrs, nil
}

// RenameFile: Invalidate the file in local cache.
func (fc *FileCache) RenameFile(options internal.RenameFileOptions) error {
	log.Trace("FileCache::RenameFile : src=%s, dst=%s", options.Src, options.Dst)

	if err := fc.validateObjectName(options.Src); err != nil {
		log.Err("FileCache::RenameFile : invalid src path %s", options.Src)
		return err
	}
	if err := fc.validateObjectName(options.Dst); err != nil {
		log.Err("FileCache::RenameFile : invalid dst path %s", options.Dst)
		return err
	}

	sflock := fc.fileLocks.Get(options.Src)
	sflock.Lock()
	defer sflock.Unlock()

	dflock := fc.fileLocks.Get(options.Dst)
	dflock.Lock()
	defer dflock.Unlock()

	err := fc.NextComponent().RenameFile(options)
	err = fc.validateStorageError(options.Src, err, "RenameFile", false)
	if err != nil {
		log.Err("FileCache::RenameFile : %s failed to rename file [%s]", options.Src, err.Error())
		return err
	}

	localSrcPath := filepath.Join(fc.tmpPath, options.Src)
	localDstPath := filepath.Join(fc.tmpPath, options.Dst)

	// in case of git clone multiple rename requests come for which destination files already exists in system
	// if we do not perform rename operation locally and those destination files are cached then next time they are read
	// we will be serving the wrong content (as we did not rename locally, we still be having older destination files with
	// stale content). We either need to remove dest file as well from cache or just run rename to replace the content.
	err = os.Rename(localSrcPath, localDstPath)
	if err != nil && !os.IsNotExist(err) {
		log.Err("FileCache::RenameFile : %s failed to rename local file %s [%s]", localSrcPath, localDstPath, err.Error())
	}

	if err != nil {
		// If there was a problem in local rename then delete the destination file
		// it might happen that dest file was already there and local rename failed
		// so deleting local dest file ensures next open of that will get the updated file from container
		err = deleteFile(localDstPath)
		if err != nil && !os.IsNotExist(err) {
			log.Err("FileCache::RenameFile : failed to delete local file %s [%s]", localDstPath, err.Error())
		}

		fc.policy.CachePurge(localDstPath)
	}

	err = deleteFile(localSrcPath)
	if err != nil && !os.IsNotExist(err) {
		log.Err("FileCache::RenameFile : failed to delete local file %s [%s]", localSrcPath, err.Error())
	}

	fc.policy.CachePurge(localSrcPath)

	if fc.cacheTimeout == 0 {
		// Destination file needs to be deleted immediately
		fc.policy.CachePurge(localDstPath)
	} else {
		// Add destination file to cache, it will be removed on timeout
		fc.policy.CacheValid(localDstPath)
	}

	return nil
}

// TruncateFile: Update the file with its new size.
func (fc *FileCache) TruncateFile(options internal.TruncateFileOptions) error {
	log.Trace("FileCache::TruncateFile : name=%s, size=%d", options.Name, options.NewSize)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::TruncateFile : invalid path %s", options.Name)
		return err
	}

	if fc.diskHighWaterMark != 0 {
		currSize, err := common.GetUsage(fc.tmpPath)
		if err != nil {
			log.Err("FileCache::TruncateFile : error getting current usage of cache [%s]", err.Error())
		} else {
			if (currSize + float64(options.NewSize)) > fc.diskHighWaterMark {
				log.Err("FileCache::TruncateFile : cache size limit reached [%f] failed to open %s", fc.maxCacheSizeMB, options.Name)
				return syscall.ENOSPC
			}
		}
	}

	if options.Handle != nil {
		// The call is coming from an open handle, so we can just truncate the local file, and the change will be
		// flushed to storage on close.
		f := options.Handle.GetFileObject()
		if f == nil {
			log.Err("FileCache::TruncateFile : error [couldn't find fd in handle] %s", options.Handle.Path)
			return syscall.EBADF
		}

		err := f.Truncate(options.NewSize)
		if err != nil {
			log.Err("FileCache::TruncateFile : error truncating file %s [%s]", options.Handle.Path, err.Error())
			return err
		}

		options.Handle.Flags.Set(handlemap.HandleFlagDirty)

		return nil
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	err := fc.NextComponent().TruncateFile(options)
	err = fc.validateStorageError(options.Name, err, "TruncateFile", true)
	if err != nil {
		log.Err("FileCache::TruncateFile : %s failed to truncate [%s]", options.Name, err.Error())
		return err
	}

	// Update the size of the file in the local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	info, err := os.Stat(localPath)
	if err == nil || os.IsExist(err) {
		fc.policy.CacheValid(localPath)

		if info.Size() != options.NewSize {
			err = os.Truncate(localPath, options.NewSize)
			if err != nil {
				log.Err("FileCache::TruncateFile : error truncating cached file %s [%s]", localPath, err.Error())
				return err
			}
		}
	}

	return nil
}

// Chmod : Update the file with its new permissions
func (fc *FileCache) Chmod(options internal.ChmodOptions) error {
	log.Trace("FileCache::Chmod : Change mode of path %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::Chmod : invalid path %s", options.Name)
		return err
	}

	// Update the file in storage
	err := fc.NextComponent().Chmod(options)
	err = fc.validateStorageError(options.Name, err, "Chmod", false)
	if err != nil {
		if err != syscall.EIO {
			log.Err("FileCache::Chmod : %s failed to change mode [%s]", options.Name, err.Error())
			return err
		} else {
			fc.missedChmodList.LoadOrStore(options.Name, true)
		}
	}

	// Update the mode of the file in the local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	info, err := os.Stat(localPath)
	if err == nil || os.IsExist(err) {
		fc.policy.CacheValid(localPath)

		if info.Mode() != options.Mode {
			err = os.Chmod(localPath, options.Mode)
			if err != nil {
				log.Err("FileCache::Chmod : error changing mode on the cached path %s [%s]", localPath, err.Error())
				return err
			}
		}
	}

	return nil
}

// Chown : Update the file with its new owner and group
func (fc *FileCache) Chown(options internal.ChownOptions) error {
	log.Trace("FileCache::Chown : Change owner of path %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::Chown : invalid path %s", options.Name)
		return err
	}

	// Update the file in storage
	err := fc.NextComponent().Chown(options)
	err = fc.validateStorageError(options.Name, err, "Chown", false)
	if err != nil {
		log.Err("FileCache::Chown : %s failed to change owner [%s]", options.Name, err.Error())
		return err
	}

	// Update the owner and group of the file in the local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	_, err = os.Stat(localPath)
	if err == nil || os.IsExist(err) {
		fc.policy.CacheValid(localPath)

		err = os.Chown(localPath, options.Owner, options.Group)
		if err != nil {
			log.Err("FileCache::Chown : error changing owner on the cached path %s [%s]", localPath, err.Error())
			return err
		}
	}

	return nil
}

func (fc *FileCache) FileUsed(name string) error {
	if err := fc.validateObjectName(name); err != nil {
		return err
	}
	// Mark the file as recently used in the cache policy
	localPath := filepath.Join(fc.tmpPath, name)
	fc.policy.CacheValid(localPath)
	return nil
}

// ------------------------- Factory -------------------------------------------

// Pipeline will call this method to create your object, initialize your variables here
// << DO NOT DELETE ANY AUTO GENERATED CODE HERE >>
func NewFileCacheComponent() internal.Component {
	comp := &FileCache{
		fileLocks: common.NewLockMap(),
	}
	comp.SetName(compName)
	config.AddConfigChangeEventListener(comp)
	return comp
}

// On init register this component to pipeline and supply your constructor
func init() {
	internal.AddComponent(compName, NewFileCacheComponent)

	tmpPathFlag := config.AddStringFlag("tmp-path", "", "configures the tmp location for the cache. Configure the fastest disk (SSD or ramdisk) for best performance.")
	config.BindPFlag(compName+".path", tmpPathFlag)

	fileCacheTimeout := config.AddUint32Flag("file-cache-timeout", defaultFileCacheTimeout, "file cache timeout")
	config.BindPFlag(compName+".timeout-sec", fileCacheTimeout)

	fileCacheTimeoutSec := config.AddUint32Flag("file-cache-timeout-in-seconds", defaultFileCacheTimeout, "file cache timeout")
	config.BindPFlag(compName+".file-cache-timeout-in-seconds", fileCacheTimeoutSec)
	fileCacheTimeoutSec.Hidden = true

	cacheSizeMB := config.AddUint32Flag("cache-size-mb", 0, "max size in MB that file-cache can occupy on local disk for caching")
	config.BindPFlag(compName+".max-size-mb", cacheSizeMB)

	highThreshold := config.AddUint32Flag("high-disk-threshold", 90, "percentage of cache utilization which kicks in early eviction")
	config.BindPFlag(compName+".high-threshold", highThreshold)

	lowThreshold := config.AddUint32Flag("low-disk-threshold", 80, "percentage of cache utilization which stops early eviction started by high-disk-threshold")
	config.BindPFlag(compName+".low-threshold", lowThreshold)

	maxEviction := config.AddUint32Flag("max-eviction", 0, "Number of files to be evicted from cache at once.")
	config.BindPFlag(compName+".max-eviction", maxEviction)
	maxEviction.Hidden = true

	emptyDirCheck := config.AddBoolFlag("empty-dir-check", false, "Disallows remounting using a non-empty tmp-path.")
	config.BindPFlag(compName+".empty-dir-check", emptyDirCheck)
	emptyDirCheck.Hidden = true

	backgroundDownload := config.AddBoolFlag("background-download", false, "File download to run in the background on open call.")
	config.BindPFlag(compName+".background-download", backgroundDownload)
	backgroundDownload.Hidden = true

	cachePollTimeout := config.AddUint64Flag("cache-poll-timeout-msec", 0, "Time in milliseconds in order to poll for possible expired files awaiting cache eviction.")
	config.BindPFlag(compName+".cache-poll-timeout-msec", cachePollTimeout)
	cachePollTimeout.Hidden = true

	uploadModifiedOnly := config.AddBoolFlag("upload-modified-only", false, "Flag to turn off unnecessary uploads to storage.")
	config.BindPFlag(compName+".upload-modified-only", uploadModifiedOnly)
	uploadModifiedOnly.Hidden = true

	cachePolicy := config.AddStringFlag("file-cache-policy", "lru", "Cache eviction policy.")
	config.BindPFlag(compName+".policy", cachePolicy)
	cachePolicy.Hidden = true

	syncToFlush := config.AddBoolFlag("sync-to-flush", false, "Sync call on file will force a upload of the file.")
	config.BindPFlag(compName+".sync-to-flush", syncToFlush)

	ignoreSync := config.AddBoolFlag("ignore-sync", false, "Just ignore sync call and do not invalidate locally cached file.")
	config.BindPFlag(compName+".ignore-sync", ignoreSync)

	hardLimit := config.AddBoolFlag("hard-limit", false, "File cache limits are hard limits or not.")
	config.BindPFlag(compName+".hard-limit", hardLimit)

	config.RegisterFlagCompletionFunc("tmp-path", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveDefault
	})
}
