// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCopy serves the requests of BlockBlob.RenameFile: Copy Blob to the destination, Get Blob Properties of the
// destination to poll a pending copy, and Delete Blob.
type fakeCopy struct {
	mu      sync.Mutex
	start   string   // copy status that Copy Blob returns
	polls   []string // copy status that each poll returns, "error" fails the poll, "other" reports another copy
	deletes []string // paths of the deleted blobs, with their If-Match condition if any
	noLMT   bool
}

func (f *fakeCopy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("ETag", `"0x8D1"`)
	if !f.noLMT {
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
	}
	switch r.Method {
	case http.MethodPut:
		w.Header().Set("x-ms-copy-id", "copy-1")
		w.Header().Set("x-ms-copy-status", f.start)
		w.WriteHeader(http.StatusAccepted)
	case http.MethodHead:
		if len(f.polls) == 0 {
			w.Header().Set("x-ms-error-code", "UnexpectedPoll")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		poll := f.polls[0]
		f.polls = f.polls[1:]
		switch poll {
		case "error":
			w.Header().Set("x-ms-error-code", "InternalError")
			w.WriteHeader(http.StatusInternalServerError)
			return
		case "other":
			w.Header().Set("x-ms-copy-id", "copy-2")
			w.Header().Set("x-ms-copy-status", "pending")
		default:
			w.Header().Set("x-ms-copy-id", "copy-1")
			w.Header().Set("x-ms-copy-status", poll)
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		f.deletes = append(f.deletes, strings.TrimSpace(r.URL.Path+" "+r.Header.Get("If-Match")))
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestBlockBlobRenameFileDeletesSourceOnlyAfterCopySucceeds(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	pollInterval := copyPollInterval
	copyPollInterval = time.Millisecond
	t.Cleanup(func() { copyPollInterval = pollInterval })

	for _, tc := range []struct {
		name    string
		start   string
		polls   []string
		renamed bool
		deletes []string
		noLMT   bool
	}{
		{name: "copy succeeds at once", start: "success", renamed: true, deletes: []string{"/account/container/src"}},
		{name: "copy succeeds without last modified", start: "success", renamed: true, noLMT: true, deletes: []string{"/account/container/src"}},
		{name: "copy succeeds later", start: "pending", polls: []string{"pending", "success"}, renamed: true, deletes: []string{"/account/container/src"}},
		{name: "copy fails", start: "pending", polls: []string{"failed"}, deletes: []string{`/account/container/dst "0x8D1"`}},
		{name: "copy is aborted", start: "pending", polls: []string{"aborted"}, deletes: []string{`/account/container/dst "0x8D1"`}},
		{name: "copy status can not be read", start: "pending", polls: []string{"error"}},
		{name: "copy is replaced by another copy", start: "pending", polls: []string{"other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCopy{start: tc.start, polls: tc.polls, noLMT: tc.noLMT}
			srv := httptest.NewServer(fake)
			t.Cleanup(srv.Close)

			cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
				ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
			})
			require.NoError(t, err)
			bb := &BlockBlob{Container: cli}

			originalTime := time.Unix(123, 0)
			attr := &internal.ObjAttr{ETag: "old-etag", Mtime: originalTime}
			err = bb.RenameFile("src", "dst", attr)
			if tc.renamed {
				require.NoError(t, err)
				assert.Equal(t, "0x8D1", attr.ETag)
				if tc.noLMT {
					assert.Equal(t, originalTime, attr.Mtime)
				}
			} else {
				require.Error(t, err)
				assert.Equal(t, "old-etag", attr.ETag)
			}
			assert.Equal(t, tc.deletes, fake.deletes)
			assert.Empty(t, fake.polls)
		})
	}
}

func TestBlockBlobRenameDirectoryReportsPartialMove(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	const root = "/account/container"
	var mu sync.Mutex
	var deleted []string
	var markerLookups int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, root+"/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
			assert.Equal(t, "drafts/", r.URL.Query().Get("prefix"))
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<EnumerationResults><Blobs>`+
				`<Blob><Name>drafts/feb.pdf</Name><Properties><Etag>"feb"</Etag></Properties></Blob>`+
				`<Blob><Name>drafts/jan.pdf</Name><Properties><Etag>"jan"</Etag></Properties></Blob>`+
				`</Blobs></EnumerationResults>`)
		case r.Method == http.MethodHead && name == "drafts":
			mu.Lock()
			markerLookups++
			mu.Unlock()
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && name == "published/feb.pdf":
			w.Header().Set("x-ms-error-code", "AuthorizationPermissionMismatch")
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPut && name == "published/jan.pdf":
			w.Header().Set("x-ms-copy-status", "success")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			mu.Lock()
			deleted = append(deleted, name)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	cli, err := container.NewClientWithNoCredential(srv.URL+root, &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)
	err = (&BlockBlob{Container: cli}).RenameDirectory("drafts", "published")
	require.ErrorContains(t, err, "rename file drafts/feb.pdf")
	var responseErr *azcore.ResponseError
	require.ErrorAs(t, err, &responseErr)
	assert.Equal(t, http.StatusForbidden, responseErr.StatusCode)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"drafts/jan.pdf"}, deleted)
	assert.Zero(t, markerLookups)
}

func TestBlockBlobRenameDirectoryPreservesChildErrorOnListingFailure(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	const root = "/account/container"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
			if r.URL.Query().Get("marker") == "page-2" {
				w.Header().Set("x-ms-error-code", "InternalError")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<EnumerationResults><Blobs><Blob><Name>drafts/report.pdf</Name></Blob>`+
				`</Blobs><NextMarker>page-2</NextMarker></EnumerationResults>`)
		case r.Method == http.MethodPut && r.URL.Path == root+"/published/report.pdf":
			w.Header().Set("x-ms-error-code", "AuthorizationPermissionMismatch")
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	cli, err := container.NewClientWithNoCredential(srv.URL+root, &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)
	err = (&BlockBlob{Container: cli}).RenameDirectory("drafts", "published")
	require.ErrorContains(t, err, "rename file drafts/report.pdf")
	assert.ErrorContains(t, err, "InternalError")
	var responseErr *azcore.ResponseError
	require.ErrorAs(t, err, &responseErr)
	assert.Equal(t, http.StatusForbidden, responseErr.StatusCode)
}

func TestBlockBlobRenameDirectorySkipsFileDeletedDuringMove(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	const root = "/account/container"
	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, root+"/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<EnumerationResults><Blobs>`+
				`<Blob><Name>build/tmp.o</Name></Blob><Blob><Name>build/app</Name></Blob>`+
				`</Blobs></EnumerationResults>`)
		case r.Method == http.MethodHead && name == "build":
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && name == "out/tmp.o":
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && name == "out/app":
			w.Header().Set("x-ms-copy-status", "success")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			mu.Lock()
			deleted = append(deleted, name)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	cli, err := container.NewClientWithNoCredential(srv.URL+root, &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)
	require.NoError(t, (&BlockBlob{Container: cli}).RenameDirectory("build", "out"))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"build/app"}, deleted)
}
