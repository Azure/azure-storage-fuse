// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// propertiesBlob serves one blob: its properties, its content, its committed blocks of the given sizes and its ADLS
// ACL. It records the uploads and the ACL changes that it receives.
type propertiesBlob struct {
	mu      sync.Mutex
	content []byte
	blocks  []int64
	header  http.Header // headers of get properties, such as Content-Type and x-ms-meta-*
	acl     string
	uploads []propertiesUpload
	aclSets []string
}

type propertiesUpload struct {
	comp   string // "block" for Put Block, "blocklist" for Put Block List, empty for Put Blob
	header http.Header
}

func (b *propertiesBlob) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	b.mu.Lock()
	defer b.mu.Unlock()

	query := r.URL.Query()
	switch {
	case r.Method == http.MethodHead && query.Get("action") == "getAccessControl":
		w.Header().Set("x-ms-acl", b.acl)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPatch && query.Get("action") == "setAccessControl":
		b.aclSets = append(b.aclSets, r.Header.Get("x-ms-acl"))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		for key, values := range b.header {
			w.Header()[key] = values
		}
		modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(http.TimeFormat)
		w.Header().Set("Last-Modified", modified)
		w.Header().Set("x-ms-creation-time", modified)
		w.Header().Set("Content-Length", strconv.Itoa(len(b.content)))
		w.Header().Set("ETag", `"0x8DEADBEEF"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && query.Get("comp") == "blocklist":
		var list strings.Builder
		list.WriteString(`<?xml version="1.0" encoding="utf-8"?><BlockList><CommittedBlocks>`)
		for i, size := range b.blocks {
			name := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "block-%010d", i))
			fmt.Fprintf(&list, "<Block><Name>%s</Name><Size>%d</Size></Block>", name, size)
		}
		list.WriteString("</CommittedBlocks><UncommittedBlocks /></BlockList>")
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, list.String())
	case r.Method == http.MethodGet:
		var start, end int
		_, _ = fmt.Sscanf(r.Header.Get("x-ms-range"), "bytes=%d-%d", &start, &end)
		end = min(end, len(b.content)-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b.content)))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(b.content[start : end+1])
	case r.Method == http.MethodPut:
		b.uploads = append(b.uploads, propertiesUpload{comp: query.Get("comp"), header: r.Header.Clone()})
		w.Header().Set("ETag", `"0x8DEADBEEF"`)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newPropertiesStorage(t *testing.T, blob *propertiesBlob) *Datalake {
	t.Helper()
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	server := httptest.NewServer(blob)
	t.Cleanup(server.Close)

	options := azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}}
	blobClient, err := container.NewClientWithNoCredential(server.URL+"/container", &container.ClientOptions{ClientOptions: options})
	require.NoError(t, err)
	dfsClient, err := filesystem.NewClientWithNoCredential(server.URL+"/container", &filesystem.ClientOptions{ClientOptions: options})
	require.NoError(t, err)
	return &Datalake{Filesystem: dfsClient, BlockBlob: BlockBlob{Container: blobClient}}
}

// pageBlob is a web page without an extension, served compressed and cached, with user metadata
func pageBlob() *propertiesBlob {
	return &propertiesBlob{
		content: []byte("0123456789abcdef"),
		header: http.Header{
			"Content-Type":     {"text/html"},
			"Content-Encoding": {"gzip"},
			"Cache-Control":    {"max-age=60"},
			"X-Ms-Meta-Owner":  {"app"},
		},
	}
}

func pageAttributes() (map[string]*string, *internal.BlobProperties) {
	return map[string]*string{"owner": to.Ptr("app")},
		&internal.BlobProperties{ContentType: "text/html", ContentEncoding: "gzip", CacheControl: "max-age=60"}
}

// assertKeepsPage checks that an upload keeps the metadata and HTTP properties of the page
func assertKeepsPage(t *testing.T, upload propertiesUpload) {
	t.Helper()
	assert.Equal(t, "app", upload.header.Get("x-ms-meta-owner"))
	assert.Equal(t, "text/html", upload.header.Get("x-ms-blob-content-type"))
	assert.Equal(t, "gzip", upload.header.Get("x-ms-blob-content-encoding"))
	assert.Equal(t, "max-age=60", upload.header.Get("x-ms-blob-cache-control"))
}

func TestTruncateKeepsMetadataAndProperties(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocks  []int64
		options internal.TruncateFileOptions
		comps   []string
	}{
		{name: "to zero", options: internal.TruncateFileOptions{NewSize: 0}, comps: []string{""}},
		{name: "without blocks", options: internal.TruncateFileOptions{NewSize: 4}, comps: []string{""}},
		{name: "using blocks", blocks: []int64{8, 8}, options: internal.TruncateFileOptions{NewSize: 24, BlockSize: 8},
			comps: []string{"block", "blocklist"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := pageBlob()
			blob.blocks = tc.blocks
			dl := newPropertiesStorage(t, blob)
			tc.options.Name, tc.options.OldSize = "page", -1

			require.NoError(t, dl.BlockBlob.TruncateFile(tc.options))

			require.Len(t, blob.uploads, len(tc.comps))
			for i, comp := range tc.comps {
				assert.Equal(t, comp, blob.uploads[i].comp)
			}
			assertKeepsPage(t, blob.uploads[len(tc.comps)-1])
		})
	}
}

// A blob whose content type is the generic one gets the content type of its extension, as a new blob does
func TestTruncateReplacesGenericContentType(t *testing.T) {
	blob := &propertiesBlob{content: []byte("{}"), header: http.Header{"Content-Type": {defaultContentType}}}
	dl := newPropertiesStorage(t, blob)

	require.NoError(t, dl.BlockBlob.TruncateFile(internal.TruncateFileOptions{Name: "data.json", OldSize: -1, NewSize: 1}))

	require.Len(t, blob.uploads, 1)
	assert.Equal(t, "application/json", blob.uploads[0].header.Get("x-ms-blob-content-type"))
}

func TestCommitDataKeepsMetadataAndProperties(t *testing.T) {
	blob := &propertiesBlob{}
	az := &AzStorage{storage: &newPropertiesStorage(t, blob).BlockBlob}
	metadata, props := pageAttributes()

	// A new blob gets the content type of its extension
	require.NoError(t, az.CommitData(internal.CommitDataOptions{Name: "new.txt", List: []string{"AAAA"}}))
	require.NoError(t, az.CommitData(internal.CommitDataOptions{Name: "page", List: []string{"AAAA"}, Metadata: metadata,
		Properties: props}))

	require.Len(t, blob.uploads, 2)
	assert.Equal(t, "text/plain", blob.uploads[0].header.Get("x-ms-blob-content-type"))
	assert.Empty(t, blob.uploads[0].header.Get("x-ms-blob-cache-control"))
	assertKeepsPage(t, blob.uploads[1])
}

func TestCopyFromFileKeepsMetadataAndProperties(t *testing.T) {
	blob := &propertiesBlob{}
	az := &AzStorage{storage: &newPropertiesStorage(t, blob).BlockBlob}
	file, err := os.CreateTemp(t.TempDir(), "page")
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteString("<html></html>")
	require.NoError(t, err)
	metadata, props := pageAttributes()

	require.NoError(t, az.CopyFromFile(internal.CopyFromFileOptions{Name: "page", File: file, Metadata: metadata, Properties: props}))

	require.Len(t, blob.uploads, 1)
	assertKeepsPage(t, blob.uploads[0])
}

// With preserve-acl, a truncate sets the ACL of an ADLS file, which Put Blob resets, back, as file uploads do. Put Block
// List keeps the ACL, so a block list commit leaves it alone.
func TestDatalakePreserveACLOnTruncate(t *testing.T) {
	blob := pageBlob()
	blob.acl = "user::rw-,group::r--,other::---"
	dl := newPropertiesStorage(t, blob)
	dl.Config.preserveACL = true

	require.NoError(t, dl.CommitBlocks("page", []string{"AAAA"}, nil, nil, nil))
	assert.Empty(t, blob.aclSets)

	require.NoError(t, dl.TruncateFile(internal.TruncateFileOptions{Name: "page", OldSize: -1, NewSize: 4}))
	assert.Len(t, blob.uploads, 2)
	assert.Equal(t, []string{blob.acl}, blob.aclSets)
}

func TestGetBlobAttrProperties(t *testing.T) {
	bb := &BlockBlob{}
	item := func(name, contentType string, cacheControl *string) *container.BlobItem {
		return &container.BlobItem{Name: to.Ptr(name), Properties: &container.BlobProperties{
			ContentLength: to.Ptr(int64(1)),
			LastModified:  to.Ptr(time.Now()),
			ContentType:   to.Ptr(contentType),
			CacheControl:  cacheControl,
		}}
	}

	attr, err := bb.getBlobAttr(item("page", "text/html", to.Ptr("max-age=60")))
	require.NoError(t, err)
	assert.Equal(t, &internal.BlobProperties{ContentType: "text/html", CacheControl: "max-age=60"}, attr.Properties)

	// Properties that an upload gives the blob anyway are not kept
	for _, blobItem := range []*container.BlobItem{item("page.html", "text/html", nil), item("data", defaultContentType, nil)} {
		attr, err = bb.getBlobAttr(blobItem)
		require.NoError(t, err)
		assert.Nil(t, attr.Properties, *blobItem.Name)
	}
}
