// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package monitoripc

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"golang.org/x/sys/unix"
)

type fifoTestSuite struct {
	suite.Suite
}

func TestMonitorIPC(t *testing.T) {
	suite.Run(t, new(fifoTestSuite))
}

func (s *fifoTestSuite) openParent(path string) int {
	s.T().Helper()
	fd, err := unix.Open(path, dirFlags, 0)
	s.Require().NoError(err)
	return fd
}

func (s *fifoTestSuite) TestRoundTripReconnectAndCleanup() {
	r := s.Require()
	path := s.T().TempDir()
	server, err := createAt(s.openParent(path), "mount")
	r.NoError(err)
	s.T().Cleanup(func() {
		r.NoError(server.Close())
		r.NoFileExists(filepath.Join(path, "mount", pollFIFO))
		r.NoDirExists(filepath.Join(path, "mount"))
	})

	r.ErrorIs(server.Send([]byte("no monitor")), unix.ENXIO)
	for _, message := range []string{"first", "after restart"} {
		func() {
			transfer, poll, err := connectAt(server.parent, server.name)
			r.NoError(err)
			defer transfer.Close()
			defer poll.Close()

			r.NoError(poll.SetWriteDeadline(time.Now().Add(time.Second)))
			_, err = poll.WriteString("request")
			r.NoError(err)
			r.NoError(server.Poll.SetReadDeadline(time.Now().Add(time.Second)))
			buf := make([]byte, len("request"))
			_, err = io.ReadFull(server.Poll, buf)
			r.NoError(err)
			r.Equal("request", string(buf))

			r.NoError(server.Send([]byte(message)))
			r.NoError(transfer.SetReadDeadline(time.Now().Add(time.Second)))
			buf = make([]byte, len(message))
			_, err = io.ReadFull(transfer, buf)
			r.NoError(err)
			r.Equal(message, string(buf))
		}()
	}
}

func (s *fifoTestSuite) TestRejectUnsafeEndpoints() {
	for _, name := range []string{"regular file", "symlink", "shared FIFO"} {
		s.Run(name, func() {
			r := s.Require()
			path := s.T().TempDir()
			fifo := filepath.Join(path, transferFIFO)
			switch name {
			case "regular file":
				r.NoError(os.WriteFile(fifo, nil, 0600))
			case "symlink":
				target := filepath.Join(path, "other")
				r.NoError(unix.Mkfifo(target, 0600))
				r.NoError(os.Symlink(target, fifo))
			case "shared FIFO":
				r.NoError(unix.Mkfifo(fifo, 0600))
				r.NoError(os.Chmod(fifo, 0666))
			}

			dir := s.openParent(path)
			defer unix.Close(dir)
			f, err := openFIFO(dir, transferFIFO, unix.O_RDWR)
			r.Error(err)
			r.Nil(f)
		})
	}
}

func (s *fifoTestSuite) TestDoesNotReuseExistingDirectory() {
	r := s.Require()
	path := s.T().TempDir()
	r.NoError(os.Mkdir(filepath.Join(path, "mount"), 0755))
	r.NoError(os.Chmod(filepath.Join(path, "mount"), 0755))
	fd := s.openParent(path)
	defer unix.Close(fd)

	_, err := createAt(fd, "mount")
	r.ErrorIs(err, unix.EEXIST)
	_, _, err = connectAt(fd, "mount")
	r.ErrorContains(err, "owner or permissions")
}

func (s *fifoTestSuite) TestRejectWrongOwner() {
	r := s.Require()
	path := s.T().TempDir()
	r.NoError(os.Chmod(path, 0700))
	r.NoError(unix.Mkfifo(filepath.Join(path, pollFIFO), 0600))
	r.NoError(os.Chmod(filepath.Join(path, pollFIFO), 0600))
	dir := s.openParent(path)
	defer unix.Close(dir)

	uid := uint32(os.Geteuid())
	r.NoError(validateDirectory(dir, uid, 0700))
	r.ErrorContains(validateDirectory(dir, uid^1, 0700), "owner or permissions")
	var st unix.Stat_t
	r.NoError(unix.Fstatat(dir, pollFIFO, &st, unix.AT_SYMLINK_NOFOLLOW))
	r.NoError(validateFIFO(pollFIFO, &st, uid))
	r.ErrorContains(validateFIFO(pollFIFO, &st, uid^1), "owned by the current user")
}

func (s *fifoTestSuite) TestSendTimesOutWithStalledMonitor() {
	r := s.Require()
	server, err := createAt(s.openParent(s.T().TempDir()), "mount")
	r.NoError(err)
	defer func() { r.NoError(server.Close()) }()
	transfer, poll, err := connectAt(server.parent, server.name)
	r.NoError(err)
	defer transfer.Close()
	defer poll.Close()

	size, err := unix.FcntlInt(transfer.Fd(), unix.F_GETPIPE_SZ, 0)
	r.NoError(err)
	r.ErrorIs(server.Send(make([]byte, size+1)), os.ErrDeadlineExceeded)
}
