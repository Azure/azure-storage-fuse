//go:build integration

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/component/attr_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/azstorage"
	"github.com/Azure/azure-storage-fuse/v2/component/block_cache"
	"github.com/Azure/azure-storage-fuse/v2/component/loopback"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createCollisionBackend stores data locally but uses the real Azure truncate implementation.
type createCollisionBackend struct {
	internal.BaseComponent
	path string
	blob *azstorage.BlockBlob
}

func (b *createCollisionBackend) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	if _, err := os.Lstat(filepath.Join(b.path, options.Name)); err == nil {
		return nil, syscall.EEXIST
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return b.NextComponent().CreateFile(options)
}

func (b *createCollisionBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	attr, err := b.NextComponent().GetAttr(options)
	if err == nil && options.Name == "link" {
		attr.Flags.Set(internal.PropFlagSymlink)
	}
	return attr, err
}

func (b *createCollisionBackend) TruncateFile(options internal.TruncateFileOptions) error {
	return b.blob.TruncateFile(options)
}

func TestCreateExistingFileIntegration(t *testing.T) {
	checkFuseAvailable(t)
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))
	config.ResetConfig()
	t.Cleanup(config.ResetConfig)
	wasStream := common.IsStream
	t.Cleanup(func() { common.IsStream = wasStream })

	storagePath := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/container/")
		if name != "file" && name != "link" {
			http.NotFound(w, r)
			return
		}
		storageFile := filepath.Join(storagePath, name)
		switch r.Method {
		case http.MethodHead:
			http.ServeFile(w, r, storageFile)
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err == nil {
				err = os.WriteFile(storageFile, data, 0600)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("ETag", `"truncated"`)
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected truncate request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	client, err := container.NewClientWithNoCredential(server.URL+"/container", nil)
	require.NoError(t, err)
	storage := loopback.NewLoopbackFSComponent()
	backend := &createCollisionBackend{path: storagePath, blob: &azstorage.BlockBlob{Container: client}}
	backend.SetNextComponent(storage)
	attributes := attr_cache.NewAttrCacheComponent()
	attributes.SetNextComponent(backend)
	blocks := block_cache.NewBlockCacheComponent()
	blocks.SetNextComponent(attributes)

	h := newIntegrationHarness(t, blocks, fmt.Sprintf(`libfuse:
  negative-entry-expiration-sec: 60
  disable-writeback-cache: true
block_cache:
  block-size-mb: 1
  mem-size-mb: 16
  prefetch: 0
  parallelism: 2
loopbackfs:
  path: %s
`, storagePath))
	for _, component := range []internal.Component{storage, attributes, blocks} {
		require.NoError(t, component.Configure(true))
		require.NoError(t, component.Start(context.Background()))
		t.Cleanup(func() { assert.NoError(t, component.Stop()) })
	}
	h.start(t)
	defer h.stop(t)

	for _, name := range []string{"file", "link"} {
		t.Run(name, func(t *testing.T) {
			mountPath := filepath.Join(h.MountDir, name)
			storageFile := filepath.Join(storagePath, name)
			_, err := os.Lstat(mountPath)
			require.ErrorIs(t, err, os.ErrNotExist)
			const original = "existing contents or symlink target"
			require.NoError(t, os.WriteFile(storageFile, []byte(original), 0600))

			file, err := os.OpenFile(mountPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
			if name == "link" {
				if file != nil {
					assert.NoError(t, file.Close())
				}
				assert.ErrorIs(t, err, syscall.EEXIST)
				data, readErr := os.ReadFile(storageFile)
				require.NoError(t, readErr)
				assert.Equal(t, original, string(data))
				return
			}

			require.NoError(t, err)
			defer file.Close()
			info, err := file.Stat()
			require.NoError(t, err)
			assert.Zero(t, info.Size(), "post-create attributes must reflect O_TRUNC before close")
			storageInfo, err := os.Stat(storageFile)
			require.NoError(t, err)
			assert.Zero(t, storageInfo.Size(), "the storage blob must already be truncated before writing")
			_, err = file.WriteString("new")
			require.NoError(t, err)
			require.NoError(t, file.Close())
			data, err := os.ReadFile(storageFile)
			require.NoError(t, err)
			assert.Equal(t, "new", string(data))
		})
	}
}
