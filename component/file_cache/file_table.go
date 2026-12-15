// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"sync"
	"sync/atomic"
	"time"
)

// fileEntry is the state that file_cache keeps for one file between operations.
type fileEntry struct {
	mu     sync.Mutex  // held by an operation on the file; see fileTable.lock
	locked atomic.Bool // whether mu is held

	// Guarded by mu.
	handles      int       // open handles
	downloadTime time.Time // when the local copy was downloaded, or last found to match storage

	// chmodPending reports that storage doesn't have the file's mode yet, because the file wasn't in storage when
	// the mode was set. FlushFile sets the mode in storage after the next upload.
	chmodPending atomic.Bool
}

// fileTable holds the entries of the files that file_cache works on, by object name.
type fileTable struct {
	entries sync.Map // object name -> *fileEntry
}

func newFileTable() *fileTable {
	return &fileTable{}
}

// lock waits until no other operation holds the named file's lock, takes it and returns the file's entry.
// The caller must pass the entry to unlock when the operation is done.
func (t *fileTable) lock(name string) *fileEntry {
	e := t.get(name)
	e.mu.Lock()
	e.locked.Store(true)
	return e
}

// tryLock is lock, except that it reports false instead of waiting when another operation holds the lock.
func (t *fileTable) tryLock(name string) (*fileEntry, bool) {
	e := t.get(name)
	if !e.mu.TryLock() {
		return nil, false
	}
	e.locked.Store(true)
	return e, true
}

// unlock releases the lock on an entry that lock or tryLock returned.
func (t *fileTable) unlock(e *fileEntry) {
	e.locked.Store(false)
	e.mu.Unlock()
}

// locked reports whether an operation holds the named file's lock.
func (t *fileTable) locked(name string) bool {
	v, ok := t.entries.Load(name)
	return ok && v.(*fileEntry).locked.Load()
}

// setChmodPending records that storage doesn't have the named file's mode yet. It doesn't take the file's lock.
func (t *fileTable) setChmodPending(name string) {
	t.get(name).chmodPending.Store(true)
}

// get returns the named file's entry, adding one if the file has none.
func (t *fileTable) get(name string) *fileEntry {
	v, _ := t.entries.LoadOrStore(name, &fileEntry{})
	return v.(*fileEntry)
}
