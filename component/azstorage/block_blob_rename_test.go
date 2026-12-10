// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCopyTokenAuth struct {
	azAuth
	t       *testing.T
	expires time.Duration // lifetime of each token
	calls   *int
}

func (a testCopyTokenAuth) getTokenCredential() (azcore.TokenCredential, error) {
	return a, nil
}

func (a testCopyTokenAuth) GetToken(_ context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	assert.Equal(a.t, []string{"https://storage.azure.com/.default"}, options.Scopes)
	*a.calls++
	return azcore.AccessToken{Token: fmt.Sprintf("token-%d", *a.calls), ExpiresOn: time.Now().Add(a.expires)}, nil
}

func TestBlockBlobReplacementSourceAuthorization(t *testing.T) {
	const source = "https://account.blob.core.windows.net/container/report.tmp"
	read := func(t *testing.T, bb *BlockBlob, client *blockblob.Client) (string, *string) {
		reader, err := bb.sourceReader(client)
		require.NoError(t, err)
		copyURL, authorization, err := reader(t.Context())
		require.NoError(t, err)
		return copyURL, authorization
	}
	t.Run("shared key signs a read-only source SAS", func(t *testing.T) {
		key, err := azblob.NewSharedKeyCredential("account", base64.StdEncoding.EncodeToString(make([]byte, 32)))
		require.NoError(t, err)
		client, err := blockblob.NewClientWithSharedKeyCredential(source, key, nil)
		require.NoError(t, err)
		copyURL, authorization := read(t, &BlockBlob{Auth: &azAuthBlobKey{}}, client)
		u, err := url.Parse(copyURL)
		require.NoError(t, err)
		assert.Equal(t, "r", u.Query().Get("sp"))
		assert.NotEmpty(t, u.Query().Get("sig"))
		assert.Nil(t, authorization)
	})
	t.Run("SAS stays in the source URL", func(t *testing.T) {
		const signedSource = source + "?sp=r&sig=test-signature"
		client, err := blockblob.NewClientWithNoCredential(signedSource, nil)
		require.NoError(t, err)
		copyURL, authorization := read(t, &BlockBlob{Auth: &azAuthBlobSAS{}}, client)
		assert.Equal(t, signedSource, copyURL)
		assert.Nil(t, authorization)
	})
	t.Run("Entra ID uses a source bearer token", func(t *testing.T) {
		client, err := blockblob.NewClientWithNoCredential(source, nil)
		require.NoError(t, err)
		calls := 0
		copyURL, authorization := read(t, &BlockBlob{Auth: testCopyTokenAuth{t: t, expires: time.Hour, calls: &calls}}, client)
		assert.Equal(t, source, copyURL)
		require.NotNil(t, authorization)
		assert.Equal(t, "Bearer token-1", *authorization)
	})
	t.Run("Entra ID token is reused until it is about to expire", func(t *testing.T) {
		client, err := blockblob.NewClientWithNoCredential(source, nil)
		require.NoError(t, err)
		for _, tc := range []struct {
			expires time.Duration
			want    []string
		}{
			{expires: time.Hour, want: []string{"Bearer token-1", "Bearer token-1"}},
			{expires: time.Minute, want: []string{"Bearer token-1", "Bearer token-2"}},
		} {
			calls := 0
			reader, err := (&BlockBlob{Auth: testCopyTokenAuth{t: t, expires: tc.expires, calls: &calls}}).sourceReader(client)
			require.NoError(t, err)
			for _, want := range tc.want {
				_, authorization, err := reader(t.Context())
				require.NoError(t, err)
				assert.Equal(t, want, *authorization)
			}
		}
	})
}

// The blocks of a replacement are staged at most max-concurrency at a time, and no more start after a failure.
func TestBlockBlobStageInParallel(t *testing.T) {
	sizes := []int64{4, 8, 16, 32, 64}
	blocks := make([]*blockblob.Block, len(sizes))
	for i := range sizes {
		blocks[i] = &blockblob.Block{Size: &sizes[i]}
	}

	t.Run("runs blocks concurrently at their offsets", func(t *testing.T) {
		bb := &BlockBlob{}
		bb.Config.maxConcurrency = 2
		var mu sync.Mutex
		var inFlight, peak int
		offsets := make([]int64, len(blocks))
		var firstTwo sync.WaitGroup
		firstTwo.Add(2)
		err := bb.stageInParallel(t.Context(), blocks, func(_ context.Context, i int, offset int64) error {
			mu.Lock()
			inFlight++
			peak = max(peak, inFlight)
			offsets[i] = offset
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()
			if i < 2 {
				// Each of the first two blocks waits for the other, which needs both to be in flight at once.
				firstTwo.Done()
				done := make(chan struct{})
				go func() { firstTwo.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					return errors.New("blocks were not staged concurrently")
				}
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{0, 4, 12, 28, 60}, offsets)
		assert.Equal(t, 2, peak)
	})

	t.Run("stops after a failure", func(t *testing.T) {
		bb := &BlockBlob{}
		bb.Config.maxConcurrency = 1
		calls := 0
		err := bb.stageInParallel(t.Context(), blocks, func(context.Context, int, int64) error {
			calls++
			return errors.New("staging failed")
		})
		require.EqualError(t, err, "staging failed")
		assert.Equal(t, 1, calls)
	})
}

// fakeCopy serves the requests of BlockBlob.RenameFile: Copy Blob to the destination, Get Blob Properties of the
// destination to poll a pending copy, and Delete Blob.
type fakeCopy struct {
	mu      sync.Mutex
	started bool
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
		if r.Header.Get("If-None-Match") != "*" || r.Header.Get("x-ms-source-if-match") != `"source"` {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.started = true
		w.Header().Set("x-ms-copy-id", "copy-1")
		w.Header().Set("x-ms-copy-status", f.start)
		w.WriteHeader(http.StatusAccepted)
	case http.MethodHead:
		if strings.HasSuffix(r.URL.Path, "/src") {
			w.Header().Set("ETag", `"source"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		if !f.started {
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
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
		{name: "copy succeeds at once", start: "success", renamed: true, deletes: []string{`/account/container/src "source"`}},
		{name: "copy succeeds later", start: "pending", polls: []string{"pending", "success"}, renamed: true, deletes: []string{`/account/container/src "source"`}},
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
			fake.mu.Lock()
			defer fake.mu.Unlock()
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
			// The listing provides the ETags, so moving a file needs no lookup of its properties.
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
			assert.Equal(t, `"jan"`, r.Header.Get("x-ms-source-if-match"))
			assert.Equal(t, "*", r.Header.Get("If-None-Match"))
			w.Header().Set("x-ms-copy-status", "success")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			assert.Equal(t, `"jan"`, r.Header.Get("If-Match"))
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

func TestBlockBlobRenameOverExistingDestination(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	for _, tc := range []struct {
		name        string
		noBlocks    bool
		pendingID   int // length of the destination's uncommitted block IDs, 0 if it has none
		fail        string
		wantActions []string
	}{
		{name: "large block layout is preserved", wantActions: []string{"copy", "stage", "stage", "publish", "delete source"}},
		{name: "staged IDs match pending destination blocks", pendingID: 48, wantActions: []string{"copy", "stage", "stage", "publish", "delete source"}},
		{name: "source without committed blocks stays that way", noBlocks: true, wantActions: []string{"copy", "publish", "delete source"}},
		{name: "staging fails", fail: "stage", wantActions: []string{"copy", "stage"}},
		{name: "destination has changed", fail: "publish", wantActions: []string{"copy", "stage", "stage", "publish"}},
		{name: "source changed after copy", fail: "delete source", wantActions: []string{"copy", "stage", "stage", "publish", "delete source"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const large = 256 * 1024 * 1024
			const tail = 17
			var mu sync.Mutex
			var actions, stagedIDs []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				isSource := strings.HasSuffix(r.URL.Path, "/src")
				comp := r.URL.Query().Get("comp")
				w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")

				var action string
				switch {
				case r.Method == http.MethodHead:
					if isSource {
						w.Header().Set("ETag", `"source"`)
						w.Header().Set("Content-Length", strconv.Itoa(large+tail))
						w.Header().Set("Content-Type", "application/pdf")
						w.Header().Set("x-ms-meta-origin", "original")
					} else {
						w.Header().Set("ETag", `"destination"`)
					}
					w.WriteHeader(http.StatusOK)
					return
				case r.Method == http.MethodGet && comp == "blocklist":
					w.Header().Set("Content-Type", "application/xml")
					switch {
					case isSource && !tc.noBlocks:
						_, _ = fmt.Fprintf(w, `<BlockList><CommittedBlocks><Block><Name>one</Name><Size>%d</Size></Block><Block><Name>two</Name><Size>%d</Size></Block></CommittedBlocks></BlockList>`, large, tail)
					case isSource:
						_, _ = io.WriteString(w, `<BlockList><CommittedBlocks/></BlockList>`)
					default:
						// Another tool wrote the destination with short block IDs, which a new block list may replace.
						pending := ""
						if tc.pendingID > 0 {
							pending = "<Block><Name>" + base64.StdEncoding.EncodeToString(make([]byte, tc.pendingID)) + "</Name><Size>1</Size></Block>"
						}
						_, _ = fmt.Fprintf(w, `<BlockList><CommittedBlocks><Block><Name>%s</Name><Size>5</Size></Block></CommittedBlocks><UncommittedBlocks>%s</UncommittedBlocks></BlockList>`,
							base64.StdEncoding.EncodeToString([]byte("blk001")), pending)
					}
					return
				case r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*":
					action = "copy"
					assert.False(t, isSource)
					assert.Equal(t, `"source"`, r.Header.Get("x-ms-source-if-match"))
					actions = append(actions, action)
					w.Header().Set("x-ms-error-code", "BlobAlreadyExists")
					w.WriteHeader(http.StatusConflict)
					return
				case r.Method == http.MethodPut && comp == "block":
					action = "stage"
					assert.False(t, isSource)
					assert.Equal(t, `"source"`, r.Header.Get("x-ms-source-if-match"))
					assert.True(t, strings.HasSuffix(r.Header.Get("x-ms-copy-source"), "/src"))
					ranges := []string{fmt.Sprintf("bytes=0-%d", large-1), fmt.Sprintf("bytes=%d-%d", large, large+tail-1)}
					if assert.Less(t, len(stagedIDs), len(ranges)) {
						assert.Equal(t, ranges[len(stagedIDs)], r.Header.Get("x-ms-source-range"))
					}
					stagedIDs = append(stagedIDs, r.URL.Query().Get("blockid"))
				case r.Method == http.MethodPut:
					action = "publish"
					assert.False(t, isSource)
					assert.Equal(t, `"destination"`, r.Header.Get("If-Match"))
					assert.Equal(t, "original", r.Header.Get("x-ms-meta-origin"))
					assert.Equal(t, "application/pdf", r.Header.Get("x-ms-blob-content-type"))
					if tc.noBlocks {
						assert.Equal(t, `"source"`, r.Header.Get("x-ms-source-if-match"))
						assert.Equal(t, "BlockBlob", r.Header.Get("x-ms-blob-type"))
						assert.True(t, strings.HasSuffix(r.Header.Get("x-ms-copy-source"), "/src"))
					} else {
						assert.Equal(t, "blocklist", comp)
						body, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						assert.Len(t, stagedIDs, 2)
						assert.Contains(t, string(body), "<Latest>"+strings.Join(stagedIDs, "</Latest><Latest>")+"</Latest>")
					}
					w.Header().Set("ETag", `"published"`)
				case r.Method == http.MethodDelete && isSource:
					action = "delete source"
					assert.Equal(t, `"source"`, r.Header.Get("If-Match"))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				actions = append(actions, action)
				switch action {
				case tc.fail:
					w.Header().Set("x-ms-error-code", "ConditionNotMet")
					w.WriteHeader(http.StatusPreconditionFailed)
				case "delete source":
					w.WriteHeader(http.StatusAccepted)
				default:
					w.WriteHeader(http.StatusCreated)
				}
			}))
			t.Cleanup(srv.Close)

			cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
				ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
			})
			require.NoError(t, err)
			attr := &internal.ObjAttr{}
			err = (&BlockBlob{Container: cli}).RenameFile("src", "dst", attr)
			if tc.fail == "" {
				require.NoError(t, err)
				assert.Equal(t, "published", attr.ETag)
			} else {
				require.Error(t, err)
				assert.Empty(t, attr.ETag)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.wantActions, actions)
			wantIDLength := int64(common.BlockIDLength)
			if tc.pendingID > 0 {
				wantIDLength = int64(tc.pendingID)
			}
			for _, id := range stagedIDs {
				assert.Equal(t, wantIDLength, common.GetIdLength(id))
			}
		})
	}
}
