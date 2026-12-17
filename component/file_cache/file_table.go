// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// fileEntry is the state that file_cache keeps for one file between operations.
type fileEntry struct {
	name string

	mu sync.Mutex // held by an operation on the file; see fileTable.lock

	// localStale is set by the operation that holds mu before it downloads, changes or deletes the local copy to
	// match storage, when the copy's size and times may not be the file's; deleteLocalCopy sets it too. unlock clears
	// it.
	localStale atomic.Bool

	refs int // guarded by fileTable.mu: operations that hold or wait for mu, and setChmodPending while it runs

	// Guarded by mu.
	handles      int       // open handles
	downloadTime time.Time // when the local copy was downloaded, or last found to match storage; zero without one
	uploadFailed bool      // a dirty close did not confirm persistence of this copy
	// On reuse mounts, track copies confirmed by creation, upload or download, not a refresh check.
	persistedThisMount bool

	// copyMu serializes deleting the local copy with recording a pending chmod for it, see setChmodPending, and
	// Chmod's change of the copy's mode with the upload's, see chmodLocalCopy. Taken after mu.
	copyMu sync.Mutex

	// modeChanges counts the changes of the local copy's mode by Chmod, so that an upload that added read permission to
	// the copy doesn't put back the mode it found after a Chmod replaced it. Guarded by copyMu.
	modeChanges uint64

	// chmodPending reports that storage doesn't have the mode of the file's local copy yet, because the file wasn't in
	// storage when the mode was set. FlushFile sets the local copy's mode in storage after the next upload, so the
	// flag goes away with the copy.
	chmodPending atomic.Bool
}

// fileTable holds the entries of the files that file_cache works on, by object name. A file keeps its entry while
// an operation holds or waits for its lock, while it has open handles, or while its local copy has a download time
// (needed by refresh-sec), was persisted on a reuse mount, or has data or mode that storage doesn't have yet.
// unlock removes the entry when none apply.
type fileTable struct {
	mu      sync.Mutex // serializes adding and removing entries and changing their refs
	entries sync.Map   // object name -> *fileEntry; localStale reads it without mu

	openMu     sync.Mutex
	openFiles  map[*os.File]fileIdentity
	openCopies map[fileIdentity]openCopy
}

type openCopy struct {
	name             string
	handles          int
	uploadUnverified bool
}

// A local rename changes the name, not the identity used by existing handles.
type fileIdentity struct {
	device, inode uint64
}

func newFileTable() *fileTable {
	return &fileTable{openFiles: make(map[*os.File]fileIdentity), openCopies: make(map[fileIdentity]openCopy)}
}

func identityOf(info fs.FileInfo) fileIdentity {
	stat := info.Sys().(*syscall.Stat_t)
	return fileIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
}

func (t *fileTable) recordOpen(name string, f *os.File, info fs.FileInfo) {
	id := identityOf(info)
	t.openMu.Lock()
	defer t.openMu.Unlock()
	t.openFiles[f] = id
	copy := t.openCopies[id]
	copy.name = name
	copy.handles++
	t.openCopies[id] = copy
}

func (t *fileTable) recordClose(f *os.File) {
	t.openMu.Lock()
	defer t.openMu.Unlock()
	if id, ok := t.openFiles[f]; ok {
		delete(t.openFiles, f)
		copy := t.openCopies[id]
		copy.handles--
		if copy.handles == 0 {
			delete(t.openCopies, id)
		} else {
			t.openCopies[id] = copy
		}
	}
}

// recordRename is called with both pathname locks held after a successful local rename.
func (t *fileTable) recordRename(src, dst string) {
	t.openMu.Lock()
	defer t.openMu.Unlock()
	for id, copy := range t.openCopies {
		if copy.name == dst {
			copy.name = "" // The overwritten copy has no pathname.
		} else if copy.name == src {
			copy.name = dst
		} else {
			continue
		}
		t.openCopies[id] = copy
	}
}

// recordUpload notes when a pathname-based upload could not have persisted this renamed copy.
// The caller holds the lock for the pathname used for the upload.
func (t *fileTable) recordUpload(f *os.File, name string) {
	t.openMu.Lock()
	defer t.openMu.Unlock()
	if id, ok := t.openFiles[f]; ok {
		copy := t.openCopies[id]
		copy.uploadUnverified = copy.name != name
		t.openCopies[id] = copy
	}
}

func (t *fileTable) uploadUnverified(f *os.File) bool {
	t.openMu.Lock()
	defer t.openMu.Unlock()
	id, ok := t.openFiles[f]
	return ok && t.openCopies[id].uploadUnverified
}

// retainUnpersistedCopy marks the current pathname before closing the handle drops inode protection.
// Lock only one pathname at a time: a rename may already hold the original path and be waiting for this one.
func (t *fileTable) retainUnpersistedCopy(f *os.File, originalName string, local *localStore) error {
	for {
		t.openMu.Lock()
		id, tracked := t.openFiles[f]
		name := t.openCopies[id].name
		t.openMu.Unlock()
		if !tracked {
			name = originalName
		} else if name == "" {
			return nil
		}

		entry := t.lock(name)
		if tracked {
			t.openMu.Lock()
			current := t.openCopies[id].name
			t.openMu.Unlock()
			if current != name {
				t.unlock(entry)
				continue
			}
			info, err := local.lstat(name)
			if err != nil {
				t.unlock(entry)
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if identityOf(info) != id {
				t.unlock(entry)
				return nil
			}
		}
		entry.uploadFailed = true
		t.unlock(entry)
		return nil
	}
}

// localCopyOpen checks both the path's own handles and handles opened under another name.
// The caller holds the entry's lock so cache renames and opens cannot replace the checked pathname.
func (t *fileTable) localCopyOpen(e *fileEntry, local *localStore) (bool, error) {
	if e.handles > 0 {
		return true, nil
	}
	info, err := local.lstat(e.name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t.openMu.Lock()
	defer t.openMu.Unlock()
	return t.openCopies[identityOf(info)].handles > 0, nil
}

// lock waits until no other operation holds the named file's lock, takes it and returns the file's entry.
// The caller must pass the entry to unlock when the operation is done.
func (t *fileTable) lock(name string) *fileEntry {
	e := t.acquire(name)
	e.mu.Lock()
	return e
}

// tryLock is lock, except that it reports false instead of waiting when another operation holds the lock.
func (t *fileTable) tryLock(name string) (*fileEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.get(name)
	// TryLock doesn't wait, so taking it under t.mu can't deadlock with unlock. A failed attempt takes no reference,
	// which leaves removing the entry to the operation that holds the lock.
	if !e.mu.TryLock() {
		return nil, false
	}
	e.refs++
	return e, true
}

// unlock releases the lock on an entry that lock or tryLock returned, and removes the entry if the file doesn't
// need one anymore.
func (t *fileTable) unlock(e *fileEntry) {
	inUse := e.handles > 0 || !e.downloadTime.IsZero() || e.uploadFailed || e.persistedThisMount
	e.localStale.Store(false)

	t.mu.Lock()
	e.refs--
	if e.refs == 0 && !inUse && !e.chmodPending.Load() {
		t.entries.Delete(e.name)
	}
	t.mu.Unlock()

	e.mu.Unlock()
}

// localStale reports whether an operation is downloading, changing or deleting the named file's local copy to match
// storage, so that the copy's size and times may not be the file's.
func (t *fileTable) localStale(name string) bool {
	v, ok := t.entries.Load(name)
	return ok && v.(*fileEntry).localStale.Load()
}

// deleteLocalCopy deletes the file's local copy with local.deleteFile and, once the copy is gone, forgets what
// file_cache knew about it: when it was downloaded, and that storage doesn't have its mode yet. It marks the copy
// stale first, so that GetAttr, ReadDir and StreamDir don't use a copy that is being deleted. The caller must hold
// the entry's lock.
func (t *fileTable) deleteLocalCopy(e *fileEntry, local *localStore) error {
	e.localStale.Store(true)
	e.copyMu.Lock()
	defer e.copyMu.Unlock()
	err := local.deleteFile(e.name)
	if err == nil {
		e.downloadTime = time.Time{}
		e.uploadFailed = false
		e.persistedThisMount = false
		e.chmodPending.Store(false)
	}
	return err
}

// setChmodPending records that storage doesn't have the mode of the named file's local copy yet, unless the copy is
// missing. After another lstat error the copy may still exist, so it records the pending chmod then too: without it,
// the next upload wouldn't send the mode to storage.
// It doesn't take the file's lock: a reference keeps the entry in the table, and the entry's copyMu, under which
// deleteLocalCopy deletes the copy and clears the flag, keeps the copy from being deleted between the check and the
// flag. So when the copy that Chmod found has been deleted since, no flag is left behind to keep an entry that nothing
// would remove.
func (t *fileTable) setChmodPending(name string, local *localStore) {
	e := t.acquire(name)
	e.copyMu.Lock()
	if _, err := local.lstat(name); !errors.Is(err, fs.ErrNotExist) {
		e.chmodPending.Store(true)
	}
	e.copyMu.Unlock()
	t.release(e)
}

// chmodLocalCopy sets the mode of the named file's local copy for Chmod, and reports whether the file has a local
// copy. Chmod doesn't take the file's lock, so it can run while an upload has added read permission to the copy, see
// openForUpload. copyMu orders the two, and modeChanges tells the upload that the copy has the mode Chmod set, which
// the upload mustn't replace with the mode it found.
func (t *fileTable) chmodLocalCopy(name string, local *localStore, mode fs.FileMode) (bool, error) {
	e := t.acquire(name)
	defer t.release(e)
	e.copyMu.Lock()
	defer e.copyMu.Unlock()

	info, err := local.stat(name)
	if err != nil {
		return false, nil
	}
	if info.Mode() != mode {
		if err := local.chmod(name, mode); err != nil {
			return true, err
		}
	}
	e.modeChanges++
	return true, nil
}

// release drops a reference that acquire returned without the entry's lock, and removes the entry if the file doesn't
// need one anymore.
func (t *fileTable) release(e *fileEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e.refs--
	// Without references, no operation holds or waits for the entry's lock, so its fields can be read here.
	if e.refs == 0 && e.handles == 0 && e.downloadTime.IsZero() && !e.uploadFailed &&
		!e.persistedThisMount && !e.chmodPending.Load() {
		t.entries.Delete(e.name)
	}
}

// acquire returns the named file's entry with a reference for the caller.
func (t *fileTable) acquire(name string) *fileEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.get(name)
	e.refs++
	return e
}

// get returns the named file's entry, adding one if the file has none. t.mu must be held.
func (t *fileTable) get(name string) *fileEntry {
	if v, ok := t.entries.Load(name); ok {
		return v.(*fileEntry)
	}
	e := &fileEntry{name: name}
	t.entries.Store(name, e)
	return e
}
