package core

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSetHoldsRoundTrip exercises the holds.json store: set on/off, IsHeld, HeldSet,
// and a persist/reload round-trip against a scratch dir.
func TestSetHoldsRoundTrip(t *testing.T) {
	a := newTestApp(t.TempDir())

	if a.LoadHolds().IsHeld(7) {
		t.Fatalf("fresh store should hold nothing")
	}
	changed, now, err := a.SetHolds([]int{7}, true)
	if err != nil || len(changed) != 1 || changed[0] != 7 {
		t.Fatalf("SetHolds(7, true) = %v, %v; want [7]", changed, err)
	}
	if !now.IsHeld(7) {
		t.Fatalf("the returned store should hold #7")
	}
	if set := a.LoadHolds().HeldSet(); !set[7] || len(set) != 1 {
		t.Fatalf("HeldSet after reload: %+v", set)
	}

	// Clearing deletes the key (compact store) and persists.
	if changed, _, err := a.SetHolds([]int{7}, false); err != nil || len(changed) != 1 {
		t.Fatalf("SetHolds(7, false) = %v, %v; want [7]", changed, err)
	}
	h := a.LoadHolds()
	if _, present := h.Held["7"]; present {
		t.Fatalf("cleared hold should be deleted, not left false: %+v", h.Held)
	}
}

// TestSetHoldsIdempotentAndPreservesOthers: setting a PR to the state it is already in
// changes nothing (and reports nothing), a repeated number is reported once, and
// changing one PR keeps every other entry that is on disk, including one another writer
// added after this App last read the file.
func TestSetHoldsIdempotentAndPreservesOthers(t *testing.T) {
	a := newTestApp(t.TempDir())
	if _, _, err := a.SetHolds([]int{5}, true); err != nil {
		t.Fatal(err)
	}
	if changed, _, err := a.SetHolds([]int{5}, true); err != nil || len(changed) != 0 {
		t.Errorf("holding a held PR must be a no-op, got changed=%v err=%v", changed, err)
	}
	if changed, _, err := a.SetHolds([]int{6}, false); err != nil || len(changed) != 0 {
		t.Errorf("unholding an unheld PR must be a no-op, got changed=%v err=%v", changed, err)
	}
	if changed, _, _ := a.SetHolds([]int{8, 8}, true); len(changed) != 1 || changed[0] != 8 {
		t.Errorf("a repeated PR must be changed once, got %v", changed)
	}

	// A second writer (another process) holds #9; this App then unholds #5.
	other := newTestApp(a.Dir)
	if _, _, err := other.SetHolds([]int{9}, true); err != nil {
		t.Fatal(err)
	}
	_, now, err := a.SetHolds([]int{5}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := now.Numbers(); len(got) != 2 || got[0] != 8 || got[1] != 9 {
		t.Errorf("unholding #5 must keep #8 and the other writer's #9, got %v", got)
	}
}

// TestSetHoldsConcurrentWritersLoseNothing: many writers at once, each holding its own
// PR, all land (holds.lock serializes the read-modify-writes).
func TestSetHoldsConcurrentWritersLoseNothing(t *testing.T) {
	a := newTestApp(t.TempDir())
	const n = 40
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(pr int) {
			defer wg.Done()
			if _, _, err := newTestApp(a.Dir).SetHolds([]int{pr}, true); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := len(a.LoadHolds().Numbers()); got != n {
		t.Errorf("want %d holds after %d concurrent writers, got %d", n, n, got)
	}
}

// TestSetHoldsRefusesCorruptFile: a corrupt holds.json is reported, not overwritten.
func TestSetHoldsRefusesCorruptFile(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.HoldsPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var ce *CorruptStoreError
	if _, _, err := a.SetHolds([]int{1}, true); !errors.As(err, &ce) {
		t.Fatalf("want a CorruptStoreError, got %v", err)
	}
	if _, err := a.ReadHolds(); !errors.As(err, &ce) {
		t.Fatalf("ReadHolds: want a CorruptStoreError, got %v", err)
	}
	if b, _ := os.ReadFile(a.HoldsPath); string(b) != "{not json" {
		t.Errorf("a corrupt holds.json must be left as it was, got %q", b)
	}
}

func holdsCLI(t *testing.T, a *App, run func([]string) int, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a.Out, a.Err = &out, &errb
	code := run(args)
	return code, out.String(), errb.String()
}

// TestHoldCLI covers `hold`, `unhold` and `holds`: success, the already-in-that-state
// no-op, several PRs at once (#-prefixed too), and the listing.
func TestHoldCLI(t *testing.T) {
	a := newTestApp(t.TempDir())

	code, out, _ := holdsCLI(t, a, a.RunHolds)
	if code != 0 || !strings.Contains(out, "No held PRs") {
		t.Errorf("empty holds: code %d, out %q", code, out)
	}

	code, out, errOut := holdsCLI(t, a, a.RunHold, "12", "#34")
	if code != 0 || !strings.Contains(out, "held #12") || !strings.Contains(out, "held #34") || errOut != "" {
		t.Errorf("hold 12 #34: code %d, out %q, err %q", code, out, errOut)
	}
	if got := a.LoadHolds().Numbers(); len(got) != 2 || got[0] != 12 || got[1] != 34 {
		t.Errorf("holds.json should hold 12 and 34, got %v", got)
	}

	code, out, _ = holdsCLI(t, a, a.RunHold, "12")
	if code != 0 || !strings.Contains(out, "#12 is already held") {
		t.Errorf("re-hold 12: code %d, out %q", code, out)
	}

	code, out, _ = holdsCLI(t, a, a.RunHolds)
	if code != 0 || !strings.Contains(out, "Held PRs (2): #12 #34") {
		t.Errorf("holds: code %d, out %q", code, out)
	}

	code, out, _ = holdsCLI(t, a, a.RunUnhold, "12", "56")
	if code != 0 || !strings.Contains(out, "unheld #12") || !strings.Contains(out, "#56 is not held") {
		t.Errorf("unhold 12 56: code %d, out %q", code, out)
	}
	if got := a.LoadHolds().Numbers(); len(got) != 1 || got[0] != 34 {
		t.Errorf("after unhold only 34 should be held, got %v", got)
	}
}

// TestHoldCLIRejectsBadInput: a missing or bad PR number fails with exit 1 and changes
// nothing, even when the other arguments are good; holds takes no arguments.
func TestHoldCLIRejectsBadInput(t *testing.T) {
	a := newTestApp(t.TempDir())
	for _, args := range [][]string{{}, {"abc"}, {"0"}, {"-3"}, {"+4"}, {"#"}, {"12", "x"}, {"1.5"}} {
		for _, c := range []struct {
			name string
			run  func([]string) int
		}{{"hold", a.RunHold}, {"unhold", a.RunUnhold}} {
			code, out, errOut := holdsCLI(t, a, c.run, args...)
			if code != 1 || out != "" || !strings.Contains(errOut, "panopticon "+c.name+": ") {
				t.Errorf("%s %q: want exit 1 with an error, got %d, out %q, err %q", c.name, args, code, out, errOut)
			}
		}
	}
	if _, err := os.Stat(a.HoldsPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bad input must write nothing, holds.json: %v", err)
	}
	if code, _, errOut := holdsCLI(t, a, a.RunHolds, "--json"); code != 1 || errOut == "" {
		t.Errorf("holds with an argument: want exit 1, got %d (%q)", code, errOut)
	}
}

// TestHoldCLICorruptFile: every hold command reports a corrupt holds.json and exits 1.
func TestHoldCLICorruptFile(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.HoldsPath, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func([]string) int{"hold": a.RunHold, "unhold": a.RunUnhold, "holds": a.RunHolds} {
		args := []string{"7"}
		if name == "holds" {
			args = nil
		}
		if code, _, errOut := holdsCLI(t, a, run, args...); code != 1 || !strings.Contains(errOut, "corrupt") {
			t.Errorf("%s on a corrupt file: want exit 1 naming it, got %d (%q)", name, code, errOut)
		}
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
	if _, _, err := a.SetHolds([]int{3}, true); err != nil {
		t.Fatalf("SetHolds: %v", err)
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
