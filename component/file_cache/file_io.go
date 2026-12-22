// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

// CreateFile: Create the file in local cache.
func (fc *FileCache) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::CreateFile")()
	log.Trace("FileCache::CreateFile : name=%s, mode=%d", options.Name, options.Mode)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::CreateFile : invalid path %s", options.Name)
		return nil, err
	}

	entry := fc.files.lock(options.Name)
	defer fc.files.unlock(entry)

	if err := fc.deleteOrphanedCopy(entry); err != nil {
		return nil, err
	}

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
	fc.policy.CacheValid(options.Name)

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err := fc.local.createFile(options.Name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, options.Mode)
	if err != nil {
		log.Err("FileCache::CreateFile : error creating local file %s [%s]", options.Name, err.Error())
		return nil, err
	}
	entry.unsaved.Store(false) // the new file replaces the changes of the local copy that storage doesn't have
	// The user might change permissions WHILE creating the file therefore we need to account for that
	if options.Mode != common.DefaultFilePermissionBits {
		entry.chmodPending.Store(true)
	}

	handle := fc.newHandle(entry, f)
	log.Info("FileCache::CreateFile : file=%s, fd=%d", options.Name, f.Fd())

	// If an empty file is created in storage then there is no need to upload if FlushFile is called immediately after CreateFile.
	if !fc.createEmptyFile {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}

	return handle, nil
}

// downloadDecision is what isDownloadRequired decided for a file that OpenFile opens.
type downloadDecision struct {
	required    bool              // the file must be downloaded, because its local copy is missing or stale
	localExists bool              // the file has a local copy, which the download replaces
	attr        *internal.ObjAttr // storage's attributes, if isDownloadRequired looked them up successfully
}

// isDownloadRequired reports whether the file needs to be downloaded to local cache. The error is the one that
// storage's GetAttr returned, if isDownloadRequired asked it.
func (fc *FileCache) isDownloadRequired(name string, entry *fileEntry) (downloadDecision, error) {
	fileExists := false
	downloadRequired := false
	lmt := time.Time{}
	var stat *syscall.Stat_t

	// The file is not cached then we need to download
	if !fc.policy.IsCached(name) {
		log.Debug("FileCache::isDownloadRequired : %s not present in local cache policy", name)
		downloadRequired = true
	}

	finfo, err := fc.local.stat(name)
	if err == nil {
		// The file exists in local cache
		// The file needs to be downloaded if the cacheTimeout elapsed (check last change time and last modified time)
		fileExists = true
		stat = finfo.Sys().(*syscall.Stat_t)

		// Deciding based on last modified time is not correct. Last modified time is based on when the file was last written
		// so if file was last written back to container 2 days back then even downloading it now shall represent the same date
		// hence immediately after download it will become invalid. It shall be based on when the file was last downloaded.
		// We can rely on last change time because once file is downloaded we reset its last mod time (represent same time as
		// container on the local disk by resetting last mod time of local disk with utimens)
		// and hence last change time on local disk will then represent the download time.

		lmt = finfo.ModTime()
		if time.Since(finfo.ModTime()).Seconds() > fc.cacheTimeout &&
			time.Since(time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec))).Seconds() > fc.cacheTimeout {
			log.Debug("FileCache::isDownloadRequired : %s not valid as per time checks", name)
			downloadRequired = true
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		// The file does not exist in the local cache so it needs to be downloaded
		log.Debug("FileCache::isDownloadRequired : %s not present in local cache", name)
		downloadRequired = true
	} else {
		// Catch all, the file needs to be downloaded
		log.Debug("FileCache::isDownloadRequired : error calling stat %s [%s]", name, err.Error())
		downloadRequired = true
	}

	if fileExists && len(entry.handles) > 0 {
		// file exists in local cache and there is already a handle open for it
		// In this case we cannot redownload the file from container
		log.Info("FileCache::isDownloadRequired : Need to re-download %s, but skipping as handle is already open", name)
		downloadRequired = false
	}
	if fileExists && entry.unsaved.Load() {
		// The local copy has changes that storage doesn't have, which a download would lose.
		log.Info("FileCache::isDownloadRequired : Need to re-download %s, but skipping as it has changes that aren't uploaded", name)
		downloadRequired = false
	}

	// A file with open handles isn't downloaded again, see above: that would replace the local copy that the handles
	// use, and lose what they wrote. So refresh-sec doesn't apply to it either.
	refreshDue := fc.refreshSec != 0 && len(entry.handles) == 0 && !entry.unsaved.Load() &&
		time.Since(entry.downloadTime).Seconds() > float64(fc.refreshSec)

	err = nil // reset err variable
	var attr *internal.ObjAttr
	if downloadRequired || refreshDue {
		// The local copy is stale while storage decides whether it's replaced: GetAttr, ReadDir and StreamDir use
		// storage's attributes meanwhile.
		entry.localStale.Store(true)
		attr, err = fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
		if err != nil {
			log.Err("FileCache::isDownloadRequired : Failed to get attr of %s [%s]", name, err.Error())
			attr = nil // attributes that come with an error, as attr_cache returns them, aren't the file's
		}
	}

	if downloadRequired && fileExists && errors.Is(err, fs.ErrNotExist) {
		// Storage doesn't have the file, so the local copy is all there is, for example because its upload failed.
		log.Info("FileCache::isDownloadRequired : %s is not in storage, keeping the local copy", name)
		downloadRequired = false
	}

	if refreshDue && !downloadRequired && attr != nil && stat != nil {
		// We decided that based on lmt of file file-cache-timeout has not expired
		// However, user has configured refresh time then check time has elapsed since last download time of file or not
		// If so, compare the lmt of file in local cache and once in container and redownload only if lmt of container is latest.
		// If time matches but size does not then still we need to redownload the file.
		if attr.Mtime.After(lmt) || stat.Size != attr.Size {
			log.Info("FileCache::isDownloadRequired : File is modified in container, so forcing redownload %s [A-%v : L-%v] [A-%v : L-%v]",
				name, attr.Mtime, lmt, attr.Size, stat.Size)
			downloadRequired = true
		} else {
			log.Info("FileCache::isDownloadRequired : File in container is not latest, skip redownload %s [A-%v : L-%v]", name, attr.Mtime, lmt)

			// As we have decided to continue using old file, we reset the timer to check again after refresh time interval
			entry.downloadTime = time.Now()
		}
	}

	if !downloadRequired {
		entry.localStale.Store(false) // the local copy stays
	}
	return downloadDecision{required: downloadRequired, localExists: fileExists, attr: attr}, err
}

// OpenFile: Makes the file available in the local cache for further file operations.
func (fc *FileCache) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	log.Trace("FileCache::OpenFile : name=%s, flags=%s, mode=%s",
		options.Name, common.PrettyOpenFlags(options.Flags), options.Mode)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::OpenFile : invalid path %s", options.Name)
		return nil, err
	}

	entry := fc.files.lock(options.Name)
	defer fc.files.unlock(entry)

	if err := fc.deleteOrphanedCopy(entry); err != nil {
		return nil, err
	}

	fc.policy.CacheValid(options.Name)
	decision, err := fc.isDownloadRequired(options.Name, entry)

	// return err in case of authorization permission mismatch
	if errors.Is(err, syscall.EACCES) {
		return nil, err
	}

	if decision.required {
		// Without storage's attributes, the download doesn't know the file's size, and would leave an empty local
		// copy. That is only right for a file that isn't in storage, or for an open that truncates the file anyway.
		if err != nil && !errors.Is(err, fs.ErrNotExist) && options.Flags&os.O_TRUNC == 0 {
			return nil, err
		}
		if err := fc.download(entry, options, decision); err != nil {
			return nil, err
		}
		fc.updateStats(stats_manager.Increment, dlFiles, int64(1))
	} else {
		log.Debug("FileCache::OpenFile : %s will be served from cache", options.Name)
		fc.updateStats(stats_manager.Increment, cacheServed, int64(1))
	}

	return fc.openLocalCopy(entry, options)
}

// download replaces the file's local copy with the file in storage, for OpenFile. The caller holds the entry's lock.
func (fc *FileCache) download(entry *fileEntry, options internal.OpenFileOptions, decision downloadDecision) error {
	log.Debug("FileCache::OpenFile : Need to re-download %s", options.Name)
	entry.localStale.Store(true) // the local copy is incomplete until the download is done

	fileSize := int64(0)
	if decision.attr != nil {
		fileSize = decision.attr.Size
	}

	if decision.localExists {
		log.Debug("FileCache::OpenFile : Delete cached file %s", options.Name)

		err := fc.files.deleteLocalCopy(entry, fc.local)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Err("FileCache::OpenFile : Failed to delete old file %s", options.Name)
		}
	}

	// Open the file in write mode.
	f, err := fc.local.createFile(options.Name, os.O_CREATE|os.O_RDWR, options.Mode)
	if err != nil {
		log.Err("FileCache::OpenFile : error creating new file %s [%s]", options.Name, err.Error())
		return err
	}

	if options.Flags&os.O_TRUNC != 0 {
		fileSize = 0
	}

	if fileSize > 0 {
		if fc.diskHighWaterMark != 0 {
			currSize, err := common.GetUsage(fc.tmpPath)
			if err != nil {
				log.Err("FileCache::OpenFile : error getting current usage of cache [%s]", err.Error())
			} else if (currSize + float64(fileSize)) > fc.diskHighWaterMark {
				log.Err("FileCache::OpenFile : cache size limit reached [%f] failed to open %s", currSize, options.Name)
				_ = f.Close()
				if err := fc.files.deleteLocalCopy(entry, fc.local); err != nil {
					log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", options.Name, err.Error())
				}
				return syscall.ENOSPC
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
			if err2 := fc.files.deleteLocalCopy(entry, fc.local); err2 != nil {
				log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", options.Name, err2.Error())
			}
			return err
		}
	}

	// Update the last download time of this file
	entry.downloadTime = time.Now()

	log.Debug("FileCache::OpenFile : Download of %s is complete", options.Name)
	_ = f.Close()

	// After downloading the file, update the modified times and mode of the file.
	fileMode := fc.defaultPermission
	if decision.attr != nil && !decision.attr.IsModeDefault() {
		fileMode = decision.attr.Mode
	}

	// If user has selected some non default mode in config then every local file shall be created with that mode only
	err = fc.local.chmod(options.Name, fileMode)
	if err != nil {
		log.Err("FileCache::OpenFile : Failed to change mode of file %s [%s]", options.Name, err.Error())
	}
	// TODO: When chown is supported should we update that?

	if decision.attr != nil {
		// chtimes shall be the last api otherwise calling chmod/chown will update the last change time
		err = fc.local.chtimes(options.Name, decision.attr.Atime, decision.attr.Mtime)
		if err != nil {
			log.Err("FileCache::OpenFile : Failed to change times of file %s [%s]", options.Name, err.Error())
		}
	}

	return nil
}

// openLocalCopy opens the file's local copy for a new handle of OpenFile. The caller holds the entry's lock.
func (fc *FileCache) openLocalCopy(entry *fileEntry, options internal.OpenFileOptions) (*handlemap.Handle, error) {
	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err := fc.local.openFile(options.Name, options.Flags, options.Mode)
	if err != nil {
		log.Err("FileCache::OpenFile : error opening cached file %s [%s]", options.Name, err.Error())
		return nil, err
	}

	handle := fc.newHandle(entry, f)
	if options.Flags&os.O_TRUNC != 0 {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}
	// A handle that can write uploads the local copy when it closes, which retries an upload that failed before.
	if entry.unsaved.Load() && options.Flags&(os.O_WRONLY|os.O_RDWR) != 0 {
		handle.Flags.Set(handlemap.HandleFlagDirty)
	}
	inf, err := f.Stat()
	if err == nil {
		handle.Size = inf.Size()
	}

	log.Info("FileCache::OpenFile : file=%s, fd=%d", options.Name, f.Fd())
	return handle, nil
}

// newHandle returns a handle for f, an open local copy of the entry's file, and counts it in the entry. The caller holds
// the entry's lock.
func (fc *FileCache) newHandle(entry *fileEntry, f *os.File) *handlemap.Handle {
	handle := handlemap.NewHandle(entry.name)
	handle.UnixFD = uint64(f.Fd())
	if !fc.offloadIO {
		handle.Flags.Set(handlemap.HandleFlagCached) // libfuse reads and writes the descriptor itself
	}
	handle.SetFileObject(f)
	of := &openFile{}
	entry.addHandle(of)
	handle.SetValue(openFileKey, of)
	return handle
}

// openFileKey is the key of the openFile in the values of a handle that newHandle returned.
const openFileKey = "file_cache.openFile"

// openFileOf returns what file_cache keeps for an open handle.
func openFileOf(handle *handlemap.Handle) *openFile {
	if v, ok := handle.GetValue(openFileKey); ok {
		return v.(*openFile)
	}
	// A handle that file_cache didn't return counts as open on the file of its name.
	of := &openFile{}
	name := handle.Path
	of.name.Store(&name)
	return of
}

// cacheValid marks the local copy that a handle has open as recently used, unless the copy has no name anymore.
func (fc *FileCache) cacheValid(handle *handlemap.Handle) {
	if name, ok := openFileOf(handle).currentName(); ok {
		fc.policy.CacheValid(name)
	}
}

// ReleaseFile: Flush the file and invalidate it from the cache.
func (fc *FileCache) ReleaseFile(options internal.ReleaseFileOptions) error {
	log.Trace("FileCache::ReleaseFile : name=%s, handle=%d", options.Handle.Path, options.Handle.ID)

	// Async close is called so schedule the upload and return here
	fc.fileCloseOpt.Add(1)
	defer fc.fileCloseOpt.Done()

	// FlushFile takes lock on the given file to ensure that while close is in progress no one can open the file again
	err := fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true})
	if err != nil {
		log.Err("FileCache::releaseFileInternal : failed to flush file %s", options.Handle.Path)
	}

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::releaseFileInternal : error [missing fd in handle object] %s", options.Handle.Path)
		return syscall.EBADF
	}

	// Take lock and decrement the handle count for this file.
	// We need to take lock here to make sure that cache policy does not delete
	// the file while we are in the middle of closing it and updating handle count.
	of := openFileOf(options.Handle)
	entry, name, named := fc.files.lockOpen(of)
	if named {
		defer fc.files.unlock(entry)
	}

	closeErr := f.Close()
	if closeErr != nil {
		log.Err("FileCache::releaseFileInternal : error closing file %s(%d) [%s]", options.Handle.Path, int(f.Fd()), closeErr.Error())
	}

	if !named {
		// The local copy was deleted or replaced while the handle had it open, so no file counts the handle anymore.
		return err
	}
	entry.removeHandle(of)

	if err != nil {
		// upload failed, so don't invalidate the local file
		return err
	}

	// If it is an fsync op then purge the file
	if options.Handle.Fsynced() {
		log.Trace("FileCache::releaseFileInternal : fsync/sync op, purging %s", name)

		// Another handle may still have the local copy open, or the copy has changes that storage doesn't have. In
		// these cases, leave deletion to the cache policy, which skips them.
		if len(entry.handles) == 0 && !entry.unsaved.Load() {
			err = fc.files.deleteLocalCopy(entry, fc.local)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Err("FileCache::releaseFileInternal : failed to delete local file %s [%s]", name, err.Error())
			}
		}

		fc.policy.CachePurge(name)
		return nil
	}

	fc.policy.CacheInvalidate(name) // Invalidate the file from the local cache.
	return nil
}

// ReadFile: Read the local file
func (fc *FileCache) ReadFile(options internal.ReadFileOptions) ([]byte, error) {
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	fc.cacheValid(options.Handle)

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

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::ReadInBuffer : error [couldn't find fd in handle] %s", options.Handle.Path)
		return 0, syscall.EBADF
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	options.Handle.OptCnt++
	if (options.Handle.OptCnt % defaultCacheUpdateCount) == 0 {
		fc.cacheValid(options.Handle)
	}

	// Removing f.ReadAt as it involves lot of house keeping and then calls syscall.Pread
	// Instead we will call syscall directly for better perf
	return syscall.Pread(options.Handle.FD(), options.Data, options.Offset)
}

// WriteFile: Write to the local file
func (fc *FileCache) WriteFile(options *internal.WriteFileOptions) (int, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::WriteFile")()
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::WriteFile : error [couldn't find fd in handle] %s", options.Handle.Path)
		return 0, syscall.EBADF
	}

	if fc.diskHighWaterMark != 0 {
		currSize, err := common.GetUsage(fc.tmpPath)
		if err != nil {
			log.Err("FileCache::WriteFile : error getting current usage of cache [%s]", err.Error())
		} else if (currSize + float64(len(options.Data))) > fc.diskHighWaterMark {
			log.Err("FileCache::WriteFile : cache size limit reached [%f] failed to open %s", fc.maxCacheSizeMB, options.Handle.Path)
			return 0, syscall.ENOSPC
		}
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	options.Handle.OptCnt++
	if (options.Handle.OptCnt % defaultCacheUpdateCount) == 0 {
		fc.cacheValid(options.Handle)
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
		err := fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true})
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
	fc.cacheValid(options.Handle)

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
	entry, name, named := fc.files.lockOpen(openFileOf(options.Handle))
	if !named {
		if openFileOf(options.Handle).lost.Load() {
			// The local copy couldn't follow its file to the file's new name, see renameLocalCopy. The handle stays
			// dirty, so that every flush and close reports that what it wrote didn't reach the file.
			log.Err("FileCache::FlushFile : handle %d of %s lost its file, which was renamed", options.Handle.ID, options.Handle.Path)
			return syscall.EIO
		}
		// The local copy was deleted or replaced, so what the handle wrote belongs to no file, as on a local file
		// system.
		log.Info("FileCache::FlushFile : handle %d of %s has a local copy without a name, skipping upload",
			options.Handle.ID, options.Handle.Path)
		return nil
	}
	defer fc.files.unlock(entry)

	if isFuseHiddenName(name) {
		// libfuse renamed the file to a hidden name, because it was deleted, or replaced by a rename, while it was open.
		// What the handle wrote belongs to no file, as on a local file system, and libfuse deletes the file after the
		// last handle closed.
		log.Info("FileCache::FlushFile : %s was deleted or replaced while handle %d had it open, skipping upload",
			name, options.Handle.ID)
		return nil
	}

	// Re-check Dirty() after acquiring the lock.
	// Another goroutine that held the lock before us may have already uploaded the file
	// and cleared the dirty flag. Uploading again would be redundant (and the second
	// PutBlockList could race with the next write sequence, producing InvalidBlockList).
	if !options.Handle.Dirty() {
		log.Debug("FileCache::FlushFile : %s handle %d is no longer dirty after acquiring lock, skipping upload",
			name, options.Handle.ID)
		return nil
	}

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::FlushFile : error [couldn't find fd in handle] %s", name)
		return syscall.EBADF
	}

	if err := flushWrites(f, name); err != nil {
		fc.keepUnsaved(entry, options)
		return err
	}

	// The application can keep changing the file through this handle while it is uploaded, e.g. when this flush comes
	// from closing a dup'ed or inherited (fork) fd. Hand the dirty state over to Flushing before the snapshot is read,
	// instead of clearing the dirty flag once the upload completes. Writers change the file before they mark the
	// handle dirty, so a change marked before the hand-over is in the snapshot, and a change marked after it keeps the
	// handle dirty for the next flush or close. Dirty() reports Flushing too, so a concurrent flush waits for this
	// upload rather than returning before the data is in storage.
	options.Handle.Flags.Set(handlemap.HandleFlagFlushing)
	options.Handle.Flags.Clear(handlemap.HandleFlagDirty)
	defer options.Handle.Flags.Clear(handlemap.HandleFlagFlushing)

	if err := fc.upload(entry, name, f); err != nil {
		options.Handle.Flags.Set(handlemap.HandleFlagDirty) // the next flush or close retries the upload
		fc.keepUnsaved(entry, options)
		return err
	}

	entry.unsaved.Store(false) // storage has the local copy's changes now, including those of closed handles
	fc.applyPendingChmod(entry, name)
	return nil
}

// keepUnsaved records that the entry's local copy has changes that storage doesn't have, see fileEntry.unsaved, when
// they can't be uploaded as the handle that wrote them closes. The caller holds the entry's lock, which orders this
// with the uploads of other handles.
func (fc *FileCache) keepUnsaved(entry *fileEntry, options internal.FlushFileOptions) {
	if options.CloseInProgress {
		entry.unsaved.Store(true)
	}
}

// unsavedUploadTime is how long Stop starts uploads of the local copies with changes that storage doesn't have: when
// storage is unreachable, each upload retries for minutes before it fails. This is a variable so tests can change it.
var unsavedUploadTime = time.Minute

// uploadUnsaved uploads the local copies with changes that storage doesn't have, see fileEntry.unsaved, when the file
// cache stops. It returns the names of the files that still have them.
func (fc *FileCache) uploadUnsaved() []string {
	names := fc.files.unsavedNames()
	slices.Sort(names)
	deadline := time.Now().Add(unsavedUploadTime)
	var failed []string
	for i, name := range names {
		if time.Now().After(deadline) {
			log.Err("FileCache::uploadUnsaved : out of time, not uploading %d more files", len(names)-i)
			return append(failed, names[i:]...)
		}
		entry := fc.files.lock(name)
		if entry.unsaved.Load() {
			if err := fc.uploadCopy(entry); err != nil {
				log.Err("FileCache::uploadUnsaved : failed to upload %s [%s]", name, err.Error())
				failed = append(failed, name)
			}
		}
		fc.files.unlock(entry)
	}
	return failed
}

// uploadCopy uploads the entry's local copy, which no handle has open, and its pending mode. The caller holds the
// entry's lock.
func (fc *FileCache) uploadCopy(entry *fileEntry) error {
	f, err := fc.local.openFile(entry.name, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrPermission) {
		// upload adds read permission to the copy through a descriptor of it, see openForUpload
		f, err = fc.local.openFile(entry.name, os.O_WRONLY, 0)
	}
	if err != nil {
		return err
	}
	defer f.Close()

	if err := fc.upload(entry, entry.name, f); err != nil {
		return err
	}
	entry.unsaved.Store(false)
	fc.applyPendingChmod(entry, entry.name)
	return nil
}

// flushWrites makes the writes through f visible to the descriptor that the upload reads the local copy with.
// Flush all data to disk that has been buffered by the kernel.
// We cannot close the incoming handle since the user called flush, note close and flush can be called on the same handle multiple times.
// To ensure the data is flushed to disk before writing to storage, we duplicate the handle and close that handle.
// f.fsync() is another option but dup+close does it quickly compared to sync
func flushWrites(f *os.File, name string) error {
	dupFd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		log.Err("FileCache::FlushFile : error [couldn't duplicate the fd] %s", name)
		return syscall.EIO
	}

	err = syscall.Close(dupFd)
	if err != nil {
		log.Err("FileCache::FlushFile : error [unable to close duplicate fd] %s", name)
		return syscall.EIO
	}
	return nil
}

// upload copies the named file's local copy, which f has open, to storage, for FlushFile. The caller holds the
// entry's lock.
func (fc *FileCache) upload(entry *fileEntry, name string, f *os.File) error {
	// Create a new handle for the SDK to use to upload (read local file)
	// The local handle can still be used for read and write.
	// openForUpload can add read permission to the local copy. Chmod doesn't wait for uploads, so copyMu keeps it from
	// changing the mode in between, and modeChanges tells whether it changed the mode during the upload.
	entry.copyMu.Lock()
	uploadHandle, restoreMode, err := fc.local.openForUpload(name, f)
	modeChanges := entry.modeChanges
	entry.copyMu.Unlock()
	if err != nil {
		log.Err("FileCache::FlushFile : error [unable to open upload handle] %s [%s]", name, err.Error())
		return err
	}
	err = fc.NextComponent().CopyFromFile(
		internal.CopyFromFileOptions{
			Name: name,
			File: uploadHandle,
		})
	if closeErr := uploadHandle.Close(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}

	if restoreMode != nil {
		entry.copyMu.Lock()
		// After a Chmod, the local copy has the mode it must keep.
		if entry.modeChanges == modeChanges {
			if restoreErr := restoreMode(); restoreErr != nil {
				err = errors.Join(err, restoreErr)
			}
		}
		entry.copyMu.Unlock()
	}

	if err != nil {
		log.Err("FileCache::FlushFile : %s upload or cleanup failed [%s]", name, err.Error())
		return err
	}
	return nil
}

// applyPendingChmod sets the mode of the named file's local copy in storage if a Chmod couldn't, because the file
// wasn't in storage yet. FlushFile calls it after the upload. The caller holds the entry's lock.
func (fc *FileCache) applyPendingChmod(entry *fileEntry, name string) {
	if !entry.chmodPending.Swap(false) {
		return
	}
	// When chmod on container was missed, local file was updated with correct mode
	// Here take the mode from local cache and update the container accordingly
	if info, err := fc.local.lstat(name); err == nil {
		err = fc.Chmod(internal.ChmodOptions{Name: name, Mode: info.Mode()})
		if err != nil {
			// chmod was missed earlier for this file and doing it now also
			// resulted in error so ignore this one and proceed for flush handling
			log.Err("FileCache::FlushFile : %s chmod failed [%s]", name, err.Error())
		}
	}
}
