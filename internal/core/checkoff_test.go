package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- nothing_to_do status ---------------------------------------------------

func TestNormalizeStatusNothingToDo(t *testing.T) {
	for _, w := range []string{"nothing_to_do", "noop", "no-op", "no_changes", "NOTHING_TO_DO"} {
		if got := NormalizeStatus(fixStatus{Status: w, Summary: "already clean"}); got != JobNoop {
			t.Errorf("%q should normalize to noop, got %q", w, got)
		}
	}
	// pushed:true still wins (the session did push after all).
	if got := NormalizeStatus(fixStatus{Status: "nothing_to_do", Pushed: true}); got != JobPushed {
		t.Errorf("nothing_to_do + pushed:true should be pushed, got %q", got)
	}
}

func TestApplyReportedStatusNoop(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.StatusFilePath(9), []byte(`{"status":"nothing_to_do","summary":"no conflict"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	j, ok := a.ApplyReportedStatus(Job{Number: 9, Kind: "rebase", State: JobRunning, Question: "stale"})
	if !ok || j.State != JobNoop || j.Summary != "no conflict" || j.Question != "" {
		t.Fatalf("noop status not folded: ok=%v %+v", ok, j)
	}
	if !j.IsTerminal() || j.IsActive() || !j.IsCheckedOff() {
		t.Errorf("noop must be terminal, inactive and checked off: %+v", j)
	}
	if g := JobGlyph(j); g != "✅ nothing to do" {
		t.Errorf("noop glyph = %q", g)
	}
	a.RemoveStatusFile(9)
	if _, ok := a.ApplyReportedStatus(Job{Number: 9, State: JobRunning}); ok {
		t.Errorf("RemoveStatusFile should leave nothing to fold")
	}
}

func TestPromptTeachesNothingToDo(t *testing.T) {
	a := newTestApp(t.TempDir())
	for _, k := range []string{"rebase", "ci", "feedback", "review"} {
		if p := a.SystemPromptFor(Job{Number: 1, Kind: k}); !strings.Contains(p, `"nothing_to_do"`) {
			t.Errorf("%s system prompt should teach the nothing_to_do status", k)
		}
	}
}

// ---- auto-clear of checked-off jobs ----------------------------------------

func TestClearCheckedOff(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(Job{Number: 1, Kind: "feedback", State: JobPushed, StartedAt: "2026-10-01T10:00:00Z"})
	s.Put(Job{Number: 2, Kind: "rebase", State: JobNoop})
	s.Put(Job{Number: 3, Kind: "rebase", State: JobReadyReview})
	s.Put(Job{Number: 4, Kind: "ci", State: JobFailed})
	s.Put(Job{Number: 5, Kind: "ci", State: JobPushed})

	got := s.ClearCheckedOff(func(n int) bool { return n == 5 })
	if len(got) != 2 || got[0].Number != 1 || got[1].Number != 2 {
		t.Fatalf("should clear #1 and #2 only (sorted), got %+v", got)
	}
	for _, n := range []int{1, 2} {
		if _, ok := s.Get(n); ok {
			t.Errorf("#%d should be removed", n)
		}
	}
	for _, n := range []int{3, 4, 5} {
		if _, ok := s.Get(n); !ok {
			t.Errorf("#%d should remain (not checked off, or kept)", n)
		}
	}
	if c := s.Cleared["1"]; c.Kind != "feedback" || c.State != JobPushed || c.StartedAt != "2026-10-01T10:00:00Z" || c.ClearedAt == "" {
		t.Errorf("memo for #1 wrong: %+v", c)
	}
	// A new job record supersedes the memo.
	s.Put(Job{Number: 1, Kind: "feedback", State: JobRunning})
	if _, ok := s.Cleared["1"]; ok {
		t.Errorf("Put should drop the cleared memo")
	}
}

func TestEligibleJobsAfterAutoClear(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a := newTestApp(t.TempDir())
	a.AutoFix, a.MaxJobs = "confirm", 5
	store := func(c ClearedJob) *JobStore {
		return &JobStore{Jobs: map[string]Job{}, Cleared: map[string]ClearedJob{"7": c}}
	}
	fb := ClearedJob{Kind: "feedback", State: JobPushed, StartedAt: "2026-10-01T10:00:00Z", ClearedAt: "2026-10-01T11:00:00Z"}

	// Lingering feedback signal with no new human activity -> no new session.
	stale := RenderModel{FeedbackSelf: []int{7}, OthersActivityAt: map[int]string{7: "2026-10-01T09:00:00Z"}}
	if got := a.EligibleJobs(stale, store(fb), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("feedback with no activity since the cleared job must not re-dispatch, got %+v", got)
	}
	if got := a.EligibleJobs(RenderModel{FeedbackSelf: []int{7}}, store(fb), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("feedback with no human activity at all must not re-dispatch, got %+v", got)
	}
	// New human feedback after that job started -> a fresh session.
	fresh := RenderModel{FeedbackSelf: []int{7}, OthersActivityAt: map[int]string{7: "2026-10-01T11:30:00Z"}}
	if got := a.EligibleJobs(fresh, store(fb), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "feedback" {
		t.Errorf("new feedback after the cleared job should dispatch, got %+v", got)
	}
	// A cleared REBASE memo never holds off feedback (it did not address feedback).
	rb := ClearedJob{Kind: "rebase", State: JobPushed, StartedAt: "2026-10-01T10:00:00Z", ClearedAt: "2026-10-01T11:00:00Z"}
	if got := a.EligibleJobs(stale, store(rb), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "feedback" {
		t.Errorf("rebase memo must not block feedback, got %+v", got)
	}

	// ci: a noop on the same signature blocks; a pushed fix or a new signature does not.
	ciRM := RenderModel{CIFailures: []CIFailure{{Number: 7, Checks: []string{"b", "a"}}}}
	if got := a.EligibleJobs(ciRM, store(ClearedJob{Kind: "ci", State: JobNoop, FailSig: "a,b"}), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("noop ci on same signature must not re-triage, got %+v", got)
	}
	if got := a.EligibleJobs(ciRM, store(ClearedJob{Kind: "ci", State: JobPushed, FailSig: "a,b"}), nil, nil, nil, now); len(got) != 1 {
		t.Errorf("pushed ci fix should allow re-triage on the new head, got %+v", got)
	}
	if got := a.EligibleJobs(ciRM, store(ClearedJob{Kind: "ci", State: JobNoop, FailSig: "a"}), nil, nil, nil, now); len(got) != 1 {
		t.Errorf("a changed signature should re-triage, got %+v", got)
	}

	// rebase: a noop debounces from the clear; a pushed rebase does not.
	dirty := RenderModel{DirtySelf: []int{7}}
	recent := ClearedJob{Kind: "rebase", State: JobNoop, ClearedAt: now.Add(-5 * time.Minute).Format(time.RFC3339)}
	if got := a.EligibleJobs(dirty, store(recent), nil, nil, nil, now); len(got) != 0 {
		t.Errorf("recent noop rebase should debounce, got %+v", got)
	}
	old := ClearedJob{Kind: "rebase", State: JobNoop, ClearedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}
	if got := a.EligibleJobs(dirty, store(old), nil, nil, nil, now); len(got) != 1 {
		t.Errorf("old noop rebase should re-dispatch, got %+v", got)
	}
	if got := a.EligibleJobs(dirty, store(rb), nil, nil, nil, now); len(got) != 1 || got[0].Kind != "rebase" {
		t.Errorf("pushed rebase memo should not block a new rebase, got %+v", got)
	}
}

func TestDeriveOthersActivityAt(t *testing.T) {
	ts := "2026-10-01T11:30:00Z"
	rm := Derive(Facts{PRs: []PRFact{
		{Number: 7, AuthoredByMe: true, LatestOthersActivityAt: &ts},
		{Number: 8, AuthoredByMe: false, LatestOthersActivityAt: &ts},
	}}, PriorState{}, nil)
	if rm.OthersActivityAt[7] != ts {
		t.Errorf("SELF #7 activity missing: %v", rm.OthersActivityAt)
	}
	if _, ok := rm.OthersActivityAt[8]; ok {
		t.Errorf("OTHERS PRs should not be tracked: %v", rm.OthersActivityAt)
	}
}

// ---- launching in an existing worktree --------------------------------------

func installWorktreeShim(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	p := filepath.Join(bin, "worktree")
	if err := os.WriteFile(p, []byte("#!/bin/bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return p
}

func TestMuxCommandNewViaWorktree(t *testing.T) {
	bin := installWorktreeShim(t)
	t.Setenv("PANOPTICON_MUX_CMD", "")
	clone := t.TempDir()
	a := newTestApp(t.TempDir())
	a.Repo, a.ClonePath = "acme/widgets", clone
	sid := NewSessionID()
	j := Job{Number: 77, Kind: "feedback", SessionID: sid}
	c := a.MuxCommandNew(j, "SEED")
	want := []string{bin, "-r", "https://github.com/acme/widgets/pull/77", "--", "--session-id", sid,
		"--append-system-prompt", a.SystemPromptFor(j), "SEED"}
	if strings.Join(c.Args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %q, want %q", c.Args, want)
	}
	if c.Dir != clone {
		t.Errorf("worktree CLI should run from the clone, got %q", c.Dir)
	}

	// Resume goes the same way (resolves back to the same worktree)...
	r := a.MuxCommandResume(j)
	want = []string{bin, "-r", "https://github.com/acme/widgets/pull/77", "--", "--resume", sid}
	if strings.Join(r.Args, "\x00") != strings.Join(want, "\x00") || r.Dir != clone {
		t.Errorf("resume args = %q dir = %q", r.Args, r.Dir)
	}
	// ...unless the session reported an existing workspace: resume it right there.
	j.Workspace = t.TempDir()
	if r := a.MuxCommandResume(j); r.Args[0] != "claude" || r.Dir != j.Workspace {
		t.Errorf("resume should use the reported workspace: args=%q dir=%q", r.Args, r.Dir)
	}
}

func TestMuxCommandNewNoWorktreeCLI(t *testing.T) {
	t.Setenv("PANOPTICON_MUX_CMD", "")
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"

	// worktree on PATH but no clone to run it from -> plain claude.
	installWorktreeShim(t)
	if c := a.MuxCommandNew(Job{Number: 1, SessionID: "s"}, "SEED"); c.Args[0] != "claude" {
		t.Errorf("no clone: want plain claude, got %q", c.Args)
	}
	// clone set but no worktree CLI -> plain claude in the clone.
	t.Setenv("PATH", t.TempDir())
	a.ClonePath = t.TempDir()
	c := a.MuxCommandNew(Job{Number: 1, SessionID: "s"}, "SEED")
	if c.Args[0] != "claude" || c.Dir != a.ClonePath {
		t.Errorf("no CLI: want plain claude in clone, got %q dir %q", c.Args, c.Dir)
	}
}

func TestPromptForWorktree(t *testing.T) {
	installWorktreeShim(t)
	a := newTestApp(t.TempDir())
	a.Repo, a.ClonePath = "acme/widgets", t.TempDir()
	p := a.SystemPromptFor(Job{Number: 1, Kind: "rebase"})
	if !strings.Contains(p, "You are in the PR's own worktree") || strings.Contains(p, "set up the way this environment does it") {
		t.Errorf("a worktree launch should point at the cwd worktree instead of setup: %s", p)
	}
	a.ClonePath = ""
	if p := a.SystemPromptFor(Job{Number: 1, Kind: "rebase"}); !strings.Contains(p, "Work in an isolated worktree") {
		t.Errorf("without the worktree launch the session should set up its own worktree: %s", p)
	}
}

// ---- pinned merged/closed ---------------------------------------------------

func TestDroppedStore(t *testing.T) {
	a := newTestApp(t.TempDir())
	s := a.LoadDropped()
	if s.Add(nil) {
		t.Errorf("Add(nil) should report no change")
	}
	s.Add([]MCRow{{Emoji: "🔀", Number: 3, Title: "a"}, {Emoji: "🚪", Number: 9, Title: "b"}})
	s.Add([]MCRow{{Emoji: "🔀", Number: 3, Title: "a2"}})
	if err := a.SaveDropped(s); err != nil {
		t.Fatal(err)
	}
	got := a.LoadDropped().List()
	if len(got) != 2 || got[0].Number != 9 || got[1].Number != 3 || got[1].Title != "a2" {
		t.Fatalf("round trip wrong: %+v", got)
	}
	if n := s.Clear(); n != 2 || len(s.List()) != 0 {
		t.Errorf("Clear removed %d, left %d", n, len(s.List()))
	}
}

// TestMuxCommandPassesJobModel: a job's Model reaches claude as --model on both a new
// session and a resume (either route), and an empty Model adds no flag so claude picks
// its own default.
func TestMuxCommandPassesJobModel(t *testing.T) {
	t.Setenv("PANOPTICON_MUX_CMD", "")
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	t.Setenv("PATH", t.TempDir()) // no worktree CLI: plain claude
	j := Job{Number: 5, Kind: "ci", SessionID: "sid", Model: "opus"}

	c := a.MuxCommandNew(j, "SEED")
	want := []string{"claude", "--model", "opus", "--session-id", "sid",
		"--append-system-prompt", a.SystemPromptFor(j), "SEED"}
	if strings.Join(c.Args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("new args = %q, want %q", c.Args, want)
	}
	if r := a.MuxCommandResume(j); strings.Join(r.Args, " ") != "claude --model opus --resume sid" {
		t.Errorf("resume args = %q", r.Args)
	}
	j.Workspace = t.TempDir()
	if r := a.MuxCommandResume(j); strings.Join(r.Args, " ") != "claude --model opus --resume sid" {
		t.Errorf("workspace resume args = %q", r.Args)
	}

	// Through the worktree CLI the flag lands after the "--" separator, for claude.
	bin := installWorktreeShim(t)
	a.ClonePath = t.TempDir()
	j.Workspace = ""
	if r := a.MuxCommandResume(j); strings.Join(r.Args, " ") != bin+" -r https://github.com/acme/widgets/pull/5 -- --model opus --resume sid" {
		t.Errorf("worktree resume args = %q", r.Args)
	}

	j.Model = ""
	for _, args := range [][]string{a.MuxCommandNew(j, "SEED").Args, a.MuxCommandResume(j).Args} {
		for _, s := range args {
			if s == "--model" {
				t.Errorf("empty model must not pass --model: %q", args)
			}
		}
	}
}
