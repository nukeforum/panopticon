package core

import (
	"os"
	"testing"
	"time"
)

// TestHoldStoreRoundTrip exercises the holds.json store: toggle on/off, IsHeld,
// HeldSet, and an atomic persist/reload round-trip against a scratch dir.
func TestHoldStoreRoundTrip(t *testing.T) {
	a := newTestApp(t.TempDir())

	h := a.LoadHolds()
	if h.IsHeld(7) {
		t.Fatalf("fresh store should hold nothing")
	}
	if now := h.Toggle(7); !now {
		t.Fatalf("Toggle(7) should report now-held")
	}
	if !h.IsHeld(7) {
		t.Fatalf("7 should be held after toggle-on")
	}
	if set := h.HeldSet(); !set[7] || len(set) != 1 {
		t.Fatalf("HeldSet wrong after toggle-on: %+v", set)
	}
	if err := a.SaveHolds(h); err != nil {
		t.Fatalf("SaveHolds: %v", err)
	}

	// Reload from disk: the hold survives.
	h2 := a.LoadHolds()
	if !h2.IsHeld(7) {
		t.Fatalf("hold #7 did not survive a reload")
	}

	// Toggle-off deletes the key (compact store) and persists.
	if now := h2.Toggle(7); now {
		t.Fatalf("Toggle(7) again should report now-UNheld")
	}
	if _, present := h2.Held["7"]; present {
		t.Fatalf("cleared hold should be deleted, not left false: %+v", h2.Held)
	}
	if err := a.SaveHolds(h2); err != nil {
		t.Fatalf("SaveHolds: %v", err)
	}
	if a.LoadHolds().IsHeld(7) {
		t.Fatalf("hold #7 should be gone after toggle-off + reload")
	}
}

// TestEligibleJobsHeldAndDraftExcluded asserts that a held PR (via the passed set)
// and a draft PR (derived from rm.Table1) are BOTH excluded from remediation, while
// an otherwise-identical non-held non-draft DIRTY PR still gets its rebase intent.
func TestEligibleJobsHeldAndDraftExcluded(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix = "confirm"
	a.MaxJobs = 5
	empty := func() *JobStore { return &JobStore{Jobs: map[string]Job{}} }

	// Baseline: a DIRTY, non-held, non-draft PR gets a rebase intent.
	base := RenderModel{DirtySelf: []int{7}, Table1: []Row{{Number: 7, Draft: false}}}
	if got := a.EligibleJobs(base, empty(), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "rebase" || got[0].Number != 7 {
		t.Fatalf("baseline DIRTY PR should get a rebase intent: %+v", got)
	}

	// Held via the passed set: same DIRTY PR yields NO intent.
	if got := a.EligibleJobs(base, empty(), map[int]bool{7: true}, nil, nil, now); len(got) != 0 {
		t.Errorf("held PR #7 must not be dispatched, got %+v", got)
	}

	// Draft via rm.Table1: a DIRTY draft PR yields NO intent even with no explicit hold.
	draft := RenderModel{DirtySelf: []int{8}, Table1: []Row{{Number: 8, Draft: true}}}
	if got := a.EligibleJobs(draft, empty(), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("draft PR #8 must be auto-held (no dispatch), got %+v", got)
	}

	// Held/draft exclusion spans CI and feedback kinds too.
	multi := RenderModel{
		Table1:       []Row{{Number: 9, Draft: true}, {Number: 10, Draft: false}},
		CIFailures:   []CIFailure{{Number: 9, Checks: []string{"a"}}},
		FeedbackSelf: []int{10},
	}
	got := a.EligibleJobs(multi, empty(), map[int]bool{10: true}, nil, nil, now)
	if len(got) != 0 {
		t.Errorf("draft #9 (ci) + held #10 (feedback) must both be excluded, got %+v", got)
	}

	// Mixed: one held draft (#9) skipped, one live feedback (#10) dispatched.
	if got := a.EligibleJobs(multi, empty(), nil, nil, nil, now); len(got) != 1 || got[0].Number != 10 || got[0].Kind != "feedback" {
		t.Errorf("only the live non-draft #10 should dispatch, got %+v", got)
	}
}

// TestHoldsPathScoped confirms holds.json lands under the App's dir (so a test's
// scratch PANOPTICON_DIR contains it and the live dir never does).
func TestHoldsPathScoped(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	h := a.LoadHolds()
	h.Toggle(3)
	if err := a.SaveHolds(h); err != nil {
		t.Fatalf("SaveHolds: %v", err)
	}
	if _, err := os.Stat(dir + "/holds.json"); err != nil {
		t.Fatalf("holds.json should be written under the scratch dir: %v", err)
	}
}

// TestEligibleJobsSkipsLeased: a PR whose worktree is leased gets no intent of any kind,
// takes no MaxJobs slot (the next PR gets it), and is eligible again once not leased.
func TestEligibleJobsSkipsLeased(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs, a.AutoReview = "confirm", 1, true
	empty := func() *JobStore { return &JobStore{Jobs: map[string]Job{}} }

	for _, c := range []struct {
		name string
		rm   RenderModel
	}{
		{"rebase", RenderModel{DirtySelf: []int{7}}},
		{"ci", RenderModel{CIFailures: []CIFailure{{Number: 7, Checks: []string{"lint"}}}}},
		{"feedback", RenderModel{FeedbackSelf: []int{7}}},
		{"review", RenderModel{ReviewOthers: []ReviewCandidate{{Number: 7}}}},
	} {
		if got := a.EligibleJobs(c.rm, empty(), nil, map[int]bool{7: true}, nil, now); len(got) != 0 {
			t.Errorf("%s: a leased PR must get no intent, got %+v", c.name, got)
		}
		if got := a.EligibleJobs(c.rm, empty(), nil, nil, nil, now); len(got) != 1 || got[0].Number != 7 || got[0].Kind != c.name {
			t.Errorf("%s: once free the PR is eligible again, got %+v", c.name, got)
		}
	}

	two := RenderModel{DirtySelf: []int{7, 8}}
	if got := a.EligibleJobs(two, empty(), nil, map[int]bool{7: true}, nil, now); len(got) != 1 || got[0].Number != 8 {
		t.Errorf("a leased PR must not use the only slot: want #8, got %+v", got)
	}
}
