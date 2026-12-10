package velo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"sync"
)

// Pattern is one gitignore-subset pattern.
type Pattern struct {
	Raw      string
	Neg      bool
	DirOnly  bool
	Anchored bool
	Segments []string
}

// ParsePattern parses one gitignore-subset pattern.
//   - leading "!" negates
//   - trailing "/" matches directories only
//   - a "/" anywhere else anchors the pattern to the root
//   - no slash means basename match at any depth
//   - "*" "?" "[...]" glob per segment, "**" spans segments
func ParsePattern(raw string) (*Pattern, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "#") {
		return nil, nil
	}
	p := &Pattern{Raw: raw}
	if strings.HasPrefix(s, "!") {
		p.Neg = true
		s = strings.TrimSpace(s[1:])
	}
	if strings.HasSuffix(s, "/") {
		p.DirOnly = true
		s = strings.TrimSuffix(s, "/")
	}
	if strings.HasPrefix(s, "/") {
		p.Anchored = true // a leading slash anchors, even for one segment
		s = strings.TrimPrefix(s, "/")
	}
	if s == "" {
		return nil, fmt.Errorf("invalid pattern %q: empty after modifiers", raw)
	}
	if strings.Contains(s, "/") {
		p.Anchored = true
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" {
			continue
		}
		if seg != "**" {
			if _, err := pathpkg.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("invalid pattern %q: %w", raw, err)
			}
		}
		p.Segments = append(p.Segments, seg)
	}
	if len(p.Segments) == 0 {
		return nil, fmt.Errorf("invalid pattern %q: no segments", raw)
	}
	return p, nil
}

func splitRel(rel string) []string {
	rel = strings.Trim(rel, "/")
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, "/")
}

func matchSegments(pat, segs []string) bool {
	if len(pat) == 0 {
		return len(segs) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(segs); i++ {
			if matchSegments(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	if !segMatch(pat[0], segs[0]) {
		return false
	}
	return matchSegments(pat[1:], segs[1:])
}

// segMatch matches one glob segment. Plain names, the common case, skip the
// slower glob matcher.
func segMatch(pat, s string) bool {
	if !strings.ContainsAny(pat, `*?[\`) {
		return pat == s
	}
	if rest := pat[1:]; pat[0] == '*' && !strings.ContainsAny(rest, `*?[\`) {
		return strings.HasSuffix(s, rest) // "*.pyc", "*~"
	}
	ok, err := pathpkg.Match(pat, s)
	return err == nil && ok
}

// Matches reports whether the pattern matches rel or any parent of rel
// (matching a directory matches everything under it).
func (p *Pattern) Matches(rel string, isDir bool) bool {
	return p.matchesSegs(splitRel(rel), isDir)
}

func (p *Pattern) matchesSegs(segs []string, isDir bool) bool {
	if !p.Anchored {
		// One basename segment: match any path segment, but a dir-only
		// pattern may not match a file's own name.
		if len(segs) == 0 {
			return false
		}
		if p.Segments[0] == "**" {
			return !p.DirOnly || len(segs) > 1 || isDir
		}
		for j, s := range segs {
			if p.DirOnly && j == len(segs)-1 && !isDir {
				break
			}
			if segMatch(p.Segments[0], s) {
				return true
			}
		}
		return false
	}
	for i := 1; i <= len(segs); i++ {
		prefixIsDir := i < len(segs) || isDir
		if p.DirOnly && !prefixIsDir {
			continue
		}
		if matchSegments(p.Segments, segs[:i]) {
			return true
		}
	}
	return false
}

// MayMatchUnder reports whether the pattern could match some path strictly
// under dirRel. Conservative: true whenever it cannot be ruled out.
func (p *Pattern) MayMatchUnder(dirRel string) bool {
	dirSegs := splitRel(dirRel)
	if !p.Anchored {
		return true // single segment may match some deeper basename
	}
	for _, seg := range p.Segments {
		if seg == "**" {
			return true
		}
	}
	if len(p.Segments) <= len(dirSegs) {
		return false
	}
	for i, ds := range dirSegs {
		if !segMatch(p.Segments[i], ds) {
			return false
		}
	}
	return true
}

var defaultIgnorePatterns = []string{
	// VCS and editors
	".git/", ".hg/", ".svn/", ".idea/",
	// dependencies / build output
	"node_modules/", "bower_components/", "dist/", "build/", "target/",
	".next/", ".nuxt/", ".turbo/", ".parcel-cache/",
	// python
	"__pycache__/", ".pytest_cache/", ".mypy_cache/", ".ruff_cache/", ".tox/", ".nox/", ".venv/", "venv/",
	// generic caches / coverage
	".cache/", "coverage/", ".nyc_output/",
	// velo's own ignore list is tool config, never user data
	".veloignore",
	// OS junk
	".DS_Store", "Thumbs.db", "desktop.ini",
	// bytecode / temp files
	"*.pyc", "*.pyo", "*.class", "*.tmp", "*.swp", "*~",
}

// Filter decides what the scanner includes. Evaluation order: built-in
// defaults, then .veloignore, then config ignore, then CLI ignore;
// last matching pattern wins. Explicit includes always win.
type Filter struct {
	patterns []*Pattern
	includes []*Pattern
	cfg      Config
	destRel  string // root-relative dest path; excludes the store from scans

	// binSeen remembers files found binary, keyed by path with size and mtime,
	// so a watch does not reopen unchanged binaries on every pass.
	binMu   sync.Mutex
	binSeen map[string]Fingerprint
}

// BuildFilter constructs a Filter for root/destAbs. cliIgnore/cliInclude are
// literal single patterns (repeatable flags), config patterns come from cfg.
func BuildFilter(rootAbs, destAbs string, cfg Config, cliIgnore, cliInclude []string) (*Filter, error) {
	f := &Filter{cfg: cfg}
	if rel, err := filepath.Rel(rootAbs, destAbs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		f.destRel = filepath.ToSlash(rel)
	}
	add := func(list *[]*Pattern, raw string) error {
		p, err := ParsePattern(raw)
		if err != nil {
			return err
		}
		if p != nil {
			*list = append(*list, p)
		}
		return nil
	}
	for _, raw := range defaultIgnorePatterns {
		if err := add(&f.patterns, raw); err != nil {
			return nil, err
		}
	}
	ignoreFilePatterns, err := readIgnoreFile(rootAbs)
	if err != nil {
		return nil, err
	}
	for _, raw := range ignoreFilePatterns {
		if err := add(&f.patterns, raw); err != nil {
			return nil, err
		}
	}
	for _, raw := range cfg.Ignores {
		if err := add(&f.patterns, raw); err != nil {
			return nil, fmt.Errorf("config ignore: %w", err)
		}
	}
	for _, raw := range cliIgnore {
		if err := add(&f.patterns, raw); err != nil {
			return nil, fmt.Errorf("--ignore: %w", err)
		}
	}
	for _, raw := range cfg.Includes {
		if err := add(&f.includes, raw); err != nil {
			return nil, fmt.Errorf("config include: %w", err)
		}
	}
	for _, raw := range cliInclude {
		if err := add(&f.includes, raw); err != nil {
			return nil, fmt.Errorf("--include: %w", err)
		}
	}
	return f, nil
}

func readIgnoreFile(rootAbs string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(rootAbs, ".veloignore"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read .veloignore: %w", err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out, nil
}

// Included reports whether rel is explicitly included (beats every ignore
// and both the binary and size gates). The dest store is never includable.
func (f *Filter) Included(rel string, isDir bool) bool {
	if f.inDest(rel) {
		return false
	}
	return f.includedSegs(splitRel(rel), isDir)
}

func (f *Filter) includedSegs(segs []string, isDir bool) bool {
	for _, p := range f.includes {
		if p.matchesSegs(segs, isDir) {
			return true
		}
	}
	return false
}

// inDest reports whether rel is the dest store or inside it. The dest is
// always excluded, even from explicit includes, so snapshots never back up
// the store itself.
func (f *Filter) inDest(rel string) bool {
	if f.destRel == "" {
		return false
	}
	rel = strings.Trim(rel, "/")
	return rel == f.destRel || strings.HasPrefix(rel, f.destRel+"/")
}

// Ignored reports whether rel is ignored (last matching pattern wins).
func (f *Filter) Ignored(rel string, isDir bool) bool {
	if f.inDest(rel) {
		return true
	}
	segs := splitRel(rel)
	if f.includedSegs(segs, isDir) {
		return false
	}
	ignored := false
	for _, p := range f.patterns {
		if p.matchesSegs(segs, isDir) {
			ignored = !p.Neg
		}
	}
	return ignored
}

// MayDescend reports whether an ignored directory must still be walked
// because an include or an anchored negation may match beneath it. A loose
// negation (no slash, e.g. "!*.log") cannot re-include files under an
// excluded folder, matching git's rule; only anchored negations descend.
func (f *Filter) MayDescend(rel string) bool {
	if f.inDest(rel) {
		return false
	}
	for _, p := range f.includes {
		if p.MayMatchUnder(rel) {
			return true
		}
	}
	for _, p := range f.patterns {
		if p.Neg && p.Anchored && p.MayMatchUnder(rel) {
			return true
		}
	}
	return false
}

// GateSkipPath applies the size and binary gates to a file path. Explicit
// includes bypass both. Reads at most 512 bytes, and only when the binary
// gate is active, and not for a binary remembered from an earlier pass.
func (f *Filter) GateSkipPath(rel, path string, fp Fingerprint) (bool, string, error) {
	if f.Included(rel, false) {
		return false, "", nil
	}
	if f.cfg.MaxSize > 0 && fp.Size > f.cfg.MaxSize {
		return true, "size", nil
	}
	if f.cfg.IgnoreBinary {
		binary, err := f.isBinaryCached(rel, path, fp)
		if err != nil {
			return false, "", err
		}
		if binary {
			return true, "binary", nil
		}
	}
	return false, "", nil
}

// isBinaryCached answers from binSeen when the file's size and mtime are
// unchanged; otherwise it reads the file and remembers a binary verdict.
// shortcut: trusts size+mtime like the unchanged-file check; verifyModified does not re-check skipped binaries.
func (f *Filter) isBinaryCached(rel, path string, fp Fingerprint) (bool, error) {
	f.binMu.Lock()
	seen, ok := f.binSeen[rel]
	f.binMu.Unlock()
	if ok && seen.Size == fp.Size && seen.MtimeUnixNano == fp.MtimeUnixNano {
		return true, nil
	}
	binary, err := IsBinaryFile(path)
	if err != nil {
		return false, err
	}
	f.binMu.Lock()
	if binary {
		if f.binSeen == nil {
			f.binSeen = map[string]Fingerprint{}
		}
		f.binSeen[rel] = fp
	} else {
		delete(f.binSeen, rel)
	}
	f.binMu.Unlock()
	return binary, nil
}

// forgetBinaries drops remembered binaries that are no longer in the tree.
func (f *Filter) forgetBinaries(live map[string]bool) {
	f.binMu.Lock()
	defer f.binMu.Unlock()
	for rel := range f.binSeen {
		if !live[rel] {
			delete(f.binSeen, rel)
		}
	}
}

// GateExcluded applies the size and binary gates. Explicit includes bypass
// both gates. Returns the reason when excluded.
func (f *Filter) GateExcluded(rel string, size int64, isBinary bool) (bool, string) {
	if f.Included(rel, false) {
		return false, ""
	}
	if f.cfg.MaxSize > 0 && size > f.cfg.MaxSize {
		return true, "size"
	}
	if f.cfg.IgnoreBinary && isBinary {
		return true, "binary"
	}
	return false, ""
}

// IsBinaryFile reports true when the first 512 bytes contain a NUL byte.
func IsBinaryFile(path string) (bool, error) {
	fh, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer fh.Close()
	buf := make([]byte, 512)
	n, err := fh.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}
