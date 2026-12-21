//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/attr_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type delayedAttrBackend struct {
	internal.Component
	delay    atomic.Bool
	lookups  atomic.Uint32
	captured chan struct{}
	resume   chan struct{}
}

func (b *delayedAttrBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	attr, err := b.Component.GetAttr(options)
	if options.Name == "file" {
		b.lookups.Add(1)
		if b.delay.CompareAndSwap(true, false) {
			close(b.captured)
			<-b.resume
		}
	}
	return attr, err
}

func TestAttrCacheInflightIntegration(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("negative=%t", missing), func(t *testing.T) {
			storage := t.TempDir()
			storageFile := filepath.Join(storage, "file")
			if !missing {
				require.NoError(t, os.WriteFile(storageFile, []byte("elevenbytes"), 0600))
			}
			next := loopback.NewLoopbackFSComponent()
			backend := &delayedAttrBackend{
				Component: next, captured: make(chan struct{}), resume: make(chan struct{}),
			}
			backend.delay.Store(true)
			cache := attr_cache.NewAttrCacheComponent()
			cache.SetNextComponent(backend)
			cfg := fmt.Sprintf("libfuse:\n  direct-io: true\nattr_cache:\n  timeout-sec: 60\n  no-cache-on-list: true\nloopbackfs:\n  path: %s\n", storage)
			h := newIntegrationHarness(t, cache, cfg)
			require.NoError(t, next.Configure(true))
			require.NoError(t, cache.Configure(true))
			require.NoError(t, cache.Start(context.Background()))
			defer func() { assert.NoError(t, cache.Stop()) }()
			h.start(t)
			defer h.stop(t)
			resume := sync.OnceFunc(func() { close(backend.resume) })
			defer resume()

			done := make(chan error, 1)
			mountFile := filepath.Join(h.MountDir, "file")
			go func() {
				_, err := os.Stat(mountFile)
				done <- err
			}()
			select {
			case <-backend.captured:
			case <-time.After(5 * time.Second):
				t.Fatal("mounted lookup did not reach storage")
			}

			// Complete the pipeline mutation directly: kernel lookup locks can serialize same-path syscalls.
			wantSize := int64(3)
			if missing {
				handle, err := cache.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0600})
				require.NoError(t, err)
				require.NoError(t, cache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
				wantSize = 0
			} else {
				require.NoError(t, cache.TruncateFile(internal.TruncateFileOptions{Name: "file", NewSize: wantSize}))
			}
			resume()
			select {
			case err := <-done:
				if missing {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("mounted lookup did not finish")
			}
			stored, err := os.Stat(storageFile)
			require.NoError(t, err)
			require.Equal(t, wantSize, stored.Size())
			for range 2 {
				info, err := os.Stat(mountFile)
				require.NoError(t, err)
				assert.Equal(t, wantSize, info.Size())
			}
			assert.Equal(t, uint32(2), backend.lookups.Load(), "the fresh result should be cached")
		})
	}
}
