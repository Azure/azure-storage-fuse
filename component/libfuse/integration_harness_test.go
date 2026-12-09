//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/stretchr/testify/assert"
)

// integrationHarness manages a live FUSE mount for integration tests.
//
// The caller supplies any internal.Component as the backend and the libfuse
// section of the YAML config. The harness owns mount-path creation, FUSE
// startup, and teardown — everything else is the caller's concern.
//
// Typical usage:
//
//	backend := newCountingBackend()
//	h := newIntegrationHarness(t, backend, "libfuse:\n  kernel-list-cache-expiration-sec: 30\n")
//	h.start(t)
//	defer h.stop(t)
//	// interact with h.MountDir, backend directly
type integrationHarness struct {
	MountDir string
	lf       *Libfuse
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	startErr atomic.Pointer[error]
}

// newIntegrationHarness wires up the pipeline and creates a temp mount directory.
// libfuseCfg is the "libfuse:" section of the YAML config (without mount-path,
// which the harness injects automatically). Pass "" for defaults.
// The caller must call h.start(t) before interacting with MountDir and h.stop(t)
// in a defer to unmount and clean up.
func newIntegrationHarness(t testing.TB, backend internal.Component, libfuseCfg string) *integrationHarness {
	t.Helper()
	checkFuseAvailable(t)

	mountDir, err := os.MkdirTemp("", "blobfuse-integration-*")
	if err != nil {
		t.Fatalf("failed to create temp mount dir: %v", err)
	}

	cfg := fmt.Sprintf("mount-path: %s\n%s", mountDir, libfuseCfg)
	if err := config.ReadConfigFromReader(strings.NewReader(cfg)); err != nil {
		t.Fatalf("failed to read config: %v", err)
	}
	lf := NewLibfuseComponent().(*Libfuse)
	lf.SetNextComponent(backend)
	if err := lf.Configure(true); err != nil {
		t.Fatalf("failed to configure libfuse: %v", err)
	}
	if reason := allowOtherUnavailable(lf); reason != "" {
		os.RemoveAll(mountDir)
		t.Skip(reason)
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &integrationHarness{
		MountDir: mountDir,
		lf:       lf,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
}

// start launches the FUSE event loop in a goroutine and blocks until the
// mount point is visible in /proc/mounts (up to 5 s).
func (h *integrationHarness) start(t testing.TB) {
	t.Helper()

	// ForegroundMount=true suppresses the SIGUSR2 sent to the parent process by
	// NotifyMountToParent inside libfuse_init.  Save and restore the original
	// value so other tests in the same binary are not affected.
	origForeground := common.ForegroundMount
	common.ForegroundMount = true
	t.Cleanup(func() { common.ForegroundMount = origForeground })

	go func() {
		defer close(h.done)
		// Start blocks inside C.start_fuse (fuse_main) until the mount is
		// unmounted externally or h.ctx is cancelled.
		if err := h.lf.Start(h.ctx); err != nil {
			h.startErr.Store(&err)
			// A non-nil error from Start means fuse_main failed (e.g. mount
			// permission denied). The test will time out in waitForMount and
			// report a clear message.
			log.Err("integrationHarness::start : %v", err)
		}
	}()

	if !waitForMount(h.MountDir, 5*time.Second) {
		_ = h.lf.Stop()
		os.RemoveAll(h.MountDir)
		t.Fatalf("FUSE mount at %s did not appear within 5s — is FUSE available and are permissions sufficient?", h.MountDir)
	}
}

// stop unmounts the FUSE filesystem, waits for the goroutine to finish, then
// cleans up the mount directory.
func (h *integrationHarness) stop(t testing.TB) {
	t.Helper()

	if !isChanClosed(h.done) {
		// Trigger unmount so fuse_main returns and the goroutine can exit.
		for _, bin := range []string{"fusermount3", "fusermount"} {
			if err := exec.Command(bin, "-u", h.MountDir).Run(); err == nil {
				break
			}
		}
	}
	h.cancel()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Log("warn: FUSE goroutine did not exit within 5s after unmount")
	}

	// Clean up tracker goroutine, stats collector, etc.
	_ = h.lf.Stop()
	os.RemoveAll(h.MountDir)
}

// listDir calls os.ReadDir against MountDir (or a subdirectory) and fails the
// test on error. dir is relative to MountDir; pass "" for the root.
func (h *integrationHarness) listDir(t testing.TB, dir string) {
	t.Helper()
	target := h.MountDir
	if dir != "" {
		target = h.MountDir + "/" + dir
	}
	if _, err := os.ReadDir(target); err != nil {
		t.Fatalf("ReadDir(%q) failed: %v", target, err)
	}
}

// waitForMount polls /proc/mounts until mountDir appears or timeout elapses.
func waitForMount(mountDir string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile("/proc/mounts")
		if strings.Contains(string(data), mountDir) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// checkFuseAvailable skips the test if FUSE is not usable by the current process.
func checkFuseAvailable(t testing.TB) {
	t.Helper()
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("FUSE not available (/dev/fuse missing): ", err)
	}
	if os.Getuid() != 0 {
		// Without root, libfuse mounts through the setuid fusermount3
		if _, err := exec.LookPath("fusermount3"); err != nil {
			t.Skip("FUSE integration tests require root or fusermount3: ", err)
		}
	}
}

// allowOtherUnavailable returns why the mount of lf cannot be made if it uses allow-other or allow-root, which
// fusermount3 accepts only from root or with "user_allow_other" in /etc/fuse.conf, and "" if it can.
func allowOtherUnavailable(lf *Libfuse) string {
	if os.Getuid() == 0 || (!lf.allowOther && !lf.allowRoot) {
		return ""
	}
	data, _ := os.ReadFile("/etc/fuse.conf")
	if fuseConfAllowsOther(string(data)) {
		return ""
	}
	return "allow-other requires root or 'user_allow_other' in /etc/fuse.conf"
}

// fuseConfAllowsOther reports whether conf, the contents of /etc/fuse.conf, enables user_allow_other. As fusermount3
// does, it ignores what follows a '#' and the white space around a directive.
func fuseConfAllowsOther(conf string) bool {
	for _, line := range strings.Split(conf, "\n") {
		directive, _, _ := strings.Cut(line, "#")
		if strings.TrimSpace(directive) == "user_allow_other" {
			return true
		}
	}
	return false
}

// TestFuseConfAllowsOther checks that the harness reads /etc/fuse.conf as fusermount3 does
func TestFuseConfAllowsOther(t *testing.T) {
	for _, tc := range []struct {
		conf   string
		allows bool
	}{
		{"user_allow_other\n", true},
		{"mount_max = 1000\n\tuser_allow_other  \n", true},
		{"user_allow_other # shared mounts\n", true},
		{"#user_allow_other\n", false},
		{"", false},
	} {
		assert.Equal(t, tc.allows, fuseConfAllowsOther(tc.conf), "%q", tc.conf)
	}
}
