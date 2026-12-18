// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type lruPolicyTestSuite struct {
	suite.Suite
	assert    *assert.Assertions
	policy    *lruPolicy
	cachePath string
}

func (suite *lruPolicyTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	suite.assert = assert.New(suite.T())
	suite.cachePath = filepath.Join(suite.T().TempDir(), "file_cache")

	err = os.Mkdir(suite.cachePath, fs.FileMode(0777))
	suite.assert.NoError(err)

	cfg := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  0,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}

	suite.setupTestHelper(cfg)
}

func (suite *lruPolicyTestSuite) setupTestHelper(cfg cachePolicyConfig) {
	suite.policy = NewLRUPolicy(cfg).(*lruPolicy)

	err := suite.policy.StartPolicy()
	suite.assert.NoError(err)
}

func (suite *lruPolicyTestSuite) cleanupTest() {
	if suite.policy != nil {
		err := suite.policy.ShutdownPolicy()
		suite.assert.NoError(err)
		suite.policy = nil
	}

	os.RemoveAll(suite.cachePath)
}

func (suite *lruPolicyTestSuite) TestDefault() {
	defer suite.cleanupTest()
	suite.assert.Equal("lru", suite.policy.Name())
	suite.assert.EqualValues(0, suite.policy.cacheTimeout) // cacheTimeout does not change
	suite.assert.EqualValues(defaultMaxEviction, suite.policy.maxEviction)
	suite.assert.Equal(0, int(suite.policy.maxSizeMB))
	suite.assert.Equal(defaultMaxThreshold, int(suite.policy.highThreshold))
	suite.assert.Equal(defaultMinThreshold, int(suite.policy.lowThreshold))
}

func (suite *lruPolicyTestSuite) TestUpdateConfig() {
	defer suite.cleanupTest()
	config := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  120,
		maxEviction:   100,
		maxSizeMB:     10,
		highThreshold: 70,
		lowThreshold:  20,
		files:         newFileTable(),
	}
	err := suite.policy.UpdateConfig(config)
	suite.assert.NoError(err)

	suite.assert.NotEqualValues(120, suite.policy.cacheTimeout) // cacheTimeout does not change
	suite.assert.EqualValues(0, suite.policy.cacheTimeout)      // cacheTimeout does not change
	suite.assert.EqualValues(100, suite.policy.maxEviction)
	suite.assert.Equal(10, int(suite.policy.maxSizeMB))
	suite.assert.Equal(70, int(suite.policy.highThreshold))
	suite.assert.Equal(20, int(suite.policy.lowThreshold))
}

// A hit adds a file to the cached files, or moves it to the front of them.
func (suite *lruPolicyTestSuite) TestCacheValid() {
	defer suite.cleanupTest()
	for _, name := range []string{"a", "b", "a"} {
		suite.policy.CacheValid(name)
	}

	suite.True(suite.policy.IsCached("a"))
	suite.Equal([]string{"a", "b"}, suite.policy.files.cachedNames())
}

// Hits that several operations make at once on a file that isn't cached add it once.
func (suite *lruPolicyTestSuite) TestConcurrentHitsCacheFileOnce() {
	defer suite.cleanupTest()
	p := suite.policy

	for range 128 {
		start := make(chan struct{})
		var ready, done sync.WaitGroup
		for range 32 {
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Done()
				<-start
				p.CacheValid("temp")
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()

		suite.Require().Equal([]string{"temp"}, p.files.cachedNames())
		p.CachePurge("temp")
		suite.Require().False(p.IsCached("temp"))
		suite.Require().Empty(p.files.cachedNames())
	}
}

func (suite *lruPolicyTestSuite) TestCacheInvalidate() {
	defer suite.cleanupTest()
	f, _ := os.Create(filepath.Join(suite.cachePath, "temp"))
	f.Close()
	suite.policy.CacheValid("temp")
	suite.policy.CacheInvalidate("temp") // this is equivalent to purge since timeout=0

	suite.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestCacheInvalidateTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  1,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}

	suite.setupTestHelper(config)

	suite.policy.CacheValid("temp")
	suite.policy.CacheInvalidate("temp")

	suite.True(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestCachePurge() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")
	suite.policy.CachePurge("temp")

	suite.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestPurgeRetriesBusyFile() {
	defer suite.cleanupTest()

	name := filepath.Join("dir", "busy")
	path := filepath.Join(suite.cachePath, name)
	suite.Require().NoError(os.Mkdir(filepath.Dir(path), 0777))
	suite.Require().NoError(os.WriteFile(path, []byte("content"), 0600))

	entry := suite.policy.files.lock(name)
	suite.False(suite.policy.deleteItem(name), "deleteItem must not wait for a busy file lock")

	suite.policy.CachePurge(name)
	suite.Never(func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 300*time.Millisecond, 10*time.Millisecond)

	suite.policy.files.unlock(entry)
	suite.Eventually(func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
}

// deleteItem must never delete the cache directory itself or anything outside it.
func (suite *lruPolicyTestSuite) TestDeleteItemStaysInCacheDir() {
	defer suite.cleanupTest()

	outside := filepath.Join(filepath.Dir(suite.cachePath), "outside")
	suite.Require().NoError(os.WriteFile(outside, []byte("content"), 0600))

	for _, name := range []string{"", ".", "dir/..", "../outside"} {
		suite.True(suite.policy.deleteItem(name), name)
	}
	suite.DirExists(suite.cachePath)
	suite.FileExists(outside)
}

// A busy file must wait for the retry timer instead of being retried on every new cleanup request.
func (suite *lruPolicyTestSuite) TestNewPurgesDoNotRetryBusyFile() {
	interval := purgeRetryInterval
	defer func() { purgeRetryInterval = interval }()
	defer suite.cleanupTest()
	suite.cleanupTest()

	purgeRetryInterval = time.Hour
	suite.setupTestHelper(cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		maxEviction:   defaultMaxEviction,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	})
	suite.Require().NoError(os.MkdirAll(suite.cachePath, 0777))

	purgeAndWait := func(name string) {
		path := filepath.Join(suite.cachePath, name)
		suite.Require().NoError(os.WriteFile(path, []byte("content"), 0600))
		suite.policy.CachePurge(name)
		suite.Require().Eventually(func() bool {
			_, err := os.Stat(path)
			return os.IsNotExist(err)
		}, 5*time.Second, 10*time.Millisecond)
	}

	busy := filepath.Join(suite.cachePath, "busy")
	suite.Require().NoError(os.WriteFile(busy, []byte("content"), 0600))
	entry := suite.policy.files.lock("busy")
	suite.policy.CachePurge("busy")
	// The worker handles one batch at a time, so once two later requests are done it has tried the busy file.
	purgeAndWait("first")
	purgeAndWait("second")
	suite.policy.files.unlock(entry)

	purgeAndWait("third")
	_, err := os.Stat(busy)
	suite.NoError(err, "a new cleanup request retried the busy file before its retry timer")
}

func (suite *lruPolicyTestSuite) TestIsCached() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")

	suite.assert.True(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestIsCachedFalse() {
	defer suite.cleanupTest()
	suite.assert.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  1,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}

	suite.setupTestHelper(config)

	suite.policy.CacheValid("temp")

	time.Sleep(5 * time.Second) // Wait for time > cacheTimeout, the file should no longer be cached

	suite.assert.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestMaxEvictionDefault() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  1,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}

	suite.setupTestHelper(config)

	for i := 1; i < 5000; i++ {
		suite.policy.CacheValid("temp" + fmt.Sprint(i))
	}

	time.Sleep(5 * time.Second) // Wait for time > cacheTimeout, the file should no longer be cached

	for i := 1; i < 5000; i++ {
		suite.assert.False(suite.policy.IsCached("temp" + fmt.Sprint(i)))
	}
}

func (suite *lruPolicyTestSuite) TestMaxEviction() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		cacheTimeout:  1,
		maxEviction:   5,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}

	suite.setupTestHelper(config)

	for i := 1; i < 5; i++ {
		suite.policy.CacheValid("temp" + fmt.Sprint(i))
	}

	time.Sleep(5 * time.Second) // Wait for time > cacheTimeout, the file should no longer be cached

	for i := 1; i < 5; i++ {
		suite.assert.False(suite.policy.IsCached("temp" + fmt.Sprint(i)))
	}
}

// later returns the time once the clock has moved on from t, so that a file used before t was used before it.
func later(t time.Time) time.Time {
	for {
		if now := time.Now(); now.After(t) {
			return now
		}
	}
}

// cacheFiles creates local copies of the named files, and uses them in this order.
func (suite *lruPolicyTestSuite) cacheFiles(names ...string) {
	for _, name := range names {
		suite.Require().NoError(os.WriteFile(filepath.Join(suite.cachePath, name), nil, 0600))
		suite.policy.CacheValid(name)
	}
}

// localCopies returns the names of the files in the cache directory.
func (suite *lruPolicyTestSuite) localCopies() []string {
	entries, err := os.ReadDir(suite.cachePath)
	suite.Require().NoError(err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A pass evicts the files that weren't used since the previous pass, and keeps the others.
func (suite *lruPolicyTestSuite) TestPassEvictsFilesNotUsedSincePreviousPass() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy()) // the test runs the passes itself

	suite.cacheFiles("unused", "used")
	p.lastPass = later(time.Now())
	p.CacheValid("used")
	p.evictUnused()

	suite.Equal([]string{"used"}, p.files.cachedNames())
	suite.Equal([]string{"used"}, suite.localCopies())
}

// When max-eviction caps a pass, the pass evicts the least recently used files, and the others stay cached until a
// later pass.
func (suite *lruPolicyTestSuite) TestCappedPassEvictsLeastRecentlyUsedFirst() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy()) // the test runs the passes itself
	p.maxEviction = 2

	suite.cacheFiles("a", "b", "c", "d")
	p.lastPass = later(time.Now())
	p.evictUnused()
	suite.Equal([]string{"d", "c"}, p.files.cachedNames())
	suite.Equal([]string{"c", "d"}, suite.localCopies())

	p.evictUnused()
	suite.Empty(p.files.cachedNames())
	suite.Empty(suite.localCopies())
}

// A pass doesn't evict a file with open handles: the file stays cached as if it was used.
func (suite *lruPolicyTestSuite) TestPassKeepsOpenFile() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy()) // the test runs the passes itself

	suite.cacheFiles("open", "closed")
	entry := p.files.lock("open")
	entry.addHandle(&openFile{})
	p.files.unlock(entry)
	p.lastPass = later(time.Now())
	p.evictUnused()

	suite.Equal([]string{"open"}, p.files.cachedNames())
	suite.Equal([]string{"open"}, suite.localCopies())
}

// A file that is used while a pass evicts it stays cached, with its local copy.
func (suite *lruPolicyTestSuite) TestPassKeepsFileUsedMeanwhile() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy()) // the test runs the passes itself

	suite.cacheFiles("used", "unused")
	names := p.files.takeUnused(later(time.Now()), defaultMaxEviction)
	p.CacheValid("used")
	p.evict(names)

	suite.Equal([]string{"used"}, p.files.cachedNames())
	suite.Equal([]string{"used"}, suite.localCopies())
}

// changeTime returns when the file at path last changed.
func (suite *lruPolicyTestSuite) changeTime(path string) time.Time {
	info, err := os.Stat(path)
	suite.Require().NoError(err)
	stat := info.Sys().(*syscall.Stat_t)
	return time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec))
}

// createLaterThan creates the named file in the cache directory with a change time after those of the files at
// paths. The kernel's clock for change times can be coarse, so it changes the file until its change time is later.
func (suite *lruPolicyTestSuite) createLaterThan(name string, paths ...string) string {
	path := filepath.Join(suite.cachePath, name)
	suite.Require().NoError(os.MkdirAll(filepath.Dir(path), 0777))
	suite.Require().NoError(os.WriteFile(path, nil, 0600))
	for _, earlier := range paths {
		for !suite.changeTime(path).After(suite.changeTime(earlier)) {
			suite.Require().NoError(os.Chmod(path, 0600))
		}
	}
	return path
}

// When the cache can have files from an earlier mount, the policy caches them when it starts, the least recently
// changed at the back, so that passes evict them.
func (suite *lruPolicyTestSuite) TestStartCachesFilesOfEarlierMount() {
	defer suite.cleanupTest()
	suite.cleanupTest() // removes the cache directory

	older := suite.createLaterThan("dir/older")
	suite.createLaterThan("newer", older)
	suite.setupTestHelper(cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		maxEviction:   1,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
		reuse:         true,
	})
	p := suite.policy
	suite.Eventually(func() bool {
		return slices.Equal([]string{"newer", "dir/older"}, p.files.cachedNames())
	}, 5*time.Second, 10*time.Millisecond)

	suite.Require().NoError(p.ShutdownPolicy()) // the test runs the pass itself
	p.evictUnused()
	suite.Equal([]string{"newer"}, p.files.cachedNames())
	suite.NoFileExists(older)
}

// Files that are cached already keep their place, files that changed after the policy started belong to this mount,
// which caches them when it uses them, and files deleted since they were found aren't cached.
func (suite *lruPolicyTestSuite) TestEarlierFilesDontReplaceCachedOnes() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy())

	deleted := suite.createLaterThan("deleted")
	unused := suite.createLaterThan("unused", deleted)
	used := suite.createLaterThan("used", unused)
	start := suite.changeTime(suite.createLaterThan("this-mount", used))
	p.CacheValid("used")
	p.done = make(chan struct{})
	files := p.findEarlierFiles(start)
	suite.Require().NoError(os.Remove(deleted))
	p.cacheEarlierFiles(files)

	suite.Equal([]string{"used", "unused"}, p.files.cachedNames())
}

// Purges and hits of a file at once leave it cached at most once. The policy used to keep the cached files in a list
// beside a map, which these could leave inconsistent.
func (suite *lruPolicyTestSuite) TestConcurrentPurgesAndHits() {
	defer suite.cleanupTest()
	p := suite.policy

	for round := 0; round < 2000; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func(hit bool) {
				defer wg.Done()
				<-start
				for range 20 {
					if hit {
						p.CacheValid("temp")
					} else {
						p.CachePurge("temp")
					}
				}
			}(g == 0)
		}
		close(start)
		wg.Wait()

		names := p.files.cachedNames()
		suite.Require().LessOrEqual(len(names), 1, "round %d: temp is listed more than once", round)
		suite.Require().Equal(len(names) == 1, p.IsCached("temp"), "round %d: the list and the table disagree", round)
		p.CachePurge("temp")
	}
}

func (suite *lruPolicyTestSuite) TestShutdownPolicyIdempotent() {
	defer suite.cleanupTest()

	unstarted := NewLRUPolicy(cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		maxEviction:   defaultMaxEviction,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	})
	suite.assert.NoError(unstarted.ShutdownPolicy())

	suite.assert.NoError(suite.policy.ShutdownPolicy())
	suite.assert.NoError(suite.policy.ShutdownPolicy())
}

func TestLRUPolicyTestSuite(t *testing.T) {
	suite.Run(t, new(lruPolicyTestSuite))
}

// startBenchmarkPolicy returns a started policy with files cached files, and their names.
func startBenchmarkPolicy(b *testing.B, files int) (*lruPolicy, []string) {
	if err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}); err != nil {
		b.Fatal(err)
	}
	p := NewLRUPolicy(cachePolicyConfig{
		local:         &localStore{dir: b.TempDir()},
		maxEviction:   defaultMaxEviction,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	}).(*lruPolicy)
	if err := p.StartPolicy(); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = p.ShutdownPolicy() })

	names := make([]string, files)
	for i := range names {
		names[i] = fmt.Sprintf("dir/file%d", i)
		p.CacheValid(names[i])
	}
	return p, names
}

// BenchmarkCacheValidParallel measures the hits that reads, writes and flushes of open files make on cached files.
func BenchmarkCacheValidParallel(b *testing.B) {
	p, names := startBenchmarkPolicy(b, 1024)
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := next.Add(1) * 7919
		for pb.Next() {
			p.CacheValid(names[i%uint64(len(names))])
			i++
		}
	})
}

// BenchmarkOpenLookupParallel measures what OpenFile asks the policy about a cached file, under the file's lock.
func BenchmarkOpenLookupParallel(b *testing.B) {
	p, names := startBenchmarkPolicy(b, 1024)
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := next.Add(1) * 7919
		for pb.Next() {
			name := names[i%uint64(len(names))]
			entry := p.files.lock(name)
			p.CacheValid(name)
			if !p.IsCached(name) {
				b.Errorf("%s isn't cached", name)
			}
			p.files.unlock(entry)
			i++
		}
	})
}
