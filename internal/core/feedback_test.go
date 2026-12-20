package core

import (
	"strings"
	"testing"
	"time"
)

// ---- derive: FeedbackSelf membership ---------------------------------------

func TestDeriveFeedbackSelf(t *testing.T) {
	f := Facts{PRs: []PRFact{
		{Number: 50, AuthoredByMe: true, Title: "changes", URL: "u", RD: "CHANGES_REQUESTED", MS: "CLEAN"},
		{Number: 49, AuthoredByMe: true, Title: "waiting", URL: "u", RD: "REVIEW_REQUIRED", MS: "CLEAN", WaitingFeedback: true},
		{Number: 48, AuthoredByMe: true, Title: "approved", URL: "u", RD: "APPROVED", MS: "CLEAN"},
		{Number: 47, AuthoredByMe: false, Title: "other", URL: "u", RD: "CHANGES_REQUESTED"},
	}}
	rm := Derive(f, PriorState{}, nil)

	has := func(n int) bool {
		for _, x := range rm.FeedbackSelf {
			if x == n {
				return true
			}
		}
		return false
	}
	if !has(50) {
		t.Errorf("CHANGES_REQUESTED SELF PR #50 should be in FeedbackSelf: %v", rm.FeedbackSelf)
	}
	if !has(49) {
		t.Errorf("waiting-feedback SELF PR #49 should be in FeedbackSelf: %v", rm.FeedbackSelf)
	}
	if has(48) {
		t.Errorf("APPROVED clean SELF PR #48 must NOT be in FeedbackSelf: %v", rm.FeedbackSelf)
	}
	if has(47) {
		t.Errorf("non-SELF PR #47 must NOT be in FeedbackSelf: %v", rm.FeedbackSelf)
	}
	// desc order (50 before 49)
	if len(rm.FeedbackSelf) != 2 || rm.FeedbackSelf[0] != 50 || rm.FeedbackSelf[1] != 49 {
		t.Errorf("FeedbackSelf wrong/order: %v", rm.FeedbackSelf)
	}
}

// ---- EligibleJobs: feedback dispatch + priority + debounce ------------------

func TestEligibleJobsFeedbackDispatch(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix = "confirm"
	a.MaxJobs = 2

	// CHANGES_REQUESTED-only PR -> one feedback intent.
	rm := RenderModel{FeedbackSelf: []int{7}}
	got := a.EligibleJobs(rm, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now)
	if len(got) != 1 || got[0].Kind != "feedback" || got[0].Number != 7 {
		t.Fatalf("feedback dispatch wrong: %+v", got)
	}

	// off disables feedback.
	aOff := newTestApp(t.TempDir())
	aOff.AutoFix = "off"
	aOff.MaxJobs = 2
	if got := aOff.EligibleJobs(rm, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); got != nil {
		t.Errorf("AUTOFIX=off must not dispatch feedback, got %+v", got)
	}

	// A PR that is BOTH DIRTY and needs feedback -> exactly one intent, and rebase wins.
	both := RenderModel{DirtySelf: []int{7}, FeedbackSelf: []int{7}}
	if got := a.EligibleJobs(both, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); len(got) != 1 || got[0].Kind != "rebase" {
		t.Errorf("rebase must win over feedback for same PR (one intent): %+v", got)
	}

	// ci wins over feedback for the same PR.
	ciWins := RenderModel{CIFailures: []CIFailure{{Number: 7, Checks: []string{"a"}}}, FeedbackSelf: []int{7}}
	if got := a.EligibleJobs(ciWins, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); len(got) != 1 || got[0].Kind != "ci" {
		t.Errorf("ci must win over feedback for same PR: %+v", got)
	}

	// active job blocks feedback re-dispatch.
	active := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "feedback", State: JobRunning}}}
	if got := a.EligibleJobs(rm, active, nil, nil, nil, now); len(got) != 0 {
		t.Errorf("active feedback job should block re-dispatch, got %+v", got)
	}

	// MaxJobs cap respected across kinds.
	a1 := newTestApp(t.TempDir())
	a1.AutoFix = "confirm"
	a1.MaxJobs = 1
	cap1 := RenderModel{DirtySelf: []int{1}, FeedbackSelf: []int{2}}
	if got := a1.EligibleJobs(cap1, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); len(got) != 1 || got[0].Number != 1 {
		t.Errorf("MaxJobs=1 should yield 1 intent (rebase for #1), got %+v", got)
	}
}

func TestEligibleJobsFeedbackTerminalDebounce(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix = "confirm"
	a.MaxJobs = 2
	rm := RenderModel{FeedbackSelf: []int{7}}

	// A recently-terminal feedback job is NOT re-dispatched while the PR still shows feedback.
	recent := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "feedback", State: JobPushed,
		UpdatedAt: now.UTC().Format(time.RFC3339)}}}
	if got := a.EligibleJobs(rm, recent, nil, nil, nil, now); len(got) != 0 {
		t.Errorf("recent terminal feedback job should be debounced, got %+v", got)
	}
	// After the backoff window it re-dispatches.
	old := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "feedback", State: JobPushed,
		UpdatedAt: now.Add(-2 * time.Hour).UTC().Format(time.RFC3339)}}}
	if got := a.EligibleJobs(rm, old, nil, nil, nil, now); len(got) != 1 || got[0].Kind != "feedback" {
		t.Errorf("old terminal feedback job should re-dispatch, got %+v", got)
	}
}

// ---- feedback seed: the skill invocation, nothing else ------------------------

// TestFeedbackSeedIsTheSkill: a feedback job's first message is exactly the skill
// invocation, so the skill runs as designed and its arguments carry nothing but the PR
// number. The old automated-run overrides (skip plan approval, never reply to reviewers)
// are gone from both the seed and the system prompt: the user is in the session.
func TestFeedbackSeedIsTheSkill(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.AutoFix, a.Repo = "confirm", "acme/widgets"
	j := Job{Number: 314, Kind: "feedback", Branch: "feature", Base: "main"}

	if got := a.SeedFor(j); got != "/address-pr-feedback 314" {
		t.Errorf("feedback seed = %q, want exactly the skill invocation", got)
	}
	sys := a.SystemPromptFor(j)
	for _, gone := range []string{"STRICT OVERRIDES", "plan approval", "reply to reviewers", "post any GitHub comments", "autonomously"} {
		if strings.Contains(sys, gone) {
			t.Errorf("system prompt still carries the headless override %q:\n%s", gone, sys)
		}
	}
	if !strings.Contains(sys, "PR #314") || !strings.Contains(sys, "feedback job") {
		t.Errorf("system prompt must name the job and PR:\n%s", sys)
	}
}

// ---- JobGlyph: feedback row label ------------------------------------------

func TestJobGlyphFeedbackLabel(t *testing.T) {
	if g := JobGlyph(Job{Kind: "feedback", State: JobRunning}); !strings.Contains(g, "feedback") {
		t.Errorf("running feedback glyph should name the kind, got %q", g)
	}
	if g := JobGlyph(Job{Kind: "feedback", State: JobReadyReview}); !strings.Contains(g, "feedback") {
		t.Errorf("ready_review feedback glyph should name the kind, got %q", g)
	}
}
