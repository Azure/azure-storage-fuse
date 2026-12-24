//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/internal/telemetry"
	"github.com/Azure/azure-storage-fuse/v2/internal/telemetry/telemetrytest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v2"
)

const maxItem = telemetry.MaxEventBytes

type telemetryMount struct {
	mountPath string
	cmd       *exec.Cmd
	done      chan struct{}
	exitErr   error
	started   time.Time
}

func startTelemetryMount(t *testing.T, handler http.HandlerFunc) *telemetryMount {
	t.Helper()
	binary := os.Getenv("BLOBFUSE_TEST_BINARY")
	if binary == "" {
		t.Skip("set BLOBFUSE_TEST_BINARY to a freshly built BlobFuse binary to run the real mount test")
	}
	binary, err := filepath.Abs(binary)
	require.NoError(t, err)
	dir := t.TempDir()
	source, work := filepath.Join(dir, "source"), filepath.Join(dir, "work")
	configPath, logPath := filepath.Join(dir, "mount.yaml"), filepath.Join(dir, "blobfuse.log")
	m := &telemetryMount{
		mountPath: filepath.Join(dir, "mount"),
		done:      make(chan struct{}),
	}
	for _, path := range []string{m.mountPath, source, work} {
		require.NoError(t, os.Mkdir(path, 0700))
	}
	server := telemetrytest.NewReceiver(t, handler)
	config := map[string]interface{}{
		"components": []string{"libfuse", "loopbackfs"},
		"loopbackfs": map[string]interface{}{"path": source},
		"foreground": false, "read-only": true, "allow-other": false,
		"default-working-dir": work,
		"logging":             map[string]interface{}{"type": "base", "level": "LOG_WARNING", "file-path": logPath},
		"microsoft-telemetry": map[string]interface{}{"disabled": false},
	}
	body, err := yaml.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, body, 0600))
	output, err := os.Create(filepath.Join(dir, "worker.log"))
	require.NoError(t, err)
	m.cmd = exec.Command(binary, "mount", m.mountPath, "--config-file="+configPath,
		"--foreground=false", "--read-only", "--disable-version-check", "--wait-for-mount=1s")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key != "BLOBFUSE_DISABLE_TELEMETRY" {
			m.cmd.Env = append(m.cmd.Env, entry)
		}
	}
	m.cmd.Env = append(m.cmd.Env, server.Env...)
	m.cmd.Env = append(m.cmd.Env, "BLOBFUSE_DISABLE_TELEMETRY=false")
	m.cmd.Stdout, m.cmd.Stderr = output, output
	m.started = time.Now()
	if err := m.cmd.Start(); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	go func() { m.exitErr = m.cmd.Wait(); _ = output.Close(); close(m.done) }()
	t.Cleanup(func() {
		select {
		case <-m.done:
		case <-time.After(15 * time.Second):
			t.Error("mount launcher required forced cleanup")
			if err := m.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error("stop mount launcher:", err)
				return
			}
			select {
			case <-m.done:
			case <-time.After(5 * time.Second):
				t.Error("mount launcher did not exit")
				return
			}
		}
		if err := cleanupDaemonMount(binary, m.mountPath, m.cmd.Args); err != nil {
			t.Error("mount daemon cleanup:", err)
		}
	})
	return m
}

func cleanupDaemonMount(binary, mountPath string, args []string) error {
	mounted, mountErr := isMounted(mountPath)
	if mounted {
		mountErr = unmount(binary, mountPath, false)
	}
	daemonErr := stopMountDaemons(args, mounted && mountErr == nil)
	// A daemon might have mounted after the first check but before it was stopped.
	stillMounted, checkErr := isMounted(mountPath)
	if stillMounted {
		checkErr = unmount(binary, mountPath, true)
	}
	return errors.Join(mountErr, daemonErr, checkErr)
}

// The launcher has exited. Match the inherited arguments, including the unique
// mount and config paths, because a stalled daemon may not have written its PID.
func stopMountDaemons(args []string, graceful bool) error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	want := strings.Join(args, "\x00") + "\x00"
	var errs []error
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		cmdlinePath := filepath.Join("/proc", entry.Name(), "cmdline")
		cmdline, err := os.ReadFile(cmdlinePath)
		if err != nil || string(cmdline) != want {
			continue
		}
		if err := stopMountDaemon(pid, cmdlinePath, want, graceful); err != nil {
			errs = append(errs, fmt.Errorf("stop mount daemon %d: %w", pid, err))
		}
	}
	return errors.Join(errs...)
}

func stopMountDaemon(pid int, cmdlinePath, want string, graceful bool) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// Recheck identity after opening the pidfd so a reused PID is never killed.
	cmdline, err := os.ReadFile(cmdlinePath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && string(cmdline) != want) {
		return nil
	}
	if err != nil {
		return err
	}
	if graceful {
		exited, err := waitMountDaemon(fd, 7*time.Second)
		if err != nil || exited {
			return err
		}
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	exited, err := waitMountDaemon(fd, 5*time.Second)
	if err == nil && !exited {
		return errors.New("did not exit after SIGKILL")
	}
	return err
}

func waitMountDaemon(fd int, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(poll, int(max(0, time.Until(deadline).Milliseconds())))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return n > 0 && poll[0].Revents&unix.POLLIN != 0, err
	}
}

func isMounted(path string) (bool, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, errors.New("cannot inspect Linux mount state")
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[4] == path {
			return true, nil
		}
	}
	return false, nil
}

func unmount(binary, path string, lazy bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := []string{"unmount", path}
	if lazy {
		args = append(args, "--lazy")
	}
	return exec.CommandContext(ctx, binary, args...).Run()
}
