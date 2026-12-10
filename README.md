# veto(1) — hardlink-incremental directory versioning

## NAME

veto — poll a directory, snapshot changes into a hardlink store, and restore
files or folders by snapshot or content hash.

## SYNOPSIS

```
veto <command> [flags] [paths...]
```

`veto` with no arguments runs `watch` on the current directory.

## DESCRIPTION

`veto` watches one or more directories on a fixed interval (default 12
seconds). Each pass scans the tree, copies changed or new files into a backup
store, and hardlinks unchanged files from the previous snapshot. The live files
are **never** hardlinked into the store, so an editor that overwrites a file in
place cannot rewrite history. Snapshots are published atomically and store
files are read-only.

Restores are always real copies. History can be listed, searched by path,
diffed, and read whole or in byte ranges, addressed by snapshot id or by the
SHA-256 of the content.

## COMMANDS

| Command | Description |
|---|---|
| `init [path...]` | Create the store and a `.vetoconf.conf` template. Idempotent. |
| `watch [path...]` | Poll and snapshot until interrupted (default command). |
| `once [path...]` | One scan and snapshot. No changes means no new snapshot. |
| `status [--short] [path]` | Pending A/M/D changes versus the latest snapshot. |
| `list [--short] [--limit N] [--skip N]` | Snapshots newest first. |
| `log [--oneline\|--short\|--name-status] [--limit N] [--skip N] [path...]` | Change history. A path keeps snapshots touching that file/dir. |
| `show <snap> [path...] [--short] [--range A:B]` | Changes in one snapshot, or one file's content. `show <snap>:<path>` works too. |
| `diff [snapA [snapB]] [path...] [--short]` | Text diff. No snapshots: working tree vs latest. One: that snapshot vs working tree. |
| `cat <ref> [path] [--hash H] [--file F] [--range A:B]` | Print stored bytes. `ref` is a snapshot id, `snap:path`, or a content hash (4+ chars). |
| `restore <snap> [paths...] [--to DIR] [--overwrite]` | Copy files/folders back as real files. `--hash H --file F` restores one blob. `checkout` is an alias. |
| `prune` | Delete snapshots older than retention. The latest is never pruned. |
| `verify [snap]` | Re-hash stored files; non-zero exit on corruption. |
| `hash <file>...` | Print the SHA-256 and size of working files. |
| `version`, `help` | Version and usage. |

Listings are always sorted newest first and paginated with `--skip`/`--limit`.

## OPTIONS

| Flag | Default | Meaning |
|---|---|---|
| `--config PATH` | `<root>/.vetoconf.conf` | Config file to load. |
| `--root DIR` | `.` | Watched root; repeatable for `watch`/`once`/`init`. |
| `--interval DUR` | `12s` | Poll interval. Accepts `s m h d w` (`7d`, `2w`). |
| `--dest DIR` | `<root>/.veto` | Backup store. Must be a hardlink-capable filesystem. |
| `--retention DUR` | `7d` | Keep snapshots this long. `0` keeps forever. |
| `--workers N` | `20` | Concurrent copy workers. |
| `--max-size SIZE` | `20MB` | Skip larger files. `0` disables the gate. |
| `--ignore PATTERN` | — | Extra ignore pattern; repeatable. |
| `--include PATTERN` | — | Force-include a path; repeatable; beats ignores and gates. |
| `--ignore-binary=BOOL` | `true` | Skip files whose first 512 bytes contain NUL. |
| `--short` | off | Compact output (id only for `list`; `A/M/D path` for `status`/`log`). |
| `--limit N` / `--skip N` | `50` / `0` | Pagination for `list`/`log`. |
| `--overwrite` | off | Allow `restore` to replace a differing file. |
| `--to DIR` | root | Restore destination. |
| `--range A:B` | whole file | Byte range for `cat`/`show`/`restore` reads. `A:` means to EOF; END is exclusive. |
| `--` | — | End flag parsing; following arguments are paths. |

Flags may appear before or after positional arguments. Use `--flag=value` for
values containing shell-special characters.

## CONFIGURATION

Precedence: built-in defaults, then the config file, then CLI flags.

File: `--config PATH`, otherwise `<root>/.vetoconf.conf` when present.

```ini
# .vetoconf.conf — flat key = value, # comments
interval    = 12s
dest        = .veto
retention   = 7d
workers     = 20
maxSize     = 20MB
ignoreBinary = true
ignore      = node_modules/,__pycache__,*.log,"my, dir"
include     = .env,.env.*,dist/keep.txt
```

List values split on commas outside double quotes. Inside quotes, `\"`, `\\`
and `\,` are escapes, so paths with spaces or commas survive.

`.vetoignore` in the root adds further ignore patterns (gitignore subset).

## FILTERING

Evaluation order: built-in defaults, `.vetoignore`, config `ignore`, CLI
`--ignore`. The last matching pattern wins; `!pattern` negates. Explicit
`--include` always wins, including over the size and binary gates.

- no slash: matches a basename at any depth
- a slash: anchored to the root (`/build` too)
- trailing `/`: directories only
- globs: `* ? [...]`, and `**` across segments

Default ignores include `.git/ .hg/ .svn/ .idea/ node_modules/ dist/ build/
target/ .next/ .nuxt/ .turbo/ .cache/ coverage/ __pycache__/ .pytest_cache/
.mypy_cache/ .ruff_cache/ .tox/ .nox/ .venv/ venv/ bower_components/
.parcel-cache/ .nyc_output/`, OS junk (`.DS_Store Thumbs.db desktop.ini`),
bytecode and temp files (`*.pyc *.pyo *.class *.tmp *.swp *~`).

`.env` and `.env.*` are **not** ignored by default.

The store directory is always excluded, even from explicit includes.

## FILES

```
<dest>/
  LAST                    latest snapshot id
  meta/<id>.json          manifest: entries + added/modified/deleted lists
  snapshots/<id>/...      mirror of the root at snapshot time
  .lock                   OS advisory lock held by watch
```

Snapshot id format: `20060102T150405.000Z` (UTC), suffixed `-1`, `-2` when two
snapshots land in the same millisecond.

## EXIT STATUS

`0` success (including "no changes"). `1` error, including lock contention,
verification failure, and refused restore.

## WINDOWS

Hardlinks work on NTFS within one volume for files, not directories. The
default dest `./.veto` lives in the watched root, so snapshot-to-snapshot links
succeed. At store creation veto makes a real test link; a filesystem without
hardlink support (FAT, exFAT, some network shares) fails loudly instead of
silently copying. The one exception is the per-file hardlink-count limit
(NTFS ≈1023 links, ext4 ≈65000): on `EMLINK` that file is copied fresh from the
previous snapshot and a warning is logged, because a never-changing file gains
one link per snapshot.

## SAFETY

- Changed/new files are copied via a temp file in the destination directory,
  hashed in the same pass, then renamed. A crash cannot leave a half-written
  store file.
- Store files are read-only; the original mode is kept in the manifest and
  reapplied on restore.
- `restore` refuses to overwrite a differing file without `--overwrite`;
  identical files are no-ops.
- Manifest and argument paths that are absolute or contain `..` are rejected.
- `watch` holds an OS advisory lock (`flock` / `LockFileEx`), released
  automatically if the process dies.

## LIMITS

- Change detection uses size plus mtime (plus mode). A same-size edit within
  the filesystem timestamp granularity can be missed.
- Renames appear as a delete plus an add.
- `diff` is bounded (4000 lines / 1 MiB per side); larger files are summarised.

## EXAMPLES

```sh
# Start watching the current directory (snapshot now, then every 12s)
veto

# One-shot snapshot of two roots, custom interval and retention
veto once ~/work/app ~/work/lib --interval 5s --retention 30d

# Ignore build output, force-include a big fixture
veto once . --ignore 'dist/' --include 'dist/fixture.bin'

# History and a single file's history
veto log --oneline
veto log --short src/main.go

# Read bytes 100..199 of a file 4 snapshots ago
veto cat "$(veto list --short --limit 1 --skip 3)" src/main.go --range 100:200

# Read a blob by content hash
veto cat --hash 9f2c1ab --file README.md

# Restore one folder from the previous snapshot into a scratch dir
veto restore "$(veto list --short --skip 1 --limit 1)" src --to /tmp/old-src
```

## SEE ALSO

`git(1)`, `rsync(1)`, `cp(1)`.
