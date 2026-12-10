//go:build !windows

package veto

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestMigrateLegacyStoreWithLinkLimit forces the hardlink-count limit through
// the injectable Store.link function and checks the fresh-copy path.
func TestMigrateLegacyStoreWithLinkLimit(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, ".veto")
	id := "20260101T000000.000Z"
	snap := filepath.Join(dest, "snapshots", id)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "legacy content\n"
	srcPath := filepath.Join(snap, "a.txt")
	if err := os.WriteFile(srcPath, []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := checksumBytes([]byte(content))
	lm := legacyMeta{
		ID:        id,
		CreatedAt: time.Now().UTC(),
		Root:      root,
		Added:     []string{"a.txt"},
		Entries: []Entry{{
			Path:          "a.txt",
			Hash:          sum,
			Size:          info.Size(),
			Mode:          0o644,
			MtimeUnixNano: info.ModTime().UnixNano(),
		}},
	}
	if err := os.MkdirAll(filepath.Join(dest, "meta"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := jsonMarshal(lm)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "meta", id+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	store := NewStore(root, dest)
	store.SetCodec(PlainCodec())
	store.link = func(src, dst string) error { return syscall.EMLINK }
	eng := NewEngine(store)

	warnings, err := eng.Migrate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) == 0 {
		t.Error("expected a link-limit warning")
	}
	if _, err := os.Stat(store.ObjectPath(sum)); err != nil {
		t.Fatalf("migrated object missing: %v", err)
	}
	got, err := os.ReadFile(store.ObjectPath(sum))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Errorf("migrated object content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dest, "snapshots")); !os.IsNotExist(err) {
		t.Error("legacy snapshots dir should be removed after migration")
	}
	fi, exists, err := ReadFormat(dest)
	if err != nil || !exists {
		t.Fatalf("FORMAT missing after migrate: %v", err)
	}
	if fi.Format != FormatCAS {
		t.Errorf("format = %d, want %d", fi.Format, FormatCAS)
	}
	meta, err := store.ReadMeta(id)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Format != FormatCAS {
		t.Errorf("meta format = %d, want %d", meta.Format, FormatCAS)
	}
}
