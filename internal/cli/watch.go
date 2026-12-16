package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/NikitaMikhailov/dashsync/internal/config"
	"github.com/NikitaMikhailov/dashsync/internal/diff"
	"github.com/NikitaMikhailov/dashsync/internal/discovery"
)

// eventWatcher streams Docker events until ctx is done, calling notify
// whenever a sync is needed and logf for stream-health messages.
type eventWatcher func(ctx context.Context, notify func(host string), logf func(format string, args ...any))

// eventSource loads the hosts in configPath and returns a watcher for them.
// Loading is separate from watching so a broken config fails the command
// before the loop starts, not inside a goroutine.
type eventSource func(configPath string) (eventWatcher, error)

// dockerEvents is the real eventSource, backed by discovery.WatchAll.
func dockerEvents(configPath string) (eventWatcher, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, notify func(string), logf func(string, ...any)) {
		discovery.WatchAll(ctx, cfg.Hosts, notify, logf)
	}, nil
}

// maxDelayFactor caps how long a burst of events can postpone a sync, as
// a multiple of --debounce. See docs/decisions/012-watch-mode.md.
const maxDelayFactor = 10

// failureRetryDelay is how soon a sync that failed for any reason other
// than lock contention is tried again, without waiting for another event.
const failureRetryDelay = 30 * time.Second

func newWatchCmd(discover discoverFunc, events eventSource) *cobra.Command {
	renderers := newRenderers()

	var format, hostAddr, configPath, outputPath, conflict string
	var debounce, resync time.Duration

	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Keep a dashboard config in sync as Docker containers change",
		Long: "watch runs the same idempotent merge as `sync --output-path`, once at\n" +
			"startup and again whenever Docker reports a dashsync-enabled container\n" +
			"being created, started, stopped, renamed, or removed. Events only trigger\n" +
			"a full sync; they're never applied incrementally.\n\n" +
			"A burst of events (docker compose up) waits for --debounce of quiet, up to\n" +
			"10x --debounce in total. A full sync also runs every --resync-interval,\n" +
			"and whenever a host's event stream (re)connects, to catch anything missed.\n\n" +
			"The file is only rewritten when its content actually changes. A failed\n" +
			"sync is logged and retried 30s later (or on the next event); SIGINT or\n" +
			"SIGTERM stops watch without writing a half-finished run.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if outputPath == "" {
				return errors.New("watch needs --output-path: it only makes sense writing to a file")
			}
			renderer, ok := renderers[format]
			if !ok {
				return fmt.Errorf("unsupported --format value %q: want one of %s", format, formatNames(renderers))
			}
			mr, ok := renderer.(mergeableRenderer)
			if !ok {
				return fmt.Errorf("--format %q doesn't support --output-path yet (no idempotent merge implemented for it)", format)
			}
			conflictPolicy, err := parseConflictPolicy(conflict)
			if err != nil {
				return err
			}
			if debounce <= 0 {
				return fmt.Errorf("--debounce must be positive, got %s", debounce)
			}
			if resync < 0 {
				return fmt.Errorf("--resync-interval must be 0 (disabled) or positive, got %s", resync)
			}

			watchEvents, err := events(configPath)
			if err != nil {
				return err
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			// Once the first signal has started shutdown, restore default
			// handling so a second one kills the process instead of being
			// swallowed while a stuck run finishes.
			context.AfterFunc(ctx, stop)

			out := &lockedWriter{w: cmd.OutOrStdout()}
			errOut := &lockedWriter{w: cmd.ErrOrStderr()}

			first := true
			syncOnce := func(ctx context.Context) error {
				release, err := acquireLock(outputPath, true)
				if err != nil {
					return err
				}
				defer release() //nolint:errcheck // same as sync: nothing useful to do with a failed unlock

				existing, merged, changes, err := mergeIntoFile(ctx, errOut, discover,
					hostAddr, configPath, outputPath, mr, conflictPolicy)
				if err != nil {
					return err
				}
				changed := !bytes.Equal(existing, merged)
				if changed || first {
					if err := diff.Print(out, changes); err != nil {
						return err
					}
				}
				first = false
				if !changed {
					return nil
				}
				// A shutdown that cancelled discovery partway leaves the
				// hosts still in flight as warnings, not errors. Their
				// upgraded entries would be kept (ADR 013), but legacy
				// ones wouldn't, and a half-finished discovery isn't worth
				// writing anyway.
				if err := ctx.Err(); err != nil {
					return err
				}
				return writeAtomic(outputPath, merged)
			}

			trigger := make(chan struct{}, 1)
			notify := func(string) {
				select {
				case trigger <- struct{}{}:
				default: // a sync is already pending; it will see this change too
				}
			}
			logf := func(format string, args ...any) {
				fmt.Fprintf(errOut, format+"\n", args...)
			}

			var wg sync.WaitGroup
			wg.Go(func() { watchEvents(ctx, notify, logf) })
			runWatchLoop(ctx, trigger, watchTiming{
				debounce: debounce,
				maxDelay: maxDelayFactor * debounce,
				resync:   resync,
				retry:    failureRetryDelay,
			}, syncOnce, errOut)
			wg.Wait()
			return nil
		},
	}

	cmd.Flags().StringVar(&format, "format", "homepage", "dashboard format to render")
	cmd.Flags().StringVar(&outputPath, "output-path", "", "file to keep in sync (required)")
	cmd.Flags().StringVar(&conflict, "conflict", "preserve",
		`what to do with a managed entry hand-edited since dashsync last wrote it: "preserve" (default), "overwrite", or "fail"`)
	cmd.Flags().DurationVar(&debounce, "debounce", 2*time.Second,
		"how long Docker must stay quiet after an event before a sync runs")
	cmd.Flags().DurationVar(&resync, "resync-interval", 5*time.Minute,
		"run a full sync this often even without events (0 disables)")
	addHostAddrFlag(cmd, &hostAddr)
	addConfigFlag(cmd, &configPath)

	return cmd
}

// watchTiming holds runWatchLoop's delays: debounce after each event,
// maxDelay from the first event of a burst at most, an unconditional
// resync every resync (0 disables it), and retry after a failed sync.
type watchTiming struct {
	debounce, maxDelay, resync, retry time.Duration
}

// runWatchLoop runs syncOnce at startup, then after each debounced burst
// on trigger and on every resync tick, until ctx is done. A failed sync is
// logged to errOut and retried: after debounce if another process held the
// output file's lock (logged once per stretch of contention), after retry
// for anything else.
func runWatchLoop(ctx context.Context, trigger <-chan struct{}, timing watchTiming, syncOnce func(context.Context) error, errOut io.Writer) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	var resync <-chan time.Time
	if timing.resync > 0 {
		ticker := time.NewTicker(timing.resync)
		defer ticker.Stop()
		resync = ticker.C
	}

	// pendingSince is when the oldest event not yet covered by a sync
	// arrived; zero when nothing is pending. due means a sync is already
	// scheduled to run now and events mustn't push it back.
	pendingSince := time.Now()
	due := true
	lockContended := false

	schedule := func(after time.Duration) {
		now := time.Now()
		if pendingSince.IsZero() {
			pendingSince = now
		}
		if due {
			return
		}
		wait := min(after, pendingSince.Add(timing.maxDelay).Sub(now))
		timer.Reset(max(wait, 0))
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			schedule(timing.debounce)
		case <-resync:
			due = true
			timer.Reset(0)
		case <-timer.C:
			pendingSince, due = time.Time{}, false
			err := syncOnce(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				lockContended = false
				continue
			}
			if errors.Is(err, errLockHeld) {
				if !lockContended {
					fmt.Fprintln(errOut, "Error:", err, "(retrying)")
					lockContended = true
				}
				schedule(timing.debounce)
				continue
			}
			lockContended = false
			fmt.Fprintln(errOut, "Error:", err)
			pendingSince = time.Now()
			timer.Reset(timing.retry)
		}
	}
}

// lockedWriter serializes writes from watch's concurrent goroutines (the
// sync loop and every host's event stream) to one underlying writer.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
