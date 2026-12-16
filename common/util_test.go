// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

var home_dir, _ = os.UserHomeDir()

func randomString(length int) string {
	b := make([]byte, length)
	_, err := rand.Read(b)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)[:length]
}

type utilTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (suite *utilTestSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
}

func TestUtil(t *testing.T) {
	suite.Run(t, new(utilTestSuite))
}

func (suite *utilTestSuite) TestThreadSafeBitmap() {
	var bitmap BitMap64

	start := make(chan bool)
	var wg sync.WaitGroup

	set := func() {
		defer wg.Done()
		<-start
		for i := range 100000 {
			bitmap.Set(uint64(i % 64))
		}
	}

	access := func() {
		defer wg.Done()
		<-start
		for i := range 100000 {
			bitmap.IsSet(uint64(i % 64))
		}
	}

	_clear := func() {
		defer wg.Done()
		<-start
		for i := range 100000 {
			bitmap.Clear(uint64(i % 64))
		}
	}

	resetBitmap := func() {
		defer wg.Done()
		<-start
		for range 100000 {
			bitmap.Reset()
		}
	}

	wg.Add(4)
	go set()
	go access()
	go _clear()
	go resetBitmap()
	close(start)
	wg.Wait()
}

func (suite *utilTestSuite) TestBitmapSetIsSetClear() {
	var bitmap BitMap64

	for i := uint64(0); i < 1000; i++ {
		j := i % 64
		ok := bitmap.Set(j)
		// first time setting the bit should return true
		suite.assert.True(ok)
		for k := uint64(0); k < 64; k++ {
			if k == j {
				suite.assert.True(bitmap.IsSet(k))
			} else {
				suite.assert.False(bitmap.IsSet(k))
			}
		}

		ok = bitmap.Set(j)
		// Second time setting the bit should return true
		suite.assert.False(ok)

		ok = bitmap.Clear(j)
		// first time clearing the bit should return true
		suite.assert.True(ok)
		suite.assert.False(bitmap.IsSet(j))

		ok = bitmap.Clear(j)
		// second time clearing the bit should return false
		suite.assert.False(ok)
		suite.assert.False(bitmap.IsSet(j))

		for k := uint64(0); k < 64; k++ {
			suite.assert.False(bitmap.IsSet(k))
		}
	}
}

func (suite *utilTestSuite) TestBitmapReset() {
	var bitmap BitMap64

	for i := uint64(0); i < 64; i++ {
		bitmap.Set(i)
	}

	ok := bitmap.Reset()
	// Reset should return true if any bit was set
	suite.assert.True(ok)

	for i := uint64(0); i < 64; i++ {
		suite.assert.False(bitmap.IsSet(i))
	}

	ok = bitmap.Reset()
	// Reset should return false if no bit was set
	suite.assert.False(ok)
}

func (suite *utilTestSuite) TestBitmapIsAnySet() {
	var bitmap BitMap64

	suite.assert.False(bitmap.IsAnySet())
	suite.assert.False(bitmap.IsAnySet(1, 3))

	bitmap.Set(3)
	suite.assert.True(bitmap.IsAnySet(3))
	suite.assert.True(bitmap.IsAnySet(1, 3))
	suite.assert.False(bitmap.IsAnySet(1, 2))

	bitmap.Set(63)
	suite.assert.True(bitmap.IsAnySet(0, 63))

	bitmap.Clear(3)
	suite.assert.False(bitmap.IsAnySet(1, 3))
}

func (suite *utilTestSuite) TestIsMountActiveNoMount() {
	var out bytes.Buffer
	cmd := exec.Command("../blobfuse2", "unmount", "all")
	cmd.Stdout = &out
	err := cmd.Run()
	suite.assert.NoError(err)
	cmd = exec.Command("pidof", "blobfuse2")
	cmd.Stdout = &out
	err = cmd.Run()
	suite.assert.Equal("exit status 1", err.Error())
	res, err := IsMountActive("/mnt/blobfuse")
	suite.assert.NoError(err)
	suite.assert.False(res)
}

func (suite *utilTestSuite) TestIsMountActiveTwoMounts() {
	var out bytes.Buffer

	// Define the file name and the content you want to write
	fileName := "config.yaml"

	lbpath := filepath.Join(home_dir, "lbpath")
	err := os.MkdirAll(lbpath, 0777)
	suite.assert.NoError(err)
	defer os.RemoveAll(lbpath)

	content := "components:\n" +
		"  - libfuse\n" +
		"  - loopbackfs\n\n" +
		"loopbackfs:\n" +
		"  path: " + lbpath + "\n\n"

	mntdir := filepath.Join(home_dir, "mountdir")
	err = os.MkdirAll(mntdir, 0777)
	suite.assert.NoError(err)
	defer os.RemoveAll(mntdir)

	dir, err := os.Getwd()
	suite.assert.NoError(err)
	configFile := filepath.Join(dir, "config.yaml")
	// Create or open the file. If it doesn't exist, it will be created.
	file, err := os.Create(fileName)
	suite.assert.NoError(err)
	defer file.Close() // Ensure the file is closed after we're done

	// Write the content to the file
	_, err = file.WriteString(content)
	suite.assert.NoError(err)

	err = os.Chdir("..")
	suite.assert.NoError(err)

	dir, err = os.Getwd()
	suite.assert.NoError(err)
	binary := filepath.Join(dir, "blobfuse2")
	cmd := exec.Command(binary, mntdir, "--config-file", configFile)
	cmd.Stdout = &out
	err = cmd.Run()
	suite.assert.NoError(err)

	res, err := IsMountActive(mntdir)
	suite.assert.NoError(err)
	suite.assert.True(res)

	res, err = IsMountActive("/mnt/blobfuse")
	suite.assert.NoError(err)
	suite.assert.False(res)

	cmd = exec.Command(binary, "unmount", mntdir)
	cmd.Stdout = &out
	err = cmd.Run()
	suite.assert.NoError(err)
}

func (suite *typesTestSuite) TestDirectoryExists() {
	rand := randomString(8)
	dir := filepath.Join(home_dir, "dir"+rand)
	err := os.MkdirAll(dir, 0777)
	suite.assert.NoError(err)
	defer os.RemoveAll(dir)

	exists := DirectoryExists(dir)
	suite.assert.True(exists)
}

func (suite *typesTestSuite) TestDirectoryDoesNotExist() {
	rand := randomString(8)
	dir := filepath.Join(home_dir, "dir"+rand)

	exists := DirectoryExists(dir)
	suite.assert.False(exists)
}

func (suite *typesTestSuite) TestEncryptBadKey() {
	// Generate a random key
	key := make([]byte, 20)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	_, err = EncryptData(data, key)
	suite.assert.Error(err)
}

func (suite *typesTestSuite) TestDecryptBadKey() {
	// Generate a random key
	key := make([]byte, 20)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	_, err = DecryptData(data, key)
	suite.assert.Error(err)
}

func (suite *typesTestSuite) TestDecryptTruncatedData() {
	key := []byte("1234567890123456")
	ciphertext, err := EncryptData([]byte("config: value"), key)
	suite.Require().NoError(err)

	for length := range len(ciphertext) {
		data, err := DecryptData(ciphertext[:length:length], key)
		suite.assert.Error(err, "ciphertext length %d", length)
		suite.assert.Nil(data, "ciphertext length %d", length)
	}
}

func (suite *typesTestSuite) TestEncryptDecrypt() {
	// Generate a random key
	key := make([]byte, 16)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	cipher, err := EncryptData(data, key)
	suite.assert.NoError(err)

	d, err := DecryptData(cipher, key)
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *utilTestSuite) TestMonitorBfs() {
	monitor := MonitorBfs()
	suite.assert.False(monitor)
}

func (suite *utilTestSuite) TestExpandPath() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return
	}

	pwd, err := os.Getwd()
	if err != nil {
		return
	}

	path := "~/a/b/c/d"
	expandedPath := ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, path[2:])
	suite.assert.Contains(expandedPath, homeDir)

	path = "$HOME/a/b/c/d"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, path[5:])
	suite.assert.Contains(expandedPath, homeDir)

	path = "/a/b/c/d"
	expandedPath = ExpandPath(path)
	suite.assert.Equal(expandedPath, path)

	path = "./a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, pwd)

	path = "./a/../a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, pwd)

	path = "~/a/../$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = "$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = "/$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = ""
	expandedPath = ExpandPath(path)
	suite.assert.Equal(expandedPath, path)

	path = "$HOME/.blobfuse2/config_$web.yaml"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(path, "$web")

	path = "$HOME/.blobfuse2/$web"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(path, "$web")
}

func (suite *utilTestSuite) TestGetUSage() {
	pwd, err := os.Getwd()
	if err != nil {
		return
	}

	dirName := filepath.Join(pwd, "util_test")
	err = os.Mkdir(dirName, 0777)
	suite.assert.NoError(err)

	data := make([]byte, 1024*1024)
	err = os.WriteFile(dirName+"/1.txt", data, 0777)
	suite.assert.NoError(err)

	err = os.WriteFile(dirName+"/2.txt", data, 0777)
	suite.assert.NoError(err)

	usage, err := GetUsage(dirName)
	suite.assert.NoError(err)
	suite.assert.GreaterOrEqual(int(usage), 2)
	suite.assert.LessOrEqual(int(usage), 4)

	_ = os.RemoveAll(dirName)
}

func (suite *utilTestSuite) TestDirectoryCleanup() {
	dir := suite.T().TempDir()
	suite.Require().NoError(os.Chmod(dir, 0700))
	dirName := filepath.Join(dir, "cache")

	// Directory does not exists
	exists := DirectoryExists(dirName)
	suite.assert.False(exists)

	err := TempCacheCleanup(dirName)
	suite.assert.NoError(err)

	// Directory exists but is empty
	suite.Require().NoError(os.Mkdir(dirName, 0700))
	exists = DirectoryExists(dirName)
	suite.assert.True(exists)

	empty := IsDirectoryEmpty(dirName)
	suite.assert.True(empty)

	err = TempCacheCleanup(dirName)
	suite.assert.NoError(err)

	// Directory exists and is not empty
	_ = os.MkdirAll(dirName+"/A", 0777)
	exists = DirectoryExists(dirName)
	suite.assert.True(exists)

	empty = IsDirectoryEmpty(dirName)
	suite.assert.False(empty)

	err = TempCacheCleanup(dirName)
	suite.assert.NoError(err)
	suite.assert.True(IsDirectoryEmpty(dirName))

	_ = os.RemoveAll(dirName)

}

func (suite *utilTestSuite) TestExpandCachePathRejectsMalformedReferences() {
	base := suite.T().TempDir()
	for _, tc := range []struct {
		name string
		path string
	}{
		{"empty", base + "/${}"},
		{"unterminated", base + "/${"},
		{"unterminated with name", base + "/${CACHE_SUBDIR"},
		{"empty before another component", base + "/${}/cache"},
	} {
		suite.Run(tc.name, func() {
			path, err := ExpandCachePath(tc.path)
			suite.ErrorIs(err, fs.ErrInvalid)
			suite.Empty(path)
		})
	}
}

func (suite *utilTestSuite) TestExpandCachePathWithEmptyVariable() {
	suite.T().Setenv("BLOBFUSE_EMPTY", "")
	suite.T().Setenv("BLOBFUSE_DOT", ".")
	base := suite.T().TempDir()
	suite.T().Setenv("BLOBFUSE_PARENT", base+"/")
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"optional directory", base + "/${BLOBFUSE_EMPTY}/cache", filepath.Join(base, "cache")},
		{"optional suffix", base + "/cache-$BLOBFUSE_EMPTY", filepath.Join(base, "cache-")},
		{"expanded parent and fixed leaf", "${BLOBFUSE_PARENT}${BLOBFUSE_EMPTY}cache", filepath.Join(base, "cache")},
		{"expanded parent and missing leaf", "${BLOBFUSE_PARENT}${BLOBFUSE_EMPTY}", ""},
		{"missing leaf", base + "/${BLOBFUSE_EMPTY}/", ""},
		{"missing leaf before dot", base + "/${BLOBFUSE_EMPTY}/.", ""},
		{"missing leaf before expanded dot", base + "/${BLOBFUSE_EMPTY}/$BLOBFUSE_DOT", ""},
		{"loss of relative anchor", "${BLOBFUSE_EMPTY}/cache", ""},
	} {
		suite.Run(tc.name, func() {
			path, err := ExpandCachePath(tc.path)
			if tc.want == "" {
				suite.ErrorIs(err, fs.ErrInvalid)
			} else {
				suite.Require().NoError(err)
			}
			suite.Equal(tc.want, path)
		})
	}
}

func (suite *utilTestSuite) TestOpenCacheRootPermissions() {
	for _, tc := range []struct {
		name        string
		parentMode  fs.FileMode
		cacheMode   fs.FileMode
		wantAllowed bool
	}{
		{"private cache", 0700, 0700, true},
		{"group-readable cache", 0700, 0755, true},
		{"group-writable cache", 0700, 0775, false},
		{"world-writable cache", 0700, 0777, false},
		{"group-writable parent", 0775, 0700, false},
		{"sticky shared parent", fs.ModeSticky | 0777, 0700, true},
		{"sticky shared cache", 0700, fs.ModeSticky | 0777, false},
	} {
		suite.Run(tc.name, func() {
			parent := suite.T().TempDir()
			cache := filepath.Join(parent, "cache")
			suite.Require().NoError(os.Mkdir(cache, 0700))
			suite.Require().NoError(os.Chmod(cache, tc.cacheMode))
			suite.Require().NoError(os.Chmod(parent, tc.parentMode))
			root, err := OpenCacheRoot(cache, false)
			if root != nil {
				defer root.Close()
			}
			if tc.wantAllowed {
				suite.NoError(err)
			} else {
				suite.ErrorIs(err, fs.ErrPermission)
			}
		})
	}
}

func (suite *utilTestSuite) TestOpenPrivateCacheRootPermissions() {
	dir := suite.T().TempDir()
	suite.Require().NoError(os.Chmod(dir, 0700))
	cache := filepath.Join(dir, "cache")
	root, err := OpenPrivateCacheRoot(cache, true)
	suite.Require().NoError(err)
	suite.Require().NoError(root.Close())
	info, err := os.Stat(cache)
	suite.Require().NoError(err)
	suite.Equal(fs.FileMode(0700), info.Mode().Perm())

	for _, mode := range []fs.FileMode{0710, 0704, 0755} {
		suite.Require().NoError(os.Chmod(cache, mode))
		root, err := OpenPrivateCacheRoot(cache, true)
		if root != nil {
			suite.Require().NoError(root.Close())
		}
		suite.ErrorIs(err, fs.ErrPermission)
		info, err := os.Stat(cache)
		suite.Require().NoError(err)
		suite.Equal(mode, info.Mode().Perm())
	}
}

func (suite *utilTestSuite) TestCacheCleanupRetainsOriginalRoot() {
	base := suite.T().TempDir()
	suite.Require().NoError(os.Chmod(base, 0700))
	cache := filepath.Join(base, "cache")
	outside := filepath.Join(base, "outside")
	suite.Require().NoError(os.Mkdir(cache, 0700))
	suite.Require().NoError(os.Mkdir(outside, 0700))
	suite.Require().NoError(os.WriteFile(filepath.Join(cache, "entry"), []byte("cache"), 0600))
	protected := filepath.Join(outside, "entry")
	suite.Require().NoError(os.WriteFile(protected, []byte("keep"), 0600))
	before, err := os.Stat(protected)
	suite.Require().NoError(err)

	root, err := OpenCacheRoot(cache, false)
	suite.Require().NoError(err)
	defer root.Close()
	moved := filepath.Join(base, "moved")
	suite.Require().NoError(os.Rename(cache, moved))
	suite.Require().NoError(os.Symlink(outside, cache))
	suite.Error(TempCacheCleanup(cache))
	suite.Error(TempCacheCleanup(filepath.Join(cache, "new-cache")))
	suite.NoError(CleanCacheRoot(root))
	suite.True(IsDirectoryEmpty(moved))
	data, err := os.ReadFile(protected)
	suite.Require().NoError(err)
	suite.Equal("keep", string(data))
	after, err := os.Stat(protected)
	suite.Require().NoError(err)
	suite.Equal(before.Mode(), after.Mode())
	suite.Equal(before.ModTime(), after.ModTime())
	beforeStat, afterStat := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
	suite.Equal(beforeStat.Uid, afterStat.Uid)
	suite.Equal(beforeStat.Gid, afterStat.Gid)
}

func (suite *utilTestSuite) TestCacheCleanupReportsRemovalFailure() {
	if os.Geteuid() == 0 {
		suite.T().Skip("root can remove entries from a read-only directory")
	}
	dir := suite.T().TempDir()
	suite.Require().NoError(os.Chmod(dir, 0700))
	entry := filepath.Join(dir, "cached")
	suite.Require().NoError(os.WriteFile(entry, []byte("keep"), 0600))
	suite.Require().NoError(os.Chmod(dir, 0500))
	suite.T().Cleanup(func() { suite.NoError(os.Chmod(dir, 0700)) })

	suite.ErrorIs(TempCacheCleanup(dir), fs.ErrPermission)
	data, err := os.ReadFile(entry)
	suite.Require().NoError(err)
	suite.Equal("keep", string(data))
}

func (suite *utilTestSuite) TestWriteToFile() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Println("Error getting home directory:", err)
		return
	}
	filePath := fmt.Sprintf(".blobfuse2/test_%s.txt", randomString(8))
	content := "Hello World"
	filePath = homeDir + "/" + filePath

	defer os.Remove(filePath)

	err = WriteToFile(filePath, content, WriteToFileOptions{})
	suite.assert.NoError(err)

	// Check if file exists
	suite.assert.FileExists(filePath)

	// Check the content of the file
	data, err := os.ReadFile(filePath)
	suite.assert.NoError(err)
	suite.assert.Equal(content, string(data))

}

func (suite *utilTestSuite) TestCRC64() {
	data := []byte("Hello World")
	crc := GetCRC64(data, len(data))

	data = []byte("Hello World!")
	crc1 := GetCRC64(data, len(data))

	suite.assert.NotEqual(crc, crc1)
}

func (suite *utilTestSuite) TestIsValidObjectNameValid() {
	validNames := []string{
		"",
		"file",
		"dir/file",
		"a/b/c/file.txt",
		"a/./b",
		".hidden",
		"file with spaces",
		"a..b",
		"..file",
		"file..",
	}

	for _, name := range validNames {
		suite.assert.True(IsValidObjectName(name), "expected %q to be valid", name)
	}
}

func (suite *utilTestSuite) TestIsValidObjectNameInvalid() {
	invalidNames := []string{
		"..",
		"../file",
		"../../etc/crontab",
		"a/../../escape",
		"a/b/../../../escape",
		"/etc/crontab",
		"/absolute",
		`../dir\file`,
	}

	for _, name := range invalidNames {
		suite.assert.False(IsValidObjectName(name), "expected %q to be invalid", name)
	}
}

// TestIsValidObjectNameBackslash verifies that names containing a backslash are rejected.
// Azure Storage treats '\' as '/', so `dir\file` would be stored as dir/file and
// `..\..\etc\crontab` would resolve outside the mount root.
func (suite *utilTestSuite) TestIsValidObjectNameBackslash() {
	invalidNames := []string{
		`\`,
		`dir\file`,
		`PRQ\STUV`,
		`..\..\etc\crontab`,
		`..\container-b\file`,
		`a/b\c`,
		`\leading`,
		`trailing\`,
	}

	for _, name := range invalidNames {
		suite.assert.False(IsValidObjectName(name), "expected %q to be invalid", name)
	}
}

func (suite *utilTestSuite) TestGetFuseMinorVersion() {
	i := GetFuseMinorVersion()
	suite.assert.GreaterOrEqual(i, 0)
}

func (suite *utilTestSuite) TestGetMD5() {
	assert := assert.New(suite.T())

	f, err := os.Create("abc.txt")
	assert.NoError(err)

	_, err = f.Write([]byte(randomString(50)))
	assert.NoError(err)

	f.Close()

	f, err = os.Open("abc.txt")
	assert.NoError(err)

	md5Sum, err := GetMD5(f)
	assert.NoError(err)
	assert.NotZero(md5Sum)

	f.Close()
	os.Remove("abc.txt")
}

func (suite *utilTestSuite) TestComponentExists() {
	components := []string{
		"component1",
		"component2",
		"component3",
	}

	exists := ComponentInPipeline(components, "component1")
	suite.True(exists)

	exists = ComponentInPipeline(components, "component4")
	suite.False(exists)

}

func (suite *utilTestSuite) TestValidatePipeline() {
	err := ValidatePipeline([]string{"libfuse", "file_cache", "block_cache", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "block_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "block_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "azstorage"})
	suite.NoError(err)

	err = ValidatePipeline([]string{"libfuse", "block_cache", "azstorage"})
	suite.NoError(err)

	err = ValidatePipeline([]string{"libfuse", "xload", "attr_cache", "azstorage"})
	suite.NoError(err)
}

func (suite *utilTestSuite) TestUpdatePipeline() {
	pipeline := UpdatePipeline([]string{"libfuse", "file_cache", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "file_cache"))
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "block_cache", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "block_cache"))
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "file_cache", "azstorage"}, "block_cache")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "file_cache"))
	suite.Equal([]string{"libfuse", "block_cache", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "xload", "azstorage"}, "block_cache")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "xload"))
	suite.Equal([]string{"libfuse", "block_cache", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "xload", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)
}

func TestPrettyOpenFlags(t *testing.T) {
	tests := []struct {
		name string
		flag int
		want string
	}{
		{
			name: "read only",
			flag: os.O_RDONLY,
			want: "[O_RDONLY]",
		},
		{
			name: "write only",
			flag: os.O_WRONLY,
			want: "[O_WRONLY]",
		},
		{
			name: "read write",
			flag: os.O_RDWR,
			want: "[O_RDWR]",
		},
		{
			name: "rdwr create trunc",
			flag: os.O_RDWR | os.O_CREATE | os.O_TRUNC,
			// access first, then flags in flagNames order
			want: "[O_RDWR | O_CREATE | O_TRUNC]",
		},
		{
			name: "wronly append",
			flag: os.O_WRONLY | os.O_APPEND,
			want: "[O_WRONLY | O_APPEND]",
		},
		{
			name: "rdwr append create excl sync trunc",
			flag: os.O_RDWR | os.O_APPEND | os.O_CREATE | os.O_EXCL | os.O_SYNC | os.O_TRUNC,
			want: "[O_RDWR | O_APPEND | O_CREATE | O_EXCL | O_SYNC | O_TRUNC]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PrettyOpenFlags(tt.flag)
			if got != tt.want {
				t.Fatalf("PrettyOpenFlags(%#x) = %q, want %q", tt.flag, got, tt.want)
			}
		})
	}
}

// TestGetGoroutineIDBasic validates that GetGoroutineID returns a non-zero, stable goroutine id within
// the same goroutine.
func (suite *utilTestSuite) TestGetGoroutineIDBasic() {
	gid1 := GetGoroutineID()
	suite.Positive(gid1)
	gid2 := GetGoroutineID()
	suite.Equal(gid1, gid2, "goroutine id should be stable within same goroutine")
}

// TestGetGoroutineIDParallel validates that concurrently obtained goroutine IDs are unique
// for live goroutines.
func (suite *utilTestSuite) TestGetGoroutineIDParallel() {
	const workers = 10
	idsCh := make(chan uint64, workers)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idsCh <- GetGoroutineID()
		}()
	}

	wg.Wait()
	close(idsCh)

	idMap := make(map[uint64]struct{}, workers)
	for id := range idsCh {
		suite.Positive(id)
		idMap[id] = struct{}{}
	}

	suite.Len(idMap, workers, "expected unique goroutine ids equal to workers")
}

func (suite *utilTestSuite) TestSetFrsize() {
	st := &syscall.Statfs_t{}
	var val uint64 = 4096
	SetFrsize(st, val)
	suite.assert.Equal(int64(val), st.Frsize)
}

func TestTotalMemoryBytesIsPositive(t *testing.T) {
	mem := TotalMemoryBytes()
	assert.Positive(t, mem, "TotalMemoryBytes should return a positive value on Linux")
}

func TestTotalMemoryBytesAtLeast1MB(t *testing.T) {
	mem := TotalMemoryBytes()
	assert.GreaterOrEqual(t, mem, uint64(1<<20), "TotalMemoryBytes should be at least 1 MB")
}

func (suite *utilTestSuite) TestGetAvailableMemoryBytes() {
	availableMemory, err := GetAvailableMemoryBytes()
	suite.assert.NoError(err)

	meminfoMemory, err := readAvailableMemoryBytesFromProcMeminfo()
	suite.assert.NoError(err)

	var difference uint64
	if availableMemory > meminfoMemory {
		difference = availableMemory - meminfoMemory
	} else {
		difference = meminfoMemory - availableMemory
	}

	tolerance := meminfoMemory / 100
	suite.assert.LessOrEqual(difference, tolerance)
}

func (suite *utilTestSuite) TestGetAvailableMemoryBytesFromMeminfoFallback() {
	availableMemory := uint64(1024)
	freeMemory := uint64(512)

	actual, err := getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &availableMemory,
		MemFreeBytes:      &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(availableMemory, actual)

	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemFreeBytes: &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(freeMemory, actual)

	zeroMemory := uint64(0)
	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &zeroMemory,
		MemFreeBytes:      &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(freeMemory, actual)

	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &zeroMemory,
		MemFreeBytes:      &zeroMemory,
	})
	suite.assert.Error(err)
	suite.assert.Equal(uint64(0), actual)
}

func readAvailableMemoryBytesFromProcMeminfo() (uint64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}

	var memFree uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, err
		}

		value *= 1024
		switch fields[0] {
		case "MemAvailable:":
			if value > 0 {
				return value, nil
			}
		case "MemFree:":
			memFree = value
		}
	}

	if memFree > 0 {
		return memFree, nil
	}

	return 0, fmt.Errorf("neither MemAvailable nor MemFree found in /proc/meminfo")
}
