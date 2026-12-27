package velo

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// Fingerprint is the cheap size+mtime+mode identity used for change detection.
type Fingerprint struct {
	Size          int64
	MtimeUnixNano int64
	Mode          uint32
}

// Scan walks root and returns fingerprints for every file the filter admits,
// keyed by slash-separated root-relative path. Symlinks to files are recorded
// as their target's metadata; symlinks to directories, FIFOs, sockets and
// devices are skipped with a warning. Directories are not entries.
func Scan(root string, f *Filter) (map[string]Fingerprint, []string, error) {
	return ScanStoppable(root, f, nil)
}

// ScanStoppable is Scan with cancellation: a closed stop aborts the walk and
// returns ErrInterrupted.
func ScanStoppable(root string, f *Filter, stop <-chan struct{}) (map[string]Fingerprint, []string, error) {
	out := make(map[string]Fingerprint)
	var warnings []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if stopped(stop) {
			return ErrInterrupted
		}
		if walkErr != nil {
			if isHandleLimit(walkErr) {
				// Out of handles: the listing is incomplete, not unreadable.
				// A partial scan would look like deletions, so abort.
				return fmt.Errorf("scan %s: %w", path, walkErr)
			}
			// An unreadable entry must not abort a whole snapshot; record it.
			warnings = append(warnings, fmt.Sprintf("scan %s: %v", path, walkErr))
			return nil
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("relative path for %s: %w", path, err)
		}
		rel = filepath.ToSlash(rel)
		isDir := d.IsDir()
		if isDir {
			if f.Ignored(rel, true) {
				if f.MayDescend(rel) {
					return nil
				}
				return filepath.SkipDir
			}
			return nil
		}
		if f.Ignored(rel, false) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if isHandleLimit(err) {
				return fmt.Errorf("stat %s: %w", path, err)
			}
			warnings = append(warnings, fmt.Sprintf("stat %s: %v", path, err))
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Stat(path) // follows the link
			if err != nil {
				if isHandleLimit(err) {
					return fmt.Errorf("stat %s: %w", path, err)
				}
				warnings = append(warnings, fmt.Sprintf("dangling symlink %s: %v", path, err))
				return nil
			}
			if target.IsDir() {
				warnings = append(warnings, fmt.Sprintf("symlinked directory skipped: %s", path))
				return nil
			}
			info = target
		}
		if !info.Mode().IsRegular() {
			warnings = append(warnings, fmt.Sprintf("non-regular file skipped: %s", path))
			return nil
		}
		out[rel] = Fingerprint{
			Size:          info.Size(),
			MtimeUnixNano: info.ModTime().UnixNano(),
			Mode:          uint32(info.Mode().Perm()),
		}
		return nil
	})
	if err != nil {
		return nil, warnings, err
	}
	return out, warnings, nil
}

func sortedPaths(m map[string]Fingerprint) []string {
	paths := make([]string, 0, len(m))
	for p := range m {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}
