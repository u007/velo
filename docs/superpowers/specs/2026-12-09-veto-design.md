# veto — hardlink-incremental directory versioning — design spec

Date: 2026-12-09 · Status: approved brief (user-supplied requirements) · Binary: `veto`

## 1. Purpose

`veto` is a small Go CLI that versions any directory: it polls the directory,
snapshots changed files into a backup store, keeps a bounded history, and
lets you inspect, diff, read (whole or chunked), and restore files/folders
back out — git-style subcommands, one binary.

Non-goals (v1): continuous fsnotify watching (polling only), encryption,
compression, remote/object storage, nested-root overlap, symlink trees.

## 2. Commands (single binary, git-style)

| Command | Behavior |
|---|---|
| `veto init [path]` | Create dest store + `.vetoconf.conf` template if missing (idempotent). |
| `veto watch [paths...]` | Poll loop. Long-running; SIGINT/SIGTERM graceful. |
| `veto once [paths...]` | One scan+snapshot. No changes → no new snapshot (exit 0). |
| `veto status [path]` | Root, dest, latest snapshot, pending add/modify/delete vs latest. `--short`: `A/M/D  path` lines only. |
| `veto list [--short] [--limit N] [--skip N]` | Snapshots newest→oldest, sorted, paginated (default limit 50; `--limit 0` = all). `--short` = id only per line. |
| `veto log [--oneline\|--short\|--name-status] [--limit N] [--skip N] [path...]` | Change history. Default: blocks. `--oneline`: one line/snapshot `<id> <date> +A ~M -D`. `--short`/`--name-status`: one line/file `A  path` (git status --short style). Path filter keeps snapshots touching that file/dir (dir matches everything under it; renames show as delete+add). |
| `veto show <snap> [path...] [--short]` | Changes introduced by snap vs previous (from meta). With exactly one file path and no `--short`, prints content. `show <snap>:<path>` also works. |
| `veto diff [snapA [snapB]] [path...] [--short]` | Text unified diff; binary/oversized reported, not dumped. 0 snaps: working tree vs latest. 1 snap: snap vs working tree. `--short`: name-status lines only. |
| `veto cat <ref> [path] [--hash H] [--file F] [--range A:B]` | Print file bytes to stdout. Ref = content-hash (full/prefix ≥4), snapshot id, or `snap:path`. Byte ranges read chunks via Seek (constant memory). |
| `veto restore\|checkout <snap> [paths...] [--to DIR] [--overwrite]` | Restore files/folders as real copies. Refuses differing existing files without `--overwrite` (identical = no-op skip). Hash form: `restore --hash H --file F`. |
| `veto prune` | Delete snapshots older than retention (never the latest). |
| `veto verify [snap]` | Re-hash stored files vs manifest; report corruption, non-zero exit if any. |
| `veto hash <file>` | Print SHA-256 of a working file (git hash-object analogue). |
| `veto version`, `veto help`, `veto <cmd> --help` | Version / usage. `veto` with no args = `watch` on `.`. |

Flags may appear before or after positional paths; `--` ends flag parsing
(paths beginning with `-` are safe after it). Repeatable: `--include`,
`--ignore`, `--root` (watch/once/init only; alternative to positional roots).
Unrequested behavior flags are deliberately excluded (`--force`,
`--include-binary`, `--include-large`, `--end`): binary/size gates are
lifted via config `ignoreBinary=false` / `maxSize=0` (or larger), and
ranges use `--range A:B`. `--overwrite` is kept: restore safety needs it.

Listings (`list`, `log`) are always sorted newest→oldest and support
`--skip N`/`--limit N` pagination.

## 3. Configuration

Precedence: built-in defaults < config file < CLI flags.
Config file: explicit `--config`, else `<root>/.vetoconf.conf` if present.
Flat `key = value`, `#` comments.
`.vetoignore` in the root adds ignore patterns (gitignore subset, §5).

| Key | Default |
|---|---|
| `interval` | `12s` |
| `dest` (alias `backup`) | `.veto` (inside root → same volume) |
| `retention` | `7d` (168h); `0` = keep forever |
| `workers` | `20` |
| `maxSize` | `20MB` (= 20 MiB; `0` = unlimited) |
| `ignoreBinary` | `true` |
| `ignore`, `include` | repeatable / comma lists |

Durations accept `d`/`w` in addition to Go units (`7d`, `2w`, `30m`).
Sizes accept `B KB MB GB KiB MiB GiB` (binary multiples) or a bare byte count.
List values split on commas outside quotes; double-quoted segments support
`\"`, `\\`, `\,` escapes — paths with spaces/commas stay intact. CLI flag
values are single argv tokens (shell quoting handles the rest); prefer
`--flag=value` for symbol-heavy paths. CLI `--ignore-binary=false` also
lifts the binary gate.

Multiple roots: positional paths or repeated `--root`. Each root gets its
own store and per-root config. Relative `dest` resolves under its root;
dest inside a root is always excluded from that root's scan.

## 4. Storage layout & snapshots

```
<dest>/
  LAST                  # text: latest snapshot id
  meta/<snapshot-id>.json
  snapshots/<id>/...    # mirror tree of root at snapshot time
  .lock                 # held by `watch` via OS advisory lock (flock/LockFileEx), not a stale-prone pid file
```

Snapshot id: UTC timestamp `20060102T150405.000Z` (+ `-1` suffix if taken —
multiple snapshots/sec stay unique). Meta JSON: id, createdAt, root, counts,
entries `{path, hash (sha-256, empty for dirs), size, mode, mtimeUnixNano}`
and **precomputed changes** `{added, modified, deleted}` vs the previous
snapshot — so `log`/`show` never re-diff manifests. Renames appear as
delete+add (v1). Snapshots are built in `snapshots/.tmp-<id>-<pid>` and
renamed into place (atomic publish); stale `.tmp-*` cleaned at start.
`LAST`/meta written via temp+rename.

Incremental algorithm:
1. Scan root (WalkDir, metadata only) → fingerprints `rel → size,mtime,mode`.
   Detection is size+mtime only — a same-size edit landing within the
   filesystem's timestamp granularity (FAT, some Windows setups) can be
   missed; this is accepted for low-I/O v1 and documented.
2. Diff vs latest manifest fingerprints: unchanged → **hardlink previous
   snapshot → new snapshot (both inside the store: safe)**. Deletions drop out.
   If nothing changed, no snapshot is created (exit 0, no new id) — this also
   slows hardlink-count growth.
3. Changed/new files go to a worker pool (default 20 concurrent):
   - per-path mutex: a path being copied stalls concurrent snapshot work
     for it; the sequential watcher coalesces ticks during a copy into
     exactly one follow-up pass (no snapshot pile-up).
   - **never hardlink the live source into the store** — in-place editor
     saves would silently rewrite history. Changed/new files are always
     copied into the store crash-safely: stream copy+hash to a temp file in
     the destination directory, re-stat the source (changed mid-copy →
     retry ≤2, then warn), chmod temp read-only, rename into place. If the
     resulting hash equals the previous entry's, the copy is replaced by a
     link to the previous snapshot's file.
   - copy still failing after retries: if a previous version exists, carry
     it forward (link previous snapshot) and mark the entry `skipped:true`
     in meta — it must never appear as deleted in `log`. New files that
     fail are omitted with a warning.
   - hardlink-count limit: a never-changing file gains one link per
     snapshot (NTFS ≈1023, ext4 ≈65000 → EMLINK). On EMLINK, copy the file
     fresh from the previous snapshot as a new base (one warning per
     snapshot, logged — required handling, not a silent fallback).
4. Publish snapshot, update watcher baseline, prune expired (retention by
   creation time; latest never pruned). Store files are chmod read-only
   after writing (original mode kept in meta, restored on checkout) so an
   accidental edit inside the store cannot corrupt every linked snapshot.

Regression test (required): write file → snapshot → overwrite in place →
old snapshot's hash/content unchanged, and old snapshot file is not the
same inode as the live source; unchanged files across two snapshots are
the same inode (hardlink reuse).

### Windows judgement

Hardlinks work on Windows NTFS *within one volume* for files (not dirs).
Both snapshots always live inside the same dest store, so a cross-volume
dest can never make a snapshot→snapshot link fail. Links fail only when
the dest filesystem has no hardlink support at all (FAT, exFAT, some
network shares). veto therefore defaults dest to `./.veto` inside the
watched root, and at store creation it probes the dest with a real test
hardlink: if the probe fails, veto exits loudly with an error telling the
user to pick a dest on NTFS/ext4/apfs. There is no silent copy fallback.
The one exception is the hardlink-count limit (EMLINK): a never-changing
file gains one link per snapshot (NTFS ≈1023 links/file → about 3.4 hours
at 12s ticks with a change every tick), so on EMLINK veto copies that file
fresh from the previous snapshot as a new base and logs one warning per
snapshot. Restores always copy (never link into/out of the store) so
editing restored files cannot corrupt history. v1 never links the live
source, so no platform can corrupt history via in-place saves.

## 5. Filtering

Evaluation (last matching ignore pattern wins, gitignore subset):
built-in defaults → `.vetoignore` → config `ignore` → CLI `--ignore`.
Patterns: no slash = basename at any depth; slash = anchored to root;
trailing `/` = dirs only; `!` negates; `* ? ** [..]` per segment.

Default ignored dirs: `.git .hg .svn node_modules bower_components
__pycache__ .pytest_cache .mypy_cache .ruff_cache .tox .nox .venv venv
.idea .cache dist build target .next .nuxt .turbo .parcel-cache coverage
.nyc_output`. Default ignored files: `.DS_Store Thumbs.db desktop.ini
*.pyc *.pyo *.class *.tmp *.swp *~`. `.env` / `.env.*` are **not** ignored
(`venv`/`.venv` dir patterns never match the `.env` file).

Binary: first ≤512 bytes containing NUL ⇒ binary; skipped when
`ignoreBinary=true`. Size: files `> maxSize` skipped. Both are overridden
by explicit `--include <path>` (include also beats ignore, and ignored
parent dirs are still descended when an include may match beneath them).
Symlinks: link-to-file snapshotted as target content; link-to-dir skipped.
FIFOs/sockets/devices skipped.

## 6. History, hashing, chunked reads

- Content hash: SHA-256 hex. `cat`/`restore` accept full hash or
  unambiguous prefix (≥4 chars), optionally narrowed by `--file <name>`
  (exact rel path, or basename when no slash). Ambiguity is an error
  listing candidates — never a guess. Same hash+path in newer snapshots
  is the newest.
- `cat` forms: `veto cat <hash>`, `veto cat <hash-prefix> <path>`,
  `veto cat --hash abc --file src/main.go`, `veto cat <snap>:<path>`,
  `veto cat <snap> <path>`.
- Chunks: `--range START:END` (END exclusive;
  `START:` = to EOF). Seek + LimitReader — bytes before START never read.
- `log --short`/`--name-status`: `A  path` / `M  path` / `D  path` per file.
  `log --oneline`: `<id> <date> +A ~M -D` per snapshot.
- `diff`: bounded line diff (caps: 4000 lines / 1 MiB per side, LCS product
  bounded; beyond → summary). Binary: `Binary files differ`.

## 7. Resource posture

Low memory: streaming hash/copy with pooled buffers, ≤1 manifest + diff
working set in RAM beyond caps, no whole-file buffering except bounded diff.
Low I/O: unchanged files fingerprinted by size+mtime only; hash reads only
for changed/new files (or explicit `verify`); snapshot→snapshot hardlinks
cost no data reads. Polling (12s default) trades instant reaction for zero
watcher overhead and identical cross-platform behavior.

## 8. Safety

- Restore never overwrites a differing existing file without `--overwrite`;
  identical files are no-ops. Restored files are copies — the store can
  never be mutated through them.
- Atomic publish; crash leaves at most `.tmp-*` (cleaned next start).
- `dest == root` refused; dest-inside-root excluded from scan.
- Single-writer: `watch` holds an OS-level exclusive advisory lock on
  `.lock` in dest (`flock` on Unix, `LockFileEx` on Windows); a crash
  releases it automatically, and a second `watch` on the same dest exits
  with an error. One-shot commands may run alongside watch.
- Restore/cat reject manifest or argument paths that are absolute or
  contain `..` segments (path traversal defense for hand-edited metas).

## 9. Build & suggested future specs (in TODO.md)

Build-order acceptance: snapshot engine → log/show/--short → cat/restore →
diff/verify/prune. Future: fsnotify mode, snapshot labels/messages,
content-addressed dedup across roots, encryption at rest, remote dests,
interactive restore prompts, repack/GC. Tracked in `TODO.md`.

## 10. Acceptance checks

Builds linux+windows (`make build-all`); unit tests for config
parsing/escaping, filter precedence incl. `.env`, binary/size gates,
hardlink reuse (same inode), in-place-overwrite integrity, retention
pruning, `--skip/--limit` pagination, short/oneline formats, hash-prefix
cat with ranges, restore incl. overwrite refusal; smoke: `veto init` +
`veto once` + edit + `veto watch` tick + `veto log/show/diff/cat/restore`
round-trip on a temp tree.
