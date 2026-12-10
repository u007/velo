---
name: veto
description: Use veto to snapshot, inspect, tag, and restore any directory with a content-addressed, optionally encrypted store. Triggers when the user asks to back up a folder, inspect file history, read an old or partial file version, restore a file/folder, or migrate an old veto store.
when_to_use: The user wants periodic or event-driven directory backups, file change history, byte-range reads of old versions, snapshot tags, encrypted backups, or restore/checkout of files and folders from a previous snapshot.
---

# veto — content-addressed directory versioning

`veto` watches a directory (poll or fsnotify), stores changed content as
content-addressed objects (identical bytes stored once), and restores files or
folders. One binary, git-style commands.

Verify availability first: `command -v veto && veto version`.

## Core workflow

```sh
veto init .                          # create store + .vetoconf.conf
veto once .                          # one snapshot (no change -> none)
veto watch . --interval 30s          # poll loop (default)
veto watch . --watch-mode fsnotify   # strict event loop
```

Defaults: interval 12s, dest `./.veto`, retention 7d, 20 workers, 20MB size
gate, binary skipped, `.env*` kept, `.vetoignore` and the store never
snapshotted.

## Inspect history

```sh
veto list --short                       # snapshot ids, newest first
veto list --limit 5 --skip 2            # paginated
veto log --oneline --since 7d            # one line per snapshot
veto log --short src/main.go             # A/M/D/R lines for snapshots touching a path
veto status --short                      # pending changes vs latest
veto show <snap> [path] --short          # one snapshot's changes
veto diff [snapA [snapB]] [path] --short # name-status or text diff
veto tag before-refactor -m "clean tree" # tag the latest snapshot
veto tag                                 # list tags
```

Renames are shown as `R  old -> new` when the content identity is unique on
both sides. Logs support `--skip`/`--limit`; `list` and `log` are newest first.

## Read old content

Address by snapshot id or content identity (4+ char prefix works).

```sh
veto cat <snap>:src/main.go              # whole file
veto cat <snap> src/main.go --range 0:200
veto cat --hash 9f2c1ab --file README.md --range 100:
veto hash path/to/file                   # identity + size of a live file
```

Ranges are `START:END`, END exclusive; `START:` means to EOF. Plain objects
seek; encrypted objects authenticate the whole object first (one extra read,
constant memory).

## Restore

```sh
veto restore <snap> src/ --to /tmp/out        # whole folder or files
veto restore <snap> src/main.go --overwrite   # replace a differing file
veto restore --hash 9f2c1ab --file README.md   # one blob by identity
```

Restores are real copies. Without `--overwrite`, a differing file is refused;
in a TTY veto prompts per file, outside a TTY it refuses.

## Encryption and remote

```sh
veto init . --encrypt                 # key defaults to ~/.config/veto/key
veto push remote:backups/veto         # rclone sync store -> remote
veto push remote:backups/veto --verify  # sync, then rclone check the copy
veto pull remote:backups/veto         # rclone sync remote -> store
```

The key must live outside the store. Encryption is deterministic so dedup
survives; equality of identical files leaks by design. rclone must be
installed; veto fails loudly when it is missing.

## Maintenance

```sh
veto verify             # re-hash objects; non-zero exit on corruption
veto prune              # drop expired snapshots, dangling tags, unreferenced objects
veto gc                 # collect unreferenced objects (safe alongside a watch)
veto migrate            # convert a legacy mirror store (format 1)
```

## Config and filtering

`.vetoconf.conf` in the root (flat `key = value`):

```ini
interval = 12s
dest = .veto
retention = 7d
workers = 20
maxSize = 20MB
ignoreBinary = true
verifyModified = false
watchMode = poll        # poll | fsnotify
encrypt = false
key = ~/.config/veto/key
ignore = node_modules/,*.log,"my, dir"
include = .env,.env.*,dist/keep.txt
```

CLI flags beat the file. `--include` beats ignores and the size/binary gates.
`--` ends flag parsing. Use `--flag=value` for symbol-heavy values.

## Safety rules for agents

- Never write into the store (`FORMAT`, `objects/`, `meta/`, `tags.json`) by
  hand. Restore to a destination and copy from there.
- Prefer `veto once` for a checkpoint before risky edits; it is idempotent
  when nothing changed.
- Treat `veto verify` non-zero as data loss and report it.
- `prune` never deletes the latest snapshot, but it may delete tagged
  snapshots once expired.
- `veto gc` and `veto prune` wait for the current snapshot pass, so they can
  run alongside a watch.
- Do not run two `veto watch` processes on the same store; the OS lock makes
  the second fail loudly.
- On Linux watch-limit errors (ENOSPC/EMFILE), report the limit to raise
  (`fs.inotify.max_user_watches`, `ulimit -n`); do not retry in a loop.
