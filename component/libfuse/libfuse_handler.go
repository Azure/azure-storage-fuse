//go:build !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

// CFLAGS: compile time flags -D object file creation. D= Define
// LFLAGS: loader flags link library -l binary file. l=link -ldl is for the extension to dynamically link

// #cgo CFLAGS: -DFUSE_USE_VERSION=39 -D_FILE_OFFSET_BITS=64
// #cgo LDFLAGS: -lfuse3 -ldl
// #include "libfuse_wrapper.h"
// #include "extension_handler.h"
// #include <stdint.h>
// #include <sys/types.h>
import "C" //nolint

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"syscall"
	"unsafe"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

/*
File handles

libfuse keeps an integer file handle (fi.fh) for each open file and directory, and passes it back with every request
on it. C memory must not hold Go pointers, so these file handles refer to the handles in handlemap by their ID:
  - fi.fh of a directory is the handlemap.HandleID of its handle, see libfuse_opendir
  - fi.fh of a file points to a native object that holds the handlemap.HandleID of its handle, see newFileHandle
*/

// trimFusePath trims the leading "/" that libfuse prepends to every path
func trimFusePath(path *C.char) string {
	if path == nil {
		return ""
	}
	str := C.GoString(path)
	if str != "" {
		return str[1:]
	}
	return str
}

// convertConfig converts the config options from Go to C
func (lf *Libfuse) convertConfig() *C.fuse_options_t {
	opts := &C.fuse_options_t{}

	// Note: C strings are allocated in the heap using malloc. Call C.free when string is no longer needed.
	opts.mount_path = C.CString(lf.mountPath)
	opts.uid = C.uid_t(lf.ownerUID)
	opts.gid = C.gid_t(lf.ownerGID)
	opts.permissions = C.uint(lf.filePermission)
	opts.entry_expiry = C.int(lf.entryExpiration)
	opts.attr_expiry = C.int(lf.attributeExpiration)
	opts.negative_expiry = C.int(lf.negativeTimeout)
	opts.readonly = C.bool(lf.readOnly)
	opts.allow_other = C.bool(lf.allowOther)
	opts.allow_root = C.bool(lf.allowRoot)
	opts.trace_enable = C.bool(lf.traceEnable)
	opts.umask = C.int(lf.umask)

	return opts
}

// initFuse initializes the fuse library by registering callbacks, parsing arguments and mounting the directory
func (lf *Libfuse) initFuse() error {
	log.Trace("Libfuse::initFuse : Initializing FUSE3")

	operations := C.fuse_operations_t{}

	if lf.extensionPath != "" {
		log.Trace("Libfuse::InitFuse : Going for extension mounting [%s]", lf.extensionPath)

		// User has given an extension so we need to register it to fuse
		//  and then register ourself to it
		extensionPath := C.CString(lf.extensionPath)
		defer C.free(unsafe.Pointer(extensionPath))

		// Load the library
		errc := C.load_library(extensionPath)
		if errc != 0 {
			log.Err("Libfuse::InitFuse : Failed to load extension err code %d", errc)
			return errors.New("failed to load extension")
		}
		log.Trace("Libfuse::InitFuse : Extension loaded")

		// Get extension callback table
		errc = C.get_extension_callbacks(&operations)
		if errc != 0 {
			C.unload_library()
			log.Err("Libfuse::InitFuse : Failed to get callback table from extension. error code %d", errc)
			return errors.New("failed to get callback table from extension")
		}
		log.Trace("Libfuse::InitFuse : Extension callback retrieved")

		// Get our callback table
		ourOperations := C.fuse_operations_t{}
		C.populate_callbacks(&ourOperations)

		// Send our callback table to the extension
		errc = C.register_callback_to_extension(&ourOperations)
		if errc != 0 {
			C.unload_library()
			log.Err("Libfuse::InitFuse : Failed to register callback table to extension. error code %d", errc)
			return errors.New("failed to register callback table to extension")
		}
		log.Trace("Libfuse::InitFuse : Callbacks registered to extension")
	} else {
		// Populate our methods to be registered to libfuse
		log.Trace("Libfuse::initFuse : Registering fuse callbacks")
		C.populate_callbacks(&operations)
	}

	log.Trace("Libfuse::initFuse : Populating fuse arguments")
	opts := lf.convertConfig()
	var args C.fuse_args_t
	ret := populateFuseArgs(opts, &args)
	// fuse_opt_add_arg copies the arguments, so the mount path is not needed anymore
	C.free(unsafe.Pointer(opts.mount_path))
	defer C.fuse_opt_free_args(&args)
	if ret != 0 {
		log.Err("Libfuse::initFuse : Failed to parse fuse arguments")
		return errors.New("failed to parse fuse arguments")
	}
	C.set_root_uid_gid(opts.uid, opts.gid)

	if lf.workerCap {
		// Upstream libfuse 3.12.0 to 3.14.0 ignore max_threads, and the version does not tell whether a distribution
		// added the fix (see "Worker threads" in libfuse.go), so this is the limit requested, not necessarily the one used
		log.Info("Libfuse::initFuse : Mounting with fuse3 library %s, requested worker thread limit %d", libfuseVersion(), lf.maxFuseThreads)
	} else {
		log.Info("Libfuse::initFuse : Mounting with fuse3 library %s, which starts worker threads on demand", libfuseVersion())
	}
	ret = C.start_fuse(&args, &operations)
	if ret != 0 {
		log.Err("Libfuse::initFuse : failed to mount fuse")
		return errors.New("failed to mount fuse")
	}

	return nil
}

// workerCapSupported reports whether the loaded libfuse caps its worker threads and accepts "-o max_threads", which
// populateFuseArgs sets to max-fuse-threads: libfuse 3.12 and later do. See "Worker threads" in libfuse.go.
func workerCapSupported() bool {
	return libfuseVersionAtLeast(libfuseVersion(), 3, 12, 0)
}

// libfuseVersion returns the version of the loaded libfuse, such as 3.14.0
func libfuseVersion() string {
	return C.GoString(C.fuse_pkgversion())
}

// libfuseVersionAtLeast reports whether version, the version of a libfuse such as 3.14.0, is major.minor.patch or
// newer. It reports false for a version it cannot parse, so that blobfuse2 then uses no option of newer libfuse.
func libfuseVersionAtLeast(version string, major, minor, patch int) bool {
	var v [3]int
	if n, _ := fmt.Sscanf(version, "%d.%d.%d", &v[0], &v[1], &v[2]); n < 2 {
		return false
	}
	return slices.Compare(v[:], []int{major, minor, patch}) >= 0
}

// populateFuseArgs adds the libfuse arguments for start_fuse to args. It returns the error of fuse_opt_add_arg if an
// argument cannot be added, and 0 otherwise.
func populateFuseArgs(opts *C.fuse_options_t, args *C.fuse_args_t) C.int {
	log.Trace("Libfuse::populateFuseArgs")

	options := fmt.Sprintf("entry_timeout=%d,attr_timeout=%d,negative_timeout=%d",
		opts.entry_expiry,
		opts.attr_expiry,
		opts.negative_expiry)

	if opts.allow_other {
		options += ",allow_other"
	}

	if opts.allow_root {
		options += ",allow_root"
	}

	if opts.readonly {
		options += ",ro"
	}

	if opts.umask != 0 {
		options += fmt.Sprintf(",umask=%04d", opts.umask)
	}

	options += ",max_read=1048576"

	if !fuseFS.directIO {
		options += ",kernel_cache"
	}

	// Older libfuse rejects max_threads as an unknown option, see "Worker threads" in libfuse.go
	if fuseFS.workerCap {
		options += fmt.Sprintf(",max_threads=%d", fuseFS.maxFuseThreads)
	}

	// Why we pass -f
	// CGo is not very good with handling forks - so if the user wants to run blobfuse in the
	// background we fork on mount in GO (mount.go) and we just always force libfuse to mount in foreground
	arguments := []string{"blobfuse2",
		C.GoString(opts.mount_path),
		"-o", options,
		"-f", "-ofsname=blobfuse2"}

	if opts.trace_enable {
		arguments = append(arguments, "-d")
	}

	for _, a := range arguments {
		log.Debug("Libfuse::populateFuseArgs : opts : %s", a)
		arg := C.CString(a)
		err := C.fuse_opt_add_arg(args, arg)
		C.free(unsafe.Pointer(arg))
		if err != 0 {
			return err
		}
	}

	return 0
}

// destroyFuse is a no-op
func (lf *Libfuse) destroyFuse() error {
	log.Trace("Libfuse::destroyFuse : Destroying FUSE")
	return nil
}

func (lf *Libfuse) configureWritebackCache(conn *C.fuse_conn_info_t) {
	// Read-only mounts have no writes to buffer and must accept refreshed file sizes.
	if lf.readOnly {
		conn.want &^= C.FUSE_CAP_WRITEBACK_CACHE
	} else if !lf.directIO && !lf.disableWritebackCache && conn.capable&C.FUSE_CAP_WRITEBACK_CACHE != 0 {
		// The kernel can issue reads for partial-page writes, even on O_WRONLY files.
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_WRITEBACK_CACHE")
		conn.want |= C.FUSE_CAP_WRITEBACK_CACHE
	}
}

//export libfuse_init
func libfuse_init(conn *C.fuse_conn_info_t, cfg *C.fuse_config_t) (res unsafe.Pointer) {
	log.Trace("Libfuse::libfuse_init : init (max_read: %v, max_write: %v, max_readahead: %v)", conn.max_read, conn.max_write, conn.max_readahead)

	log.Info("Libfuse::NotifyMountToParent : Notifying parent for successful mount")
	if err := common.NotifyMountToParent(); err != nil {
		log.Err("Libfuse::NotifyMountToParent : Failed to notify parent, error: [%v]", err)
	}

	C.set_root_mtime()

	log.Info("Libfuse::libfuse_init : Kernel FUSE version: %d.%d, Kernel Caps : 0x%x", conn.proto_major, conn.proto_minor, conn.capable)

	// Capture fuse instance pointer for later use in kernel list cache invalidation
	C.set_fuse_ptr(C.fuse_get_context().fuse)

	if fuseFS.kernelListCacheTtlInSec > 0 {
		kernelListCacheSupport := C.kernel_supports_dir_cache(conn)
		kernelListCacheSupported := true
		if kernelListCacheSupport < 0 {
			if kernelListCacheSupport == -2 {
				log.Warn("Libfuse::libfuse_init : Loaded libfuse runtime does not forward cache_readdir through the high-level API (requires libfuse 3.16.1+), disabling kernel-list-cache")
			} else {
				log.Warn("Libfuse::libfuse_init : blobfuse2 was built against libfuse headers without cache_readdir (requires libfuse 3.5+), disabling kernel-list-cache")
			}
			kernelListCacheSupported = false
		} else if kernelListCacheSupport == 0 {
			log.Warn("Libfuse::libfuse_init : Kernel fuse proto %d.%d does not support FOPEN_CACHE_DIR (requires 7.28 / Linux 5.1+), disabling kernel-list-cache",
				conn.proto_major, conn.proto_minor)
			kernelListCacheSupported = false
		}

		if kernelListCacheSupported {
			log.Info("Libfuse::libfuse_init : Kernel supports FOPEN_CACHE_DIR (fuse proto %d.%d), kernel-list-cache enabled with timeout %d sec",
				conn.proto_major, conn.proto_minor, fuseFS.kernelListCacheTtlInSec)
		} else {
			fuseFS.kernelListCacheTtlInSec = 0
			if fuseFS.kernelListCacheTracker != nil {
				fuseFS.kernelListCacheTracker.stop()
				fuseFS.kernelListCacheTracker = nil
			}
		}
	}

	// Populate connection information
	// conn.want |= C.FUSE_CAP_NO_OPENDIR_SUPPORT

	// Allow fuse to perform parallel operations on a directory
	if (conn.capable & C.FUSE_CAP_PARALLEL_DIROPS) != 0 {
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_PARALLEL_DIROPS")
		conn.want |= C.FUSE_CAP_PARALLEL_DIROPS
	}

	// Kernel shall invalidate the data in page cache if file size of LMT changes
	if (conn.capable & C.FUSE_CAP_AUTO_INVAL_DATA) != 0 {
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_AUTO_INVAL_DATA")
		conn.want |= C.FUSE_CAP_AUTO_INVAL_DATA
	}

	// Enable read-dir plus where attributes of each file are returned back
	// in the list call itself and fuse does not need to fire getAttr after list
	if (conn.capable & C.FUSE_CAP_READDIRPLUS) != 0 {
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_READDIRPLUS")
		conn.want |= C.FUSE_CAP_READDIRPLUS
	}

	// Allow fuse to read a file in parallel on different offsets
	if (conn.capable & C.FUSE_CAP_ASYNC_READ) != 0 {
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_ASYNC_READ")
		conn.want |= C.FUSE_CAP_ASYNC_READ
	}

	if (conn.capable & C.FUSE_CAP_SPLICE_WRITE) != 0 {
		// While writing to fuse device let libfuse collate the data and write big chunks
		log.Info("Libfuse::libfuse_init : Enable Capability : FUSE_CAP_SPLICE_WRITE")
		conn.want |= C.FUSE_CAP_SPLICE_WRITE
	}

	fuseFS.configureWritebackCache(conn)

	// Most background requests (readahead, writeback, async direct I/O) in flight, see backgroundLimit
	conn.max_background = C.uint(fuseFS.maxBackground)

	// While reading a file let kernel do readahed for better perf
	conn.max_readahead = (4 * 1024 * 1024)
	conn.max_read = (1 * 1024 * 1024)

	// RHEL still has 3.3 fuse version and it does not allow max_write beyond 128K
	// Setting this value to 1 MB will fail the mount.
	fuseMinor := common.GetFuseMinorVersion()
	if fuseMinor > 4 {
		log.Info("Libfuse::libfuse_init : Setting 1MB max_write for fuse minor %v", fuseMinor)
		conn.max_write = (1 * 1024 * 1024)
	} else {
		log.Info("Libfuse::libfuse_init : Ignoring max_write for fuse minor %v", fuseMinor)
		conn.max_write = (128 * 1024)
	}

	// direct_io option is used to bypass the kernel cache. It disables the use of
	// page cache (file content cache) in the kernel for the filesystem.
	if fuseFS.directIO {
		cfg.direct_io = C.int(1)
	}

	log.Info("Libfuse::libfuse_init : want: 0x%x, max_read: %d, max_write: %d, max_readahead: %d, max_background: %d",
		conn.want, conn.max_read, conn.max_write, conn.max_readahead, conn.max_background)

	return nil
}

//export libfuse_destroy
func libfuse_destroy(data unsafe.Pointer) {
	log.Trace("Libfuse::libfuse_destroy : destroy")
	// Stop the TTL sweeper goroutine before clearing g_fuse to eliminate the race
	// where the sweeper reads a non-nil g_fuse, then calls fuse_invalidate_path
	// after the FUSE instance has been freed.
	if fuseFS != nil && fuseFS.kernelListCacheTracker != nil {
		fuseFS.kernelListCacheTracker.stop()
		fuseFS.kernelListCacheTracker = nil
	}
	// Clear the fuse instance pointer so that any post-destroy call to
	// fuse_invalidate_path (e.g. from a stale pointer) safely returns -1
	// instead of dereferencing a freed libfuse struct.
	C.set_fuse_ptr(nil)
}

// fillStat fills stbuf with the attributes of a file or directory
func (lf *Libfuse) fillStat(attr *internal.ObjAttr, stbuf *C.stat_t) {
	stbuf.st_uid = C.uint(lf.ownerUID)
	stbuf.st_gid = C.uint(lf.ownerGID)
	stbuf.st_nlink = 1
	stbuf.st_size = C.off_t(attr.Size)

	// Populate mode
	// Backing storage implementation has support for mode.
	if !attr.IsModeDefault() {
		stbuf.st_mode = C.uint(attr.Mode)
	} else {
		if attr.IsDir() {
			stbuf.st_mode = C.uint(lf.dirPermission)
		} else {
			stbuf.st_mode = C.uint(lf.filePermission)
		}
	}

	if attr.IsDir() {
		stbuf.st_nlink = 2
		stbuf.st_size = 4096
		stbuf.st_mode |= C.S_IFDIR
	} else if attr.IsSymlink() {
		stbuf.st_mode |= C.S_IFLNK
	} else {
		stbuf.st_mode |= C.S_IFREG
	}

	stbuf.st_atim.tv_sec = C.int64_t(attr.Atime.Unix())
	stbuf.st_atim.tv_nsec = 0

	stbuf.st_ctim.tv_sec = C.int64_t(attr.Ctime.Unix())
	stbuf.st_ctim.tv_nsec = 0

	stbuf.st_mtim.tv_sec = C.int64_t(attr.Mtime.Unix())
	stbuf.st_mtim.tv_nsec = 0
}

// File System Operations
// Similar to well known UNIX file system operations
// Instead of returning an error in 'errno', return the negated error value (-errno) directly.
// Kernel will perform permission checking if `default_permissions` mount option was passed to `fuse_main()`
// otherwise, perform necessary permission checking

// libfuse_getattr gets file attributes
//
//export libfuse_getattr
func libfuse_getattr(path *C.char, stbuf *C.stat_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	// log.Trace("Libfuse::libfuse_getattr : %s", name)

	// Return the default configuration for the root
	if name == "" {
		return C.get_root_properties(stbuf)
	}

	// A name containing a backslash can never exist because Azure Storage treats '\' as '/'.
	if !common.IsValidObjectName(name) {
		return -C.ENOENT
	}

	// Desktop environments look for these files in the root of every mount, report them missing without a lookup
	if ignoreFiles[name] {
		return -C.ENOENT
	}

	// Get attributes
	attr, err := fuseFS.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
	if err != nil {
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES, syscall.EINVAL))
	}

	// Populate stat
	fuseFS.fillStat(attr, stbuf)
	return 0
}

// Directory Operations

// libfuse_mkdir creates a directory
//
//export libfuse_mkdir
func libfuse_mkdir(path *C.char, mode C.mode_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_mkdir : %s", name)

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_mkdir : invalid name %s", name)
		return -C.EINVAL
	}

	err := fuseFS.NextComponent().CreateDir(internal.CreateDirOptions{Name: name, Mode: fs.FileMode(mode)})
	if err != nil {
		log.Err("Libfuse::libfuse_mkdir : Failed to create %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.EACCES, syscall.EEXIST, syscall.ENAMETOOLONG))
	}

	libfuseStatsCollector.PushEvents(createDir, name, map[string]any{md: fs.FileMode(mode)})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, createDir, (int64)(1))

	return 0
}

// libfuse_opendir opens a handle to the given directory
//
//export libfuse_opendir
func libfuse_opendir(path *C.char, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_opendir : invalid name %s", name)
		return -C.EINVAL
	}
	if name != "" {
		name = name + "/"
	}

	handle := handlemap.NewHandle(name)
	handle.SetValue(dirCacheKey, &dirChildCache{})
	handlemap.Add(handle)
	fi.fh = C.uint64_t(handle.ID)

	log.Trace("Libfuse::libfuse_opendir : %s, handle: %d", name, handle.ID)

	if tracker := fuseFS.kernelListCacheTracker; tracker != nil {
		// FUSE_CAP_AUTO_INVAL_DATA (enabled by the kernel by default) causes the kernel
		// to compare the directory's mtime from GETATTR against the mtime it saw when it
		// cached the listing.  If the mtime has changed, the kernel discards the cached
		// readdir result and issues a fresh READDIRPLUS — bypassing cache_readdir entirely.
		// For our TTL-based caching to work, GETATTR must therefore always return a stable
		// (unchanging) mtime for every directory.  For root ("/") we achieve this by
		// recording the mount start time in g_root_mtime (libfuse_wrapper.h) and returning
		// it on every GETATTR call instead of the current wall-clock time.  The same
		// invariant must hold for all other directories: their mtime should not change
		// unless the directory contents have actually changed.
		if tracker.trackDir(name) {
			C.enable_dir_cache(fi)
			log.Debug("Libfuse::libfuse_opendir : kernel list cache hit for %s", name)
		} else {
			C.invalidate_and_enable_dir_cache(fi)
			log.Debug("Libfuse::libfuse_opendir : kernel list cache expired/new for %s, fetching fresh", name)
		}
	}

	return 0
}

// loadDirHandle returns the handle of the open directory that fi refers to, and the cache that readdir serves it
// from. found is false if fi does not refer to an open directory.
func loadDirHandle(fi *C.fuse_file_info_t) (handle *handlemap.Handle, cache *dirChildCache, found bool) {
	handle, found = handlemap.Load(handlemap.HandleID(fi.fh))
	if !found {
		return nil, nil, false
	}

	handle.RLock()
	val, _ := handle.GetValue(dirCacheKey)
	handle.RUnlock()

	cache, found = val.(*dirChildCache)
	return handle, cache, found
}

// libfuse_releasedir releases the handle of a directory
//
//export libfuse_releasedir
func libfuse_releasedir(path *C.char, fi *C.fuse_file_info_t) C.int {
	handle, found := handlemap.Load(handlemap.HandleID(fi.fh))
	if !found {
		log.Err("Libfuse::libfuse_releasedir : unknown handle %d", fi.fh)
		return -C.EBADF
	}

	log.Trace("Libfuse::libfuse_releasedir : %s, handle: %d", handle.Path, handle.ID)

	handle.Cleanup()
	handlemap.Delete(handle.ID)
	return 0
}

// libfuse_readdir reads a directory
//
//export libfuse_readdir
func libfuse_readdir(_ *C.char, buf unsafe.Pointer, filler C.fuse_fill_dir_t, off C.off_t, fi *C.fuse_file_info_t, flag C.fuse_readdir_flags_t) C.int {
	handle, cache, found := loadDirHandle(fi)
	if !found {
		log.Err("Libfuse::libfuse_readdir : unknown handle %d", fi.fh)
		return -C.EBADF
	}

	// TODO: fuse2 lists "." and ".." as well, investigate why that does not work with fuse3
	offset := uint64(off)
	entries, err := cache.entriesFrom(offset, func(token string, blockOffset uint64) ([]*internal.ObjAttr, string, error) {
		return fuseFS.NextComponent().StreamDir(internal.StreamDirOptions{
			Name:   handle.Path,
			Offset: blockOffset,
			Token:  token,
			Count:  common.MaxDirListCount,
		})
	})
	if err != nil {
		log.Err("Libfuse::libfuse_readdir : Path %s, handle: %d, offset %d. Error in retrieval %s", handle.Path, handle.ID, offset, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	var stbuf C.stat_t
	for i, entry := range entries {
		fuseFS.fillStat(entry, &stbuf)

		// Each entry carries the offset of the entry after it, where the next readdir continues
		name := C.CString(entry.Name)
		full := C.fill_dir_entry(filler, buf, name, &stbuf, C.off_t(offset+uint64(i)+1))
		C.free(unsafe.Pointer(name))
		if full != 0 {
			break
		}
	}

	return 0
}

// libfuse_rmdir deletes a directory, which must be empty.
//
//export libfuse_rmdir
func libfuse_rmdir(path *C.char) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_rmdir : %s", name)

	// IsDirEmpty cannot report EINVAL, so reject an invalid name before calling it.
	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_rmdir : invalid path %s", name)
		return -C.EINVAL
	}

	empty := fuseFS.NextComponent().IsDirEmpty(internal.IsDirEmptyOptions{Name: name})
	if !empty {
		return -C.ENOTEMPTY
	}

	err := fuseFS.NextComponent().DeleteDir(internal.DeleteDirOptions{Name: name})
	if err != nil {
		log.Err("Libfuse::libfuse_rmdir : Failed to delete %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT))
	}

	libfuseStatsCollector.PushEvents(deleteDir, name, nil)
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, deleteDir, (int64)(1))

	return 0
}

// File Operations
//
//export libfuse_statfs
func libfuse_statfs(path *C.char, buf *C.statvfs_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_statfs : %s", name)

	attr, populated, err := fuseFS.NextComponent().StatFs()
	if err != nil {
		log.Err("Libfuse::libfuse_statfs : Failed to get stats %s [%s]", name, err.Error())
		return -C.EIO
	}

	// if populated then we need to overwrite root attributes
	if populated {
		buf.f_bsize = C.ulong(attr.Bsize)
		buf.f_frsize = C.ulong(attr.Frsize)
		buf.f_blocks = C.fsblkcnt_t(attr.Blocks)
		buf.f_bavail = C.fsblkcnt_t(attr.Bavail)
		buf.f_bfree = C.fsblkcnt_t(attr.Bfree)
		buf.f_files = C.fsfilcnt_t(attr.Files)
		buf.f_ffree = C.fsfilcnt_t(attr.Ffree)
		buf.f_flag = C.ulong(attr.Flags)
		return 0
	}

	C.populate_statfs(path, buf)

	return 0
}

// newFileHandle hands libfuse the native object of a file that was just opened or created as its file handle (fi.fh),
// see native_file_io.h. Reads and writes of a file that is cached locally are served natively on the cached file's
// descriptor. Any other file gets descriptor 0, so its reads and writes go through the pipeline.
// The handle has to be in handlemap already. newFileHandle returns false if the native object cannot be allocated.
func newFileHandle(handle *handlemap.Handle, fi *C.fuse_file_info_t) bool {
	var fd C.uint64_t
	if handle.Cached() {
		fd = C.uint64_t(handle.UnixFD)
	}

	fobj := C.allocate_native_file_object(fd, C.uint64_t(handle.ID))
	if fobj == nil {
		return false
	}

	fi.fh = C.uint64_t(uintptr(unsafe.Pointer(fobj)))
	return true
}

// abandonFileHandle releases a file that was opened or created, but could not be handed to libfuse. libfuse does not
// release a file whose open failed.
// discardDirty prevents upload and requests cache invalidation for an unexposed truncation.
func abandonFileHandle(handle *handlemap.Handle, discardDirty bool) {
	if discardDirty {
		handle.Lock()
		handle.Flags.Clear(handlemap.HandleFlagDirty)
		handle.Flags.Set(handlemap.HandleFlagDiscard)
		handle.Unlock()
	}
	if err := fuseFS.NextComponent().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}); err != nil {
		log.Err("Libfuse::abandonFileHandle : error closing file %s, handle: %d [%s]", handle.Path, handle.ID, err.Error())
	}
	handlemap.Delete(handle.ID)
}

// loadFileHandle returns the native object and the handle of the open file that fi refers to, see newFileHandle.
// found is false if fi does not refer to an open file.
func loadFileHandle(fi *C.fuse_file_info_t) (fobj *C.file_handle_t, handle *handlemap.Handle, found bool) {
	if fi == nil || fi.fh == 0 {
		return nil, nil, false
	}

	fobj = C.get_native_file_object(fi)
	handle, found = handlemap.Load(handlemap.HandleID(fobj.obj))
	return fobj, handle, found
}

// libfuse_create creates a file with the specified mode and then opens it.
//
//export libfuse_create
func libfuse_create(path *C.char, mode C.mode_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_create : %s", name)

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_create : invalid name %s", name)
		return -C.EINVAL
	}

	handle, err := fuseFS.NextComponent().CreateFile(internal.CreateFileOptions{Name: name, Mode: fs.FileMode(mode)})
	if err != nil {
		// The file exists in storage although the kernel found none, for example because another client created it
		// after the lookup. Unless the caller asked for O_EXCL, open the existing file instead, as open(2) does.
		if errnoOf(err, syscall.EEXIST) == syscall.EEXIST && fi.flags&C.O_EXCL == 0 {
			log.Info("Libfuse::libfuse_create : %s exists, opening it", name)
			fi.flags &^= C.O_CREAT | C.O_NOCTTY
			return openFile(path, fi, true)
		}
		log.Err("Libfuse::libfuse_create : Failed to create %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.EEXIST, syscall.EACCES, syscall.EINVAL))
	}

	handlemap.Add(handle)
	if !newFileHandle(handle, fi) {
		log.Err("Libfuse::libfuse_create : Failed to allocate the file handle of %s", name)
		abandonFileHandle(handle, false)
		return -C.ENOMEM
	}
	log.Trace("Libfuse::libfuse_create : %s, handle %d", name, handle.ID)

	libfuseStatsCollector.PushEvents(createFile, name, map[string]any{md: fs.FileMode(mode)})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, createFile, (int64)(1))

	// increment open file handles count
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, openHandles, (int64)(1))

	return 0
}

// libfuse_open opens a file
//
//export libfuse_open
func libfuse_open(path *C.char, fi *C.fuse_file_info_t) C.int {
	return openFile(path, fi, false)
}

func openFile(path *C.char, fi *C.fuse_file_info_t, createFallback bool) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_open : %s", name)
	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_open : invalid name %s", name)
		return -C.EINVAL
	}
	// TODO: Should this sit behind a user option? What if we change something to support these in the future?
	// Mask out SYNC and DIRECT flags since write operation will fail
	if fi.flags&C.O_SYNC != 0 || fi.flags&C.__O_DIRECT != 0 {
		log.Info("Libfuse::libfuse_open : Reset flags for open %s, fi.flags: (%X)%s",
			name, fi.flags, common.PrettyOpenFlags(int(fi.flags)))
		// Blobfuse2 does not support the SYNC or DIRECT flag. If a user application passes this flag on to blobfuse2
		// and we open the file with this flag, subsequent write operations will fail with "Invalid argument" error.
		// Mask them out here in the open call so that write works.
		// Oracle RMAN is one such application that sends these flags during backup
		fi.flags = fi.flags &^ C.O_SYNC
		fi.flags = fi.flags &^ C.__O_DIRECT
	}
	if fuseFS.readOnly {
		// O_APPEND has no effect on reads but makes block_cache prepare for writes.
		if fi.flags&C.O_ACCMODE == C.O_RDONLY {
			fi.flags &^= C.O_APPEND
		}
	} else if !fuseFS.disableWritebackCache {
		if fi.flags&C.O_ACCMODE == C.O_WRONLY || fi.flags&C.O_APPEND != 0 {
			if fuseFS.ignoreOpenFlags {
				log.Warn("Libfuse::libfuse_open : Flags: (%X)%s not supported to open %s when write back cache is on. Ignoring unsupported flags.",
					fi.flags, common.PrettyOpenFlags(int(fi.flags)), name)
				// O_ACCMODE disables both RDONLY, WRONLY and RDWR flags
				fi.flags = fi.flags &^ (C.O_APPEND | C.O_ACCMODE)
				fi.flags = fi.flags | C.O_RDWR
			} else {
				log.Err("Libfuse::libfuse_open : Flags: (%X)%s not supported to open %s when write back cache is on. Pass --disable-writeback-cache=true or --ignore-open-flags=true via CLI",
					fi.flags, common.PrettyOpenFlags(int(fi.flags)), name)
				return -C.EINVAL
			}
		}
	}

	if createFallback {
		attr, err := fuseFS.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
		if err != nil || attr == nil {
			log.Err("Libfuse::libfuse_open : Failed to get attributes of %s after create [%v]", name, err)
			return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES, syscall.EINVAL))
		}
		if attr.IsDir() || attr.IsSymlink() {
			log.Err("Libfuse::libfuse_open : Cannot reopen non-regular file %s after create", name)
			return -C.EEXIST
		}
	}

	truncateOnCreate := createFallback && fi.flags&C.O_TRUNC != 0
	handle, err := fuseFS.NextComponent().OpenFile(
		internal.OpenFileOptions{
			Name:  name,
			Flags: int(fi.flags),
			Mode:  fs.FileMode(fuseFS.filePermission),
		})

	if err != nil {
		log.Err("Libfuse::libfuse_open : Failed to open %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	handlemap.Add(handle)
	if !newFileHandle(handle, fi) {
		log.Err("Libfuse::libfuse_open : Failed to allocate the file handle of %s", name)
		abandonFileHandle(handle, truncateOnCreate)
		return -C.ENOMEM
	}
	if truncateOnCreate {
		// Check the open first, but make truncation visible before libfuse's post-create GetAttr.
		err := fuseFS.NextComponent().TruncateFile(internal.TruncateFileOptions{Name: name, OldSize: -1, NewSize: 0})
		if err != nil {
			log.Err("Libfuse::libfuse_open : Failed to truncate %s after create [%s]", name, err.Error())
			C.release_native_file_object(fi)
			fi.fh = 0
			abandonFileHandle(handle, true)
			return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES, syscall.EINVAL))
		}
	}
	log.Trace("Libfuse::libfuse_open : %s, handle %d", name, handle.ID)

	// increment open file handles count
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, openHandles, (int64)(1))

	return 0
}

// libfuse_read reads data from an open file that is not served natively, see native_read_file
//
//export libfuse_read
func libfuse_read(path *C.char, buf *C.char, size C.size_t, off C.off_t, handleID C.uint64_t) C.int {
	handle, found := handlemap.Load(handlemap.HandleID(handleID))
	if !found {
		log.Err("Libfuse::libfuse_read : unknown handle %d", handleID)
		return -C.EBADF
	}

	data := unsafe.Slice((*byte)(unsafe.Pointer(buf)), size)

	var err error
	var bytesRead int

	if handle.Cached() {
		// A locally cached file is only read here if its descriptor is 0, which native IO takes as not served natively
		bytesRead, err = syscall.Pread(handle.FD(), data, int64(off))
	} else {
		bytesRead, err = fuseFS.NextComponent().ReadInBuffer(
			&internal.ReadInBufferOptions{
				Handle: handle,
				Offset: int64(off),
				Data:   data,
			})
	}

	if err == io.EOF {
		err = nil
	}
	if err != nil {
		log.Err("Libfuse::libfuse_read : error reading file %s, handle: %d [%s]", handle.Path, handle.ID, err.Error())
		return -C.EIO
	}

	return C.int(bytesRead)
}

// libfuse_write writes data to an open file that is not served natively, see native_write_file
//
//export libfuse_write
func libfuse_write(path *C.char, buf *C.char, size C.size_t, off C.off_t, handleID C.uint64_t) C.int {
	handle, found := handlemap.Load(handlemap.HandleID(handleID))
	if !found {
		log.Err("Libfuse::libfuse_write : unknown handle %d", handleID)
		return -C.EBADF
	}

	bytesWritten, err := fuseFS.NextComponent().WriteFile(
		&internal.WriteFileOptions{
			Handle: handle,
			Offset: int64(off),
			Data:   unsafe.Slice((*byte)(unsafe.Pointer(buf)), size),
		})

	if err != nil {
		log.Err("Libfuse::libfuse_write : error writing file %s, handle: %d [%s]", handle.Path, handle.ID, err.Error())
		return -C.EIO
	}

	return C.int(bytesWritten)
}

// markNativeWritesDirty : Writes served natively in C only set the dirty mark of the native file handle. Consume the
// mark and carry it over to the handle, so that the pipeline uploads those writes. The mark is consumed before the
// upload rather than reset after it, so a write that lands during the upload marks the handle again.
// Consuming the mark and marking the handle are one step under the handle's lock. A concurrent flush, fsync or release
// of the handle thus either finds the handle marked or consumes the mark itself, and a mark is only ever cleared by
// the call that carries it over.
func markNativeWritesDirty(fileHandle *C.file_handle_t, handle *handlemap.Handle) {
	handle.Lock()
	defer handle.Unlock()
	if C.consume_dirty_flag(fileHandle) != 0 {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}
}

// libfuse_flush possibly flushes cached data
// Flush is called on each close() of a file descriptor, as opposed to release which is called on the close of the
// last file descriptor for a file.
//
// NOTE: The flush() method may be called more than once for each open().  This happens if more than one file descriptor
// refers to an open file handle, e.g. due to dup(), dup2() or fork() calls.  It is not possible to determine if a flush
// is final, so each flush should be treated equally.
//
//export libfuse_flush
func libfuse_flush(path *C.char, fi *C.fuse_file_info_t) C.int {
	fileHandle, handle, found := loadFileHandle(fi)
	if !found {
		log.Err("Libfuse::libfuse_flush : unknown file handle")
		return -C.EBADF
	}
	log.Trace("Libfuse::libfuse_flush : %s, handle: %d", handle.Path, handle.ID)

	markNativeWritesDirty(fileHandle, handle)

	// If the file handle is not dirty, there is no need to flush
	if !handle.Dirty() {
		return 0
	}

	err := fuseFS.NextComponent().FlushFile(internal.FlushFileOptions{Handle: handle})
	if err != nil {
		log.Err("Libfuse::libfuse_flush : error flushing file %s, handle: %d [%s]", handle.Path, handle.ID, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	return 0
}

// Release is called when there are no more references to an open file, all file descriptors are closed for this handle.
//
//export libfuse_release
func libfuse_release(path *C.char, fi *C.fuse_file_info_t) C.int {
	fileHandle, handle, found := loadFileHandle(fi)
	if !found {
		log.Err("Libfuse::libfuse_release : unknown file handle")
		return -C.EBADF
	}

	log.Trace("Libfuse::libfuse_release : %s, handle: %d", handle.Path, handle.ID)

	// If the file handle is dirty then file-cache needs to flush this file
	markNativeWritesDirty(fileHandle, handle)

	err := fuseFS.NextComponent().ReleaseFile(internal.ReleaseFileOptions{Handle: handle})

	handlemap.Delete(handle.ID)
	C.release_native_file_object(fi)

	// decrement open file handles count
	libfuseStatsCollector.UpdateStats(stats_manager.Decrement, openHandles, (int64)(1))

	if err != nil {
		log.Err("Libfuse::libfuse_release : error closing file %s, handle: %d [%s]", handle.Path, handle.ID, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	return 0
}

// libfuse_fsync synchronizes file contents
//
//export libfuse_fsync
func libfuse_fsync(path *C.char, datasync C.int, fi *C.fuse_file_info_t) C.int {
	fileHandle, handle, found := loadFileHandle(fi)
	if !found {
		log.Err("Libfuse::libfuse_fsync : unknown file handle")
		return -C.EBADF
	}
	log.Trace("Libfuse::libfuse_fsync : %s, handle: %d", handle.Path, handle.ID)

	// Let the sync (e.g. with sync-to-flush) see writes that were served natively as well
	markNativeWritesDirty(fileHandle, handle)

	options := internal.SyncFileOptions{Handle: handle}
	// If the datasync parameter is non-zero, then only the user data should be flushed, not the metadata.
	// TODO : Should we support this?

	err := fuseFS.NextComponent().SyncFile(options)
	if err != nil {
		log.Err("Libfuse::libfuse_fsync : error syncing file %s [%s]", handle.Path, err.Error())
		return -C.EIO
	}

	libfuseStatsCollector.PushEvents(syncFile, handle.Path, nil)
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, syncFile, (int64)(1))

	return 0
}

// libfuse_truncate changes the size of a file
// There are two filesystem calls which can lead to this callback:
//  1. Truncate() -> SetAttr() called on file path.
//  2. ftruncate()-> SetAttr() called on file handle.
//
// man page:    https://man7.org/linux/man-pages/man2/truncate.2.html
// Libfuse Doc: https://github.com/libfuse/libfuse/blob/fc95fd5076fd845e496bfbcec1ad9da16534b1c9/include/fuse_lowlevel.h#L328
//
//export libfuse_truncate
func libfuse_truncate(path *C.char, off C.off_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_truncate : invalid name %s", name)
		return -C.EINVAL
	}

	var handle *handlemap.Handle
	if fi == nil {
		log.Trace("Libfuse::libfuse_truncate : %s, size: %d", name, off)
	} else {
		var found bool
		if _, handle, found = loadFileHandle(fi); !found {
			log.Err("Libfuse::libfuse_truncate : unknown file handle of %s", name)
			return -C.EBADF
		}
		log.Trace("Libfuse::libfuse_truncate : %s, handle: %d, size: %d", handle.Path, handle.ID, off)
	}

	err := fuseFS.NextComponent().TruncateFile(
		internal.TruncateFileOptions{
			Handle:  handle,
			Name:    name,
			OldSize: -1, // upstream components will get the actual size of the file.
			NewSize: int64(off),
		})

	if err != nil {
		log.Err("Libfuse::libfuse_truncate : error truncating file %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT))
	}

	libfuseStatsCollector.PushEvents(truncateFile, name, map[string]any{size: int64(off)})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, truncateFile, (int64)(1))

	return 0
}

// libfuse_unlink removes a file
//
//export libfuse_unlink
func libfuse_unlink(path *C.char) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_unlink : %s", name)

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_unlink : invalid name %s", name)
		return -C.EINVAL
	}

	err := fuseFS.NextComponent().DeleteFile(internal.DeleteFileOptions{Name: name})
	if err != nil {
		log.Err("Libfuse::libfuse_unlink : error deleting file %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	libfuseStatsCollector.PushEvents(deleteFile, name, nil)
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, deleteFile, (int64)(1))

	return 0
}

// libfuse_rename renames a file or directory
// https://man7.org/linux/man-pages/man2/rename.2.html
// errors handled: EISDIR, ENOENT, ENOTDIR, ENOTEMPTY, EEXIST, and EACCES and EINVAL from reading the attributes
//
//export libfuse_rename
func libfuse_rename(src *C.char, dst *C.char, flags C.uint) C.int {
	srcPath := trimFusePath(src)
	dstPath := trimFusePath(dst)
	log.Trace("Libfuse::libfuse_rename : %s -> %s", srcPath, dstPath)
	// Note: When running other commands from the command line, a lot of them seemed to handle some cases like ENOENT themselves.
	// Rename did not, so we manually check here.

	// TODO: Support for RENAME_EXCHANGE
	if flags&C.RENAME_EXCHANGE != 0 {
		return -C.ENOTSUP
	}
	if flags&^C.uint(C.RENAME_NOREPLACE) != 0 {
		log.Err("Libfuse::libfuse_rename : invalid rename flags 0x%x", flags)
		return -C.EINVAL
	}

	// ENOENT. Not covered: a directory component in dst does not exist
	if srcPath == "" || dstPath == "" {
		log.Err("Libfuse::libfuse_rename : src: [%s] or dst: [%s] is an empty string", srcPath, dstPath)
		return -C.ENOENT
	}

	// Reject absolute names, ".." segments that escape the mount root, and names containing a
	// backslash, which Azure Storage would store under a different path.
	if !common.IsValidObjectName(srcPath) || !common.IsValidObjectName(dstPath) {
		log.Err("Libfuse::libfuse_rename : invalid path in rename src: [%s] dst: [%s]", srcPath, dstPath)
		return -C.EINVAL
	}

	// The attributes of src are needed to rename it, report the error if they cannot be read
	srcAttr, err := fuseFS.NextComponent().GetAttr(internal.GetAttrOptions{Name: srcPath})
	if err != nil || srcAttr == nil {
		log.Err("Libfuse::libfuse_rename : Failed to get attributes of %s [%v]", srcPath, err)
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES, syscall.EINVAL))
	}

	// Linux VFS normally handles self-renames before FUSE. Guard direct callback
	// invocations here so identical paths never reach cache or storage renames.
	if srcPath == dstPath {
		if flags&C.RENAME_NOREPLACE != 0 {
			return -C.EEXIST
		}
		return 0
	}

	// Whether dst exists decides which checks apply, so do not rename if that is unknown
	dstAttr, err := fuseFS.NextComponent().GetAttr(internal.GetAttrOptions{Name: dstPath})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("Libfuse::libfuse_rename : Failed to get attributes of %s [%s]", dstPath, err.Error())
		return -C.int(errnoOf(err, syscall.EACCES, syscall.EINVAL))
	}
	dstExists := err == nil && dstAttr != nil

	// EEXIST
	if flags&C.RENAME_NOREPLACE != 0 && dstExists {
		return -C.EEXIST
	}

	// EISDIR
	if dstExists && dstAttr.IsDir() && !srcAttr.IsDir() {
		log.Err("Libfuse::libfuse_rename : dst [%s] is an existing directory but src [%s] is not a directory", dstPath, srcPath)
		return -C.EISDIR
	}

	// ENOTDIR
	if dstExists && !dstAttr.IsDir() && srcAttr.IsDir() {
		log.Err("Libfuse::libfuse_rename : dst [%s] is an existing file but src [%s] is a directory", dstPath, srcPath)
		return -C.ENOTDIR
	}

	if srcAttr.IsDir() {
		// ENOTEMPTY
		if dstExists && !fuseFS.NextComponent().IsDirEmpty(internal.IsDirEmptyOptions{Name: dstPath}) {
			return -C.ENOTEMPTY
		}

		err = fuseFS.NextComponent().RenameDir(internal.RenameDirOptions{
			Src: srcPath,
			Dst: dstPath,
		})
		if err != nil {
			log.Err("Libfuse::libfuse_rename : error renaming directory %s -> %s [%s]", srcPath, dstPath, err.Error())
			return -C.int(errnoOf(err, syscall.ENAMETOOLONG))
		}

		libfuseStatsCollector.PushEvents(renameDir, srcPath, map[string]any{source: srcPath, dest: dstPath})
		libfuseStatsCollector.UpdateStats(stats_manager.Increment, renameDir, (int64)(1))
	} else {
		err = fuseFS.NextComponent().RenameFile(internal.RenameFileOptions{
			Src:     srcPath,
			Dst:     dstPath,
			SrcAttr: srcAttr,
			DstAttr: dstAttr,
		})
		if err != nil {
			log.Err("Libfuse::libfuse_rename : error renaming file %s -> %s [%s]", srcPath, dstPath, err.Error())
			return -C.EIO
		}

		libfuseStatsCollector.PushEvents(renameFile, srcPath, map[string]any{source: srcPath, dest: dstPath})
		libfuseStatsCollector.UpdateStats(stats_manager.Increment, renameFile, (int64)(1))
	}

	return 0
}

// Symlink Operations

// libfuse_symlink creates a symbolic link
//
//export libfuse_symlink
func libfuse_symlink(target *C.char, link *C.char) C.int {
	name := trimFusePath(link)
	targetPath := C.GoString(target)
	log.Trace("Libfuse::libfuse_symlink : Received for %s -> %s", name, targetPath)

	// The target is stored as link content, so only the link name is validated.
	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_symlink : invalid name %s", name)
		return -C.EINVAL
	}

	err := fuseFS.NextComponent().CreateLink(internal.CreateLinkOptions{Name: name, Target: targetPath})
	if err != nil {
		log.Err("Libfuse::libfuse_symlink : error linking file %s -> %s [%s]", name, targetPath, err.Error())
		return -C.EIO
	}

	libfuseStatsCollector.PushEvents(createLink, name, map[string]any{trgt: targetPath})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, createLink, (int64)(1))

	return 0
}

// libfuse_readlink reads the target of a symbolic link
//
//export libfuse_readlink
func libfuse_readlink(path *C.char, buf *C.char, size C.size_t) C.int {
	name := trimFusePath(path)
	//log.Trace("Libfuse::libfuse_readlink : Received for %s", name)

	// buf must have room for at least the terminating NUL
	if size == 0 {
		return -C.EINVAL
	}

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_readlink : invalid name %s", name)
		return -C.EINVAL
	}

	attr, err := fuseFS.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
	if err != nil {
		log.Err("Libfuse::libfuse_readlink : error getting attributes of link file %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT))
	}
	if attr == nil {
		log.Err("Libfuse::libfuse_readlink : no attributes returned for link file %s", name)
		return -C.EIO
	}

	maxLen := min(int64(size-1), common.MaxSymlinkTargetLen)
	if attr.Size > maxLen {
		log.Err("Libfuse::libfuse_readlink : link target of %s is %d bytes, max allowed is %d", name, attr.Size, maxLen)
		return -C.ENAMETOOLONG
	}

	targetPath, err := fuseFS.NextComponent().ReadLink(internal.ReadLinkOptions{Name: name, Size: attr.Size})
	if err != nil {
		log.Err("Libfuse::libfuse_readlink : error reading link file %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT))
	}

	// Do not trust the next component to have honoured Size.
	if int64(len(targetPath)) > maxLen {
		log.Err("Libfuse::libfuse_readlink : link target of %s is %d bytes, max allowed is %d", name, len(targetPath), maxLen)
		return -C.ENAMETOOLONG
	}

	data := unsafe.Slice((*byte)(unsafe.Pointer(buf)), size)
	n := copy(data[:size-1], targetPath)
	data[n] = 0

	libfuseStatsCollector.PushEvents(readLink, name, map[string]any{trgt: targetPath})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, readLink, (int64)(1))

	return 0
}

// libfuse_fsyncdir synchronizes directory contents
//
//export libfuse_fsyncdir
func libfuse_fsyncdir(path *C.char, datasync C.int, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_fsyncdir : %s", name)

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_fsyncdir : invalid name %s", name)
		return -C.EINVAL
	}

	options := internal.SyncDirOptions{Name: name}
	// If the datasync parameter is non-zero, then only the user data should be flushed, not the metadata.
	// TODO : Should we support this?

	err := fuseFS.NextComponent().SyncDir(options)
	if err != nil {
		log.Err("Libfuse::libfuse_fsyncdir : error syncing dir %s [%s]", name, err.Error())
		return -C.EIO
	}

	libfuseStatsCollector.PushEvents(syncDir, name, nil)
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, syncDir, (int64)(1))

	return 0
}

// libfuse_chmod changes permission bits of a file
//
//export libfuse_chmod
func libfuse_chmod(path *C.char, mode C.mode_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_chmod : %s", name)

	if !common.IsValidObjectName(name) {
		log.Err("Libfuse::libfuse_chmod : invalid name %s", name)
		return -C.EINVAL
	}

	err := fuseFS.NextComponent().Chmod(
		internal.ChmodOptions{
			Name: name,
			Mode: fs.FileMode(mode),
		})
	if err != nil {
		log.Err("Libfuse::libfuse_chmod : error in chmod of %s [%s]", name, err.Error())
		return -C.int(errnoOf(err, syscall.ENOENT, syscall.EACCES))
	}

	libfuseStatsCollector.PushEvents(chmod, name, map[string]any{md: fs.FileMode(mode)})
	libfuseStatsCollector.UpdateStats(stats_manager.Increment, chmod, (int64)(1))

	return 0
}

// libfuse_chown changes the owner and group of a file
//
//export libfuse_chown
func libfuse_chown(path *C.char, uid C.uid_t, gid C.gid_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_chown : %s", name)
	// TODO: Implement
	return 0
}

// libfuse_utimens changes the access and modification times of a file
//
//export libfuse_utimens
func libfuse_utimens(path *C.char, tv *C.timespec_t, fi *C.fuse_file_info_t) C.int {
	name := trimFusePath(path)
	log.Trace("Libfuse::libfuse_utimens : %s", name)
	// TODO: is the conversion from [2]timespec to *timespec ok?
	// TODO: Implement
	// For now this returns 0 to allow touch to work correctly
	return 0
}

// InvalidateKernelListCache invalidates the kernel's cached directory listing for the given path.
func (lf *Libfuse) InvalidateKernelListCache(path string) error {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	ret := C.invalidate_dir_cache(cPath)
	if ret != 0 {
		return fmt.Errorf("failed to invalidate kernel list cache for %s [%d]", path, ret)
	}
	return nil
}
