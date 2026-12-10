package veto

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// legacyMeta mirrors a format-1 manifest (no format field).
type legacyMeta struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Root      string    `json:"root"`
	Added     []string  `json:"added"`
	Modified  []string  `json:"modified"`
	Deleted   []string  `json:"deleted"`
	Entries   []Entry   `json:"entries"`
}

func TestEnsureRejectsLegacyStore(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, ".veto")
	if err := os.MkdirAll(filepath.Join(dest, "snapshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, dest)
	store.SetCodec(PlainCodec())
	if err := store.Ensure(); err == nil {
		t.Fatal("Ensure must refuse a legacy store and point at veto migrate")
	}
}

func TestEncryptedStoreRoundTrip(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".veto")
	cfg.Encrypt = true
	cfg.Workers = 2
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	codec, err := NewCodec(key, true)
	if err != nil {
		t.Fatal(err)
	}
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, cfg.DestAbs)
	store.SetCodec(codec)
	eng := NewEngine(store)
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("top secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Snapshot(SnapshotOptions{Config: cfg, Filter: filter})
	if err != nil {
		t.Fatal(err)
	}
	ent := Entry{}
	m, err := store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if e.Path == "secret.txt" {
			ent = e
		}
	}
	if ent.Hash == "" {
		t.Fatal("missing entry")
	}
	body, err := os.ReadFile(store.ObjectPath(ent.Hash))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "" && containsSub(body, []byte("top secret")) {
		t.Error("encrypted object leaks plaintext")
	}
	got, err := store.ReadEntryBytes(res.ID, ent)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "top secret\n" {
		t.Errorf("decoded content = %q", got)
	}
	bad, err := eng.Verify(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Errorf("verify reported %v", bad)
	}
}

func containsSub(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
