// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

// localStore holds the local copies of cached files. Its methods take object names, which are paths
// relative to the cache directory that validateObjectName accepted, so no other code builds the paths
// of cached files.
type localStore struct {
	dir     string      // cache directory
	dirPerm fs.FileMode // mode of the parent directories that createFile adds
}

// path returns the local path of the named file.
func (s *localStore) path(name string) string {
	return filepath.Join(s.dir, name)
}

func (s *localStore) stat(name string) (fs.FileInfo, error) {
	return os.Stat(s.path(name))
}

func (s *localStore) lstat(name string) (fs.FileInfo, error) {
	return os.Lstat(s.path(name))
}

func (s *localStore) readDir(name string) ([]fs.DirEntry, error) {
	return os.ReadDir(s.path(name))
}

// walk is filepath.WalkDir for the named directory, except that fn gets object names instead of paths.
func (s *localStore) walk(name string, fn fs.WalkDirFunc) error {
	root := s.path(name)
	if name == "" {
		root += string(filepath.Separator) // so that WalkDir follows a cache directory that is a symlink
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(s.dir, path)
		if relErr != nil {
			return relErr
		}
		return fn(rel, d, err)
	})
}

func (s *localStore) openFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(s.path(name), flag, perm)
}

// createFile is openFile for a file whose parent directories may not exist yet: it creates them first.
func (s *localStore) createFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	if err := s.makeParentDirs(name); err != nil {
		return nil, err
	}
	return os.OpenFile(s.path(name), flag, perm)
}

// makeParentDirs creates the parent directories of the named file's local copy that the cache doesn't have yet:
// file_cache creates a local directory only for the files in it.
func (s *localStore) makeParentDirs(name string) error {
	return os.MkdirAll(filepath.Dir(s.path(name)), s.dirPerm)
}

// openForUpload opens the named file's local copy for an upload to read. If the copy has no read permission, it adds
// read permission, and returns restoreMode, which puts back the mode that the copy had; otherwise restoreMode is nil.
// Keeping read permission until the upload is done preserves reads on NFS and the final ctime update at upload
// completion. cached must stay open until restoreMode runs, which changes the mode through it without resolving the
// path again. The mode changes only if cached is the file at the path, which may not be the case after a rename.
func (s *localStore) openForUpload(name string, cached *os.File) (*os.File, func() error, error) {
	return s.openForUploadWith(name, cached, os.Open)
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
	if pathInfo, statErr := os.Stat(path); statErr != nil || !os.SameFile(info, pathInfo) {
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
	return os.Chmod(s.path(name), mode)
}

func (s *localStore) chown(name string, uid, gid int) error {
	return os.Chown(s.path(name), uid, gid)
}

func (s *localStore) chtimes(name string, atime, mtime time.Time) error {
	return os.Chtimes(s.path(name), atime, mtime)
}

func (s *localStore) truncate(name string, size int64) error {
	return os.Truncate(s.path(name), size)
}

// rename renames the named file's local copy. Like createFile, it creates the parent directories of dst that the cache
// doesn't have yet.
func (s *localStore) rename(src, dst string) error {
	srcPath := s.path(src)
	if _, err := os.Lstat(srcPath); err != nil {
		return err
	}
	if err := s.makeParentDirs(dst); err != nil {
		return err
	}
	return os.Rename(srcPath, s.path(dst))
}

// remove deletes the named file or empty directory.
func (s *localStore) remove(name string) error {
	return os.Remove(s.path(name))
}

// deleteFile deletes the named file without changing permissions. A missing file counts as deleted.
func (s *localStore) deleteFile(name string) error {
	path := s.path(name)
	log.Debug("localStore::deleteFile : attempting to delete %s", path)

	err := os.Remove(path)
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
