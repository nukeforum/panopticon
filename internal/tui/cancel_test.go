package tui

import (
	"testing"

	"panopticon/internal/core"
)

// A dispatched job must carry the PR's head/base from the gathered row, so the seed
// prompt names real branches instead of `head "", base ""`, and its head commit, which
// ci and rebase memos are checked against.
func TestCreateJobSessionCarriesHeadAndBase(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{DirtySelf: []int{37},
		Table1: []core.Row{{Number: 36, Branch: "other", Base: "main"}, {Number: 37, Branch: "feat-37", Base: "develop", HeadOid: "oid-37"}}}

	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	j, ok := m.jobs.Get(37)
	if !ok {
		t.Fatal("job #37 should be dispatched")
	}
	if j.Branch != "feat-37" || j.Base != "develop" {
		t.Errorf("job must carry head/base from its row, got branch=%q base=%q", j.Branch, j.Base)
	}
	if j.HeadOid != "oid-37" {
		t.Errorf("job must carry its row's head commit, got %q", j.HeadOid)
	}
	if stored, _ := a.LoadJobs().Get(37); stored.Base != "develop" {
		t.Errorf("persisted job lost its base: %+v", stored)
	}
}

// A `panopticon cancel` request stops the live session, marks the job cancelled,
// persists it, and acknowledges the request.
func TestApplyCancelRequestsStopsSessionAndPersists(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{DirtySelf: []int{37}, Table1: []core.Row{{Number: 37}}}
	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	if len(m.muxSessions) != 1 {
		t.Fatalf("setup: want one live session, got %d", len(m.muxSessions))
	}

	if err := a.RequestCancel(37); err != nil {
		t.Fatal(err)
	}
	_ = a.RequestCancel(99) // no such job: just acknowledged
	(&m).applyCancelRequests()

	if len(m.muxSessions) != 0 {
		t.Errorf("the cancelled job's live session must be stopped, %d remain", len(m.muxSessions))
	}
	if j, _ := m.jobs.Get(37); j.State != core.JobCancelled {
		t.Errorf("in-memory job should be cancelled, got %s", j.State)
	}
	if j, _ := a.LoadJobs().Get(37); j.State != core.JobCancelled {
		t.Errorf("cancel must be persisted to jobs.json, got %s", j.State)
	}
	if _, ok := m.jobs.Get(99); ok {
		t.Errorf("a request for an unknown PR must not create a job")
	}
	if got := a.PendingCancelRequests(); len(got) != 0 {
		t.Errorf("applied requests must be acknowledged, pending=%v", got)
	}
}

func TestApplyCancelRequestsNoopWithoutRequests(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	m := NewModel(a, 0, 600)
	(&m).applyCancelRequests() // must not panic or write anything
	if len(a.LoadJobs().Jobs) != 0 {
		t.Errorf("no requests: jobs.json must stay empty")
	}
}
