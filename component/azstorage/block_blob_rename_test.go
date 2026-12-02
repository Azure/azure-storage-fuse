// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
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
}

func (f *fakeCopy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("ETag", `"0x8D1"`)
	w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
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
	}{
		{name: "copy succeeds at once", start: "success", renamed: true, deletes: []string{"/account/container/src"}},
		{name: "copy succeeds later", start: "pending", polls: []string{"pending", "success"}, renamed: true, deletes: []string{"/account/container/src"}},
		{name: "copy fails", start: "pending", polls: []string{"failed"}, deletes: []string{`/account/container/dst "0x8D1"`}},
		{name: "copy is aborted", start: "pending", polls: []string{"aborted"}, deletes: []string{`/account/container/dst "0x8D1"`}},
		{name: "copy status can not be read", start: "pending", polls: []string{"error"}},
		{name: "copy is replaced by another copy", start: "pending", polls: []string{"other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCopy{start: tc.start, polls: tc.polls}
			srv := httptest.NewServer(fake)
			t.Cleanup(srv.Close)

			cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
				ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
			})
			require.NoError(t, err)
			bb := &BlockBlob{Container: cli}

			attr := &internal.ObjAttr{}
			err = bb.RenameFile("src", "dst", attr)
			if tc.renamed {
				require.NoError(t, err)
				assert.Equal(t, "0x8D1", attr.ETag)
			} else {
				require.Error(t, err)
				assert.Empty(t, attr.ETag)
			}
			assert.Equal(t, tc.deletes, fake.deletes)
			assert.Empty(t, fake.polls)
		})
	}
}
