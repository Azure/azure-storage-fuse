//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/attr_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/component/xload"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type xloadCountingBackend struct {
	internal.Component
	lookups atomic.Uint32
	flushes atomic.Uint32
}

func (b *xloadCountingBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	if options.Name == "file" {
		b.lookups.Add(1)
	}
	return b.Component.GetAttr(options)
}

func (b *xloadCountingBackend) FlushFile(internal.FlushFileOptions) error {
	b.flushes.Add(1)
	return nil
}

func TestXloadClosePreservesAttrCacheIntegration(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))
	storagePath, cachePath := t.TempDir(), t.TempDir()
	data := []byte("read-only data")
	require.NoError(t, os.WriteFile(filepath.Join(storagePath, "file"), data, 0600))
	backend := &xloadCountingBackend{Component: loopback.NewLoopbackFSComponent()}
	cache := attr_cache.NewAttrCacheComponent()
	cache.SetNextComponent(backend)
	preload := xload.NewXloadComponent()
	preload.SetNextComponent(cache)
	cfg := fmt.Sprintf(`read-only: true
libfuse:
  direct-io: true
xload:
  path: %s
  block-size-mb: 1
  workers: 1
  pool-size: 1
attr_cache:
  timeout-sec: 60
  no-cache-on-list: true
loopbackfs:
  path: %s
`, cachePath, storagePath)
	h := newIntegrationHarness(t, preload, cfg)
	require.NoError(t, backend.Configure(true))
	require.NoError(t, cache.Configure(true))
	require.NoError(t, preload.Configure(true))
	require.NoError(t, cache.Start(context.Background()))
	defer func() { assert.NoError(t, cache.Stop()) }()
	require.NoError(t, preload.Start(context.Background()))
	defer func() { assert.NoError(t, preload.Stop()) }()
	require.Eventually(t, func() bool {
		cached, err := os.ReadFile(filepath.Join(cachePath, "file"))
		return err == nil && bytes.Equal(data, cached)
	}, 5*time.Second, 10*time.Millisecond)
	h.start(t)
	defer h.stop(t)

	path := filepath.Join(h.MountDir, "file")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), info.Size())
	initialLookups := backend.lookups.Load()
	require.Positive(t, initialLookups)
	for range 2 {
		read, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, data, read)
		info, err = os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, int64(len(data)), info.Size())
		assert.Equal(t, initialLookups, backend.lookups.Load(), "read-only close must not evict cached attributes")
	}
	assert.Zero(t, backend.flushes.Load(), "xload must not forward read-only flushes")
}
