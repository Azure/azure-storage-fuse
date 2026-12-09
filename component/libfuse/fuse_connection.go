// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// fuseConnectionsDir is where the kernel's fusectl filesystem lists the FUSE connections.
const fuseConnectionsDir = "/sys/fs/fuse/connections"

// fuseConnection is the FUSE connection of a mount, which the kernel keeps until the last reference
// to the filesystem goes away, see openFuseConnection.
type fuseConnection interface {
	// state reports whether the connection still exists, and how many of its requests wait for a
	// reply, including those that the FUSE loop hasn't read yet.
	state() (alive bool, waiting int)
	// mounted reports whether the filesystem of the connection is still mounted, on top, at the path
	// that the connection was opened for.
	mounted() bool
	// abort ends the connection: requests waiting for a reply fail, and the FUSE loop exits once the
	// callbacks in flight finish. It does nothing once the connection has ended.
	abort() error
	close()
}

type fusectlConnection struct {
	dir       *os.Root // the fusectl directory of the connection
	abortFile *os.File
	path      string
	dev       uint64
}

// openFuseConnection opens the fusectl directory of the FUSE connection mounted at mountPath. fusectl
// names the directory of a connection after its device number, which a later mount can reuse once
// the connection has ended, so the directory must be opened while the filesystem is still mounted:
// files opened through it then belong to this connection, or don't exist once it has ended.
func openFuseConnection(mountPath string) (fuseConnection, error) {
	path, err := filepath.Abs(mountPath)
	if err != nil {
		return nil, err
	}
	// mountinfo shows the path without symlinks. Resolving the mountpoint itself would look it up in
	// the FUSE filesystem.
	if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(parent, filepath.Base(path))
	}

	dev, err := mountedDevice(path)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(filepath.Join(fuseConnectionsDir, strconv.FormatUint(dev, 10)))
	if err != nil {
		return nil, err
	}
	abort, err := dir.OpenFile("abort", os.O_WRONLY, 0)
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return &fusectlConnection{dir: dir, abortFile: abort, path: path, dev: dev}, nil
}

func (c *fusectlConnection) state() (bool, int) {
	// The file can be read only once, as fusectl doesn't support seeking, and reads as empty once the
	// connection has ended. A new file can't be opened in the directory then.
	f, err := c.dir.Open("waiting")
	if err != nil {
		return false, 0
	}
	defer f.Close()
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	if n == 0 {
		return false, 0
	}
	waiting, _ := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	return true, waiting
}

func (c *fusectlConnection) mounted() bool {
	// A device number can't belong to another mount while the connection exists.
	dev, err := mountedDevice(c.path)
	return err == nil && dev == c.dev
}

func (c *fusectlConnection) abort() error {
	_, err := c.abortFile.Write([]byte("1"))
	return err
}

func (c *fusectlConnection) close() {
	_ = c.abortFile.Close()
	_ = c.dir.Close()
}

// mountedDevice returns the device number of the filesystem mounted on top at path, see mountDevice.
func mountedDevice(path string) (uint64, error) {
	mountinfo, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return 0, err
	}
	defer mountinfo.Close()
	return mountDevice(mountinfo, path)
}

// mountDevice returns the device number of the filesystem mounted at mountPath in the kernel's
// encoding, major<<20 | minor, which fusectl names connections after. mountinfo is in the format of
// /proc/self/mountinfo; of several mounts at mountPath, the last one is on top.
func mountDevice(mountinfo io.Reader, mountPath string) (uint64, error) {
	var dev uint64
	found := false
	scanner := bufio.NewScanner(mountinfo)
	for scanner.Scan() {
		// ID, parent ID, major:minor, root, mountpoint, ...
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 || unescapeMountinfo(fields[4]) != mountPath {
			continue
		}
		var major, minor uint64
		if _, err := fmt.Sscanf(fields[2], "%d:%d", &major, &minor); err != nil {
			return 0, fmt.Errorf("invalid device %q of %s in mountinfo", fields[2], mountPath)
		}
		dev = major<<20 | minor
		found = true
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("%s is not mounted", mountPath)
	}
	return dev, nil
}

// unescapeMountinfo undoes the octal escapes, such as \040 for a space, of a path in mountinfo.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if c, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(c))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
