package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NikitaMikhailov/dashsync/internal/model"
)

// countingSync is a fake syncOnce: it records each call and returns the
// next scripted error (nil once the script runs out).
type countingSync struct {
	mu    sync.Mutex
	times []time.Time
	errs  []error
	calls chan struct{}
}

func newCountingSync(errs ...error) *countingSync {
	return &countingSync{errs: errs, calls: make(chan struct{}, 64)}
}

func (c *countingSync) run(context.Context) error {
	c.mu.Lock()
	i := len(c.times)
	c.times = append(c.times, time.Now())
	var err error
	if i < len(c.errs) {
		err = c.errs[i]
	}
	c.mu.Unlock()
	c.calls <- struct{}{}
	return err
}

func (c *countingSync) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.times)
}

func (c *countingSync) waitCalls(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-c.calls:
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d sync call(s), want %d", i, n)
		}
	}
}

// startLoop runs runWatchLoop in the background and returns its trigger
// channel and a stop func that cancels it and waits for it to return.
func startLoop(t *testing.T, timing watchTiming, syncOnce func(context.Context) error, errOut *bytes.Buffer) (chan struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	trigger := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWatchLoop(ctx, trigger, timing, syncOnce, &lockedWriter{w: errOut})
	}()
	return trigger, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("runWatchLoop did not return after ctx was cancelled")
		}
	}
}

func send(trigger chan<- struct{}) {
	select {
	case trigger <- struct{}{}:
	default:
	}
}

func TestRunWatchLoop_SyncsOnceAtStartup(t *testing.T) {
	t.Parallel()

	cs := newCountingSync()
	_, stop := startLoop(t, watchTiming{debounce: 10 * time.Millisecond, maxDelay: 100 * time.Millisecond}, cs.run, &bytes.Buffer{})
	cs.waitCalls(t, 1)
	time.Sleep(50 * time.Millisecond)
	stop()

	if n := cs.count(); n != 1 {
		t.Errorf("sync ran %d times with no events, want 1", n)
	}
}

func TestRunWatchLoop_BurstOfEventsCollapsesIntoOneSync(t *testing.T) {
	t.Parallel()

	cs := newCountingSync()
	// Sends are a few ms apart against a 150ms debounce, so a scheduler
	// stall under -race has plenty of room before it splits the burst.
	trigger, stop := startLoop(t, watchTiming{debounce: 150 * time.Millisecond, maxDelay: 5 * time.Second}, cs.run, &bytes.Buffer{})
	cs.waitCalls(t, 1)

	for range 5 {
		send(trigger)
		time.Sleep(2 * time.Millisecond)
	}
	cs.waitCalls(t, 1)
	time.Sleep(300 * time.Millisecond)
	stop()

	if n := cs.count(); n != 2 {
		t.Errorf("sync ran %d times, want 2 (startup + one for the whole burst)", n)
	}
}

func TestRunWatchLoop_ContinuousEventsCannotPostponePastMaxDelay(t *testing.T) {
	t.Parallel()

	cs := newCountingSync()
	timing := watchTiming{debounce: 300 * time.Millisecond, maxDelay: 600 * time.Millisecond}
	trigger, stop := startLoop(t, timing, cs.run, &bytes.Buffer{})
	cs.waitCalls(t, 1)

	// An event every 10ms keeps resetting a plain debounce forever; only
	// the cap lets a sync through.
	ctx, cancel := context.WithCancel(t.Context())
	var sender sync.WaitGroup
	sender.Go(func() {
		for ctx.Err() == nil {
			send(trigger)
			time.Sleep(10 * time.Millisecond)
		}
	})
	start := time.Now()
	select {
	case <-cs.calls:
	case <-time.After(1500 * time.Millisecond):
		t.Error("no sync within 1.5s of continuous events: maxDelay did not cap the debounce")
	}
	elapsed := time.Since(start)
	cancel()
	sender.Wait()
	stop()

	if elapsed < timing.debounce {
		t.Errorf("sync ran %s after the first event, sooner than debounce %s", elapsed, timing.debounce)
	}
}

func TestRunWatchLoop_LockHeldIsRetriedAfterDebounce(t *testing.T) {
	t.Parallel()

	cs := newCountingSync(fmt.Errorf("services.yaml: %w", errLockHeld))
	var errOut bytes.Buffer
	_, stop := startLoop(t, watchTiming{debounce: 10 * time.Millisecond, maxDelay: 100 * time.Millisecond}, cs.run, &errOut)
	cs.waitCalls(t, 2)
	stop()

	if !strings.Contains(errOut.String(), "locked") {
		t.Errorf("stderr = %q, want the lock contention reported", errOut.String())
	}
}

func TestRunWatchLoop_FailedSyncIsRetriedAfterRetryDelay(t *testing.T) {
	t.Parallel()

	cs := newCountingSync(errors.New("write services.yaml: disk full"))
	_, stop := startLoop(t, watchTiming{debounce: 10 * time.Millisecond, maxDelay: 100 * time.Millisecond, retry: 30 * time.Millisecond}, cs.run, &bytes.Buffer{})
	cs.waitCalls(t, 2)
	stop()
}

func TestRunWatchLoop_LockContentionIsLoggedOncePerStretch(t *testing.T) {
	t.Parallel()

	held := fmt.Errorf("services.yaml: %w", errLockHeld)
	cs := newCountingSync(held, held, held)
	var errOut bytes.Buffer
	_, stop := startLoop(t, watchTiming{debounce: 5 * time.Millisecond, maxDelay: 50 * time.Millisecond}, cs.run, &errOut)
	cs.waitCalls(t, 4)
	stop()

	if c := strings.Count(errOut.String(), "locked"); c != 1 {
		t.Errorf("lock contention logged %d times over 3 retries, want 1:\n%s", c, errOut.String())
	}
}

func TestRunWatchLoop_FailureWithLongRetryWaitsForTheNextTrigger(t *testing.T) {
	t.Parallel()

	cs := newCountingSync(errors.New("all 1 configured host(s) failed"))
	var errOut bytes.Buffer
	trigger, stop := startLoop(t, watchTiming{debounce: 10 * time.Millisecond, maxDelay: 100 * time.Millisecond, retry: time.Hour}, cs.run, &errOut)
	cs.waitCalls(t, 1)
	time.Sleep(50 * time.Millisecond)
	if n := cs.count(); n != 1 {
		t.Fatalf("sync ran %d times after a non-lock failure with no new event, want 1", n)
	}

	send(trigger)
	cs.waitCalls(t, 1)
	stop()

	if !strings.Contains(errOut.String(), "all 1 configured host(s) failed") {
		t.Errorf("stderr = %q, want the failure reported", errOut.String())
	}
}

func TestRunWatchLoop_ResyncIntervalSyncsWithoutEvents(t *testing.T) {
	t.Parallel()

	cs := newCountingSync()
	timing := watchTiming{debounce: 10 * time.Millisecond, maxDelay: 100 * time.Millisecond, resync: 30 * time.Millisecond}
	_, stop := startLoop(t, timing, cs.run, &bytes.Buffer{})
	cs.waitCalls(t, 3)
	stop()
}

// fakeEvents is an eventSource whose watcher fires one notify shortly
// after starting — late enough that the startup sync has already run,
// since an event arriving before it would rightly be folded into that
// same sync — then waits for ctx; err makes loading it fail instead.
func fakeEvents(err error) eventSource {
	return func(string) (eventWatcher, error) {
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, notify func(string), _ func(string, ...any)) {
			select {
			case <-time.After(100 * time.Millisecond):
				notify("local")
			case <-ctx.Done():
				return
			}
			<-ctx.Done()
		}, nil
	}
}

func TestWatchCmd_RequiresOutputPath(t *testing.T) {
	t.Parallel()

	cmd := newWatchCmd(func(context.Context, string, string) ([]model.Service, []error, error) { return nil, nil, nil }, fakeEvents(nil))
	cmd.SetArgs(nil)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--output-path") {
		t.Fatalf("Execute() = %v, want an error naming --output-path", err)
	}
}

func TestWatchCmd_RejectsBadFlagsBeforeStarting(t *testing.T) {
	t.Parallel()

	tests := map[string][]string{
		"unknown format":    {"--format", "nope"},
		"bad conflict":      {"--conflict", "nope"},
		"zero debounce":     {"--debounce", "0s"},
		"negative resync":   {"--resync-interval", "-1s"},
		"bad config source": {},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src := fakeEvents(nil)
			if name == "bad config source" {
				src = fakeEvents(errors.New("parse dashsync.yaml: boom"))
			}
			cmd := newWatchCmd(func(context.Context, string, string) ([]model.Service, []error, error) { return nil, nil, nil }, src)
			cmd.SetArgs(append([]string{"--output-path", filepath.Join(t.TempDir(), "services.yaml")}, args...))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(t.Context()) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Execute() = nil, want an error before the loop starts")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Execute() did not return: the loop started despite an invalid setup")
			}
		})
	}
}

func TestWatchCmd_WritesOnChangeAndLeavesAnUnchangedFileAlone(t *testing.T) {
	t.Parallel()

	out := filepath.Join(t.TempDir(), "services.yaml")
	var discoverCalls atomic.Int32
	discover := func(context.Context, string, string) ([]model.Service, []error, error) {
		discoverCalls.Add(1)
		return []model.Service{{ID: "abc", Name: "Jellyfin", Group: "Media", URL: "http://10.0.0.5:8096"}}, nil, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	cmd := newWatchCmd(discover, fakeEvents(nil))
	cmd.SetArgs([]string{"--output-path", out, "--debounce", "10ms"})
	var stdout bytes.Buffer
	cmd.SetOut(&lockedWriter{w: &stdout})
	cmd.SetErr(&bytes.Buffer{})

	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	// Startup sync plus the one triggered by fakeEvents' notify.
	deadline := time.Now().Add(2 * time.Second)
	for discoverCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Execute() = %v, want nil on cancellation", err)
	}
	if n := discoverCalls.Load(); n < 2 {
		t.Fatalf("discover ran %d times, want at least 2", n)
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("output not written: %v", err)
	}
	if !strings.Contains(string(got), "Jellyfin") {
		t.Errorf("output = %q, want it to contain the discovered service", got)
	}
	// The second sync found nothing to change, so it must not have
	// rewritten the file — which would have rotated a .bak into place.
	if _, err := os.Stat(out + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s.bak exists (err=%v): an unchanged sync rewrote the file", out, err)
	}
	if c := strings.Count(stdout.String(), "Jellyfin (added)"); c != 1 {
		t.Errorf("stdout = %q, want the add reported exactly once", stdout.String())
	}
}
