# TODO — velo future work

Deferred work, tracked per project rules. v1 and the 2026-12-10 feature pass
are complete; these remain.

- [ ] Encryption key rotation: `velo rekey` to re-encrypt objects under a new
      master key, with a resumable record of progress.
- [ ] Optional non-deterministic encryption mode (random IV per object) for
      users who prefer no equality leak over CAS dedup. Would need a separate
      object id (e.g. random UUID) and loses cross-snapshot dedup.
- [ ] Encrypt paths/tree names (currently readable metadata).
- [ ] Encrypted legacy-store migration (currently refused: "migration is not
      supported").
- [ ] Real pty end-to-end test for the interactive restore prompt. The prompt
      parser and IO handling are unit-tested, and non-TTY refusal is covered;
      the `term.IsTerminal` gate itself is a library call with no automated test.
- [ ] Windows CI run for the hardlink probe and EMLINK path (the EMLINK test is
      `!windows`).
- [ ] One-time `push`/`pull --verify` run against a real rclone remote. rclone
      is absent on the dev host; fake-rclone tests cover argument construction
      and failure propagation, not rclone's own check output.
- [ ] `tag` mutations do not take `.write.lock`; a concurrent prune cleaning
      dangling tags can overwrite a tag write. Have tag writes take the same
      lock.
- [ ] Compression of large text objects before encryption (not requested).
- [ ] Ctrl-C granularity mid-copy: a stop is checked between files, so copying
      one very large file finishes before the pass aborts. A second Ctrl-C
      exits immediately in the meantime.
- [ ] shortcut: `findNestedGitignores` walks the tree once per `setupRoot`
      call, in addition to `Scan`'s own walk. For large trees this is a second
      full pass at startup. Consider reusing the snapshot walk to discover
      nested `.gitignore` files, or cache the result across passes.

## Decisions recorded

- 2026-12-09: no silent copy fallback. Changed/new files are always copied
  crash-safely (temp + rename); the dest is probe-checked for hardlink support.
  On the EMLINK hardlink-count limit, migration copies fresh with a warning.
- 2026-12-10: store format 2 is content-addressed (objects + manifests).
  Format 1 mirror stores remain readable and convert via `velo migrate`.
- 2026-12-10: encryption is deterministic (keyed IV derived from the identity)
  so CAS dedup survives; equality of identical files leaks by design.
- 2026-12-10: retention wins over tags; dangling tags are cleaned on prune.
- 2026-12-10: rename detection is display-time, unique-identity only, and
  skips empty/skipped files.
- 2026-12-10: fsnotify is strict (no poll fallback) and events trigger a full
  scan; polling remains the default on every platform.
- 2026-12-10: multi-root keeps one store per root (no shared-dest namespacing).
- 2026-12-10: `.veloignore` is never snapshotted; `.veloconf.conf` is.
- 2026-12-11: `watch` handles SIGINT mid-pass. Snapshot passes take a stop
  channel, check it while scanning and while storing files, and an interrupted
  pass writes no manifest; objects it already stored stay unreferenced and are
  collected by `gc`/`prune` after the 10-minute grace window. A second Ctrl-C
  exits 130, which is safe because
  locks are `flock`s released by the OS and all writes are temp+rename.

- [ ] Daemon log rotation, and a process-identity check before `daemon stop` signals a pid (a recycled pid could match). daemon.pid and daemon.log live in the store and are excluded from rclone sync.
