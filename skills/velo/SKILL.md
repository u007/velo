---
name: velo
description: Use velo to snapshot, inspect, tag, and restore any directory with a content-addressed, optionally encrypted store. Triggers when the user asks to back up a folder, inspect file history, read an old or partial file version, restore a file/folder, or migrate an old velo store.
when_to_use: The user wants periodic or event-driven directory backups, file change history, byte-range reads of old versions, snapshot tags, encrypted backups, or restore/checkout of files and folders from a previous snapshot.
---

# velo — content-addressed directory versioning

`velo` watches a directory (poll or fsnotify), stores changed content as
content-addressed objects (identical bytes stored once), and restores files or
folders. One binary, git-style commands.

Verify availability first: `command -v velo && velo version`.

## Core workflow

```sh
velo init .                          # create store + .veloconf.conf
velo gitignore .                     # add /.velo/ to .gitignore
velo once .                          # one snapshot (no change -> none)
velo watch . --interval 30s          # poll loop (default)
velo watch . --watch-mode fsnotify   # strict event loop
```

Defaults: interval 12s, dest `./.velo`, retention 1d, 20 workers, 20MB size
gate, binary skipped, `.env*` kept, `.veloignore` and the store never
snapshotted.

## Inspect history

```sh
velo list --short                       # snapshot ids, newest first
velo list --limit 5 --skip 2            # paginated
velo log --oneline --since 7d            # one line per snapshot
velo log --short src/main.go             # A/M/D/R lines for snapshots touching a path
velo status --short                      # pending changes vs latest
velo show <snap> [path] --short          # one snapshot's changes
velo diff [snapA [snapB]] [path] --short # name-status or text diff
velo tag before-refactor -m "clean tree" # tag the latest snapshot
velo tag                                 # list tags
```

Renames are shown as `R  old -> new` when the content identity is unique on
both sides. Logs support `--skip`/`--limit`; `list` and `log` are newest first.

## Read old content

Address by snapshot id or content identity (4+ char prefix works).

```sh
velo cat <snap>:src/main.go              # whole file
velo cat <snap> src/main.go --range 0:200
velo cat --hash 9f2c1ab --file README.md --range 100:
velo hash path/to/file                   # identity + size of a live file
```

Ranges are `START:END`, END exclusive; `START:` means to EOF. Plain objects
seek; encrypted objects authenticate the whole object first (one extra read,
constant memory).

## Restore

```sh
velo restore <snap> src/ --to /tmp/out        # whole folder or files
velo restore <snap> src/main.go --overwrite   # replace a differing file
velo restore --hash 9f2c1ab --file README.md   # one blob by identity
```

Restores are real copies. Without `--overwrite`, a differing file is refused;
in a TTY velo prompts per file, outside a TTY it refuses.

## Encryption and remote

```sh
velo init . --encrypt                 # key defaults to ~/.config/velo/key
velo push remote:backups/velo         # rclone sync store -> remote
velo push remote:backups/velo --verify  # sync, then rclone check the copy
velo pull remote:backups/velo         # rclone sync remote -> store
```

The key must live outside the store. Encryption is deterministic so dedup
survives; equality of identical files leaks by design. rclone must be
installed; velo fails loudly when it is missing.

## Maintenance

```sh
velo verify             # re-hash objects; non-zero exit on corruption
velo prune              # drop expired snapshots, dangling tags, unreferenced objects
velo gc                 # collect unreferenced objects (safe alongside a watch)
velo migrate            # convert a legacy mirror store (format 1)
```

## Config and filtering

`.veloconf.conf` in the root (flat `key = value`):

```ini
interval = 12s
dest = .velo
retention = 1d
workers = 20
maxSize = 20MB
ignoreBinary = true
verifyModified = false
watchMode = poll        # poll | fsnotify
encrypt = false
key = ~/.config/velo/key
ignore = node_modules/,*.log,"my, dir"
include = .env,.env.*,dist/keep.txt
```

CLI flags beat the file. `--include` beats ignores and the size/binary gates.
`--` ends flag parsing. Use `--flag=value` for symbol-heavy values.

## Safety rules for agents

- Never write into the store (`FORMAT`, `objects/`, `meta/`, `tags.json`) by
  hand. Restore to a destination and copy from there.
- Prefer `velo once` for a checkpoint before risky edits; it is idempotent
  when nothing changed.
- Treat `velo verify` non-zero as data loss and report it.
- `prune` never deletes the latest snapshot, but it may delete tagged
  snapshots once expired.
- `velo gc` and `velo prune` wait for the current snapshot pass, so they can
  run alongside a watch.
- Do not run two `velo watch` processes on the same store; the OS lock makes
  the second fail loudly.
- On Linux watch-limit errors (ENOSPC/EMFILE), report the limit to raise
  (`fs.inotify.max_user_watches`, `ulimit -n`); do not retry in a loop.
