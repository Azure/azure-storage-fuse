// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

// scheduleInvalidateDir runs directory cache invalidation in the background while tracking it for Stop.
func (fc *FileCache) scheduleInvalidateDir(name string) {
	fc.bgWG.Add(1)
	go func() {
		defer fc.bgWG.Done()
		fc.invalidateDirectory(name, fc.policy.CachePurge)
	}()
}

// invalidateDirectory purges files it can walk and returns paths it could not inspect.
func (fc *FileCache) invalidateDirectory(name string, purge func(string)) map[string]struct{} {
	log.Trace("FileCache::invalidateDirectory : %s", name)

	var unwalked map[string]struct{}
	// TODO : wouldn't this cause a race condition? a thread might get the lock before we purge - and the file would be non-existent
	err := fc.local.walk(name, func(fileName string, d fs.DirEntry, err error) error {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug("FileCache::invalidateDirectory : Failed to inspect %s [%s].", fileName, err.Error())
			if unwalked == nil {
				unwalked = make(map[string]struct{})
			}
			unwalked[fileName] = struct{}{}
		} else if err == nil && d != nil {
			log.Debug("FileCache::invalidateDirectory : %s (%v) getting removed from cache", fileName, d.IsDir())
			if !d.IsDir() {
				purge(fileName)
			} else {
				_ = fc.local.deleteFile(fileName)
			}
		}
		return nil
	})

	if err != nil {
		log.Debug("FileCache::invalidateDirectory : Failed to iterate directory %s [%s].", name, err.Error())
		return map[string]struct{}{name: {}}
	}

	_ = fc.local.deleteFile(name)
	return unwalked
}

func (fc *FileCache) invalidateAfterFailedRename(name string) {
	unwalked := fc.invalidateDirectory(name, fc.policy.CachePurgeNow)
	if len(unwalked) == 0 {
		return
	}
	// Known cache entries remain usable by name even when their parent cannot be listed.
	for _, path := range fc.files.namesUnder(unwalked) {
		fc.policy.CachePurgeNow(path)
	}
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
	// A directory without a marker in storage fails with ENOENT but can still have a local copy to clean up. Any other
	// failure, such as ENOTEMPTY or EACCES, leaves the directory and its children in storage, so keep their local copies.
	if err != nil && !errors.Is(err, syscall.ENOENT) {
		log.Err("FileCache::DeleteDir : %s failed [%s]", options.Name, err.Error())
		return err
	}
	if err != nil {
		log.Err("FileCache::DeleteDir : %s does not exist in storage", options.Name)
	}

	fc.scheduleInvalidateDir(options.Name)
	return err
}

// newObjAttr creates a new object attribute from local file info.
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

// hasRetainedDescendant keeps a local-only ancestor reachable while it holds unuploaded data.
func (fc *FileCache) hasRetainedDescendant(name string) bool {
	prefix := strings.TrimSuffix(name, "/")
	if prefix != "" {
		prefix += "/"
	}
	found := false
	fc.files.rangeFailedUploads(func(path string) bool {
		found = strings.HasPrefix(path, prefix)
		return !found
	})
	return found
}

// ReadDir: Consolidate entries in storage and local cache to return the children under this path.
func (fc *FileCache) ReadDir(options internal.ReadDirOptions) ([]*internal.ObjAttr, error) {
	log.Trace("FileCache::ReadDir : %s", options.Name)

	if err := fc.validateDirListName(options.Name); err != nil {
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
	pathToIndex := make(map[string]int, len(attrs))
	for i, attr := range attrs {
		pathToIndex[attr.Path] = i
	}

	// To cover cases 2 and 3, grab entries from the local cache
	dirents, err := fc.local.readDir(options.Name)

	// If the local ReadDir fails it means the directory falls under case 1.
	// The directory will not exist locally even if it exists in the container
	// if the directory was freshly created or no files have been updated in the directory recently.
	if err == nil {
		// Enumerate over the results from the local cache and update/add to attrs to return if necessary (to support case 2 and 3)
		for _, entry := range dirents {
			entryPath := filepath.Join(options.Name, entry.Name())

			info, err := fc.local.stat(entryPath) // Grab local cache attributes
			if err == nil && !info.IsDir() && !fc.files.copyInvalidated(entryPath) {
				idx, ok := pathToIndex[entryPath] // Grab the index of the corresponding storage attributes

				if ok { // Case 3 (file in storage and in local cache) so update the relevant attributes
					// Use the local copy's size and time unless an operation is downloading, changing or deleting it
					// to match storage: then they may be wrong.
					if !fc.files.localStale(entryPath) {
						log.Debug("FileCache::ReadDir : updating %s from local cache", entryPath)
						// Change a copy: the next component can keep the attributes it returned, as attr_cache does.
						merged := *attrs[idx]
						merged.Size = info.Size()
						merged.Mtime = info.ModTime()
						attrs[idx] = &merged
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
	if err := fc.validateDirListName(options.Name); err != nil {
		log.Err("FileCache::StreamDir : invalid path %s", options.Name)
		return nil, "", err
	}

	attrs, token, err := fc.NextComponent().StreamDir(options)
	// Scan at most once per page, and only when storage missed the directory or a local child directory.
	var retainedChildren map[string]bool
	loadRetainedChildren := func() map[string]bool {
		if retainedChildren == nil {
			retainedChildren = make(map[string]bool)
			prefix := options.Name
			if prefix != "" {
				prefix = internal.ExtendDirName(prefix)
			}
			fc.files.rangeFailedUploads(func(path string) bool {
				if relative, ok := strings.CutPrefix(path, prefix); ok {
					child, _, nested := strings.Cut(relative, "/")
					// Direct files count for the missing-directory check but do not expose a child directory.
					retainedChildren[child] = retainedChildren[child] || nested
				}
				return true
			})
		}
		return retainedChildren
	}
	if err != nil && (!errors.Is(err, fs.ErrNotExist) || len(loadRetainedChildren()) == 0) {
		log.Err("FileCache::StreamDir : error fetching storage list of %s [%s]", options.Name, err.Error())
		return attrs, token, err
	}

	if token == "" {
		// This is the last set of objects retrieved from container so we need to add local files here
		dirents, readErr := fc.local.readDir(options.Name)

		if readErr == nil {
			// The files that storage listed in this page. GetAttr can't tell about these: while a new file uploads,
			// attr_cache can report that it doesn't exist after storage has already committed and listed it.
			var listed map[string]struct{}
			// Enumerate over the results from the local cache and add to attrs
			for _, entry := range dirents {
				entryPath := filepath.Join(options.Name, entry.Name())

				if listed == nil {
					listed = make(map[string]struct{}, len(attrs))
					for _, attr := range attrs {
						listed[attr.Path] = struct{}{}
					}
				}
				if _, ok := listed[entryPath]; ok {
					continue
				}
				info, statErr := fc.local.stat(entryPath)
				if statErr == nil && !fc.files.localStale(entryPath) && !fc.files.copyInvalidated(entryPath) &&
					(!info.IsDir() || loadRetainedChildren()[entry.Name()]) {
					// This is an overhead for streamdir for now
					// As list is paginated we have no way to know whether this particular item exists both in local cache
					// and container or not. So we rely on getAttr to tell if entry was cached then it exists in storage too
					// If entry does not exist on storage then only return a local item here.
					_, attrErr := fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: entryPath})
					if errors.Is(attrErr, fs.ErrNotExist) {
						log.Debug("FileCache::StreamDir : serving %s from local cache", entryPath)
						attr := newObjAttr(entryPath, info)
						attrs = append(attrs, attr)
					}
				}
			}
		}
	}

	return attrs, token, nil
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

// deleteEmptyDirs deletes empty directories in local cache and returns an error if a directory is not empty.
func (fc *FileCache) deleteEmptyDirs(options internal.DeleteDirOptions) (bool, error) {
	log.Trace("FileCache::DeleteEmptyDirs : %s", options.Name)

	entries, err := fc.local.readDir(options.Name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}

		log.Debug("FileCache::DeleteEmptyDirs : Unable to read directory %s [%s]", options.Name, err.Error())
		return false, err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			val, err := fc.deleteEmptyDirs(internal.DeleteDirOptions{
				Name: filepath.Join(options.Name, entry.Name()),
			})
			if err != nil {
				log.Err("FileCache::deleteEmptyDirs : Unable to delete directory %s [%s]", options.Name, err.Error())
				return val, err
			}
		} else {
			log.Err("FileCache::deleteEmptyDirs : Directory %s is not empty, contains file %s", options.Name, entry.Name())
			return false, fmt.Errorf("unable to delete directory %s, contains file %s", options.Name, entry.Name())
		}
	}

	// Keep the cache directory itself.
	if filepath.Clean(options.Name) != "." {
		err = fc.local.remove(options.Name)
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

	// Files whose upload failed exist only locally. Check them before storage changes, and keep them locked until they
	// have moved, so a failed check leaves both storage and the cache unchanged.
	moves, err := fc.lockRetainedMoves(options.Src, options.Dst)
	if err != nil {
		log.Err("FileCache::RenameDir : cannot rename %s [%s]", options.Src, err.Error())
		return err
	}

	err = fc.NextComponent().RenameDir(options)
	if err == nil {
		localErr := fc.relocateRetained(moves)
		// A new failed upload may belong to a file created at the old name after storage moved it.
		// Only the files locked before the rename are eligible for relocation.
		if localErr == nil && fc.hasRetainedDescendant(options.Src) {
			localErr = errors.New("unuploaded files remain at the source")
		}
		if localErr != nil {
			err = fmt.Errorf("storage renamed %s to %s but cache reconciliation failed: %v: %w", options.Src, options.Dst, localErr, syscall.EIO)
		}
	} else if errors.Is(err, syscall.EBUSY) {
		// Once storage has been called, EBUSY must not imply that nothing moved.
		err = fmt.Errorf("storage rename %s to %s returned %v: %w", options.Src, options.Dst, err, syscall.EIO)
	}
	fc.unlockRetainedMoves(moves)
	if err != nil {
		log.Err("FileCache::RenameDir : error %s [%s]", options.Src, err.Error())
		// A partial move can leave stale cache entries under either name.
		fc.invalidateAfterFailedRename(options.Src)
		fc.invalidateAfterFailedRename(options.Dst)
	} else {
		fc.scheduleInvalidateDir(options.Src)
	}
	return err
}

type retainedMove struct {
	src, dst *fileEntry
}

func (fc *FileCache) unlockRetainedMoves(moves []retainedMove) {
	for _, m := range moves {
		fc.files.unlock(m.dst)
		fc.files.unlock(m.src)
	}
}

// lockRetainedMoves locks each file under src whose upload failed, and its destination, without waiting. It returns
// EBUSY, holding no locks, if any of them is in use or if the destination also holds unuploaded data.
func (fc *FileCache) lockRetainedMoves(src, dst string) (_ []retainedMove, err error) {
	var names []string
	fc.files.rangeFailedUploads(func(name string) bool {
		if strings.HasPrefix(name, src+"/") {
			names = append(names, name)
		}
		return true
	})
	moves := make([]retainedMove, 0, len(names))
	defer func() {
		if err != nil {
			fc.unlockRetainedMoves(moves)
		}
	}()
	for _, name := range names {
		srcEntry, ok := fc.files.tryLock(name)
		if !ok {
			return nil, fmt.Errorf("%s with unuploaded data is in use: %w", name, syscall.EBUSY)
		}
		if !srcEntry.failedUpload.Load() {
			fc.files.unlock(srcEntry)
			continue
		}
		dstName := dst + strings.TrimPrefix(name, src)
		dstEntry, ok := fc.files.tryLock(dstName)
		if !ok {
			fc.files.unlock(srcEntry)
			return nil, fmt.Errorf("%s is in use: %w", dstName, syscall.EBUSY)
		}
		moves = append(moves, retainedMove{src: srcEntry, dst: dstEntry})

		switch {
		case len(srcEntry.handles) > 0 || len(dstEntry.handles) > 0:
			return nil, fmt.Errorf("%s with unuploaded data is open: %w", name, syscall.EBUSY)
		case dstEntry.failedUpload.Load():
			return nil, fmt.Errorf("%s and %s both hold unuploaded data: %w", name, dstName, syscall.EBUSY)
		}
	}
	return moves, nil
}

// relocateRetained moves locked files whose upload failed to their destination paths.
func (fc *FileCache) relocateRetained(moves []retainedMove) error {
	var moveErr error
	for _, m := range moves {
		if err := fc.relocateRetainedFile(m.src, m.dst); err != nil {
			moveErr = errors.Join(moveErr, fmt.Errorf("move retained %s to %s: %w", m.src.name, m.dst.name, err))
		}
	}
	return moveErr
}
