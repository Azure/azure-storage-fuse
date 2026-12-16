//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"fmt"
	"os"
	"path/filepath"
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
	"github.com/stretchr/testify/require"
)

// closeWritebackBackend deliberately keeps frontend handles clean and persists only in FlushFile, not ReleaseFile.
type closeWritebackBackend struct {
	internal.BaseComponent
	storagePath  string
	mu           sync.Mutex
	pending      []byte
	flushErr     error
	flushStarted chan bool
	allowFlush   chan struct{}
	syncCalls    atomic.Uint32
}

func (b *closeWritebackBackend) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	if options.Name != "file" {
		return nil, syscall.ENOENT
	}
	info, err := os.Stat(b.storagePath)
	if err != nil {
		return nil, err
	}
	return &internal.ObjAttr{
		Path: options.Name, Name: options.Name, Size: info.Size(), Mode: info.Mode(),
		Atime: info.ModTime(), Mtime: info.ModTime(), Ctime: info.ModTime(),
	}, nil
}

func (b *closeWritebackBackend) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	data, err := os.ReadFile(b.storagePath)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.pending = data
	b.mu.Unlock()
	handle := handlemap.NewHandle(options.Name)
	handle.Size = int64(len(data))
	return handle, nil
}

func (b *closeWritebackBackend) WriteFile(options *internal.WriteFileOptions) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	end := int(options.Offset) + len(options.Data)
	if end > len(b.pending) {
		b.pending = append(b.pending, make([]byte, end-len(b.pending))...)
	}
	copy(b.pending[options.Offset:], options.Data)
	return len(options.Data), nil
}

func (b *closeWritebackBackend) FlushFile(options internal.FlushFileOptions) error {
	b.flushStarted <- options.Handle.Dirty()
	<-b.allowFlush
	if b.flushErr != nil {
		return b.flushErr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return os.WriteFile(b.storagePath, b.pending, 0600)
}

func (b *closeWritebackBackend) SyncFile(internal.SyncFileOptions) error {
	b.syncCalls.Add(1)
	return syscall.EIO
}

func TestCloseWritebackIntegration(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))
	for _, directIO := range []bool{false, true} {
		for _, test := range []struct {
			name string
			err  error
		}{
			{"success", nil},
			{"storage-error", syscall.EIO},
			{"permission-error", syscall.EACCES},
		} {
			t.Run(fmt.Sprintf("direct-io=%t/%s", directIO, test.name), func(t *testing.T) {
				storagePath := filepath.Join(t.TempDir(), "file")
				require.NoError(t, os.WriteFile(storagePath, []byte("before"), 0600))
				backend := &closeWritebackBackend{
					storagePath: storagePath, flushErr: test.err,
					flushStarted: make(chan bool, 1), allowFlush: make(chan struct{}),
				}
				h := newIntegrationHarness(t, backend, fmt.Sprintf("libfuse:\n  direct-io: %t\n  kernel-list-cache-expiration-sec: 0\n", directIO))
				h.start(t)
				defer h.stop(t)
				resume := sync.OnceFunc(func() { close(backend.allowFlush) })
				defer resume()

				file, err := os.OpenFile(filepath.Join(h.MountDir, "file"), os.O_RDWR, 0600)
				require.NoError(t, err)
				_, err = file.WriteString("after!")
				if err != nil {
					resume()
					_ = file.Close()
					require.NoError(t, err)
				}
				closed := make(chan error, 1)
				go func() { closed <- file.Close() }()

				select {
				case dirty := <-backend.flushStarted:
					assert.False(t, dirty, "pipeline writes must not need the frontend dirty flag")
				case err := <-closed:
					t.Fatalf("close returned before component persistence: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("close did not reach component persistence")
				}
				select {
				case err := <-closed:
					t.Fatalf("close returned while persistence was blocked: %v", err)
				default:
				}
				stored, err := os.ReadFile(storagePath)
				require.NoError(t, err)
				assert.Equal(t, "before", string(stored))

				resume()
				select {
				case err := <-closed:
					if test.err == nil {
						require.NoError(t, err)
					} else {
						require.ErrorIs(t, err, test.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("close did not finish after component persistence")
				}
				stored, err = os.ReadFile(storagePath)
				require.NoError(t, err)
				expected := "after!"
				if test.err != nil {
					expected = "before"
				}
				assert.Equal(t, expected, string(stored))
				assert.Zero(t, backend.syncCalls.Load(), "close-only qualification must not use fsync")
			})
		}
	}
}
