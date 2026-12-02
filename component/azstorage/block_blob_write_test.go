// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDirectory serves the requests of BlockBlob.RenameDirectory for a directory "src" of blobs without a marker blob:
// a flat listing, Copy Blob, which fails for the destinations in failCopies, Delete Blob, and Get Blob Properties.
type fakeDirectory struct {
	mu          sync.Mutex
	blobs       []string
	failCopies  map[string]bool
	deleted     []string
	inFlight    int
	maxInFlight int
}

func (f *fakeDirectory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/account/container/")
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
		var blobs strings.Builder
		for _, blob := range f.blobs {
			fmt.Fprintf(&blobs, "<Blob><Name>%s</Name><Properties><Content-Length>1</Content-Length></Properties></Blob>", blob)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, "<EnumerationResults><Blobs>%s</Blobs><NextMarker/></EnumerationResults>", blobs.String())
	case r.Method == http.MethodPut:
		f.mu.Lock()
		f.inFlight++
		f.maxInFlight = max(f.maxInFlight, f.inFlight)
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()

		if f.failCopies[name] {
			w.Header().Set("x-ms-error-code", "InternalError")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("x-ms-copy-status", "success")
		w.Header().Set("ETag", `"0x8D1"`)
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		f.deleted = append(f.deleted, name)
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodHead:
		w.Header().Set("x-ms-error-code", "BlobNotFound")
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newFakeDirectoryStorage(t *testing.T, handler http.Handler) *BlockBlob {
	t.Helper()
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := container.NewClientWithNoCredential(server.URL+"/account/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)

	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(AzStorageConfig{maxConcurrency: 8}))
	bb.Container = client
	return bb
}

func TestRenameDirectoryRenamesInParallelAndReportsFailures(t *testing.T) {
	var blobs []string
	for i := range 16 {
		blobs = append(blobs, fmt.Sprintf("src/file%02d", i))
	}

	for _, tt := range []struct {
		name       string
		failCopies map[string]bool
	}{
		{name: "all renamed"},
		{name: "one fails", failCopies: map[string]bool{"dst/file07": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := &fakeDirectory{blobs: blobs, failCopies: tt.failCopies}
			bb := newFakeDirectoryStorage(t, dir)

			err := bb.RenameDirectory("src", "dst")

			var wantDeleted []string
			for _, blob := range blobs {
				if !tt.failCopies["dst"+strings.TrimPrefix(blob, "src")] {
					wantDeleted = append(wantDeleted, blob)
				}
			}
			if tt.failCopies == nil {
				require.NoError(t, err)
			} else {
				// The rename fails and keeps the blob that it could not copy
				require.ErrorContains(t, err, "src/file07")
			}
			assert.ElementsMatch(t, wantDeleted, dir.deleted)
			assert.Greater(t, dir.maxInFlight, 1, "blobs are not renamed in parallel")
		})
	}
}

func TestWriteFromFileSendsNoEmptyMD5(t *testing.T) {
	var headers []string
	var mu sync.Mutex
	bb := newFakeDirectoryStorage(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Values("x-ms-blob-content-md5")...)
		mu.Unlock()
		w.Header().Set("ETag", `"0x8D1"`)
		w.WriteHeader(http.StatusCreated)
	}))

	file, err := os.CreateTemp(t.TempDir(), "upload-")
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteString("data")
	require.NoError(t, err)

	require.NoError(t, bb.WriteFromFile("f", nil, file))
	assert.Empty(t, headers)
}
