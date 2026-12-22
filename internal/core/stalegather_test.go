package core

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A PR gets nothing from a gather that started before its last job ended (endedSince).

var staleKinds = []string{"rebase", "ci", "feedback", "stalled", "review"}

// dueRM is memoRM for one kind with something new since memoJob's start, so neither the
// kind's memo nor its record's signature holds it off: only the gather's age can.
func dueRM(kind, gatheredAt string) RenderModel {
	rm := memoRM("h2", memoAt(-10*time.Minute), kind)
	rm.GeneratedAt = gatheredAt
	switch kind {
	case "stalled":
		rm.StalledSelf[0].Key = "K2"
	case "review":
		rm.ReviewOthers[0].LastCommitAt = memoAt(-10 * time.Minute)
	}
	return rm
}

// around returns at moved by d.
func around(t *testing.T, at string, d time.Duration) string {
	t.Helper()
	p, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatalf("no end time: %v", err)
	}
	return p.Add(d).Format(time.RFC3339)
}

// TestStaleGatherStartsNoJob: whatever way a job's record went, a gather that started
// before, or in the same second, starts no job of any kind on the PR; one that started a
// second later does.
func TestStaleGatherStartsNoJob(t *testing.T) {
	ends := map[string]func(*JobStore, string){
		"pushed, auto-cleared": func(s *JobStore, k string) { runMemoJob(s, k, JobPushed) },
		"x on a running job": func(s *JobStore, k string) {
			s.Put(memoJob(k, JobRunning))
			s.Drop(memoJob(k, JobRunning))
		},
		"cancelled, then x": func(s *JobStore, k string) {
			s.Put(memoJob(k, JobCancelled))
			s.Drop(memoJob(k, JobCancelled))
		},
		"failed, then cleared with all ended": func(s *JobStore, k string) {
			s.Put(memoJob(k, JobFailed))
			s.ClearTerminalJobs()
		},
	}
	for name, end := range ends {
		for _, k := range staleKinds {
			s := &JobStore{Jobs: map[string]Job{}}
			end(s, k)
			at := s.ended["5"]
			for _, c := range []struct {
				d    time.Duration
				want string
			}{{-28 * time.Second, "[]"}, {0, "[]"}, {time.Second, "[" + k + "]"}} {
				if got := memoIntents(t, dueRM(k, around(t, at, c.d)), s); got != c.want {
					t.Errorf("%s, %s: gather started %v from the end: got %s, want %s", k, name, c.d, got, c.want)
				}
			}
		}
	}
}

// TestStaleGatherLeftoverRecord: an ended job whose record is still there holds the PR off
// the same way, dated by its last update, also once the store is read back from disk.
func TestStaleGatherLeftoverRecord(t *testing.T) {
	for _, st := range []JobState{JobPushed, JobNoop, JobRetried, JobFailed, JobCancelled} {
		a := newTestApp(t.TempDir())
		s := &JobStore{Jobs: map[string]Job{}}
		s.Put(memoJob("feedback", st))
		if err := a.SaveJobs(s); err != nil {
			t.Fatal(err)
		}
		for name, s := range map[string]*JobStore{"live": s, "reloaded": a.LoadJobs()} {
			at := s.Jobs["5"].UpdatedAt
			for d, want := range map[time.Duration]string{-time.Second: "[]", 0: "[]", time.Second: "[ci]"} {
				if got := memoIntents(t, dueRM("ci", around(t, at, d)), s); got != want {
					t.Errorf("%s %s record, gather started %v from the end: got %s, want %s", name, st, d, got, want)
				}
			}
		}
	}
}

// TestStaleGatherOnlyThatPR: the PR whose job ended waits; another PR in the same gather,
// a PR with no job before, and a store read back after a restart (whose first gather
// started later) don't. A gather with no readable start holds nothing off.
func TestStaleGatherOnlyThatPR(t *testing.T) {
	a := stalledApp(t, 5)
	s := &JobStore{Jobs: map[string]Job{}}
	runMemoJob(s, "rebase", JobPushed)
	at := s.ended["5"]
	rm := dueRM("rebase", around(t, at, -time.Minute))
	rm.DirtySelf = []int{6, 5}
	got := a.EligibleJobs(rm, s, nil, nil, nil, memoNow)
	if len(got) != 1 || got[0].Number != 6 {
		t.Errorf("only #6, which had no job, should start: %+v", got)
	}
	rm.GeneratedAt = "starting"
	if got := a.EligibleJobs(rm, s, nil, nil, nil, memoNow); len(got) != 2 {
		t.Errorf("no readable gather start: want both, got %+v", got)
	}

	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	if got := memoIntents(t, dueRM("rebase", around(t, at, time.Second)), a.LoadJobs()); got != "[rebase]" {
		t.Errorf("after a restart: got %s, want [rebase]", got)
	}
}

// TestStaleGatherEnqueuesNothing: a PR judged ready by a gather that started before its
// job ended is not sent to the merge queue; the next gather sends it.
func TestStaleGatherEnqueuesNothing(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.AutoQueue = true
	s := noJobs()
	runMemoJob(s, "feedback", JobPushed)
	rm := RenderModel{QueueReady: []QueueCandidate{
		{Number: 5, NodeID: "n5", HeadOid: "h1", Base: a.BaseBranch}, {Number: 6, NodeID: "n6", HeadOid: "h1", Base: a.BaseBranch}}}
	for d, want := range map[time.Duration]string{-time.Second: "[6]", 0: "[6]", time.Second: "[5 6]"} {
		rm.GeneratedAt = around(t, s.ended["5"], d)
		nums := []int{}
		for _, c := range a.EligibleEnqueue(rm, &QueueStore{}, s, nil, memoNow) {
			nums = append(nums, c.Number)
		}
		if got := fmt.Sprint(nums); got != want {
			t.Errorf("gather started %v from the job's end: sent %s, want %s", d, got, want)
		}
	}
}

// TestStaleGatherRowStatus: the row promises neither a job nor an enqueue from such a
// gather, and does not hand the step to the user either.
func TestStaleGatherRowStatus(t *testing.T) {
	a := &App{AutoFix: "confirm", AutoQueue: true, AutoReview: true, BaseBranch: "main", MaxJobs: 1}
	other := PRFact{Number: 5, LastCommitAt: sp(memoAt(-10 * time.Minute)), MyLastActivityAt: sp(memoAt(-2 * time.Hour))}
	for _, c := range []struct {
		name         string
		p            PRFact
		stale, fresh RowStatus
	}{
		{"dirty", selfPR("", "DIRTY"), RowStatus{Merge: "💥"}, RowStatus{Merge: "💥", Next: pendingTag["rebase"]}},
		{"ready", selfPR("APPROVED", "CLEAN"), RowStatus{Merge: "🟢"}, RowStatus{Merge: "🚂"}},
		{"re-review", other, RowStatus{}, RowStatus{Next: pendingTag["review"]}},
	} {
		c.p.Number = 5
		s := noJobs()
		runMemoJob(s, "rebase", JobPushed)
		for d, want := range map[time.Duration]RowStatus{-time.Second: c.stale, 0: c.stale, time.Second: c.fresh} {
			rm := Derive(Facts{GeneratedAt: around(t, s.ended["5"], d), PRs: []PRFact{c.p}}, PriorState{}, nil)
			if got := a.RowStatuses(rm, s, &QueueStore{}, nil, memoNow)[5]; got != want {
				t.Errorf("%s, gather started %v from the job's end: got %+v, want %+v", c.name, d, got, want)
			}
		}
	}
}

// TestGatherIsDatedByItsStart: GeneratedAt is from before the first read of GitHub, however
// long the reads take, since endedSince relies on it.
func TestGatherIsDatedByItsStart(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nsleep 1.1\necho '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	defer func() { ghLogin = oldLogin }()
	t.Setenv("PANOPTICON_GH", gh)
	t.Setenv("PANOPTICON_COLLECT_CMD", "")
	a := newTestApp(dir)
	a.Repo = "acme/widgets"

	before := time.Now()
	f, err := a.Gather()
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339, f.GeneratedAt)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(before); took < time.Second {
		t.Fatalf("the fake gh was not slow (%v): this proves nothing", took)
	}
	if at.After(before.Add(time.Second)) {
		t.Errorf("dated %s, but the gather started at %s", f.GeneratedAt, before.UTC().Format(time.RFC3339Nano))
	}
}
