package veto

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config holds the effective settings for one watched root directory.
type Config struct {
	Root           string // absolute
	Dest           string // raw value from config/flags (may be relative)
	DestAbs        string // absolute, resolved against Root when relative
	Interval       time.Duration
	Retention      time.Duration
	Workers        int
	MaxSize        int64 // bytes; 0 = unlimited
	IgnoreBinary   bool
	VerifyModified bool   // re-hash files whose size+mtime match
	WatchMode      string // "poll" or "fsnotify"
	Encrypt        bool   // encrypt objects at rest
	KeyFile        string // encryption key path (outside the store)
	Ignores        []string
	Includes       []string
	ConfigPath     string // file actually loaded ("" if none)
}

// Overrides carries CLI flag values. Empty/nil fields leave config untouched.
type Overrides struct {
	Interval       string
	Dest           string
	Retention      string
	Workers        *int
	MaxSize        string
	IgnoreBinary   *bool
	VerifyModified *bool
	WatchMode      string
	Encrypt        *bool
	KeyFile        string
	ConfigPath     string
}

const ConfigFileName = ".vetoconf.conf"

// DefaultConfig returns built-in defaults for root (absolute).
func DefaultConfig(root string) Config {
	return Config{
		Root:         root,
		Dest:         ".veto",
		Interval:     12 * time.Second,
		Retention:    7 * 24 * time.Hour,
		Workers:      20,
		MaxSize:      20 << 20,
		IgnoreBinary: true,
		WatchMode:    "poll",
	}
}

// LoadConfig applies precedence: defaults < config file < overrides.
// Config file: overrides.ConfigPath if set, else <root>/.vetoconf.conf.
func LoadConfig(rootAbs string, ov Overrides) (Config, error) {
	cfg := DefaultConfig(rootAbs)
	cfgFile := ov.ConfigPath
	if cfgFile != "" {
		if !filepath.IsAbs(cfgFile) {
			abs, err := filepath.Abs(cfgFile)
			if err != nil {
				return cfg, fmt.Errorf("config path %q: %w", cfgFile, err)
			}
			cfgFile = abs
		}
		if _, err := os.Stat(cfgFile); err != nil {
			return cfg, fmt.Errorf("config file %s: %w", cfgFile, err)
		}
	} else {
		candidate := filepath.Join(rootAbs, ConfigFileName)
		if _, err := os.Stat(candidate); err == nil {
			cfgFile = candidate
		}
	}
	if cfgFile != "" {
		cfg.ConfigPath = cfgFile
		if err := cfg.loadFile(cfgFile); err != nil {
			return cfg, err
		}
	}
	if ov.Interval != "" {
		d, err := ParseDuration(ov.Interval)
		if err != nil {
			return cfg, fmt.Errorf("invalid --interval %q: %w", ov.Interval, err)
		}
		cfg.Interval = d
	}
	if ov.Dest != "" {
		cfg.Dest = ov.Dest
	}
	if ov.Retention != "" {
		d, err := ParseDuration(ov.Retention)
		if err != nil {
			return cfg, fmt.Errorf("invalid --retention %q: %w", ov.Retention, err)
		}
		cfg.Retention = d
	}
	if ov.Workers != nil {
		cfg.Workers = *ov.Workers
	}
	if ov.MaxSize != "" {
		n, err := ParseSize(ov.MaxSize)
		if err != nil {
			return cfg, fmt.Errorf("invalid --max-size %q: %w", ov.MaxSize, err)
		}
		cfg.MaxSize = n
	}
	if ov.IgnoreBinary != nil {
		cfg.IgnoreBinary = *ov.IgnoreBinary
	}
	if ov.VerifyModified != nil {
		cfg.VerifyModified = *ov.VerifyModified
	}
	if ov.WatchMode != "" {
		cfg.WatchMode = strings.ToLower(ov.WatchMode)
	}
	if ov.Encrypt != nil {
		cfg.Encrypt = *ov.Encrypt
	}
	if ov.KeyFile != "" {
		cfg.KeyFile = ov.KeyFile
	}
	if cfg.Interval <= 0 {
		return cfg, fmt.Errorf("config: interval must be > 0, got %s", cfg.Interval)
	}
	if cfg.Retention < 0 {
		return cfg, fmt.Errorf("config: retention must be >= 0 (0 = keep forever), got %s", cfg.Retention)
	}
	if cfg.Workers < 1 {
		return cfg, fmt.Errorf("config: workers must be >= 1, got %d", cfg.Workers)
	}
	if cfg.MaxSize < 0 {
		return cfg, fmt.Errorf("config: maxSize must be >= 0 (0 = unlimited), got %d", cfg.MaxSize)
	}
	cfg.Dest = strings.TrimSpace(cfg.Dest)
	if cfg.Dest == "" {
		return cfg, fmt.Errorf("config: dest must not be empty")
	}
	cfg.DestAbs = resolveDest(rootAbs, cfg.Dest)
	if cfg.DestAbs == rootAbs {
		return cfg, fmt.Errorf("config: dest %q resolves to the watched root itself; dest must be a subdirectory or a different directory", cfg.Dest)
	}
	if rel, err := filepath.Rel(cfg.DestAbs, rootAbs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return cfg, fmt.Errorf("config: dest %q is a parent of the watched root; dest must be a subdirectory or a non-parent directory", cfg.Dest)
	}
	switch cfg.WatchMode {
	case "poll", "fsnotify":
	default:
		return cfg, fmt.Errorf("config: watchMode must be \"poll\" or \"fsnotify\", got %q", cfg.WatchMode)
	}
	if cfg.KeyFile != "" && !filepath.IsAbs(cfg.KeyFile) {
		cfg.KeyFile = filepath.Join(rootAbs, cfg.KeyFile)
	}
	if cfg.Encrypt && cfg.KeyFile != "" && pathWithin(cfg.DestAbs, cfg.KeyFile) {
		return cfg, fmt.Errorf("config: key file %s must live outside the store %s", cfg.KeyFile, cfg.DestAbs)
	}
	return cfg, nil
}

func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveDest(rootAbs, destRaw string) string {
	dest := strings.TrimSpace(destRaw)
	if filepath.IsAbs(dest) {
		return filepath.Clean(dest)
	}
	return filepath.Join(rootAbs, dest)
}

func (c *Config) loadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	for i, raw := range strings.Split(string(data), "\n") {
		lineNo := i + 1
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, ok := splitKeyValue(line)
		if !ok {
			return fmt.Errorf("%s:%d: expected 'key = value', got %q", path, lineNo, line)
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if err := c.applyKeyValue(key, value); err != nil {
			return fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
	}
	return nil
}

func splitKeyValue(line string) (string, string, bool) {
	if idx := strings.Index(line, "="); idx >= 0 {
		return line[:idx], line[idx+1:], true
	}
	if idx := strings.Index(line, ":"); idx >= 0 {
		return line[:idx], line[idx+1:], true
	}
	return "", "", false
}

func (c *Config) applyKeyValue(key, value string) error {
	switch key {
	case "interval":
		d, err := ParseDuration(value)
		if err != nil {
			return fmt.Errorf("invalid interval %q: %w", value, err)
		}
		c.Interval = d
	case "dest", "backup":
		c.Dest = value
	case "retention":
		d, err := ParseDuration(value)
		if err != nil {
			return fmt.Errorf("invalid retention %q: %w", value, err)
		}
		c.Retention = d
	case "workers":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid workers %q: %w", value, err)
		}
		c.Workers = n
	case "maxsize":
		n, err := ParseSize(value)
		if err != nil {
			return fmt.Errorf("invalid maxSize %q: %w", value, err)
		}
		c.MaxSize = n
	case "ignorebinary":
		b, err := ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid ignoreBinary %q: %w", value, err)
		}
		c.IgnoreBinary = b
	case "verifymodified":
		b, err := ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid verifyModified %q: %w", value, err)
		}
		c.VerifyModified = b
	case "watchmode":
		c.WatchMode = strings.ToLower(strings.TrimSpace(value))
	case "encrypt":
		b, err := ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid encrypt %q: %w", value, err)
		}
		c.Encrypt = b
	case "key":
		c.KeyFile = value
	case "ignore":
		c.Ignores = append(c.Ignores, SplitList(value)...)
	case "include":
		c.Includes = append(c.Includes, SplitList(value)...)
	default:
		return fmt.Errorf("unknown config key %q", key)
	}
	return nil
}

// ParseBool accepts true/false/1/0/yes/no/on/off (case-insensitive).
func ParseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("not a boolean: %q", s)
	}
}

var durationTokenRe = regexp.MustCompile(`(\d+(?:\.\d+)?)(ms|us|µs|μs|ns|s|m|h|d|w)`)

// ParseDuration accepts Go durations plus d (day) and w (week): "7d", "2w", "30m".
func ParseDuration(s string) (time.Duration, error) {
	orig := s
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if s == "0" {
		return 0, nil // retention = 0 means keep forever
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	matches := durationTokenRe.FindAllStringSubmatch(s, -1)
	joined := ""
	for _, m := range matches {
		joined += m[0]
	}
	if joined != s || len(matches) == 0 {
		return 0, fmt.Errorf("invalid duration %q", orig)
	}
	var total time.Duration
	for _, m := range matches {
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", orig, err)
		}
		var unit time.Duration
		switch m[2] {
		case "ns":
			unit = time.Nanosecond
		case "us", "µs", "μs":
			unit = time.Microsecond
		case "ms":
			unit = time.Millisecond
		case "s":
			unit = time.Second
		case "m":
			unit = time.Minute
		case "h":
			unit = time.Hour
		case "d":
			unit = 24 * time.Hour
		case "w":
			unit = 7 * 24 * time.Hour
		}
		total += time.Duration(v * float64(unit))
	}
	if neg {
		total = -total
	}
	return total, nil
}

var sizeRe = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(b|kb|mb|gb|tb|kib|mib|gib|tib)?$`)

// ParseSize accepts B/KB/MB/GB/TB and KiB/MiB/GiB/TiB (binary multiples)
// or a bare byte count. "" is an error; callers map "0" to unlimited.
func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	var mult float64 = 1
	switch strings.ToLower(m[2]) {
	case "", "b":
		mult = 1
	case "kb", "kib":
		mult = 1 << 10
	case "mb", "mib":
		mult = 1 << 20
	case "gb", "gib":
		mult = 1 << 30
	case "tb", "tib":
		mult = 1 << 40
	}
	return int64(v * mult), nil
}

// SplitList splits a config list value on commas outside double quotes.
// Inside quotes, \" and \\ and \, are escape sequences. This keeps paths
// containing spaces or commas intact when quoted: "my, dir/file.txt",*.log
func SplitList(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\\' && i+1 < len(runes) {
			next := runes[i+1]
			if next == '"' || next == '\\' || next == ',' {
				cur.WriteRune(next)
				i++
				continue
			}
			cur.WriteRune(r)
			continue
		}
		if r == '"' {
			inQuote = !inQuote
			continue
		}
		if r == ',' && !inQuote {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	out = append(out, strings.TrimSpace(cur.String()))
	// Drop empty entries (e.g. trailing comma).
	res := out[:0]
	for _, v := range out {
		if v != "" {
			res = append(res, v)
		}
	}
	return res
}
