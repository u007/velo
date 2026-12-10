package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"veto/internal/veto"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "veto: %v\n", err)
		os.Exit(1)
	}
}

const usage = `veto — hardlink-incremental directory versioning

Usage: veto <command> [flags] [paths...]

Commands:
  init      Create the backup store and .vetoconf.conf template
  watch     Poll the directory and snapshot changes (default)
  once      Take one snapshot now (no change -> no snapshot)
  status    Show pending changes vs the latest snapshot
  list      List snapshots (newest first)
  log       Show change history, git-log style
  show      Show one snapshot's changes, or one file's content
  diff      Diff two snapshots, or a snapshot vs the working tree
  cat       Print a stored file, whole or a byte range
  restore   Restore files/folders from a snapshot
  prune     Delete snapshots older than retention
  verify    Re-hash stored files and report corruption
  hash      Print the SHA-256 of a working file
  version   Print the version
  help      Print this help

Global flags:
  --config PATH        Config file (default <root>/.vetoconf.conf)
  --root DIR           Watched root (repeatable; default .)
  --interval DUR       Poll interval (default 12s)
  --dest DIR           Backup destination (default <root>/.veto)
  --retention DUR      Keep snapshots for this long (default 7d, 0 = forever)
  --workers N          Concurrent copy workers (default 20)
  --max-size SIZE      Skip files bigger than this (default 20MB, 0 = unlimited)
  --ignore PATTERN     Extra ignore pattern (repeatable)
  --include PATTERN    Force-include a path (repeatable, beats ignores/gates)
  --ignore-binary=BOOL Skip binary files (default true)
  --                End flag parsing; later args are paths

See README.md for the full manual.
`

type parsed struct {
	values      map[string]string
	multi       map[string][]string
	bools       map[string]bool
	positionals []string
}

func (p *parsed) value(name string) string {
	if v, ok := p.values[name]; ok {
		return v
	}
	return ""
}

func (p *parsed) has(name string) bool {
	if _, ok := p.values[name]; ok {
		return true
	}
	if _, ok := p.bools[name]; ok {
		return true
	}
	return false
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

// valueFlags take one argument; boolFlags take none; everything else is a path.
var valueFlags = map[string]bool{
	"config": true, "root": true, "interval": true, "dest": true, "retention": true,
	"workers": true, "max-size": true, "ignore": true, "include": true,
	"limit": true, "skip": true, "range": true, "hash": true, "file": true, "to": true,
}

var multiFlags = map[string]bool{"root": true, "ignore": true, "include": true}

var boolFlags = map[string]bool{
	"short": true, "oneline": true, "name-status": true, "overwrite": true,
	"ignore-binary": true, "help": true, "h": true,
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
				b, err := veto.ParseBool(inline)
				if err != nil {
					return nil, fmt.Errorf("--%s: %w", name, err)
				}
				p.bools[name] = b
			} else {
				p.bools[name] = true
			}
			continue
		}
		return nil, fmt.Errorf("unknown flag %q (run 'veto help')", arg)
	}
	return p, nil
}

func run(args []string) error {
	if len(args) == 0 {
		args = []string{"watch"}
	}
	if strings.HasPrefix(args[0], "-") {
		// Flags without a command: default to watch.
		args = append([]string{"watch"}, args...)
	}
	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "version", "-v", "--version":
		fmt.Printf("veto %s\n", version)
		return nil
	}
	p, err := parseArgs(rest)
	if err != nil {
		return err
	}
	if p.bools["help"] || p.bools["h"] {
		fmt.Print(usage)
		return nil
	}
	switch cmd {
	case "init":
		return cmdInit(p)
	case "watch":
		return cmdWatch(p)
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
	case "prune":
		return cmdPrune(p)
	case "verify":
		return cmdVerify(p)
	case "hash":
		return cmdHash(p)
	default:
		return fmt.Errorf("unknown command %q (run 'veto help')", cmd)
	}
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

func overridesFrom(p *parsed) veto.Overrides {
	ov := veto.Overrides{
		Interval:   p.value("interval"),
		Dest:       p.value("dest"),
		Retention:  p.value("retention"),
		MaxSize:    p.value("max-size"),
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
	return ov
}

type rootSetup struct {
	cfg    veto.Config
	filter *veto.Filter
	store  *veto.Store
	engine *veto.Engine
}

func setupRoot(root string, p *parsed) (*rootSetup, error) {
	cfg, err := veto.LoadConfig(root, overridesFrom(p))
	if err != nil {
		return nil, err
	}
	filter, err := veto.BuildFilter(root, cfg.DestAbs, cfg, p.multi["ignore"], p.multi["include"])
	if err != nil {
		return nil, err
	}
	store := veto.NewStore(root, cfg.DestAbs)
	return &rootSetup{cfg: cfg, filter: filter, store: store, engine: veto.NewEngine(store)}, nil
}

const confTemplate = `# veto configuration for this directory.
# Precedence: built-in defaults < this file < CLI flags.
# Interval accepts Go durations plus d (days) and w (weeks): 12s, 30m, 7d.
interval = 12s
# dest = .veto
# retention = 7d
# workers = 20
# maxSize = 20MB
# ignoreBinary = true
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
		confPath := filepath.Join(root, veto.ConfigFileName)
		if _, err := os.Stat(confPath); errIsNotExist(err) {
			if err := os.WriteFile(confPath, []byte(confTemplate), 0o644); err != nil {
				return fmt.Errorf("write %s: %w", confPath, err)
			}
			fmt.Printf("wrote %s\n", confPath)
		}
		fmt.Printf("initialised store %s for %s\n", setup.cfg.DestAbs, root)
	}
	return nil
}

func cmdWatch(p *parsed) error {
	roots, err := rootsFrom(p)
	if err != nil {
		return err
	}
	setups := make([]*rootSetup, 0, len(roots))
	for _, root := range roots {
		s, err := setupRoot(root, p)
		if err != nil {
			return err
		}
		setups = append(setups, s)
	}
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		close(stop)
	}()
	logf := func(format string, args ...any) {
		fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
	if len(setups) == 1 {
		s := setups[0]
		fmt.Printf("watching %s (dest %s, interval %s, retention %s)\n", s.cfg.Root, s.cfg.DestAbs, s.cfg.Interval, s.cfg.Retention)
		return veto.Watch(s.engine, s.cfg, s.filter, stop, logf)
	}
	errs := make(chan error, len(setups))
	for _, s := range setups {
		s := s
		go func() {
			fmt.Printf("watching %s (dest %s, interval %s)\n", s.cfg.Root, s.cfg.DestAbs, s.cfg.Interval)
			errs <- veto.Watch(s.engine, s.cfg, s.filter, stop, logf)
		}()
	}
	var firstErr error
	for range setups {
		if err := <-errs; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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
		res, err := s.engine.Snapshot(veto.SnapshotOptions{
			Config: s.cfg,
			Filter: s.filter,
			Logf:   func(format string, args ...any) { fmt.Printf("veto: "+format+"\n", args...) },
		})
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf("snapshot %s: +%d ~%d -%d\n", res.ID, len(res.Added), len(res.Modified), len(res.Deleted))
		} else {
			fmt.Printf("no changes since %s\n", res.ID)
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
		last, err := s.store.LastID()
		if err != nil {
			return err
		}
		entries, err := veto.StatusSummary(s.cfg, s.filter, s.store)
		if err != nil {
			return err
		}
		if !p.bools["short"] {
			if last == "" {
				fmt.Printf("root:    %s\nstore:   %s\nsnapshot: (none)\n", s.cfg.Root, s.cfg.DestAbs)
			} else {
				fmt.Printf("root:    %s\nstore:   %s\nsnapshot: %s\n", s.cfg.Root, s.cfg.DestAbs, last)
			}
		}
		// status is sorted but unpaginated: the working-tree diff is bounded by
		// the tree itself and spec only paginates list/log.
		w := bufio.NewWriter(os.Stdout)
		if err := veto.FormatNameStatus(entries, w); err != nil {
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
		} else {
			fmt.Printf("%s  %s  +%d ~%d -%d\n", info.Meta.ID, info.Meta.CreatedAt.Format(time.RFC3339),
				len(info.Meta.Added), len(info.Meta.Modified), len(info.Meta.Deleted))
		}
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
	limit, err := p.intValue("limit", 50)
	if err != nil {
		return err
	}
	skip, err := p.intValue("skip", 0)
	if err != nil {
		return err
	}
	filterPath := ""
	if len(p.positionals) > 0 {
		filterPath = p.positionals[0]
	}
	infos, err := s.store.Log(filterPath, skip, limit)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for _, info := range infos {
		switch {
		case p.bools["short"] || p.bools["name-status"]:
			if err := veto.FormatNameStatus(veto.ChangeEntries(info.Meta), w); err != nil {
				return err
			}
		case p.bools["oneline"]:
			fmt.Fprintln(w, veto.FormatLogOneline(info.Meta))
		default:
			if err := veto.FormatLogBlock(info.Meta, w); err != nil {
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
		for _, ent := range meta.Entries {
			if ent.Path == strings.Trim(paths[0], "/") {
				return printEntry(s, id, ent, p.value("range"))
			}
		}
		return fmt.Errorf("%s has no entry %q", id, paths[0])
	}
	meta, err := s.store.ReadMeta(id)
	if err != nil {
		return err
	}
	// show prints one snapshot or one file; entries are sorted by ChangeEntries
	// but unpaginated per spec (only list/log take --skip/--limit).
	entries := veto.ChangeEntries(meta)
	if len(paths) > 0 {
		entries = filterEntries(entries, paths)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	if p.bools["short"] {
		return veto.FormatNameStatus(entries, w)
	}
	return veto.FormatLogBlock(meta, w)
}

func filterEntries(entries []veto.LogEntry, paths []string) []veto.LogEntry {
	var out []veto.LogEntry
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
	args := p.positionals
	var aID, bID string
	var pathFilter string
	switch len(args) {
	case 0:
		// latest snapshot vs working tree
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
		for _, ps := range p.positionals[2:] {
			pathFilter = ps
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
	entries, err := veto.DiffStatus(s.store, s.cfg, s.filter, aID, bID)
	if err != nil {
		return err
	}
	if pathFilter != "" {
		var kept []veto.LogEntry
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
		return veto.FormatNameStatus(entries, w)
	}
	for _, e := range entries {
		if err := printDiffEntry(s, aID, bID, e, w); err != nil {
			return err
		}
	}
	return nil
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

func printEntry(s *rootSetup, id string, ent veto.Entry, rangeSpec string) error {
	start, end, err := veto.ParseRange(rangeSpec, ent.Size)
	if err != nil {
		return err
	}
	return s.store.ReadEntryChunk(id, ent, start, end, os.Stdout)
}

func printDiffEntry(s *rootSetup, aID, bID string, e veto.LogEntry, w *bufio.Writer) error {
	fmt.Fprintf(w, "diff %s %s %s\n", e.Status, aID, e.Path)
	aBytes := []byte{}
	if e.Status != "A" {
		b, err := s.store.ReadSnapshotFile(aID, e.Path)
		if err != nil {
			return err
		}
		aBytes = b
	}
	bBytes := []byte{}
	if e.Status != "D" {
		if bID != "" {
			b, err := s.store.ReadSnapshotFile(bID, e.Path)
			if err != nil {
				return err
			}
			bBytes = b
		} else {
			b, err := os.ReadFile(filepath.Join(s.cfg.Root, filepath.FromSlash(e.Path)))
			if err != nil && !errIsNotExist(err) {
				return err
			}
			bBytes = b
		}
	}
	diff := veto.UnifiedDiff(aID+":"+e.Path, bID+":"+e.Path, aBytes, bBytes)
	fmt.Fprint(w, diff)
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
	destDir := p.value("to")
	if destDir == "" {
		destDir = s.cfg.Root
	} else if !filepath.IsAbs(destDir) {
		destDir = filepath.Join(s.cfg.Root, destDir)
	}
	overwrite := p.bools["overwrite"]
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
		result, err := s.store.RestoreEntry(matches[0].Snapshot, matches[0].Entry, destDir, overwrite)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s\n", result, matches[0].Entry.Path)
		return nil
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
	var selected []veto.Entry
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
		result, err := s.store.RestoreEntry(id, ent, destDir, overwrite)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s\n", result, ent.Path)
	}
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
	if err := s.engine.Prune(s.cfg.Retention, ""); err != nil {
		return err
	}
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
	id := ""
	if len(p.positionals) > 0 {
		var err error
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

func cmdHash(p *parsed) error {
	if len(p.positionals) == 0 {
		return fmt.Errorf("hash needs a file path")
	}
	for _, path := range p.positionals {
		sum, size, err := veto.HashFile(path)
		if err != nil {
			return err
		}
		fmt.Printf("%s  %d  %s\n", sum, size, path)
	}
	return nil
}

// singleRoot resolves the root for history commands, where positional
// arguments are command data (path filters, snapshot ids), not roots.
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

func errIsNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }
