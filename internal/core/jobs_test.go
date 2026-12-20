package core

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ---- shared test seams (delegated model: no real git / claude) --------------

// fakeGhRefs installs a PANOPTICON_GH stub returning feature/main for `pr view`
// (the head/base hints panopticon puts in the prompt).
func fakeGhRefs(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/bash\n" +
		"if [ \"$1 $2\" = \"pr view\" ]; then echo '{\"headRefName\":\"feature\",\"baseRefName\":\"main\"}'; else echo ''; fi\n"
	p := filepath.Join(dir, "fakegh")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", p)
}

// installGitShim drops a `git` on PATH that records a marker + exits 97, so tests
// can assert panopticon (and the JSON-only session stubs) run NO git themselves.
func installGitShim(t *testing.T) (marker string) {
	t.Helper()
	bin := t.TempDir()
	marker = filepath.Join(bin, "git-fired")
	sh := "#!/bin/bash\necho fired >> " + marker + "\nexit 97\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return marker
}

func assertNoGit(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		b, _ := os.ReadFile(marker)
		t.Errorf("panopticon issued git command(s) — shim fired:\n%s", string(b))
	}
}

// installClaudeShim drops a `claude` backstop (exit 97 + marker) on PATH so tests
// can assert no real session ran while a stub seam is in use.
func installClaudeShim(t *testing.T) (marker string) {
	t.Helper()
	bin := t.TempDir()
	marker = filepath.Join(bin, "claude-fired")
	sh := "#!/bin/bash\necho fired > " + marker + "\nexit 97\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return marker
}

// stubApp builds an App with no local clone (delegated workspace) and a scratch DIR.
func stubApp(t *testing.T, autofix string) *App {
	t.Helper()
	a := newTestApp(t.TempDir())
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "me"
	a.AutoFix = autofix
	a.MaxJobs = 2
	return a
}

// ---- job store persistence -------------------------------------------------

func TestJobStorePersistRestart(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadJobs()
	s.Put(Job{Number: 7, Kind: "rebase", State: JobReadyReview, Branch: "feature", Summary: "did it", Workspace: "/tmp/w", Diff: "d"})
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	a2 := newTestApp(dir)
	j, ok := a2.LoadJobs().Get(7)
	if !ok || j.State != JobReadyReview || j.Branch != "feature" || j.Workspace != "/tmp/w" {
		t.Fatalf("job did not survive restart: %+v", j)
	}
	if j.UpdatedAt == "" {
		t.Errorf("Put should stamp UpdatedAt")
	}
}

// ---- dispatch eligibility (rebase) -----------------------------------------

func TestEligibleDispatch(t *testing.T) {
	now := time.Now()
	base := func() *App {
		a := newTestApp(t.TempDir())
		a.AutoFix = "confirm"
		a.MaxJobs = 2
		return a
	}
	aOff := base()
	aOff.AutoFix = "off"
	if got := aOff.EligibleDispatch([]int{1, 2}, &JobStore{Jobs: map[string]Job{}}, now); got != nil {
		t.Errorf("off should dispatch nothing, got %v", got)
	}
	a := base()
	if got := a.EligibleDispatch([]int{1, 2, 3}, &JobStore{Jobs: map[string]Job{}}, now); len(got) != 2 {
		t.Errorf("cap: want 2, got %v", got)
	}
	s := &JobStore{Jobs: map[string]Job{"1": {Number: 1, State: JobRunning}}}
	if got := a.EligibleDispatch([]int{1, 2}, s, now); len(got) != 1 || got[0] != 2 {
		t.Errorf("active-block: want [2], got %v", got)
	}
	recent := &JobStore{Jobs: map[string]Job{"1": {Number: 1, State: JobFailed, UpdatedAt: now.UTC().Format(time.RFC3339)}}}
	if got := a.EligibleDispatch([]int{1}, recent, now); len(got) != 0 {
		t.Errorf("recent terminal should be debounced, got %v", got)
	}
	old := &JobStore{Jobs: map[string]Job{"1": {Number: 1, State: JobFailed, UpdatedAt: now.Add(-2 * time.Hour).UTC().Format(time.RFC3339)}}}
	if got := a.EligibleDispatch([]int{1}, old, now); len(got) != 1 {
		t.Errorf("old terminal should re-dispatch, got %v", got)
	}
}

// ---- MaxJobs slots: a waiting job takes one only while its session is live ----------

// liveSet is a live predicate reporting the given PR numbers' sessions live.
func liveSet(nums ...int) func(Job) bool {
	set := map[int]bool{}
	for _, n := range nums {
		set[n] = true
	}
	return func(j Job) bool { return set[j.Number] }
}

func TestTakesSlot(t *testing.T) {
	cases := []struct {
		state            JobState
		dead, live, none bool // with live reporting it not live, live, and with live == nil
	}{
		{JobQueued, true, true, true},
		{JobRunning, true, true, true},
		{JobPushing, true, true, true},
		{JobNeedsInput, false, true, false},
		{JobReadyReview, false, true, false},
		{JobPushed, false, false, false},
		{JobRetried, false, false, false},
		{JobNoop, false, false, false},
		{JobFailed, false, false, false},
		{JobCancelled, false, false, false},
	}
	for _, c := range cases {
		j := Job{Number: 7, State: c.state}
		if got := j.TakesSlot(liveSet()); got != c.dead {
			t.Errorf("%s, session not live: TakesSlot = %v, want %v", c.state, got, c.dead)
		}
		if got := j.TakesSlot(liveSet(7)); got != c.live {
			t.Errorf("%s, session live: TakesSlot = %v, want %v", c.state, got, c.live)
		}
		if got := j.TakesSlot(nil); got != c.none {
			t.Errorf("%s, live == nil: TakesSlot = %v, want %v", c.state, got, c.none)
		}
	}
}

// TestEligibleJobsWaitingJobWithoutSessionTakesNoSlot: needs_input / ready_review jobs
// whose sessions have ended leave the cap free for new jobs, but still keep their own
// PRs from getting a second job; live ones, and running ones, still fill it.
func TestEligibleJobsWaitingJobWithoutSessionTakesNoSlot(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs = "confirm", 2
	waiting := func(extra ...Job) *JobStore {
		s := &JobStore{Jobs: map[string]Job{
			"1": {Number: 1, Kind: "rebase", State: JobNeedsInput},
			"2": {Number: 2, Kind: "feedback", State: JobReadyReview},
		}}
		for _, j := range extra {
			s.Jobs[itoa(j.Number)] = j
		}
		return s
	}
	// PRs 1 and 2 still call for jobs of every kind; 3, 4 and 5 are new work.
	rm := RenderModel{
		DirtySelf:    []int{1, 3, 4, 5},
		CIFailures:   []CIFailure{{Number: 2, Checks: []string{"lint"}}},
		FeedbackSelf: []int{1, 2},
	}
	nums := func(in []JobIntent) []int {
		var out []int
		for _, i := range in {
			out = append(out, i.Number)
		}
		return out
	}
	cases := []struct {
		name  string
		store *JobStore
		live  func(Job) bool
		want  []int
	}{
		{"live nil: no session is live", waiting(), nil, []int{3, 4}},
		{"live set empty", waiting(), liveSet(), []int{3, 4}},
		{"some live: the needs_input job's session", waiting(), liveSet(1), []int{3}},
		{"some live: the ready_review job's session", waiting(), liveSet(2), []int{3}},
		{"all live", waiting(), liveSet(1, 2), nil},
		{"a running job takes a slot with no session", waiting(Job{Number: 9, Kind: "rebase", State: JobRunning}), nil, []int{3}},
		{"queued and pushing jobs take slots with no session", waiting(
			Job{Number: 8, Kind: "rebase", State: JobQueued},
			Job{Number: 9, Kind: "rebase", State: JobPushing}), liveSet(), nil},
	}
	for _, c := range cases {
		got := nums(a.EligibleJobs(rm, c.store, nil, nil, c.live, now))
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: dispatched %v, want %v", c.name, got, c.want)
		}
		if n := c.store.ActiveCount(); n < 2 {
			t.Errorf("%s: the waiting jobs must stay active, ActiveCount = %d", c.name, n)
		}
	}
}

// TestEligibleDispatchCountsEveryWaitingJob: EligibleDispatch has no session knowledge,
// so it keeps counting a waiting job against the cap (ActiveCount).
func TestEligibleDispatchCountsEveryWaitingJob(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs = "confirm", 1
	s := &JobStore{Jobs: map[string]Job{"1": {Number: 1, State: JobNeedsInput}}}
	if got := a.EligibleDispatch([]int{2}, s, time.Now()); len(got) != 0 {
		t.Errorf("a waiting job fills the only slot, got %v", got)
	}
}

func TestCancelDropsJobNoGit(t *testing.T) {
	gitMarker := installGitShim(t)
	a := stubApp(t, "confirm")
	j := Job{Number: 37, Kind: "rebase", State: JobReadyReview, Workspace: "/tmp/wt"}
	j = a.CancelJob(j)
	if j.State != JobCancelled {
		t.Errorf("want cancelled, got %s", j.State)
	}
	assertNoGit(t, gitMarker) // cleanup is delegated; panopticon runs no git
}

func TestSessionIDCapturedFromEnvelope(t *testing.T) {
	env := `{"session_id":"abc-123","result":"{\"status\":\"resolved\",\"summary\":\"ok\"}"}`
	st, sid, err := parseFixOutput(env)
	if err != nil || st.Status != "resolved" || sid != "abc-123" {
		t.Fatalf("envelope parse: st=%+v sid=%q err=%v", st, sid, err)
	}
	st, sid, err = parseFixOutput(`{"status":"resolved","summary":"ok"}`)
	if err != nil || st.Status != "resolved" || sid != "" {
		t.Fatalf("raw parse: st=%+v sid=%q err=%v", st, sid, err)
	}
}
