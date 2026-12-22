// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"container/list"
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

	// Guarded by fileTable.mu.
	refs     int           // operations that hold or wait for mu, and setChmodPending while it runs
	cached   *list.Element // the entry's element in fileTable.cached; nil if the file isn't cached
	lastUsed time.Time     // when the file was last used, while it's cached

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

	// orphaned reports that the local copy at the entry's name is the copy of a file that was renamed, which RenameFile
	// could neither move with the file nor delete, see renameLocalCopy. Handles that lost the file can still have it
	// open. No other file may use it: the name counts as having no local copy until deleteLocalCopy deletes it.
	// Changed under mu, read without it.
	orphaned atomic.Bool

	// unsaved reports that the local copy has changes that storage doesn't have, because the upload failed when the
	// last handle that wrote them closed. The copy is kept until an upload succeeds: eviction skips it, OpenFile doesn't
	// download the file over it, and the next handle that can write uploads it when it closes. Changed under mu, read
	// without it.
	unsaved atomic.Bool
}

// openFile is what file_cache keeps for an open handle: the name of the file whose local copy the handle has open.
// libfuse keeps the name that the handle was opened with in handle.Path, but the name changes when RenameFile renames
// the copy, and the copy loses its name when DeleteFile deletes it or RenameFile replaces it. As on a local file
// system, the handle then keeps the copy open, and what it writes goes nowhere.
type openFile struct {
	name atomic.Pointer[string] // nil once the copy has no name
	lost atomic.Bool            // the copy lost its name although the file still exists, see loseHandles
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

// loseHandles forgets the open handles of the entry's local copy, which couldn't follow its file to the file's new
// name. What they wrote and didn't upload, and what they write from now on, can't reach the file anymore, so FlushFile
// fails for them. The caller holds the entry's lock.
func (e *fileEntry) loseHandles() {
	for of := range e.handles {
		of.lost.Store(true) // before the name goes: FlushFile checks it after it finds no name
		of.name.Store(nil)
	}
	e.handles = nil
}

// fileTable holds the entries of the files that file_cache works on, by object name. A file keeps its entry while
// an operation holds or waits for its lock, while it has open handles, while it's cached, while its local copy
// has a download time, which refresh-sec needs, a mode or changes that storage doesn't have yet, and while its name
// has an orphaned copy. unlock removes the entry when none of these holds anymore.
type fileTable struct {
	mu      sync.Mutex // serializes adding and removing entries, changing their refs, and changing the cached files
	entries sync.Map   // object name -> *fileEntry; localStale reads it without mu

	// cached lists the entries of the files that the cache policy considers cached, most recently used first, see
	// used. The policy evicts the files at the back. Guarded by mu.
	cached list.List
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
	e.localStale.Store(false)

	t.mu.Lock()
	e.refs--
	t.removeIfUnneeded(e)
	t.mu.Unlock()

	e.mu.Unlock()
}

// localStale reports whether an operation is downloading, changing or deleting the named file's local copy to match
// storage, so that the copy's size and times may not be the file's.
func (t *fileTable) localStale(name string) bool {
	v, ok := t.entries.Load(name)
	return ok && v.(*fileEntry).localStale.Load()
}

// unsavedNames returns the names of the files whose local copies have changes that storage doesn't have, see
// fileEntry.unsaved.
func (t *fileTable) unsavedNames() []string {
	var names []string
	t.entries.Range(func(key, v any) bool {
		if v.(*fileEntry).unsaved.Load() {
			names = append(names, key.(string))
		}
		return true
	})
	return names
}

// orphaned reports whether the named file's local copy is the copy of a file that was renamed, see
// fileEntry.orphaned, so that the name has no local copy of its own.
func (t *fileTable) orphaned(name string) bool {
	v, ok := t.entries.Load(name)
	return ok && v.(*fileEntry).orphaned.Load()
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
// file_cache knew about it: when it was downloaded, that storage doesn't have its mode or its changes yet, and that it
// was orphaned.
// It marks the copy stale first, so that GetAttr, ReadDir and StreamDir don't use a copy that is being deleted. The
// caller must hold the entry's lock.
func (t *fileTable) deleteLocalCopy(e *fileEntry, local *localStore) error {
	e.localStale.Store(true)
	e.copyMu.Lock()
	defer e.copyMu.Unlock()
	err := local.deleteFile(e.name)
	if err == nil {
		e.downloadTime = time.Time{}
		e.chmodPending.Store(false)
		e.orphaned.Store(false)
		e.unsaved.Store(false)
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
	t.removeIfUnneeded(e)
}

// removeIfUnneeded removes e from the table if no operation holds or waits for its lock, and the file doesn't need an
// entry anymore. t.mu must be held.
func (t *fileTable) removeIfUnneeded(e *fileEntry) {
	// Without references, only the caller can hold the entry's lock, so its fields can be read here.
	if e.refs == 0 && e.cached == nil && len(e.handles) == 0 && e.downloadTime.IsZero() && !e.chmodPending.Load() &&
		!e.orphaned.Load() && !e.unsaved.Load() {
		t.entries.Delete(e.name)
	}
}

// used records that the named file was used: it moves the file to the front of the cached files, and adds it to them
// if it isn't cached.
func (t *fileTable) used(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.get(name)
	e.lastUsed = time.Now()
	if e.cached == nil {
		e.cached = t.cached.PushFront(e)
	} else {
		t.cached.MoveToFront(e.cached)
	}
}

// touch moves the named file to the front of the cached files if it's cached, and does nothing otherwise.
func (t *fileTable) touch(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v, ok := t.entries.Load(name); ok {
		if e := v.(*fileEntry); e.cached != nil {
			e.lastUsed = time.Now()
			t.cached.MoveToFront(e.cached)
		}
	}
}

// isCached reports whether the named file is cached.
func (t *fileTable) isCached(name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.entries.Load(name)
	return ok && v.(*fileEntry).cached != nil
}

// uncache removes the named file from the cached files.
func (t *fileTable) uncache(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v, ok := t.entries.Load(name); ok {
		t.removeCached(v.(*fileEntry))
	}
}

// takeUnused removes up to limit files that weren't used since cutoff from the cached files, least recently used
// first, and returns their names.
func (t *fileTable) takeUnused(cutoff time.Time, limit uint32) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var names []string
	for uint32(len(names)) < limit {
		back := t.cached.Back()
		if back == nil {
			break
		}
		e := back.Value.(*fileEntry)
		if !e.lastUsed.Before(cutoff) {
			break
		}
		t.removeCached(e)
		names = append(names, e.name)
	}
	return names
}

// removeCached removes e from the cached files, and from the table if the file doesn't need an entry anymore. t.mu
// must be held.
func (t *fileTable) removeCached(e *fileEntry) {
	if e.cached == nil {
		return
	}
	t.cached.Remove(e.cached)
	e.cached = nil
	t.removeIfUnneeded(e)
}

// cachedNames returns the names of the cached files, most recently used first.
func (t *fileTable) cachedNames() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	names := make([]string, 0, t.cached.Len())
	for elem := t.cached.Front(); elem != nil; elem = elem.Next() {
		names = append(names, elem.Value.(*fileEntry).name)
	}
	return names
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
