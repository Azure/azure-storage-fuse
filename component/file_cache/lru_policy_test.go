// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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

func (suite *lruPolicyTestSuite) TestCacheValid() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.True(ok)
	suite.assert.NotNil(n)
	node := n.(*lruNode)
	suite.assert.Equal("temp", node.name)
	suite.assert.Equal(1, node.usage)
}

func (suite *lruPolicyTestSuite) TestConcurrentCacheMissesShareNode() {
	defer suite.cleanupTest()
	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy())
	p.validateChan = nil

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

		suite.Require().Equal([]string{"temp", "__", "##"}, suite.listNodes())
		p.CachePurge("temp")
		suite.Require().False(p.IsCached("temp"))
		suite.Require().Equal([]string{"__", "##"}, suite.listNodes())
	}
}

func (suite *lruPolicyTestSuite) TestCacheInvalidate() {
	defer suite.cleanupTest()
	f, _ := os.Create(filepath.Join(suite.cachePath, "temp"))
	f.Close()
	suite.policy.CacheValid("temp")
	suite.policy.CacheInvalidate("temp") // this is equivalent to purge since timeout=0

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.False(ok)
	suite.assert.Nil(n)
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

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.True(ok)
	suite.assert.NotNil(n)
	node := n.(*lruNode)
	suite.assert.Equal("temp", node.name)
	suite.assert.Equal(1, node.usage)
}

func (suite *lruPolicyTestSuite) TestCachePurge() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")
	suite.policy.CachePurge("temp")

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.False(ok)
	suite.assert.Nil(n)
}

// A hit that CacheValid queued before the file was purged must not add the file back.
func (suite *lruPolicyTestSuite) TestQueuedHitDoesNotRestorePurgedFile() {
	defer suite.cleanupTest()

	p := suite.policy
	suite.Require().NoError(p.ShutdownPolicy())
	p.done = make(chan struct{})
	p.stopOnce = sync.Once{}

	p.CacheValid("temp")
	p.CacheValid("temp")
	suite.Require().Len(p.validateChan, 1)
	p.CachePurge("temp")

	p.wg.Add(1)
	go p.asyncCacheValid()
	suite.Require().Eventually(func() bool {
		return len(p.validateChan) == 0
	}, 5*time.Second, time.Millisecond)
	suite.Require().NoError(p.ShutdownPolicy())

	suite.False(p.IsCached("temp"))
	suite.NotContains(suite.listNodes(), "temp")
}

func (suite *lruPolicyTestSuite) TestStaleNodeDoesNotReplaceCurrentEntry() {
	defer suite.cleanupTest()

	p := suite.policy
	p.cacheValidate("temp")
	stale, found := p.nodeMap.Load("temp")
	suite.Require().True(found)
	p.removeNode("temp")
	p.cacheValidate("temp")
	current, found := p.nodeMap.Load("temp")
	suite.Require().True(found)

	p.moveToFront(stale.(*lruNode))

	suite.Same(current, p.head)
	suite.Equal([]string{"temp", "__", "##"}, suite.listNodes())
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

// When an expiry pass stops at max-eviction, the files it leaves behind must stay correctly linked,
// including after one of them is used again or purged.
func (suite *lruPolicyTestSuite) TestPartialEvictionKeepsListLinked() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	suite.setupTestHelper(cachePolicyConfig{
		local:         &localStore{dir: suite.cachePath},
		maxEviction:   2,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		files:         newFileTable(),
	})
	p := suite.policy

	for _, name := range []string{"a", "b", "c", "d"} {
		p.CacheValid(name)
	}
	// Expire all four files, then evict only the two newest because max-eviction is 2.
	p.updateMarker()
	p.updateMarker()
	p.deleteExpiredNodes()
	suite.Equal([]string{"__", "##", "b", "a"}, suite.listNodes())

	p.cacheValidate("b")
	suite.Equal([]string{"b", "__", "##", "a"}, suite.listNodes())

	p.removeNode("a")
	suite.Equal([]string{"b", "__", "##"}, suite.listNodes())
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

// TestShutdownDoesNotHangWhenValidateQueueFull verifies ShutdownPolicy completes when
// asyncCacheValid has exited via done while clearCache calls CacheValid on an open file
// already present in nodeMap with a full validateChan.
func (suite *lruPolicyTestSuite) TestShutdownDoesNotHangWhenValidateQueueFull() {
	defer suite.cleanupTest()

	p := suite.policy
	const busy = "busy"
	suite.Require().NoError(os.WriteFile(filepath.Join(suite.cachePath, busy), []byte("content"), 0600))

	entry := p.files.lock(busy)
	entry.addHandle(&openFile{}) // an open handle keeps the file from being deleted
	p.files.unlock(entry)

	// Ensure busy is already in nodeMap so CacheValid takes the validateChan path.
	p.cacheValidate(busy)

	// Hold purgeLock while waking clearCache so clearCache enters the purge branch and waits
	// at takePurges() before ShutdownPolicy closes done.
	p.purgeLock.Lock()
	var unlockOnce sync.Once
	unlockPurge := func() {
		unlockOnce.Do(p.purgeLock.Unlock)
	}
	defer unlockPurge()
	p.purgePending[busy] = struct{}{}
	p.purgeSignal <- struct{}{}
	suite.Require().Eventually(func() bool {
		return len(p.purgeSignal) == 0
	}, time.Second, time.Millisecond)

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- p.ShutdownPolicy()
	}()

	// Wait for ShutdownPolicy to close done, then keep validateChan full until shutdown
	// finishes so deleteItem -> CacheValid hits a full queue after asyncCacheValid exits.
	suite.Require().Eventually(func() bool {
		select {
		case <-p.done:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)

	stopFill := make(chan struct{})
	var fillWG sync.WaitGroup
	fillWG.Add(1)
	go func() {
		defer fillWG.Done()
		for {
			select {
			case p.validateChan <- busy:
			case <-stopFill:
				return
			}
		}
	}()
	defer func() {
		close(stopFill)
		fillWG.Wait()
	}()

	suite.Require().Eventually(func() bool {
		return len(p.validateChan) == cap(p.validateChan)
	}, time.Second, time.Millisecond)

	unlockPurge()

	select {
	case err := <-shutdownDone:
		suite.assert.NoError(err)
	case <-time.After(2 * time.Second):
		suite.FailNow("ShutdownPolicy hung when validateChan was full")
	}
}

// listNodes returns the names in the LRU list, failing on a loop or a broken back link.
func (suite *lruPolicyTestSuite) listNodes() []string {
	var names []string
	var prev *lruNode
	seen := make(map[*lruNode]bool)
	for node := suite.policy.head; node != nil; node = node.next {
		suite.Require().False(seen[node], "LRU list loops back to %s", node.name)
		suite.Require().Same(prev, node.prev, "wrong back link at %s", node.name)
		seen[node] = true
		names = append(names, node.name)
		prev = node
	}
	return names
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
