# TODO — veto future specs

Deferred work, tracked per project rules. None of this is in v1.

- [ ] fsnotify watch mode (instant reaction) behind config `watchMode=fsnotify`;
      polling stays the default and the fallback.
- [ ] Snapshot labels: `veto tag <name> [snap]`, `veto commit -m <msg>` analogue,
      `log` shows label/message.
- [ ] `veto log --since DUR` (user did not request it in v1; add on request).
- [ ] Content-addressed object store: identical blobs shared across snapshots
      and roots instead of per-snapshot mirror copies.
- [ ] Hash-verified change detection option (`verifyModified=true`) for filesystems
      with coarse timestamps (FAT), at higher I/O cost.
- [ ] Rename detection in `log`/`diff` (currently delete+add in v1).
- [ ] Encryption at rest for the dest store.
- [ ] Remote/network destinations (S3, SFTP, rsync-style).
- [ ] Interactive restore prompts (per-file overwrite confirm in TTY).
- [ ] `veto gc` repack: reclaim space, merge/prune tombstoned entries.
- [ ] Watch multiple roots sharing one dest when dest is outside all roots.
- [ ] Test the EMLINK path. Forcing the hardlink-count limit needs a filesystem
      with a tiny link maximum (or a wrapper around os.Link); v1 covers the
      logic by code review and the fresh-base warning, not by an automated test.
- [ ] Unit-test the `diff` text renderer and `status` output formatting. The
      name-status path is covered indirectly by the engine tests; the unified
      diff text is not.

## Decisions recorded

- 2026-12-09: no silent copy fallback. Changed/new files are always copied
  in (crash-safe via temp+rename); hardlinks only link snapshot→snapshot
  inside the store. At store creation veto probes dest with a real test
  hardlink and fails loudly if the filesystem has no hardlink support
  (FAT/exFAT/shares). The single exception is the EMLINK hardlink-count
  limit: on EMLINK that file is copied fresh from the previous snapshot as
  a new base, with one warning per snapshot (required handling, logged).
