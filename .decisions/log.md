# Decisions

## 2026-12-10 — post-v1 feature pass (user-approved)

Scope answers, recorded verbatim as selected:

- **Git:** init repo and commit the v1 tree before changes.
- **Bundles now:** A (quick wins), B (correctness tests), C (format marker),
  D (fsnotify), E (verifyModified), F (multi-root support), G (restore
  prompts). Plus all three "deferred" bets: encryption, CAS, rclone remote.
- **fsnotify:** strict — fail loudly if the watcher cannot start; events
  trigger a full scan (300ms quiet window, 5s cap); dest ignored.
- **Rename detection:** display-time only, unique-hash matching in
  log/show/diff; skip empty and gated files.
- **Snapshot IDs:** keep full IDs, accept any unique prefix.
- **EMLINK test:** link function lives on `Store`; tests inject failure.
- **verifyModified:** config-only, default off.
- **Restore prompts:** `x/term` IsTerminal, per-file prompt; non-TTY keeps
  refuse-unless-`--overwrite`.
- **Multi-root:** keep one store per root (no shared-dest namespacing).
- **Prune vs tags:** retention wins — tagged snapshots are pruned when
  expired, and dangling tags are cleaned.
- **Config files:** ignore `.veloignore` only; `.veloconf.conf` stays
  snapshotted.
- **Store:** go straight to content-addressed objects (format 2); keep a
  `velo migrate` path from the v1 mirror layout, and read v1 stores.
- **Encryption:** AES-CTR + HMAC-SHA256 (encrypt-then-MAC), deterministic
  per-object key/IV derived from the identity hash so CAS dedup still works;
  key file lives **outside** the store. Deterministic encryption leaks
  equality of identical files — documented trade-off for dedup.
- **Remote:** shell out to `rclone` for `velo push` / `velo pull`; fail
  loudly if `rclone` is missing.

### fsnotify rules (approved 2026-12-10, applied in t24)

1. Apply the ignore filter before adding watches; never watch ignored dirs
   or anything under dest.
2. One watcher per process for all roots (inotify max_user_instances ~128).
3. Strict failure on watch-limit errors: Linux ENOSPC (inotify
   max_user_watches) and EMFILE (ulimit -n) exit with an error naming the
   limit to raise.
4. On `fsnotify.ErrEventOverflow`, log a warning and run a full scan.
5. macOS kqueue costs one fd per watched file and dir; polling stays the
   default there and fsnotify is opt-in, with the fd cost documented.
6. README documents that network mounts (NFS/SMB) and some container mounts
   deliver no events; use polling there.
7. Test that watcher registration never includes dest or ignored dirs.

Implementation note: events only trigger the same full scan polling uses, so
atomic saves and renames need no special handling.

Rule 1 exception (recorded): an ignored directory is watched only when an
anchored negation or an include may match beneath it (`Filter.MayDescend`),
because snapshot scanning itself descends there. Without that exception a
re-included file inside an ignored directory would never be seen by the
watcher. All other ignored directories and everything under dest are never
watched.

## 2026-12-10: online GC and rclone verify

- GC and prune take a short-lived `.write.lock` instead of the long-lived
  `.lock`, and snapshot passes hold it for the mutation phase. Internal calls
  use `gcLocked`/`pruneLocked`, so a pass never relocks itself (no deadlock).
- CLI `gc`/`prune` block briefly on `.write.lock` rather than refusing, so
  they run while `velo watch` is active. The 10-minute grace window stays as
  extra protection.
- `push`/`pull --verify` runs `rclone check --one-way` after sync, excluding
  `.lock`/`.write.lock`; any mismatch exits non-zero.

## 2026-12-11: Ctrl-C during watch

- `watch` used to turn only the first SIGINT into a graceful stop, and its
  handler goroutine then exited, so later Ctrl-Cs did nothing while a long
  snapshot pass kept running.
- The first SIGINT now closes the stop channel and the pass observes it while
  scanning and between files. An interrupted pass writes no manifest; objects
  already stored stay unreferenced and `gc`/`prune` collect them after the
  usual 10-minute grace window.
- A second SIGINT prints a notice and exits 130 immediately. This is safe:
  store locks are `flock`s (released by the OS on exit) and every write goes
  through temp+rename, so nothing is left half-written.
- A stop lands between files, not inside one file copy; a very large single
  file finishes copying before the pass aborts, so the forced exit stays the
  escape hatch. Tracked in TODO.md.
