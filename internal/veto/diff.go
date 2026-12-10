package veto

import (
	"fmt"
	"strings"
)

const (
	diffMaxLines = 4000
	diffMaxBytes = 1 << 20
)

// UnifiedDiff renders a bounded unified diff between two byte slices. Files
// over the caps or containing NUL bytes are reported, not dumped.
func UnifiedDiff(nameA, nameB string, a, b []byte) string {
	if IsBinaryBytes(a) || IsBinaryBytes(b) {
		return fmt.Sprintf("Binary files %s and %s differ\n", nameA, nameB)
	}
	if len(a) > diffMaxBytes || len(b) > diffMaxBytes {
		return fmt.Sprintf("Files %s and %s differ (too large to diff: %d vs %d bytes)\n", nameA, nameB, len(a), len(b))
	}
	aLines := splitLines(a)
	bLines := splitLines(b)
	if len(aLines) > diffMaxLines || len(bLines) > diffMaxLines {
		return fmt.Sprintf("Files %s and %s differ (%d vs %d lines; over the %d-line diff cap)\n", nameA, nameB, len(aLines), len(bLines), diffMaxLines)
	}
	ops := lcsOps(aLines, bLines)
	if len(ops) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", nameA, nameB)
	for _, op := range ops {
		switch op.kind {
		case opEqual:
			fmt.Fprintf(&sb, " %s\n", op.line)
		case opDelete:
			fmt.Fprintf(&sb, "-%s\n", op.line)
		case opInsert:
			fmt.Fprintf(&sb, "+%s\n", op.line)
		}
	}
	return sb.String()
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

type diffOpKind int

const (
	opEqual diffOpKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind diffOpKind
	line string
}

// lcsOps computes a longest-common-subsequence edit script. Memory is bounded
// by the line caps above (4000x4000 ints at most).
func lcsOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	// dp[i][j] = LCS length of a[i:], b[j:]
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, diffOp{kind: opEqual, line: a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, diffOp{kind: opDelete, line: a[i]})
			i++
		} else {
			ops = append(ops, diffOp{kind: opInsert, line: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: opDelete, line: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: opInsert, line: b[j]})
	}
	return ops
}

// ReadSnapshotPath reads one stored file of a snapshot into memory for a
// bounded diff. Files over the diff cap are refused rather than buffered.
func (s *Store) ReadSnapshotPath(id, rel string) ([]byte, error) {
	if err := ValidateRelPath(rel); err != nil {
		return nil, err
	}
	meta, err := s.ReadMeta(id)
	if err != nil {
		return nil, err
	}
	rel = strings.Trim(rel, "/")
	for _, ent := range meta.Entries {
		if ent.Path != rel {
			continue
		}
		if ent.Size > diffMaxBytes {
			return nil, fmt.Errorf("%s is too large to diff (%d bytes)", rel, ent.Size)
		}
		return s.ReadEntryBytes(id, ent)
	}
	return nil, fmt.Errorf("%s has no entry %q", id, rel)
}
