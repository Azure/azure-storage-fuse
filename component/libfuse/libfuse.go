// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

/* NOTES:
   - Component shall have a structure which inherits "internal.BaseComponent" to participate in pipeline
   - Component shall register a name and its constructor to participate in pipeline  (add by default by generator)
   - Order of calls : Constructor -> Configure -> Start ..... -> Stop
   - To read any new setting from config file follow the Configure method default comments
*/

// Common structure for Component
type Libfuse struct {
	internal.BaseComponent
	mountPath               string
	dirPermission           uint
	filePermission          uint
	readOnly                bool
	attributeExpiration     uint32
	entryExpiration         uint32
	negativeTimeout         uint32
	allowOther              bool
	allowRoot               bool
	ownerUID                uint32
	ownerGID                uint32
	traceEnable             bool
	extensionPath           string
	disableWritebackCache   bool
	ignoreOpenFlags         bool
	nonEmptyMount           bool
	lsFlags                 common.BitMap64
	directIO                bool
	umask                   uint32
	disableKernelCache      bool
	maxFuseThreads          uint32 // max-fuse-threads: most libfuse worker threads, see "Worker threads"
	workerCap               bool   // the loaded libfuse caps its worker threads (libfuse 3.12 and later), see "Worker threads"
	maxBackground           uint32 // kernel max_background: most background requests in flight, see backgroundLimit
	kernelListCacheTtlInSec uint32
	kernelListCacheTracker  atomic.Pointer[kernelListCacheTracker]

	shutdownTimeout time.Duration
	shutdownPoll    time.Duration
	mountReadyWait  time.Duration
	unmountFn       func(mountPath string, lazy bool) error
	exitLoopFn      func() bool
	probeMountFn    func(mountPath string)
	openConnFn      func(mountPath string) (fuseConnection, error)
	mountReady      chan struct{}
	mountReadyOnce  sync.Once
	forcedShutdown  atomic.Bool
	statsMu         sync.Mutex
	statsCollector  *stats_manager.StatsCollector
}

// Structure defining your config parameters
type LibfuseOptions struct {
	mountPath               string
	DefaultPermission       uint32 `config:"default-permission" yaml:"default-permission,omitempty"`
	AttributeExpiration     uint32 `config:"attribute-expiration-sec" yaml:"attribute-expiration-sec,omitempty"`
	EntryExpiration         uint32 `config:"entry-expiration-sec" yaml:"entry-expiration-sec,omitempty"`
	NegativeEntryExpiration uint32 `config:"negative-entry-expiration-sec" yaml:"negative-entry-expiration-sec,omitempty"`
	EnableFuseTrace         bool   `config:"fuse-trace" yaml:"fuse-trace,omitempty"`
	allowOther              bool   `config:"allow-other" yaml:"-"`
	allowRoot               bool   `config:"allow-root" yaml:"-"`
	readOnly                bool   `config:"read-only" yaml:"-"`
	ExtensionPath           string `config:"extension" yaml:"extension,omitempty"`
	DisableWritebackCache   bool   `config:"disable-writeback-cache" yaml:"-"`
	IgnoreOpenFlags         bool   `config:"ignore-open-flags" yaml:"ignore-open-flags,omitempty"`
	nonEmptyMount           bool   `config:"nonempty" yaml:"nonempty,omitempty"`
	Uid                     uint32 `config:"uid" yaml:"uid,omitempty"`
	Gid                     uint32 `config:"gid" yaml:"gid,omitempty"`
	MaxFuseThreads          uint32 `config:"max-fuse-threads" yaml:"max-fuse-threads,omitempty"`
	DirectIO                bool   `config:"direct-io" yaml:"direct-io,omitempty"`
	Umask                   uint32 `config:"umask" yaml:"umask,omitempty"`
	KernelListCacheTtlInSec uint32 `config:"kernel-list-cache-expiration-sec" yaml:"kernel-list-cache-expiration-sec,omitempty"`
}

const compName = "libfuse"
const defaultEntryExpiration = 120
const defaultAttrExpiration = 120
const defaultNegativeEntryExpiration = 120
const defaultKernelListCacheTtlInSec = 120

const (
	defaultShutdownTimeout      = 15 * time.Second
	defaultShutdownPollInterval = 200 * time.Millisecond
	defaultMountReadyWait       = 5 * time.Second
)

/*
Worker threads

libfuse serves each request on a worker thread, which a blobfuse2 callback keeps busy for as long as its storage calls
take. fuse2 and libfuse up to 3.11 start another worker whenever all of them are busy. libfuse 3.12 and later start at
most max_threads workers, 10 unless "-o max_threads" sets it. Ten are too few for blobfuse2: a few uploads waiting for
bandwidth could occupy them all, and every other request, even a stat, waited behind them (issue #2513).

So with libfuse 3.12 and later, populateFuseArgs passes max-fuse-threads as "-o max_threads", and backgroundLimit keeps
the kernel's limit on background requests below it. Older libfuse rejects the option as unknown, so it is passed only
to 3.12 and later. The fuse_main() of upstream libfuse 3.12.0 to 3.14.0 parses the option but ignores it, fixed in
3.14.1 (libfuse commit ab5ca07af0). Debian 12 and Ubuntu 24.04 ship 3.14.0 with that fix; with an unpatched build of
those versions, a mount keeps 10 workers.
*/

// defaultMaxFuseThreads is the default of max-fuse-threads, the most worker threads that libfuse 3.12 and later start.
// Workers are started only when all others are busy, so an idle mount has few of them. libfuse keeps a worker once it
// started, with a request buffer of max_write (1 MiB), which a write fills: about 140 MB for 128 workers.
const defaultMaxFuseThreads = 128

// maxFuseThreadsLimit bounds max-fuse-threads. It is libfuse's own bound on worker thread settings
// (FUSE_LOOP_MT_MAX_THREADS), far more threads than a mount can use.
const maxFuseThreadsLimit = 100000

// backgroundLimit returns the kernel's max_background for a mount with maxThreads workers. The kernel sends readahead,
// writeback and asynchronous direct I/O as background requests, which no thread waits for, and keeps at most
// max_background of them in flight. When libfuse caps its workers (workerCap), the limit is 3/4 of them: background
// requests stuck in a slow storage call then cannot occupy every worker, and the others still serve the synchronous
// requests that applications wait for, such as lookup, getattr and open (issue #2513). Without a cap, libfuse starts
// workers on demand, and the limit is maxThreads, as it was before max-fuse-threads capped the workers.
func backgroundLimit(maxThreads uint32, workerCap bool) uint32 {
	if !workerCap {
		return maxThreads
	}
	return max(maxThreads*3/4, 1)
}

var fuseFS *Libfuse

var libfuseStatsCollector *stats_manager.StatsCollector

// getCurrentUser looks up the user that runs blobfuse2. A variable, so that tests can make the lookup fail.
var getCurrentUser = common.GetCurrentUser

var ignoreFiles = map[string]bool{
	".Trash":           true,
	".Trash-1000":      true,
	".xdg-volume-info": true,
	"autorun.inf":      true,
}

// Verification to check satisfaction criteria with Component Interface
var _ internal.Component = &Libfuse{}

func (lf *Libfuse) Name() string {
	return compName
}

func (lf *Libfuse) SetName(name string) {
	lf.BaseComponent.SetName(name)
}

func (lf *Libfuse) SetNextComponent(nc internal.Component) {
	lf.BaseComponent.SetNextComponent(nc)
}

func (lf *Libfuse) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.Producer()
}

// Start : Pipeline calls this method to start the component functionality. It mounts the filesystem
// and serves it until it is unmounted. When ctx is cancelled, it unmounts it, see shutdownMount.
func (lf *Libfuse) Start(ctx context.Context) error {
	log.Trace("Libfuse::Start : Starting component %s", lf.Name())

	if ctx != nil && ctx.Err() != nil {
		log.Info("Libfuse::Start : Context already cancelled before mount, skipping FUSE init")
		return nil
	}

	// create stats collector for libfuse
	collector := stats_manager.NewStatsCollector(lf.Name())
	lf.statsMu.Lock()
	lf.statsCollector = collector
	libfuseStatsCollector = collector
	lf.statsMu.Unlock()

	lf.lsFlags = internal.NewDirBitMap()
	lf.lsFlags.Set(internal.PropFlagModeDefault)

	lf.mountReady = make(chan struct{})
	lf.mountReadyOnce = sync.Once{}
	lf.forcedShutdown.Store(false)

	// libfuse mounts the filesystem at the mountpoint with symlinks resolved. shutdownMount needs that
	// path: fusermount3 doesn't follow a symlink in the last component of the path to unmount, and
	// /proc/self/mountinfo shows the resolved path. Resolve it while nothing is mounted there.
	if path, err := filepath.EvalSymlinks(lf.mountPath); err == nil {
		lf.mountPath = path
	}

	// This marks the global fuse object so shall be set before initFuse
	fuseFS = lf

	if lf.kernelListCacheTtlInSec > 0 {
		tracker := newKernelListCacheTracker(lf.kernelListCacheTtlInSec)
		tracker.start()
		lf.kernelListCacheTracker.Store(tracker)
	}

	fuseDone := make(chan struct{})
	var shutdownWg sync.WaitGroup
	if ctx != nil && ctx.Done() != nil {
		shutdownWg.Add(1)
		go func() {
			defer shutdownWg.Done()
			select {
			case <-ctx.Done():
				lf.shutdownMount(ctx, fuseDone)
			case <-fuseDone:
			}
		}()
	}

	// This starts the libfuse loop and blocks until unmount or failure
	err := lf.initFuse()
	close(fuseDone)
	shutdownWg.Wait()

	if lf.forcedShutdown.Load() {
		lf.cleanupRemainingHandles()
	}

	if err != nil {
		log.Err("Libfuse::Start : Failed to init fuse [%s]", err.Error())
		// Clean up tracker and stats collector on init failure to prevent leaks
		lf.stopKernelListCacheTracker()
		lf.destroyStatsCollector()
		return err
	}

	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (lf *Libfuse) Stop() error {
	log.Trace("Libfuse::Stop : Stopping component %s", lf.Name())
	lf.stopKernelListCacheTracker()
	_ = lf.destroyFuse()
	lf.destroyStatsCollector()
	return nil
}

// stopKernelListCacheTracker stops the TTL sweeper and waits for a sweep in progress. The tracker
// stays published until it has stopped, so that a concurrent caller also waits for that sweep
// instead of going on to a teardown that frees what the sweep uses.
func (lf *Libfuse) stopKernelListCacheTracker() {
	if lf == nil {
		return
	}
	if tracker := lf.kernelListCacheTracker.Load(); tracker != nil {
		tracker.stop()
		lf.kernelListCacheTracker.CompareAndSwap(tracker, nil)
	}
}

func (lf *Libfuse) destroyStatsCollector() {
	lf.statsMu.Lock()
	collector := lf.statsCollector
	lf.statsCollector = nil
	lf.statsMu.Unlock()
	if collector != nil {
		collector.Destroy()
	}
}

func (lf *Libfuse) markMountReady() {
	if lf == nil || lf.mountReady == nil {
		return
	}
	lf.mountReadyOnce.Do(func() {
		close(lf.mountReady)
	})
}

func (lf *Libfuse) effectiveShutdownTimeout() time.Duration {
	if lf.shutdownTimeout > 0 {
		return lf.shutdownTimeout
	}
	if lf.shutdownTimeout < 0 {
		return 0
	}
	return defaultShutdownTimeout
}

func (lf *Libfuse) effectiveShutdownPoll() time.Duration {
	if lf.shutdownPoll > 0 {
		return lf.shutdownPoll
	}
	return defaultShutdownPollInterval
}

func (lf *Libfuse) effectiveMountReadyWait() time.Duration {
	if lf.mountReadyWait > 0 {
		return lf.mountReadyWait
	}
	return defaultMountReadyWait
}

func (lf *Libfuse) unmount(mountPath string, lazy bool) error {
	if lf.unmountFn != nil {
		return lf.unmountFn(mountPath, lazy)
	}
	return common.UnmountFuse(mountPath, lazy)
}

func (lf *Libfuse) exitLoop() bool {
	if lf.exitLoopFn != nil {
		return lf.exitLoopFn()
	}
	return exitFuseLoop()
}

func (lf *Libfuse) openConnection(mountPath string) (fuseConnection, error) {
	if lf.openConnFn != nil {
		return lf.openConnFn(mountPath)
	}
	return openFuseConnection(mountPath)
}

func (lf *Libfuse) probeMount(mountPath string) {
	if lf.probeMountFn != nil {
		lf.probeMountFn(mountPath)
		return
	}
	var st syscall.Statfs_t
	_ = syscall.Statfs(mountPath, &st)
}

func countOpenHandles() int {
	count := 0
	handlemap.GetHandles().Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

func isChanClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// shutdownMount unmounts the filesystem when ctx is cancelled, so that fuse_main returns. Applications
// get shutdownTimeout in total, or until ForceShutdownDone(ctx) closes, to finish with the mount:
//   - An idle mountpoint is unmounted right away, and a busy one, where applications keep files open,
//     once they close them. The kernel then ends the FUSE connection, and fuse_main returns once the
//     callbacks in flight finish.
//   - Another mount of the filesystem, such as a bind mount or a copy in a container's mount
//     namespace, keeps the connection after the unmount, and so do files open in a mountpoint that
//     was unmounted outside blobfuse2. shutdownMount waits for them to go away.
//
// When the time is up, endSession ends the FUSE session; callbacks in flight still finish.
//
// With fusectl, shutdownMount finds the FUSE connection of the mount (conn). It tells from it whether
// the connection has ended, unmounts the mountpoint by path only while the filesystem is on top there,
// and ends a connection that something else keeps.
func (lf *Libfuse) shutdownMount(ctx context.Context, fuseDone <-chan struct{}) {
	// The kernel sends no FUSE_DESTROY to a regular FUSE mount, so when the FUSE loop ends, libfuse
	// frees the state that the sweeper's invalidations use before it calls libfuse_destroy.
	lf.stopKernelListCacheTracker()

	var conn fuseConnection
	defer func() {
		if conn != nil {
			conn.close()
		}
	}()

	deadline := time.Now().Add(lf.effectiveShutdownTimeout())
	for {
		// Nothing can be unmounted or ended before libfuse has mounted the filesystem.
		if !lf.waitForMountReady(fuseDone) {
			return
		}
		if conn == nil {
			var err error
			if conn, err = lf.openConnection(lf.mountPath); err != nil {
				conn = nil
				log.Debug("Libfuse::shutdownMount : No fusectl files for the FUSE connection of %s [%v]", lf.mountPath, err)
			}
		}
		done, unmounted := lf.unmountGracefully(ctx, fuseDone, conn, deadline)
		if done || lf.endSession(fuseDone, conn, unmounted) {
			return
		}
		log.Info("Libfuse::shutdownMount : libfuse has not mounted %s yet; retrying", lf.mountPath)
	}
}

// isMountReady reports whether libfuse_init has run. A Libfuse without mountReady counts as ready.
func (lf *Libfuse) isMountReady() bool {
	return lf.mountReady == nil || isChanClosed(lf.mountReady)
}

// waitForMountReady waits until libfuse_init has run, which follows the mount within milliseconds, or
// for up to mountReadyWait, as an extension may not call it. It returns false once fuse_main has
// returned.
func (lf *Libfuse) waitForMountReady(fuseDone <-chan struct{}) bool {
	if !lf.isMountReady() {
		timer := time.NewTimer(lf.effectiveMountReadyWait())
		defer timer.Stop()
		select {
		case <-lf.mountReady:
		case <-timer.C:
		case <-fuseDone:
		}
	}
	return !isChanClosed(fuseDone)
}

// unmountGracefully unmounts the mountpoint, retrying while it is busy, and waits for fuse_main to
// return, until the deadline or a forced shutdown. It returns whether fuse_main has returned, and
// whether the filesystem is no longer mounted at the mountpoint.
func (lf *Libfuse) unmountGracefully(ctx context.Context, fuseDone <-chan struct{}, conn fuseConnection,
	deadline time.Time) (done, unmounted bool) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ticker := time.NewTicker(lf.effectiveShutdownPoll())
	defer ticker.Stop()

	busy := false
	for {
		if !unmounted {
			if conn != nil && !conn.mounted() {
				// Unmounting the mountpoint by path now would unmount whatever is mounted there instead.
				unmounted = true
				log.Warn("Libfuse::shutdownMount : %s was unmounted outside blobfuse2; waiting for the files open in it to close", lf.mountPath)
			} else if err := lf.unmount(lf.mountPath, false); err == nil {
				unmounted = true
				log.Info("Libfuse::shutdownMount : Unmounted %s", lf.mountPath)
			} else if !errors.Is(err, syscall.EBUSY) {
				log.Err("Libfuse::shutdownMount : Failed to unmount %s [%v]", lf.mountPath, err)
				return false, false
			} else if !busy {
				busy = true
				log.Warn("Libfuse::shutdownMount : %s is busy (%d open handles); waiting up to %v for applications to close their files",
					lf.mountPath, countOpenHandles(), lf.effectiveShutdownTimeout())
			}
		}
		// The kernel ends the connection once nothing uses the filesystem, and fuse_main then returns
		// once the callbacks in flight finish.
		if unmounted && conn != nil {
			if alive, _ := conn.state(); !alive {
				<-fuseDone
				return true, true
			}
		}

		select {
		case <-fuseDone:
			return true, unmounted
		case <-common.ForceShutdownDone(ctx):
			log.Warn("Libfuse::shutdownMount : Forced shutdown of %s requested", lf.mountPath)
			return false, unmounted
		case <-timer.C:
			log.Warn("Libfuse::shutdownMount : %s is still in use after %v", lf.mountPath, lf.effectiveShutdownTimeout())
			return false, unmounted
		case <-ticker.C:
		}
	}
}

// endSession ends the FUSE session, so that fuse_main returns, once the graceful shutdown ran out of
// time. Callbacks in flight still finish, as libfuse waits for its worker threads. It returns false
// if there is neither a FUSE session nor a mount yet.
//
// It asks the FUSE loop to exit. Before libfuse 3.18, the loop sees that only when it receives a
// request, so while the filesystem is mounted at the mountpoint, endSession sends it requests there;
// libfuse then ends the connection and unmounts the mountpoint. Otherwise it waits for the
// connection to end, see waitForConnectionEnd.
func (lf *Libfuse) endSession(fuseDone <-chan struct{}, conn fuseConnection, unmounted bool) bool {
	ready := lf.isMountReady()
	exited := lf.exitLoop()
	mounted := !unmounted && (conn == nil || conn.mounted())
	if !exited && mounted {
		// No FUSE session, as libfuse_init hasn't run: detach the mountpoint, so that the kernel ends
		// the connection once nothing uses the filesystem.
		if err := lf.unmount(lf.mountPath, true); err == nil {
			mounted = false
		} else if !ready {
			return false
		}
	}

	lf.forcedShutdown.Store(true)
	if exited {
		log.Warn("Libfuse::shutdownMount : Requested FUSE session exit on %s", lf.mountPath)
	}
	if exited && mounted {
		lf.wakeLoop(fuseDone, conn)
	} else {
		lf.waitForConnectionEnd(fuseDone, conn, exited)
	}
	return true
}

// wakeLoop sends the FUSE loop a request through the mountpoint every 10ms until fuse_main returns.
// Each wakes a worker thread, which then sees the exit request, or ends as a surplus idle thread. If
// the filesystem is no longer mounted there, it waits for the connection to end instead.
func (lf *Libfuse) wakeLoop(fuseDone <-chan struct{}, conn fuseConnection) {
	probes := time.NewTicker(10 * time.Millisecond)
	defer probes.Stop()
	checks := time.NewTicker(lf.effectiveShutdownPoll())
	defer checks.Stop()
	for {
		// Returns once a worker has served it, or once the connection has ended.
		lf.probeMount(lf.mountPath)
		select {
		case <-fuseDone:
			return
		case <-checks.C:
			if conn != nil && !conn.mounted() {
				lf.waitForConnectionEnd(fuseDone, conn, true)
				return
			}
		case <-probes.C:
		}
	}
}

// waitForConnectionEnd waits for fuse_main to return while the mountpoint doesn't reach the FUSE loop,
// as another mount of the filesystem, or a file open in it, keeps the connection. Their requests make
// the loop see the exit request. With fusectl, it aborts the connection once none of its requests
// waits for a reply, which ends the loop with every libfuse version, without failing requests in
// flight. Without fusectl, it can only repeat the exit request, as libfuse_init may not have run yet:
// that ends the loop on libfuse 3.18 and later, and at its next request before.
func (lf *Libfuse) waitForConnectionEnd(fuseDone <-chan struct{}, conn fuseConnection, exited bool) {
	ticker := time.NewTicker(lf.effectiveShutdownPoll())
	defer ticker.Stop()
	for {
		if !exited {
			exited = lf.exitLoop()
		}
		if conn != nil {
			alive, waiting := conn.state()
			if !alive {
				// fuse_main returns once the callbacks in flight finish.
				<-fuseDone
				return
			}
			if waiting == 0 {
				log.Warn("Libfuse::shutdownMount : Ending the FUSE connection of %s, which another mount of it, or a file open in it, still uses",
					lf.mountPath)
				if err := conn.abort(); err != nil {
					log.Err("Libfuse::shutdownMount : Failed to abort the FUSE connection of %s [%v]", lf.mountPath, err)
				}
				<-fuseDone
				return
			}
		}
		select {
		case <-fuseDone:
			return
		case <-ticker.C:
		}
	}
}

// cleanupRemainingHandles closes local file descriptors and removes handlemap entries that
// never received FUSE_RELEASE because shutdownMount ended the FUSE session, see endSession.
// Unclosed handles are intentionally not uploaded to avoid overwriting blobs with partial data.
func (lf *Libfuse) cleanupRemainingHandles() {
	handlemap.GetHandles().Range(func(key, val any) bool {
		h, ok := val.(*handlemap.Handle)
		if ok && h != nil {
			if _, isDir := h.GetValue(dirCacheKey); isDir {
				log.Debug("Libfuse::cleanupRemainingHandles : Removing unclosed directory handle %d (%s) after forced shutdown",
					h.ID, h.Path)
			} else {
				log.Warn("Libfuse::cleanupRemainingHandles : Closing unclosed file handle %d (%s) after forced shutdown; unflushed writes on unclosed handles are not uploaded",
					h.ID, h.Path)
				if f := h.GetFileObject(); f != nil {
					_ = f.Close()
				}
			}
		}
		handlemap.Delete(key.(handlemap.HandleID))
		return true
	})
}

// Validate : Validate available config and convert them if required
func (lf *Libfuse) Validate(opt *LibfuseOptions) error {
	lf.mountPath = opt.mountPath
	lf.readOnly = opt.readOnly
	lf.traceEnable = opt.EnableFuseTrace
	lf.allowOther = opt.allowOther
	lf.allowRoot = opt.allowRoot
	lf.extensionPath = opt.ExtensionPath
	lf.disableWritebackCache = opt.DisableWritebackCache
	lf.ignoreOpenFlags = opt.IgnoreOpenFlags
	lf.nonEmptyMount = opt.nonEmptyMount
	lf.directIO = opt.DirectIO
	lf.ownerGID = opt.Gid
	lf.ownerUID = opt.Uid
	lf.umask = opt.Umask
	if config.IsSet(compName + ".kernel-list-cache-expiration-sec") {
		lf.kernelListCacheTtlInSec = opt.KernelListCacheTtlInSec
	} else {
		lf.kernelListCacheTtlInSec = defaultKernelListCacheTtlInSec
	}

	// With FUSE writeback caching on read-write mounts, Linux can retain its size,
	// mtime, and ctime even when Blobfuse2 returns refreshed attributes. Direct I/O
	// disables writeback and sets libfuse timeouts to zero, leaving
	// attr_cache.timeout-sec as the configurable attribute TTL.
	// See https://github.com/torvalds/linux/blob/3d6d817622b0a9721e3cc404df3469171582be13/fs/fuse/inode.c#L326
	if lf.disableKernelCache {
		opt.DirectIO = true
		lf.directIO = true
		log.Crit("Libfuse::Validate : Kernel cache disabled, setting direct-io mode in fuse")
	}

	if opt.allowOther {
		lf.dirPermission = uint(common.DefaultAllowOtherPermissionBits)
		lf.filePermission = uint(common.DefaultAllowOtherPermissionBits)
	} else {
		if opt.DefaultPermission != 0 {
			lf.dirPermission = uint(opt.DefaultPermission)
			lf.filePermission = uint(opt.DefaultPermission)
		} else {
			lf.dirPermission = uint(common.DefaultDirectoryPermissionBits)
			lf.filePermission = uint(common.DefaultFilePermissionBits)
		}
	}

	if config.IsSet(compName+".entry-expiration-sec") || config.IsSet("lfuse.entry-expiration-sec") {
		lf.entryExpiration = opt.EntryExpiration
	} else {
		lf.entryExpiration = defaultEntryExpiration
	}

	if config.IsSet(compName+".attribute-expiration-sec") || config.IsSet("lfuse.attribute-expiration-sec") {
		lf.attributeExpiration = opt.AttributeExpiration
	} else {
		lf.attributeExpiration = defaultAttrExpiration
	}

	if config.IsSet(compName+".negative-entry-expiration-sec") || config.IsSet("lfuse.negative-entry-expiration-sec") {
		lf.negativeTimeout = opt.NegativeEntryExpiration
	} else {
		lf.negativeTimeout = defaultNegativeEntryExpiration
	}

	if lf.directIO {
		lf.negativeTimeout = 0
		lf.attributeExpiration = 0
		lf.entryExpiration = 0
		lf.kernelListCacheTtlInSec = 0

		log.Crit("Libfuse::Validate : DirectIO enabled, setting fuse timeouts to 0")
	}

	if !config.IsSet(compName+".uid") && !config.IsSet(compName+".gid") && !config.IsSet("lfuse.uid") && !config.IsSet("lfuse.gid") {
		uid, gid, err := getCurrentUser()
		if err != nil {
			// Not worth failing the mount over, the process runs as the current user anyway
			uid, gid = uint32(os.Getuid()), uint32(os.Getgid())
			log.Warn("Libfuse::Validate : unable to obtain current user info, using uid %d and gid %d of the process [%s]", uid, gid, err.Error())
		}
		lf.ownerUID, lf.ownerGID = uid, gid
	}

	if config.IsSet(compName + ".max-fuse-threads") {
		lf.maxFuseThreads = opt.MaxFuseThreads
	} else {
		lf.maxFuseThreads = defaultMaxFuseThreads
	}
	if lf.maxFuseThreads < 1 || lf.maxFuseThreads > maxFuseThreadsLimit {
		return fmt.Errorf("max-fuse-threads must be between 1 and %d, not %d", maxFuseThreadsLimit, lf.maxFuseThreads)
	}
	lf.workerCap = workerCapSupported()
	lf.maxBackground = backgroundLimit(lf.maxFuseThreads, lf.workerCap)

	log.Info("Libfuse::Validate : UID %v, GID %v", lf.ownerUID, lf.ownerGID)

	return nil
}

func (lf *Libfuse) GenConfig() string {
	log.Info("Libfuse::GenConfig : config generation started")

	// If DirectIO is enabled, override expiration values
	directIO := false
	_ = config.UnmarshalKey("direct-io", &directIO)

	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%s:", lf.Name())

	timeout := defaultEntryExpiration
	if directIO {
		timeout = 0
		sb.WriteString("\n  direct-io: true")
	}

	fmt.Fprintf(&sb, "\n  attribute-expiration-sec: %v", timeout)
	fmt.Fprintf(&sb, "\n  entry-expiration-sec: %v", timeout)
	fmt.Fprintf(&sb, "\n  negative-entry-expiration-sec: %v", timeout)

	return sb.String()
}

// Configure : Pipeline will call this method after constructor so that you can read config and initialize yourself
//
//	Return failure if any config is not valid to exit the process
func (lf *Libfuse) Configure(_ bool) error {
	log.Trace("Libfuse::Configure : %s", lf.Name())
	// >> If you do not need any config parameters remove below code and return nil
	conf := LibfuseOptions{IgnoreOpenFlags: true}
	err := config.UnmarshalKey(lf.Name(), &conf)
	if err != nil {
		log.Err("Libfuse::Configure : config error [invalid config attributes]")
		return fmt.Errorf("config error in %s [invalid config attributes]", lf.Name())
	}

	err = config.UnmarshalKey("lfuse", &conf)
	if err != nil {
		log.Err("Libfuse::Configure : config error [invalid config attributes: %s]", err.Error())
		return fmt.Errorf("config error in lfuse [invalid config attributes]")
	}
	// Extract values from 'conf' and store them as you wish here

	err = config.UnmarshalKey("mount-path", &conf.mountPath)
	if err != nil {
		log.Err("Libfuse::Configure : config error [unable to obtain mount-path]")
		return err
	}
	err = config.UnmarshalKey("read-only", &conf.readOnly)
	if err != nil {
		log.Err("Libfuse::Configure : config error [unable to obtain read-only]")
		return err
	}

	err = config.UnmarshalKey("allow-other", &conf.allowOther)
	if err != nil {
		log.Err("Libfuse::Configure : config error [unable to obtain allow-other]")
		return err
	}

	err = config.UnmarshalKey("allow-root", &conf.allowRoot)
	if err != nil {
		log.Err("Libfuse::Configure : config error [unable to obtain allow-root]")
		return err
	}

	err = config.UnmarshalKey("nonempty", &conf.nonEmptyMount)
	if err != nil {
		log.Err("Libfuse::Configure : config error [unable to obtain nonempty]")
		return err
	}

	_ = config.UnmarshalKey("disable-kernel-cache", &lf.disableKernelCache)

	err = lf.Validate(&conf)
	if err != nil {
		log.Err("Libfuse::Configure : config error [invalid config settings]")
		return fmt.Errorf("%s config error %s", lf.Name(), err.Error())
	}

	// Disable libfuse logs if the mount is not running in foreground.
	// Currently as of 01-05-2025, we emit the libfuse logs only to the stdout.
	if !common.ForegroundMount {
		lf.traceEnable = false
	}

	log.Crit("Libfuse::Configure : read-only %t, allow-other %t, allow-root %t, default-perm %d, entry-timeout %d, attr-time %d, negative-timeout %d, ignore-open-flags %t, nonempty %t, direct_io %t, max-fuse-threads %d, worker-threads-capped %t, max_background %d, fuse-trace %t, extension %s, disable-writeback-cache %t, dirPermission %v, mountPath %v, umask %v, disableKernelCache %v, kernelListCacheExpirationSec %v",
		lf.readOnly, lf.allowOther, lf.allowRoot, lf.filePermission, lf.entryExpiration, lf.attributeExpiration, lf.negativeTimeout, lf.ignoreOpenFlags, lf.nonEmptyMount, lf.directIO, lf.maxFuseThreads, lf.workerCap, lf.maxBackground, lf.traceEnable, lf.extensionPath, lf.disableWritebackCache, lf.dirPermission, lf.mountPath, lf.umask, lf.disableKernelCache, lf.kernelListCacheTtlInSec)

	return nil
}

// ------------------------- Factory -------------------------------------------

// Pipeline will call this method to create your object, initialize your variables here
// << DO NOT DELETE ANY AUTO GENERATED CODE HERE >>
func NewLibfuseComponent() internal.Component {
	comp := &Libfuse{}
	comp.SetName(compName)
	return comp
}

// On init register this component to pipeline and supply your constructor
func init() {
	internal.AddComponent(compName, NewLibfuseComponent)

	attrTimeoutFlag := config.AddUint32Flag("attr-timeout", 0, " The attribute timeout in seconds")
	config.BindPFlag(compName+".attribute-expiration-sec", attrTimeoutFlag)

	entryTimeoutFlag := config.AddUint32Flag("entry-timeout", 0, "The entry timeout in seconds.")
	config.BindPFlag(compName+".entry-expiration-sec", entryTimeoutFlag)

	negativeTimeoutFlag := config.AddUint32Flag("negative-timeout", 0, "The negative entry timeout in seconds.")
	config.BindPFlag(compName+".negative-entry-expiration-sec", negativeTimeoutFlag)

	allowOther := config.AddBoolFlag("allow-other", false, "Allow other users to access this mount point.")
	config.BindPFlag("allow-other", allowOther)

	disableWritebackCache := config.AddBoolFlag("disable-writeback-cache", false, "Disallow libfuse to buffer write requests if you must strictly open files in O_WRONLY or O_APPEND mode.")
	config.BindPFlag(compName+".disable-writeback-cache", disableWritebackCache)

	debug := config.AddBoolPFlag("d", false, "Mount with foreground and FUSE logs on.")
	config.BindPFlag(compName+".fuse-trace", debug)
	debug.Hidden = true

	ignoreOpenFlags := config.AddBoolFlag("ignore-open-flags", true, "Ignore unsupported open flags (APPEND, WRONLY) by blobfuse when writeback caching is enabled.")
	config.BindPFlag(compName+".ignore-open-flags", ignoreOpenFlags)

	kernelListCacheTtl := config.AddUint32Flag("kernel-list-cache-timeout", 0, "Enable kernel caching of directory listings and set TTL in seconds (fuse3 only; requires libfuse 3.16.1+ and Linux 5.1+). 0 = disabled.")
	config.BindPFlag(compName+".kernel-list-cache-expiration-sec", kernelListCacheTtl)

	maxFuseThreadsFlag := config.AddUint32Flag("max-fuse-threads", defaultMaxFuseThreads, "Maximum number of libfuse threads serving requests (libfuse 3.12+). With older libfuse and fuse2, the maximum number of background requests.")
	config.BindPFlag(compName+".max-fuse-threads", maxFuseThreadsFlag)
}
