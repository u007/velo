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
- **Config files:** ignore `.vetoignore` only; `.vetoconf.conf` stays
  snapshotted.
- **Store:** go straight to content-addressed objects (format 2); keep a
  `veto migrate` path from the v1 mirror layout, and read v1 stores.
- **Encryption:** AES-CTR + HMAC-SHA256 (encrypt-then-MAC), deterministic
  per-object key/IV derived from the identity hash so CAS dedup still works;
  key file lives **outside** the store. Deterministic encryption leaks
  equality of identical files — documented trade-off for dedup.
- **Remote:** shell out to `rclone` for `veto push` / `veto pull`; fail
  loudly if `rclone` is missing.
