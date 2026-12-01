package core

import (
	"encoding/json"
	"os"
	"sort"
)

// dropped.go pins merged/closed ("dropped") SELF/OTHERS PR rows in the `watch` TUI. A
// dropped PR is detected exactly once — on the tick it disappears from the live set —
// so without a store its row would vanish one cycle later. DroppedStore accumulates
// those rows (dropped.json, atomic like holds.json) until the user clears them.

// DroppedStore is the persisted set of pinned merged/closed rows keyed by PR-number string.
type DroppedStore struct {
	PRs map[string]MCRow `json:"prs"`
}

// LoadDropped reads dropped.json (empty store if absent/invalid).
func (a *App) LoadDropped() *DroppedStore {
	s := &DroppedStore{PRs: map[string]MCRow{}}
	b, err := os.ReadFile(a.DroppedPath)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.PRs == nil {
		s.PRs = map[string]MCRow{}
	}
	return s
}

// SaveDropped atomically persists the store.
func (a *App) SaveDropped(s *DroppedStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWrite(a.DroppedPath, b)
}

// Add pins rows (a re-drop of the same PR replaces its row) and reports whether any were given.
func (s *DroppedStore) Add(rows []MCRow) bool {
	for _, r := range rows {
		s.PRs[itoa(r.Number)] = r
	}
	return len(rows) > 0
}

// Clear unpins every row and returns how many were removed.
func (s *DroppedStore) Clear() int {
	n := len(s.PRs)
	s.PRs = map[string]MCRow{}
	return n
}

// List returns the pinned rows sorted by PR number (descending, like the other sections).
func (s *DroppedStore) List() []MCRow {
	out := make([]MCRow, 0, len(s.PRs))
	for _, r := range s.PRs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out
}
