package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"velo/internal/velo"
	"velo/skills"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "velo: %v\n", err)
		os.Exit(1)
	}
}

const usage = `velo — content-addressed directory versioning

Usage: velo <command> [flags] [paths...]

Commands:
  init      Create the store and .veloconf.conf template
  watch     Poll or fsnotify-watch the directory (default)
  daemon    Run watch as a background daemon (start/stop/status)
  once      Take one snapshot now (no change -> no snapshot)
  status    Show pending changes vs the latest snapshot
  list      List snapshots (newest first)
  log       Show change history, git-log style
  show      Show one snapshot's changes, or one file's content
  diff      Diff two snapshots, or a snapshot vs the working tree
  cat       Print a stored file, whole or a byte range
  restore   Restore files/folders from a snapshot
  tag       Create, list, or delete snapshot tags
  prune     Delete snapshots older than retention and collect objects
  gc        Delete unreferenced objects
  verify    Re-hash stored files and report corruption
  migrate   Convert a legacy mirror store to the object store
  push      Mirror the store to an rclone remote
  pull      Mirror the store from an rclone remote
  hash      Print the SHA-256 of a working file
  gitignore Add the store directory to the root's .gitignore
  install-skill  Install the velo skill into ~/.claude/skills/velo
  version   Print the version
  help      Print this help

Global flags:
  --config PATH        Config file (default <root>/.veloconf.conf)
  --root DIR           Watched root (default .)
  --interval DUR       Poll interval (default 12s)
  --dest DIR           Backup destination (default <root>/.velo)
  --retention DUR      Keep snapshots this long (default 1d, 0 = forever)
  --workers N          Concurrent copy workers (default 20)
  --max-size SIZE      Skip files bigger than this (default 20MB, 0 = unlimited)
  --ignore PATTERN     Extra ignore pattern (repeatable)
  --include PATTERN    Force-include a path (repeatable)
  --ignore-binary=BOOL Skip binary files (default true)
  --verify-modified=BOOL  Re-hash unchanged-looking files (default false)
  --watch-mode MODE    poll or fsnotify (default poll)
  --encrypt=BOOL       Encrypt objects at rest (key outside the store)
  --key PATH           Encryption key file
  --since DUR          log: only snapshots newer than this
  --message TEXT       tag: attach a message
  --delete             tag: delete the named tag
  --rclone PATH        push/pull: rclone binary (default rclone)
  --verify             push/pull: run rclone check after sync
  --                End flag parsing; later args are paths

See README.md for the full manual.
`

type parsed struct {
	values      map[string]string
	multi       map[string][]string
	bools       map[string]bool
	positionals []string
}

func (p *parsed) value(name string) string { return p.values[name] }

func (p *parsed) has(name string) bool {
	if _, ok := p.values[name]; ok {
		return true
	}
	_, ok := p.bools[name]
	return ok
}

func (p *parsed) intValue(name string, def int) (int, error) {
	v := p.value(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("--%s: expected a number, got %q", name, v)
	}
	return n, nil
}

var valueFlags = map[string]bool{
	"config": true, "root": true, "interval": true, "dest": true, "retention": true,
	"workers": true, "max-size": true, "ignore": true, "include": true,
	"limit": true, "skip": true, "range": true, "hash": true, "file": true, "to": true,
	"since": true, "message": true, "m": true, "rclone": true, "key": true,
	"watch-mode": true, "encrypt": true, "verify-modified": true,
}

var multiFlags = map[string]bool{"root": true, "ignore": true, "include": true}

var boolFlags = map[string]bool{
	"short": true, "oneline": true, "name-status": true, "overwrite": true,
	"ignore-binary": true, "verify-modified": true, "encrypt": true, "delete": true, "verify": true,
	"help": true, "h": true,
}

func parseArgs(args []string) (*parsed, error) {
	p := &parsed{values: map[string]string{}, multi: map[string][]string{}, bools: map[string]bool{}}
	afterDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDash || arg == "-" || !strings.HasPrefix(arg, "-") {
			p.positionals = append(p.positionals, arg)
			continue
		}
		if arg == "--" {
			afterDash = true
			continue
		}
		name := strings.TrimLeft(arg, "-")
		var inline string
		hasInline := false
		if idx := strings.Index(name, "="); idx >= 0 {
			inline = name[idx+1:]
			name = name[:idx]
			hasInline = true
		}
		// Boolean flags may also appear in valueFlags so that --flag=false
		// works. A bare occurrence is a boolean true.
		if boolFlags[name] && !hasInline {
			p.bools[name] = true
			continue
		}
		if valueFlags[name] && hasInline && boolFlags[name] {
			b, err := velo.ParseBool(inline)
			if err != nil {
				return nil, fmt.Errorf("--%s: %w", name, err)
			}
			p.bools[name] = b
			continue
		}
		if valueFlags[name] {
			val := inline
			if !hasInline {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("--%s needs a value", name)
				}
				i++
				val = args[i]
			}
			if multiFlags[name] {
				p.multi[name] = append(p.multi[name], val)
			} else {
				p.values[name] = val
			}
			continue
		}
		if boolFlags[name] {
			if hasInline {
				b, err := velo.ParseBool(inline)
				if err != nil {
					return nil, fmt.Errorf("--%s: %w", name, err)
				}
				p.bools[name] = b
			} else {
				p.bools[name] = true
			}
			continue
		}
		return nil, fmt.Errorf("unknown flag %q (run 'velo help')", arg)
	}
	return p, nil
}

func run(args []string) error {
	if len(args) == 0 {
		args = []string{"watch"}
	}
	// Handle the top-level informational forms before any command defaulting.
	switch args[0] {
	case "version", "-v", "--version":
		fmt.Printf("velo %s\n", version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		args = append([]string{"watch"}, args...)
	}
	cmd := args[0]
	p, err := parseArgs(args[1:])
	if err != nil {
		return err
	}
	if p.bools["help"] || p.bools["h"] {
		fmt.Print(usage)
		return nil
	}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "version", "-v", "--version":
		fmt.Printf("velo %s\n", version)
		return nil
	case "init":
		return cmdInit(p)
	case "watch":
		return cmdWatch(p)
	case "daemon":
		return cmdDaemon(p)
	case "once", "snapshot":
		return cmdOnce(p)
	case "status":
		return cmdStatus(p)
	case "list":
		return cmdList(p)
	case "log":
		return cmdLog(p)
	case "show":
		return cmdShow(p)
	case "diff":
		return cmdDiff(p)
	case "cat":
		return cmdCat(p)
	case "restore", "checkout":
		return cmdRestore(p)
	case "tag":
		return cmdTag(p)
	case "prune":
		return cmdPrune(p)
	case "gc":
		return cmdGC(p)
	case "verify":
		return cmdVerify(p)
	case "migrate":
		return cmdMigrate(p)
	case "push":
		return cmdPush(p)
	case "pull":
		return cmdPull(p)
	case "hash":
		return cmdHash(p)
	case "gitignore":
		return cmdGitignore(p)
	case "install-skill":
		return cmdInstallSkill()
	default:
		return fmt.Errorf("unknown command %q (run 'velo help')", cmd)
	}
}

// cmdGitignore adds each root's store directory to <root>/.gitignore.
func cmdGitignore(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	for _, root := range roots {
		cfg, err := velo.LoadConfig(root, overridesFrom(p))
		if err != nil {
			return err
		}
		msg, err := addStoreToGitignore(root, cfg.DestAbs)
		if err != nil {
			return err
		}
		fmt.Println(msg)
	}
	return nil
}

// addStoreToGitignore appends "/<dest>/" to <root>/.gitignore unless the
// store lives outside root or an equivalent line is already present.
func addStoreToGitignore(root, dest string) (string, error) {
	rel, err := filepath.Rel(root, dest)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("store %s is outside %s; nothing to ignore", dest, root), nil
	}
	rel = filepath.ToSlash(rel)
	entry := "/" + rel + "/"
	path := filepath.Join(root, ".gitignore")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("gitignore: read %s: %w", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Trim(strings.TrimSpace(line), "/") == rel {
			return fmt.Sprintf("%s already ignores %s", path, rel), nil
		}
	}
	add := entry + "\n"
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		add = "\n" + add
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("gitignore: open %s: %w", path, err)
	}
	if _, err := f.WriteString(add); err != nil {
		f.Close()
		return "", fmt.Errorf("gitignore: write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("gitignore: close %s: %w", path, err)
	}
	return fmt.Sprintf("added %s to %s", entry, path), nil
}

// cmdInstallSkill writes the embedded skill into the user's global Claude
// skills folder, replacing any older copy.
func cmdInstallSkill() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("install-skill: find home directory: %w", err)
	}
	path, err := installSkill(home)
	if err != nil {
		return err
	}
	fmt.Printf("installed velo skill to %s\n", path)
	return nil
}

func installSkill(home string) (string, error) {
	dir := filepath.Join(home, ".claude", "skills", "velo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("install-skill: create %s: %w", dir, err)
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, skills.Velo, 0o644); err != nil {
		return "", fmt.Errorf("install-skill: write %s: %w", path, err)
	}
	return path, nil
}

func rootsFrom(p *parsed) ([]string, error) {
	roots := append([]string{}, p.multi["root"]...)
	roots = append(roots, p.positionals...)
	if len(roots) == 0 {
		roots = []string{"."}
	}
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, fmt.Errorf("resolve root %q: %w", r, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("root %s: %w", abs, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("root %s is not a directory", abs)
		}
		out = append(out, abs)
	}
	return out, nil
}

func singleRoot(p *parsed) (string, error) {
	root := "."
	if rs := p.multi["root"]; len(rs) > 0 {
		if len(rs) > 1 {
			return "", fmt.Errorf("--root may be given only once for this command")
		}
		root = rs[0]
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("root %s: %w", abs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root %s is not a directory", abs)
	}
	return abs, nil
}

func overridesFrom(p *parsed) velo.Overrides {
	ov := velo.Overrides{
		Interval:   p.value("interval"),
		Dest:       p.value("dest"),
		Retention:  p.value("retention"),
		MaxSize:    p.value("max-size"),
		WatchMode:  p.value("watch-mode"),
		KeyFile:    p.value("key"),
		ConfigPath: p.value("config"),
	}
	if p.has("workers") {
		if n, err := p.intValue("workers", 0); err == nil {
			ov.Workers = &n
		}
	}
	if p.has("ignore-binary") {
		b := p.bools["ignore-binary"]
		ov.IgnoreBinary = &b
	}
	if p.has("verify-modified") {
		b := p.bools["verify-modified"]
		ov.VerifyModified = &b
	}
	if p.has("encrypt") {
		b := p.bools["encrypt"]
		ov.Encrypt = &b
	}
	return ov
}

type rootSetup struct {
	cfg    velo.Config
	filter *velo.Filter
	store  *velo.Store
	engine *velo.Engine
}

func defaultKeyPath() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "velo", "key")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "velo", "key")
}

func setupRoot(root string, p *parsed) (*rootSetup, error) {
	cfg, err := velo.LoadConfig(root, overridesFrom(p))
	if err != nil {
		return nil, err
	}
	encrypted := cfg.Encrypt
	if fi, exists, err := velo.ReadFormat(cfg.DestAbs); err != nil {
		return nil, err
	} else if exists {
		encrypted = fi.Encrypted
	}
	codec := velo.PlainCodec()
	if encrypted {
		keyPath := cfg.KeyFile
		if keyPath == "" {
			keyPath = defaultKeyPath()
		}
		if rel, err := filepath.Rel(cfg.DestAbs, keyPath); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("encryption key %s must live outside the store %s", keyPath, cfg.DestAbs)
		}
		key, err := velo.LoadOrCreateKey(keyPath)
		if err != nil {
			return nil, err
		}
		codec, err = velo.NewCodec(key, true)
		if err != nil {
			return nil, err
		}
		cfg.KeyFile = keyPath
	}
	filter, err := velo.BuildFilter(root, cfg.DestAbs, cfg, p.multi["ignore"], p.multi["include"])
	if err != nil {
		return nil, err
	}
	for _, w := range filter.Warnings {
		fmt.Fprintf(os.Stderr, "velo: %s\n", w)
	}
	store := velo.NewStore(root, cfg.DestAbs)
	store.SetCodec(codec)
	return &rootSetup{cfg: cfg, filter: filter, store: store, engine: velo.NewEngine(store)}, nil
}

const confTemplate = `# velo configuration for this directory.
# Precedence: built-in defaults < this file < CLI flags.
# Durations accept Go units plus d (days) and w (weeks): 12s, 30m, 7d.
interval = 12s
# dest = .velo
# retention = 1d
# workers = 20
# maxSize = 20MB
# ignoreBinary = true
# verifyModified = false
# watchMode = poll
# encrypt = false
# key = ~/.config/velo/key
# ignore = node_modules/,__pycache__,*.log
# include = .env,.env.*
`

func cmdInit(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	for _, root := range roots {
		setup, err := setupRoot(root, p)
		if err != nil {
			return err
		}
		if err := setup.store.Ensure(); err != nil {
			return err
		}
		if err := setup.store.Restrict(); err != nil {
			return err
		}
		confPath := filepath.Join(root, velo.ConfigFileName)
		if _, err := os.Stat(confPath); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(confPath, []byte(confTemplate), 0o644); err != nil {
				return fmt.Errorf("write %s: %w", confPath, err)
			}
			fmt.Printf("wrote %s\n", confPath)
		}
		fmt.Printf("initialised store %s for %s\n", setup.cfg.DestAbs, root)
	}
	return nil
}

// installStopHandler turns the first interrupt into a graceful stop and the
// second into an immediate exit. A snapshot pass over a large tree can run for
// minutes; the pass observes stop, but a forced exit stays available.
func installStopHandler(sig <-chan os.Signal, stop chan struct{}, out io.Writer, exit func(int)) {
	go func() {
		if _, ok := <-sig; !ok {
			return
		}
		fmt.Fprintln(out, "velo: stopping after the current snapshot; press Ctrl-C again to exit immediately")
		close(stop)
		if _, ok := <-sig; !ok {
			return
		}
		fmt.Fprintln(out, "velo: second interrupt; exiting now")
		exit(130)
	}()
}

func cmdWatch(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	targets := make([]velo.WatchTarget, 0, len(roots))
	for _, root := range roots {
		s, err := setupRoot(root, p)
		if err != nil {
			return err
		}
		targets = append(targets, velo.WatchTarget{Engine: s.engine, Config: s.cfg, Filter: s.filter})
		fmt.Printf("watching %s (dest %s, mode %s, interval %s, retention %s)\n",
			s.cfg.Root, s.cfg.DestAbs, s.cfg.WatchMode, s.cfg.Interval, s.cfg.Retention)
	}
	stop := make(chan struct{})
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	installStopHandler(sig, stop, os.Stderr, os.Exit)
	logf := func(format string, args ...any) {
		fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
	return velo.WatchMulti(targets, stop, logf)
}

func cmdOnce(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	for _, root := range roots {
		s, err := setupRoot(root, p)
		if err != nil {
			return err
		}
		res, err := s.engine.Snapshot(velo.SnapshotOptions{
			Config: s.cfg,
			Filter: s.filter,
			Logf:   func(format string, args ...any) { fmt.Printf("velo: "+format+"\n", args...) },
		})
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf("snapshot %s: +%d ~%d -%d\n", velo.SnapshotLabel(res.ID), len(res.Added), len(res.Modified), len(res.Deleted))
		} else {
			fmt.Printf("no changes since %s\n", velo.SnapshotLabel(res.ID))
		}
	}
	return nil
}

func cmdStatus(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	for _, root := range roots {
		s, err := setupRoot(root, p)
		if err != nil {
			return err
		}
		if err := s.store.Open(); err != nil {
			return err
		}
		last, err := s.store.LastID()
		if err != nil {
			return err
		}
		entries, err := velo.StatusSummary(s.cfg, s.filter, s.store)
		if err != nil {
			return err
		}
		if !p.bools["short"] {
			if last == "" {
				fmt.Printf("root:    %s\nstore:   %s\nsnapshot: (none)\n", s.cfg.Root, s.cfg.DestAbs)
			} else {
				fmt.Printf("root:    %s\nstore:   %s\nsnapshot: %s\n", s.cfg.Root, s.cfg.DestAbs, velo.SnapshotLabel(last))
			}
		}
		w := bufio.NewWriter(os.Stdout)
		if err := velo.FormatNameStatus(entries, w); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func cmdList(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	limit, err := p.intValue("limit", 50)
	if err != nil {
		return err
	}
	skip, err := p.intValue("skip", 0)
	if err != nil {
		return err
	}
	infos, err := s.store.List(skip, limit)
	if err != nil {
		return err
	}
	for _, info := range infos {
		if p.bools["short"] {
			fmt.Println(info.Meta.ID)
			continue
		}
		tags := ""
		if len(info.Tags) > 0 {
			tags = " [" + strings.Join(info.Tags, ",") + "]"
		}
		fmt.Printf("%s  %s  +%d ~%d -%d%s\n", info.Meta.ID, velo.FormatSnapshotTime(info.Meta.CreatedAt),
			len(info.Meta.Added), len(info.Meta.Modified), len(info.Meta.Deleted), tags)
	}
	return nil
}

func cmdLog(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	limit, err := p.intValue("limit", 50)
	if err != nil {
		return err
	}
	skip, err := p.intValue("skip", 0)
	if err != nil {
		return err
	}
	var since time.Duration
	if v := p.value("since"); v != "" {
		since, err = velo.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid --since %q: %w", v, err)
		}
	}
	filterPath := ""
	if len(p.positionals) > 0 {
		filterPath = p.positionals[0]
	}
	infos, err := s.store.Log(filterPath, since, skip, limit)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for _, info := range infos {
		renames, err := s.store.RenamesFor(info.Meta.ID)
		if err != nil {
			return err
		}
		switch {
		case p.bools["short"] || p.bools["name-status"]:
			if err := velo.FormatNameStatus(velo.ChangeEntriesRenamed(info.Meta, renames), w); err != nil {
				return err
			}
		case p.bools["oneline"]:
			fmt.Fprintln(w, velo.FormatLogOneline(info.Meta, info.Tags))
		default:
			if err := velo.FormatLogBlock(info.Meta, info.Tags, renames, w); err != nil {
				return err
			}
		}
	}
	return nil
}

func cmdShow(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	if len(p.positionals) == 0 {
		return fmt.Errorf("show needs a snapshot id")
	}
	ref := p.positionals[0]
	if snap, path, ok := strings.Cut(ref, ":"); ok {
		return printOneFile(s, snap, path, p.value("range"))
	}
	id, err := s.store.ResolveSnapshotID(ref)
	if err != nil {
		return err
	}
	paths := p.positionals[1:]
	if len(paths) == 1 && !p.bools["short"] {
		meta, err := s.store.ReadMeta(id)
		if err != nil {
			return err
		}
		rel := strings.Trim(paths[0], "/")
		for _, ent := range meta.Entries {
			if ent.Path == rel {
				return printEntry(s, id, ent, p.value("range"))
			}
		}
		return fmt.Errorf("%s has no entry %q", id, rel)
	}
	meta, err := s.store.ReadMeta(id)
	if err != nil {
		return err
	}
	tags, err := s.store.TagsFor(id)
	if err != nil {
		return err
	}
	renames, err := s.store.RenamesFor(id)
	if err != nil {
		return err
	}
	entries := velo.ChangeEntriesRenamed(meta, renames)
	if len(paths) > 0 {
		entries = filterEntries(entries, paths)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	if p.bools["short"] {
		return velo.FormatNameStatus(entries, w)
	}
	return velo.FormatLogBlock(meta, tags, renames, w)
}

func filterEntries(entries []velo.LogEntry, paths []string) []velo.LogEntry {
	var out []velo.LogEntry
	for _, e := range entries {
		for _, f := range paths {
			if matchesPrefix(f, e.Path) {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

func matchesPrefix(filter, rel string) bool {
	filter = strings.Trim(filter, "/")
	rel = strings.Trim(rel, "/")
	if strings.Contains(rel, " -> ") {
		parts := strings.SplitN(rel, " -> ", 2)
		return matchesPrefix(filter, parts[0]) || matchesPrefix(filter, parts[1])
	}
	return rel == filter || strings.HasPrefix(rel, filter+"/")
}

func cmdDiff(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	args := p.positionals
	var aID, bID, pathFilter string
	switch len(args) {
	case 0:
		aID, err = s.store.LastID()
		if err != nil {
			return err
		}
	case 1:
		aID, err = s.store.ResolveSnapshotID(args[0])
		if err != nil {
			return err
		}
	case 2:
		aID, err = s.store.ResolveSnapshotID(args[0])
		if err != nil {
			return err
		}
		bID, err = s.store.ResolveSnapshotID(args[1])
		if err != nil {
			return err
		}
	default:
		aID, err = s.store.ResolveSnapshotID(args[0])
		if err != nil {
			return err
		}
		bID, err = s.store.ResolveSnapshotID(args[1])
		if err != nil {
			return err
		}
		pathFilter = args[2]
	}
	entries, err := velo.DiffStatus(s.store, s.cfg, s.filter, aID, bID)
	if err != nil {
		return err
	}
	if bID != "" {
		entries = applyDiffRenames(s.store, aID, bID, entries)
	}
	if pathFilter != "" {
		var kept []velo.LogEntry
		for _, e := range entries {
			if matchesPrefix(pathFilter, e.Path) {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	if p.bools["short"] {
		return velo.FormatNameStatus(entries, w)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, "") && e.Status == "R" {
			fmt.Fprintf(w, "rename %s\n", e.Path)
			continue
		}
		if err := printDiffEntry(s, aID, bID, e, w); err != nil {
			return err
		}
	}
	return nil
}

func applyDiffRenames(store *velo.Store, aID, bID string, entries []velo.LogEntry) []velo.LogEntry {
	aMeta, err := store.ReadMeta(aID)
	if err != nil {
		return entries
	}
	bMeta, err := store.ReadMeta(bID)
	if err != nil {
		return entries
	}
	aEntries := map[string]velo.Entry{}
	for _, e := range aMeta.Entries {
		aEntries[e.Path] = e
	}
	bEntries := map[string]velo.Entry{}
	for _, e := range bMeta.Entries {
		bEntries[e.Path] = e
	}
	var deleted, added []string
	for _, e := range entries {
		switch e.Status {
		case "D":
			deleted = append(deleted, e.Path)
		case "A":
			added = append(added, e.Path)
		}
	}
	renames := velo.DetectRenames(aEntries, bEntries, deleted, added)
	if len(renames) == 0 {
		return entries
	}
	fromOf := map[string]string{}
	for oldPath, newPath := range renames {
		fromOf[newPath] = oldPath
	}
	var out []velo.LogEntry
	for _, e := range entries {
		switch e.Status {
		case "A":
			if oldPath, ok := fromOf[e.Path]; ok {
				out = append(out, velo.LogEntry{Status: "R", Path: oldPath + " -> " + e.Path})
				continue
			}
			out = append(out, e)
		case "D":
			if _, ok := renames[e.Path]; ok {
				continue
			}
			out = append(out, e)
		default:
			out = append(out, e)
		}
	}
	return out
}

func cmdCat(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	hashRef := p.value("hash")
	fileRef := p.value("file")
	args := p.positionals
	if hashRef == "" && len(args) > 0 {
		if snap, path, ok := strings.Cut(args[0], ":"); ok {
			return printOneFile(s, snap, path, p.value("range"))
		}
		if len(args[0]) >= 4 && isHexish(args[0]) && !looksLikeSnapshotID(args[0]) {
			hashRef = args[0]
			if len(args) > 1 {
				fileRef = args[1]
			}
		} else {
			if len(args) < 2 {
				return fmt.Errorf("cat needs a snapshot and path, or a content hash")
			}
			return printOneFile(s, args[0], args[1], p.value("range"))
		}
	}
	if hashRef == "" {
		return fmt.Errorf("cat needs a reference (snapshot:path, snapshot + path, or --hash)")
	}
	matches, err := s.store.FindEntriesByHash(hashRef, fileRef)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return fmt.Errorf("no stored file matches hash %q", hashRef)
	}
	if len(matches) > 1 && fileRef == "" {
		var names []string
		for _, m := range matches {
			names = append(names, m.Snapshot+":"+m.Entry.Path)
		}
		return fmt.Errorf("hash %q matches %d files; narrow with --file or a path:\n  %s", hashRef, len(matches), strings.Join(names, "\n  "))
	}
	return printEntry(s, matches[0].Snapshot, matches[0].Entry, p.value("range"))
}

func printOneFile(s *rootSetup, snap, path, rangeSpec string) error {
	id, err := s.store.ResolveSnapshotID(snap)
	if err != nil {
		return err
	}
	meta, err := s.store.ReadMeta(id)
	if err != nil {
		return err
	}
	rel := strings.Trim(path, "/")
	for _, ent := range meta.Entries {
		if ent.Path == rel {
			return printEntry(s, id, ent, rangeSpec)
		}
	}
	return fmt.Errorf("%s has no entry %q", id, rel)
}

func printEntry(s *rootSetup, id string, ent velo.Entry, rangeSpec string) error {
	start, end, err := velo.ParseRange(rangeSpec, ent.Size)
	if err != nil {
		return err
	}
	return s.store.DecodeEntryRange(id, ent, start, end, os.Stdout)
}

func printDiffEntry(s *rootSetup, aID, bID string, e velo.LogEntry, w *bufio.Writer) error {
	fmt.Fprintf(w, "diff %s %s %s\n", e.Status, aID, e.Path)
	aBytes := []byte{}
	if e.Status != "A" {
		b, err := s.store.ReadSnapshotPath(aID, e.Path)
		if err != nil {
			return err
		}
		aBytes = b
	}
	bBytes := []byte{}
	if e.Status != "D" {
		if bID != "" {
			b, err := s.store.ReadSnapshotPath(bID, e.Path)
			if err != nil {
				return err
			}
			bBytes = b
		} else {
			b, err := os.ReadFile(filepath.Join(s.cfg.Root, filepath.FromSlash(e.Path)))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			bBytes = b
		}
	}
	fmt.Fprint(w, velo.UnifiedDiff(aID+":"+e.Path, bID+":"+e.Path, aBytes, bBytes))
	return nil
}

func cmdRestore(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	destDir := p.value("to")
	if destDir == "" {
		destDir = s.cfg.Root
	} else if !filepath.IsAbs(destDir) {
		destDir = filepath.Join(s.cfg.Root, destDir)
	}
	overwrite := p.bools["overwrite"]
	interactive := !overwrite && term.IsTerminal(int(os.Stdin.Fd()))
	hashRef := p.value("hash")
	fileRef := p.value("file")
	if hashRef != "" {
		matches, err := s.store.FindEntriesByHash(hashRef, fileRef)
		if err != nil {
			return err
		}
		if len(matches) == 0 {
			return fmt.Errorf("no stored file matches hash %q", hashRef)
		}
		if len(matches) > 1 && fileRef == "" {
			return fmt.Errorf("hash %q matches %d files; narrow with --file", hashRef, len(matches))
		}
		return restoreOne(s, matches[0].Snapshot, matches[0].Entry, destDir, overwrite, interactive)
	}
	if len(p.positionals) == 0 {
		return fmt.Errorf("restore needs a snapshot id")
	}
	id, err := s.store.ResolveSnapshotID(p.positionals[0])
	if err != nil {
		return err
	}
	meta, err := s.store.ReadMeta(id)
	if err != nil {
		return err
	}
	paths := p.positionals[1:]
	var selected []velo.Entry
	for _, ent := range meta.Entries {
		if len(paths) == 0 {
			selected = append(selected, ent)
			continue
		}
		for _, want := range paths {
			if matchesPrefix(want, ent.Path) {
				selected = append(selected, ent)
				break
			}
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("snapshot %s has no matching files", id)
	}
	for _, ent := range selected {
		if err := restoreOne(s, id, ent, destDir, overwrite, interactive); err != nil {
			return err
		}
	}
	return nil
}

// restoreOne restores one entry, prompting per differing file when the caller
// reports an interactive terminal.
func restoreOne(s *rootSetup, id string, ent velo.Entry, destDir string, overwrite, interactive bool) error {
	force := overwrite
	dst := filepath.Join(destDir, filepath.FromSlash(ent.Path))
	if interactive {
		if info, err := os.Stat(dst); err == nil && !info.IsDir() {
			same, err := s.store.EntryMatchesFile(ent, dst)
			if err != nil {
				return err
			}
			if !same {
				yes, err := askOverwrite(ent.Path, os.Stdin, os.Stderr)
				if err != nil {
					return err
				}
				if !yes {
					fmt.Printf("skipped %s\n", ent.Path)
					return nil
				}
				force = true
			}
		}
	}
	result, err := s.store.RestoreEntry(id, ent, destDir, force)
	if err != nil {
		return err
	}
	fmt.Printf("%s %s\n", result, ent.Path)
	return nil
}

// askOverwrite writes the prompt and reads one answer. Only "y" and "yes"
// count as consent; everything else declines.
func askOverwrite(path string, in io.Reader, out io.Writer) (bool, error) {
	fmt.Fprintf(out, "overwrite %s? [y/N] ", path)
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false, fmt.Errorf("read confirmation for %s: %w", path, err)
	}
	return parseYes(line), nil
}

func parseYes(line string) bool {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func cmdTag(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	name := ""
	if len(p.positionals) > 0 {
		name = p.positionals[0]
	}
	if p.bools["delete"] {
		if name == "" {
			return fmt.Errorf("tag --delete needs a tag name")
		}
		if err := s.store.DeleteTag(name); err != nil {
			return err
		}
		fmt.Printf("deleted tag %s\n", name)
		return nil
	}
	if name == "" {
		tags, err := s.store.ReadTags()
		if err != nil {
			return err
		}
		names := make([]string, 0, len(tags))
		for n := range tags {
			names = append(names, n)
		}
		sortStrings(names)
		for _, n := range names {
			t := tags[n]
			label := velo.SnapshotLabel(t.Snapshot)
			if t.Message != "" {
				fmt.Printf("%s  %s  %s\n", n, label, t.Message)
			} else {
				fmt.Printf("%s  %s\n", n, label)
			}
		}
		return nil
	}
	snapRef := ""
	if len(p.positionals) > 1 {
		snapRef = p.positionals[1]
	}
	id, err := s.store.ResolveSnapshotID(snapRef)
	if err != nil {
		return err
	}
	msg := p.value("message")
	if msg == "" {
		msg = p.value("m")
	}
	if err := s.store.SetTag(name, id, msg); err != nil {
		return err
	}
	fmt.Printf("tagged %s -> %s\n", name, id)
	return nil
}

func cmdPrune(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	if err := s.engine.Prune(s.cfg.Retention, ""); err != nil {
		return err
	}
	fmt.Println("pruned")
	return nil
}

func cmdGC(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	// GC waits for the current snapshot pass (short-lived write lease) rather
	// than refusing while a watch runs.
	removed, err := s.engine.GC(10 * time.Minute)
	if err != nil {
		return err
	}
	fmt.Printf("removed %d object(s)\n", removed)
	return nil
}

func cmdVerify(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	id := ""
	if len(p.positionals) > 0 {
		id, err = s.store.ResolveSnapshotID(p.positionals[0])
		if err != nil {
			return err
		}
	}
	bad, err := s.engine.Verify(id)
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		for _, b := range bad {
			fmt.Println(b)
		}
		return fmt.Errorf("verification failed: %d corrupt file(s)", len(bad))
	}
	fmt.Println("ok")
	return nil
}

func cmdMigrate(p *parsed) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	warnings, err := s.engine.Migrate(func(format string, args ...any) {
		fmt.Printf("velo: "+format+"\n", args...)
	})
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Println(w)
	}
	fmt.Printf("migrated %s to content-addressed format\n", s.cfg.DestAbs)
	return nil
}

func cmdPush(p *parsed) error {
	return remoteSync(p, true)
}

func cmdPull(p *parsed) error {
	return remoteSync(p, false)
}

func remoteSync(p *parsed, push bool) error {
	root, err := singleRoot(p)
	if err != nil {
		return err
	}
	if len(p.positionals) == 0 {
		return fmt.Errorf("push/pull need an rclone remote path")
	}
	remote := p.positionals[0]
	s, err := setupRoot(root, p)
	if err != nil {
		return err
	}
	if err := s.store.Open(); err != nil {
		return err
	}
	bin := p.value("rclone")
	if bin == "" {
		bin = "rclone"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("rclone not found (%v); install rclone or pass --rclone", err)
	}
	src, dst := s.cfg.DestAbs, remote
	if !push {
		src, dst = remote, s.cfg.DestAbs
	}
	if err := runRclone(path, os.Stdout, os.Stderr, "sync", "--exclude", "daemon.pid", "--exclude", "daemon.log", src, dst); err != nil {
		return fmt.Errorf("rclone sync %s -> %s: %w", src, dst, err)
	}
	fmt.Printf("%s %s -> %s\n", map[bool]string{true: "pushed", false: "pulled"}[push], src, dst)
	if p.bools["verify"] {
		if err := rcloneCheck(path, src, dst, os.Stdout, os.Stderr); err != nil {
			return err
		}
		fmt.Printf("verified %s\n", dst)
	}
	return nil
}

// rcloneCheck compares source and destination after a sync. The store's lock
// files carry no content and may be created at any time, so they are ignored.
func rcloneCheck(bin, src, dst string, stdout, stderr io.Writer) error {
	if err := runRclone(bin, stdout, stderr, "check", "--one-way", "--exclude", ".lock", "--exclude", ".write.lock", "--exclude", "daemon.pid", "--exclude", "daemon.log", src, dst); err != nil {
		return fmt.Errorf("rclone check %s -> %s failed: %w", src, dst, err)
	}
	return nil
}

// runRclone is the single spawn path for rclone; callers shape the error.
func runRclone(bin string, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func cmdHash(p *parsed) error {
	if len(p.positionals) == 0 {
		return fmt.Errorf("hash needs a file path")
	}
	for _, path := range p.positionals {
		sum, size, err := velo.HashFile(path)
		if err != nil {
			return err
		}
		fmt.Printf("%s  %d  %s\n", sum, size, path)
	}
	return nil
}

func isHexish(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return len(s) > 0
}

func looksLikeSnapshotID(s string) bool {
	return strings.Contains(s, "T") && strings.Contains(s, "Z")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func cmdDaemon(p *parsed) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("daemon is not supported on windows")
	}
	if len(p.positionals) > 0 {
		switch p.positionals[0] {
		case "stop":
			return cmdDaemonStop(p)
		case "status":
			return cmdDaemonStatus(p)
		}
	}
	pidPath, logPath, err := daemonFiles(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
		return err
	}
	if pid, ok := readDaemonPid(pidPath); ok {
		return fmt.Errorf("velo daemon already running (pid %d)", pid)
	}
	// Claim the pid file atomically with our own pid, so a concurrent start fails.
	_ = os.Remove(pidPath) // stale: readDaemonPid found no live process
	claim, err := os.OpenFile(pidPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("another velo daemon start is in progress: %w", err)
	}
	fmt.Fprintf(claim, "%d\n", os.Getpid())
	claim.Close()
	started := false
	defer func() {
		if !started {
			_ = os.Remove(pidPath)
		}
	}()
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// The child is plain `watch` with the same arguments, detached from the terminal.
	cmd := exec.Command(exe, append([]string{"watch"}, os.Args[2:]...)...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		return fmt.Errorf("velo daemon exited at startup (%v); see %s", err, logPath)
	case <-time.After(time.Second):
	}
	pid := cmd.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	started = true
	fmt.Printf("started velo daemon (pid %d), logs %s\n", pid, logPath)
	return nil
}

func cmdDaemonStop(p *parsed) error {
	p.positionals = p.positionals[1:]
	pidPath, _, err := daemonFiles(p)
	if err != nil {
		return err
	}
	pid, ok := readDaemonPid(pidPath)
	if !ok {
		fmt.Println("velo daemon: not running")
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop velo daemon (pid %d): %w", pid, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			_ = os.Remove(pidPath)
			fmt.Printf("stopped velo daemon (pid %d)\n", pid)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("velo daemon (pid %d) did not stop", pid)
}

func cmdDaemonStatus(p *parsed) error {
	p.positionals = p.positionals[1:]
	pidPath, logPath, err := daemonFiles(p)
	if err != nil {
		return err
	}
	pid, ok := readDaemonPid(pidPath)
	if !ok {
		fmt.Println("velo daemon: not running")
		return nil
	}
	fmt.Printf("velo daemon: running (pid %d), logs %s\n", pid, logPath)
	return nil
}

// readDaemonPid returns the pid in the pid file when that process is alive.
// A missing, unparsable or dead entry is stale: the file is removed.
func readDaemonPid(pidPath string) (int, bool) {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !processAlive(pid) {
		_ = os.Remove(pidPath)
		return 0, false
	}
	return pid, true
}

// daemonFiles resolves the pid and log paths from config alone, so stop and
// status work without opening the store or holding the encryption key.
func daemonFiles(p *parsed) (string, string, error) {
	roots, err := rootsFrom(p)
	if err != nil {
		return "", "", err
	}
	cfg, err := velo.LoadConfig(roots[0], overridesFrom(p))
	if err != nil {
		return "", "", err
	}
	return filepath.Join(cfg.DestAbs, "daemon.pid"), filepath.Join(cfg.DestAbs, "daemon.log"), nil
}

// processAlive uses signal 0, which can match a recycled pid after the original
// process exits; callers treat a stale pid file as not running only after this check.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		return false
	}
	return true
}
