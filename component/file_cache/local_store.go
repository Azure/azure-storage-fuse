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
	return filepath.WalkDir(s.path(name), func(path string, d fs.DirEntry, err error) error {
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
	path := s.path(name)
	if err := os.MkdirAll(filepath.Dir(path), s.dirPerm); err != nil {
		return nil, err
	}
	return os.OpenFile(path, flag, perm)
}

// openForUpload keeps temporary read permission until the returned cleanup runs after upload.
// This preserves reads on NFS and the final ctime update at upload completion.
func (s *localStore) openForUpload(name string) (*os.File, func(), error) {
	return s.openForUploadWith(name, os.Open)
}

func (s *localStore) openForUploadWith(name string, open func(string) (*os.File, error)) (*os.File, func(), error) {
	path := s.path(name)
	f, err := open(path)
	if err == nil {
		return f, func() { _ = f.Close() }, nil
	}
	if !errors.Is(err, fs.ErrPermission) {
		return nil, nil, err
	}

	info, statErr := os.Stat(path)
	if statErr != nil {
		return nil, nil, statErr
	}
	if chmodErr := os.Chmod(path, info.Mode()|0444); chmodErr != nil {
		return nil, nil, chmodErr
	}
	log.Info("localStore::openForUpload : read mode added to file %s", name)

	restoreMode := func() {
		if chmodErr := os.Chmod(path, info.Mode()); chmodErr != nil {
			log.Err("localStore::openForUpload : failed to remove read mode from file %s [%s]", name, chmodErr.Error())
		}
	}
	f, err = open(path)
	if err != nil {
		restoreMode()
		return nil, nil, err
	}
	return f, func() {
		_ = f.Close()
		restoreMode()
	}, nil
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

func (s *localStore) rename(src, dst string) error {
	return os.Rename(s.path(src), s.path(dst))
}

// remove deletes the named file or empty directory.
func (s *localStore) remove(name string) error {
	return os.Remove(s.path(name))
}

// deleteFile deletes the named file. A missing file counts as deleted. If deleting fails with a
// permission error, deleteFile sets the file's mode to 0666 and tries again.
func (s *localStore) deleteFile(name string) error {
	path := s.path(name)
	log.Debug("localStore::deleteFile : attempting to delete %s", path)

	err := os.Remove(path)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		// File is not having delete permissions so change the mode and retry deletion
		log.Warn("localStore::deleteFile : failed to delete %s due to permission", path)

		err = os.Chmod(path, os.FileMode(0666))
		if err != nil {
			log.Err("localStore::deleteFile : %s failed to reset permissions", path)
			return err
		}

		err = os.Remove(path)
	} else if err != nil && errors.Is(err, fs.ErrNotExist) {
		log.Debug("localStore::deleteFile : %s does not exist in local cache", path)
		return nil
	}

	if err != nil {
		log.Err("localStore::deleteFile : Failed to delete local file %s [%v]", path, err.Error())
		return err
	}

	return nil
}
