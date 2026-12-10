---
name: veto
description: Use veto to snapshot, inspect, and restore any directory with hardlink-incremental backups. Triggers when the user asks to back up a folder, inspect file history, read an old version, or restore a file/folder, and the `veto` binary is available.
when_to_use: The user wants periodic or one-shot directory backups, file change history, byte-range reads of old file versions, or restore/checkout of files and folders from a previous snapshot.
---

# veto — hardlink-incremental directory versioning

`veto` polls a directory on an interval, snapshots changed files into a
hardlink store, and restores files or folders. One binary, git-style commands.

Verify availability first: `command -v veto && veto version`.

## Core workflow

```sh
veto init .                    # create store + .vetoconf.conf
veto once .                    # one snapshot now (no change -> none)
veto watch . --interval 30s    # long-running poll loop
```

Defaults: interval 12s, dest `./.veto`, retention 7d, 20 workers, 20MB size
gate, binary files skipped, `.env*` kept, `.veto/` never backed up.

## Inspect history

```sh
veto list --short                       # snapshot ids, newest first
veto list --limit 5 --skip 2            # paginated
veto log --oneline                      # one line per snapshot
veto log --short src/main.go             # A/M/D lines for snapshots touching a path
veto status --short                      # pending changes vs latest
veto show <snap> [path] --short          # one snapshot's changes
veto diff [snapA [snapB]] [path] --short # name-status or text diff
```

## Read old content

Content is addressed by snapshot id or by SHA-256 (a 4+ char prefix works).

```sh
veto cat <snap>:src/main.go              # whole file
veto cat <snap> src/main.go --range 0:200
veto cat --hash 9f2c1ab --file README.md --range 100:
veto hash path/to/file                   # SHA-256 + size of a live file
```

Ranges are `START:END` with END exclusive; `START:` means to EOF. Reads use
Seek, so bytes before START are never loaded.

## Restore

```sh
veto restore <snap> src/ --to /tmp/out        # whole folder or files
veto restore <snap> src/main.go --overwrite   # replace a differing file
veto restore --hash 9f2c1ab --file README.md   # one blob by hash
```

Restores are real copies. Without `--overwrite`, veto refuses to replace a
differing file; identical files are skipped.

## Config and filtering

`.vetoconf.conf` in the root (flat `key = value`):

```ini
interval = 12s
dest = .veto
retention = 7d
workers = 20
maxSize = 20MB
ignoreBinary = true
ignore = node_modules/,*.log,"my, dir"
include = .env,.env.*,dist/keep.txt
```

CLI flags beat the file. `--include` beats ignores and the size/binary gates.
`--` ends flag parsing, so paths starting with `-` are safe. Quote or use
`--flag=value` for symbol-heavy values.

## Safety rules for agents

- Never write into the store (`.veto/`) by hand. Use `veto restore` to a
  destination and copy from there.
- Prefer `veto once` for a checkpoint before risky edits; it is idempotent
  when nothing changed.
- `veto verify` re-hashes stored files; treat a non-zero exit as data loss and
  report it.
- `veto prune` never deletes the latest snapshot.
- Do not run two `veto watch` processes on the same dest (the OS lock makes
  the second fail loudly).
