package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// CorruptStoreError reports a persisted file that exists but cannot be read or parsed.
type CorruptStoreError struct {
	Path string
	Err  error
}

func (e *CorruptStoreError) Error() string {
	return fmt.Sprintf("%s is unreadable or corrupt (%v) — panopticon will not overwrite it; "+
		"repair it, or move it aside (mv %s %s.bad) to start that file fresh", e.Path, e.Err, e.Path, e.Path)
}

// CheckStores validates every persisted file in PANOPTICON_DIR. The Load*/Read*
// accessors treat an absent file as empty, which is right for a first run, but a file
// that is present and corrupt is something else. Read as empty, a corrupt
// state.json makes every PR look new (a notification flood, merged/closed lost) and
// jobs.json forgets live jobs (re-dispatch); the next save then destroys the evidence.
// Every entry point checks this up front. Within a run the files are written only
// atomically, by the lock holder, so they cannot turn corrupt mid-run.
func (a *App) CheckStores() error {
	for _, s := range []struct {
		path string
		into any
	}{
		{a.StatePath, &map[string]json.RawMessage{}}, // ReadStored's top-level shape
		{a.ConfigPath, &Config{}},
		{a.JobsPath, &JobStore{}},
		{a.BegPath, &BegStore{}},
		{a.HoldsPath, &HoldStore{}},
		{a.DroppedPath, &DroppedStore{}},
		{a.QueuePath, &QueueStore{}},
		{a.TicketQueuePath, &TicketQueue{}},
	} {
		b, err := os.ReadFile(s.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = json.Unmarshal(b, s.into)
		}
		if err != nil {
			return &CorruptStoreError{Path: s.path, Err: err}
		}
	}
	return nil
}
