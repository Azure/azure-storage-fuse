// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/spf13/cobra"
)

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

// Keep presence for keys where an explicit zero or false overrides a default or another option.
type fileCacheConfigSnapshot struct {
	FileCacheOptions
	timeoutSet       bool
	v1TimeoutSet     bool
	emptyDirCheckSet bool
}

func readFileCacheConfig() (fileCacheConfigSnapshot, error) {
	conf := fileCacheConfigSnapshot{
		timeoutSet:       config.IsSet(compName + ".timeout-sec"),
		v1TimeoutSet:     config.IsSet(compName + ".file-cache-timeout-in-seconds"),
		emptyDirCheckSet: config.IsSet(compName + ".empty-dir-check"),
	}
	err := config.UnmarshalKey(compName, &conf.FileCacheOptions)
	return conf, err
}

const (
	defaultMaxEviction      = 5000
	defaultMaxThreshold     = 80
	defaultMinThreshold     = 60
	defaultFileCacheTimeout = 120
	defaultCacheUpdateCount = 100
)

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

	conf, err := readFileCacheConfig()
	if err != nil {
		log.Err("FileCache: config error [invalid config attributes]")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), err.Error())
	}
	fc.options = conf

	fc.createEmptyFile = conf.CreateEmptyFile
	if conf.v1TimeoutSet {
		fc.cacheTimeout = float64(conf.V1Timeout)
	} else if conf.timeoutSet {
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

	if conf.emptyDirCheckSet {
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

	var cleanupOnStart bool
	if err := config.UnmarshalKey("cleanup-on-start", &cleanupOnStart); err != nil {
		return fmt.Errorf("read cleanup-on-start: %w", err)
	}
	fc.cleanupOnStart = conf.CleanupOnStart || cleanupOnStart
	if err := config.UnmarshalKey("allow-other", &fc.allowOther); err != nil {
		return fmt.Errorf("read allow-other: %w", err)
	}
	fc.defaultPermission = common.DefaultFilePermissionBits
	if fc.allowOther {
		fc.defaultPermission = common.DefaultAllowOtherPermissionBits
	}
	fc.local = &localStore{dir: fc.tmpPath, dirPerm: fc.defaultPermission}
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
	if fc.cleanupOnStart && conf.TmpPath != fc.tmpPath {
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

	conf := fc.options.FileCacheOptions
	explicitSize := config.IsSet(compName+".max-size-mb") && conf.MaxSizeMB != 0
	if fc.cleanupOnStart && !explicitSize {
		// Automatic sizing uses the free space after cleanup.
		if err := fc.clearCacheDirectory(dir); err != nil {
			return err
		}
	} else if !fc.cleanupOnStart && !fc.allowNonEmpty {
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
	if fc.cleanupOnStart && explicitSize {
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
		fc.cleanupOnStart, fc.policyTrace, fc.offloadIO, fc.syncToFlush, fc.syncToDelete, fc.defaultPermission,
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

// OnConfigChange logs when the config changes file_cache settings, which can't be applied safely at runtime: file
// operations and the eviction worker read them without locks. The config also changes, or is reloaded, for other
// components, for example for a new log level.
func (fc *FileCache) OnConfigChange() {
	if conf, err := readFileCacheConfig(); err != nil || conf != fc.options {
		log.Warn("FileCache::OnConfigChange : config change detected but not applied; restart required to apply new file_cache settings")
	}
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

	return cachePolicyConfig{
		local:         fc.local,
		maxEviction:   conf.MaxEviction,
		highThreshold: float64(conf.HighThreshold),
		lowThreshold:  float64(conf.LowThreshold),
		cacheTimeout:  uint32(fc.cacheTimeout),
		maxSizeMB:     fc.maxCacheSizeMB,
		files:         fc.files,
		policyTrace:   conf.EnablePolicyTrace,
		statsFn:       fc.updateStats,
	}
}

// isLocalDirEmpty reports whether the local directory has no entries.
func isLocalDirEmpty(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()

	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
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

	highThreshold := config.AddUint32Flag("high-disk-threshold", defaultMaxThreshold, "percentage of cache utilization which kicks in early eviction")
	config.BindPFlag(compName+".high-threshold", highThreshold)

	lowThreshold := config.AddUint32Flag("low-disk-threshold", defaultMinThreshold, "percentage of cache utilization which stops early eviction started by high-disk-threshold")
	config.BindPFlag(compName+".low-threshold", lowThreshold)

	maxEviction := config.AddUint32Flag("max-eviction", defaultMaxEviction, "Number of files to be evicted from cache at once.")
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
