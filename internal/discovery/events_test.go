package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/NikitaMikhailov/dashsync/internal/config"
)

// testDelays keeps reconnect backoff short enough that a test exercising
// several reconnects still finishes in milliseconds.
var testDelays = reconnectDelays{min: time.Millisecond, max: 4 * time.Millisecond}

// testHealthyAfter is how long a quiet stream takes to count as restored.
const testHealthyAfter = 5 * time.Millisecond

// fakeStream is one scripted connection: Ping fails with pingErr, or Events
// returns a stream that delivers messages and then ends with endErr (or
// stays open until ctx is cancelled, if hold is set).
type fakeStream struct {
	pingErr  error
	messages []events.Message
	endErr   error
	hold     bool

	mu      sync.Mutex
	opts    []client.EventsListOptions
	closed  bool
	started chan struct{}
}

func (f *fakeStream) Ping(context.Context, client.PingOptions) (client.PingResult, error) {
	return client.PingResult{}, f.pingErr
}

func (f *fakeStream) Events(ctx context.Context, opts client.EventsListOptions) client.EventsResult {
	f.mu.Lock()
	f.opts = append(f.opts, opts)
	f.mu.Unlock()

	msgs := make(chan events.Message)
	errs := make(chan error, 1)
	go func() {
		defer close(errs)
		if f.started != nil {
			close(f.started)
		}
		for _, m := range f.messages {
			select {
			case msgs <- m:
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			}
		}
		if f.hold {
			<-ctx.Done()
			errs <- ctx.Err()
			return
		}
		errs <- f.endErr
	}()
	return client.EventsResult{Messages: msgs, Err: errs}
}

func (f *fakeStream) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeStream) wasClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// scriptedConnector hands out one scripted result per connect call, per
// address, in order; once a script runs out, every further call blocks
// until ctx is cancelled — so a test sees exactly the connections it
// scripted and nothing spins in the background.
type scriptedConnector struct {
	mu      sync.Mutex
	scripts map[string][]connectStep
	calls   map[string]int
}

type connectStep struct {
	stream *fakeStream
	err    error
}

func (s *scriptedConnector) connect(ctx context.Context, address, _, _, _ string) (eventStream, error) {
	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	i := s.calls[address]
	s.calls[address]++
	script := s.scripts[address]
	s.mu.Unlock()

	if i >= len(script) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if script[i].err != nil {
		return nil, script[i].err
	}
	return script[i].stream, nil
}

func (s *scriptedConnector) callCount(address string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[address]
}

// recorder collects notify and log calls from concurrent watchers.
type recorder struct {
	mu       sync.Mutex
	notified []string
	logs     []string
	ch       chan string
}

func newRecorder() *recorder { return &recorder{ch: make(chan string, 64)} }

func (r *recorder) notify(host string) {
	r.mu.Lock()
	r.notified = append(r.notified, host)
	r.mu.Unlock()
	r.ch <- host
}

func (r *recorder) logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func (r *recorder) logLines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.logs)
}

// waitNotify waits for n notifications and returns their hosts in arrival
// order.
func (r *recorder) waitNotify(t *testing.T, n int) []string {
	t.Helper()
	got := make([]string, 0, n)
	for range n {
		select {
		case h := <-r.ch:
			got = append(got, h)
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d notification(s) %v, want %d", len(got), got, n)
		}
	}
	return got
}

func containerEvent(action events.Action) events.Message {
	return events.Message{Type: events.ContainerEventType, Action: action}
}

func runWatch(t *testing.T, hosts []config.Host, conn *scriptedConnector, rec *recorder) (cancel func()) {
	t.Helper()
	ctx, cancelCtx := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchAll(ctx, hosts, rec.notify, rec.logf, conn.connect, testDelays, testHealthyAfter)
	}()
	return func() {
		cancelCtx()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("watchAll did not return after ctx was cancelled")
		}
	}
}

func TestWatchAll_EachEventNotifiesWithHostName(t *testing.T) {
	t.Parallel()

	stream := &fakeStream{
		messages: []events.Message{containerEvent(events.ActionStart), containerEvent(events.ActionDie)},
		hold:     true,
	}
	conn := &scriptedConnector{scripts: map[string][]connectStep{"tcp://a:2376": {{stream: stream}}}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{{Name: "a", Address: "tcp://a:2376"}}, conn, rec)
	// One for the subscription itself, one per event.
	got := rec.waitNotify(t, 3)
	stop()

	if diff := cmp.Diff([]string{"a", "a", "a"}, got); diff != "" {
		t.Errorf("notifications mismatch (-want +got):\n%s", diff)
	}
	if !stream.wasClosed() {
		t.Error("client was not closed after ctx was cancelled")
	}
	if logs := rec.logLines(); len(logs) != 0 {
		t.Errorf("unexpected log lines on a clean shutdown: %q", logs)
	}
}

func TestWatchAll_SubscribesWithContainerLabelAndActionFilters(t *testing.T) {
	t.Parallel()

	stream := &fakeStream{hold: true, started: make(chan struct{})}
	conn := &scriptedConnector{scripts: map[string][]connectStep{"": {{stream: stream}}}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{{Name: "local"}}, conn, rec)
	<-stream.started
	stop()

	stream.mu.Lock()
	defer stream.mu.Unlock()
	if len(stream.opts) != 1 {
		t.Fatalf("Events called %d times, want 1", len(stream.opts))
	}
	want := make(client.Filters).
		Add("type", "container").
		Add("label", "dashsync.enable=true").
		Add("event", "create", "start", "die", "destroy", "rename")
	if diff := cmp.Diff(want, stream.opts[0].Filters); diff != "" {
		t.Errorf("filters mismatch (-want +got):\n%s", diff)
	}
}

func TestWatchAll_ReconnectAfterStreamEndsNotifiesAndLogsOnce(t *testing.T) {
	t.Parallel()

	first := &fakeStream{endErr: io.ErrUnexpectedEOF}
	second := &fakeStream{messages: []events.Message{containerEvent(events.ActionCreate)}, hold: true}
	conn := &scriptedConnector{scripts: map[string][]connectStep{
		"tcp://a:2376": {{stream: first}, {stream: second}},
	}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{{Name: "a", Address: "tcp://a:2376"}}, conn, rec)
	// One per subscription — events may have been missed while the stream
	// was down — and one for the create event on the new stream.
	got := rec.waitNotify(t, 3)
	stop()

	if diff := cmp.Diff([]string{"a", "a", "a"}, got); diff != "" {
		t.Errorf("notifications mismatch (-want +got):\n%s", diff)
	}
	if !first.wasClosed() {
		t.Error("first client was not closed after its stream ended")
	}
	logs := rec.logLines()
	if len(logs) != 2 {
		t.Fatalf("log lines = %q, want one 'lost' and one 'restored'", logs)
	}
	if !strings.Contains(logs[0], "unexpected EOF") || !strings.Contains(logs[1], "restored") {
		t.Errorf("log lines = %q, want the stream error then a restore notice", logs)
	}
}

func TestWatchAll_FailedConnectsBackOffAndLogOnlyOncePerOutage(t *testing.T) {
	t.Parallel()

	down := errors.New("connection refused")
	conn := &scriptedConnector{scripts: map[string][]connectStep{
		"tcp://a:2376": {
			{err: down},
			{stream: &fakeStream{pingErr: down}},
			{err: down},
			{stream: &fakeStream{hold: true}},
		},
	}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{{Name: "a", Address: "tcp://a:2376"}}, conn, rec)
	// No notify for the attempts that never subscribed; one once it's back.
	got := rec.waitNotify(t, 1)
	waitForLog(t, rec, "restored")
	stop()

	if diff := cmp.Diff([]string{"a"}, got); diff != "" {
		t.Errorf("notifications mismatch (-want +got):\n%s", diff)
	}
	if n := conn.callCount("tcp://a:2376"); n < 4 {
		t.Errorf("connect called %d times, want at least 4", n)
	}
	logs := rec.logLines()
	if len(logs) != 2 || !strings.Contains(logs[0], "connection refused") || !strings.Contains(logs[1], "restored") {
		t.Errorf("log lines = %q, want exactly one failure line for the whole outage and one restore line", logs)
	}
}

func TestWatchAll_OneHostDownDoesNotStopAnother(t *testing.T) {
	t.Parallel()

	conn := &scriptedConnector{scripts: map[string][]connectStep{
		"tcp://down:2376": {{err: errors.New("no route to host")}},
		"tcp://up:2376":   {{stream: &fakeStream{messages: []events.Message{containerEvent(events.ActionDestroy)}, hold: true}}},
	}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{
		{Name: "down", Address: "tcp://down:2376"},
		{Name: "up", Address: "tcp://up:2376"},
	}, conn, rec)
	got := rec.waitNotify(t, 2)
	stop()

	if diff := cmp.Diff([]string{"up", "up"}, got); diff != "" {
		t.Errorf("notifications mismatch (-want +got):\n%s", diff)
	}
}

func TestWatchAll_StreamThatFailsRightAfterSubscribingIsNotReportedRestored(t *testing.T) {
	t.Parallel()

	denied := errors.New("403 Forbidden")
	conn := &scriptedConnector{scripts: map[string][]connectStep{
		"tcp://a:2376": {
			{stream: &fakeStream{endErr: denied}},
			{stream: &fakeStream{endErr: denied}},
			{stream: &fakeStream{endErr: denied}},
		},
	}}
	rec := newRecorder()

	stop := runWatch(t, []config.Host{{Name: "a", Address: "tcp://a:2376"}}, conn, rec)
	rec.waitNotify(t, 3)
	deadline := time.Now().Add(2 * time.Second)
	for conn.callCount("tcp://a:2376") < 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stop()

	logs := rec.logLines()
	if len(logs) != 1 || !strings.Contains(logs[0], "403 Forbidden") {
		t.Errorf("log lines = %q, want exactly one failure line and no restore", logs)
	}
}

func waitForLog(t *testing.T, rec *recorder, sub string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range rec.logLines() {
			if strings.Contains(l, sub) {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no log line containing %q; got %q", sub, rec.logLines())
}

func TestNextDelay_DoublesUpToMax(t *testing.T) {
	t.Parallel()

	d := reconnectDelays{min: time.Second, max: 5 * time.Second}
	var got []time.Duration
	cur := d.min
	for range 5 {
		got = append(got, cur)
		cur = d.next(cur)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("delays mismatch (-want +got):\n%s", diff)
	}
}
