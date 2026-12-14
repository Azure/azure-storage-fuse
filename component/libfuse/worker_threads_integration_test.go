//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"golang.org/x/sys/unix"
)

/*
Worker threads

libfuse serves every request on a worker thread, and the request holds that thread for as long as the storage call
behind it takes. The tests and benchmarks in this file mount FUSE in-process over workerTestBackend, whose calls block
or take a fixed time like calls to a slow or distant storage account, and check that the worker threads are not the
bottleneck:
  - requests are served in parallel, by up to max-fuse-threads workers (TestRequestsUseAllWorkers, TestWorkersCapped)
  - writeback stuck in storage calls leaves workers for lookups (TestLookupsDuringBlockedWriteback, issue #2513)
  - BenchmarkLatencyBoundReads measures the read throughput when every read waits for its storage call

How many workers serve requests depends on the libfuse that is loaded, not on the one blobfuse2 is built with:
libfuse 3.12 and later cap the workers, and served blobfuse2 with 10 of them until it passed max-fuse-threads as
"-o max_threads", see "Worker threads" in libfuse.go. make test-libfuse-runtimes runs these tests and benchmarks with
the libfuse versions of the supported distributions, see test/scripts/libfuse_runtime_matrix.sh. With an upstream build
of libfuse 3.12.0 to 3.14.0, which ignores "-o max_threads", the tests fail.
*/

const (
	dirPrefix   = "dir-"   // directories, in which lookups of stall- names block until releaseLookups
	stallPrefix = "stall-" // see dirPrefix
	filePrefix  = "file-"  // files of fileSize bytes
)

// inFlight counts the calls in progress, and the most that were in progress at once
type inFlight struct {
	cur, peak atomic.Int64
}

func (c *inFlight) enter() {
	n := c.cur.Add(1)
	for p := c.peak.Load(); n > p && !c.peak.CompareAndSwap(p, n); p = c.peak.Load() {
	}
}

func (c *inFlight) leave() {
	c.cur.Add(-1)
}

// workerTestBackend is a pipeline component that answers like a storage account that is slow to answer: lookups of
// stall- names in dir- directories block until releaseLookups, writes block until releaseWrites, and every read takes
// readDelay. Each of these calls holds a libfuse worker thread while it is in flight.
type workerTestBackend struct {
	internal.BaseComponent
	fileSize  int64
	readDelay time.Duration

	lookupGate, writeGate chan struct{}
	lookupOnce, writeOnce sync.Once
	created               sync.Map // names of the files created through the mount

	lookups, writes, reads inFlight
}

func newWorkerTestBackend() *workerTestBackend {
	return &workerTestBackend{lookupGate: make(chan struct{}), writeGate: make(chan struct{})}
}

func (b *workerTestBackend) releaseLookups() {
	b.lookupOnce.Do(func() { close(b.lookupGate) })
}

func (b *workerTestBackend) releaseWrites() {
	b.writeOnce.Do(func() { close(b.writeGate) })
}

func (b *workerTestBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	attr := &internal.ObjAttr{Path: options.Name, Name: options.Name, Mode: 0644, Mtime: time.Unix(1700000000, 0)}
	switch {
	case strings.HasPrefix(path.Base(options.Name), stallPrefix):
		b.lookups.enter()
		defer b.lookups.leave()
		<-b.lookupGate
	case strings.HasPrefix(options.Name, dirPrefix) && !strings.Contains(options.Name, "/"):
		attr.Flags.Set(internal.PropFlagIsDir)
		attr.Mode = os.ModeDir | 0755
	case strings.HasPrefix(options.Name, filePrefix):
		attr.Size = b.fileSize
	default:
		if _, found := b.created.Load(options.Name); !found {
			return nil, syscall.ENOENT
		}
	}
	return attr, nil
}

func (b *workerTestBackend) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	b.created.Store(options.Name, true)
	return handlemap.NewHandle(options.Name), nil
}

func (b *workerTestBackend) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	handle := handlemap.NewHandle(options.Name)
	if strings.HasPrefix(options.Name, filePrefix) {
		handle.Size = b.fileSize
	}
	return handle, nil
}

func (b *workerTestBackend) WriteFile(options *internal.WriteFileOptions) (int, error) {
	b.writes.enter()
	defer b.writes.leave()
	<-b.writeGate
	return len(options.Data), nil
}

func (b *workerTestBackend) ReadInBuffer(options *internal.ReadInBufferOptions) (int, error) {
	b.reads.enter()
	defer b.reads.leave()
	time.Sleep(b.readDelay)
	if options.Offset >= b.fileSize {
		return 0, io.EOF
	}
	return int(min(int64(len(options.Data)), b.fileSize-options.Offset)), nil
}

// waitSteady waits until c has not changed for half a second, and returns its value. It gives up after timeout.
func waitSteady(c *atomic.Int64, timeout time.Duration) int64 {
	const steadyFor = 500 * time.Millisecond
	deadline := time.Now().Add(timeout)
	last, since := c.Load(), time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if n := c.Load(); n != last {
			last, since = n, time.Now()
		} else if n > 0 && time.Since(since) >= steadyFor {
			break
		}
	}
	return last
}

// inParallel runs f(0) to f(n-1) in parallel. The returned channel receives the first error, or nil, once all of
// them have returned.
func inParallel(n int, f func(i int) error) <-chan error {
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs <- f(i) })
	}
	done := make(chan error, 1)
	go func() {
		wg.Wait()
		close(errs)
		var first error
		for err := range errs {
			if first == nil {
				first = err
			}
		}
		done <- first
	}()
	return done
}

// within waits up to timeout for done and returns what it received
func within(done <-chan error, timeout time.Duration) error {
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("did not return within %v", timeout)
	}
}

// statInParallel looks up n new names with prefix in dir, in parallel
func statInParallel(dir, prefix string, n int) <-chan error {
	return inParallel(n, func(i int) error {
		_, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%s%d", prefix, i)))
		return err
	})
}

// stallInParallel starts n lookups that block in the backend until releaseLookups. Each is in its own directory:
// libfuse before 3.17 does not let the kernel look up names of one directory in parallel.
func stallInParallel(dir string, n int) <-chan error {
	return inParallel(n, func(i int) error {
		_, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%s%d", dirPrefix, i), stallPrefix+"0"))
		return err
	})
}

// workerThreadsIntegrationSuite checks that the libfuse worker threads keep serving requests while others wait in
// storage calls. See "Worker threads" above.
//
// Run with:
//
//	make test-integration TEST_FLAGS='-run TestWorkerThreadsIntegration -v'
type workerThreadsIntegrationSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (s *workerThreadsIntegrationSuite) SetupSuite() {
	s.T().Logf("libfuse %s", libfuseVersion())
}

func (s *workerThreadsIntegrationSuite) SetupTest() {
	s.assert = assert.New(s.T())
	s.Require().NoError(log.SetDefaultLogger("silent", common.LogConfig{}))
}

// mount mounts FUSE over backend with the libfuse section cfg, and unmounts it when the test ends. Writes that are
// still blocked in the backend are released first, so that the mount is not busy.
func (s *workerThreadsIntegrationSuite) mount(backend *workerTestBackend, cfg string) *integrationHarness {
	h := newIntegrationHarness(s.T(), backend, cfg)
	h.start(s.T())
	s.T().Cleanup(func() {
		backend.releaseLookups()
		backend.releaseWrites()
		h.stop(s.T())
	})
	return h
}

// TestRequestsUseAllWorkers blocks lookups in the backend and checks that libfuse passes all 64 of them to the backend
// at once, as the default max-fuse-threads of 128 allows. With libfuse 3.12 and later, only 10 got through before
// blobfuse2 passed max-fuse-threads as "-o max_threads".
func (s *workerThreadsIntegrationSuite) TestRequestsUseAllWorkers() {
	const lookups = 64
	backend := newWorkerTestBackend()
	h := s.mount(backend, "")

	done := stallInParallel(h.MountDir, lookups)
	served := waitSteady(&backend.lookups.cur, 10*time.Second)
	backend.releaseLookups()

	s.assert.NoError(within(done, 30*time.Second))
	s.assert.Equal(int64(lookups), served, "lookups in the backend at once with libfuse %s", libfuseVersion())
}

// TestWorkersCapped checks that libfuse 3.12 and later serve requests with at most max-fuse-threads workers. Older
// libfuse starts workers on demand, so all lookups reach the backend.
func (s *workerThreadsIntegrationSuite) TestWorkersCapped() {
	const maxThreads, lookups = 8, 24
	backend := newWorkerTestBackend()
	h := s.mount(backend, fmt.Sprintf("libfuse:\n  max-fuse-threads: %d\n", maxThreads))

	done := stallInParallel(h.MountDir, lookups)
	served := waitSteady(&backend.lookups.cur, 10*time.Second)
	backend.releaseLookups()

	s.assert.NoError(within(done, 30*time.Second))
	expected := int64(lookups)
	if libfuseVersionAtLeast(libfuseVersion(), 3, 12, 0) {
		expected = maxThreads
	}
	s.assert.Equal(expected, served, "lookups in the backend at once with libfuse %s", libfuseVersion())
}

// TestLookupsDuringBlockedWriteback writes files through the writeback cache while the backend blocks every write, as
// when uploads wait for bandwidth, and checks that lookups of other files are still answered. The kernel writes the
// cached data back in background requests, and keeps at most max_background of them in flight, each holding a worker
// until its write returns. Lookups thus find a free worker only if max_background is below the worker cap (#2513).
func (s *workerThreadsIntegrationSuite) TestLookupsDuringBlockedWriteback() {
	for _, tc := range []struct {
		name    string
		config  string
		writers int
	}{
		// More writers than background requests in flight, so that the kernel keeps max_background of them blocked
		{"default", "", 2 * defaultMaxFuseThreads},
		{"max-fuse-threads 16", "libfuse:\n  max-fuse-threads: 16\n", 32},
	} {
		s.Run(tc.name, func() { s.lookupsDuringBlockedWriteback(tc.config, tc.writers) })
	}
}

func (s *workerThreadsIntegrationSuite) lookupsDuringBlockedWriteback(cfg string, writers int) {
	check := assert.New(s.T()) // s.assert reports to the parent test
	backend := newWorkerTestBackend()
	h := s.mount(backend, cfg)

	data := make([]byte, 256*1024)
	// Closing a file waits until its cached data is written back
	written := inParallel(writers, func(i int) error {
		return os.WriteFile(filepath.Join(h.MountDir, fmt.Sprintf("new-%d", i)), data, 0644)
	})
	blocked := waitSteady(&backend.writes.cur, 10*time.Second)
	s.Require().Positive(blocked, "no write reached the backend")

	for i := range 5 {
		// A new name each time, so that the kernel cannot answer the lookup from its cache
		done := statInParallel(h.MountDir, fmt.Sprintf("%sprobe-%d-", filePrefix, i), 1)
		if !check.NoError(within(done, 5*time.Second), "lookup while %d writes were blocked in the backend: max-fuse-threads %d, max_background %d, libfuse %s",
			blocked, h.lf.maxFuseThreads, h.lf.maxBackground, libfuseVersion()) {
			break
		}
	}

	backend.releaseWrites()
	check.NoError(within(written, 30*time.Second))
}

func TestWorkerThreadsIntegration(t *testing.T) {
	suite.Run(t, new(workerThreadsIntegrationSuite))
}

// BenchmarkLatencyBoundReads reads through a mount whose backend takes a fixed time for every read, as a distant
// storage account would. Throughput then depends only on how many reads libfuse serves at once:
//   - direct: 128 threads read 4 KiB at random offsets with direct-io, so that every read is a request its thread
//     waits for. At most max-fuse-threads of them are served at once.
//   - buffered: 64 threads read files sequentially, 1 MiB at a time, through the page cache. The kernel reads ahead in
//     background requests, at most max_background of them at once.
//
// Both report the throughput and reads-in-flight, the most reads that were in the backend at once.
func BenchmarkLatencyBoundReads(b *testing.B) {
	if err := log.SetDefaultLogger("silent", common.LogConfig{}); err != nil {
		b.Fatal(err)
	}
	b.Logf("libfuse %s", libfuseVersion())

	b.Run("direct", func(b *testing.B) {
		const readers, readSize = 128, 4096
		backend := newWorkerTestBackend()
		backend.fileSize, backend.readDelay = 64*1024*1024, 10*time.Millisecond
		h := newIntegrationHarness(b, backend, "libfuse:\n  direct-io: true\n")
		h.start(b)
		defer h.stop(b)

		files := make([]*os.File, readers)
		for i := range files {
			f, err := os.Open(filepath.Join(h.MountDir, fmt.Sprintf("%s%d", filePrefix, i)))
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			files[i] = f
		}

		var next atomic.Int64
		b.ResetTimer()
		err := within(inParallel(readers, func(i int) error {
			buf := make([]byte, readSize)
			for next.Add(1) <= int64(b.N) {
				if _, err := files[i].ReadAt(buf, rand.Int64N(backend.fileSize/readSize)*readSize); err != nil {
					return err
				}
			}
			return nil
		}), 10*time.Minute)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "reads/s")
		b.ReportMetric(float64(backend.reads.peak.Load()), "reads-in-flight")
	})

	b.Run("buffered", func(b *testing.B) {
		const readers, readSize = 64, 1024 * 1024
		backend := newWorkerTestBackend()
		backend.fileSize, backend.readDelay = 8*readSize, 50*time.Millisecond
		h := newIntegrationHarness(b, backend, "")
		h.start(b)
		defer h.stop(b)

		// Every file is read once, so that each read is served by the backend rather than from the page cache
		var next, files atomic.Int64
		b.ResetTimer()
		err := within(inParallel(readers, func(int) error {
			buf := make([]byte, readSize)
			var f *os.File
			var offset int64
			for next.Add(1) <= int64(b.N) {
				if f == nil {
					var err error
					if f, err = os.Open(filepath.Join(h.MountDir, fmt.Sprintf("%sbuffered-%d", filePrefix, files.Add(1)))); err != nil {
						return err
					}
					offset = 0
				}
				_, err := io.ReadFull(f, buf)
				if offset += readSize; offset == backend.fileSize || err != nil {
					// Drop the file from the page cache, so that the benchmark does not fill memory
					_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
					f.Close()
					f = nil
				}
				if err != nil {
					return err
				}
			}
			if f != nil {
				f.Close()
			}
			return nil
		}), 10*time.Minute)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(b.N)*readSize/(1024*1024)/b.Elapsed().Seconds(), "MiB/s")
		b.ReportMetric(float64(backend.reads.peak.Load()), "reads-in-flight")

		// Unmounting would abort the readahead that is still in the backend
		for deadline := time.Now().Add(10 * time.Second); backend.reads.cur.Load() > 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	})
}
