// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// CacheRoot retains the directory accepted at configuration time. Cache I/O must
// not resolve the configured pathname again, including during eviction and Stop.
type CacheRoot struct {
	root *os.Root
	path string
}

const cacheModeMask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// OpenCacheRoot rejects links and directories writable by another user. Sticky
// shared ancestors such as /tmp are allowed, but only the owner may write the
// cache directory itself. Missing directories are created only when create is true.
func OpenCacheRoot(path string, create bool) (*CacheRoot, error) {
	if path == "" {
		return nil, syscall.EINVAL
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if path == "/" {
		return nil, fmt.Errorf("cache cannot be the filesystem root: %w", syscall.EINVAL)
	}

	parent, err := os.OpenRoot("/")
	if err != nil {
		return nil, err
	}
	defer func() {
		if parent != nil {
			_ = parent.Close()
		}
	}()

	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		info, err := parent.Lstat(part)
		if os.IsNotExist(err) && create {
			mode := os.FileMode(0755)
			if i == len(parts)-1 {
				mode = 0700
			}
			if err = parent.Mkdir(part, mode); err != nil && !os.IsExist(err) {
				return nil, err
			}
			info, err = parent.Lstat(part)
		}
		if err != nil {
			return nil, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
			(stat.Uid != 0 && stat.Uid != uint32(os.Geteuid())) ||
			(info.Mode().Perm()&0022 != 0 && (i == len(parts)-1 || info.Mode()&os.ModeSticky == 0)) ||
			(i == len(parts)-1 && stat.Uid != uint32(os.Geteuid())) {
			return nil, fmt.Errorf("unsafe cache directory %q: %w", path, fs.ErrPermission)
		}

		next, err := parent.OpenRoot(part)
		if err != nil {
			return nil, err
		}
		opened, statErr := next.Stat(".")
		current, currentErr := parent.Lstat(part)
		if statErr != nil || currentErr != nil || !os.SameFile(info, opened) ||
			!os.SameFile(info, current) || current.Mode()&os.ModeSymlink != 0 {
			_ = next.Close()
			return nil, fmt.Errorf("cache directory changed while opening %q: %w", path, fs.ErrPermission)
		}
		_ = parent.Close()
		parent = next
	}

	root := parent
	parent = nil
	return &CacheRoot{root: root, path: path}, nil
}

func (r *CacheRoot) Close() error {
	return r.root.Close()
}

func (r *CacheRoot) localName(path string) (string, error) {
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(r.path, path)
		if err != nil {
			return "", err
		}
	}
	if path == "" {
		path = "."
	}
	if !filepath.IsLocal(path) {
		return "", syscall.EINVAL
	}
	path = filepath.Clean(path)
	// os.Root is the race-safe containment boundary; this additional check
	// rejects pre-existing links even when their targets remain inside the root.
	prefix := ""
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, err := r.root.Lstat(prefix)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", syscall.ELOOP
		}
	}
	return path, nil
}

func (r *CacheRoot) OpenFile(path string, flag int, mode os.FileMode) (*os.File, error) {
	name, err := r.localName(path)
	if err != nil {
		return nil, err
	}
	// Match os.OpenFile: FUSE create modes may also carry native file-type bits.
	return r.root.OpenFile(name, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode&cacheModeMask)
}

func (r *CacheRoot) Open(path string) (*os.File, error) {
	return r.OpenFile(path, os.O_RDONLY, 0)
}

func (r *CacheRoot) Stat(path string) (os.FileInfo, error) {
	name, err := r.localName(path)
	if err != nil {
		return nil, err
	}
	return r.root.Lstat(name)
}

func (r *CacheRoot) ReadDir(path string) ([]os.DirEntry, error) {
	f, err := r.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return entries, err
}

func (r *CacheRoot) MkdirAll(path string, mode os.FileMode) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	return r.root.MkdirAll(name, mode&cacheModeMask)
}

func (r *CacheRoot) Remove(path string) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	if name == "." {
		return syscall.EINVAL
	}
	err = r.root.Remove(name)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (r *CacheRoot) RemoveAll(path string) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	if name == "." {
		return syscall.EINVAL
	}
	return r.root.RemoveAll(name)
}

func (r *CacheRoot) Rename(oldPath, newPath string) error {
	oldName, err := r.localName(oldPath)
	if err != nil {
		return err
	}
	newName, err := r.localName(newPath)
	if err != nil {
		return err
	}
	if oldName == "." || newName == "." {
		return syscall.EINVAL
	}
	return r.root.Rename(oldName, newName)
}

func (r *CacheRoot) Chmod(path string, mode os.FileMode) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	return r.root.Chmod(name, mode&cacheModeMask)
}

func (r *CacheRoot) Chown(path string, uid, gid int) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	return r.root.Chown(name, uid, gid)
}

func (r *CacheRoot) Chtimes(path string, atime, mtime time.Time) error {
	name, err := r.localName(path)
	if err != nil {
		return err
	}
	return r.root.Chtimes(name, atime, mtime)
}

func (r *CacheRoot) Truncate(path string, size int64) error {
	f, err := r.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Truncate(size)
}

// Cleanup removes children of the retained directory, never of a replacement at
// its former pathname. RemoveAll removes links themselves, not their targets.
func (r *CacheRoot) Cleanup() error {
	entries, err := r.ReadDir(".")
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		result = errors.Join(result, r.root.RemoveAll(entry.Name()))
	}
	return result
}
