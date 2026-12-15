//go:build !authtest
// +build !authtest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBlob serves ranged GETs for a single blob whose content can be swapped at runtime,
// mimicking the service behaviour of returning a shorter 206 when the range exceeds the blob size.
// It also serves a committed block list, set separately from the content so that it can describe
// a blob that changed after its block list was fetched, and records the uploads it receives.
type fakeBlob struct {
	mu              sync.Mutex
	content         []byte
	contentEncoding string
	blocks          []int64 // sizes of the committed blocks
	cutBodies       int     // number of next downloads whose body is cut off halfway
	hangUps         int     // number of downloads after those that the server hangs up on before it responds
	chunked         bool    // send downloads without a Content-Length, as after the transport decompresses them
	headStatus      int     // if non-zero, status code returned by HEAD
	getNotFound     bool    // if true, GET returns 404 BlobNotFound
	uploads         []fakeUpload
	acceptEncodings []string
}

type fakeUpload struct {
	comp string // "block" for Put Block, "blocklist" for Put Block List, empty for Put Blob
	body []byte
}

func (f *fakeBlob) set(content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content = content
}

func (f *fakeBlob) setBlocks(sizes ...int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks = sizes
}

func (f *fakeBlob) cutNextBodies(count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutBodies = count
}

func (f *fakeBlob) setChunked(chunked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chunked = chunked
}

func (f *fakeBlob) setHeadStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headStatus = status
}

func (f *fakeBlob) setGetNotFound(notFound bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getNotFound = notFound
}

func (f *fakeBlob) setContentEncoding(encoding string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contentEncoding = encoding
}

func (f *fakeBlob) takeAcceptEncodings() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	encodings := f.acceptEncodings
	f.acceptEncodings = nil
	return encodings
}

func (f *fakeBlob) hangUpNext(count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hangUps = count
}

// takeUploads returns the uploads received since the last call
func (f *fakeBlob) takeUploads() []fakeUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	uploads := f.uploads
	f.uploads = nil
	return uploads
}

func (f *fakeBlob) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.uploads = append(f.uploads, fakeUpload{comp: r.URL.Query().Get("comp"), body: body})
		f.mu.Unlock()
		w.Header().Set("ETag", `"0x8DEADBEEF"`)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodHead:
		f.serveProperties(w)
	case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "blocklist":
		f.serveBlockList(w)
	case r.Method == http.MethodGet:
		f.serveRange(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeBlob) serveProperties(w http.ResponseWriter) {
	f.mu.Lock()
	size := len(f.content)
	encoding := f.contentEncoding
	headStatus := f.headStatus
	f.mu.Unlock()

	if headStatus != 0 {
		w.WriteHeader(headStatus)
		return
	}

	if encoding != "" {
		w.Header().Set("Content-Encoding", encoding)
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
	w.Header().Set("ETag", `"0x8DEADBEEF"`)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeBlob) serveBlockList(w http.ResponseWriter) {
	f.mu.Lock()
	blocks := f.blocks
	f.mu.Unlock()

	var list strings.Builder
	list.WriteString(`<?xml version="1.0" encoding="utf-8"?><BlockList><CommittedBlocks>`)
	for i, size := range blocks {
		name := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "block-%010d", i))
		fmt.Fprintf(&list, "<Block><Name>%s</Name><Size>%d</Size></Block>", name, size)
	}
	list.WriteString("</CommittedBlocks><UncommittedBlocks /></BlockList>")

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, list.String())
}

func (f *fakeBlob) serveRange(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	content := f.content
	encoding := f.contentEncoding
	f.acceptEncodings = append(f.acceptEncodings, r.Header.Get("Accept-Encoding"))
	cut := f.cutBodies > 0
	hangUp := false
	if cut {
		f.cutBodies--
	} else if f.hangUps > 0 {
		f.hangUps--
		hangUp = true
	}
	chunked := f.chunked
	getNotFound := f.getNotFound
	f.mu.Unlock()

	if getNotFound {
		w.Header().Set("x-ms-error-code", "BlobNotFound")
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if hangUp {
		// The connection closes before the server sends a response
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}

	size := int64(len(content))
	start, end := int64(0), size-1
	rng := r.Header.Get("x-ms-range")
	if rng == "" {
		rng = r.Header.Get("Range")
	}
	if rng != "" {
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		_, _ = fmt.Sscanf(parts[0], "%d", &start)
		if len(parts) == 2 && parts[1] != "" {
			_, _ = fmt.Sscanf(parts[1], "%d", &end)
		}
	}

	if start >= size {
		w.Header().Set("x-ms-error-code", "InvalidRange")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end = min(end, size-1)

	body := content[start : end+1]
	if encoding != "" {
		w.Header().Set("Content-Encoding", encoding)
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	if !chunked {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	}
	w.Header().Set("ETag", `"0x8DEADBEEF"`)
	w.WriteHeader(http.StatusPartialContent)
	if chunked {
		// Send the headers before the body, so that the server sends it in chunks instead of adding a Content-Length
		w.(http.Flusher).Flush()
	}
	if !cut {
		_, _ = w.Write(body)
		return
	}

	// The connection drops after half of the body, before the end of the range that the headers promise
	_, _ = w.Write(body[:len(body)/2])
	w.(http.Flusher).Flush()
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func newFakeBlobStorage(t *testing.T, content []byte) (*AzStorage, *BlockBlob, *fakeBlob) {
	t.Helper()
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	blob := &fakeBlob{content: content}
	srv := httptest.NewServer(blob)
	t.Cleanup(srv.Close)

	cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)

	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(AzStorageConfig{}))
	bb.Container = cli
	return &AzStorage{storage: bb}, bb, blob
}

func TestReadInBufferStaleSizeDoesNotLeakBuffer(t *testing.T) {
	az, _, blob := newFakeBlobStorage(t, bytes.Repeat([]byte("B"), 1024*1024))

	h := handlemap.NewHandle("f3target")
	h.Size = 1024 * 1024

	// blob is shrunk after the handle captured its size
	blob.set(bytes.Repeat([]byte("B"), 100))

	// simulate residue from a previously serviced request in the caller-owned buffer
	data := bytes.Repeat([]byte("S"), 128*1024)
	n, err := az.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Offset: 0, Data: data})
	require.NoError(t, err)
	assert.Equal(t, 100, n)
	assert.Equal(t, bytes.Repeat([]byte("B"), 100), data[:n])

	// offset beyond the new end of blob
	n, err = az.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Offset: 128 * 1024, Data: data})
	assert.Equal(t, syscall.ERANGE, err)
	assert.Equal(t, 0, n)
}

func TestReadInBufferStaleSizeWithoutHandle(t *testing.T) {
	az, _, _ := newFakeBlobStorage(t, bytes.Repeat([]byte("B"), 300))

	data := bytes.Repeat([]byte("S"), 256)
	n, err := az.ReadInBuffer(&internal.ReadInBufferOptions{Path: "f", Size: 1024, Offset: 200, Data: data})
	require.NoError(t, err)
	assert.Equal(t, 100, n)
	assert.Equal(t, bytes.Repeat([]byte("B"), 100), data[:n])
}

func TestBlockBlobReadInBufferReturnsBytesRead(t *testing.T) {
	_, bb, _ := newFakeBlobStorage(t, bytes.Repeat([]byte("B"), 1000))

	// full read of the requested range, buffer larger than range must be left untouched past length
	data := bytes.Repeat([]byte("S"), 500)
	var etag string
	n, err := bb.ReadInBuffer("f", 100, 200, data, &etag)
	require.NoError(t, err)
	assert.Equal(t, 200, n)
	assert.Equal(t, bytes.Repeat([]byte("B"), 200), data[:200])
	assert.Equal(t, bytes.Repeat([]byte("S"), 300), data[200:])
	assert.NotEmpty(t, etag)

	// short read when the range exceeds the blob
	data = bytes.Repeat([]byte("S"), 500)
	n, err = bb.ReadInBuffer("f", 900, 500, data, nil)
	require.NoError(t, err)
	assert.Equal(t, 100, n)

	// zero length reads till the end of blob, bounded by the buffer
	data = bytes.Repeat([]byte("S"), 500)
	n, err = bb.ReadInBuffer("f", 800, 0, data, nil)
	require.NoError(t, err)
	assert.Equal(t, 200, n)

	// requested length larger than the buffer is rejected
	n, err = bb.ReadInBuffer("f", 0, 600, data, nil)
	assert.Equal(t, syscall.EINVAL, err)
	assert.Equal(t, 0, n)

	n, err = bb.ReadInBuffer("f", 0, -1, data, nil)
	assert.Equal(t, syscall.EINVAL, err)
	assert.Equal(t, 0, n)
}

func TestBlockBlobReadRangeInBufferShortRead(t *testing.T) {
	_, bb, _ := newFakeBlobStorage(t, bytes.Repeat([]byte("B"), 1000))

	data := make([]byte, 500)
	require.NoError(t, bb.readRangeInBuffer("f", 500, 500, data))

	err := bb.readRangeInBuffer("f", 900, 500, data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "short read")
}

func TestBlockBlobReadBufferRange(t *testing.T) {
	_, bb, _ := newFakeBlobStorage(t, []byte("0123456789"))

	// A length of 0 reads from the offset to the end of the blob
	data, err := bb.ReadBuffer("f", 2, 0)
	require.NoError(t, err)
	assert.Equal(t, []byte("23456789"), data)

	data, err = bb.ReadBuffer("f", 10, 0)
	require.NoError(t, err)
	assert.Empty(t, data)

	_, err = bb.ReadBuffer("f", 11, 0)
	require.ErrorIs(t, err, syscall.ERANGE)

	_, err = bb.ReadBuffer("f", 0, -1)
	require.ErrorIs(t, err, syscall.EINVAL)
}

// blockListWithPartialLastBlock : block list of a 10 byte blob made of an 8 byte block and a partial 2 byte block
func blockListWithPartialLastBlock() *common.BlockOffsetList {
	return &common.BlockOffsetList{
		BlockIdLength: 16,
		BlockList: []*common.Block{
			{StartIndex: 0, EndIndex: 8, Id: common.GetBlockID(16)},
			{StartIndex: 8, EndIndex: 10, Id: common.GetBlockID(16)},
		},
	}
}

func TestCreateNewBlocksTruncatePartialLastBlock(t *testing.T) {
	_, bb, _ := newFakeBlobStorage(t, []byte("0123456789"))

	// Extending past the last block fills it up to the block size and appends a new block for the rest
	blockList := blockListWithPartialLastBlock()
	oldID := blockList.BlockList[1].Id
	err := bb.createNewBlocksTruncate(blockList, &internal.TruncateFileOptions{Name: "f", OldSize: 10, NewSize: 20, BlockSize: 8})
	require.NoError(t, err)
	require.Len(t, blockList.BlockList, 3)

	last := blockList.BlockList[1]
	assert.EqualValues(t, 8, last.StartIndex)
	assert.EqualValues(t, 16, last.EndIndex)
	assert.Equal(t, append([]byte("89"), make([]byte, 6)...), last.Data)
	assert.True(t, last.Dirty())
	assert.NotEqual(t, oldID, last.Id)

	assert.EqualValues(t, 16, blockList.BlockList[2].StartIndex)
	assert.EqualValues(t, 20, blockList.BlockList[2].EndIndex)
	assert.True(t, blockList.IsBlockListModified())

	// Extending within the last block only grows that block
	blockList = blockListWithPartialLastBlock()
	err = bb.createNewBlocksTruncate(blockList, &internal.TruncateFileOptions{Name: "f", OldSize: 10, NewSize: 12, BlockSize: 8})
	require.NoError(t, err)
	require.Len(t, blockList.BlockList, 2)
	assert.EqualValues(t, 12, blockList.BlockList[1].EndIndex)
	assert.Equal(t, []byte("89\x00\x00"), blockList.BlockList[1].Data)
}

func TestCreateNewBlocksTruncateBlobShrunk(t *testing.T) {
	// The blob lost its last byte after the block list was fetched, so the existing data of the last block is short
	_, bb, _ := newFakeBlobStorage(t, []byte("012345678"))

	blockList := blockListWithPartialLastBlock()
	err := bb.createNewBlocksTruncate(blockList, &internal.TruncateFileOptions{Name: "f", OldSize: 10, NewSize: 20, BlockSize: 8})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "short read")
}

func TestCreateNewBlocksTruncateAtBlockLimit(t *testing.T) {
	_, bb, _ := newFakeBlobStorage(t, nil)

	blockList := &common.BlockOffsetList{BlockIdLength: 16}
	for i := range int64(blockblob.MaxBlocks) {
		blockList.BlockList = append(blockList.BlockList, &common.Block{StartIndex: i, EndIndex: i + 1})
	}

	// A blob that already has the maximum number of blocks can not get another one
	err := bb.createNewBlocksTruncate(blockList, &internal.TruncateFileOptions{Name: "f", OldSize: blockblob.MaxBlocks, NewSize: blockblob.MaxBlocks + 1})
	require.Error(t, err)
	assert.Len(t, blockList.BlockList, blockblob.MaxBlocks)
}

func TestReadInBufferCutOffBody(t *testing.T) {
	content := make([]byte, 1000)
	for i := range content {
		content[i] = byte(i)
	}
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunked), func(t *testing.T) {
			az, bb, blob := newFakeBlobStorage(t, content)
			blob.setChunked(chunked)
			if chunked {
				// The body comes without a Content-Length, as when the transport decompresses a gzip encoded blob
				req, err := http.NewRequest(http.MethodGet, bb.Container.URL()+"/f", nil)
				require.NoError(t, err)
				req.Header.Set("x-ms-range", "bytes=0-99")
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				require.EqualValues(t, -1, resp.ContentLength)
			}

			// A body that ends cleanly before the end of the range is a shorter blob
			data := make([]byte, 500)
			n, err := bb.ReadInBuffer("f", 900, 500, data, nil)
			require.NoError(t, err)
			assert.Equal(t, 100, n)
			assert.Equal(t, content[900:], data[:n])

			// The reader downloads the rest of a body that was cut off once
			blob.cutNextBodies(1)
			n, err = bb.ReadInBuffer("f", 100, 500, data, nil)
			require.NoError(t, err)
			assert.Equal(t, 500, n)
			assert.Equal(t, content[100:600], data)

			// A body that is cut off fails the read when the request for the rest fails, here because the server hangs
			// up, with an error that wraps io.EOF
			blob.cutNextBodies(1)
			blob.hangUpNext(100)
			n, err = bb.ReadInBuffer("f", 100, 500, data, nil)
			require.Error(t, err)
			assert.Equal(t, 0, n)
			blob.hangUpNext(0)

			// A body that is cut off on every retry fails the read, also when the range goes past the end of the blob,
			// instead of returning the part that was received as if the blob were shorter
			for _, offset := range []int64{100, 900} {
				blob.cutNextBodies(100)
				n, err = bb.ReadInBuffer("f", offset, 500, make([]byte, 500), nil)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				assert.Equal(t, 0, n)
			}

			blob.cutNextBodies(100)
			h := handlemap.NewHandle("f")
			h.Size = int64(len(content))
			n, err = az.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Offset: 0, Data: data})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			assert.Equal(t, 0, n)
			blob.cutNextBodies(0)
		})
	}
}

// shortBodyTransport answers with a body that ends cleanly before the length that its Content-Length promises.
// The HTTP transport reports such a body as io.ErrUnexpectedEOF, so this checks the Content-Length check on its own.
type shortBodyTransport struct{}

func (shortBodyTransport) Do(req *http.Request) (*http.Response, error) {
	header := http.Header{}
	header.Set("Content-Length", "500")
	header.Set("Content-Range", "bytes 0-499/1000")
	header.Set("ETag", `"0x8DEADBEEF"`)
	return &http.Response{
		StatusCode:    http.StatusPartialContent,
		Header:        header,
		ContentLength: 500,
		Body:          io.NopCloser(bytes.NewReader(make([]byte, 250))),
		Request:       req,
	}, nil
}

func TestReadInBufferBodyShorterThanContentLength(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	cli, err := container.NewClientWithNoCredential("https://account.blob.core.windows.net/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: shortBodyTransport{}, Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)
	bb := &BlockBlob{Container: cli}

	n, err := bb.ReadInBuffer("f", 0, 500, make([]byte, 500), nil)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, 0, n)
}

func TestReadInBufferZeroLengthRequestsBufferSize(t *testing.T) {
	var ranges []string
	_, bb, blob := newFakeBlobStorage(t, bytes.Repeat([]byte("B"), 1000))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("x-ms-range"))
		blob.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)
	bb.Container = cli

	n, err := bb.ReadInBuffer("f", 100, 0, make([]byte, 300), nil)
	require.NoError(t, err)
	assert.Equal(t, 300, n)

	// An empty buffer reads nothing, without a request for the rest of the blob
	n, err = bb.ReadInBuffer("f", 100, 0, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	assert.Equal(t, []string{"bytes=100-399"}, ranges)
}

func TestWriteBlobShorterThanBlockList(t *testing.T) {
	content := []byte("0123456789abcdef")
	_, bb, blob := newFakeBlobStorage(t, content)
	blob.setBlocks(8, 8)
	options := &internal.WriteFileOptions{Handle: handlemap.NewHandle("f"), Offset: 12, Data: []byte("XY")}

	// Overwriting the middle of the second block uploads it with the rest of its existing data
	require.NoError(t, bb.Write(options))
	uploads := blob.takeUploads()
	require.Len(t, uploads, 2)
	assert.Equal(t, fakeUpload{comp: "block", body: []byte("89abXYef")}, uploads[0])
	assert.Equal(t, "blocklist", uploads[1].comp)

	// The blob lost its last 6 bytes after its block list was fetched, so the second block can not be read in full
	blob.set(content[:10])
	err := bb.Write(options)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "short read")
	assert.Empty(t, blob.takeUploads())
}

func TestWriteNoBlocksReadErrorsAndNonZeroOffset(t *testing.T) {
	t.Run("failed property read does not upload", func(t *testing.T) {
		_, bb, blob := newFakeBlobStorage(t, []byte("existing"))
		blob.setHeadStatus(http.StatusInternalServerError)

		err := bb.Write(&internal.WriteFileOptions{
			Handle: handlemap.NewHandle("f"),
			Offset: 0,
			Data:   []byte("new"),
		})
		require.Error(t, err)
		assert.Empty(t, blob.takeUploads())
	})

	t.Run("failed download read does not upload", func(t *testing.T) {
		_, bb, blob := newFakeBlobStorage(t, []byte("existing"))
		blob.hangUpNext(100)

		err := bb.Write(&internal.WriteFileOptions{
			Handle: handlemap.NewHandle("f"),
			Offset: 0,
			Data:   []byte("new"),
		})
		require.Error(t, err)
		assert.Empty(t, blob.takeUploads())
	})

	t.Run("ENOENT download discards allocated buffer", func(t *testing.T) {
		_, bb, blob := newFakeBlobStorage(t, []byte("0123456789"))
		blob.setGetNotFound(true)

		err := bb.Write(&internal.WriteFileOptions{
			Handle: handlemap.NewHandle("f"),
			Offset: 0,
			Data:   []byte("hi"),
		})
		require.NoError(t, err)
		uploads := blob.takeUploads()
		require.Len(t, uploads, 1)
		assert.Equal(t, fakeUpload{comp: "", body: []byte("hi")}, uploads[0])
	})

	t.Run("non-zero offset on empty blob zero-fills gap", func(t *testing.T) {
		_, bb, blob := newFakeBlobStorage(t, nil)

		err := bb.Write(&internal.WriteFileOptions{
			Handle: handlemap.NewHandle("f"),
			Offset: 4,
			Data:   []byte("abc"),
		})
		require.NoError(t, err)
		uploads := blob.takeUploads()
		require.Len(t, uploads, 1)
		assert.Equal(t, fakeUpload{comp: "", body: []byte{0, 0, 0, 0, 'a', 'b', 'c'}}, uploads[0])
	})
}

func TestTruncateBlobShorterThanCachedSize(t *testing.T) {
	content := []byte("0123456789abcdef")
	for _, tc := range []struct {
		name    string
		blocks  []int64
		options internal.TruncateFileOptions
		uploads []fakeUpload
	}{
		{
			// removeBlocksTruncate keeps the start of the block that the new size falls in
			name:    "shrink into a block",
			blocks:  []int64{8, 8},
			options: internal.TruncateFileOptions{Name: "f", OldSize: 16, NewSize: 12, BlockSize: 8},
			uploads: []fakeUpload{{comp: "block", body: []byte("89ab")}, {comp: "blocklist"}},
		},
		{
			// TruncateFileWithoutBlocks uploads the whole blob again
			name:    "shrink without blocks",
			options: internal.TruncateFileOptions{Name: "f", OldSize: 16, NewSize: 12},
			uploads: []fakeUpload{{body: []byte("0123456789ab")}},
		},
		{
			name:    "extend without blocks",
			options: internal.TruncateFileOptions{Name: "f", OldSize: 16, NewSize: 20},
			uploads: []fakeUpload{{body: append([]byte("0123456789abcdef"), 0, 0, 0, 0)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, bb, blob := newFakeBlobStorage(t, content)
			blob.setBlocks(tc.blocks...)

			require.NoError(t, bb.TruncateFile(tc.options))
			uploads := blob.takeUploads()
			require.Len(t, uploads, len(tc.uploads))
			for i, upload := range tc.uploads {
				assert.Equal(t, upload.comp, uploads[i].comp)
				if upload.body != nil {
					assert.Equal(t, upload.body, uploads[i].body)
				}
			}

			// The blob lost its last 6 bytes after its size was cached, so the data to keep can not be read in full
			blob.set(content[:10])
			err := bb.TruncateFile(tc.options)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "short read")
			assert.Empty(t, blob.takeUploads())
		})
	}
}

func paddedGzipMember(t *testing.T, uncompressed []byte, targetLen int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(uncompressed)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	compressed := buf.Bytes()
	padding := targetLen - len(compressed) - 2
	require.GreaterOrEqual(t, padding, 4)

	out := make([]byte, 0, targetLen)
	out = append(out, compressed[:10]...)
	out[3] |= 0x04 // RFC 1952 FEXTRA
	out = binary.LittleEndian.AppendUint16(out, uint16(padding))
	out = append(out, 'B', 'F')
	out = binary.LittleEndian.AppendUint16(out, uint16(padding-4))
	out = append(out, make([]byte, padding-4)...)
	out = append(out, compressed[10:]...)
	require.Len(t, out, targetLen)
	return out
}

func TestGzipEncodedBlobReadsReturnConsistentRawBytes(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	defer config.ResetConfig()

	const (
		totalSize = 16384
		halfSize  = totalSize / 2
	)
	polyglot := append(
		paddedGzipMember(t, bytes.Repeat([]byte("A"), totalSize), halfSize),
		paddedGzipMember(t, bytes.Repeat([]byte("B"), halfSize), halfSize)...,
	)
	require.Len(t, polyglot, totalSize)

	var tinyBuf bytes.Buffer
	zw := gzip.NewWriter(&tinyBuf)
	_, err := zw.Write([]byte("a\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	tinyGzip := tinyBuf.Bytes()
	require.Greater(t, len(tinyGzip), 2)

	// Explicitly set disable-compression: false to verify the deprecated setting is ignored
	// and the production transport still refuses automatic gzip decompression.
	cfgYAML := "azstorage:\n  account-name: account\n  container: container\n  mode: key\n  account-key: dGVzdGtleQ==\n  disable-compression: false\n"
	require.NoError(t, config.ReadConfigFromReader(strings.NewReader(cfgYAML)))
	var opt AzStorageOptions
	require.NoError(t, config.UnmarshalKey(compName, &opt))
	az := &AzStorage{}
	require.NoError(t, ParseAndValidateConfig(az, opt))
	az.stConfig.maxRetries = 1
	az.stConfig.backoffTime = 0
	az.stConfig.maxRetryDelay = 0

	blob := &fakeBlob{content: polyglot}
	blob.setContentEncoding("gzip")
	srv := httptest.NewServer(blob)
	t.Cleanup(srv.Close)

	svcOpts, err := getAzBlobServiceClientOptions(&az.stConfig)
	require.NoError(t, err)
	cli, err := container.NewClientWithNoCredential(srv.URL+"/account/container", &container.ClientOptions{
		ClientOptions: svcOpts.ClientOptions,
	})
	require.NoError(t, err)

	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(az.stConfig))
	bb.Container = cli

	dl := &Datalake{}
	require.NoError(t, dl.Configure(az.stConfig))
	dl.BlockBlob.Container = cli

	for _, backend := range []struct {
		name string
		conn AzConnection
	}{
		{name: "BlockBlob", conn: bb},
		{name: "Datalake", conn: dl},
	} {
		t.Run(backend.name, func(t *testing.T) {
			blob.set(polyglot)
			_ = blob.takeAcceptEncodings()

			whole := make([]byte, totalSize)
			n, err := backend.conn.ReadInBuffer("f", 0, totalSize, whole, nil)
			require.NoError(t, err)
			assert.Equal(t, totalSize, n)
			assert.Equal(t, polyglot, whole)

			split := make([]byte, totalSize)
			n1, err := backend.conn.ReadInBuffer("f", 0, halfSize, split[:halfSize], nil)
			require.NoError(t, err)
			n2, err := backend.conn.ReadInBuffer("f", halfSize, halfSize, split[halfSize:], nil)
			require.NoError(t, err)
			assert.Equal(t, totalSize, n1+n2)
			assert.Equal(t, polyglot, split)

			unaligned := make([]byte, 4096)
			n3, err := backend.conn.ReadInBuffer("f", 4096, 4096, unaligned, nil)
			require.NoError(t, err)
			assert.Equal(t, 4096, n3)
			assert.Equal(t, polyglot[4096:8192], unaligned)

			// A mid-stream disconnect retries at the raw byte offset rather than a decoded offset.
			blob.cutNextBodies(1)
			retried := make([]byte, totalSize)
			n4, err := backend.conn.ReadInBuffer("f", 0, totalSize, retried, nil)
			require.NoError(t, err)
			assert.Equal(t, totalSize, n4)
			assert.Equal(t, polyglot, retried)

			buffered, err := backend.conn.ReadBuffer("f", 0, totalSize)
			require.NoError(t, err)
			assert.Equal(t, polyglot, buffered)

			// ReadToFile when decompressed size > compressed size (used by file_cache).
			polyFile, err := os.Create(filepath.Join(t.TempDir(), "polyglot.gz"))
			require.NoError(t, err)
			require.NoError(t, backend.conn.ReadToFile("f", 0, totalSize, polyFile))
			require.NoError(t, polyFile.Close())
			gotPolyFile, err := os.ReadFile(polyFile.Name())
			require.NoError(t, err)
			assert.Equal(t, polyglot, gotPolyFile)

			// ReadToFile when decompressed size <= compressed size (previously panicked in azblob).
			blob.set(tinyGzip)
			tinyFile, err := os.Create(filepath.Join(t.TempDir(), "tiny.gz"))
			require.NoError(t, err)
			require.NoError(t, backend.conn.ReadToFile("f", 0, int64(len(tinyGzip)), tinyFile))
			require.NoError(t, tinyFile.Close())
			gotTinyFile, err := os.ReadFile(tinyFile.Name())
			require.NoError(t, err)
			assert.Equal(t, tinyGzip, gotTinyFile)

			for _, ae := range blob.takeAcceptEncodings() {
				assert.Empty(t, ae)
			}
		})
	}
}
