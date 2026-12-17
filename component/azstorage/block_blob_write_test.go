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
	"testing/synctest"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDirectory serves listing, copy, delete and properties requests for "src" and its blobs.
type fakeDirectory struct {
	mu          sync.Mutex
	blobs       []string
	failCopies  map[string]bool
	missingCopy string
	nextMarker  string
	failListing bool
	hasMarker   bool
	markers     map[string]bool
	failMarker  string
	copyGate    <-chan struct{}
	copied      []string
	deleted     []string
	inFlight    int
	maxInFlight int
}

func (f *fakeDirectory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/account/container/")
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
		if f.failListing || r.URL.Query().Get("marker") != "" {
			w.Header().Set("x-ms-error-code", "InternalError")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var blobs strings.Builder
		f.mu.Lock()
		for _, blob := range f.blobs {
			fmt.Fprintf(&blobs, "<Blob><Name>%s</Name><Properties><Content-Length>1</Content-Length></Properties>", blob)
			if f.markers[blob] && r.URL.Query().Get("include") == "metadata" {
				blobs.WriteString("<Metadata><hdi_isfolder>true</hdi_isfolder></Metadata>")
			}
			blobs.WriteString("</Blob>")
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, "<EnumerationResults><Blobs>%s</Blobs><NextMarker>%s</NextMarker></EnumerationResults>", blobs.String(), f.nextMarker)
	case r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*":
		f.mu.Lock()
		defer f.mu.Unlock()
		if name == f.failMarker {
			w.Header().Set("x-ms-error-code", "AuthorizationFailure")
			w.WriteHeader(http.StatusForbidden)
		} else if f.markers[name] {
			w.Header().Set("x-ms-error-code", "ConditionNotMet")
			w.WriteHeader(http.StatusPreconditionFailed)
		} else {
			f.markers[name] = strings.Join(r.Header["x-ms-meta-"+folderKey], "") == "true"
			w.WriteHeader(http.StatusCreated)
		}
	case r.Method == http.MethodPut:
		f.mu.Lock()
		f.inFlight++
		f.copied = append(f.copied, name)
		f.maxInFlight = max(f.maxInFlight, f.inFlight)
		f.mu.Unlock()
		if f.copyGate != nil {
			<-f.copyGate
		}
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()

		if name == f.missingCopy {
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.failCopies[name] {
			w.Header().Set("x-ms-error-code", "InternalError")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if src := r.Header["x-ms-copy-source"]; len(src) != 0 {
			_, srcName, _ := strings.Cut(src[0], "/account/container/")
			f.mu.Lock()
			if f.markers[srcName] {
				f.markers[name] = true
			}
			f.mu.Unlock()
		}
		w.Header().Set("x-ms-copy-status", "success")
		w.Header().Set("ETag", `"0x8D1"`)
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		f.deleted = append(f.deleted, name)
		delete(f.markers, name)
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodHead:
		f.mu.Lock()
		defer f.mu.Unlock()
		if name == "src" && f.hasMarker || f.markers[name] {
			w.Header().Set("x-ms-meta-hdi_isfolder", "true")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("x-ms-error-code", "BlobNotFound")
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newFakeDirectoryStorage(t *testing.T, handler http.Handler) *BlockBlob {
	t.Helper()
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	client, err := container.NewClientWithNoCredential("http://localhost/account/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Retry: policy.RetryOptions{MaxRetries: -1},
			Transport: testTransportFunc(func(req *http.Request) (*http.Response, error) {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				return recorder.Result(), nil
			}),
		},
	})
	require.NoError(t, err)

	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(AzStorageConfig{maxConcurrency: 8, virtualDirectory: true}))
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
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				dir := &fakeDirectory{blobs: blobs, failCopies: tt.failCopies, hasMarker: true, copyGate: gate}
				bb := newFakeDirectoryStorage(t, dir)
				done := make(chan error, 1)
				go func() { done <- bb.RenameDirectory("src", "dst") }()
				synctest.Wait()
				assert.Equal(t, int(bb.Config.maxConcurrency), dir.inFlight, "only the first batch should reach storage")
				close(gate)
				err := <-done

				var wantDeleted []string
				for _, blob := range blobs {
					if !tt.failCopies["dst"+strings.TrimPrefix(blob, "src")] {
						wantDeleted = append(wantDeleted, blob)
					}
				}
				if tt.failCopies == nil {
					require.NoError(t, err)
					wantDeleted = append(wantDeleted, "src")
					assert.Contains(t, dir.copied, "dst")
				} else {
					require.ErrorContains(t, err, "src/file07")
					require.ErrorIs(t, err, internal.ErrPartialDirectoryRename)
					assert.NotContains(t, dir.copied, "dst", "must not move the source marker on partial failure")
				}
				assert.ElementsMatch(t, wantDeleted, dir.deleted)
				assert.LessOrEqual(t, dir.maxInFlight, int(bb.Config.maxConcurrency))
			})
		})
	}
}

func TestRenameDirectorySkipsBlobDeletedAfterListing(t *testing.T) {
	dir := &fakeDirectory{
		blobs:       []string{"src/deleted", "src/remaining"},
		missingCopy: "dst/deleted",
		hasMarker:   true,
	}
	bb := newFakeDirectoryStorage(t, dir)

	require.NoError(t, bb.RenameDirectory("src", "dst"))
	assert.ElementsMatch(t, []string{"dst/deleted", "dst/remaining", "dst"}, dir.copied)
	assert.ElementsMatch(t, []string{"src/remaining", "src"}, dir.deleted)
}

func TestRenameDirectoryListingFailureSignalsPartialChanges(t *testing.T) {
	t.Run("before moving any blobs", func(t *testing.T) {
		bb := newFakeDirectoryStorage(t, &fakeDirectory{failListing: true})
		err := bb.RenameDirectory("src", "dst")
		require.Error(t, err)
		assert.NotErrorIs(t, err, internal.ErrPartialDirectoryRename)
	})
	t.Run("after listing a page of blobs", func(t *testing.T) {
		dir := &fakeDirectory{blobs: []string{"src/file"}, nextMarker: "next"}
		bb := newFakeDirectoryStorage(t, dir)
		err := bb.RenameDirectory("src", "dst")
		require.ErrorIs(t, err, internal.ErrPartialDirectoryRename)
		assert.Equal(t, []string{"src/file"}, dir.deleted)
	})
}

func TestRenameDirectoryPartialMoveKeepsDestinationReachable(t *testing.T) {
	dir := &fakeDirectory{
		blobs:      []string{"src/sub", "src/sub/moved", "src/sub/failed"},
		failCopies: map[string]bool{"dst/sub/failed": true},
		hasMarker:  true,
		markers:    map[string]bool{"src/sub": true},
	}
	bb := newFakeDirectoryStorage(t, dir)
	bb.Config.virtualDirectory = false

	require.ErrorIs(t, bb.RenameDirectory("src", "dst"), internal.ErrPartialDirectoryRename)
	for _, name := range []string{"src", "src/sub", "dst", "dst/sub"} {
		attr, err := bb.GetAttr(name)
		require.NoError(t, err, name)
		assert.True(t, attr.IsDir(), name)
	}
	assert.Equal(t, []string{"src/sub/moved"}, dir.deleted)
}

func TestRenameDirectoryMovesNestedMarkersAfterTheirContents(t *testing.T) {
	dir := &fakeDirectory{
		blobs:     []string{"src/sub", "src/sub/nested", "src/sub/nested/file"},
		hasMarker: true,
		markers:   map[string]bool{"src/sub": true, "src/sub/nested": true},
	}
	bb := newFakeDirectoryStorage(t, dir)
	bb.Config.virtualDirectory = false

	require.NoError(t, bb.RenameDirectory("src", "dst"))
	assert.Equal(t, []string{"src/sub/nested/file", "src/sub/nested", "src/sub", "src"}, dir.deleted)
}

func TestRenameDirectoryKeepsSourceWhenDestinationMarkerFails(t *testing.T) {
	dir := &fakeDirectory{
		blobs:      []string{"src/sub/file"},
		hasMarker:  true,
		markers:    map[string]bool{"dst": true},
		failMarker: "dst/sub",
	}
	bb := newFakeDirectoryStorage(t, dir)
	bb.Config.virtualDirectory = false

	err := bb.RenameDirectory("src", "dst")
	require.ErrorIs(t, err, internal.ErrPartialDirectoryRename)
	assert.ErrorContains(t, err, `ensure destination directory marker "dst/sub"`)
	assert.Empty(t, dir.deleted, "the source must remain accessible")
}

func TestWriteFromFileSendsNoEmptyMD5(t *testing.T) {
	uploads := 0
	bb := newFakeDirectoryStorage(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads++
		assertNoUploadMD5(t, r.Header)
		w.Header().Set("ETag", `"0x8D1"`)
		w.WriteHeader(http.StatusCreated)
	}))

	file, err := os.CreateTemp(t.TempDir(), "upload-")
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteString("data")
	require.NoError(t, err)

	require.NoError(t, bb.WriteFromFile("f", nil, file))
	assert.Equal(t, 1, uploads)
}

func TestWriteFromFileOmitsMD5WhenChecksumReadFails(t *testing.T) {
	uploads := 0
	bb := newFakeDirectoryStorage(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads++
		assertNoUploadMD5(t, r.Header)
		w.WriteHeader(http.StatusCreated)
	}))
	bb.Config.updateMD5 = true

	// Stat and seek work on the sparse file, but hashing it through a write-only descriptor fails.
	// The fake transport inspects the generated upload without reading its request body.
	file, err := os.OpenFile(t.TempDir()+"/upload", os.O_CREATE|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer file.Close()
	require.NoError(t, file.Truncate(blockblob.MaxUploadBlobBytes))
	_, err = common.GetMD5(file)
	require.Error(t, err)

	require.NoError(t, bb.WriteFromFile("f", nil, file))
	assert.Equal(t, 1, uploads)
}

func assertNoUploadMD5(t *testing.T, headers http.Header) {
	t.Helper()
	for name := range headers {
		assert.False(t, strings.EqualFold(name, "x-ms-blob-content-md5"), "unexpected MD5 upload header: %v", headers[name])
	}
}
