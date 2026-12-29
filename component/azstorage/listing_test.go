// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vibhansa-msft/blobfilter"
)

// fakeListing serves hierarchical List Blobs and Get Blob Properties requests for a container of blobs, and counts them.
// Like an account without a hierarchical namespace, it lists blobs and prefixes in the order of the UTF-16 code units
// of their names, and continues a listing after the marker.
type fakeListing struct {
	mu      sync.Mutex
	blobs   []string        // sorted names of the blobs
	markers map[string]bool // blobs that are directory marker blobs
	empty   map[int]bool    // list requests, counted from 1, that get a page without results but with a marker
	lists   int
	heads   []string // paths of the Get Blob Properties requests

	headStatus int
	taggedBlob string

	// listFileForPrefix lists a file for the prefix of its name with a trailing "/", as accounts with a hierarchical
	// namespace do
	listFileForPrefix bool
}

func newFakeListing(markers []string, blobs ...string) *fakeListing {
	f := &fakeListing{blobs: append(slices.Clone(markers), blobs...), markers: map[string]bool{}}
	for _, marker := range markers {
		f.markers[marker] = true
	}
	slices.SortFunc(f.blobs, compareUTF16)
	return f
}

func (f *fakeListing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	name := strings.TrimPrefix(r.URL.Path, "/account/container/")
	switch {
	case r.Method == http.MethodHead:
		f.heads = append(f.heads, r.URL.Path)
		if f.headStatus != 0 {
			if f.headStatus == http.StatusForbidden {
				w.Header().Set("x-ms-error-code", "AuthorizationPermissionMismatch")
			}
			w.WriteHeader(f.headStatus)
			return
		}
		if !slices.Contains(f.blobs, name) {
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.markers[name] {
			w.Header().Set("x-ms-meta-hdi_isfolder", "true")
		}
		w.Header().Set("Content-Length", "0")
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		w.Header().Set("x-ms-creation-time", "Mon, 01 Jan 2024 00:00:00 GMT")
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "list":
		f.lists++
		f.serveList(w, r)
	case r.Method == http.MethodGet && r.URL.Query().Get("comp") == "tags":
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeListing) serveList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	prefix, delimiter, marker := query.Get("prefix"), query.Get("delimiter"), query.Get("marker")
	maxResults, err := strconv.Atoi(query.Get("maxresults"))
	if err != nil || maxResults <= 0 {
		maxResults = 5000
	}

	if f.empty[f.lists] {
		// The service can return a page without results, with a marker that continues the listing where it started
		next := ""
		for _, name := range f.blobs {
			if strings.HasPrefix(name, prefix) && compareUTF16(name, marker) >= 0 {
				next = name
				break
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, "<EnumerationResults><Blobs></Blobs><NextMarker>"+next+"</NextMarker></EnumerationResults>")
		return
	}

	var entries strings.Builder
	count, next, lastPrefix := 0, "", ""
	for _, name := range f.blobs {
		rest, listed := strings.CutPrefix(name, prefix)
		if !listed && f.listFileForPrefix && name+"/" == prefix {
			rest, listed = "", true
		}
		if !listed || compareUTF16(name, marker) < 0 {
			continue
		}
		entry, isPrefix := name, false
		if i := strings.Index(rest, delimiter); delimiter != "" && i >= 0 {
			entry, isPrefix = name[:len(prefix)+i+1], true
		}
		if isPrefix && entry == lastPrefix {
			continue
		}
		if count == maxResults {
			next = name
			break
		}
		count++
		if isPrefix {
			lastPrefix = entry
			fmt.Fprintf(&entries, "<BlobPrefix><Name>%s</Name></BlobPrefix>", entry)
			continue
		}
		metadata := ""
		if f.markers[name] {
			metadata = "<Metadata><hdi_isfolder>true</hdi_isfolder></Metadata>"
		}
		if name == f.taggedBlob && strings.Contains(query.Get("include"), "tags") {
			metadata += "<Tags><TagSet><Tag><Key>domain</Key><Value>optical</Value></Tag></TagSet></Tags>"
		}
		fmt.Fprintf(&entries, "<Blob><Name>%s</Name><Properties><Last-Modified>Mon, 01 Jan 2024 00:00:00 GMT</Last-Modified>"+
			"<Content-Length>1</Content-Length><BlobType>BlockBlob</BlobType></Properties>%s</Blob>", name, metadata)
	}

	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, "<EnumerationResults><Blobs>"+entries.String()+"</Blobs><NextMarker>"+next+"</NextMarker></EnumerationResults>")
}

func newFakeListingStorage(t *testing.T, listing http.Handler) (*AzStorage, *BlockBlob) {
	t.Helper()
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	server := httptest.NewServer(listing)
	t.Cleanup(server.Close)

	client, err := container.NewClientWithNoCredential(server.URL+"/account/container", &container.ClientOptions{
		ClientOptions: azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	require.NoError(t, err)

	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(AzStorageConfig{}))
	bb.Container = client
	return &AzStorage{storage: bb}, bb
}

// streamDirNames lists a directory page by page with StreamDir and returns the names of its entries.
func streamDirNames(t *testing.T, az *AzStorage, dir string, count int32) []string {
	t.Helper()
	var names []string
	token := ""
	for {
		entries, next, err := az.StreamDir(internal.StreamDirOptions{Name: dir, Token: token, Count: count})
		require.NoError(t, err)
		for _, entry := range entries {
			names = append(names, entry.Name)
		}
		if next == "" {
			return names
		}
		token = next
	}
}

func TestReadDirDoesNotLookUpVirtualDirectories(t *testing.T) {
	var blobs []string
	for i := range 6000 {
		blobs = append(blobs, fmt.Sprintf("dir%05d/file", i))
	}
	listing := newFakeListing(nil, blobs...)
	az, _ := newFakeListingStorage(t, listing)

	entries, err := az.ReadDir(internal.ReadDirOptions{Name: "/"})
	require.NoError(t, err)
	assert.Len(t, entries, 6000)
	assert.Equal(t, 2, listing.lists)
	// Only the marker blob of the first directory of the second page can be on the first page
	assert.Equal(t, []string{"/account/container/dir05000"}, listing.heads)
}

// A marker blob sorts right before the prefix of its directory, so it is only on an earlier page if the page of the
// prefix starts with the name of the directory.
func TestListLooksUpMarkerBlobsOnlyAtPageBoundary(t *testing.T) {
	listing := newFakeListing([]string{"sub/b"}, "sub/a/file", "sub/b.txt", "sub/b/file", "sub/c/file")
	az, bb := newFakeListingStorage(t, listing)
	bb.Config.prefixPath = "sub"

	// Pages of two entries: [a/ b] [b.txt b/] [c/]
	assert.ElementsMatch(t, []string{"a", "b", "b.txt", "c"}, streamDirNames(t, az, "/", 2))
	assert.Equal(t, []string{"/account/container/sub/b", "/account/container/sub/c"}, listing.heads)
}

// GetAttr returns the file for a name that is both a file and a virtual directory, so the listing does as well.
func TestListFileHidesVirtualDirectoryOfSameName(t *testing.T) {
	listing := newFakeListing(nil, "dir", "dir/file", "other")
	az, _ := newFakeListingStorage(t, listing)

	entries, err := az.ReadDir(internal.ReadDirOptions{Name: "/"})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "dir", entries[0].Name)
	assert.False(t, entries[0].IsDir())
	assert.Equal(t, "other", entries[1].Name)
}

func TestGetAttrUsingListMakesAtMostTwoCalls(t *testing.T) {
	blobs := []string{"dir/a/file", "dir/filtered", "dir/filtered/file", "dir/marker/file"}
	for i := range 200 {
		blobs = append(blobs, fmt.Sprintf("dir/a-%03d", i), fmt.Sprintf("dir/b.%03d", i), fmt.Sprintf("dir/filtered-%03d", i))
	}
	listing := newFakeListing([]string{"dir/marker"}, blobs...)
	_, bb := newFakeListingStorage(t, listing)
	bb.Config.virtualDirectory = true
	bb.Config.maxResultsForList = DefaultMaxResultsForList
	bb.Config.filter = &blobfilter.BlobFilter{}
	require.NoError(t, bb.Config.filter.Configure("name=^[ab].*"))

	for _, tt := range []struct {
		name  string
		dir   bool
		err   error
		lists int
	}{
		{name: "dir/a-005", lists: 1},
		{name: "dir/marker", dir: true, lists: 1},
		// The prefix of the directory comes after the 200 blobs that start with its name
		{name: "dir/a", dir: true, lists: 2},
		{name: "dir/b", err: syscall.ENOENT, lists: 2},
		// The filter leaves out the file of the name, and the child of the directory, which still shows that it exists
		{name: "dir/filtered", dir: true, lists: 2},
		{name: "dir/filtered-005", err: syscall.ENOENT, lists: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listing.lists = 0
			attr, err := bb.GetAttr(tt.name)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.name, attr.Path)
				assert.Equal(t, tt.dir, attr.IsDir())
			}
			assert.Equal(t, tt.lists, listing.lists)
			assert.Empty(t, listing.heads)
		})
	}
}

// The service can return a page without results but with a marker, which is not the end of the listing.
func TestGetAttrUsingListSkipsEmptyPages(t *testing.T) {
	blobs := []string{"dir/a/file", "dir/file"}
	for i := range 10 {
		blobs = append(blobs, fmt.Sprintf("dir/a-%03d", i))
	}
	listing := newFakeListing(nil, blobs...)
	_, bb := newFakeListingStorage(t, listing)
	bb.Config.virtualDirectory = true
	bb.Config.maxResultsForList = DefaultMaxResultsForList

	for _, tt := range []struct {
		name  string
		empty map[int]bool
		dir   bool
		lists int
	}{
		// Both the exact-name search and the child probe can start with several empty pages.
		{name: "dir/file", empty: map[int]bool{1: true, 2: true}, lists: 3},
		{name: "dir/a", empty: map[int]bool{2: true, 3: true}, dir: true, lists: 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listing.lists, listing.empty = 0, tt.empty

			attr, err := bb.GetAttr(tt.name)
			require.NoError(t, err)
			assert.Equal(t, tt.dir, attr.IsDir())
			assert.Equal(t, tt.lists, listing.lists)
		})
	}
}

func TestGetAttrUsingListRejectsUnnamedEntries(t *testing.T) {
	for _, entry := range []struct {
		name string
		xml  string
	}{
		{name: "blob", xml: "<Blob><Properties><Content-Length>1</Content-Length></Properties></Blob>"},
		{name: "prefix", xml: "<BlobPrefix><Name></Name></BlobPrefix>"},
	} {
		for _, childProbe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/child-probe=%t", entry.name, childProbe), func(t *testing.T) {
				_, bb := newFakeListingStorage(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					if childProbe && r.URL.Query().Get("prefix") == "dir" {
						_, _ = io.WriteString(w, "<EnumerationResults><Blobs><Blob><Name>dir-01</Name></Blob></Blobs><NextMarker>more</NextMarker></EnumerationResults>")
						return
					}
					_, _ = io.WriteString(w, "<EnumerationResults><Blobs>"+entry.xml+"</Blobs></EnumerationResults>")
				}))
				bb.Config.virtualDirectory = true

				attr, err := bb.GetAttr("dir")
				require.ErrorContains(t, err, "without a name")
				assert.NotErrorIs(t, err, syscall.ENOENT)
				assert.Nil(t, attr)
			})
		}
	}
}

// Accounts with a hierarchical namespace list a file for the prefix of its name with a trailing "/", so GetAttr must
// not take a file that the filter leaves out for a child of a directory of the same name.
func TestGetAttrUsingListDoesNotTakeFileForItsChild(t *testing.T) {
	listing := newFakeListing(nil, "dir/f", "dir/f-000", "dir/f-001", "dir/f-002")
	listing.listFileForPrefix = true
	_, bb := newFakeListingStorage(t, listing)
	bb.Config.virtualDirectory = true
	bb.Config.maxResultsForList = DefaultMaxResultsForList
	require.NoError(t, bb.SetFilter("name=^[^f].*"))

	_, err := bb.GetAttr("dir/f")
	require.ErrorIs(t, err, syscall.ENOENT)
	assert.Equal(t, 2, listing.lists)
}

// A file hides the virtual directory of the same name only if the filter lists it, also when the file is on the page
// before the directory.
func TestListShowsDirectoryOfFilteredFileAtPageBoundary(t *testing.T) {
	listing := newFakeListing(nil, "a/file", "b", "b.txt", "b/file", "c/file")
	az, bb := newFakeListingStorage(t, listing)
	bb.Config.filter = &blobfilter.BlobFilter{}
	require.NoError(t, bb.Config.filter.Configure("name=^[ac].*"))

	// Pages of two entries: [a/ b] [b.txt b/] [c/], the filter leaves out the files b and b.txt
	assert.ElementsMatch(t, []string{"a", "b", "c"}, streamDirNames(t, az, "/", 2))
}

func TestListPropagatesBoundaryHeadErrors(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			listing := newFakeListing(nil, "b", "b/file")
			listing.headStatus = status
			az, _ := newFakeListingStorage(t, listing)

			first, token, err := az.StreamDir(internal.StreamDirOptions{Name: "/", Count: 1})
			require.NoError(t, err)
			require.Len(t, first, 1)
			assert.Equal(t, "b", first[0].Name)
			assert.False(t, first[0].IsDir())
			require.NotEmpty(t, token)

			second, _, err := az.StreamDir(internal.StreamDirOptions{Name: "/", Count: 1, Token: token})
			if status == http.StatusForbidden {
				require.ErrorIs(t, err, syscall.EACCES)
			} else {
				var respErr *azcore.ResponseError
				require.ErrorAs(t, err, &respErr)
				assert.Equal(t, status, respErr.StatusCode)
			}
			assert.Empty(t, second)
		})
	}
}

func TestListPropagatesBoundaryTagErrors(t *testing.T) {
	listing := newFakeListing(nil, "b", "b/file")
	listing.taggedBlob = "b"
	az, bb := newFakeListingStorage(t, listing)
	require.NoError(t, bb.SetFilter("tag=domain:optical"))

	first, token, err := az.StreamDir(internal.StreamDirOptions{Name: "/", Count: 1})
	require.NoError(t, err)
	require.Len(t, first, 1)
	assert.Equal(t, "b", first[0].Name)
	assert.False(t, first[0].IsDir())
	require.NotEmpty(t, token)

	second, _, err := az.StreamDir(internal.StreamDirOptions{Name: "/", Count: 1, Token: token})
	var respErr *azcore.ResponseError
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, http.StatusServiceUnavailable, respErr.StatusCode)
	assert.Empty(t, second)
}

func TestListHNSPrefixesWithPropertiesNeedNoHead(t *testing.T) {
	prefix := func(name string) string {
		return "<BlobPrefix><Name>" + name + "/</Name><Properties><ResourceType>directory</ResourceType></Properties></BlobPrefix>"
	}
	var heads int
	az, bb := newFakeListingStorage(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads++
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		query := r.URL.Query()
		entries, next := "", ""
		switch {
		case query.Get("prefix") == "e":
			entries = prefix("e")
		case query.Get("marker") == "":
			entries = "<Blob><Name>a</Name><Properties><Content-Length>1</Content-Length></Properties></Blob>"
			next = "second"
		default:
			// Azure orders siblings by name before appending the delimiter: d, d-1, e.
			entries = prefix("d") + "<Blob><Name>d-1</Name><Properties><Content-Length>1</Content-Length></Properties></Blob>" + prefix("e")
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, "<EnumerationResults><Blobs>"+entries+"</Blobs><NextMarker>"+next+"</NextMarker></EnumerationResults>")
	}))
	bb.Config.virtualDirectory = true
	bb.Config.isHNS = true

	assert.ElementsMatch(t, []string{"a", "d", "d-1", "e"}, streamDirNames(t, az, "/", 3))
	attr, err := bb.GetAttr("e")
	require.NoError(t, err)
	assert.True(t, attr.IsDir())
	assert.Zero(t, heads)
}

// Accounts without a hierarchical namespace list these names in this order, which the Storage service returned, while Go
// sorts strings by their UTF-8 bytes
func TestCompareUTF16SortsLikeFlatNamespaceListings(t *testing.T) {
	names := []string{"xＡ.txt", "x😁.txt", "x＃.txt", "x😀.txt"}
	slices.SortFunc(names, compareUTF16)
	assert.Equal(t, []string{"x😀.txt", "x😁.txt", "x＃.txt", "xＡ.txt"}, names)

	slices.Sort(names)
	assert.Equal(t, []string{"x＃.txt", "xＡ.txt", "x😀.txt", "x😁.txt"}, names)
}

// The prefix x😀/ sorts before the blob x＃ in UTF-16, but after it in the byte order of Go strings. The marker blob of
// x😀 is on the previous page, so the directory is looked up and listed once.
func TestListFindsFirstEntryOfPageInUTF16Order(t *testing.T) {
	listing := newFakeListing([]string{"x😀"}, "a", "x😀/file", "x＃")
	az, _ := newFakeListingStorage(t, listing)

	// Pages of two entries: [a x😀] [x😀/ x＃]
	assert.ElementsMatch(t, []string{"a", "x😀", "x＃"}, streamDirNames(t, az, "/", 2))
	assert.Equal(t, []string{"/account/container/x😀"}, listing.heads)
}

// Listings do not filter directories, and neither does GetAttr.
func TestGetAttrDoesNotFilterDirectories(t *testing.T) {
	filter := &blobfilter.BlobFilter{}
	require.NoError(t, filter.Configure("name=^abcd.*"))

	t.Run("block blob", func(t *testing.T) {
		_, bb := newFakeListingStorage(t, newFakeListing([]string{"dir"}, "file.txt"))
		bb.Config.filter = filter

		attr, err := bb.GetAttr("dir")
		require.NoError(t, err)
		assert.True(t, attr.IsDir())

		_, err = bb.GetAttr("file.txt")
		require.ErrorIs(t, err, syscall.ENOENT)
	})

	t.Run("datalake", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-ms-permissions", "rwxr-x---")
			w.Header().Set("x-ms-resource-type", "directory")
			w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		client, err := filesystem.NewClientWithNoCredential(strings.Replace(server.URL, "127.0.0.1", "localhost", 1)+"/container", nil)
		require.NoError(t, err)
		dl := &Datalake{Filesystem: client}
		dl.Config.filter = filter

		attr, err := dl.GetAttr("dir")
		require.NoError(t, err)
		assert.True(t, attr.IsDir())
	})
}

// fakeListConn serves the pages of a listing in order.
type fakeListConn struct {
	AzConnection
	pages   [][]string // names of the entries of each page
	markers []string   // marker that each List call is expected to get
}

func (f *fakeListConn) List(prefix string, marker *string, count int32) ([]*internal.ObjAttr, *string, error) {
	f.markers = append(f.markers, *marker)
	page := len(f.markers) - 1
	entries := make([]*internal.ObjAttr, 0, len(f.pages[page]))
	for _, name := range f.pages[page] {
		entries = append(entries, &internal.ObjAttr{Name: name, Path: name})
	}
	next := ""
	if page < len(f.pages)-1 {
		next = strconv.Itoa(page + 1)
	}
	return entries, &next, nil
}

// An empty page with a marker is not the end of a listing, StreamDir lists the next pages until it has entries.
func TestStreamDirSkipsEmptyPages(t *testing.T) {
	conn := &fakeListConn{pages: [][]string{{}, {}, {"a", "b"}, {"c"}}}
	az := &AzStorage{storage: conn}

	entries, next, err := az.StreamDir(internal.StreamDirOptions{Name: "/", Count: 2})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "3", next)
	assert.Equal(t, []string{"", "1", "2"}, conn.markers)
}

func TestConcurrentListingsAfterStartupDelay(t *testing.T) {
	az, _ := newFakeListingStorage(t, newFakeListing(nil, "file"))
	az.stConfig.cancelListForSeconds = 3600
	previousCollector := azStatsCollector
	require.NoError(t, az.Start(t.Context()))
	t.Cleanup(func() {
		assert.NoError(t, az.Stop())
		azStatsCollector = previousCollector
	})

	entries, err := az.ReadDir(internal.ReadDirOptions{Name: "/"})
	require.NoError(t, err)
	require.Empty(t, entries)
	entries, token, err := az.StreamDir(internal.StreamDirOptions{Name: "/"})
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Empty(t, token)

	az.startTime = az.startTime.Add(-2 * time.Hour)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			entries, err := az.ReadDir(internal.ReadDirOptions{Name: "/"})
			if assert.NoError(t, err) && assert.Len(t, entries, 1) {
				assert.Equal(t, "file", entries[0].Name)
			}
		})
		wg.Go(func() {
			<-start
			entries, token, err := az.StreamDir(internal.StreamDirOptions{Name: "/"})
			if assert.NoError(t, err) && assert.Len(t, entries, 1) {
				assert.Equal(t, "file", entries[0].Name)
			}
			assert.Empty(t, token)
		})
	}
	close(start)
	wg.Wait()
}
