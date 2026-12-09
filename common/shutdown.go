// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

type forceShutdownKey struct{}

// WithForceShutdown returns a child context carrying an escalation channel and a function
// that closes it. Components that drain in-flight or busy state on ctx.Done() can also
// select on ForceShutdownDone(ctx) to skip remaining drain wait (for example on a second
// SIGTERM/SIGINT).
func WithForceShutdown(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	ch := make(chan struct{})
	var once sync.Once
	force := func() {
		once.Do(func() {
			close(ch)
		})
	}
	return context.WithValue(ctx, forceShutdownKey{}, (<-chan struct{})(ch)), force
}

// ForceShutdownDone returns a channel that is closed when forced shutdown is requested
// on ctx, or nil if ctx was not wrapped with WithForceShutdown.
func ForceShutdownDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	ch, _ := ctx.Value(forceShutdownKey{}).(<-chan struct{})
	return ch
}

// UnmountFuse unmounts a FUSE mountpoint using fusermount3 or fusermount (falling back to
// syscall.Unmount when neither helper binary is installed). When unmount fails because the
// mountpoint is busy, the returned error wraps syscall.EBUSY.
func UnmountFuse(mntPath string, lazy bool) error {
	unmountBins := []string{"fusermount3", "fusermount"}

	var errb bytes.Buffer
	for _, bin := range unmountBins {
		errb.Reset()
		var args []string
		if lazy {
			args = append(args, "-z")
		}
		args = append(args, "-u", "--", mntPath)

		cmd := exec.Command(bin, args...)
		// Force C locale so strerror(EBUSY) is reliably "Device or resource busy"
		// regardless of host locale settings.
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		cmd.Stderr = &errb
		_, err := cmd.Output()
		if err == nil {
			return nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			continue
		}

		stderr := strings.TrimSpace(errb.String())
		if strings.Contains(strings.ToLower(stderr), strings.ToLower(syscall.EBUSY.Error())) {
			// fusermount's message only repeats the path and the reason that EBUSY gives
			return fmt.Errorf("failed to unmount %s: %w", mntPath, syscall.EBUSY)
		}
		if stderr != "" {
			return fmt.Errorf("failed to unmount %s: %s (%w)", mntPath, stderr, err)
		}
		return fmt.Errorf("failed to unmount %s: %w", mntPath, err)
	}

	flags := 0
	if lazy {
		flags = syscall.MNT_DETACH
	}
	if err := syscall.Unmount(mntPath, flags); err != nil {
		return fmt.Errorf("failed to unmount %s: %w", mntPath, err)
	}
	return nil
}
