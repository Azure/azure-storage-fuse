// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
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
	handles      map[*openFile]struct{} // open handles of the local copy; see addHandle
	downloadTime time.Time              // when the local copy was downloaded, or last found to match storage; zero without one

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

// openFile is what file_cache keeps for an open handle: the name of the file whose local copy the handle has open.
// libfuse keeps the name that the handle was opened with in handle.Path, but the name changes when RenameFile renames
// the copy, and the copy loses its name when DeleteFile deletes it or RenameFile replaces it. As on a local file
// system, the handle then keeps the copy open, and what it writes goes nowhere.
type openFile struct {
	name atomic.Pointer[string] // nil once the copy has no name
}

// currentName returns the name of the file whose local copy the handle has open, or reports false when the copy has
// no name anymore. Only an operation that holds the entry of the name can change it, see fileTable.lockOpen.
func (of *openFile) currentName() (string, bool) {
	name := of.name.Load()
	if name == nil {
		return "", false
	}
	return *name, true
}

// addHandle counts an open handle of the entry's local copy. The caller holds the entry's lock.
func (e *fileEntry) addHandle(of *openFile) {
	if e.handles == nil {
		e.handles = make(map[*openFile]struct{})
	}
	e.handles[of] = struct{}{}
	name := e.name
	of.name.Store(&name)
}

// removeHandle stops counting a handle that closed. The caller holds the entry's lock.
func (e *fileEntry) removeHandle(of *openFile) {
	delete(e.handles, of)
}

// moveHandles moves the open handles of src's local copy to e, which the copy has been renamed to. The caller holds
// both entries' locks.
func (e *fileEntry) moveHandles(src *fileEntry) {
	for of := range src.handles {
		e.addHandle(of)
	}
	src.handles = nil
}

// dropHandles forgets the open handles of the entry's local copy, which has been deleted or replaced: they keep it
// open without a name. The caller holds the entry's lock.
func (e *fileEntry) dropHandles() {
	for of := range e.handles {
		of.name.Store(nil)
	}
	e.handles = nil
}

// fileTable holds the entries of the files that file_cache works on, by object name. A file keeps its entry while
// an operation holds or waits for its lock, while it has open handles, and while its local copy has a download time,
// which refresh-sec needs, or a mode that storage doesn't have yet. unlock removes the entry when none of these holds
// anymore.
type fileTable struct {
	mu      sync.Mutex // serializes adding and removing entries and changing their refs
	entries sync.Map   // object name -> *fileEntry; localStale reads it without mu
}

func newFileTable() *fileTable {
	return &fileTable{}
}

// lock waits until no other operation holds the named file's lock, takes it and returns the file's entry.
// The caller must pass the entry to unlock when the operation is done.
func (t *fileTable) lock(name string) *fileEntry {
	e := t.acquire(name)
	e.mu.Lock()
	return e
}

// lockOpen locks the entry of the file whose local copy a handle has open, and returns it with the file's name. It
// reports false if the copy has no name anymore. The caller must pass the entry to unlock.
func (t *fileTable) lockOpen(of *openFile) (*fileEntry, string, bool) {
	for {
		name, ok := of.currentName()
		if !ok {
			return nil, "", false
		}
		e := t.lock(name)
		if current, ok := of.currentName(); ok && current == name {
			return e, name, true
		}
		t.unlock(e) // the copy was renamed or lost its name while this waited for the lock
	}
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
	inUse := len(e.handles) > 0 || !e.downloadTime.IsZero()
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

// namesIn returns the names of the files in the named directory, and in its subdirectories, that have entries.
func (t *fileTable) namesIn(dir string) []string {
	var names []string
	t.entries.Range(func(key, _ any) bool {
		if name := key.(string); strings.HasPrefix(name, dir+"/") {
			names = append(names, name)
		}
		return true
	})
	return names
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
	if e.refs == 0 && len(e.handles) == 0 && e.downloadTime.IsZero() && !e.chmodPending.Load() {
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
