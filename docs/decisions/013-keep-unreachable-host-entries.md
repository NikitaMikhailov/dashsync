# 013 — Keep an unreachable host's entries instead of removing them

## Context

With more than one Docker host, a host that fails discovery is a warning,
not an error (ADR 005), and the run carries on with the others. The merge
then removed every managed entry it didn't see this run, including every
entry from the failed host. So one SSH timeout wiped a host's services from
the dashboard until the next successful run. With cron that was an
occasional blip. With `watch` (ADR 012), which syncs on every container
event, a flaky host makes the file flap, and ADR 012 listed this as a known
limitation.

The merge couldn't do better because a marker only recorded
`id=<hash> content=<hash>`. The id is a one-way hash of (host, container),
so nothing in the file says which host an entry came from.

## Decision

**Markers record the source host:**
`# dashsync:managed id=… host=… content=…`. The host name is
path-escaped (`nas box` → `nas%20box`), because host names are
free-form config and the marker is split on whitespace when parsed. A
service with no source host gets no `host=` field.

**The merge keeps an entry whose host failed this run.** `sync` and
`watch` pass the hosts named in their per-host warnings to
`merge.Options.UnreachableHosts`. The removal pass skips any managed entry
whose marker names one of them, and reports no change for it. The entry
stays as last written: not removed, not updated. A service that is gone
from a host that did answer is still removed as before. If every host
fails, the run aborts without writing anything, as it already did.

**Existing files are upgraded in place, once.** A marker without `host=`
gets the field the next time its service is seen. It keeps its old
`content=` fingerprint, so a hand edit made before the upgrade is still
detected as one. When that's the only difference, the entry is reported as
`updated`; a hand-edited entry is upgraded too but reported as the
`conflict` it already was. A `host=` that doesn't unescape (a mangled
hand edit) is treated as missing and rewritten the same way, rather than
making the entry look unmanaged, which would duplicate the service. A file written by an older version therefore shows one round
of `~ … (updated)` lines on its first run with this version, and is
idempotent again after that. 
## What "unreachable" covers, and what it doesn't

- A host that's configured and fails (connection refused, timeout, SSH
  error, a `ContainerList` error) is unreachable: its entries are kept.
- A host removed from `dashsync.yaml` is not tried at all, so it isn't
  "unreachable". Its entries are removed on the next run. This is how a
  host that's gone for good gets cleaned up: take it out of the config.
- A container that moves to another host while its old host is down
  shows up twice until the old host answers again: once under the new
  host, and once as the old host's kept entry. The ID hashes the host, so
  the two can't be recognized as the same service.
- A file written by an older version has no `host=` yet. If a host is down
  on the very first run with this version, its entries are still removed,
  because nothing attributes them to that host. Every run after that is
  covered.
- A host that stays in the config but never comes back keeps its last
  entries indefinitely, and the warning repeats on every run. That's
  deliberate: dashsync can't tell "down for an hour" from "decommissioned",
  and dropping entries is the worse guess for a dashboard.

## Alternatives considered

- **Keep last run's services in a state file.** Rejected: dashsync keeps no
  state besides the output file (CLAUDE.md, ADR 012).
- **Make the id reversible (host in clear text instead of hashed).** It
  would change every existing id, so every entry would be removed and
  re-added on upgrade, losing their positions and hand-edit fingerprints.
  Adding a separate field upgrades in place.
- **A grace period before removal.** It needs a timestamp per entry, which
  is state again, and it only shortens the window rather than closing it.
