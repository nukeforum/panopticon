package core

import (
	"encoding/json"
	"os"
	"strconv"
)

// holds.go implements the "hold" feature: a per-PR flag that excludes a SELF PR
// from ALL automated remediation (rebase / ci / feedback) in EligibleJobs,
// regardless of how the PR changes. Holding is scoped to remediation DISPATCH
// only — beg (manual review-request) and notifications are unaffected.
//
// The persisted store (holds.json) carries only EXPLICIT user holds. A draft PR
// is ALSO treated as held ("auto-held") at the eligibility check, derived from the
// render model's Table1 rather than stored here, so the effective predicate is
// explicitlyHeld(pr) || pr.Draft. The store mirrors BegStore's atomic Load/Save.

// HoldStore is the persisted set of explicitly-held SELF PR numbers (holds.json),
// keyed by PR-number string (only true entries are kept — a cleared hold is
// deleted, so the store stays compact).
type HoldStore struct {
	Held map[string]bool `json:"held"`
}

// LoadHolds reads holds.json (empty store if absent/invalid).
func (a *App) LoadHolds() *HoldStore {
	s := &HoldStore{Held: map[string]bool{}}
	b, err := os.ReadFile(a.HoldsPath)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.Held == nil {
		s.Held = map[string]bool{}
	}
	return s
}

// SaveHolds atomically persists the store (temp file + rename, mirroring SaveBegs).
func (a *App) SaveHolds(s *HoldStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWrite(a.HoldsPath, b)
}

// IsHeld reports whether a PR is EXPLICITLY held (does not consider draft).
func (s *HoldStore) IsHeld(number int) bool {
	return s.Held[itoa(number)]
}

// Toggle flips a PR's explicit hold and returns whether it is now held. Clearing a
// hold deletes the key (rather than leaving a false entry) so the store stays compact.
func (s *HoldStore) Toggle(number int) bool {
	k := itoa(number)
	if s.Held[k] {
		delete(s.Held, k)
		return false
	}
	if s.Held == nil {
		s.Held = map[string]bool{}
	}
	s.Held[k] = true
	return true
}

// HeldSet returns the explicitly-held PR numbers as an int-keyed set (only true
// entries), the shape EligibleJobs consumes.
func (s *HoldStore) HeldSet() map[int]bool {
	out := make(map[int]bool, len(s.Held))
	for k, v := range s.Held {
		if !v {
			continue
		}
		if n, err := strconv.Atoi(k); err == nil {
			out[n] = true
		}
	}
	return out
}
