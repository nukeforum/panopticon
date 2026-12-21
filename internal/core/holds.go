package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// holds.go implements the "hold" feature: a per-PR flag that excludes a SELF PR
// from ALL automated remediation (rebase / ci / feedback) in EligibleJobs, and from
// the merge queue (EligibleEnqueue), regardless of how the PR changes. Beg (manual
// review-request) and notifications are unaffected.
//
// The persisted store (holds.json) carries only EXPLICIT user holds. A draft PR
// is ALSO treated as held ("auto-held") at the eligibility check, derived from the
// render model's Table1 rather than stored here, so the effective predicate is
// explicitlyHeld(pr) || pr.Draft.
//
// Unlike the other stores, holds.json has more than one writer: a running watch (the h
// key) and `panopticon hold` / `unhold` (any agent, while that watch holds the
// directory lock). So nobody saves a whole in-memory copy: every change goes through
// SetHolds, which re-reads the file and changes only the PRs it was given, under
// holds.lock (an flock(2), held for the read-modify-write only). Readers need no lock,
// since the file is replaced atomically. watch re-reads it every second and before each
// dispatch and enqueue, so a hold set from the CLI is honored on watch's next collect.

// HoldStore is the persisted set of explicitly-held SELF PR numbers (holds.json),
// keyed by PR-number string (only true entries are kept — a cleared hold is
// deleted, so the store stays compact).
type HoldStore struct {
	Held map[string]bool `json:"held"`
}

// LoadHolds reads holds.json (empty store if absent/invalid). Entry points check the
// file with CheckStores first; a reader that must tell a corrupt file from an empty one
// mid-run uses ReadHolds.
func (a *App) LoadHolds() *HoldStore {
	s, err := a.ReadHolds()
	if err != nil {
		return &HoldStore{Held: map[string]bool{}}
	}
	return s
}

// ReadHolds reads holds.json: an absent file is an empty store, an unreadable or
// corrupt one a *CorruptStoreError.
func (a *App) ReadHolds() (*HoldStore, error) {
	s := &HoldStore{Held: map[string]bool{}}
	b, err := os.ReadFile(a.HoldsPath)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(b, s)
	}
	if err != nil {
		return nil, &CorruptStoreError{Path: a.HoldsPath, Err: err}
	}
	if s.Held == nil {
		s.Held = map[string]bool{}
	}
	return s, nil
}

func (a *App) holdsLockPath() string { return filepath.Join(a.Dir, "holds.lock") }

// SetHolds sets the explicit hold of each PR in nums to held, and leaves every other
// entry as it is on disk. It returns the PRs whose hold changed (ascending; a PR already
// in that state is left alone) and the store as it now is on disk. It refuses to write
// over a corrupt holds.json.
func (a *App) SetHolds(nums []int, held bool) (changed []int, now *HoldStore, err error) {
	if err := os.MkdirAll(a.Dir, 0o755); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(a.holdsLockPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close() // closing drops the flock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return nil, nil, err
	}
	s, err := a.ReadHolds()
	if err != nil {
		return nil, nil, err
	}
	for _, n := range nums {
		k := itoa(n)
		if s.Held[k] == held { // includes a repeat of a PR this call already changed
			continue
		}
		if held {
			s.Held[k] = true
		} else {
			delete(s.Held, k)
		}
		changed = append(changed, n)
	}
	sort.Ints(changed)
	if len(changed) == 0 {
		return nil, s, nil
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	if err := atomicWrite(a.HoldsPath, append(b, '\n')); err != nil {
		return nil, nil, err
	}
	return changed, s, nil
}

// IsHeld reports whether a PR is EXPLICITLY held (does not consider draft).
func (s *HoldStore) IsHeld(number int) bool {
	return s.Held[itoa(number)]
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

// Numbers lists the explicitly-held PR numbers, ascending.
func (s *HoldStore) Numbers() []int {
	set := s.HeldSet()
	out := make([]int, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// ---- CLI: hold / unhold / holds ---------------------------------------------

// parsePRNumbers reads one or more PR numbers (123 or #123). Any bad argument rejects
// the whole command, so nothing is half-applied.
func parsePRNumbers(a *App, args []string, verb string) ([]int, bool) {
	if len(args) == 0 {
		fmt.Fprintf(a.Err, "panopticon %s: missing PR number (usage: panopticon %s <pr>...)\n", verb, verb)
		return nil, false
	}
	out := make([]int, 0, len(args))
	for _, arg := range args {
		digits := strings.TrimPrefix(arg, "#")
		n, err := strconv.Atoi(digits)
		if err != nil || n <= 0 || strings.Trim(digits, "0123456789") != "" {
			fmt.Fprintf(a.Err, "panopticon %s: invalid PR number %q\n", verb, arg)
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// RunHold implements `panopticon hold <pr>...`: hold each PR (no remediation job, no
// auto-queue). It needs no running watch and no directory lock; a running watch picks
// the hold up before its next dispatch.
func (a *App) RunHold(args []string) int { return a.runSetHolds(args, true) }

// RunUnhold implements `panopticon unhold <pr>...`.
func (a *App) RunUnhold(args []string) int { return a.runSetHolds(args, false) }

func (a *App) runSetHolds(args []string, held bool) int {
	verb, done, already := "unhold", "unheld", "is not held"
	if held {
		verb, done, already = "hold", "held", "is already held"
	}
	nums, ok := parsePRNumbers(a, args, verb)
	if !ok {
		return 1
	}
	changed, _, err := a.SetHolds(nums, held)
	if err != nil {
		return a.die(verb + ": " + err.Error())
	}
	isChanged := map[int]bool{}
	for _, n := range changed {
		isChanged[n] = true
	}
	reported := map[int]bool{}
	for _, n := range nums {
		if reported[n] {
			continue
		}
		reported[n] = true
		if isChanged[n] {
			fmt.Fprintf(a.Out, "panopticon: %s #%d\n", done, n)
		} else {
			fmt.Fprintf(a.Out, "panopticon: #%d %s — nothing to do\n", n, already)
		}
	}
	if len(changed) > 0 {
		if held {
			fmt.Fprintln(a.Out, "No remediation job is started and no merge-queue add is made for a held PR; a running watch applies this before its next dispatch.")
		} else {
			fmt.Fprintln(a.Out, "A running watch resumes remediation and auto-queue for it on its next collect (a draft stays auto-held).")
		}
	}
	return 0
}

// RunHolds implements `panopticon holds`: the explicitly-held PRs. Drafts, auto-held
// without an entry, are not listed.
func (a *App) RunHolds(args []string) int {
	if len(args) > 0 {
		return a.die("holds: unexpected argument '" + args[0] + "'")
	}
	s, err := a.ReadHolds()
	if err != nil {
		return a.die("holds: " + err.Error())
	}
	nums := s.Numbers()
	if len(nums) == 0 {
		fmt.Fprintln(a.Out, "No held PRs (drafts are auto-held and not listed).")
		return 0
	}
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = "#" + itoa(n)
	}
	fmt.Fprintf(a.Out, "Held PRs (%d): %s\n", len(nums), strings.Join(parts, " "))
	fmt.Fprintln(a.Out, "Drafts are auto-held and not listed. Unhold: panopticon unhold <pr>...")
	return 0
}
