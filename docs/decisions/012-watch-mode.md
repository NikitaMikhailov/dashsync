# 012 — `watch`: a long-running sync driven by Docker events

## Context

Issue #31 asks for dashsync to run as a daemon and update the output file
as soon as Docker changes, the way homer-service-discovery does, instead
of waiting for the next cron tick.

The project's scope said "no daemon" until now. What that line was
guarding against is a daemon *with state of its own* — a database, a web
UI, a second source of truth next to the output file. A process that
does nothing but re-run the existing `sync` pipeline whenever Docker says
something changed has none of that: the output file stays the only state,
every write still goes through the same idempotent merge, and Docker is
still only read. The git-reviewed workflow keeps working unchanged for
anyone who wants it; `watch` is for the setups (a Homer or Dashy file
bind-mounted straight into the dashboard container, no git in between)
where "the dashboard is a few minutes stale" is the actual complaint.

## Decision

A new `dashsync watch --output-path FILE` subcommand. It takes the same
`--format`, `--conflict`, `--host-addr`, and `--config` flags as `sync`,
plus:

- `--debounce` (default `2s`): how long Docker has to stay quiet before a
  sync runs.
- `--resync-interval` (default `5m`, `0` disables): an unconditional full
  sync on a timer.

`--output-path` is required — a daemon printing a whole document to stdout
on every change has no use. `--dry-run` and `--check` aren't offered:
both describe one-shot runs, and a daemon that never writes is `inspect`
in a loop.

**Events are only a trigger, never a source of truth.** Each host's event
stream (`GET /events`, filtered to `type=container`,
`label=dashsync.enable=true`, and the `create`, `start`, `die`, `destroy`,
`rename` actions) does nothing but signal "something changed." The
response is always a full `sync` — the same discovery and merge as a
one-shot run — never an incremental patch built from the event payload.
That keeps one code path producing the file, and means a dropped or
reordered event can only delay an update (by at most
`--resync-interval`), never corrupt one. `start` and
`die` are in the list because a stopped container has no published ports,
which changes the auto-detected URL. `health_status` and `exec_*` are
left out: they're frequent and never change what gets rendered.

**Debounced, with a ceiling.** `docker compose up` on a ten-service stack
emits dozens of events within a second; one sync after the burst is the
right answer, not ten. The debounce resets on each event, but a sync is
never postponed by more than 10× `--debounce` from the first event of a
burst, so a container stuck in a restart loop can't starve every other
update.

**Every subscription triggers a sync, including the first.** Events from
before a stream was open are never replayed — that covers the startup
window (containers created while `watch` was still connecting) as much as
a reconnect after an outage. So each host notifies once its `/events`
request has been answered, never before: a sync triggered earlier could
finish its `ContainerList` before the subscription exists and miss
whatever happened in between. `watch` also syncs once immediately at
startup, without waiting for any host, so a slow or unreachable host
doesn't hold up the file for the others.

**Periodic resync covers what events can't.** Docker sends no heartbeat
on `/events`, so a half-open connection (a silently dropped SSH tunnel,
say) can sit there looking alive with nothing ever arriving on it. A full
sync every `--resync-interval` bounds how stale the file can get
regardless. `0` turns that off and leaves events as the only trigger; it
exists for setups that run their own resync, not as a sensible default.

**Reconnect with backoff, per host.** A host's stream ending (error or
EOF) is logged once, then retried with exponential backoff from 1s to
30s. A host only counts as restored — and its backoff only resets — once
its stream has delivered an event or stayed open for 10s; a daemon that
accepts `/events` and fails it straight away would otherwise be logged
as lost and restored on every retry. A failed `Ping` before subscribing
means no sync is triggered for that attempt, since it could only fail
the same way. One host being down never stops the others' streams, the
same isolation `DiscoverAll` gives one-shot runs (ADR 005).

**The lock is taken per sync run, not held for the daemon's lifetime.**
Holding `<output-path>.lock` exclusively forever would make every manual
`sync --check` against the same file fail for as long as the daemon
runs. Instead each run takes the lock the same non-blocking way `sync`
does (ADR 008); a run that finds it held by someone else logs that once
and retries after `--debounce` instead of exiting. The reverse still
applies: a `sync` or `sync --check` that lands inside one of `watch`'s
runs fails the same non-blocking way, with exit 1. A CI job gating on
`--check` against a file `watch` also writes will occasionally see that.

**Only writes when the bytes change.** A one-shot `sync` writes (and
rotates `.bak`) even with zero changes; a daemon doing that on every
`start` event would churn the file's mtime and overwrite the one backup
with an identical copy. `watch` skips the write when the merged document
equals what's already on disk. It prints the change summary only when it
writes — or on its first run, so persistent hand-edit conflicts are
reported once rather than on every event.

**Failures don't stop the daemon.** Docker unreachable, every host down,
a `--conflict fail` hit, a failed write: each is logged to stderr and the
sync is retried after 30s, or sooner if an event arrives. What does stop
it, before the loop starts: a bad flag, an unsupported `--format`, or a
`dashsync.yaml` that doesn't parse — mistakes no amount of waiting fixes.

**Shutdown never writes a partial result.** SIGINT/SIGTERM cancel the
in-flight run and end the process with exit 0, which is what
`docker stop` and systemd expect. A cancelled discovery returns the hosts
that already answered and reports the rest as warnings, so merging it
would remove the others' entries; the run checks for cancellation after
merging and skips the write. A second signal kills the process outright
instead of waiting for a stuck run.

**Event subscriptions follow the config at startup.** Each sync still
re-reads `dashsync.yaml` (same as `sync`), but which hosts have a stream
open is decided once. Adding a host means restarting `watch`.

## Known limitations

- **A host that's briefly unreachable loses its entries until it's back.**
  This is `sync`'s existing behavior — a failed host is a warning, and the
  merge removes managed entries it didn't see — but `watch` runs far more
  often, so a flaky host makes the file flap where cron would have hit the
  gap only occasionally. Not changed here: keeping a failed host's entries
  needs the merge to know which host each entry came from, and it would
  also keep entries for a host that's gone for good.
- **The output file has to be in a bind-mounted directory, not
  bind-mounted itself.** Writes are temp file plus rename (a new inode);
  a single-file bind mount stays pinned to the old inode and the dashboard
  never sees an update. Same as `sync`, but `watch` exists specifically for
  that dashboard-reads-the-file setup.

## Alternatives considered

- **`sync --interval`, no events.** Simpler, but it's cron with extra
  steps — the issue is specifically about reacting immediately, and
  cron already exists.
- **Apply events incrementally.** Faster on paper, but it's a second way
  to produce the file, one that has to get create/rename/destroy ordering
  right across hosts. A full discovery is one `ContainerList` per host;
  there's nothing to save.
- **Hold the lock for the whole run.** Rejected above: it turns a running
  daemon into "every other dashsync invocation on this file fails."

## Consequences

- CLAUDE.md's scope line now reads "no daemon with state of its own"
  instead of "no daemon."
- `github.com/moby/moby/api/types/events` joins the depguard allowlist —
  the same module as the already-approved `types/container`, not a new
  dependency.
- The published image can run `watch` as a long-lived container with
  `restart: unless-stopped` — no cron needed inside it.
