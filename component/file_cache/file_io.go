// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"os"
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
	fc.policy.CacheValid(options.Name)

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err := fc.local.createFile(options.Name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, options.Mode)
	if err != nil {
		log.Err("FileCache::CreateFile : error creating local file %s [%s]", options.Name, err.Error())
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

// isDownloadRequired reports whether the file needs to be downloaded to local cache.
func (fc *FileCache) isDownloadRequired(name string, flock *common.LockMapItem) (bool, bool, *internal.ObjAttr, error) {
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

	if fileExists && flock.Count() > 0 {
		// file exists in local cache and there is already a handle open for it
		// In this case we cannot redownload the file from container
		log.Info("FileCache::isDownloadRequired : Need to re-download %s, but skipping as handle is already open", name)
		downloadRequired = false
	}

	err = nil // reset err variable
	var attr *internal.ObjAttr
	if downloadRequired ||
		(fc.refreshSec != 0 && time.Since(flock.DownloadTime()).Seconds() > float64(fc.refreshSec)) {
		attr, err = fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
		if err != nil {
			log.Err("FileCache::isDownloadRequired : Failed to get attr of %s [%s]", name, err.Error())
		}
	}

	if fc.refreshSec != 0 && !downloadRequired && attr != nil && stat != nil {
		// We decided that based on lmt of file file-cache-timeout has not expired
		// However, user has configured refresh time then check time has elapsed since last download time of file or not
		// If so, compare the lmt of file in local cache and once in container and redownload only if lmt of container is latest.
		// If time matches but size does not then still we need to redownload the file.
		if attr.Mtime.After(lmt) || stat.Size != attr.Size {
			log.Info("FileCache::isDownloadRequired : File is modified in container, so forcing redownload %s [A-%v : L-%v] [A-%v : L-%v]",
				name, attr.Mtime, lmt, attr.Size, stat.Size)
			downloadRequired = true

			// As we have decided to continue using old file, we reset the timer to check again after refresh time interval
			flock.SetDownloadTime()
		} else {
			log.Info("FileCache::isDownloadRequired : File in container is not latest, skip redownload %s [A-%v : L-%v]", name, attr.Mtime, lmt)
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

	var f *os.File

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	fc.policy.CacheValid(options.Name)
	downloadRequired, fileExists, attr, err := fc.isDownloadRequired(options.Name, flock)

	// return err in case of authorization permission mismatch
	if errors.Is(err, syscall.EACCES) {
		return nil, err
	}

	if downloadRequired {
		log.Debug("FileCache::OpenFile : Need to re-download %s", options.Name)

		fileSize := int64(0)
		if attr != nil {
			fileSize = attr.Size
		}

		if fileExists {
			log.Debug("FileCache::OpenFile : Delete cached file %s", options.Name)

			err := fc.local.deleteFile(options.Name)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Err("FileCache::OpenFile : Failed to delete old file %s", options.Name)
			}
		}

		// Open the file in write mode.
		f, err = fc.local.createFile(options.Name, os.O_CREATE|os.O_RDWR, options.Mode)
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
				} else if (currSize + float64(fileSize)) > fc.diskHighWaterMark {
					log.Err("FileCache::OpenFile : cache size limit reached [%f] failed to open %s", currSize, options.Name)
					_ = f.Close()
					if err := fc.local.remove(options.Name); err != nil {
						log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", options.Name, err.Error())
					}
					return nil, syscall.ENOSPC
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
				if err2 := fc.local.remove(options.Name); err2 != nil {
					log.Err("FileCache::OpenFile : Failed to remove file %s [%s]", options.Name, err2.Error())
				}
				return nil, err
			}
		}

		// Update the last download time of this file
		flock.SetDownloadTime()

		log.Debug("FileCache::OpenFile : Download of %s is complete", options.Name)
		_ = f.Close()

		// After downloading the file, update the modified times and mode of the file.
		fileMode := fc.defaultPermission
		if attr != nil && !attr.IsModeDefault() {
			fileMode = attr.Mode
		}

		// If user has selected some non default mode in config then every local file shall be created with that mode only
		err = fc.local.chmod(options.Name, fileMode)
		if err != nil {
			log.Err("FileCache::OpenFile : Failed to change mode of file %s [%s]", options.Name, err.Error())
		}
		// TODO: When chown is supported should we update that?

		if attr != nil {
			// chtimes shall be the last api otherwise calling chmod/chown will update the last change time
			err = fc.local.chtimes(options.Name, attr.Atime, attr.Mtime)
			if err != nil {
				log.Err("FileCache::OpenFile : Failed to change times of file %s [%s]", options.Name, err.Error())
			}
		}

		fc.updateStats(stats_manager.Increment, dlFiles, int64(1))
	} else {
		log.Debug("FileCache::OpenFile : %s will be served from cache", options.Name)
		fc.updateStats(stats_manager.Increment, cacheServed, int64(1))
	}

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err = fc.local.openFile(options.Name, options.Flags, options.Mode)
	if err != nil {
		log.Err("FileCache::OpenFile : error opening cached file %s [%s]", options.Name, err.Error())
		if downloadRequired && options.Flags&os.O_TRUNC != 0 {
			removeErr := fc.local.remove(options.Name)
			if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
				fc.policy.CachePurge(options.Name)
				log.Err("FileCache::OpenFile : failed to remove aborted truncated copy %s [%s]", options.Name, removeErr.Error())
				err = errors.Join(err, removeErr)
			} else {
				fc.policy.CacheForget(options.Name)
			}
		}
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

	discard := options.Handle.Flags.IsSet(handlemap.HandleFlagDiscard)
	var err error
	if !discard {
		// FlushFile serializes uploads with other operations on the path.
		err = fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true})
		if err != nil {
			log.Err("FileCache::releaseFileInternal : failed to flush file %s", options.Handle.Path)
		}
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

	var discardedInfo fs.FileInfo
	if discard {
		discardedInfo, err = f.Stat()
		if err != nil {
			log.Err("FileCache::releaseFileInternal : failed to stat discarded file %s [%s]", options.Handle.Path, err.Error())
		}
	}

	closeErr := f.Close()
	if closeErr != nil {
		log.Err("FileCache::releaseFileInternal : error closing file %s(%d) [%s]", options.Handle.Path, int(f.Fd()), closeErr.Error())
	}

	flock.Dec()

	if discard {
		if err != nil {
			return errors.Join(err, closeErr)
		}
		return errors.Join(closeErr, fc.discardCachedFile(options.Handle, discardedInfo))
	}

	if err != nil {
		// upload failed, so don't invalidate the local file
		return err
	}

	// If it is an fsync op then purge the file
	if options.Handle.Fsynced() {
		log.Trace("FileCache::releaseFileInternal : fsync/sync op, purging %s", options.Handle.Path)

		// Another handle may still use this path, possibly for a new file created after a rename.
		// In that case, leave deletion to the cache policy, which skips files with open handles.
		if flock.Count() == 0 {
			err = fc.local.deleteFile(options.Handle.Path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Err("FileCache::releaseFileInternal : failed to delete local file %s [%s]", options.Handle.Path, err.Error())
			}
		}

		fc.policy.CachePurge(options.Handle.Path)
		return nil
	}

	fc.policy.CacheInvalidate(options.Handle.Path) // Invalidate the file from the local cache.
	return nil
}

// discardCachedFile runs under the path lock. Retained descriptors may refer to an older inode at the same name.
func (fc *FileCache) discardCachedFile(handle *handlemap.Handle, discardedInfo fs.FileInfo) error {
	current, err := fc.local.stat(handle.Path)
	if errors.Is(err, fs.ErrNotExist) {
		fc.policy.CacheForget(handle.Path)
		return nil
	}
	if err != nil {
		log.Err("FileCache::discardCachedFile : failed to stat %s [%s]", handle.Path, err.Error())
		return err
	}
	if !os.SameFile(discardedInfo, current) {
		return nil
	}

	inUse := false
	var inspectErr error
	handlemap.GetHandles().Range(func(_, value any) bool {
		other, ok := value.(*handlemap.Handle)
		if !ok {
			log.Err("FileCache::discardCachedFile : unexpected handle type [%T]", value)
			inspectErr = syscall.EBADF
			return false
		}
		if other == handle || other.GetFileObject() == nil {
			return true
		}
		info, statErr := other.GetFileObject().Stat()
		if errors.Is(statErr, fs.ErrClosed) || errors.Is(statErr, syscall.EBADF) {
			return true
		}
		if statErr != nil {
			log.Err("FileCache::discardCachedFile : failed to inspect open file [%s]", statErr.Error())
			inspectErr = statErr
			return false
		}
		inUse = os.SameFile(discardedInfo, info)
		return !inUse
	})
	if inspectErr != nil {
		return inspectErr
	}
	if inUse {
		return nil
	}

	if err := fc.local.deleteFile(handle.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("FileCache::discardCachedFile : failed to remove %s [%s]", handle.Path, err.Error())
		return err
	}
	fc.policy.CacheForget(handle.Path)
	return nil
}

// ReadFile: Read the local file
func (fc *FileCache) ReadFile(options internal.ReadFileOptions) ([]byte, error) {
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	fc.policy.CacheValid(options.Handle.Path)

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
		fc.policy.CacheValid(options.Handle.Path)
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
		fc.policy.CacheValid(options.Handle.Path)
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
	fc.policy.CacheValid(options.Handle.Path)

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
	uploadHandle, finishUpload, err := fc.local.openForUpload(options.Handle.Path, f)
	if err != nil {
		log.Err("FileCache::FlushFile : error [unable to open upload handle] %s [%s]", options.Handle.Path, err.Error())
		return err
	}
	err = fc.NextComponent().CopyFromFile(
		internal.CopyFromFileOptions{
			Name: options.Handle.Path,
			File: uploadHandle,
		})

	if cleanupErr := finishUpload(); cleanupErr != nil {
		err = errors.Join(err, cleanupErr)
	}

	if err != nil {
		log.Err("FileCache::FlushFile : %s upload or cleanup failed [%s]", options.Handle.Path, err.Error())
		return err
	}

	uploaded = true

	// If chmod was done on the file before it was uploaded to container then setting up mode would have been missed
	// Such file names are added to this map and here post upload we try to set the mode correctly
	if _, found := fc.missedChmodList.LoadAndDelete(options.Handle.Path); found {
		// When chmod on container was missed, local file was updated with correct mode
		// Here take the mode from local cache and update the container accordingly
		if info, err := fc.local.lstat(options.Handle.Path); err == nil {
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
