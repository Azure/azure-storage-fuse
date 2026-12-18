// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/stretchr/testify/suite"
)

type fileTableTestSuite struct {
	suite.Suite
}

func (suite *fileTableTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	suite.Require().NoError(err)
}

// tableSize returns the number of entries in t.
func tableSize(t *fileTable) int {
	n := 0
	t.entries.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// unlock removes an idle entry, which must not let an operation that waited for the removed entry hold the lock at
// the same time as one that locked a new entry for the same file.
func (suite *fileTableTestSuite) TestLockIsExclusiveWhileEntriesAreRemoved() {
	t := newFileTable()
	var holders, overlaps atomic.Int32
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				var e *fileEntry
				if (w+i)%2 == 0 {
					e = t.lock("file")
				} else {
					for ok := false; !ok; runtime.Gosched() {
						e, ok = t.tryLock("file")
					}
				}
				if holders.Add(1) != 1 {
					overlaps.Add(1)
				}
				holders.Add(-1)
				t.unlock(e)
			}
		}(w)
	}
	wg.Wait()

	suite.Zero(overlaps.Load(), "two operations held the file's lock at the same time")
	suite.Zero(tableSize(t), "the idle entry must be removed")
}

// A tryLock that finds the lock busy must leave removing the entry to the operation that holds the lock, even when
// that operation unlocks while tryLock is running.
func (suite *fileTableTestSuite) TestFailedTryLockLeavesNoIdleEntry() {
	t := newFileTable()
	for round := 0; round < 10000; round++ {
		held := t.lock("file")
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if e, ok := t.tryLock("file"); ok {
					t.unlock(e)
				}
			}()
		}
		close(start)
		t.unlock(held)
		wg.Wait()
		suite.Require().Zero(tableSize(t), "round %d left the idle entry", round)
	}
}

// A pending chmod is recorded only for a file with a local copy, and goes away with the copy. So a Chmod that found a
// copy which was deleted before it recorded the pending chmod leaves no entry behind.
func (suite *fileTableTestSuite) TestPendingChmodNeedsLocalCopy() {
	local := &localStore{dir: suite.T().TempDir(), dirPerm: 0755}
	t := newFileTable()

	t.setChmodPending("deleted", local)
	suite.Zero(tableSize(t), "a file without a local copy must not get an entry")

	suite.Require().NoError(os.WriteFile(filepath.Join(local.dir, "cached"), nil, 0600))
	t.setChmodPending("cached", local)
	e := t.lock("cached")
	suite.True(e.chmodPending.Load())
	suite.Require().NoError(t.deleteLocalCopy(e, local))
	suite.False(e.chmodPending.Load())
	t.unlock(e)
	suite.Zero(tableSize(t), "the entry must go away with the local copy")
}

// Only a missing local copy skips the pending chmod. After another lstat error the copy may still exist, and without
// the flag the next upload wouldn't send its mode to storage.
func (suite *fileTableTestSuite) TestPendingChmodKeptWhenCopyCantBeChecked() {
	local := &localStore{dir: suite.T().TempDir(), dirPerm: 0755}
	t := newFileTable()

	// ENAMETOOLONG stands in for errors such as EIO, which a test can't cause.
	name := strings.Repeat("x", 256)
	_, err := local.lstat(name)
	suite.Require().ErrorIs(err, syscall.ENAMETOOLONG)

	t.setChmodPending(name, local)
	e := t.lock(name)
	suite.True(e.chmodPending.Load())
	t.unlock(e)
}

// Chmod doesn't take the file's lock, so setChmodPending can run while an operation deletes the local copy. Whichever
// comes first, the pending chmod mustn't outlive the copy and keep the file's entry.
func (suite *fileTableTestSuite) TestPendingChmodRacingDeletion() {
	local := &localStore{dir: suite.T().TempDir(), dirPerm: 0755}
	t := newFileTable()
	for round := 0; round < 2000; round++ {
		suite.Require().NoError(os.WriteFile(filepath.Join(local.dir, "file"), nil, 0600))
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			t.setChmodPending("file", local)
		}()
		go func() {
			defer wg.Done()
			<-start
			e := t.lock("file")
			suite.NoError(t.deleteLocalCopy(e, local))
			t.unlock(e)
		}()
		close(start)
		wg.Wait()
		suite.Require().Zero(tableSize(t), "round %d left an entry", round)
	}
}

// Deleting the local copy marks it stale until the operation that deletes it unlocks the file, so that eviction and
// the purge after fsync don't let GetAttr, ReadDir and StreamDir use a copy that is being deleted.
func (suite *fileTableTestSuite) TestDeletingLocalCopyMakesItStale() {
	local := &localStore{dir: suite.T().TempDir(), dirPerm: 0755}
	t := newFileTable()
	suite.Require().NoError(os.WriteFile(filepath.Join(local.dir, "file"), nil, 0600))

	e := t.lock("file")
	e.addHandle(&openFile{}) // keeps the entry after unlock
	suite.Require().NoError(t.deleteLocalCopy(e, local))
	suite.True(t.localStale("file"))
	t.unlock(e)
	suite.False(t.localStale("file"))
}

// A cached file keeps its entry, and the entry goes away when the file leaves the cache.
func (suite *fileTableTestSuite) TestCachedFileKeepsEntry() {
	t := newFileTable()
	t.used("uncached")
	t.used("evicted")
	suite.Equal(2, tableSize(t))

	t.uncache("uncached")
	suite.Equal([]string{"evicted"}, t.takeUnused(later(time.Now()), 10))
	suite.Zero(tableSize(t), "files that left the cache must not keep their entries")
}

// checkCached checks that each cached file is listed once, with the entry that the table has for it.
func (suite *fileTableTestSuite) checkCached(t *fileTable) {
	t.mu.Lock()
	defer t.mu.Unlock()
	listed := make(map[string]bool)
	for elem := t.cached.Front(); elem != nil; elem = elem.Next() {
		e := elem.Value.(*fileEntry)
		suite.Require().False(listed[e.name], "%s is listed twice", e.name)
		listed[e.name] = true
		suite.Require().Same(elem, e.cached, "%s doesn't know its place in the list", e.name)
		v, ok := t.entries.Load(e.name)
		suite.Require().True(ok && v.(*fileEntry) == e, "%s is listed with an entry that the table doesn't have", e.name)
	}
	t.entries.Range(func(_, v any) bool {
		e := v.(*fileEntry)
		suite.Require().Equal(e.cached != nil, listed[e.name], "%s is cached but not listed", e.name)
		return true
	})
}

// Hits, evictions and operations on the same files can run at the same time: each cached file stays listed once, with
// its entry, and the entries go away once the files leave the cache.
func (suite *fileTableTestSuite) TestConcurrentCacheChanges() {
	t := newFileTable()
	names := []string{"a", "b", "c", "d"}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 5000; i++ {
				name := names[(w+i)%len(names)]
				switch (7*w + i) % 5 {
				case 0:
					t.used(name)
				case 1:
					t.uncache(name)
				case 2:
					t.takeUnused(time.Now(), 2)
				case 3:
					e := t.lock(name)
					t.used(name)
					t.unlock(e)
				case 4:
					if e, ok := t.tryLock(name); ok {
						t.uncache(name)
						t.unlock(e)
					}
				}
			}
		}(w)
	}
	wg.Wait()

	suite.checkCached(t)
	for _, name := range names {
		t.uncache(name)
	}
	suite.Zero(tableSize(t), "files that left the cache must not keep their entries")
}

func TestFileTableTestSuite(t *testing.T) {
	suite.Run(t, new(fileTableTestSuite))
}
