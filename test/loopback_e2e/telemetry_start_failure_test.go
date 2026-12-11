//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package loopback_e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackgroundMountFailureDoesNotWaitForTelemetry(t *testing.T) {
	binary, err := filepath.Abs(*blobfuseBinary)
	require.NoError(t, err)
	dir := t.TempDir()
	mount, source := filepath.Join(dir, "mount"), filepath.Join(dir, "source")
	require.NoError(t, os.Mkdir(mount, 0700))
	require.NoError(t, os.Mkdir(source, 0700))
	const host = "test.in.applicationinsights.azure.com"
	started, release := make(chan struct{}, 1), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != host+":443" {
			t.Errorf("unexpected telemetry proxy request: %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case started <- struct{}{}:
		default:
			t.Error("unexpected second telemetry send")
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer proxy.Close()
	defer close(release)

	// A missing extension fails in Libfuse.Start, after daemon launch.
	config := filepath.Join(dir, "mount.yaml")
	require.NoError(t, os.WriteFile(config, []byte(fmt.Sprintf(`
components: [libfuse, loopbackfs]
default-working-dir: %q
logging:
  type: silent
libfuse:
  extension: %q
loopbackfs:
  path: %q
azstorage:
  https-proxy: %q
`, dir, filepath.Join(dir, "missing.so"), source, proxy.URL)), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "mount", mount, "--config-file="+config,
		"--disable-version-check", "--wait-for-mount=2s")
	cmd.Env = append(os.Environ(), "HTTPS_PROXY=http://127.0.0.1:0", "NO_PROXY=",
		"BLOBFUSE_DISABLE_TELEMETRY=false",
		"BLOBFUSE_TELEMETRY_CONNECTION_STRING=InstrumentationKey=test;IngestionEndpoint=https://"+host)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "mount output: %s", output)
	require.Equal(t, 1, exit.ExitCode(), "mount output: %s", output)
	require.Contains(t, string(output), "failed to load extension")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("child did not attempt failure telemetry")
	}
}
