//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package loopback_e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests check what applications see when a file is renamed or deleted while it is open. libfuse doesn't delete
// or replace a file that is open: it renames it to a hidden name, .fuse_hidden and 16 hex digits, and deletes that
// name when the last handle closes. Unit tests can only imitate that sequence.

func TestOpenFileFollowsRename(t *testing.T) {
	m := mountLoopback(t, false)

	t.Run("log rotation", func(t *testing.T) {
		writeMounted(t, m, "log", "before ")
		f := openMounted(t, m, "log", os.O_WRONLY|os.O_APPEND)
		renameMounted(t, m, "log", "log.1")
		writeTo(t, f, "after rename")
		writeMounted(t, m, "log", "new log")
		closeFile(t, f)
		checkStored(t, m, "log.1", "before after rename")
		checkStored(t, m, "log", "new log")
	})

	t.Run("into a directory without cached files", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(m.dir, "archive"), 0755); err != nil {
			t.Fatal(err)
		}
		writeMounted(t, m, "app.log", "x")
		f := openMounted(t, m, "app.log", os.O_WRONLY|os.O_APPEND)
		renameMounted(t, m, "app.log", filepath.Join("archive", "app.log.1"))
		writeTo(t, f, "y")
		closeFile(t, f)
		checkStored(t, m, filepath.Join("archive", "app.log.1"), "xy")
	})

	t.Run("in a renamed directory", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(m.dir, "logs", "app"), 0755); err != nil {
			t.Fatal(err)
		}
		writeMounted(t, m, filepath.Join("logs", "app", "app.log"), "x")
		f := openMounted(t, m, filepath.Join("logs", "app", "app.log"), os.O_WRONLY|os.O_APPEND)
		renameMounted(t, m, "logs", "old-logs")
		writeTo(t, f, "y")
		closeFile(t, f)
		checkStored(t, m, filepath.Join("old-logs", "app", "app.log"), "xy")
		if _, err := os.Stat(filepath.Join(m.storage, "logs")); !os.IsNotExist(err) {
			t.Fatalf("the renamed directory is back in storage (%v)", err)
		}
	})
}

func TestOpenFileDeletedOrReplaced(t *testing.T) {
	m := mountLoopback(t, false)

	t.Run("deleted", func(t *testing.T) {
		writeMounted(t, m, "tmpfile", "uploaded")
		f := openMounted(t, m, "tmpfile", os.O_RDWR|os.O_APPEND)
		if err := os.Remove(filepath.Join(m.dir, "tmpfile")); err != nil {
			t.Fatal(err)
		}
		writeTo(t, f, " and more")
		flushFile(t, f)
		data := make([]byte, 64)
		n, err := f.ReadAt(data, 0)
		if string(data[:n]) != "uploaded and more" {
			t.Fatalf("reading the deleted file through its handle: got %q (%v), want %q", data[:n], err, "uploaded and more")
		}
		for _, name := range hiddenFiles(t, m) {
			checkStored(t, m, name, "uploaded") // what the handle wrote after the deletion belongs to no file
		}
		closeFile(t, f)
		checkGone(t, m, "tmpfile")
	})

	t.Run("replaced by a rename", func(t *testing.T) {
		writeMounted(t, m, "report.txt", "v1")
		writeMounted(t, m, "new-report.txt", "v2")
		f := openMounted(t, m, "report.txt", os.O_WRONLY|os.O_APPEND)
		writeTo(t, f, " changed")
		renameMounted(t, m, "new-report.txt", "report.txt")
		writeTo(t, f, " more")
		closeFile(t, f)
		checkStored(t, m, "report.txt", "v2")
		checkGone(t, m, "new-report.txt")
	})
}

func writeMounted(t *testing.T, m *loopbackMount, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, name), []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func openMounted(t *testing.T, m *loopbackMount, name string, flag int) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(m.dir, name), flag, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func renameMounted(t *testing.T, m *loopbackMount, src, dst string) {
	t.Helper()
	if err := os.Rename(filepath.Join(m.dir, src), filepath.Join(m.dir, dst)); err != nil {
		t.Fatal(err)
	}
}

func writeTo(t *testing.T, f *os.File, data string) {
	t.Helper()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

// flushFile makes blobfuse2 flush the file, as closing one of several descriptors of a file does.
func flushFile(t *testing.T, f *os.File) {
	t.Helper()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func closeFile(t *testing.T, f *os.File) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func checkStored(t *testing.T, m *loopbackMount, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.storage, name))
	if err != nil || string(data) != want {
		t.Fatalf("%s in storage: got %q (%v), want %q", name, data, err, want)
	}
}

func hiddenFiles(t *testing.T, m *loopbackMount) []string {
	t.Helper()
	entries, err := os.ReadDir(m.storage)
	if err != nil {
		t.Fatal(err)
	}
	var hidden []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fuse_hidden") {
			hidden = append(hidden, e.Name())
		}
	}
	return hidden
}

// checkGone checks that name and libfuse's hidden files leave storage. libfuse deletes a hidden file when it handles
// the release of the last handle, which can come after close returns.
func checkGone(t *testing.T, m *loopbackMount, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(filepath.Join(m.storage, name))
		hidden := hiddenFiles(t, m)
		if os.IsNotExist(err) && len(hidden) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("storage still has %s (%v) or hidden files %v", name, err, hidden)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
