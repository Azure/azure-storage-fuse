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
	mu        sync.Mutex
	content   []byte
	blocks    []int64
	header    http.Header // headers of get properties, such as Content-Type and x-ms-meta-*
	acl       string
	aclGetErr int
	aclSetErr int
	putErr    int
	uploads   []propertiesUpload
	propGets  int
	aclGets   int
	aclSets   []string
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
		b.aclGets++
		if b.aclGetErr != 0 {
			w.WriteHeader(b.aclGetErr)
			return
		}
		w.Header().Set("x-ms-acl", b.acl)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPatch && query.Get("action") == "setAccessControl":
		b.aclSets = append(b.aclSets, r.Header.Get("x-ms-acl"))
		if b.aclSetErr != 0 {
			w.WriteHeader(b.aclSetErr)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		b.propGets++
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
		if b.putErr != 0 {
			w.WriteHeader(b.putErr)
			return
		}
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
			"Content-Type":        {"text/html"},
			"Content-Encoding":    {"gzip"},
			"Content-Language":    {"en"},
			"Content-Disposition": {"inline"},
			"Cache-Control":       {"max-age=60"},
			"X-Ms-Meta-Owner":     {"app"},
		},
	}
}

func pageAttributes() (map[string]*string, *internal.BlobProperties) {
	return map[string]*string{"owner": to.Ptr("app")},
		&internal.BlobProperties{ContentType: "text/html", ContentEncoding: "gzip", ContentLanguage: "en",
			ContentDisposition: "inline", CacheControl: "max-age=60"}
}

// assertKeepsPage checks that an upload keeps the metadata and HTTP properties of the page
func assertKeepsPage(t *testing.T, upload propertiesUpload) {
	t.Helper()
	assert.Equal(t, "app", upload.header.Get("x-ms-meta-owner"))
	assert.Equal(t, "text/html", upload.header.Get("x-ms-blob-content-type"))
	assert.Equal(t, "gzip", upload.header.Get("x-ms-blob-content-encoding"))
	assert.Equal(t, "en", upload.header.Get("x-ms-blob-content-language"))
	assert.Equal(t, "inline", upload.header.Get("x-ms-blob-content-disposition"))
	assert.Equal(t, "max-age=60", upload.header.Get("x-ms-blob-cache-control"))
}

func TestTruncateKeepsMetadataAndProperties(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocks  []int64
		options internal.TruncateFileOptions
		comps   []string
	}{
		{name: "to zero", options: internal.TruncateFileOptions{OldSize: -1, NewSize: 0}, comps: []string{""}},
		{name: "without blocks", options: internal.TruncateFileOptions{OldSize: -1, NewSize: 4}, comps: []string{""}},
		{name: "using blocks", blocks: []int64{8, 8}, options: internal.TruncateFileOptions{OldSize: -1, NewSize: 24, BlockSize: 8},
			comps: []string{"block", "blocklist"}},
		{name: "known size without blocks", options: internal.TruncateFileOptions{OldSize: 16, NewSize: 4}, comps: []string{""}},
		{name: "known size using blocks", blocks: []int64{8, 8}, options: internal.TruncateFileOptions{OldSize: 16, NewSize: 24, BlockSize: 8},
			comps: []string{"block", "blocklist"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := pageBlob()
			blob.blocks = tc.blocks
			dl := newPropertiesStorage(t, blob)
			tc.options.Name = "page"

			require.NoError(t, dl.BlockBlob.TruncateFile(tc.options))

			assert.Equal(t, 1, blob.propGets)
			require.Len(t, blob.uploads, len(tc.comps))
			for i, comp := range tc.comps {
				assert.Equal(t, comp, blob.uploads[i].comp)
			}
			assertKeepsPage(t, blob.uploads[len(tc.comps)-1])
		})
	}
}

func TestTruncateKnownSizeNoOpSkipsProperties(t *testing.T) {
	blob := pageBlob()
	dl := newPropertiesStorage(t, blob)

	require.NoError(t, dl.BlockBlob.TruncateFile(internal.TruncateFileOptions{Name: "page", OldSize: 16, NewSize: 16}))
	assert.Zero(t, blob.propGets)
	assert.Empty(t, blob.uploads)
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
	for _, tc := range []struct {
		name      string
		size      int64
		blockSize int64
		putErr    int
		comps     []string
		aclGets   int
		restore   bool
	}{
		{name: "to zero with block cache", blockSize: 8, comps: []string{""}, aclGets: 1, restore: true},
		{name: "small Put Blob", size: 4, comps: []string{""}, aclGets: 1, restore: true},
		{name: "no size change", size: 16},
		{name: "Put Block List", size: 24, blockSize: 8, comps: []string{"block", "blocklist"}},
		{name: "rejected Put Blob", putErr: http.StatusForbidden, comps: []string{""}, aclGets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := pageBlob()
			blob.acl = "user::rw-,group::r--,other::---"
			blob.blocks = []int64{8, 8}
			blob.putErr = tc.putErr
			dl := newPropertiesStorage(t, blob)
			dl.Config.preserveACL = true

			err := dl.TruncateFile(internal.TruncateFileOptions{Name: "page", OldSize: -1, NewSize: tc.size, BlockSize: tc.blockSize})
			if tc.putErr != 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Len(t, blob.uploads, len(tc.comps))
			for i, comp := range tc.comps {
				assert.Equal(t, comp, blob.uploads[i].comp)
			}
			assert.Equal(t, tc.aclGets, blob.aclGets)
			if tc.restore {
				assert.Equal(t, []string{blob.acl}, blob.aclSets)
			} else {
				assert.Empty(t, blob.aclSets)
			}
		})
	}
}

func TestDatalakeCommitDoesNotTouchACL(t *testing.T) {
	blob := pageBlob()
	blob.acl = "user::rw-,group::r--,other::---"
	dl := newPropertiesStorage(t, blob)
	dl.Config.preserveACL = true

	require.NoError(t, dl.CommitBlocks("page", []string{"AAAA"}, nil, nil, nil))
	assert.Zero(t, blob.aclGets)
	assert.Empty(t, blob.aclSets)
}

func TestDatalakeTruncateACLIsBestEffort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		getErr int
		setErr int
	}{
		{name: "cannot read ACL", getErr: http.StatusForbidden},
		{name: "cannot restore ACL", setErr: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := pageBlob()
			blob.acl = "user::rw-,group::r--,other::---"
			blob.aclGetErr, blob.aclSetErr = tc.getErr, tc.setErr
			dl := newPropertiesStorage(t, blob)
			dl.Config.preserveACL = true

			require.NoError(t, dl.TruncateFile(internal.TruncateFileOptions{Name: "page", OldSize: -1, NewSize: 0}))
			assert.Len(t, blob.uploads, 1)
			assert.Equal(t, 1, blob.aclGets)
			if tc.getErr != 0 {
				assert.Empty(t, blob.aclSets)
			} else {
				assert.Equal(t, []string{blob.acl}, blob.aclSets)
			}
		})
	}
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

	// No separate properties are needed when the extension already supplies the upload type.
	for _, contentType := range []string{"", defaultContentType, "application/json"} {
		attr, err = bb.getBlobAttr(item("data.json", contentType, nil))
		require.NoError(t, err)
		assert.Nil(t, attr.Properties)
	}

	attr, err = bb.getBlobAttr(item("welcome", "text/html", nil))
	require.NoError(t, err)
	assert.Equal(t, &internal.BlobProperties{ContentType: "text/html"}, attr.Properties)
}
