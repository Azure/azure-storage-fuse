// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"golang.org/x/sys/unix"
)

// localStore holds the local copies of cached files. Its methods take object names, which are paths
// relative to the cache directory that validateObjectName accepted, so no other code builds the paths
// of cached files.
type localStore struct {
	dir     string // cache directory
	root    *os.Root
	dirPerm fs.FileMode // mode of the parent directories that createFile adds
}

func (s *localStore) usage() (float64, error) {
	return common.CacheRootUsage(s.root)
}

// path returns the local path of the named file.
func (s *localStore) path(name string) string {
	return filepath.Join(s.dir, name)
}

func (s *localStore) stat(name string) (fs.FileInfo, error) {
	if name == "" {
		name = "."
	}
	f, err := s.openFile(name, unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

func (s *localStore) lstat(name string) (fs.FileInfo, error) {
	return s.stat(name)
}

func (s *localStore) readDir(name string) ([]fs.DirEntry, error) {
	name = strings.TrimSuffix(name, "/")
	if name == "" {
		name = "."
	}
	f, err := s.openFile(name, unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

// walk is filepath.WalkDir for the named directory, except that fn gets object names instead of paths.
func (s *localStore) walk(name string, fn fs.WalkDirFunc) error {
	return fs.WalkDir(s.root.FS(), name, fn)
}

func (s *localStore) openFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return common.OpenCacheFile(s.root, name, flag, perm)
}

// createFile is openFile for a file whose parent directories may not exist yet: it creates them first.
func (s *localStore) createFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
		return nil, fs.ErrInvalid
	}
	if err := common.MakeCacheDirs(s.root, filepath.Dir(name), s.dirPerm); err != nil {
		return nil, err
	}
	return s.openFile(name, flag, perm)
}

// openForUpload opens the named file's local copy for an upload to read. If the copy has no read permission, it adds
// read permission, and returns restoreMode, which puts back the mode that the copy had; otherwise restoreMode is nil.
// Keeping read permission until the upload is done preserves reads on NFS and the final ctime update at upload
// completion. cached must stay open until restoreMode runs, which changes the mode through it without resolving the
// path again. The mode changes only if cached is the file at the path, which may not be the case after a rename.
func (s *localStore) openForUpload(name string, cached *os.File) (*os.File, func() error, error) {
	return s.openForUploadWith(name, cached, func(string) (*os.File, error) {
		return s.openFile(name, os.O_RDONLY, 0)
	})
}

func (s *localStore) openForUploadWith(name string, cached *os.File, open func(string) (*os.File, error)) (*os.File, func() error, error) {
	path := s.path(name)
	f, err := open(path)
	if err == nil {
		return f, nil, nil
	}
	if !errors.Is(err, fs.ErrPermission) {
		return nil, nil, err
	}

	info, statErr := cached.Stat()
	if statErr != nil {
		return nil, nil, statErr
	}
	// The handle's file may have been renamed, and its name reused, since the handle was opened.
	if pathInfo, statErr := s.stat(name); statErr != nil || !os.SameFile(info, pathInfo) {
		return nil, nil, err
	}
	if chmodErr := cached.Chmod(info.Mode() | 0444); chmodErr != nil {
		return nil, nil, chmodErr
	}
	log.Info("localStore::openForUpload : read mode added to file %s", name)

	restoreMode := func() error {
		chmodErr := cached.Chmod(info.Mode())
		if chmodErr != nil {
			log.Err("localStore::openForUpload : failed to remove read mode from file %s [%s]", name, chmodErr.Error())
		}
		return chmodErr
	}
	f, err = open(path)
	if err != nil {
		if restoreErr := restoreMode(); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
		return nil, nil, err
	}
	return f, restoreMode, nil
}

func (s *localStore) chmod(name string, mode fs.FileMode) error {
	return s.withMetadataFile(name, func(path string) error { return os.Chmod(path, mode) })
}

func (s *localStore) chown(name string, uid, gid int) error {
	return s.withMetadataFile(name, func(path string) error { return os.Chown(path, uid, gid) })
}

func (s *localStore) chtimes(name string, atime, mtime time.Time) error {
	return s.withMetadataFile(name, func(path string) error { return os.Chtimes(path, atime, mtime) })
}

func (s *localStore) withMetadataFile(name string, fn func(string) error) error {
	f, err := s.openFile(name, unix.O_PATH, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// O_PATH pins the inode even if its pathname changes and works on files
	// without read permission.
	return fn(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}

func (s *localStore) truncate(name string, size int64) error {
	f, err := s.openFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

// rename renames the named file's local copy. Like createFile, it creates the parent directories of dst that the cache
// doesn't have yet: file_cache creates a local directory only for the files in it.
func (s *localStore) rename(src, dst string) error {
	if _, err := s.lstat(src); err != nil {
		return err
	}
	if err := common.MakeCacheDirs(s.root, filepath.Dir(dst), s.dirPerm); err != nil {
		return err
	}
	return common.RenameCacheEntry(s.root, src, dst)
}

// remove deletes the named file or empty directory.
func (s *localStore) remove(name string) error {
	return common.RemoveCacheEntry(s.root, name)
}

// deleteFile deletes the named file without changing permissions. A missing file counts as deleted.
func (s *localStore) deleteFile(name string) error {
	path := s.path(name)
	log.Debug("localStore::deleteFile : attempting to delete %s", path)

	err := s.remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		log.Debug("localStore::deleteFile : %s does not exist in local cache", path)
		return nil
	}

	if err != nil {
		log.Err("localStore::deleteFile : Failed to delete local file %s [%v]", path, err.Error())
		return err
	}

	return nil
}
