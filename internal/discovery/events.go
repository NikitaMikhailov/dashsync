package discovery

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/NikitaMikhailov/dashsync/internal/config"
)

// eventStream is what WatchAll needs from a connected Docker client: a
// cheap liveness check, the event stream itself, and releasing the
// connection. *client.Client satisfies it.
type eventStream interface {
	Ping(ctx context.Context, options client.PingOptions) (client.PingResult, error)
	Events(ctx context.Context, options client.EventsListOptions) client.EventsResult
	Close() error
}

// eventsConnector connects to one host's Docker daemon for watching. A
// separate type from dockerConnector only because the client it returns
// needs a different method set.
type eventsConnector func(ctx context.Context, address, tlsCA, tlsCert, tlsKey string) (eventStream, error)

func connectEvents(_ context.Context, address, tlsCA, tlsCert, tlsKey string) (eventStream, error) {
	return NewDockerClientForHost(address, tlsCA, tlsCert, tlsKey)
}

// reconnectDelays bounds the exponential backoff between attempts to
// reopen one host's event stream.
type reconnectDelays struct {
	min, max time.Duration
}

// next doubles cur, capped at max.
func (d reconnectDelays) next(cur time.Duration) time.Duration {
	return min(2*cur, d.max)
}

const (
	minReconnectDelay = time.Second
	maxReconnectDelay = 30 * time.Second
)

// watchedActions are the container events that can change what dashsync
// renders: a container appearing or disappearing, being renamed, or
// starting/stopping (a stopped container has no published ports, which
// changes an auto-detected URL). See docs/decisions/012-watch-mode.md.
func watchedActions() []string {
	return []string{
		string(events.ActionCreate),
		string(events.ActionStart),
		string(events.ActionDie),
		string(events.ActionDestroy),
		string(events.ActionRename),
	}
}

// healthyAfter is how long a stream has to stay open, without delivering
// an event, to count as restored: long enough that a daemon which accepts
// the request and then drops it straight away isn't reported as back.
const healthyAfter = 10 * time.Second

// WatchAll subscribes to every host's Docker event stream concurrently and
// calls notify(hostName) once each subscription is in place — including the
// first, since anything that changed before it was isn't covered by an
// event — and again for each relevant container event after that. Events
// from a window when a stream was down are never replayed, which is why
// every (re)subscription notifies. It never returns before ctx is done,
// reconnecting a failed host with exponential backoff; one host being
// down doesn't affect the others.
//
// logf reports a host's stream going down (once per outage, not once per
// failed retry) and coming back. notify and logf are called from several
// goroutines at once.
//
// Events are only a trigger: nothing about the event itself is passed on.
// The caller is expected to run a full discovery in response.
func WatchAll(ctx context.Context, hosts []config.Host, notify func(host string), logf func(format string, args ...any)) {
	watchAll(ctx, hosts, notify, logf, connectEvents,
		reconnectDelays{min: minReconnectDelay, max: maxReconnectDelay}, healthyAfter)
}

func watchAll(
	ctx context.Context,
	hosts []config.Host,
	notify func(host string),
	logf func(format string, args ...any),
	connect eventsConnector,
	delays reconnectDelays,
	healthyAfter time.Duration,
) {
	var wg sync.WaitGroup
	for _, h := range hosts {
		w := hostWatcher{host: h, notify: notify, logf: logf, connect: connect, healthyAfter: healthyAfter}
		wg.Go(func() { w.run(ctx, delays) })
	}
	wg.Wait()
}

// hostWatcher keeps one host's event stream open.
type hostWatcher struct {
	host         config.Host
	notify       func(host string)
	logf         func(format string, args ...any)
	connect      eventsConnector
	healthyAfter time.Duration

	// failing is true from a failure being logged until a stream proves
	// healthy again, so an outage is logged once, not once per retry.
	failing bool
}

func (w *hostWatcher) run(ctx context.Context, delays reconnectDelays) {
	delay := delays.min
	for {
		healthy, err := w.streamOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if !w.failing {
			w.logf("host %q: event stream: %v (reconnecting)", w.host.Name, err)
			w.failing = true
		}
		if healthy {
			delay = delays.min
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = delays.next(delay)
	}
}

// markHealthy records that the current stream is doing its job, logging the
// end of an outage if there was one.
func (w *hostWatcher) markHealthy() {
	if w.failing {
		w.logf("host %q: event stream restored", w.host.Name)
		w.failing = false
	}
}

// streamOnce opens one host's event stream and reads it until it ends. It
// notifies once the subscription is in place (client.Events returns only
// after the daemon has answered the request), not before, so the sync that
// notification triggers can't miss an event from the gap between the two.
//
// healthy reports whether the stream did useful work — delivered an event,
// or stayed open for healthyAfter — which is what lets the caller reset its
// backoff and stop reporting an outage, without a daemon that accepts the
// request and then fails it every time being retried at the minimum delay
// (and announced as restored) forever.
//
// The returned error is never nil: a stream that ends always ends for a
// reason, even if Docker's client closes the error channel without one.
func (w *hostWatcher) streamOnce(ctx context.Context) (healthy bool, err error) {
	h := w.host
	var tlsCA, tlsCert, tlsKey string
	if h.TLS != nil {
		tlsCA, tlsCert, tlsKey = h.TLS.CA, h.TLS.Cert, h.TLS.Key
	}

	c, err := w.connect(ctx, h.Address, tlsCA, tlsCert, tlsKey)
	if err != nil {
		return false, err
	}
	defer c.Close() //nolint:errcheck // nothing actionable to do with a Close error on a client being discarded

	// Checked before subscribing so an unreachable host fails here, without
	// a notify — otherwise every retry against a host that's down would
	// trigger a full sync that can only fail the same way.
	if _, err := c.Ping(ctx, client.PingOptions{}); err != nil {
		return false, fmt.Errorf("ping: %w", err)
	}

	// The stream's own goroutine only exits once ctx is done or the
	// response body errors, so it gets a ctx this function cancels on
	// every return path — otherwise a return from here would leak it.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	result := c.Events(streamCtx, client.EventsListOptions{
		Filters: make(client.Filters).
			Add("type", string(events.ContainerEventType)).
			Add("label", "dashsync.enable=true").
			Add("event", watchedActions()...),
	})
	w.notify(h.Name)

	healthyTimer := time.NewTimer(w.healthyAfter)
	defer healthyTimer.Stop()
	for {
		select {
		case <-result.Messages:
			healthy = true
			w.markHealthy()
			w.notify(h.Name)
		case <-healthyTimer.C:
			healthy = true
			w.markHealthy()
		case err := <-result.Err:
			if err == nil {
				err = errors.New("stream closed")
			}
			return healthy, err
		}
	}
}
