# velo — content-addressed directory versioning — design spec

Date: 2026-12-09 (v1) · Updated 2026-12-10 (format 2 feature pass) ·
Binary: `velo`

## 1. Purpose

`velo` snapshots any directory into a content-addressed store, keeps a bounded
history, and lets you inspect, diff, tag, read (whole or chunked) and restore
files and folders — git-style subcommands, one binary.

Non-goals: remote execution of snapshots, deduplication across unrelated
stores, Windows directory hardlinks, transparent filesystem mounting.

## 2. Commands

`init`, `watch`, `once`, `status`, `list`, `log`, `show`, `diff`, `cat`,
`restore` (`checkout` alias), `tag`, `prune`, `gc`, `verify`, `migrate`,
`push`, `pull`, `hash`, `version`, `help`. `velo` with no arguments runs
`watch` on `.`.

Flags may precede or follow positional paths; `--` ends flag parsing.
`list` and `log` are sorted newest first and paginated with `--skip`/`--limit`.
Repeatable flags: `--ignore`, `--include`, `--root`.

## 3. Configuration

Precedence: defaults < `<root>/.veloconf.conf` (or `--config`) < CLI flags.

Keys: `interval` (12s), `dest` (`.velo`), `retention` (1d, 0 = forever),
`workers` (20), `maxSize` (20MB, 0 = unlimited), `ignoreBinary` (true),
`verifyModified` (false), `watchMode` (`poll`|`fsnotify`), `encrypt` (false),
`key`, `ignore`, `include`. Durations accept `d`/`w`; sizes accept binary
units. List values split on commas outside quotes with `\"`, `\\`, `\,`
escapes. `.veloignore` adds ignore patterns and is itself never snapshotted;
`.veloconf.conf` is.

## 4. Store format 2 (content-addressed)

```
<dest>/FORMAT                 {"format":2,"encrypted":bool}
<dest>/LAST                   latest snapshot id
<dest>/meta/<id>.json         gzip-compressed manifest + added/modified/deleted
<dest>/objects/<hh>/<oid>     read-only content objects
<dest>/tags.json              name -> {snapshot, message, createdAt}
<dest>/.lock                  OS advisory lock
```

Identity: SHA-256 of plaintext in plain mode; HMAC-SHA256(key, "id"|plaintext)
when encrypted. Objects are written to a temp file in the object directory,
encoded/hashed in the same pass, re-stat'ed, chmod 0444, then renamed. Identical
content is stored once and shared across paths, snapshots and roots sharing a
dest.

Snapshots diff the scan against the previous manifest. Unchanged entries reuse
the previous identity with zero reads; changed/new files are stored as objects;
when nothing changed no snapshot is created. `verifyModified=true` hashes
unchanged-looking files and catches same-size, same-mtime edits. Manifests are
written atomically after all objects land.

Format 1 (per-snapshot mirror trees) remains readable; `velo migrate` converts
it, hardlinking snapshot files into objects and falling back to a logged copy
on the hardlink limit (EMLINK). `Ensure` refuses to write format 1.

## 5. Filtering

Order: built-in defaults, `.gitignore` (root then nested), built-in `.env`
negations, built-in `.env/` folder ignores, `.veloignore`, config, CLI; last
match wins, `!` negates. Include beats ignores and both gates. Patterns:
basename at any depth, anchored when a slash is present (including a leading
slash), trailing slash = dirs only, `**` spans segments. Backslash escapes:
`\#` literal hash, `\!` literal bang, `\ ` literal space, `\\` literal
backslash. Defaults cover VCS dirs, package caches, build output, OS junk,
bytecode/temp files, and `.veloignore`. `.env*` files are kept via built-in
negations after `.gitignore`, so a project `.gitignore` cannot drop them; a
user's own `.veloignore`, config `ignore` or CLI `--ignore` can still opt out.
Directories named `.env` (e.g. a Python virtualenv) are ignored by a
trailing-slash rule even though `.env` files are tracked. `.gitignore` files
are read from the root and from every subdirectory; nested `.gitignore`
patterns only match paths under their own directory.

Limit: if `.gitignore` ignores a whole folder such as `config/`, `.env` files
inside it are not scanned, because velo never descends into an ignored folder.
An anchored `.veloignore` negation such as `!/config/.env` keeps one.
The dest is always excluded, even from includes. Binary detection reads at most
512 bytes. Symlinked dirs, FIFOs, sockets and devices are skipped with a
warning; symlinked files are read through.

## 6. Encryption

AES-256-CTR with encrypt-then-MAC (HMAC-SHA256), separate enc/mac subkeys and
a keyed IV derived from the identity, so equal files still dedupe. Keys:
`encKey = HMAC(master,"enc"|oid)`, `macKey = HMAC(master,"mac"|oid)`,
`iv = HMAC(master,"iv"|oid)[:16]`, body = ciphertext || tag. The master key is
32 bytes of hex in a file outside the store (0600). Object names are keyed
identities, never plaintext hashes. Paths and tree names are not encrypted.
Deterministic encryption leaks equality of identical files — documented.

Ranged reads authenticate the whole object first, then decrypt from the CTR
block containing the start offset, so memory stays constant (one extra
sequential read).

## 7. Watching

`poll` (default): scan on an interval; a tick that lands during a pass
coalesces into one follow-up pass.

`fsnotify` (strict): registration applies the same ignore filter and never
watches dest; new directories are added as they appear; a 300ms quiet window
with a 5s cap coalesces bursts; every trigger runs the same full scan, so
atomic saves and renames need no special handling. Watch-limit errors (ENOSPC,
EMFILE) and a failed watcher are fatal with an actionable message. Queue
overflow logs a warning and scans. macOS kqueue costs one fd per watched path;
polling stays the default there. Network mounts may deliver no events.

## 8. History, hashing, chunks

Identities are full hashes; any unique prefix of 4+ characters is accepted,
optionally narrowed by `--file`. `cat` accepts `snap:path`, snapshot + path, or
a hash. `--range START:END` (END exclusive, `START:` = EOF) uses Seek (plain
objects) or authenticated CTR seek (encrypted). Logs support blocks,
`--oneline`, `--short`/`--name-status`, `--since`, path filters, `--skip` and
`--limit`. Tags are labels with optional messages; retention wins over tags and
dangling tags are cleaned. Renames are computed at display time by matching an
identity that is unique on both the deleted and added sides, skipping empty and
skipped files. `diff` is bounded (4000 lines / 1 MiB per side).

## 9. Safety, retention, gc

Restores copy; a differing existing file is refused without `--overwrite`
(with a per-file TTY prompt via `x/term`; non-TTY refuses). Manifest and
argument paths must be relative with no `..`. `prune` deletes expired
manifests (never the latest), cleans dangling tags, then GCs objects older than
a 10-minute grace window. Snapshot passes hold a short-lived `.write.lock`
while writing objects and the manifest; `gc` and `prune` take the same lock and
wait for the pass, so they run while a watch is active. `watch` holds a
long-lived OS advisory lock released on crash; a second watch fails loudly.

## 10. Remote

`push`/`pull` shell out to `rclone sync`; a missing rclone or a failed sync is
a hard error. Ciphertext objects upload unchanged. `--verify` runs
`rclone check --one-way` after the sync, excluding the lock files; any
mismatch is a hard error.

## 11. Acceptance

Builds for linux/darwin/windows (amd64/arm64); tests cover config escaping and
precedence, filter precedence and dest exclusion, object dedup, in-place
overwrite integrity, EMLINK migration, encryption round-trip/tamper/range,
verify corruption, restore overwrite refusal and traversal rejection, tags and
prune cleanup, rename detection, `--since`, status/diff formatting plan,
verifyModified, and fsnotify registration excluding ignored dirs and dest.
