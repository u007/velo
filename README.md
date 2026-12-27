# velo(1) — content-addressed directory versioning

## NAME

velo — snapshot a directory into a content-addressed store, inspect history,
and restore files or folders by snapshot or content hash.

## SYNOPSIS

```
velo <command> [flags] [paths...]
```

`velo` with no arguments runs `watch` on the current directory.

## DESCRIPTION

`velo` watches one or more directories, either on a fixed poll interval
(default 12 seconds) or through filesystem events. Each pass scans the tree
and stores changed content as content-addressed objects: identical bytes are
stored once and shared by every snapshot and path. Changed files are written
crash-safely (temporary file in the object directory, hashed in the same pass,
re-stat, read-only, rename); the live files are never hardlinked into the
store, so an editor that overwrites a file in place cannot rewrite history.
Manifests are published atomically.

Restores are always real copies. History can be listed, tagged, searched by
path, diffed, and read whole or in byte ranges, addressed by snapshot id or by
the identity hash of the content. Stores can be encrypted at rest and mirrored
to an rclone remote.

## COMMANDS

| Command | Description |
|---|---|
| `init [path...]` | Create the store and a `.veloconf.conf` template, and make the store owner-only. Idempotent. |
| `watch [path...]` | Poll or fsnotify-watch and snapshot until interrupted (default). Ctrl-C stops after the current pass; a second Ctrl-C exits immediately. |
| `daemon [path...]` | Run `watch` in the background (start). `daemon stop`, `daemon status` manage it. |
| `once [path...]` | One scan and snapshot. No changes means no new snapshot. |
| `status [--short] [path]` | Pending A/M/D changes versus the latest snapshot. |
| `list [--short] [--limit N] [--skip N]` | Snapshots newest first, with tags. |
| `log [--oneline\|--short\|--name-status] [--since DUR] [--limit N] [--skip N] [path...]` | Change history. A path keeps snapshots touching that file/dir. |
| `show <snap> [path...] [--short] [--range A:B]` | Changes in one snapshot, or one file's content. `show <snap>:<path>` works too. |
| `diff [snapA [snapB]] [path...] [--short]` | Text diff. No snapshots: latest vs working tree. One: that snapshot vs working tree. |
| `cat <ref> [path] [--hash H] [--file F] [--range A:B]` | Print stored bytes. `ref` is a snapshot id, `snap:path`, or a hash (4+ chars). |
| `restore <snap> [paths...] [--to DIR] [--overwrite]` | Copy files/folders back as real files. `--hash H --file F` restores one blob. `checkout` is an alias. |
| `tag [name] [snap] [--message TEXT] [--delete]` | Create or list tags; delete with `--delete`. |
| `prune` | Delete snapshots older than retention, clean dangling tags, collect objects. The latest is never pruned. |
| `gc` | Delete unreferenced objects; waits for the current snapshot pass, so it runs alongside a watch. |
| `verify [snap]` | Re-hash stored content; non-zero exit on corruption. |
| `migrate` | Convert a legacy mirror store (format 1) to the object store. |
| `push <remote>` / `pull <remote>` `[--verify]` | Mirror the store to/from an rclone remote; `--verify` checks the copy. |
| `hash <file>...` | Print the content identity and size of working files. |
| `gitignore [path...]` | Add the store directory (`/.velo/`) to each root's `.gitignore`. Idempotent; a store outside the root is left alone. |
| `install-skill` | Install the bundled Claude Code skill to `~/.claude/skills/velo/SKILL.md`, replacing an older copy. |
| `version`, `help` | Version and usage. `make` builds stamp the version from the latest git tag (`v0.1.0`); a plain `go build` prints `dev`. |

Listings are always sorted newest first and paginated with `--skip`/`--limit`.

## OPTIONS

| Flag | Default | Meaning |
|---|---|---|
| `--config PATH` | `<root>/.veloconf.conf` | Config file to load. |
| `--root DIR` | `.` | Watched root; repeatable for `watch`/`once`/`init`. |
| `--interval DUR` | `12s` | Poll interval in `poll` mode. In `fsnotify` mode it is the batch window: the first change starts one timer, and one snapshot pass runs when it fires. Accepts `s m h d w` (`7d`, `2w`). |
| `--dest DIR` | `<root>/.velo` | Store. Must support hardlinks (probe-checked). |
| `--retention DUR` | `1d` | Keep snapshots this long. `0` keeps forever. |
| `--workers N` | `20` | Concurrent copy workers. |
| `--max-size SIZE` | `20MB` | Skip larger files. `0` disables the gate. |
| `--ignore PATTERN` | — | Extra ignore pattern; repeatable. |
| `--include PATTERN` | — | Force-include a path; repeatable; beats ignores and gates. |
| `--ignore-binary=BOOL` | `true` | Skip files whose first 512 bytes contain NUL. |
| `--verify-modified=BOOL` | `false` | Re-hash files whose size+mtime match (coarse-timestamp filesystems). |
| `--watch-mode MODE` | `poll` | `poll` or `fsnotify`. |
| `--encrypt=BOOL` | `false` | Encrypt objects at rest; key must live outside the store. |
| `--key PATH` | `~/.config/velo/key` | Encryption key file (hex, 32 bytes). |
| `--since DUR` | — | `log`: only snapshots newer than this. |
| `--message TEXT` | — | `tag`: attach a message. |
| `--delete` | off | `tag`: delete the named tag. |
| `--rclone PATH` | `rclone` | `push`/`pull`: rclone binary. |
| `--verify` | off | `push`/`pull`: run `rclone check --one-way` after sync. |
| `--short` | off | Compact output. |
| `--limit N` / `--skip N` | `50` / `0` | Pagination for `list`/`log`. |
| `--overwrite` | off | Allow `restore` to replace a differing file. |
| `--to DIR` | root | Restore destination. |
| `--range A:B` | whole file | Byte range for `cat`/`show`. `A:` means to EOF; END is exclusive. |
| `--` | — | End flag parsing; following arguments are paths. |

Flags may appear before or after positional arguments. Use `--flag=value` for
values containing shell-special characters.

## CONFIGURATION

Precedence: built-in defaults, then the config file, then CLI flags.

File: `--config PATH`, otherwise `<root>/.veloconf.conf` when present.

```ini
# .veloconf.conf — flat key = value, # comments
interval       = 12s
dest           = .velo
retention      = 1d
workers        = 20
maxSize        = 20MB
ignoreBinary   = true
verifyModified = false
watchMode      = poll          # poll | fsnotify
encrypt        = false
key            = ~/.config/velo/key
ignore         = node_modules/,__pycache__,*.log,"my, dir"
include        = .env,.env.*,dist/keep.txt
```

List values split on commas outside double quotes. Inside quotes, `\"`, `\\`
and `\,` are escapes, so paths with spaces or commas survive.

`.veloignore` in the root adds further ignore patterns (gitignore subset).
`.gitignore` files are read from the root and from every subdirectory;
nested `.gitignore` patterns only match paths under their own directory.
`.veloignore` is never snapshotted; `.gitignore` is project content and is
backed up like any other file. `.veloconf.conf` is snapshotted.

## FILTERING

Evaluation order: built-in defaults, `.gitignore` (root then nested),
built-in `.env` negations, built-in `.env/` folder ignores, `.veloignore`,
config `ignore`, CLI `--ignore`. The last matching pattern wins; `!pattern`
negates. Explicit `--include` always wins, including over the size and binary
gates.

- no slash: matches a basename at any depth
- a slash: anchored to the root (`/build` too)
- trailing `/`: directories only
- globs: `* ? [...]`, and `**` across segments
- backslash escapes: `\#` literal hash, `\!` literal bang, `\ ` literal
  space, `\\` literal backslash
- nested `.gitignore` rules are scoped to their directory: an unanchored line
  matches at any depth under it, an anchored line matches exactly under it.
  Directory names are matched literally, not as globs.
- Limit: an unanchored nested negation (no slash) does not force descent into
  subdirectories; only anchored negations do. A bare `**/foo` nested pattern is
  also Loose and does not force descent, though a root-level `**/foo` still does.
  Matching still applies to files reached by other means.

Default ignores include `.git/ .hg/ .svn/ .idea/ node_modules/ dist/ build/
target/ .next/ .nuxt/ .turbo/ .cache/ coverage/ __pycache__/ .pytest_cache/
.mypy_cache/ .ruff_cache/ .tox/ .nox/ .venv/ venv/ bower_components/
.parcel-cache/ .nyc_output/`, OS junk (`.DS_Store Thumbs.db desktop.ini`),
bytecode and temp files (`*.pyc *.pyo *.class *.tmp *.swp *~`), and
`.veloignore`.

`.env` and `.env.*` are kept by default — they are un-ignored even if a
project's `.gitignore` lists them. Use `.veloignore`, config `ignore` or
CLI `--ignore` to opt out.

Limit: if `.gitignore` ignores a whole folder, such as `config/`, then `.env`
files inside it are not scanned, because velo never descends into an ignored
folder. An anchored `.veloignore` negation such as `!/config/.env` keeps one.

The store directory is always excluded, even from explicit includes.

## FILES

```
<dest>/
  FORMAT                  {"format":2,"encrypted":false}
  LAST                    latest snapshot id
  meta/<id>.json          gzip-compressed manifest: entries + added/modified/deleted lists (older plain-JSON manifests still read)
  objects/<hh>/<oid>      content-addressed objects (owner read-only)
  tags.json               name -> {snapshot, message, createdAt}
  .lock                   OS advisory lock held by watch
```

Snapshot id format: `20060102T150405.000Z` (UTC), suffixed `-1`, `-2` when two
snapshots land in the same millisecond.

Legacy format 1 (per-snapshot mirror trees under `snapshots/`) is still read.
`velo migrate` converts it to objects; during migration snapshot files are
hardlinked into objects, and the hardlink-count limit falls back to a logged
copy.

## ENCRYPTION

`encrypt = true` (or `--encrypt`) stores AES-256-CTR objects with
encrypt-then-MAC (HMAC-SHA256). Per-object keys and the IV are derived from a
32-byte master key and the content identity, so identical files still dedupe.
This leaks equality of identical files and is the accepted trade-off for
content addressing.

- The key file must live **outside** the store; `--key`/`key` overrides the
  default `~/.config/velo/key`, created with mode 0600 on first use.
- Object names are keyed HMAC identities, not plaintext SHA-256, so they do
  not reveal a plaintext hash.
- Paths and tree names are not encrypted.
- Bounded `--range` reads authenticate the whole object before decrypting, so
  they cost one extra sequential read; memory stays constant.

## WATCHING

`watchMode = poll` is the default and works everywhere. `fsnotify` is strict:
if the watcher cannot start, or the OS watch limit is hit (Linux
`fs.inotify.max_user_watches`, the hard open-file limit), velo exits with an
error naming the limit to raise. It never silently falls back to polling.

Events only trigger the same full scan the poller uses, batched on one timer
whose length is `--interval` (the smallest interval when several roots are
watched). The first relevant change starts the timer and later changes never
reset it, so constant writes still produce a snapshot each interval. Changes
made during a pass are batched after it ends, one interval later. Events on
ignored paths and chmod-only events start no batch. Atomic saves and renames
need no special handling. An event-queue overflow logs a warning, re-registers
the watches and schedules a batch.

macOS kqueue holds one file descriptor per watched file and directory; polling
remains the default there. When the watcher's open files (and macOS's
system-wide open-files ceiling, or on Linux its inotify watches) reach 80% of
their limit, velo logs one line,
`warning: low file handles: used/limit ...`, ending with the fix. It logs again
only after usage drops below 80% and climbs back. Exclude large folders in
`.veloignore` first: every folder costs a descriptor on macOS and a watch on
Linux. Network mounts (NFS/SMB) and some container mounts
deliver no events — use polling there.

Watching is per root with its own store. Logs written inside a watched root
are themselves watched; redirect logs outside the root or ignore them.

## REMOTE

`velo push remote:path` and `velo pull remote:path` shell out to `rclone sync`
and fail loudly when `rclone` is missing (or `--rclone` names a bad binary).
Encrypted stores upload their ciphertext as-is. Add `--verify` to run
`rclone check --one-way` after the sync; any missing file, size or hash
mismatch is a hard error. `.lock` and `.write.lock` are excluded because they
carry no content. A snapshot written during the check can make it fail; re-run
the command.

## EXIT STATUS

`0` success (including "no changes"). `1` error, including lock contention,
verification failure, refused restore, and rclone/fsnotify failures.

## WINDOWS

The store must support hardlinks (NTFS within one volume). The default dest
`./.velo` lives in the watched root, so the probe succeeds. Filesystems
without hardlink support (FAT, exFAT, some network shares) fail loudly at
`init`/first snapshot instead of silently degrading. Restores always copy, and
the live source is never hardlinked into the store.

## SAFETY

- Objects are written via a temp file in the object directory, hashed in the
  same pass, re-stat'ed, made read-only and renamed. A crash cannot leave a
  half-written object under its final name.
- `restore` refuses to overwrite a differing file without `--overwrite`;
  identical files are no-ops. In a TTY it prompts per file; outside a TTY it
  refuses.
- The store is owner-only: directories 0700, objects 0400, manifests and
  other store files 0600. Restores use each file's recorded mode. Run
  `velo init` once on a store made before this to tighten it.
- Manifest and argument paths that are absolute or contain `..` are rejected.
- `watch` holds a long-lived OS advisory lock (`flock` / `LockFileEx`),
  released automatically if the process dies, so a second watch fails loudly.
- Snapshot passes hold a short-lived `.write.lock` while mutating the store.
  `gc` and `prune` take the same lock and wait for the current pass, so they
  run alongside a watch instead of refusing.
- Objects unreferenced by any manifest are collected only after a 10-minute
  grace window, protecting an in-flight snapshot.

## LIMITS

- Default change detection uses size, mtime and mode. A same-size edit within
  the filesystem timestamp granularity is missed unless `verifyModified=true`
  (which re-reads unchanged-looking files).
- Renames are computed at display time from unique identity matches; a rename
  that also changes content appears as delete plus add.
- `diff` is bounded (4000 lines / 1 MiB per side); larger files are summarised.
- Deterministic encryption leaks equality of identical files.

## EXAMPLES

```sh
# Start polling the current directory
velo

# Snapshot with custom interval, retention and ignore list
velo once ~/work/app --interval 5s --retention 30d --ignore 'dist/'

# Event-driven watch with strict failure
velo watch . --watch-mode fsnotify

# Encrypted store; the key stays outside .velo
velo init . --encrypt

# History, tags, and a single file's history
velo log --oneline --since 7d
velo tag before-refactor -m "clean tree"
velo log --short src/main.go

# Read bytes 100..199 of a file 4 snapshots ago
velo cat "$(velo list --short --limit 1 --skip 3)" src/main.go --range 100:200

# Read a blob by identity hash
velo cat --hash 9f2c1ab --file README.md

# Restore one folder into a scratch dir
velo restore "$(velo list --short --skip 1 --limit 1)" src --to /tmp/old-src

# Convert an old mirror store, then mirror it off-machine
velo migrate
velo push remote:backups/velo

# Mirror off-machine and prove the copy matches
velo push remote:backups/velo --verify
```

## SEE ALSO

`git(1)`, `rclone(1)`, `rsync(1)`, `cp(1)`.
