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

// fuseConnection is the FUSE connection of a mount, which the kernel keeps until the last mount of
// the filesystem goes away, see openFuseConnection.
type fuseConnection interface {
	// alive reports whether the connection still exists. It must be called at most once.
	alive() bool
	// abort ends the connection, so that the FUSE loop exits once the callbacks in flight finish.
	// It does nothing once the connection has ended.
	abort() error
	close()
}

type fusectlConnection struct {
	waitingFile *os.File
	abortFile   *os.File
}

// openFuseConnection opens the fusectl files of the FUSE connection mounted at mountPath. fusectl
// names the directory of a connection after its device number, which a later mount can reuse once
// the connection has ended, so the files must be opened while the filesystem is still mounted: an
// open file stays with the connection it was opened for, and does nothing once it has ended.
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

	mountinfo, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer mountinfo.Close()
	dev, err := mountDevice(mountinfo, path)
	if err != nil {
		return nil, err
	}

	dir := filepath.Join(fuseConnectionsDir, strconv.FormatUint(dev, 10))
	waiting, err := os.Open(filepath.Join(dir, "waiting"))
	if err != nil {
		return nil, err
	}
	abort, err := os.OpenFile(filepath.Join(dir, "abort"), os.O_WRONLY, 0)
	if err != nil {
		_ = waiting.Close()
		return nil, err
	}
	return &fusectlConnection{waitingFile: waiting, abortFile: abort}, nil
}

func (c *fusectlConnection) alive() bool {
	// The file holds the number of requests waiting for a reply, and is empty once the connection
	// has ended. It can't be reread: fusectl doesn't support seeking.
	buf := make([]byte, 32)
	n, _ := c.waitingFile.Read(buf)
	return n > 0
}

func (c *fusectlConnection) abort() error {
	_, err := c.abortFile.Write([]byte("1"))
	return err
}

func (c *fusectlConnection) close() {
	_ = c.waitingFile.Close()
	_ = c.abortFile.Close()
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
