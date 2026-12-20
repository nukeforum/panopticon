package tui

import (
	"testing"

	"panopticon/internal/core"
)

// The MaxJobs cap counts a job waiting on the user (needs_input / ready_review) only
// while its session is live (core.Job.TakesSlot, Model.jobSessionLive).

// slotsRM is a render model where PRs 1 and 2 (the waiting jobs' PRs) and 3 and 4 (new
// work) are all DIRTY.
func slotsRM() core.RenderModel {
	rm := core.RenderModel{DirtySelf: []int{1, 2, 3, 4}}
	for _, n := range rm.DirtySelf {
		rm.Table1 = append(rm.Table1, core.Row{Number: n, Branch: "feat", Base: "main"})
	}
	return rm
}

// dispatched reports which of slotsRM's PRs have a running job: the new ones (every
// test leaves its waiting jobs in a waiting state).
func dispatched(m Model) []int {
	var out []int
	for _, n := range []int{1, 2, 3, 4} {
		if j, ok := m.jobs.Get(n); ok && j.State == core.JobRunning {
			out = append(out, n)
		}
	}
	return out
}

func closeSessions(t *testing.T, m *Model) {
	t.Cleanup(func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	})
}

// TestPTYWaitingJobWithoutSessionFreesSlot: under the PTY mux, a needs_input job with a
// live session keeps its slot, one whose session is gone (here: from a previous run)
// does not, and neither PR gets a second job.
func TestPTYWaitingJobWithoutSessionFreesSlot(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	closeSessions(t, &m)
	// #1: a session that is running and waiting for the user.
	m.cached = core.RenderModel{DirtySelf: []int{1}, Table1: []core.Row{{Number: 1, Branch: "feat", Base: "main"}}}
	m.dispatchJobs()
	j1, ok := m.jobs.Get(1)
	if !ok || len(m.muxSessions) != 1 {
		t.Fatalf("setup: #1 should have a live session, sessions=%d", len(m.muxSessions))
	}
	j1.State = core.JobNeedsInput
	m.jobs.Put(j1)
	// #2: waiting for the user, its session long gone.
	m.jobs.Put(core.Job{Number: 2, Kind: "rebase", State: core.JobReadyReview, SessionID: core.NewSessionID()})

	m.cached = slotsRM()
	m.dispatchJobs()

	if got := dispatched(m); len(got) != 1 || got[0] != 3 {
		t.Errorf("one slot is free (#1 live, #2 has no session), want [3] dispatched, got %v", got)
	}
	if j, _ := m.jobs.Get(1); j.State != core.JobNeedsInput {
		t.Errorf("#1 keeps its waiting job, got %s", j.State)
	}
	if j, _ := m.jobs.Get(2); j.State != core.JobReadyReview {
		t.Errorf("#2 keeps its waiting job and gets no second one, got %s", j.State)
	}
	if len(m.muxSessions) != 2 {
		t.Errorf("only #3's session is new, sessions=%d", len(m.muxSessions))
	}
}

// TestPTYExitedSessionFreesWaitingJobSlot: a registry session that has exited is not
// live, so its needs_input job no longer takes a slot.
func TestPTYExitedSessionFreesWaitingJobSlot(t *testing.T) {
	a, _ := seedMuxApp(t, "true")
	a.AutoFix, a.MaxJobs = "confirm", 1
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	closeSessions(t, &m)
	m.cached = core.RenderModel{DirtySelf: []int{1}, Table1: []core.Row{{Number: 1, Branch: "feat", Base: "main"}}}
	m.dispatchJobs()
	if len(m.muxSessions) != 1 {
		t.Fatalf("setup: #1 should have a session, sessions=%d", len(m.muxSessions))
	}
	<-m.muxSessions[0].waited // `true` exits at once
	j1, _ := m.jobs.Get(1)
	j1.State = core.JobNeedsInput
	m.jobs.Put(j1)

	m.cached = core.RenderModel{DirtySelf: []int{1, 3}, Table1: []core.Row{{Number: 1}, {Number: 3}}}
	m.dispatchJobs()

	if got := dispatched(m); len(got) != 1 || got[0] != 3 {
		t.Errorf("#1's session exited, so its slot is free: want [3], got %v", got)
	}
	if j, _ := m.jobs.Get(1); j.State != core.JobNeedsInput {
		t.Errorf("#1 keeps its waiting job and gets no second one, got %s", j.State)
	}
}

// TestRexClosedTabFreesWaitingJobSlot: Rex sends no exit event for a closed tab, so a
// job keeps its RexBlockID after its tab is closed by hand. The dispatch tick re-checks
// the blocks: the closed one is released (the job stays needs_input) and its slot is
// free; the job whose block is still there keeps its slot.
func TestRexClosedTabFreesWaitingJobSlot(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.app.AutoFix, m.app.MaxJobs = "confirm", 2
	m.jobs.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobNeedsInput, RexBlockID: "block:open", RexSession: "session:pj"})
	m.jobs.Put(core.Job{Number: 2, Kind: "rebase", State: core.JobNeedsInput, RexBlockID: "block:closed", RexSession: "session:pj"})
	f.setBlocks("block:open")

	m.cached = slotsRM()
	m.dispatchJobs()

	if got := dispatched(m); len(got) != 1 || got[0] != 3 {
		t.Errorf("#2's tab is closed, so one slot is free: want [3], got %v", got)
	}
	if j, _ := m.jobs.Get(2); j.State != core.JobNeedsInput || j.RexBlockID != "" {
		t.Errorf("#2 is released and still waits for the user: %+v", j)
	}
	if j, _ := a.LoadJobs().Get(2); j.RexBlockID != "" {
		t.Errorf("the release is persisted: %+v", j)
	}
	if j, _ := m.jobs.Get(1); j.RexBlockID != "block:open" {
		t.Errorf("#1's open tab is kept: %+v", j)
	}
}

// TestRexUncheckableBlockKeepsSlot: when Rex cannot say whether a block exists, the job
// keeps its block and its slot.
func TestRexUncheckableBlockKeepsSlot(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.app.AutoFix, m.app.MaxJobs = "confirm", 1
	m.jobs.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobNeedsInput, RexBlockID: "block:x", RexSession: "session:pj"})
	f.fail("block_ls")

	m.cached = slotsRM()
	m.dispatchJobs()

	if got := dispatched(m); len(got) != 0 {
		t.Errorf("an unverified block keeps its slot: want none dispatched, got %v", got)
	}
	if j, _ := m.jobs.Get(1); j.RexBlockID != "block:x" || j.State != core.JobNeedsInput {
		t.Errorf("an unverified block is kept: %+v", j)
	}
}

// TestPTYClosedRexTabFreesWaitingJobSlot: the same for a PTY-hosted watch holding jobs a
// rex-backed watch started, whose tabs were closed after this watch started.
func TestPTYClosedRexTabFreesWaitingJobSlot(t *testing.T) {
	a, f := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "rebase", State: core.JobNeedsInput, RexBlockID: "block:a", RexSession: "session:pj"},
		core.Job{Number: 2, Kind: "rebase", State: core.JobReadyReview, RexBlockID: "block:b", RexSession: "session:pj"})
	a.AutoFix, a.MaxJobs = "confirm", 2
	f.setBlocks("block:a", "block:b")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	closeSessions(t, &m)
	if j, _ := m.jobs.Get(2); j.RexBlockID != "block:b" {
		t.Fatalf("setup: #2's tab is open at startup: %+v", j)
	}
	f.setBlocks() // both tabs closed by hand

	m.cached = slotsRM()
	m.dispatchJobs()

	if got := dispatched(m); len(got) != 2 {
		t.Errorf("both tabs are closed, so both slots are free: want [3 4], got %v", got)
	}
	for _, n := range []int{1, 2} {
		if j, _ := m.jobs.Get(n); j.RexBlockID != "" || j.IsTerminal() {
			t.Errorf("#%d is released and still waits for the user: %+v", n, j)
		}
	}
}
