//go:build !unittest

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCleanupStopsDaemonWithoutMountOrPIDFile(t *testing.T) {
	const helper = "BLOBFUSE_TEST_STALLED_DAEMON"
	if os.Getenv(helper) == "true" {
		time.Sleep(time.Minute)
		return
	}
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	require.NoError(t, os.Mkdir(mount, 0700))
	cmd := exec.Command(os.Args[0], "-test.run=^TestCleanupStopsDaemonWithoutMountOrPIDFile$", "--", mount)
	cmd.Env = append(os.Environ(), helper+"=true")
	require.NoError(t, cmd.Start())
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	require.NoError(t, cleanupDaemonMount("", mount, cmd.Args))
	select {
	case err := <-exited:
		require.Error(t, err, "stalled daemon was not terminated")
	case <-time.After(time.Second):
		t.Fatal("cleanup left the stalled daemon running")
	}
}

func TestBackgroundStartupOwnedByDaemon(t *testing.T) {
	type event struct {
		Time time.Time `json:"time"`
		Data struct {
			Base struct {
				Name         string             `json:"name"`
				Properties   map[string]string  `json:"properties"`
				Measurements map[string]float64 `json:"measurements"`
			} `json:"baseData"`
		} `json:"data"`
	}
	var mu sync.Mutex
	var events []event
	resultStarted, release := make(chan struct{}), make(chan struct{})
	delivery := make(chan error, 1)
	var resultOnce, releaseOnce sync.Once
	m := startTelemetryMount(t, func(w http.ResponseWriter, r *http.Request) {
		var batch []event
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxItem)).Decode(&batch); err != nil {
			t.Error("invalid local telemetry payload:", err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		events = append(events, batch...)
		mu.Unlock()
		for _, e := range batch {
			if e.Data.Base.Name == "blobfuse.mount.result" {
				resultOnce.Do(func() { close(resultStarted) })
				select {
				case <-release:
				case <-r.Context().Done():
				}
				err := r.Context().Err()
				if err == nil {
					w.WriteHeader(http.StatusOK)
				}
				select {
				case delivery <- err:
				default:
					t.Error("unexpected extra mount result")
				}
				return
			}
		}
		w.WriteHeader(200)
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	select {
	case <-resultStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not start its mount result request")
	}
	select {
	case <-m.done:
		require.NoError(t, m.exitErr)
	case <-time.After(3 * time.Second):
		t.Fatal("background parent waited for blocked telemetry")
	}
	require.Less(t, time.Since(m.started), 4*time.Second, "startup waited for telemetry")
	mounted, err := isMounted(m.mountPath)
	require.NoError(t, err)
	require.True(t, mounted, "daemon exited with parent")
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-delivery:
		require.NoError(t, err, "parent exit cancelled the mount result request")
	case <-time.After(3 * time.Second):
		t.Fatal("telemetry handler did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 1)
	e := events[0]
	require.Equal(t, "blobfuse.mount.result", e.Data.Base.Name)
	require.NotEmpty(t, e.Data.Base.Properties["mount_session_id"])
	require.False(t, e.Time.Before(m.started) || e.Time.After(time.Now()), "invalid result observation time")
	require.EqualValues(t, 1, e.Data.Base.Measurements["result"])
	require.Positive(t, e.Data.Base.Measurements["mount_latency_ms"])
}
