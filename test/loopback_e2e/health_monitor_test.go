//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package loopback_e2e

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var bfusemonBinary = flag.String("bfusemon", "", "Path to the matching bfusemon binary")

const healthMonitorConfig = `
health_monitor:
  enable-monitoring: true
  stats-poll-interval-sec: 1
  output-path: %q
  monitor-disable-list: [cpu_profiler, memory_profiler, network_profiler, file_cache_monitor]
`

func monitorEndpoints(t *testing.T, pid int) []string {
	t.Helper()
	parent := "/tmp/blobfuse2-monitor-" + strconv.Itoa(os.Geteuid())
	endpoints, err := filepath.Glob(filepath.Join(parent, fmt.Sprintf("blobfuse2-monitor-%d-*", pid)))
	require.NoError(t, err)
	return endpoints
}

func TestHealthMonitorReportsSurviveUnmount(t *testing.T) {
	if *bfusemonBinary == "" {
		t.Skip("pass -bfusemon with the matching monitor binary or run make test-loopback")
	}
	bin, err := filepath.Abs(*bfusemonBinary)
	require.NoError(t, err)
	require.FileExists(t, bin)
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(bin, filepath.Join(binDir, "bfusemon")))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	reports := t.TempDir()
	m := mountLoopbackWithConfig(t, false, false, false, fmt.Sprintf(healthMonitorConfig, reports))
	pid := m.cmd.Process.Pid
	endpoints := monitorEndpoints(t, pid)
	require.Len(t, endpoints, 1)

	report := filepath.Join(reports, fmt.Sprintf("monitor_%d.json", pid))
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for i := 0; !strings.Contains(readOutput(report), "telemetry-check-"); i++ {
		path := filepath.Join(m.dir, fmt.Sprintf("telemetry-check-%d", i))
		require.NoError(t, os.WriteFile(path, []byte("test"), 0600))
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatalf("report did not include a mount event: %s", readOutput(report))
		}
	}

	m.unmount()
	require.NoDirExists(t, endpoints[0])
	require.Contains(t, readOutput(report), "telemetry-check-")
}

func TestHealthMonitorLaunchFailureDoesNotBlockMount(t *testing.T) {
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "bfusemon"), []byte("not an executable binary\n"), 0700))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	m := mountLoopbackWithConfig(t, false, false, false, fmt.Sprintf(healthMonitorConfig, t.TempDir()))
	require.Contains(t, readOutput(m.log), "unable to start health monitor")
	require.Empty(t, monitorEndpoints(t, m.cmd.Process.Pid))
	file := filepath.Join(m.dir, "mount-still-works")
	require.NoError(t, os.WriteFile(file, []byte("test"), 0600))
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "test", string(data))
}
