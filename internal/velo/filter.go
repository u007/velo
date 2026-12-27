package velo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Pattern is one gitignore-subset pattern.
type Pattern struct {
	Raw      string
	Neg      bool
	DirOnly  bool
	Anchored bool
	// Loose marks a nested .gitignore pattern that git would match at any depth
	// below its directory (no "/" at its beginning or middle), plus a bare
	// "**/foo" pattern which matches a basename at any depth. Velo anchors it
	// under that directory so matching stays there, but MayDescend must not
	// treat it as a reason to walk an ignored folder.
	Loose bool
	// literalPrefix holds the directory segments from parseNestedPattern.
	// They are matched literally (not as globs) so a directory named "[id]"
	// matches itself and not "i/" or "d/".
	literalPrefix []string
	Segments      []string
}

// ParsePattern parses one gitignore-subset pattern.
//   - leading "!" negates
//   - trailing "/" matches directories only
//   - a "/" anywhere else anchors the pattern to the root
//   - no slash means basename match at any depth
//   - "*" "?" "[...]" glob per segment, "**" spans segments
//   - backslash escapes: "\#" literal hash, "\!" literal bang, "\ " literal
//     space, "\\" literal backslash
func ParsePattern(raw string) (*Pattern, error) {
	// Strip line ending only; trailing unescaped whitespace is handled below.
	s := strings.TrimSuffix(raw, "\r")
	s = strings.TrimSuffix(s, "\n")

	// Trim trailing unescaped spaces/tabs (gitignore ignores them unless escaped).
	s = trimTrailingUnescapedSpaces(s)

	// Skip blank lines.
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}

	// Comment: first non-space character is "#" (unescaped).
	if isCommentLine(s) {
		return nil, nil
	}

	p := &Pattern{Raw: raw}
	// Check for leading unescaped "!" (negation) BEFORE unescaping,
	// so "\!bang" stays literal and "!bang" is a negation.
	if len(s) > 0 && s[0] == '!' {
		p.Neg = true
		s = s[1:]
	}
	// Unescape gitignore escape sequences
	unescaped, err := unescapeGitignore(s)
	if err != nil {
		return nil, fmt.Errorf("invalid pattern %q: %w", raw, err)
	}
	s = unescaped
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

// trimTrailingUnescapedSpaces removes trailing spaces and tabs that are not
// escaped with a backslash. Escaped whitespace ("\ ", "\t") is preserved.
func trimTrailingUnescapedSpaces(s string) string {
	end := len(s)
	for end > 0 && (s[end-1] == ' ' || s[end-1] == '\t') {
		if end >= 2 && s[end-2] == '\\' {
			break // escaped whitespace, keep it
		}
		end--
	}
	return s[:end]
}

// isCommentLine reports whether the first non-space character is an unescaped "#".
func isCommentLine(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t':
			continue
		case '#':
			return true
		default:
			return false
		}
	}
	return false
}

// unescapeGitignore converts gitignore escape sequences to literal characters:
// "\#" -> "#", "\!" -> "!", "\ " -> " ", "\\" -> "\". Any other backslash
// sequence keeps the escaped character as-is.
func unescapeGitignore(s string) (string, error) {
	var result strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\\' {
			if i+1 >= len(s) {
				return "", fmt.Errorf("trailing backslash")
			}
			result.WriteByte(s[i+1])
			i += 2
		} else {
			result.WriteByte(s[i])
			i++
		}
	}
	return result.String(), nil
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
	// Git-unescaped patterns may contain literal backslashes. path.Match also
	// treats backslash as an escape, so double them before matching.
	escaped := strings.ReplaceAll(pat, "\\", "\\\\")
	ok, err := pathpkg.Match(escaped, s)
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
	// Match the literal directory prefix first (from parseNestedPattern).
	for i, ls := range p.literalPrefix {
		if i >= len(segs) || segs[i] != ls {
			return false
		}
	}
	rest := segs[len(p.literalPrefix):]
	for i := 1; i <= len(rest); i++ {
		prefixIsDir := i < len(rest) || isDir
		if p.DirOnly && !prefixIsDir {
			continue
		}
		if matchSegments(p.Segments, rest[:i]) {
			return true
		}
	}
	return false
}

// MayMatchUnder reports whether the pattern could match some path strictly
// under dirRel. Conservative: true whenever it cannot be ruled out. Segments
// are compared left to right: a literal or glob mismatch rules the directory
// out, reaching a "**" segment cannot be ruled out, and when the directory's
// segments run out first a match is possible only if pattern segments remain.
func (p *Pattern) MayMatchUnder(dirRel string) bool {
	if !p.Anchored {
		return true // single segment may match some deeper basename
	}
	dirSegs := splitRel(dirRel)
	// Match the literal directory prefix first.
	for i, ls := range p.literalPrefix {
		if i >= len(dirSegs) || dirSegs[i] != ls {
			return false
		}
	}
	restDirs := dirSegs[len(p.literalPrefix):]
	if len(restDirs) == 0 {
		return len(p.Segments) > 0 // pattern has segments remaining below dirRel
	}
	for i, ds := range restDirs {
		if i >= len(p.Segments) {
			return false // the pattern ends at or above dirRel
		}
		if p.Segments[i] == "**" {
			return true
		}
		if !segMatch(p.Segments[i], ds) {
			return false
		}
	}
	return len(p.Segments) > len(restDirs)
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

// defaultDirNames are directory names that velo never descends into when
// looking for nested .gitignore files. They mirror the DirOnly entries in
// defaultIgnorePatterns. Kept separate so findNestedGitignores can reuse them
// without duplicating the list.
var defaultDirNames = []string{
	".git", ".hg", ".svn", ".idea",
	"node_modules", "bower_components", "dist", "build", "target",
	".next", ".nuxt", ".turbo", ".parcel-cache",
	"__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache",
	".tox", ".nox", ".venv", "venv",
	".cache", "coverage", ".nyc_output",
}

// defaultEnvNegations un-ignore .env files so they stay tracked even when a
// project's .gitignore ignores them. They are negations (not includes) so a
// user can still opt out with .veloignore or --ignore, and because they are
// unanchored they never force velo to descend into ignored folders like
// node_modules.
var defaultEnvNegations = []string{
	"!.env",
	"!.env.*",
}

// defaultEnvFolderIgnores re-ignores directories named .env (e.g. a Python
// virtualenv) so velo never walks into them and backs up the whole
// environment. It sits after defaultEnvNegations so .env files are still
// tracked; only the folder itself is excluded. GitHub's Python .gitignore
// template lists `.env`, which matches both files and directories.
var defaultEnvFolderIgnores = []string{
	".env/",
}

// Filter decides what the scanner includes. Evaluation order: built-in
// defaults, then .gitignore (root then nested), then built-in env negations,
// then built-in .env/ folder ignores, then .veloignore, then config ignore,
// then CLI ignore; last matching pattern wins. Explicit includes always win.
type Filter struct {
	patterns []*Pattern
	includes []*Pattern
	cfg      Config
	destRel  string // root-relative dest path; excludes the store from scans

	// binSeen remembers files found binary, keyed by path with size and mtime,
	// so a watch does not reopen unchanged binaries on every pass.
	binMu   sync.Mutex
	binSeen map[string]Fingerprint

	// Warnings are non-fatal problems read from ignore files, such as an
	// unparseable .gitignore line that was skipped. The caller prints them.
	Warnings []string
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
	gitIgnorePatterns, gitIgnoreWarnings, err := readIgnoreFile(rootAbs, ".gitignore", true)
	if err != nil {
		return nil, err
	}
	f.Warnings = append(f.Warnings, gitIgnoreWarnings...)
	for _, raw := range gitIgnorePatterns {
		if err := add(&f.patterns, raw); err != nil {
			return nil, fmt.Errorf("read .gitignore: %w", err)
		}
	}
	// Nested .gitignore files in subdirectories. Each line is scoped to its
	// directory by parseNestedPattern: a line with a "/" at its beginning or
	// middle matches exactly under "dirRel/", any other line at any depth under
	// it. Processed in sorted order so deeper directories override shallower
	// ones (last match wins).
	// Skip directories already ignored by defaults and root .gitignore; git
	// never reads a .gitignore inside an ignored folder.
	currentPatterns := make([]*Pattern, len(f.patterns))
	copy(currentPatterns, f.patterns)
	nestedGitignores, nestedWarnings, err := findNestedGitignores(rootAbs, f.destRel, func(rel string) bool {
		return dirIgnoredBy(currentPatterns, rel)
	})
	if err != nil {
		return nil, err
	}
	f.Warnings = append(f.Warnings, nestedWarnings...)
	var nestedDirs []string
	for dirRel := range nestedGitignores {
		nestedDirs = append(nestedDirs, dirRel)
	}
	sort.Strings(nestedDirs)
	for _, dirRel := range nestedDirs {
		for _, raw := range nestedGitignores[dirRel] {
			p, err := parseNestedPattern(dirRel, raw)
			if err != nil {
				f.Warnings = append(f.Warnings, fmt.Sprintf("skip unparseable nested .gitignore line in %s/.gitignore: %v", dirRel, err))
				continue
			}
			f.patterns = append(f.patterns, p)
		}
	}
	// Built-in env negations un-ignore .env files even when .gitignore ignores
	// them. They sit right after .gitignore so they win over it, before
	// .veloignore/config/CLI ignores so a user can still opt out.
	for _, raw := range defaultEnvNegations {
		if err := add(&f.patterns, raw); err != nil {
			return nil, err
		}
	}
	// Built-in .env/ folder ignores re-ignore directories named .env (e.g. a
	// Python virtualenv) so velo never walks into them. They sit after the
	// env negations so .env files are still tracked; only the folder itself
	// is excluded. GitHub's Python .gitignore template lists `.env`, which
	// matches both files and directories.
	for _, raw := range defaultEnvFolderIgnores {
		if err := add(&f.patterns, raw); err != nil {
			return nil, err
		}
	}
	veloIgnorePatterns, _, err := readIgnoreFile(rootAbs, ".veloignore", false)
	if err != nil {
		return nil, err
	}
	for _, raw := range veloIgnorePatterns {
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

// parseNestedPattern scopes one line of dirRel/.gitignore to that directory.
// Git anchors a pattern that has a "/" at its beginning or middle; a trailing
// "/" does not count. ParsePattern applies that same rule, so its verdict
// decides. An unanchored line matches at any depth under dirRel, so "**" is
// inserted before its segments. Every nested pattern is anchored (matching
// stays under dirRel), and an unanchored one is marked Loose.
//
// The dirRel segments are literal directory names and must bypass glob
// matching: they are stored in literalPrefix, not run through ParsePattern, so a
// directory named "[id]" matches itself and not "i/" or "d/".
func parseNestedPattern(dirRel, raw string) (*Pattern, error) {
	gitPat, err := ParsePattern(raw)
	if err != nil {
		return nil, err
	}
	if gitPat == nil {
		return nil, fmt.Errorf("%q is not a pattern", raw)
	}

	dirSegs := splitRel(dirRel)

	// Segments holds only the pattern's segments (glob semantics). dirRel
	// segments are stored in literalPrefix and matched literally, so glob
	// characters in a directory name are not interpreted.
	var segs []string
	if !gitPat.Anchored {
		segs = append(segs, "**")
	}
	segs = append(segs, gitPat.Segments...)

	loose := !gitPat.Anchored
	// A pattern of exactly "**/foo" matches a basename at any depth under the
	// directory, like an unanchored pattern, so it must not force descent based
	// on directory names alone. Longer patterns such as "**/dist/.gitkeep"
	// descend into subdirectories and are not Loose.
	if len(gitPat.Segments) == 2 && gitPat.Segments[0] == "**" {
		loose = true
	}

	p := &Pattern{
		Raw:           raw,
		Neg:           gitPat.Neg,
		DirOnly:       gitPat.DirOnly,
		Anchored:      true, // nested patterns are anchored to their directory
		Loose:         loose,
		literalPrefix: dirSegs,
		Segments:      segs,
	}
	return p, nil
}

// readIgnoreFile reads an ignore file. When lenient is true, unparseable
// lines are skipped and recorded in the warnings instead of failing.
func readIgnoreFile(rootAbs, name string, lenient bool) ([]string, []string, error) {
	data, err := os.ReadFile(filepath.Join(rootAbs, name))
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", name, err)
	}
	return parseIgnoreLines(data, name, lenient)
}

// parseIgnoreLines parses the lines of an ignore file. When lenient is true,
// unparseable lines are skipped and recorded in warnings instead of failing.
func parseIgnoreLines(data []byte, source string, lenient bool) ([]string, []string, error) {
	var out []string
	var warnings []string
	for i, raw := range strings.Split(string(data), "\n") {
		// Only strip the line ending; ParsePattern handles trailing
		// unescaped whitespace and leading whitespace itself.
		line := strings.TrimSuffix(raw, "\r")
		p, err := ParsePattern(line)
		if err != nil {
			if lenient {
				warnings = append(warnings, fmt.Sprintf("skip unparseable line %d in %s: %v", i+1, source, err))
				continue
			}
			return nil, nil, fmt.Errorf("%s:%d: %s: %w", source, i+1, line, err)
		}
		if p == nil {
			continue // blank line or comment
		}
		out = append(out, line)
	}
	return out, warnings, nil
}

// findNestedGitignores walks rootAbs and returns the parsed patterns from each
// .gitignore file found in a subdirectory, keyed by that directory's
// root-relative path. The root's own .gitignore is not included. The dest
// store directory and ignored folders are skipped: git never reads a
// .gitignore inside a folder its own rules ignore, so velo doesn't either.
// Warnings (walk errors, real read errors) are returned separately.
// ignoredDir is called for each directory; if true, the directory and its
// children are skipped.
func findNestedGitignores(rootAbs, destRel string, ignoredDir func(rel string) bool) (map[string][]string, []string, error) {
	result := make(map[string][]string)
	var warnings []string
	err := filepath.WalkDir(rootAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if isHandleLimit(walkErr) {
				// A directory skipped for lack of handles would silently lose
				// its rules; fail the scan rather than cache "no rules".
				return fmt.Errorf("nested .gitignore scan %s: %w", path, walkErr)
			}
			warnings = append(warnings, fmt.Sprintf("skip directory during nested .gitignore scan: %v", walkErr))
			return nil
		}
		if path == rootAbs {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootAbs, path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skip directory %s during nested .gitignore scan: %v", path, err))
			return nil
		}
		rel = filepath.ToSlash(rel)
		// Skip the dest store directory; never read .gitignore from inside it.
		if destRel != "" && (rel == destRel || strings.HasPrefix(rel, destRel+"/")) {
			return filepath.SkipDir
		}
		// Skip default-ignored folder names; git wouldn't read .gitignore from them either.
		segs := splitRel(rel)
		for _, seg := range segs {
			for _, bad := range defaultDirNames {
				if seg == bad {
					return filepath.SkipDir
				}
			}
		}
		// Skip directories already ignored by accumulated rules; git never
		// reads a .gitignore inside a folder it ignores.
		if ignoredDir != nil && ignoredDir(rel) {
			return filepath.SkipDir
		}
		giPath := filepath.Join(path, ".gitignore")
		data, err := os.ReadFile(giPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // no .gitignore here
			}
			if isHandleLimit(err) {
				// Not "no rules": the file may hold rules this pass cannot see.
				return fmt.Errorf("read %s during nested .gitignore scan: %w", giPath, err)
			}
			warnings = append(warnings, fmt.Sprintf("read %s during nested .gitignore scan: %v", giPath, err))
			return nil
		}
		patterns, w, err := parseIgnoreLines(data, giPath, true)
		if err != nil {
			warnings = append(warnings, w...)
			return err
		}
		warnings = append(warnings, w...)
		result[rel] = patterns
		return nil
	})
	return result, warnings, err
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

// dirIgnoredBy reports whether the directory rel is ignored by the given
// patterns. Used while discovering nested .gitignore files: git never reads
// a .gitignore inside a folder its own rules ignore, so velo skips those
// folders too. Includes and dest exclusions are not considered here.
func dirIgnoredBy(patterns []*Pattern, rel string) bool {
	segs := splitRel(rel)
	ignored := false
	for _, p := range patterns {
		if p.matchesSegs(segs, true) {
			ignored = !p.Neg
		}
	}
	return ignored
}

// MayDescend reports whether an ignored directory must still be walked
// because an include or an anchored negation may match beneath it. A loose
// negation (no slash, e.g. "!*.log") cannot re-include files under an
// excluded folder, matching git's rule; only anchored negations descend.
// A nested loose negation is anchored internally (see Pattern.Loose), so it is
// excluded here too.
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
		if p.Neg && p.Anchored && !p.Loose && p.MayMatchUnder(rel) {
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
