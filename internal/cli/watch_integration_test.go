//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NikitaMikhailov/dashsync/internal/cli"
)

// watchSettle is how long the test waits after watch's startup sync before
// touching Docker, so every host's event subscription is open by then. With
// --resync-interval=0 nothing but an event can trigger a sync after that,
// which is what lets the assertions below attribute an update to an event.
const watchSettle = 2 * time.Second

// watchDeadline bounds how long an event-driven update may take to show up
// in the file: the debounce plus a full discovery, with plenty of slack for
// a loaded CI runner.
const watchDeadline = 15 * time.Second

// TestE2E_WatchFollowsDockerEvents runs the real `dashsync watch` against a
// real Docker daemon, with periodic resync disabled, and checks that a
// container being started and then removed is reflected in the file — the
// one thing watch exists for, and the part no fake can stand in for: the
// daemon's own /events filtering, timing, and payloads.
func TestE2E_WatchFollowsDockerEvents(t *testing.T) {
	requireDocker(t)

	path := filepath.Join(t.TempDir(), "services.yaml")
	seed := "- Media:\n    - Manual Entry:\n        href: https://example.com\n"
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatalf("seed %s: %v", path, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	var stdout, stderr lockedBuffer
	cmd := cli.NewRootCmd()
	cmd.SetArgs([]string{
		"watch",
		"--output-path", path,
		"--host-addr", "127.0.0.1",
		"--debounce", "200ms",
		"--resync-interval", "0",
	})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("watch returned %v, want nil on cancellation", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("watch did not stop within 10s of ctx being cancelled")
		}
		if s := stderr.String(); s != "" {
			t.Logf("watch stderr:\n%s", s)
		}
		t.Logf("watch stdout:\n%s", stdout.String())
	})

	// The startup sync always reports, even with nothing to change.
	waitFor(t, "watch's startup sync", func() bool { return strings.Contains(stdout.String(), "change") })
	time.Sleep(watchSettle)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	name := "dashsync-e2e-watch-" + suffix
	display := "Watch E2E " + suffix
	started := time.Now()
	runContainer(t, name, "18097", map[string]string{
		"dashsync.enable": "true",
		"dashsync.group":  "Media",
		"dashsync.name":   display,
	})

	waitFor(t, "the started container to appear in the file", func() bool {
		return strings.Contains(readFileIfExists(t, path), display)
	})
	t.Logf("container appeared in the file %s after docker run", time.Since(started).Round(time.Millisecond))
	if got := readFileIfExists(t, path); !strings.Contains(got, "Manual Entry") {
		t.Errorf("hand-written entry was lost:\n%s", got)
	}

	removed := time.Now()
	stopContainer(t, name)

	waitFor(t, "the removed container to disappear from the file", func() bool {
		return !strings.Contains(readFileIfExists(t, path), display)
	})
	t.Logf("container disappeared from the file %s after docker rm", time.Since(removed).Round(time.Millisecond))
	if got := readFileIfExists(t, path); !strings.Contains(got, "Manual Entry") {
		t.Errorf("hand-written entry was lost on removal:\n%s", got)
	}
}

// waitFor polls cond until it holds or watchDeadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(watchDeadline)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", watchDeadline, what)
}

// readFileIfExists reads path, treating "not written yet" as empty: watch
// replaces the file by rename, so it's never observed half-written.
func readFileIfExists(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// lockedBuffer is a bytes.Buffer safe to read while watch writes to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
