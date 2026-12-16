// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ExpandCachePath validates environment references before normalizing the cache path.
func ExpandCachePath(path string) (string, error) {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = home + path[1:]
	}
	// NUL cannot occur in an environment value or a valid path, so it can
	// mark empty substitutions until we've checked the expanded boundaries.
	const empty = "\x00"
	if strings.Contains(path, empty) {
		return "", fmt.Errorf("cache path contains NUL: %w", fs.ErrInvalid)
	}
	// os.Expand silently discards empty or unterminated braced references.
	for i := 0; i+1 < len(path); i++ {
		if path[i] != '$' {
			continue
		}
		switch path[i+1] {
		case '{':
			end := strings.IndexByte(path[i+2:], '}')
			if end <= 0 {
				return "", fmt.Errorf("cache path contains an empty or unterminated environment reference: %w", fs.ErrInvalid)
			}
			i += end + 2
		case '$':
			i++
		}
	}
	var unset string
	var emptyKeys []string
	expanded := os.Expand(path, func(key string) string {
		if azureSpecialContainers[key] {
			return "$" + key
		}
		value, ok := os.LookupEnv(key)
		if !ok && unset == "" {
			unset = key
		}
		if ok && value == "" {
			emptyKeys = append(emptyKeys, key)
			return empty
		}
		return value
	})
	if unset != "" {
		return "", fmt.Errorf("cache path environment variable %q is unset: %w", unset, fs.ErrInvalid)
	}
	path = strings.ReplaceAll(expanded, empty, "")
	if len(emptyKeys) != 0 {
		if !filepath.IsAbs(expanded) && filepath.IsAbs(path) {
			return "", fmt.Errorf("empty cache path environment variable %q would make a relative path absolute: %w", emptyKeys[0], fs.ErrInvalid)
		}
		var emptyLeaf string
		for part := range strings.SplitSeq(expanded, "/") {
			count := strings.Count(part, empty)
			switch strings.ReplaceAll(part, empty, "") {
			case "", ".":
				if count != 0 {
					emptyLeaf = emptyKeys[0]
				}
			default:
				emptyLeaf = ""
			}
			emptyKeys = emptyKeys[count:]
		}
		if emptyLeaf != "" {
			return "", fmt.Errorf("empty cache path environment variable %q would remove the cache directory name: %w", emptyLeaf, fs.ErrInvalid)
		}
	}
	if path == "" {
		return "", fmt.Errorf("cache path is empty: %w", fs.ErrInvalid)
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == ".." {
			return "", fmt.Errorf("cache path %q contains a parent reference: %w", path, fs.ErrInvalid)
		}
	}
	return filepath.Abs(path)
}

// OpenCacheRoot opens a dedicated cache directory without following symlinks,
// including in its ancestors. When create is true, missing directories are
// created relative to the already-open parent.
func OpenCacheRoot(path string, create bool) (*os.Root, error) {
	return openCacheRoot(path, create, false)
}

// OpenPrivateCacheRoot additionally requires a cache root inaccessible to group and other users.
func OpenPrivateCacheRoot(path string, create bool) (*os.Root, error) {
	return openCacheRoot(path, create, true)
}

func openCacheRoot(path string, create, private bool) (*os.Root, error) {
	if path == "" {
		return nil, fs.ErrInvalid
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if abs == "/" {
		return nil, fmt.Errorf("the filesystem root is not a cache directory: %w", fs.ErrInvalid)
	}
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	parts := strings.Split(strings.TrimPrefix(abs, "/"), "/")
	for i, part := range parts {
		next, err := unix.Openat(fd, part, flags, 0)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err = unix.Mkdirat(fd, part, 0700); err == nil || errors.Is(err, fs.ErrExist) {
				next, err = unix.Openat(fd, part, flags, 0)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("open cache path %q at %q: %w", abs, part, err)
		}
		_ = unix.Close(fd)
		fd = next

		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return nil, fmt.Errorf("inspect cache path %q at %q: %w", abs, part, err)
		}
		uid := uint32(os.Geteuid())
		if private && i == len(parts)-1 && (st.Uid != uid || st.Mode&0077 != 0) {
			return nil, fmt.Errorf("cache directory %q is not private; use a fresh directory owned by the BlobFuse2 account with mode 0700: %w", abs, fs.ErrPermission)
		}
		// A sticky ancestor such as /tmp is safe only when its owner and
		// the next directory's owner are trusted. The cache itself must
		// not be writable by other users, even with the sticky bit.
		unsafe := st.Uid != uid && st.Uid != 0 ||
			st.Mode&0022 != 0 && (i == len(parts)-1 || st.Mode&unix.S_ISVTX == 0)
		if i == len(parts)-1 {
			unsafe = unsafe || st.Uid != uid
		}
		if unsafe {
			return nil, fmt.Errorf("unsafe owner or permissions on cache path %q at %q: %w", abs, part, fs.ErrPermission)
		}
	}

	// Bind os.Root to the directory we inspected, not to the configured path.
	root, err := os.OpenRoot("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return nil, fmt.Errorf("pin cache directory %q: %w", abs, err)
	}
	pinned, pinErr := root.Stat(".")
	current, pathErr := os.Lstat(abs)
	if pinErr != nil || pathErr != nil || !os.SameFile(pinned, current) {
		return nil, errors.Join(fmt.Errorf("cache directory changed while opening %q", abs), pinErr, pathErr, root.Close())
	}
	return root, nil
}

// CleanCacheRoot removes children of an open cache directory without resolving
// its configured path again. The caller retains ownership of root.
func CleanCacheRoot(root *os.Root) error {
	// Enumerate only the immediate children so recursive removal leaves the
	// cache directory itself in place.
	entries, err := fs.ReadDir(root.FS(), ".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the pinned directory itself has already been removed
	}
	if err != nil {
		return fmt.Errorf("list cache directory: %w", err)
	}
	var result error
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil {
			result = errors.Join(result, fmt.Errorf("remove cache entry %q: %w", entry.Name(), err))
		}
	}
	return result
}

// MakeCacheDirs creates missing cache directories without following symlinks.
func MakeCacheDirs(root *os.Root, name string, perm fs.FileMode) error {
	fd, err := openCacheDir(root, name, perm)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// RemoveCacheEntry unlinks an entry without following a symlink in its parent.
// If the leaf is a symlink, only the link itself can be removed.
func RemoveCacheEntry(root *os.Root, name string) error {
	fd, leaf, err := openCacheParent(root, name)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	err = unix.Unlinkat(fd, leaf, 0)
	if errors.Is(err, unix.EISDIR) {
		err = unix.Unlinkat(fd, leaf, unix.AT_REMOVEDIR)
	}
	if err != nil {
		return &fs.PathError{Op: "remove cache entry", Path: name, Err: err}
	}
	return nil
}

// RenameCacheEntry renames an entry between confined parent directories.
func RenameCacheEntry(root *os.Root, src, dst string) error {
	srcFD, srcName, err := openCacheParent(root, src)
	if err != nil {
		return err
	}
	defer unix.Close(srcFD)
	dstFD, dstName, err := openCacheParent(root, dst)
	if err != nil {
		return err
	}
	defer unix.Close(dstFD)
	for _, entry := range []struct {
		fd   int
		name string
	}{{srcFD, srcName}, {dstFD, dstName}} {
		var st unix.Stat_t
		err := unix.Fstatat(entry.fd, entry.name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fs.ErrPermission
		}
		if err != nil && (entry.fd == srcFD || !errors.Is(err, fs.ErrNotExist)) {
			return err
		}
	}
	return unix.Renameat(srcFD, srcName, dstFD, dstName)
}

func openCacheParent(root *os.Root, name string) (int, string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
		return -1, "", &fs.PathError{Op: "open cache parent", Path: name, Err: fs.ErrInvalid}
	}
	dir, err := openCacheDir(root, filepath.Dir(name), 0)
	return dir, filepath.Base(name), err
}

func openCacheDir(root *os.Root, name string, createMode fs.FileMode) (int, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return -1, &fs.PathError{Op: "open cache directory", Path: name, Err: fs.ErrInvalid}
	}
	dir, err := root.Open(".")
	if err != nil {
		return -1, err
	}
	defer dir.Close()
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(int(dir.Fd()), ".", flags, 0)
	if err != nil {
		return -1, err
	}
	if name == "." {
		return fd, nil
	}
	for _, part := range strings.Split(name, "/") {
		next, err := unix.Openat(fd, part, flags, 0)
		if createMode != 0 && errors.Is(err, fs.ErrNotExist) {
			if err = unix.Mkdirat(fd, part, uint32(createMode.Perm()&^0022)); err == nil || errors.Is(err, fs.ErrExist) {
				next, err = unix.Openat(fd, part, flags, 0)
			}
		}
		_ = unix.Close(fd)
		if err != nil {
			return -1, &fs.PathError{Op: "open cache directory", Path: name, Err: err}
		}
		fd = next
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err == nil && (st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0) {
			err = fs.ErrPermission
		}
		if err != nil {
			_ = unix.Close(fd)
			return -1, &fs.PathError{Op: "validate cache directory", Path: name, Err: err}
		}
	}
	return fd, nil
}

// OpenCacheFile opens a cache entry without following a symlink in any
// component. The directory descriptor keeps the lookup relative to root.
func OpenCacheFile(root *os.Root, name string, flags int, perm fs.FileMode) (*os.File, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return nil, &fs.PathError{Op: "open cache entry", Path: name, Err: fs.ErrInvalid}
	}
	dir, err := openCacheDir(root, filepath.Dir(name), 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)

	leaf := filepath.Base(name)
	if flags&unix.O_CREAT != 0 {
		fd, err := unix.Openat(dir, leaf, flags|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm.Perm()))
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if flags&unix.O_EXCL != 0 || !errors.Is(err, fs.ErrExist) {
			return nil, &fs.PathError{Op: "create cache entry", Path: name, Err: err}
		}
	}

	// O_PATH lets us validate the inode before opening it for I/O, so
	// neither truncation nor an unexpected special file can act first.
	fd, err := unix.Openat(dir, leaf, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open cache entry", Path: name, Err: err}
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil {
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			if st.Nlink != 1 {
				err = fs.ErrPermission
			}
		case unix.S_IFDIR:
			if flags&(unix.O_DIRECTORY|unix.O_PATH) == 0 {
				err = unix.EISDIR
			} else if st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
				err = fs.ErrPermission
			}
		default:
			err = fs.ErrPermission
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "validate cache entry", Path: name, Err: err}
	}
	if flags&unix.O_PATH != 0 {
		return os.NewFile(uintptr(fd), name), nil
	}
	defer unix.Close(fd)
	fd, err = unix.Open("/proc/self/fd/"+strconv.Itoa(fd), (flags&^(unix.O_NOFOLLOW|unix.O_CREAT|unix.O_EXCL))|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open validated cache entry", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// CacheDirEmpty reports whether a pinned cache root has children.
func CacheDirEmpty(root *os.Root) (bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
}

// CacheRootStatFS measures the filesystem of the pinned directory.
func CacheRootStatFS(root *os.Root) (syscall.Statfs_t, error) {
	var stat syscall.Statfs_t
	dir, err := root.Open(".")
	if err != nil {
		return stat, err
	}
	defer dir.Close()
	err = syscall.Fstatfs(int(dir.Fd()), &stat)
	return stat, err
}

// CacheRootUsage runs the existing disk usage measurement on the pinned cache.
func CacheRootUsage(root *os.Root) (float64, error) {
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	return GetUsage(fmt.Sprintf("/proc/%d/fd/%d/.", os.Getpid(), dir.Fd()))
}
