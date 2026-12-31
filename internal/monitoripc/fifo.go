// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package monitoripc

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	Version      = "1"
	pollFIFO     = "poll"
	transferFIFO = "transfer"
	dirFlags     = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

type Server struct {
	parent, dir int
	name        string
	Poll        *os.File
}

// endpointName binds a PID to its process lifetime so a stale directory is not reused.
func endpointName(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid monitor PID: %d", pid)
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	// The command in field 2 is parenthesized and may contain spaces and ')' characters.
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return "", fmt.Errorf("invalid process stat for PID %d", pid)
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) <= 19 {
		return "", fmt.Errorf("invalid process stat for PID %d", pid)
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid start time for PID %d: %w", pid, err)
	}
	return fmt.Sprintf("blobfuse2-monitor-%d-%d", pid, start), nil
}

func validateDirectory(fd int, uid uint32, mode uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != uid || st.Mode&07777 != mode {
		return fmt.Errorf("unexpected IPC directory owner or permissions")
	}
	return nil
}

func openPrivateAt(parent int, name string) (int, error) {
	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return -1, err
	}
	if err := validateDirectory(fd, uint32(os.Geteuid()), 0700); err != nil {
		return -1, errors.Join(err, unix.Close(fd))
	}
	return fd, nil
}

// Background mounts can outlive login sessions; /run/user/<uid> cannot.
func openIPCParent(create bool) (int, error) {
	tmp, err := unix.Open("/tmp", dirFlags, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(tmp)

	var st unix.Stat_t
	if err := unix.Fstat(tmp, &st); err != nil {
		return -1, err
	}
	if st.Uid != 0 || st.Mode&unix.S_ISVTX == 0 {
		return -1, fmt.Errorf("monitor IPC requires root-owned sticky /tmp")
	}
	name := "blobfuse2-monitor-" + strconv.Itoa(os.Geteuid())
	if create {
		if err := unix.Mkdirat(tmp, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, err
		}
	}
	return openPrivateAt(tmp, name)
}

func Create(pid int) (*Server, error) {
	name, err := endpointName(pid)
	if err != nil {
		return nil, err
	}
	parent, err := openIPCParent(true)
	if err != nil {
		return nil, fmt.Errorf("open IPC parent: %w", err)
	}
	server, err := createAt(parent, name)
	if err != nil {
		return nil, errors.Join(err, unix.Close(parent))
	}
	return server, nil
}

func createAt(parent int, name string) (*Server, error) {
	if err := unix.Mkdirat(parent, name, 0700); err != nil {
		return nil, fmt.Errorf("create IPC directory: %w", err)
	}
	dir, err := openPrivateAt(parent, name)
	if err != nil {
		return nil, errors.Join(err, unix.Unlinkat(parent, name, unix.AT_REMOVEDIR))
	}

	var created []string
	abort := func(err error) (*Server, error) {
		for _, fifo := range created {
			err = errors.Join(err, unix.Unlinkat(dir, fifo, 0))
		}
		return nil, errors.Join(err, unix.Close(dir), unix.Unlinkat(parent, name, unix.AT_REMOVEDIR))
	}
	for _, fifo := range []string{pollFIFO, transferFIFO} {
		if err := unix.Mkfifoat(dir, fifo, 0600); err != nil {
			return abort(fmt.Errorf("create %s FIFO: %w", fifo, err))
		}
		created = append(created, fifo)
	}
	// Keep the read side alive across monitor disconnects without waiting for a writer.
	poll, err := openFIFO(dir, pollFIFO, unix.O_RDWR)
	if err != nil {
		return abort(err)
	}
	return &Server{parent: parent, dir: dir, name: name, Poll: poll}, nil
}

func validateFIFO(name string, st *unix.Stat_t, uid uint32) error {
	if st.Uid != uid || st.Mode != unix.S_IFIFO|0600 {
		return fmt.Errorf("%s is not an owner-only FIFO owned by the current user", name)
	}
	return nil
}

func openFIFO(dir int, name string, flags int) (*os.File, error) {
	uid := uint32(os.Geteuid())
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if err := validateFIFO(name, &st, uid); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(dir, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, errors.Join(err, unix.Close(fd))
	}
	if err := validateFIFO(name, &st, uid); err != nil {
		return nil, errors.Join(err, unix.Close(fd))
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Send opens the reply FIFO only while a monitor is listening. Callers serialize sends.
func (s *Server) Send(message []byte) (err error) {
	f, err := openFIFO(s.dir, transferFIFO, unix.O_WRONLY)
	if errors.Is(err, unix.ENXIO) {
		return err
	}
	if err != nil {
		return fmt.Errorf("open transfer FIFO: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := f.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err = f.Write(message)
	return err
}

// Close releases the mount's endpoints. It must not run concurrently with Send.
func (s *Server) Close() error {
	return errors.Join(
		s.Poll.Close(),
		unix.Unlinkat(s.dir, pollFIFO, 0),
		unix.Unlinkat(s.dir, transferFIFO, 0),
		unix.Close(s.dir),
		unix.Unlinkat(s.parent, s.name, unix.AT_REMOVEDIR),
		unix.Close(s.parent),
	)
}

func Connect(pid int) (transfer, poll *os.File, err error) {
	name, err := endpointName(pid)
	if err != nil {
		return nil, nil, err
	}
	parent, err := openIPCParent(false)
	if err != nil {
		return nil, nil, fmt.Errorf("open IPC parent: %w", err)
	}
	defer unix.Close(parent)
	return connectAt(parent, name)
}

func connectAt(parent int, name string) (transfer, poll *os.File, err error) {
	dir, err := openPrivateAt(parent, name)
	if err != nil {
		return nil, nil, err
	}
	defer unix.Close(dir)
	// Keep the reader alive between individual reply writers.
	transfer, err = openFIFO(dir, transferFIFO, unix.O_RDWR)
	if err != nil {
		return nil, nil, err
	}
	poll, err = openFIFO(dir, pollFIFO, unix.O_WRONLY)
	if err != nil {
		return nil, nil, errors.Join(err, transfer.Close())
	}
	return transfer, poll, nil
}
