// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
)

// validateStorageError checks whether storage not-exist errors correspond to a missing file or an unflushed local file.
// When recoverable is true and the file exists only in the local cache, deferred reports that the caller must apply the
// change locally and replay or upload it when the file is flushed/closed.
func (fc *FileCache) validateStorageError(path string, err error, method string, recoverable bool) (bool, error) {
	// For methods that take in file name, the goal is to update the path in storage and the local cache.
	// See comments in GetAttr for the different situations we can run into. This specifically handles case 2.
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	log.Debug("FileCache::%s : %s does not exist in storage", method, path)
	if fc.createEmptyFile {
		return false, nil
	}

	// Check if the file exists in the local cache
	// (policy might not think the file exists if the file is merely marked for eviction and not actually evicted yet)
	if _, statErr := fc.local.stat(path); errors.Is(statErr, fs.ErrNotExist) {
		log.Err("FileCache::%s : %s does not exist in local cache", method, path)
		return false, syscall.ENOENT
	}
	if !recoverable {
		log.Err("FileCache::%s : %s has not been closed/flushed yet, unable to recover this operation on close", method, path)
		return false, syscall.EIO
	}

	log.Info("FileCache::%s : %s has not been closed/flushed yet, we can recover this operation on close", method, path)
	return true, nil
}

// DeleteFile: Invalidate the file in local cache.
func (fc *FileCache) DeleteFile(options internal.DeleteFileOptions) error {
	log.Trace("FileCache::DeleteFile : name=%s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::DeleteFile : invalid path %s", options.Name)
		return err
	}

	entry := fc.files.lock(options.Name)
	defer fc.files.unlock(entry)
	entry.localStale.Store(true) // storage deletes the file before the local copy is deleted

	err := fc.NextComponent().DeleteFile(options)
	if errors.Is(err, fs.ErrNotExist) && entry.unsaved.Load() {
		err = nil // only the local copy has the file, because its upload failed
	}
	_, err = fc.validateStorageError(options.Name, err, "DeleteFile", false)
	if err != nil {
		log.Err("FileCache::DeleteFile : error  %s [%s]", options.Name, err.Error())
		return err
	}

	err = fc.files.deleteLocalCopy(entry, fc.local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("FileCache::DeleteFile : failed to delete local file %s [%s]", options.Name, err.Error())
	} else {
		entry.dropHandles() // they keep the deleted copy open, without a name
	}

	fc.policy.CachePurge(options.Name)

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
		if errors.Is(err, fs.ErrNotExist) {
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
	info, err := fc.local.lstat(options.Name)
	// All directory operations are guaranteed to be synced with storage so they cannot be in a case 2 or 3 state. An
	// orphaned copy isn't the file's.
	if err == nil && !info.IsDir() && !fc.files.orphaned(options.Name) {
		if exists { // Case 3 (file in storage and in local cache) so update the relevant attributes
			// Use the local copy's size and time unless an operation is downloading, changing or deleting it to match
			// storage: then they may be wrong.
			if !fc.files.localStale(options.Name) {
				log.Debug("FileCache::GetAttr : updating %s from local cache", options.Name)
				// Change a copy: the next component can keep the attributes it returned, as attr_cache does.
				merged := *attrs
				merged.Size = info.Size()
				merged.Mtime = info.ModTime()
				attrs = &merged
			} else {
				log.Debug("FileCache::GetAttr : local copy of %s is being updated, use storage attributes", options.Name)
			}
		} else { // Case 2 (file only in local cache) so create a new attributes and add them to the storage attributes
			log.Debug("FileCache::GetAttr : serving %s attr from local cache", options.Name)
			exists = true
			attrs = newObjAttr(options.Name, info)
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

	srcEntry := fc.files.lock(options.Src)
	defer fc.files.unlock(srcEntry)

	dstEntry := fc.files.lock(options.Dst)
	defer fc.files.unlock(dstEntry)

	if err := fc.deleteOrphanedCopy(srcEntry); err != nil {
		return err
	}
	if err := fc.deleteOrphanedCopy(dstEntry); err != nil {
		return err
	}

	// Storage renames the file before the local copies are renamed or deleted.
	srcEntry.localStale.Store(true)
	dstEntry.localStale.Store(true)

	// Create the destination's local directory first, so that the local copy of an open file can follow the file
	// there: if it can't, renameLocalCopy makes the handles fail. Without the directory the rename fails before
	// storage changes.
	if len(srcEntry.handles) > 0 {
		if err := fc.local.makeParentDirs(options.Dst); err != nil {
			log.Err("FileCache::RenameFile : %s failed to create the local directory of %s [%s]", options.Src, options.Dst, err.Error())
			return err
		}
	}

	// The caller usually got SrcAttr from GetAttr, which reports a local copy's size and time. They aren't storage's
	// while the copy has changes that aren't uploaded, or whose upload failed, and the next component can keep SrcAttr
	// as the destination's attributes, as attr_cache does. So pass a copy of storage's attributes, or none, which makes
	// attr_cache look the destination up again. Look them up even without a local copy, which eviction can have
	// deleted after the caller's GetAttr. The source's lock keeps its uploads from running meanwhile.
	options.SrcAttr = nil
	if attr, err := fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Src}); err == nil {
		copied := *attr // the next component can change SrcAttr, and keep the attributes that it returns
		options.SrcAttr = &copied
	}

	err := fc.NextComponent().RenameFile(options)
	if errors.Is(err, fs.ErrNotExist) && srcEntry.unsaved.Load() {
		err = nil // only the local copy has the file, because its upload failed
	}
	_, err = fc.validateStorageError(options.Src, err, "RenameFile", false)
	if err != nil {
		log.Err("FileCache::RenameFile : %s failed to rename file [%s]", options.Src, err.Error())
		return err
	}

	fc.renameLocalCopy(srcEntry, dstEntry)
	return nil
}

// renameLocalCopy gives the source's local copy the destination's name, after storage renamed the file, with what
// file_cache knows about the copy and its open handles. The caller holds both entries' locks.
func (fc *FileCache) renameLocalCopy(srcEntry, dstEntry *fileEntry) {
	src, dst := srcEntry.name, dstEntry.name

	// in case of git clone multiple rename requests come for which destination files already exist in system
	// if we do not perform rename operation locally and those destination files are cached then next time they are read
	// we will be serving the wrong content (as we did not rename locally, we still be having older destination files with
	// stale content). We either need to remove dest file as well from cache or just run rename to replace the content.
	err := fc.local.rename(src, dst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("FileCache::RenameFile : %s failed to rename local file %s [%s]", src, dst, err.Error())
	}

	if err != nil {
		renameErr := err
		// If there was a problem in local rename then delete the destination file
		// it might happen that dest file was already there and local rename failed
		// so deleting local dest file ensures next open of that will get the updated file from container
		err = fc.files.deleteLocalCopy(dstEntry, fc.local)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Err("FileCache::RenameFile : failed to delete local file %s [%s]", dst, err.Error())
		} else {
			dstEntry.dropHandles() // they keep the deleted copy open, without a name
		}

		fc.policy.CachePurge(dst)

		if len(srcEntry.handles) > 0 {
			if isFuseHiddenName(dst) {
				// libfuse hides a file that was deleted, or replaced, while it was open: what its handles write
				// belongs to no file, so they keep the source's copy open without a name.
				srcEntry.dropHandles()
			} else {
				// The file has the destination's name in storage, but its local copy can't follow it there.
				log.Err("FileCache::RenameFile : open handles of %s lost the file renamed to %s [%s]", src, dst, renameErr.Error())
				srcEntry.loseHandles()
			}
		}
		if srcEntry.unsaved.Load() {
			log.Err("FileCache::RenameFile : changes of %s that weren't uploaded are lost [%s]", src, renameErr.Error())
		}
	} else {
		// The local copy has the new name now, and so does what file_cache knows about it: when it was downloaded,
		// that storage doesn't have its mode or its changes yet, and its open handles, which upload it under the new
		// name. A pending chmod of the destination stays, because a Chmod of the destination can record one for the
		// renamed copy before this runs. The handles of the destination's copy, which the rename replaced, keep that
		// copy open without a name.
		dstEntry.downloadTime = srcEntry.downloadTime
		if srcEntry.chmodPending.Load() {
			dstEntry.chmodPending.Store(true)
		}
		dstEntry.unsaved.Store(srcEntry.unsaved.Load())
		dstEntry.orphaned.Store(false) // the rename replaced an orphaned copy, which its handles keep open
		dstEntry.dropHandles()
		dstEntry.moveHandles(srcEntry)
	}

	// Delete the source's copy before the source's lock is released, so that a new file with the source's name can't
	// use it: it's the copy of the renamed file, which handles that lost the file can still have open.
	err = fc.files.deleteLocalCopy(srcEntry, fc.local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Err("FileCache::RenameFile : failed to delete local file %s [%s]", src, err.Error())
		srcEntry.orphaned.Store(true)
	}

	fc.policy.CachePurge(src)

	if fc.cacheTimeout == 0 {
		// Destination file needs to be deleted immediately
		fc.policy.CachePurge(dst)
	} else {
		// Add destination file to cache, it will be removed on timeout
		fc.policy.CacheValid(dst)
	}
}

// deleteOrphanedCopy deletes the local copy that a rename left at the entry's name, see renameLocalCopy, before an
// operation gives the name a local copy of its own. It fails with EIO while the copy can't be deleted. The caller holds
// the entry's lock.
func (fc *FileCache) deleteOrphanedCopy(entry *fileEntry) error {
	if !entry.orphaned.Load() {
		return nil
	}
	if err := fc.files.deleteLocalCopy(entry, fc.local); err != nil {
		log.Err("FileCache::deleteOrphanedCopy : %s has the local copy of a renamed file, which can't be deleted [%s]",
			entry.name, err.Error())
		return syscall.EIO
	}
	return nil
}

// deleteOrphan is deleteOrphanedCopy for an operation that doesn't hold the named file's lock.
func (fc *FileCache) deleteOrphan(name string) error {
	entry := fc.files.lock(name)
	defer fc.files.unlock(entry)
	return fc.deleteOrphanedCopy(entry)
}

// isFuseHiddenName reports whether name is one that libfuse's high-level API gives a file that is deleted, or replaced
// by a rename, while it is open: ".fuse_hidden" and 16 hex digits, in the file's directory. libfuse renames the file
// to it, and deletes it when the last handle closes. See hidden_name in libfuse's fuse.c.
func isFuseHiddenName(name string) bool {
	digits, ok := strings.CutPrefix(filepath.Base(name), ".fuse_hidden")
	if !ok || len(digits) != 16 {
		return false
	}
	_, err := strconv.ParseUint(digits, 16, 64)
	return err == nil && strings.ToLower(digits) == digits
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
		} else if (currSize + float64(options.NewSize)) > fc.diskHighWaterMark {
			log.Err("FileCache::TruncateFile : cache size limit reached [%f] failed to open %s", fc.maxCacheSizeMB, options.Name)
			return syscall.ENOSPC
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

	entry := fc.files.lock(options.Name)
	defer fc.files.unlock(entry)
	if err := fc.deleteOrphanedCopy(entry); err != nil {
		return err
	}
	entry.localStale.Store(true) // storage truncates the file before the local copy is truncated

	err := fc.NextComponent().TruncateFile(options)
	_, err = fc.validateStorageError(options.Name, err, "TruncateFile", true)
	if err != nil {
		log.Err("FileCache::TruncateFile : %s failed to truncate [%s]", options.Name, err.Error())
		return err
	}

	// Update the size of the file in the local cache
	info, err := fc.local.stat(options.Name)
	if err == nil {
		fc.policy.CacheTouch(options.Name)

		if info.Size() != options.NewSize {
			err = fc.local.truncate(options.Name, options.NewSize)
			if err != nil {
				log.Err("FileCache::TruncateFile : error truncating cached file %s [%s]", options.Name, err.Error())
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
	deferred, err := fc.validateStorageError(options.Name, err, "Chmod", true)
	if err != nil {
		log.Err("FileCache::Chmod : %s failed to change mode [%s]", options.Name, err.Error())
		return err
	}
	if deferred {
		fc.files.setChmodPending(options.Name, fc.local)
	}

	// Update the mode of the file in the local cache
	cached, err := fc.files.chmodLocalCopy(options.Name, fc.local, options.Mode)
	if err != nil {
		log.Err("FileCache::Chmod : error changing mode on the cached path %s [%s]", options.Name, err.Error())
		return err
	}
	if cached {
		fc.policy.CacheTouch(options.Name)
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
	_, err = fc.validateStorageError(options.Name, err, "Chown", false)
	if err != nil {
		log.Err("FileCache::Chown : %s failed to change owner [%s]", options.Name, err.Error())
		return err
	}

	// Update the owner and group of the file in the local cache
	if _, err = fc.local.stat(options.Name); err == nil {
		fc.policy.CacheTouch(options.Name)

		err = fc.local.chown(options.Name, options.Owner, options.Group)
		if err != nil {
			log.Err("FileCache::Chown : error changing owner on the cached path %s [%s]", options.Name, err.Error())
			return err
		}
	}

	return nil
}
