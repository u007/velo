package veto

import (
	"time"
)

// Watch runs the polling loop for one root until stop closes. Ticks that land
// while a snapshot is running coalesce into exactly one follow-up pass.
func Watch(eng *Engine, cfg Config, filter *Filter, stop <-chan struct{}, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	lock, err := AcquireLock(eng.Store.LockPath())
	if err != nil {
		return err
	}
	defer lock.Release()

	if err := eng.Store.Ensure(); err != nil {
		return err
	}

	runOnce := func() error {
		res, err := eng.Snapshot(SnapshotOptions{Config: cfg, Filter: filter, Logf: logf})
		if err != nil {
			return err
		}
		if res.Created {
			logf("snapshot %s: +%d ~%d -%d", res.ID, len(res.Added), len(res.Modified), len(res.Deleted))
		}
		return nil
	}

	// Take an initial snapshot immediately, then poll.
	if err := runOnce(); err != nil {
		logf("snapshot error: %v", err)
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			if err := runOnce(); err != nil {
				logf("snapshot error: %v", err)
			}
		}
	}
}

// StatusSummary compares the live tree against the latest snapshot and
// returns A/M/D lines (git status style).
func StatusSummary(cfg Config, filter *Filter, store *Store) ([]LogEntry, error) {
	lastID, err := store.LastID()
	if err != nil {
		return nil, err
	}
	scanned, _, err := Scan(cfg.Root, filter)
	if err != nil {
		return nil, err
	}
	prev := map[string]Entry{}
	if lastID != "" {
		m, err := store.ReadMeta(lastID)
		if err != nil {
			return nil, err
		}
		for _, ent := range m.Entries {
			prev[ent.Path] = ent
		}
	}
	var out []LogEntry
	for rel, fp := range scanned {
		ent, had := prev[rel]
		if !had {
			out = append(out, LogEntry{Status: "A", Path: rel})
			continue
		}
		if ent.Size != fp.Size || ent.MtimeUnixNano != fp.MtimeUnixNano || ent.Mode != fp.Mode {
			out = append(out, LogEntry{Status: "M", Path: rel})
		}
	}
	for rel := range prev {
		if _, ok := scanned[rel]; !ok {
			out = append(out, LogEntry{Status: "D", Path: rel})
		}
	}
	sortEntries(out)
	return out, nil
}

func sortEntries(e []LogEntry) {
	for i := 1; i < len(e); i++ {
		for j := i; j > 0 && (e[j].Path < e[j-1].Path || (e[j].Path == e[j-1].Path && e[j].Status < e[j-1].Status)); j-- {
			e[j], e[j-1] = e[j-1], e[j]
		}
	}
}

// DiffStatus compares two snapshot manifests (or one snapshot against the live
// tree when b is empty) and returns name-status entries.
func DiffStatus(store *Store, cfg Config, filter *Filter, aID, bID string) ([]LogEntry, error) {
	if aID == "" {
		aID = bID
		bID = ""
	}
	aMeta, err := store.ReadMeta(aID)
	if err != nil {
		return nil, err
	}
	aEntries := map[string]Entry{}
	for _, ent := range aMeta.Entries {
		aEntries[ent.Path] = ent
	}
	bEntries := map[string]Entry{}
	if bID == "" {
		// Live tree vs snapshot.
		scanned, _, err := Scan(cfg.Root, filter)
		if err != nil {
			return nil, err
		}
		for rel, fp := range scanned {
			bEntries[rel] = Entry{Path: rel, Size: fp.Size, MtimeUnixNano: fp.MtimeUnixNano, Mode: fp.Mode}
		}
	} else {
		bMeta, err := store.ReadMeta(bID)
		if err != nil {
			return nil, err
		}
		for _, ent := range bMeta.Entries {
			bEntries[ent.Path] = ent
		}
	}
	var out []LogEntry
	for rel, b := range bEntries {
		a, had := aEntries[rel]
		if !had {
			out = append(out, LogEntry{Status: "A", Path: rel})
			continue
		}
		changed := a.Hash != b.Hash
		if b.Hash == "" { // live tree has no hash; fall back to size+mtime
			changed = a.Size != b.Size || a.MtimeUnixNano != b.MtimeUnixNano
		}
		if changed {
			out = append(out, LogEntry{Status: "M", Path: rel})
		}
	}
	for rel := range aEntries {
		if _, ok := bEntries[rel]; !ok {
			out = append(out, LogEntry{Status: "D", Path: rel})
		}
	}
	sortEntries(out)
	return out, nil
}
