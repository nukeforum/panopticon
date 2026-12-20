package core

import (
	"os"
	"strings"
	"testing"
	"time"
)

// ---- derive: ReviewOthers (the re-review signal) ----------------------------

func TestDeriveReviewOthers(t *testing.T) {
	my, before, after := "2026-10-01T10:00:00Z", "2026-10-01T09:00:00Z", "2026-10-01T11:00:00Z"
	rm := Derive(Facts{PRs: []PRFact{
		{Number: 10, Title: "new commit", URL: "u", Branch: "their-feat", Base: "develop", MyLastActivityAt: &my, LastCommitAt: &after},
		{Number: 12, Title: "newer one", URL: "u", MyLastActivityAt: &my, LastCommitAt: &after},
		{Number: 11, Title: "draft", URL: "u", IsDraft: true, MyLastActivityAt: &my, LastCommitAt: &after},
		{Number: 9, Title: "already reviewed", URL: "u", MyLastActivityAt: &my, LastCommitAt: &before},
		{Number: 8, Title: "no activity of mine", URL: "u", LastCommitAt: &after},
		{Number: 7, Title: "no commit date", URL: "u", MyLastActivityAt: &my},
		{Number: 6, AuthoredByMe: true, Title: "mine", URL: "u", MyLastActivityAt: &my, LastCommitAt: &after},
	}}, PriorState{}, nil)

	want := []ReviewCandidate{
		{Number: 12, LastCommitAt: after},
		{Number: 10, Branch: "their-feat", Base: "develop", LastCommitAt: after},
	}
	if len(rm.ReviewOthers) != len(want) {
		t.Fatalf("ReviewOthers = %+v, want %+v", rm.ReviewOthers, want)
	}
	for i := range want {
		if rm.ReviewOthers[i] != want[i] {
			t.Errorf("ReviewOthers[%d] = %+v, want %+v", i, rm.ReviewOthers[i], want[i])
		}
	}
	// The draft still lists under 🔁 (it did get a commit); it just gets no review job.
	listed := map[int]bool{}
	for _, r := range rm.Commits {
		listed[r.Number] = true
	}
	if !listed[11] || !listed[10] || listed[9] {
		t.Errorf("🔁 list should keep #11 and #10, not #9: %+v", rm.Commits)
	}
}

func TestPRBranches(t *testing.T) {
	rm := RenderModel{
		Table1:       []Row{{Number: 1, Branch: "mine", Base: "develop"}},
		ReviewOthers: []ReviewCandidate{{Number: 2, Branch: "theirs", Base: "main"}},
	}
	for _, c := range []struct {
		n          int
		head, base string
	}{{1, "mine", "develop"}, {2, "theirs", "main"}, {3, "", ""}} {
		if h, b := rm.PRBranches(c.n); h != c.head || b != c.base {
			t.Errorf("PRBranches(%d) = %q, %q; want %q, %q", c.n, h, b, c.head, c.base)
		}
	}
}

// ---- EligibleJobs: review dispatch --------------------------------------------

func TestEligibleJobsReviewDispatch(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs = "confirm", 2
	empty := func() *JobStore { return &JobStore{Jobs: map[string]Job{}} }
	rm := RenderModel{ReviewOthers: []ReviewCandidate{{Number: 88, LastCommitAt: "2026-10-01T11:00:00Z"}}}

	got := a.EligibleJobs(rm, empty(), nil, nil, nil, now)
	if len(got) != 1 || got[0].Number != 88 || got[0].Kind != "review" {
		t.Fatalf("review dispatch wrong: %+v", got)
	}

	a.AutoFix = "off"
	if got := a.EligibleJobs(rm, empty(), nil, nil, nil, now); got != nil {
		t.Errorf("AUTOFIX=off must not dispatch a review, got %+v", got)
	}
	a.AutoFix = "confirm"

	// auto-review off stops reviews only: a SELF job in the same cycle still dispatches.
	a.AutoReview = false
	mixed := RenderModel{FeedbackSelf: []int{3}, ReviewOthers: rm.ReviewOthers}
	if got := a.EligibleJobs(mixed, empty(), nil, nil, nil, now); len(got) != 1 || got[0].Number != 3 || got[0].Kind != "feedback" {
		t.Errorf("auto-review off must skip the review but keep the SELF job, got %+v", got)
	}
	a.AutoReview = true

	if got := a.EligibleJobs(rm, empty(), map[int]bool{88: true}, nil, nil, now); len(got) != 0 {
		t.Errorf("a held PR must not get a review, got %+v", got)
	}

	for _, st := range []JobState{JobRunning, JobReadyReview, JobNeedsInput} {
		active := &JobStore{Jobs: map[string]Job{"88": {Number: 88, Kind: "review", State: st}}}
		if got := a.EligibleJobs(rm, active, nil, nil, nil, now); len(got) != 0 {
			t.Errorf("an active (%s) review job must block another, got %+v", st, got)
		}
	}

	// A recently failed review is debounced; an old one re-dispatches.
	failed := func(at time.Time) *JobStore {
		return &JobStore{Jobs: map[string]Job{"88": {Number: 88, Kind: "review", State: JobFailed,
			UpdatedAt: at.UTC().Format(time.RFC3339)}}}
	}
	if got := a.EligibleJobs(rm, failed(now), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("a just-failed review must be debounced, got %+v", got)
	}
	if got := a.EligibleJobs(rm, failed(now.Add(-2*time.Hour)), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "review" {
		t.Errorf("an old failed review should re-dispatch, got %+v", got)
	}

	// SELF kinds take the free slots first, whatever the PR numbers.
	a.MaxJobs = 1
	both := RenderModel{FeedbackSelf: []int{3}, ReviewOthers: []ReviewCandidate{{Number: 88, LastCommitAt: "x"}}}
	if got := a.EligibleJobs(both, empty(), nil, nil, nil, now); len(got) != 1 || got[0].Number != 3 || got[0].Kind != "feedback" {
		t.Errorf("MaxJobs=1 must go to the SELF feedback job, got %+v", got)
	}
	// A slot already taken leaves none for a review.
	busy := &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "rebase", State: JobRunning}}}
	if got := a.EligibleJobs(rm, busy, nil, nil, nil, now); len(got) != 0 {
		t.Errorf("a review must respect the MaxJobs cap, got %+v", got)
	}
}

func TestEligibleJobsReviewAfterAutoClear(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs = "confirm", 5
	store := func(c ClearedJob) *JobStore {
		return &JobStore{Jobs: map[string]Job{}, Cleared: map[string]ClearedJob{"88": c}}
	}
	review := func(commitAt string) RenderModel {
		return RenderModel{ReviewOthers: []ReviewCandidate{{Number: 88, LastCommitAt: commitAt}}}
	}
	memo := ClearedJob{Kind: "review", State: JobNoop, StartedAt: "2026-10-01T10:00:00Z", ClearedAt: "2026-10-01T11:00:00Z"}

	// The commit the cleared job already looked at -> no new session.
	if got := a.EligibleJobs(review("2026-10-01T09:00:00Z"), store(memo), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("no commit since the cleared review must not re-dispatch, got %+v", got)
	}
	if got := a.EligibleJobs(review("2026-10-01T10:00:00Z"), store(memo), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("a commit at the job's own start must not re-dispatch, got %+v", got)
	}
	// A commit after that job started -> a fresh review.
	if got := a.EligibleJobs(review("2026-10-01T11:30:00Z"), store(memo), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "review" {
		t.Errorf("a newer commit should re-dispatch the review, got %+v", got)
	}
	// Another kind's memo does not hold off a review.
	fb := ClearedJob{Kind: "feedback", State: JobPushed, StartedAt: "2026-10-01T10:00:00Z"}
	if got := a.EligibleJobs(review("2026-10-01T09:00:00Z"), store(fb), nil, nil, nil, now); len(got) != 1 {
		t.Errorf("a feedback memo must not block a review, got %+v", got)
	}
}

// ---- seed, contract, push instruction --------------------------------------

func TestReviewSeedAndContract(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	j := Job{Number: 314, Kind: "review", Branch: "their-feat", Base: "develop"}

	if got := a.SeedFor(j); got != "review https://github.com/acme/widgets/pull/314" {
		t.Errorf("review seed = %q", got)
	}
	for _, mode := range []string{"confirm", "auto"} {
		a.AutoFix = mode
		sys := a.SystemPromptFor(j)
		for _, want := range []string{"review job on PR #314", `"their-feat"`, "Never commit to or push its branch", `"posted"`, `"nothing_to_do"`, "$PANOPTICON_STATUS_FILE"} {
			if !strings.Contains(sys, want) {
				t.Errorf("%s review contract missing %q:\n%s", mode, want, sys)
			}
		}
		if strings.Contains(sys, "force-with-lease") || strings.Contains(sys, "push the head branch") {
			t.Errorf("%s review contract must never authorize a push:\n%s", mode, sys)
		}
	}
	a.AutoFix = "confirm"
	if sys := a.SystemPromptFor(j); !strings.Contains(sys, "Do not post your review") {
		t.Errorf("confirm mode must hold the review until the user says so:\n%s", sys)
	}
	a.AutoFix = "auto"
	if sys := a.SystemPromptFor(j); !strings.Contains(sys, "You may post your review") {
		t.Errorf("auto mode should let the session post:\n%s", sys)
	}
}

func TestPushInstruction(t *testing.T) {
	a := newTestApp(t.TempDir())
	for _, mode := range []string{"confirm", "auto"} {
		a.AutoFix = mode
		rv := a.PushInstruction(Job{Kind: "review"})
		// ("pushed":true in the status object is the posted flag, not a push.)
		if !strings.Contains(rv, "post") || strings.Contains(rv, "git push") || strings.Contains(rv, "push it") || strings.Contains(rv, "push the") {
			t.Errorf("%s: a review job's instruction must post, never push: %q", mode, rv)
		}
		if fix := a.PushInstruction(Job{Kind: "rebase"}); !strings.Contains(fix, "push") {
			t.Errorf("%s: a fix job's instruction must push: %q", mode, fix)
		}
	}
	a.AutoFix = "confirm"
	if got := a.PushInstruction(Job{Kind: "ci"}); !strings.Contains(got, "--force-with-lease") {
		t.Errorf("confirm fix instruction should name the push: %q", got)
	}
	if got := a.PushInstruction(Job{Kind: "review"}); !strings.Contains(got, `"status":"posted"`) {
		t.Errorf("confirm review instruction should name the status to report: %q", got)
	}
}

func TestReviewPostedStatusChecksOff(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.StatusFilePath(88), []byte(`{"status":"posted","summary":"2 comments","pushed":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	j, ok := a.ApplyReportedStatus(Job{Number: 88, Kind: "review", State: JobReadyReview})
	if !ok || j.State != JobPushed || !j.IsCheckedOff() {
		t.Fatalf("a posted review should be pushed and checked off: ok=%v %+v", ok, j)
	}
	if g := JobGlyph(j); g != "✅ review posted" {
		t.Errorf("posted review glyph = %q", g)
	}
}

func TestJobGlyphReview(t *testing.T) {
	for st, want := range map[JobState]string{
		JobRunning:     "🔎 re-reviewing",
		JobQueued:      "🔎 re-reviewing",
		JobReadyReview: "📄 review ready to post",
		JobNoop:        "✅ nothing to do",
		JobFailed:      "⚠ failed",
	} {
		if g := JobGlyph(Job{Kind: "review", State: st}); g != want {
			t.Errorf("review %s glyph = %q, want %q", st, g, want)
		}
	}
}

// TestNewAppAutoReviewPrecedence: auto-review is on by default; config.json turns it
// off; PANOPTICON_AUTOREVIEW wins over config ("0" off, anything else on).
func TestNewAppAutoReviewPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_AUTOREVIEW", "")
	if a := NewApp(false, false); !a.AutoReview {
		t.Errorf("auto-review should default to on")
	}
	off := false
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoReview: &off})
	if a := NewApp(false, false); a.AutoReview {
		t.Errorf("config autoReview=false should turn it off")
	}
	t.Setenv("PANOPTICON_AUTOREVIEW", "1")
	if a := NewApp(false, false); !a.AutoReview {
		t.Errorf("env should win over config (on)")
	}
	on := true
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoReview: &on})
	t.Setenv("PANOPTICON_AUTOREVIEW", "0")
	if a := NewApp(false, false); a.AutoReview {
		t.Errorf("PANOPTICON_AUTOREVIEW=0 should turn it off over config")
	}
}

// TestNewAppReviewModelPrecedence: the re-review model is its own setting — env >
// config.json > opus — and the fix model never leaks into it (nor it into the fix model).
func TestNewAppReviewModelPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REVIEW_MODEL", "")
	t.Setenv("PANOPTICON_FIX_MODEL", "haiku")
	if a := NewApp(false, false); a.ReviewModel != "opus" || a.FixModel != "haiku" {
		t.Errorf("review model should default to opus, not inherit the fix model: review %q, fix %q", a.ReviewModel, a.FixModel)
	}
	t.Setenv("PANOPTICON_FIX_MODEL", "opus")
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, ReviewModel: "sonnet"})
	if got := newTestApp(dir).ReadFullConfig().ReviewModel; got != "sonnet" {
		t.Errorf("reviewModel did not round-trip config.json: %q", got)
	}
	if a := NewApp(false, false); a.ReviewModel != "sonnet" || a.FixModel != "opus" {
		t.Errorf("config should set only the review model: review %q, fix %q", a.ReviewModel, a.FixModel)
	}
	t.Setenv("PANOPTICON_REVIEW_MODEL", "haiku")
	if a := NewApp(false, false); a.ReviewModel != "haiku" {
		t.Errorf("env should win over config, got %q", a.ReviewModel)
	}
}

func TestModelForKind(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.FixModel, a.ReviewModel = "opus", "sonnet"
	if got := a.ModelFor("review"); got != "sonnet" {
		t.Errorf("review job model = %q, want the review model", got)
	}
	for _, k := range []string{"rebase", "ci", "feedback"} {
		if got := a.ModelFor(k); got != "opus" {
			t.Errorf("%s job model = %q, want the fix model", k, got)
		}
	}
	a.ReviewModel = ""
	if got := a.ModelFor("review"); got != "" {
		t.Errorf("an unset review model means claude's default, not the fix model: %q", got)
	}
}
