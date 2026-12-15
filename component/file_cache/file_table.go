// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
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
	handles      int       // open handles
	downloadTime time.Time // when the local copy was downloaded, or last found to match storage; zero without one

	// copyMu serializes deleting the local copy with recording a pending chmod for it, see setChmodPending. Taken
	// after mu.
	copyMu sync.Mutex

	// chmodPending reports that storage doesn't have the mode of the file's local copy yet, because the file wasn't in
	// storage when the mode was set. FlushFile sets the local copy's mode in storage after the next upload, so the
	// flag goes away with the copy.
	chmodPending atomic.Bool

	// Written under mu; directory scans read it without taking individual file locks.
	failedUpload atomic.Bool
}

// fileTable holds the entries of the files that file_cache works on, by object name. A file keeps its entry while
// an operation holds or waits for its lock, while it has open handles, and while its local copy has a download time,
// which refresh-sec needs, a mode that storage doesn't have yet, or data retained after an upload failed.
// unlock removes the entry when none of these holds anymore.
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
	inUse := e.handles > 0 || !e.downloadTime.IsZero()
	e.localStale.Store(false)

	t.mu.Lock()
	e.refs--
	if e.refs == 0 && !inUse && !e.chmodPending.Load() && !e.failedUpload.Load() {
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

// rangeFailedUploads visits retained files until visit returns false.
func (t *fileTable) rangeFailedUploads(visit func(name string) bool) {
	t.entries.Range(func(key, value any) bool {
		return !value.(*fileEntry).failedUpload.Load() || visit(key.(string))
	})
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
		e.failedUpload.Store(false)
	}
	return err
}

// moveRetainedCopy transfers the state of a retained copy only after it moves on disk.
// The caller holds both entries' locks.
func (t *fileTable) moveRetainedCopy(src, dst *fileEntry, local *localStore) error {
	src.localStale.Store(true)
	dst.localStale.Store(true)
	src.copyMu.Lock()
	defer src.copyMu.Unlock()
	dst.copyMu.Lock()
	defer dst.copyMu.Unlock()

	if err := local.renameWithParents(src.name, dst.name); err != nil {
		return err
	}

	dst.downloadTime = src.downloadTime
	src.downloadTime = time.Time{}
	dst.chmodPending.Store(src.chmodPending.Swap(false))
	dst.failedUpload.Store(true)
	src.failedUpload.Store(false)
	return nil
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

// release drops a reference that acquire returned without the entry's lock, and removes the entry if the file doesn't
// need one anymore.
func (t *fileTable) release(e *fileEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e.refs--
	// Without references, no operation holds or waits for the entry's lock, so its fields can be read here.
	if e.refs == 0 && e.handles == 0 && e.downloadTime.IsZero() && !e.chmodPending.Load() && !e.failedUpload.Load() {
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
