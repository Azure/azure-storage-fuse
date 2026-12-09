// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package common

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForceShutdownContext(t *testing.T) {
	assert.Nil(t, ForceShutdownDone(nil)) //nolint:staticcheck // testing nil defense
	assert.Nil(t, ForceShutdownDone(context.Background()))

	ctx, force := WithForceShutdown(context.Background())
	ch := ForceShutdownDone(ctx)
	require.NotNil(t, ch)

	select {
	case <-ch:
		t.Fatal("force channel must not be closed before force() is called")
	default:
	}

	// Idempotent across multiple calls.
	force()
	force()

	select {
	case <-ch:
	default:
		t.Fatal("force channel must be closed after force() is called")
	}
}

func TestUnmountFuseWithHelperScripts(t *testing.T) {
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")

	t.Setenv("PATH", binDir)
	t.Setenv("TEST_ARGS_FILE", argsFile)

	script := `#!/bin/sh
printf '%s\n' "$@" > "$TEST_ARGS_FILE"
if [ "$TEST_MODE" = "busy" ]; then
    echo "fusermount3: failed to unmount $*: Device or resource busy" >&2
    exit 1
fi
if [ "$TEST_MODE" = "other_err" ]; then
    echo "fusermount3: entry for $* not found in /etc/mtab" >&2
    exit 1
fi
exit 0
`
	fusermount3Path := filepath.Join(binDir, "fusermount3")
	require.NoError(t, os.WriteFile(fusermount3Path, []byte(script), 0755))

	// 1. Non-lazy unmount passes "-u -- <mnt>" (safe even for dash-prefixed paths).
	t.Setenv("TEST_MODE", "ok")
	require.NoError(t, UnmountFuse("-dash-mnt", false))
	gotArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "-u\n--\n-dash-mnt\n", string(gotArgs))

	// 2. Lazy unmount prepends "-z".
	require.NoError(t, UnmountFuse("/mnt/lazy", true))
	gotArgs, err = os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "-z\n-u\n--\n/mnt/lazy\n", string(gotArgs))

	// 3. Busy stderr wraps syscall.EBUSY.
	t.Setenv("TEST_MODE", "busy")
	err = UnmountFuse("/mnt/busy", false)
	require.ErrorIs(t, err, syscall.EBUSY)
	assert.Equal(t, "failed to unmount /mnt/busy: device or resource busy", err.Error())

	// 4. Non-busy error does not match syscall.EBUSY.
	t.Setenv("TEST_MODE", "other_err")
	err = UnmountFuse("/mnt/missing", false)
	require.Error(t, err)
	assert.NotErrorIs(t, err, syscall.EBUSY)
	assert.Contains(t, err.Error(), "failed to unmount")

	// 5. Falls back to fusermount when fusermount3 is absent.
	require.NoError(t, os.Remove(fusermount3Path))
	fusermountPath := filepath.Join(binDir, "fusermount")
	require.NoError(t, os.WriteFile(fusermountPath, []byte(script), 0755))
	t.Setenv("TEST_MODE", "ok")
	require.NoError(t, UnmountFuse("/mnt/fuse2", false))
}
