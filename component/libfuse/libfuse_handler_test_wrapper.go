//go:build unittest && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

// The unit tests that call into C live in this file, because cgo cannot be used in _test.go files. The unittest build
// tag keeps them, and their test dependencies, out of the blobfuse2 binary.

// #cgo CFLAGS: -DFUSE_USE_VERSION=39 -D_FILE_OFFSET_BITS=64
// #cgo LDFLAGS: -lfuse3 -ldl
// #include "libfuse_wrapper.h"
//
// // mark_native_write : set the dirty mark the way a native write does, without writing to a file
// static void mark_native_write(file_handle_t* handle_obj)
// {
//     __atomic_store_n(&handle_obj->dirty, 1, __ATOMIC_RELEASE);
// }
//
// // test_dir_buf : the entries that test_filler takes from readdir, which fit up to max of them
// typedef struct {
//     char  names[8][16];
//     off_t offsets[8];
//     int   count;
//     int   max;
// } test_dir_buf;
//
// // test_filler : a libfuse filler that collects the entries of readdir into a test_dir_buf
// static int test_filler(void *buf, const char *name, const struct stat *stbuf, off_t off,
//                        enum fuse_fill_dir_flags flags)
// {
//     test_dir_buf *dir = (test_dir_buf *)buf;
//     if (dir->count == dir->max)
//         return 1;
//     snprintf(dir->names[dir->count], sizeof(dir->names[0]), "%s", name);
//     dir->offsets[dir->count++] = off;
//     return 0;
// }
//
// static fuse_fill_dir_t get_test_filler()
// {
//     return test_filler;
// }
import "C"
import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type libfuseTestSuite struct {
	suite.Suite
	assert   *assert.Assertions
	libfuse  *Libfuse
	mockCtrl *gomock.Controller
	mock     *internal.MockComponent
}

var emptyConfig = ""
var defaultSize = int64(0)
var defaultMode = 0777

func newTestLibfuse(next internal.Component, configuration string) *Libfuse {
	_ = config.ReadConfigFromReader(strings.NewReader(configuration))
	libfuse := NewLibfuseComponent()
	libfuse.SetNextComponent(next)
	_ = libfuse.Configure(true)

	return libfuse.(*Libfuse)
}

func (suite *libfuseTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
	suite.setupTestHelper(emptyConfig)
}

func (suite *libfuseTestSuite) setupTestHelper(config string) {
	suite.assert = assert.New(suite.T())

	suite.mockCtrl = gomock.NewController(suite.T())
	suite.mock = internal.NewMockComponent(suite.mockCtrl)
	suite.libfuse = newTestLibfuse(suite.mock, config)
	fuseFS = suite.libfuse
	// suite.libfuse.Start(context.Background())
}

func (suite *libfuseTestSuite) cleanupTest() {
	// suite.libfuse.Stop()
	suite.mockCtrl.Finish()
}

func (suite *libfuseTestSuite) TestKernelListCacheKernelSupport() {
	conn := C.fuse_conn_info_t{}
	conn.proto_major = 7
	conn.proto_minor = 27
	support := C.kernel_supports_dir_cache(&conn)
	switch support {
	case -1:
		suite.T().Skip("cache_readdir requires libfuse 3.5 or newer build headers")
	case -2:
		suite.T().Skip("kernel list caching requires a libfuse 3.16.1 or newer runtime")
	}

	suite.assert.Equal(C.int(0), support)
	conn.proto_minor = 28
	support = C.kernel_supports_dir_cache(&conn)
	suite.assert.Equal(C.int(1), support)
	conn.proto_major = 8
	support = C.kernel_supports_dir_cache(&conn)
	suite.assert.Equal(C.int(1), support)
}

// TestLibfuseVersionAtLeast checks the version comparison that decides whether libfuse gets "-o max_threads", which
// libfuse before 3.12 rejects as an unknown option
func (suite *libfuseTestSuite) TestLibfuseVersionAtLeast() {
	defer suite.cleanupTest()
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"3.12.0", true},
		{"3.14.0", true},
		{"3.18.2", true},
		{"4.0.0", true},
		{"3.17.1-rc0", true},
		{"3.12", true},
		{"3.11.9", false},
		{"3.10.5", false},
		{"3.9.0", false},
		{"2.9.9", false},
		{"", false},
		{"unknown", false},
	} {
		suite.assert.Equal(tc.want, libfuseVersionAtLeast(tc.version, 3, 12, 0), tc.version)
	}
}

func (suite *libfuseTestSuite) TestConfigureWritebackCache() {
	defer suite.cleanupTest()
	for _, tc := range []struct {
		name             string
		readOnly         bool
		directIO         bool
		disableWriteback bool
		capable          C.uint
		initialWant      C.uint
		want             C.uint
	}{
		{name: "read-write enables writeback", capable: C.FUSE_CAP_WRITEBACK_CACHE, want: C.FUSE_CAP_WRITEBACK_CACHE},
		{name: "read-only clears writeback", readOnly: true, capable: C.FUSE_CAP_WRITEBACK_CACHE, initialWant: C.FUSE_CAP_WRITEBACK_CACHE},
		{name: "direct IO skips writeback", directIO: true, capable: C.FUSE_CAP_WRITEBACK_CACHE},
		{name: "explicit opt-out skips writeback", disableWriteback: true, capable: C.FUSE_CAP_WRITEBACK_CACHE},
		{name: "kernel lacks writeback support"},
	} {
		suite.Run(tc.name, func() {
			suite.libfuse.readOnly = tc.readOnly
			suite.libfuse.directIO = tc.directIO
			suite.libfuse.disableWritebackCache = tc.disableWriteback
			conn := C.fuse_conn_info_t{capable: tc.capable, want: tc.initialWant}
			suite.libfuse.configureWritebackCache(&conn)
			suite.Equal(tc.want, conn.want)
		})
	}
}

func testMkDir(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	options := internal.CreateDirOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateDir(options).Return(nil)

	err := libfuse_mkdir(path, 0775)
	suite.assert.Equal(C.int(0), err)
}

func testMkDirError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	options := internal.CreateDirOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateDir(options).Return(errors.New("failed to create directory"))

	err := libfuse_mkdir(path, 0775)
	suite.assert.Equal(C.int(-C.EIO), err)
}

// readdirEntries calls libfuse_readdir from offset with room for maxEntries entries in the reply. It returns the
// result of readdir, and the names of the entries with the offsets that came with them.
func readdirEntries(fi *C.fuse_file_info_t, offset int64, maxEntries int) (C.int, []string, []int64) {
	dir := (*C.test_dir_buf)(C.calloc(1, C.sizeof_test_dir_buf))
	defer C.free(unsafe.Pointer(dir))
	dir.max = C.int(maxEntries)

	ret := libfuse_readdir(nil, unsafe.Pointer(dir), C.get_test_filler(), C.off_t(offset), fi, 0)

	var names []string
	var offsets []int64
	for i := range int(dir.count) {
		names = append(names, C.GoString(&dir.names[i][0]))
		offsets = append(offsets, int64(dir.offsets[i]))
	}
	return ret, names, offsets
}

func dirEntries(names ...string) []*internal.ObjAttr {
	entries := make([]*internal.ObjAttr, 0, len(names))
	for _, name := range names {
		entries = append(entries, &internal.ObjAttr{Name: name, Path: "dir/" + name})
	}
	return entries
}

// testReaddir : readdir serves a directory that is listed in blocks, gives every entry the offset to continue at, and
// lists the directory from its start again on a rewinddir() before the listing is complete
func testReaddir(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/dir")
	defer C.free(unsafe.Pointer(path))
	fi := &C.fuse_file_info_t{}
	suite.Require().Equal(C.int(0), libfuse_opendir(path, fi))

	first := internal.StreamDirOptions{Name: "dir/", Offset: 0, Token: "", Count: common.MaxDirListCount}
	second := internal.StreamDirOptions{Name: "dir/", Offset: 3, Token: "second", Count: common.MaxDirListCount}

	// The reply has room for two entries, so serving the first block takes two readdirs
	suite.mock.EXPECT().StreamDir(first).Return(dirEntries("a", "b", "c"), "second", nil)
	ret, names, offsets := readdirEntries(fi, 0, 2)
	suite.assert.Equal(C.int(0), ret)
	suite.assert.Equal([]string{"a", "b"}, names)
	suite.assert.Equal([]int64{1, 2}, offsets)

	// rewinddir()
	suite.mock.EXPECT().StreamDir(first).Return(dirEntries("a", "b", "c"), "second", nil)
	_, names, _ = readdirEntries(fi, 0, 2)
	suite.assert.Equal([]string{"a", "b"}, names)

	_, names, offsets = readdirEntries(fi, 2, 8)
	suite.assert.Equal([]string{"c"}, names)
	suite.assert.Equal([]int64{3}, offsets)

	suite.mock.EXPECT().StreamDir(second).Return(dirEntries("d"), "", nil)
	_, names, offsets = readdirEntries(fi, 3, 8)
	suite.assert.Equal([]string{"d"}, names)
	suite.assert.Equal([]int64{4}, offsets)

	// The listing is complete
	ret, names, _ = readdirEntries(fi, 4, 8)
	suite.assert.Equal(C.int(0), ret)
	suite.assert.Empty(names)

	suite.assert.Equal(C.int(0), libfuse_releasedir(path, fi))
	ret, _, _ = readdirEntries(fi, 0, 8)
	suite.assert.Equal(C.int(-C.EBADF), ret)
	suite.assert.Equal(C.int(-C.EBADF), libfuse_releasedir(path, fi))
}

// testReaddirError : readdir reports why the directory cannot be listed
func testReaddirError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/dir")
	defer C.free(unsafe.Pointer(path))
	fi := &C.fuse_file_info_t{}
	suite.Require().Equal(C.int(0), libfuse_opendir(path, fi))

	for _, tc := range []struct {
		err  error
		want C.int
	}{
		{syscall.ENOENT, -C.ENOENT},
		{fmt.Errorf("listing failed: %w", syscall.EACCES), -C.EACCES},
		{errors.New("listing failed"), -C.EIO},
	} {
		suite.mock.EXPECT().StreamDir(gomock.Any()).Return(nil, "", tc.err)
		ret, names, _ := readdirEntries(fi, 0, 8)
		suite.assert.Equal(tc.want, ret)
		suite.assert.Empty(names)
	}

	suite.assert.Equal(C.int(0), libfuse_releasedir(path, fi))
}

func testRmDir(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	isDirEmptyOptions := internal.IsDirEmptyOptions{Name: name}
	suite.mock.EXPECT().IsDirEmpty(isDirEmptyOptions).Return(true)
	deleteDirOptions := internal.DeleteDirOptions{Name: name}
	suite.mock.EXPECT().DeleteDir(deleteDirOptions).Return(nil)

	err := libfuse_rmdir(path)
	suite.assert.Equal(C.int(0), err)
}

func testRmDirNotEmpty(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	isDirEmptyOptions := internal.IsDirEmptyOptions{Name: name}
	suite.mock.EXPECT().IsDirEmpty(isDirEmptyOptions).Return(false)

	err := libfuse_rmdir(path)
	suite.assert.Equal(C.int(-C.ENOTEMPTY), err)
}

func testRmDirError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	isDirEmptyOptions := internal.IsDirEmptyOptions{Name: name}
	suite.mock.EXPECT().IsDirEmpty(isDirEmptyOptions).Return(true)
	deleteDirOptions := internal.DeleteDirOptions{Name: name}
	suite.mock.EXPECT().DeleteDir(deleteDirOptions).Return(errors.New("failed to delete directory"))

	err := libfuse_rmdir(path)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testRmDirInvalidPath(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/../escape")
	defer C.free(unsafe.Pointer(path))

	// The mock fails the test if IsDirEmpty or DeleteDir is called.
	err := libfuse_rmdir(path)
	suite.assert.Equal(C.int(-C.EINVAL), err)
}

func testCreate(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	info := &C.fuse_file_info_t{}
	options := internal.CreateFileOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_create(path, 0775, info)
	suite.assert.Equal(C.int(0), err)
	option := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(option).Return(&internal.ObjAttr{}, nil)
	stbuf := &C.stat_t{}
	err = libfuse_getattr(path, stbuf, &C.fuse_file_info_t{})
	suite.assert.Equal(C.int(0), err)
	suite.assert.Equal(stbuf.st_mtim.tv_nsec, C.long(0))
	suite.assert.NotEqual(stbuf.st_mtim.tv_sec, C.long(0))
}

// testCreateNativeIO : created files are served natively like opened files, unless file_cache offloads their IO
func testCreateNativeIO(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.CreateFileOptions{Name: name, Mode: fs.FileMode(0775)}

	cached := handlemap.NewHandle(name)
	cached.UnixFD = 42
	cached.Flags.Set(handlemap.HandleFlagCached)
	offloaded := handlemap.NewHandle(name) // file_cache with offload-io: true
	offloaded.UnixFD = 43

	for _, tc := range []struct {
		handle *handlemap.Handle
		fd     uint64
	}{{cached, 42}, {offloaded, 0}} {
		suite.mock.EXPECT().CreateFile(options).Return(tc.handle, nil)
		info := &C.fuse_file_info_t{}
		suite.assert.Equal(C.int(0), libfuse_create(path, 0775, info))

		fobj := C.get_native_file_object(info)
		suite.assert.Equal(tc.fd, uint64(fobj.fd))
		suite.assert.Equal(uint64(tc.handle.ID), uint64(fobj.obj))
		C.release_native_file_object(info)
		handlemap.Delete(tc.handle.ID)
	}
}

// testPipelineReadWrite : reads and writes of a file that is not served natively go through the pipeline, with the
// handle whose ID the native object of the file holds
func testPipelineReadWrite(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	data := C.CString("data")
	defer C.free(unsafe.Pointer(data))
	buf := (*C.char)(C.calloc(1, 8))
	defer C.free(unsafe.Pointer(buf))

	handle, _, fi := newNativeFileObject(suite, "path")
	defer C.release_native_file_object(fi)

	suite.mock.EXPECT().ReadInBuffer(gomock.Any()).DoAndReturn(
		func(options *internal.ReadInBufferOptions) (int, error) {
			suite.assert.Same(handle, options.Handle)
			suite.assert.EqualValues(16, options.Offset)
			suite.assert.Len(options.Data, 8)
			return copy(options.Data, "data"), io.EOF
		})
	ret := C.native_read_file(path, buf, 8, 16, fi)
	suite.assert.Equal(C.int(4), ret)
	suite.assert.Equal("data", C.GoString(buf))

	suite.mock.EXPECT().ReadInBuffer(gomock.Any()).Return(0, errors.New("failed to read"))
	ret = C.native_read_file(path, buf, 8, 0, fi)
	suite.assert.Equal(C.int(-C.EIO), ret)

	suite.mock.EXPECT().WriteFile(gomock.Any()).DoAndReturn(
		func(options *internal.WriteFileOptions) (int, error) {
			suite.assert.Same(handle, options.Handle)
			suite.assert.EqualValues(32, options.Offset)
			suite.assert.Equal([]byte("data"), options.Data)
			return len(options.Data), nil
		})
	ret = C.native_write_file(path, data, 4, 32, fi)
	suite.assert.Equal(C.int(4), ret)

	suite.mock.EXPECT().WriteFile(gomock.Any()).Return(0, errors.New("failed to write"))
	ret = C.native_write_file(path, data, 4, 0, fi)
	suite.assert.Equal(C.int(-C.EIO), ret)

	// A native object whose handle is not in handlemap
	unknown := &C.fuse_file_info_t{}
	unknown.fh = C.uint64_t(uintptr(unsafe.Pointer(C.allocate_native_file_object(0, C.uint64_t(math.MaxUint64)))))
	defer C.release_native_file_object(unknown)
	ret = C.native_read_file(path, buf, 8, 0, unknown)
	suite.assert.Equal(C.int(-C.EBADF), ret)
	ret = C.native_write_file(path, data, 4, 0, unknown)
	suite.assert.Equal(C.int(-C.EBADF), ret)
}

// testNativeWriteDirty : a native write marks the handle dirty only if it changed the file
func testNativeWriteDirty(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	data := C.CString("data")
	defer C.free(unsafe.Pointer(data))

	f, err := os.CreateTemp("", "native_write")
	suite.assert.NoError(err)
	defer os.Remove(f.Name())
	defer f.Close()
	readOnly, err := os.Open(f.Name())
	suite.assert.NoError(err)
	defer readOnly.Close()

	for _, tc := range []struct {
		file  *os.File
		ret   C.int
		dirty C.uint8_t
	}{{readOnly, -C.EBADF, 0}, {f, 4, 1}} {
		fobj := C.allocate_native_file_object(C.uint64_t(tc.file.Fd()), 0)
		info := &C.fuse_file_info_t{}
		info.fh = C.uint64_t(uintptr(unsafe.Pointer(fobj)))

		ret := C.native_write_file(path, data, 4, 0, info)
		suite.assert.Equal(tc.ret, ret)
		suite.assert.Equal(tc.dirty, fobj.dirty)
		C.release_native_file_object(info)
	}
}

// newNativeFileObject : a new handle in handlemap, and the file info with the native file object that libfuse_open
// gives libfuse
func newNativeFileObject(suite *libfuseTestSuite, name string) (*handlemap.Handle, *C.file_handle_t, *C.fuse_file_info_t) {
	handle := handlemap.NewHandle(name)
	handlemap.Add(handle)
	suite.T().Cleanup(func() { handlemap.Delete(handle.ID) })

	fi := &C.fuse_file_info_t{}
	suite.Require().True(newFileHandle(handle, fi))
	return handle, C.get_native_file_object(fi), fi
}

// testFlushNativeDirty : flush uploads a file changed by native writes, retries a failed upload, and does not upload
// the file again once it is uploaded
func testFlushNativeDirty(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	handle, fobj, fi := newNativeFileObject(suite, "path")
	defer C.release_native_file_object(fi)

	options := internal.FlushFileOptions{Handle: handle}
	upload := func(opts internal.FlushFileOptions) error {
		opts.Handle.Flags.Clear(handlemap.HandleFlagDirty)
		return nil
	}

	suite.assert.Equal(C.int(0), libfuse_flush(path, fi))

	fobj.dirty = 1
	suite.mock.EXPECT().FlushFile(options).Return(syscall.EIO)
	suite.assert.Equal(C.int(-C.EIO), libfuse_flush(path, fi))

	suite.mock.EXPECT().FlushFile(options).DoAndReturn(upload)
	suite.assert.Equal(C.int(0), libfuse_flush(path, fi))

	suite.assert.Equal(C.int(0), libfuse_flush(path, fi))
}

// testFlushNativeWriteDuringUpload : flush takes the dirty mark of native writes before uploading, so a native write
// that lands while the upload is in progress stays pending for the next flush or release
func testFlushNativeWriteDuringUpload(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	handle, fobj, fi := newNativeFileObject(suite, "path")

	fobj.dirty = 1
	suite.mock.EXPECT().FlushFile(internal.FlushFileOptions{Handle: handle}).DoAndReturn(
		func(internal.FlushFileOptions) error {
			suite.assert.True(handle.Dirty())
			suite.assert.EqualValues(0, fobj.dirty)

			// The upload succeeds while the application keeps writing through the native path
			handle.Flags.Clear(handlemap.HandleFlagDirty)
			fobj.dirty = 1
			return nil
		})
	suite.assert.Equal(C.int(0), libfuse_flush(path, fi))
	suite.assert.EqualValues(1, fobj.dirty)

	suite.mock.EXPECT().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}).DoAndReturn(
		func(internal.ReleaseFileOptions) error {
			suite.assert.True(handle.Dirty())
			return nil
		})
	suite.assert.Equal(C.int(0), libfuse_release(path, fi))
}

// testFsyncNativeWrite : fsync takes the dirty mark of native writes, so that sync-to-flush uploads them, also for a
// created file whose handle is clean after an earlier flush. Closing the file afterwards does not upload it again.
func testFsyncNativeWrite(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	data := C.CString("data")
	defer C.free(unsafe.Pointer(data))

	f, err := os.CreateTemp("", "native_fsync")
	suite.Require().NoError(err)
	defer os.Remove(f.Name())
	defer f.Close()

	// file_cache holds the created file locally, so it is written natively
	handle := handlemap.NewHandle(name)
	handle.UnixFD = uint64(f.Fd())
	handle.Flags.Set(handlemap.HandleFlagCached)
	suite.mock.EXPECT().CreateFile(internal.CreateFileOptions{Name: name, Mode: fs.FileMode(0775)}).Return(handle, nil)
	fi := &C.fuse_file_info_t{}
	suite.Require().Equal(C.int(0), libfuse_create(path, 0775, fi))
	written := C.native_write_file(path, data, 4, 0, fi)
	suite.Require().Equal(C.int(4), written)

	suite.mock.EXPECT().SyncFile(internal.SyncFileOptions{Handle: handle}).DoAndReturn(
		func(options internal.SyncFileOptions) error {
			suite.assert.True(options.Handle.Dirty(), "fsync must see the native write")
			options.Handle.Flags.Clear(handlemap.HandleFlagDirty) // uploaded, as with sync-to-flush
			return nil
		})
	suite.assert.Equal(C.int(0), libfuse_fsync(path, C.int(0), fi))

	// Nothing changed since the sync, so closing the file uploads nothing
	suite.assert.Equal(C.int(0), libfuse_flush(path, fi))
	suite.mock.EXPECT().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}).DoAndReturn(
		func(options internal.ReleaseFileOptions) error {
			suite.assert.False(options.Handle.Dirty())
			return nil
		})
	suite.assert.Equal(C.int(0), libfuse_release(path, fi))
}

// testReleaseError : release frees the handle even if the next component fails
func testReleaseError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	collector := enableLibfuseStats(suite)
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))

	handle := handlemap.NewHandle(name)
	suite.mock.EXPECT().OpenFile(gomock.Any()).Return(handle, nil)
	fi := &C.fuse_file_info_t{}
	fi.flags = C.O_RDWR
	suite.Require().Equal(C.int(0), libfuse_open(path, fi))
	suite.mock.EXPECT().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}).Return(errors.New("upload failed"))

	libfuse_release(path, fi)

	_, found := handlemap.Load(handle.ID)
	suite.assert.False(found, "handle must be removed despite ReleaseFile errors")
	stats := collector.StopAndGetStats()
	suite.assert.Equal(int64(0), stats[openHandles])
}

// testNativeDirtyHandOver : when two flushes of a handle take a pending native dirty mark at the same moment, neither
// may see the handle clean, or it would return before the upload. The mark is in transit only for an instant, so the
// two flushes are started together many times.
func testNativeDirtyHandOver(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	handle, fobj, fi := newNativeFileObject(suite, "path")
	defer C.release_native_file_object(fi)

	for round := 0; round < 200000; round++ {
		handle.Flags.Clear(handlemap.HandleFlagDirty)
		fobj.dirty = 1 // a native write is pending
		start, sawDirty := make(chan struct{}), make(chan bool, 2)
		for flush := 0; flush < 2; flush++ {
			go func() {
				<-start
				markNativeWritesDirty(fobj, handle)
				sawDirty <- handle.Dirty()
			}()
		}
		close(start)
		if first, second := <-sawDirty, <-sawDirty; !first || !second {
			suite.FailNowf("a flush saw the handle clean while a native write was pending", "round %d", round)
		}
	}
}

// testNativeWriteDuringHandOver : two flushes of a handle carry its native dirty mark over at the same moment, while
// the upload that one of them starts hands the handle's dirty state over to Flushing, as FlushFile does, and the
// application writes again. That write must stay marked, in the native handle or the handle, or no later flush or
// close would upload it. The interleavings that lose it last only an instant, so the round is repeated many times.
func testNativeWriteDuringHandOver(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	handle, fobj, fi := newNativeFileObject(suite, "path")
	defer C.release_native_file_object(fi)

	for round := 0; round < 200000; round++ {
		handle.Flags.Clear(handlemap.HandleFlagDirty)
		handle.Flags.Clear(handlemap.HandleFlagFlushing)
		fobj.dirty = 1 // a native write is pending
		start, done := make(chan struct{}), make(chan struct{}, 3)
		for flush := 0; flush < 2; flush++ {
			go func() {
				<-start
				markNativeWritesDirty(fobj, handle)
				done <- struct{}{}
			}()
		}
		go func() {
			<-start
			for !handle.Flags.IsSet(handlemap.HandleFlagDirty) {
				runtime.Gosched() // until a flush has carried the pending write over
			}
			handle.Flags.Set(handlemap.HandleFlagFlushing) // that flush uploads the file...
			handle.Flags.Clear(handlemap.HandleFlagDirty)
			C.mark_native_write(fobj) // ...while the application writes again
			done <- struct{}{}
		}()
		close(start)
		for i := 0; i < 3; i++ {
			<-done
		}
		if fobj.dirty == 0 && !handle.Flags.IsSet(handlemap.HandleFlagDirty) {
			suite.FailNowf("the write made during the upload is no longer marked", "round %d", round)
		}
	}
}

func testCreateError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	info := &C.fuse_file_info_t{}
	options := internal.CreateFileOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, errors.New("failed to create file"))

	err := libfuse_create(path, 0775, info)
	suite.assert.Equal(C.int(-C.EIO), err)
}

// enableLibfuseStats turns on stats collection for the test and returns the libfuse collector.
func enableLibfuseStats(suite *libfuseTestSuite) *stats_manager.StatsCollector {
	stats_manager.EnableForTest(suite.T())
	prev := libfuseStatsCollector
	libfuseStatsCollector = stats_manager.NewStatsCollector(suite.libfuse.Name())
	suite.T().Cleanup(func() { libfuseStatsCollector = prev })
	return libfuseStatsCollector
}

func testCreateUpdatesStats(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	collector := enableLibfuseStats(suite)
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	info := &C.fuse_file_info_t{}
	options := internal.CreateFileOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_create(path, 0775, info)
	suite.assert.Equal(C.int(0), err)

	stats := collector.StopAndGetStats()
	suite.assert.Equal(int64(1), stats[createFile])
	suite.assert.Equal(int64(1), stats[openHandles])
}

func testCreateErrorDoesNotUpdateStats(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	collector := enableLibfuseStats(suite)
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	info := &C.fuse_file_info_t{}
	options := internal.CreateFileOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().CreateFile(options).Return(&handlemap.Handle{}, errors.New("failed to create file"))

	err := libfuse_create(path, 0775, info)
	suite.assert.Equal(C.int(-C.EIO), err)

	stats := collector.StopAndGetStats()
	suite.assert.NotContains(stats, createFile)
	suite.assert.NotContains(stats, openHandles)
}

func testCreateInvalidArgument(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	suite.mock.EXPECT().CreateFile(internal.CreateFileOptions{Name: "path", Mode: 0600}).Return(nil, errors.Join(syscall.EINVAL, errors.New("DFS rejected permissions")))

	err := libfuse_create(path, 0600, &C.fuse_file_info_t{})
	suite.assert.Equal(C.int(-C.EINVAL), err)
}

// testCreateExistingFile : a file that exists in storage although the kernel found none, for example because another
// client created it after the lookup, is opened as open(2) does, unless the caller asked for O_EXCL
func testCreateExistingFile(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.CreateFileOptions{Name: name, Mode: fs.FileMode(0775)}

	for _, flags := range []C.int{C.O_RDWR, C.O_RDWR | C.O_TRUNC} {
		handle := handlemap.NewHandle(name)
		call := suite.mock.EXPECT().CreateFile(options).Return(nil, syscall.EEXIST)
		call = suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(&internal.ObjAttr{Size: 10}, nil).After(call)
		call = suite.mock.EXPECT().OpenFile(internal.OpenFileOptions{Name: name, Flags: int(flags), Mode: fs.FileMode(fuseFS.filePermission)}).Return(handle, nil).After(call)
		if flags&C.O_TRUNC != 0 {
			suite.mock.EXPECT().TruncateFile(internal.TruncateFileOptions{Name: name, OldSize: -1, NewSize: 0}).Return(nil).After(call)
		}
		info := &C.fuse_file_info_t{}
		info.flags = flags | C.O_CREAT | C.O_NOCTTY
		suite.assert.Equal(C.int(0), libfuse_create(path, 0775, info))
		C.release_native_file_object(info)
		handlemap.Delete(handle.ID)
	}

	suite.mock.EXPECT().CreateFile(options).Return(nil, syscall.EEXIST)
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR | C.O_CREAT | C.O_EXCL
	suite.assert.Equal(C.int(-C.EEXIST), libfuse_create(path, 0775, info))
}

func testCreateExistingFileErrors(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	for _, tc := range []struct {
		name        string
		attr        *internal.ObjAttr
		attrErr     error
		openErr     error
		truncateErr error
		want        C.int
	}{
		{"symlink", &internal.ObjAttr{Flags: internal.NewSymlinkBitMap()}, nil, nil, nil, -C.EEXIST},
		{"directory", &internal.ObjAttr{Flags: internal.NewDirBitMap()}, nil, nil, nil, -C.EEXIST},
		{"disappeared", nil, syscall.ENOENT, nil, nil, -C.ENOENT},
		{"lookup denied", nil, syscall.EACCES, nil, nil, -C.EACCES},
		{"open denied", &internal.ObjAttr{Mode: 0400, Size: 10}, nil, syscall.EACCES, nil, -C.EACCES},
		{"truncate denied", &internal.ObjAttr{Size: 10}, nil, nil, syscall.EACCES, -C.EACCES},
	} {
		suite.Run(tc.name, func() {
			call := suite.mock.EXPECT().CreateFile(internal.CreateFileOptions{Name: "path", Mode: 0775}).Return(nil, syscall.EEXIST)
			call = suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: "path"}).Return(tc.attr, tc.attrErr).After(call)
			options := internal.OpenFileOptions{Name: "path", Flags: C.O_RDWR | C.O_TRUNC, Mode: fs.FileMode(fuseFS.filePermission)}
			if tc.openErr != nil {
				suite.mock.EXPECT().OpenFile(options).Return(nil, tc.openErr).After(call)
			}
			var handle *handlemap.Handle
			if tc.truncateErr != nil {
				handle = handlemap.NewHandle("path")
				handle.Flags.Set(handlemap.HandleFlagDirty)
				call = suite.mock.EXPECT().OpenFile(options).Return(handle, nil).After(call)
				call = suite.mock.EXPECT().TruncateFile(internal.TruncateFileOptions{Name: "path", OldSize: -1, NewSize: 0}).Return(tc.truncateErr).After(call)
				suite.mock.EXPECT().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}).DoAndReturn(
					func(options internal.ReleaseFileOptions) error {
						suite.assert.False(options.Handle.Dirty(), "a failed fallback must not upload its truncation on release")
						suite.assert.True(options.Handle.Flags.IsSet(handlemap.HandleFlagDiscard), "the aborted cache copy must not be reused")
						return nil
					}).After(call)
			}
			info := &C.fuse_file_info_t{}
			info.flags = C.O_RDWR | C.O_CREAT | C.O_TRUNC
			suite.assert.Equal(tc.want, libfuse_create(path, 0775, info))
			suite.assert.Zero(info.fh)
			if handle != nil {
				_, found := handlemap.Load(handle.ID)
				suite.assert.False(found)
			}
		})
	}

	savedIgnoreOpenFlags := fuseFS.ignoreOpenFlags
	fuseFS.ignoreOpenFlags = false
	defer func() { fuseFS.ignoreOpenFlags = savedIgnoreOpenFlags }()
	for _, flags := range []C.int{C.O_WRONLY, C.O_RDWR | C.O_APPEND} {
		suite.mock.EXPECT().CreateFile(internal.CreateFileOptions{Name: "path", Mode: 0775}).Return(nil, syscall.EEXIST)
		info := &C.fuse_file_info_t{}
		info.flags = flags | C.O_CREAT | C.O_TRUNC
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_create(path, 0775, info))
		suite.assert.Zero(info.fh)
	}
}

func testGetAttrInvalidArgument(suite *libfuseTestSuite) {
	defer suite.cleanupTest()

	name := "service-rejected-name"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))

	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, syscall.EINVAL)
	result := libfuse_getattr(path, &C.stat_t{}, &C.fuse_file_info_t{})
	suite.assert.Equal(C.int(-C.EINVAL), result)
}

func rootOwnership(suite *libfuseTestSuite) (uint32, uint32) {
	path := C.CString("/")
	defer C.free(unsafe.Pointer(path))
	var stat C.stat_t
	suite.Require().Equal(C.int(0), libfuse_getattr(path, &stat, nil))
	return uint32(stat.st_uid), uint32(stat.st_gid)
}

func testOpen(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
}

func testOpenSyncDirectFlag(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR | C.O_SYNC | C.__O_DIRECT
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
	suite.assert.Equal(C.int(0), info.flags&C.O_SYNC)
	suite.assert.Equal(C.int(0), info.flags&C.__O_DIRECT)
}

// WriteBack caching and ignore-open-flags enabled by default
func testOpenAppendFlagDefault(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	suite.libfuse.ignoreOpenFlags = false

	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR | C.O_APPEND

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(-C.EINVAL), err)

	info.flags = C.O_WRONLY | C.O_APPEND

	err = libfuse_open(path, info)
	suite.assert.Equal(C.int(-C.EINVAL), err)
}

func testOpenAppendFlagDisableWritebackCache(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default libfuse generated
	config := "libfuse:\n  disable-writeback-cache: true\n"
	suite.setupTestHelper(config) // setup a new libfuse with a custom config (clean up will occur after the test as usual)
	suite.assert.True(suite.libfuse.disableWritebackCache)

	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR | C.O_APPEND&0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR | C.O_APPEND
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)

	flags = C.O_WRONLY | C.O_APPEND&0xffffffff
	info = &C.fuse_file_info_t{}
	info.flags = C.O_WRONLY | C.O_APPEND
	options = internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err = libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
}

func (suite *libfuseTestSuite) TestOpenReadOnlyWithAppendFlag() {
	defer suite.cleanupTest()
	suite.libfuse.readOnly = true
	suite.libfuse.ignoreOpenFlags = false

	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))
	info := &C.fuse_file_info_t{flags: C.O_RDONLY | C.O_APPEND}
	handle := handlemap.NewHandle("path")
	suite.mock.EXPECT().OpenFile(internal.OpenFileOptions{
		Name: "path", Flags: C.O_RDONLY, Mode: fs.FileMode(suite.libfuse.filePermission),
	}).Return(handle, nil)

	suite.Require().Zero(libfuse_open(path, info))
	suite.mock.EXPECT().ReleaseFile(internal.ReleaseFileOptions{Handle: handle}).Return(nil)
	suite.assert.Zero(libfuse_release(path, info))
}

func testOpenAppendFlagIgnoreAppendFlag(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	suite.cleanupTest() // clean up the default libfuse generated
	config := "libfuse:\n  ignore-open-flags: true\n"
	suite.setupTestHelper(config) // setup a new libfuse with a custom config (clean up will occur after the test as usual)
	suite.assert.True(suite.libfuse.ignoreOpenFlags)

	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR | C.O_APPEND
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
	suite.assert.Equal(C.int(0), info.flags&C.O_APPEND)

	flags = C.O_RDWR & 0xffffffff
	info = &C.fuse_file_info_t{}
	info.flags = C.O_WRONLY | C.O_APPEND
	options = internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err = libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
	suite.assert.Equal(C.int(0), info.flags&C.O_APPEND)

	flags = C.O_RDWR & 0xffffffff
	info = &C.fuse_file_info_t{}
	info.flags = C.O_WRONLY
	options = internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, nil)

	err = libfuse_open(path, info)
	suite.assert.Equal(C.int(0), err)
}

func testOpenNotExists(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, syscall.ENOENT)

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(-C.ENOENT), err)
}

func testOpenError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR
	options := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(options).Return(&handlemap.Handle{}, errors.New("failed to open a file"))

	err := libfuse_open(path, info)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testTruncate(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	size := int64(1024)
	options := internal.TruncateFileOptions{Name: name, OldSize: -1, NewSize: size}
	suite.mock.EXPECT().TruncateFile(options).Return(nil)

	err := libfuse_truncate(path, C.off_t(size), nil)
	suite.assert.Equal(C.int(0), err)
}

func testTruncateError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	size := int64(1024)
	options := internal.TruncateFileOptions{Name: name, OldSize: -1, NewSize: size}
	suite.mock.EXPECT().TruncateFile(options).Return(errors.New("failed to truncate file"))

	err := libfuse_truncate(path, C.off_t(size), nil)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testFTruncate(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	size := int64(1024)

	handle, _, fi := newNativeFileObject(suite, name)
	defer C.release_native_file_object(fi)

	options := internal.TruncateFileOptions{Handle: handle, Name: name, OldSize: -1, NewSize: size}
	suite.mock.EXPECT().TruncateFile(options).Return(nil)

	err := libfuse_truncate(path, C.off_t(size), fi)
	suite.assert.Equal(C.int(0), err)
}

func testFTruncateError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	size := int64(1024)

	handle, _, fi := newNativeFileObject(suite, name)
	defer C.release_native_file_object(fi)

	options := internal.TruncateFileOptions{Handle: handle, Name: name, OldSize: -1, NewSize: size}
	suite.mock.EXPECT().TruncateFile(options).Return(errors.New("failed to truncate file"))

	err := libfuse_truncate(path, C.off_t(size), fi)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testUnlink(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.DeleteFileOptions{Name: name}
	suite.mock.EXPECT().DeleteFile(options).Return(nil)

	err := libfuse_unlink(path)
	suite.assert.Equal(C.int(0), err)
}

func testUnlinkNotExists(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.DeleteFileOptions{Name: name}
	suite.mock.EXPECT().DeleteFile(options).Return(syscall.ENOENT)

	err := libfuse_unlink(path)
	suite.assert.Equal(C.int(-C.ENOENT), err)
}

func testUnlinkError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.DeleteFileOptions{Name: name}
	suite.mock.EXPECT().DeleteFile(options).Return(errors.New("failed to delete file"))

	err := libfuse_unlink(path)
	suite.assert.Equal(C.int(-C.EIO), err)
}

// Rename

func testRenameDirEnametoolong(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	src := "src"
	dst := "dst"
	srcPath := C.CString("/" + src)
	dstPath := C.CString("/" + dst)
	defer C.free(unsafe.Pointer(srcPath))
	defer C.free(unsafe.Pointer(dstPath))

	srcAttr := &internal.ObjAttr{Name: src}
	srcAttr.Flags.Set(internal.PropFlagIsDir)
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: src}).Return(srcAttr, nil)
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: dst}).Return(nil, syscall.ENOENT)
	options := internal.RenameDirOptions{Src: src, Dst: dst}
	suite.mock.EXPECT().RenameDir(options).Return(syscall.ENAMETOOLONG)

	err := libfuse_rename(srcPath, dstPath, 0)
	suite.assert.Equal(C.int(-C.ENAMETOOLONG), err)
}

func testRenameInvalidPath(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	valid := C.CString("/file")
	invalid := C.CString("/../escape")
	defer C.free(unsafe.Pointer(valid))
	defer C.free(unsafe.Pointer(invalid))

	// The mock fails the test if any component method is called.
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(invalid, valid, 0))
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(valid, invalid, 0))
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(invalid, invalid, 0))
}

func testRenameBackslashName(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	src := C.CString("/src")
	dst := C.CString(`/..\..\etc\crontab`)
	defer C.free(unsafe.Pointer(src))
	defer C.free(unsafe.Pointer(dst))

	// Azure Storage treats '\' as '/', so this name would resolve outside the mount root.
	// The mock fails the test if any component method is called.
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(src, dst, 0))
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(dst, src, 0))
}

// testRenameAttrError : rename reports an error reading the attributes of src, or of dst other than that it does not
// exist, rather than going on to rename without them. The mock fails the test if the rename is attempted.
func testRenameAttrError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	src := C.CString("/src")
	dst := C.CString("/dst")
	defer C.free(unsafe.Pointer(src))
	defer C.free(unsafe.Pointer(dst))
	srcOptions := internal.GetAttrOptions{Name: "src"}
	dstOptions := internal.GetAttrOptions{Name: "dst"}

	for _, tc := range []struct {
		err  error
		want C.int
	}{
		{syscall.ENOENT, -C.ENOENT},
		{syscall.EACCES, -C.EACCES},
		{errors.New("failed to get attributes"), -C.EIO},
	} {
		suite.mock.EXPECT().GetAttr(srcOptions).Return(nil, tc.err)
		suite.assert.Equal(tc.want, libfuse_rename(src, dst, 0))
	}

	for _, tc := range []struct {
		err  error
		want C.int
	}{
		{syscall.EACCES, -C.EACCES},
		{errors.New("failed to get attributes"), -C.EIO},
	} {
		suite.mock.EXPECT().GetAttr(srcOptions).Return(&internal.ObjAttr{Name: "src"}, nil)
		suite.mock.EXPECT().GetAttr(dstOptions).Return(nil, tc.err)
		suite.assert.Equal(tc.want, libfuse_rename(src, dst, 0))
	}
}

// testRenameChecks : rename only replaces dst where rename(2) allows it
func testRenameChecks(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	src := C.CString("/src")
	dst := C.CString("/dst")
	defer C.free(unsafe.Pointer(src))
	defer C.free(unsafe.Pointer(dst))
	srcOptions := internal.GetAttrOptions{Name: "src"}
	dstOptions := internal.GetAttrOptions{Name: "dst"}
	file := &internal.ObjAttr{Name: "file"}
	dir := &internal.ObjAttr{Name: "dir"}
	dir.Flags.Set(internal.PropFlagIsDir)

	// The mock fails the test if the rename is attempted
	for _, tc := range []struct {
		src, dst *internal.ObjAttr
		flags    C.uint
		want     C.int
	}{
		{file, dir, 0, -C.EISDIR},
		{dir, file, 0, -C.ENOTDIR},
		{file, file, C.RENAME_NOREPLACE, -C.EEXIST},
	} {
		suite.mock.EXPECT().GetAttr(srcOptions).Return(tc.src, nil)
		suite.mock.EXPECT().GetAttr(dstOptions).Return(tc.dst, nil)
		suite.assert.Equal(tc.want, libfuse_rename(src, dst, tc.flags))
	}

	suite.mock.EXPECT().GetAttr(srcOptions).Return(dir, nil)
	suite.mock.EXPECT().GetAttr(dstOptions).Return(dir, nil)
	suite.mock.EXPECT().IsDirEmpty(internal.IsDirEmptyOptions{Name: "dst"}).Return(false)
	suite.assert.Equal(C.int(-C.ENOTEMPTY), libfuse_rename(src, dst, 0))

	suite.mock.EXPECT().GetAttr(srcOptions).Return(dir, nil)
	suite.mock.EXPECT().GetAttr(dstOptions).Return(dir, nil)
	suite.mock.EXPECT().IsDirEmpty(internal.IsDirEmptyOptions{Name: "dst"}).Return(true)
	suite.mock.EXPECT().RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"}).Return(nil)
	suite.assert.Equal(C.int(0), libfuse_rename(src, dst, 0))

	suite.mock.EXPECT().GetAttr(srcOptions).Return(file, nil)
	suite.mock.EXPECT().GetAttr(dstOptions).Return(nil, syscall.ENOENT)
	suite.mock.EXPECT().RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst", SrcAttr: file}).Return(nil)
	suite.assert.Equal(C.int(0), libfuse_rename(src, dst, 0))
}

func testRenameSamePath(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/file")
	defer C.free(unsafe.Pointer(path))
	file := &internal.ObjAttr{Name: "file"}
	dir := &internal.ObjAttr{Name: "file"}
	dir.Flags.Set(internal.PropFlagIsDir)

	for _, test := range []struct {
		name  string
		attr  *internal.ObjAttr
		flags C.uint
		err   error
		want  C.int
	}{
		{"file", file, 0, nil, 0},
		{"directory", dir, 0, nil, 0},
		{"no-replace", file, C.RENAME_NOREPLACE, nil, -C.EEXIST},
		{"directory-no-replace", dir, C.RENAME_NOREPLACE, nil, -C.EEXIST},
		{"missing", nil, 0, syscall.ENOENT, -C.ENOENT},
		{"missing-no-replace", nil, C.RENAME_NOREPLACE, syscall.ENOENT, -C.ENOENT},
		{"permission-denied", nil, 0, syscall.EACCES, -C.EACCES},
		{"lookup-failure", nil, 0, errors.New("failed to get attributes"), -C.EIO},
		{"missing-attributes", nil, 0, nil, -C.EIO},
	} {
		suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: "file"}).Return(test.attr, test.err)
		suite.assert.Equal(test.want, libfuse_rename(path, path, test.flags), test.name)
	}

	suite.assert.Equal(C.int(-C.ENOTSUP), libfuse_rename(path, path, C.RENAME_EXCHANGE))
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(path, path, C.RENAME_WHITEOUT))
	suite.assert.Equal(C.int(-C.EINVAL), libfuse_rename(path, path, C.uint(1<<31)))
}

// testBackslashNameRejected verifies that no callback passes a name containing a backslash to
// the next component. Azure Storage treats '\' as '/', so such a name would be stored under a
// different path, possibly outside the container. The mock fails the test if any component
// method is called.
func testBackslashNameRejected(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	for _, name := range []string{`PRQ\STUV`, `..\container-b\file`, `dir/a\b`} {
		path := C.CString("/" + name)
		target := C.CString("target")
		buf := (*C.char)(C.malloc(16))

		suite.assert.Equal(C.int(-C.ENOENT), libfuse_getattr(path, &C.stat_t{}, &C.fuse_file_info_t{}), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_mkdir(path, 0775), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_create(path, 0775, &C.fuse_file_info_t{}), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_symlink(target, path), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_open(path, &C.fuse_file_info_t{}), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_opendir(path, &C.fuse_file_info_t{}), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_unlink(path), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_rmdir(path), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_truncate(path, 0, nil), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_chmod(path, 0644, nil), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_readlink(path, buf, 16), name)
		suite.assert.Equal(C.int(-C.EINVAL), libfuse_fsyncdir(path, 0, nil), name)

		C.free(unsafe.Pointer(buf))
		C.free(unsafe.Pointer(target))
		C.free(unsafe.Pointer(path))
	}
}

// testSymlinkBackslashTarget verifies that a symlink target is stored unchanged; only the
// link name is validated.
func testSymlinkBackslashTarget(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "link"
	target := `..\dir\file`
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	t := C.CString(target)
	defer C.free(unsafe.Pointer(t))
	suite.mock.EXPECT().CreateLink(internal.CreateLinkOptions{Name: name, Target: target}).Return(nil)

	suite.assert.Equal(C.int(0), libfuse_symlink(t, path))
}

func testSymlink(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	target := "target"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	t := C.CString(target)
	defer C.free(unsafe.Pointer(t))
	options := internal.CreateLinkOptions{Name: name, Target: target}
	suite.mock.EXPECT().CreateLink(options).Return(nil)

	err := libfuse_symlink(t, path)
	suite.assert.Equal(C.int(0), err)
}

func testSymlinkError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	target := "target"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	t := C.CString(target)
	defer C.free(unsafe.Pointer(t))
	options := internal.CreateLinkOptions{Name: name, Target: target}
	suite.mock.EXPECT().CreateLink(options).Return(errors.New("failed to create link"))

	err := libfuse_symlink(t, path)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testReadLink(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	target := "target"
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: int64(len(target))}, nil)
	options := internal.ReadLinkOptions{Name: name, Size: int64(len(target))}
	suite.mock.EXPECT().ReadLink(options).Return(target, nil)

	buf := (*C.char)(C.malloc(7))
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 7)
	suite.assert.Equal(C.int(0), err)
	got := C.GoString(buf)
	suite.assert.Equal(target, got)
}

func testReadLinkEmpty(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{}, nil)
	options := internal.ReadLinkOptions{Name: name}
	suite.mock.EXPECT().ReadLink(options).Return("", nil)

	buf := C.CString("x")
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 2)
	suite.assert.Equal(C.int(0), err)
	suite.assert.Empty(C.GoString(buf))
}

func testReadLinkMaxTarget(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	target := strings.Repeat("A", common.MaxSymlinkTargetLen)
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: int64(len(target))}, nil)
	options := internal.ReadLinkOptions{Name: name, Size: int64(len(target))}
	suite.mock.EXPECT().ReadLink(options).Return(target, nil)

	// libfuse passes a PATH_MAX + 1 byte buffer
	const bufSize = 4097
	buf := (*C.char)(C.malloc(bufSize))
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, bufSize)
	suite.assert.Equal(C.int(0), err)
	got := C.GoString(buf)
	suite.assert.Equal(target, got)
}

func testReadLinkNotExists(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(nil, syscall.ENOENT)

	buf := C.CString("")
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 1)
	suite.assert.Equal(C.int(-C.ENOENT), err)
}

func testReadLinkGetAttrError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(nil, errors.New("failed to get attr"))

	buf := C.CString("")
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 1)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testReadLinkNilAttr(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(nil, nil)

	buf := C.CString("")
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 1)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testReadLinkError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: 6}, nil)
	options := internal.ReadLinkOptions{Name: name, Size: 6}
	suite.mock.EXPECT().ReadLink(options).Return("", errors.New("failed to read link"))

	buf := (*C.char)(C.malloc(7))
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 7)
	suite.assert.Equal(C.int(-C.EIO), err)
}

// A target longer than PATH_MAX - 1 is rejected before anything is downloaded.
func testReadLinkTargetTooLong(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: 16 << 20}, nil)

	const bufSize = 4097
	buf := (*C.char)(C.malloc(bufSize))
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, bufSize)
	suite.assert.Equal(C.int(-C.ENAMETOOLONG), err)
}

// A target that does not fit in a buffer smaller than PATH_MAX is rejected as well.
func testReadLinkTargetExceedsBuffer(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	getAttrOpt := internal.GetAttrOptions{Name: name}
	const bufSize = 16
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: bufSize}, nil)

	buf := (*C.char)(C.malloc(bufSize))
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, bufSize)
	suite.assert.Equal(C.int(-C.ENAMETOOLONG), err)
}

// If the next component returns more than it was asked for, nothing may be written past the buffer.
func testReadLinkTargetLongerThanAttr(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))

	const bufSize = 16
	const allocSize = 64
	target := strings.Repeat("A", 32)

	getAttrOpt := internal.GetAttrOptions{Name: name}
	suite.mock.EXPECT().GetAttr(getAttrOpt).Return(&internal.ObjAttr{Size: 6}, nil)
	options := internal.ReadLinkOptions{Name: name, Size: 6}
	suite.mock.EXPECT().ReadLink(options).Return(target, nil)

	mem := C.malloc(allocSize)
	defer C.free(mem)
	raw := unsafe.Slice((*byte)(mem), allocSize)
	for i := range raw {
		raw[i] = 0xAA
	}

	err := libfuse_readlink(path, (*C.char)(mem), bufSize)
	suite.assert.Equal(C.int(-C.ENAMETOOLONG), err)
	for i := range raw {
		suite.assert.Equal(byte(0xAA), raw[i], "byte %d of the buffer was modified", i)
	}
}

func testReadLinkZeroSize(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/path")
	defer C.free(unsafe.Pointer(path))

	buf := C.CString("")
	defer C.free(unsafe.Pointer(buf))
	err := libfuse_readlink(path, buf, 0)
	suite.assert.Equal(C.int(-C.EINVAL), err)
}

func testFsync(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR
	handle := &handlemap.Handle{}
	openOptions := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(openOptions).Return(handle, nil)
	libfuse_open(path, info)
	suite.assert.NotEqual(C.ulong(0), info.fh)

	// The native object of the file refers to its handle by ID
	suite.assert.Equal(uint64(handle.ID), uint64(C.get_native_file_object(info).obj))

	options := internal.SyncFileOptions{Handle: handle}
	suite.mock.EXPECT().SyncFile(options).Return(nil)

	err := libfuse_fsync(path, C.int(0), info)
	suite.assert.Equal(C.int(0), err)
}

func testFsyncHandleError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR

	// The file info does not refer to an open file
	err := libfuse_fsync(path, C.int(0), info)
	suite.assert.Equal(C.int(-C.EBADF), err)
}

func testFsyncError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(fuseFS.filePermission)
	flags := C.O_RDWR & 0xffffffff
	info := &C.fuse_file_info_t{}
	info.flags = C.O_RDWR
	handle := &handlemap.Handle{}
	openOptions := internal.OpenFileOptions{Name: name, Flags: flags, Mode: mode}
	suite.mock.EXPECT().OpenFile(openOptions).Return(handle, nil)
	libfuse_open(path, info)
	suite.assert.NotEqual(C.ulong(0), info.fh)

	// The native object of the file refers to its handle by ID
	suite.assert.Equal(uint64(handle.ID), uint64(C.get_native_file_object(info).obj))

	options := internal.SyncFileOptions{Handle: handle}
	suite.mock.EXPECT().SyncFile(options).Return(errors.New("failed to sync file"))

	err := libfuse_fsync(path, C.int(0), info)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testFsyncDir(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.SyncDirOptions{Name: name}
	suite.mock.EXPECT().SyncDir(options).Return(nil)

	err := libfuse_fsyncdir(path, C.int(0), nil)
	suite.assert.Equal(C.int(0), err)
}

func testFsyncDirError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	options := internal.SyncDirOptions{Name: name}
	suite.mock.EXPECT().SyncDir(options).Return(errors.New("failed to sync dir"))

	err := libfuse_fsyncdir(path, C.int(0), nil)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testChmod(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	options := internal.ChmodOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().Chmod(options).Return(nil)

	err := libfuse_chmod(path, 0775, nil)
	suite.assert.Equal(C.int(0), err)
}

func testChmodNotExists(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	options := internal.ChmodOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().Chmod(options).Return(syscall.ENOENT)

	err := libfuse_chmod(path, 0775, nil)
	suite.assert.Equal(C.int(-C.ENOENT), err)
}

func testStatFs(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	path := C.CString("/")
	defer C.free(unsafe.Pointer(path))
	suite.mock.EXPECT().StatFs().Return(&syscall.Statfs_t{Frsize: 1,
		Blocks: 2, Bavail: 3, Bfree: 4}, true, nil)
	buf := &C.statvfs_t{}
	libfuse_statfs(path, buf)

	suite.assert.Equal(1, int(buf.f_frsize))
	suite.assert.Equal(2, int(buf.f_blocks))
	suite.assert.Equal(3, int(buf.f_bavail))
	suite.assert.Equal(4, int(buf.f_bfree))
}

func testChmodError(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	mode := fs.FileMode(0775)
	options := internal.ChmodOptions{Name: name, Mode: mode}
	suite.mock.EXPECT().Chmod(options).Return(errors.New("failed to chmod"))

	err := libfuse_chmod(path, 0775, nil)
	suite.assert.Equal(C.int(-C.EIO), err)
}

func testChown(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))
	group := C.uint(5)
	owner := C.uint(4)

	err := libfuse_chown(path, owner, group, nil)
	suite.assert.Equal(C.int(0), err)
}

func testUtimens(suite *libfuseTestSuite) {
	defer suite.cleanupTest()
	name := "path"
	path := C.CString("/" + name)
	defer C.free(unsafe.Pointer(path))

	err := libfuse_utimens(path, nil, nil)
	suite.assert.Equal(C.int(0), err)
}
