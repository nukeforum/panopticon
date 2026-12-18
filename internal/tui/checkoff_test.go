package tui

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// TestSweepAutoClearsCheckedOff: a job already checked off (pushed / noop) before the sweep
// is cleared — store entry, live session and status file — leaving a memo; a job that only
// turns pushed in THIS sweep keeps its ✅ for one cycle.
func TestSweepAutoClearsCheckedOff(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	addMuxJob(t, &m, 37, core.JobPushed)
	addMuxJob(t, &m, 38, core.JobNoop)
	addMuxJob(t, &m, 39, core.JobRunning)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if err := os.WriteFile(a.StatusFilePath(37), []byte(`{"status":"pushed"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.StatusFilePath(39), []byte(`{"status":"pushed","pushed":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m.sweepArtifacts()

	for _, n := range []int{37, 38} {
		if _, ok := m.jobs.Get(n); ok {
			t.Errorf("checked-off #%d should be auto-cleared", n)
		}
		if _, ok := m.jobs.Cleared[itoaT(n)]; !ok {
			t.Errorf("#%d should leave a cleared memo", n)
		}
	}
	if _, err := os.Stat(a.StatusFilePath(37)); !os.IsNotExist(err) {
		t.Errorf("#37 status file should be removed, err=%v", err)
	}
	if j, ok := m.jobs.Get(39); !ok || j.State != core.JobPushed {
		t.Errorf("#39 just turned pushed — should stay (✅) this cycle: %+v ok=%v", j, ok)
	}
	if len(m.muxSessions) != 1 || m.muxSessions[0].num != 39 {
		t.Errorf("only #39's session should remain, got %d", len(m.muxSessions))
	}
	if !strings.Contains(m.transientMsg, "#37") || !strings.Contains(m.transientMsg, "#38") {
		t.Errorf("transient should name cleared jobs, got %q", m.transientMsg)
	}

	// Next cycle: #39 clears too.
	m.sweepArtifacts()
	if _, ok := m.jobs.Get(39); ok {
		t.Errorf("#39 should clear on the following sweep")
	}
}

// TestSweepKeepsTypedIntoSession: the session the user is typing into is not torn down.
func TestSweepKeepsTypedIntoSession(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	s := addMuxJob(t, &m, 37, core.JobPushed)
	defer s.close()
	m.activeTab, m.muxTermFocus = tabJobs, true
	m.setPrimary(0)

	m.sweepArtifacts()
	if _, ok := m.jobs.Get(37); !ok || len(m.muxSessions) != 1 {
		t.Errorf("focused-terminal session must survive the auto-clear")
	}
	m.muxTermFocus = false
	m.sweepArtifacts()
	if _, ok := m.jobs.Get(37); ok || len(m.muxSessions) != 0 {
		t.Errorf("once the user leaves the terminal it should clear")
	}
}

// TestCreateJobSessionDropsStaleStatus: a new session for a PR drops the status file a
// previous session for the same PR left behind, so it is not folded to that old report.
func TestCreateJobSessionDropsStaleStatus(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	if err := os.WriteFile(a.StatusFilePath(37), []byte(`{"status":"pushed"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m.createJobSession(core.JobIntent{Number: 37, Kind: "feedback"})
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if _, err := os.Stat(a.StatusFilePath(37)); !os.IsNotExist(err) {
		t.Errorf("stale status file should be removed before start, err=%v", err)
	}
	m.sweepArtifacts()
	if j, _ := m.jobs.Get(37); j.State != core.JobRunning {
		t.Errorf("new session must not inherit the old report, state=%q", j.State)
	}
}

// TestCreateJobSessionStampsModel: a new job records the model chosen at its start, so
// a later settings change does not alter which model a re-attach resumes it in.
func TestCreateJobSessionStampsModel(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.FixModel = "sonnet"
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.createJobSession(core.JobIntent{Number: 37, Kind: "feedback"})
	for _, s := range m.muxSessions {
		defer s.close()
	}
	a.FixModel = "haiku"
	if j, _ := m.jobs.Get(37); j.Model != "sonnet" {
		t.Errorf("job should keep the model it started with, got %q", j.Model)
	}
}

// TestMergedClosedPinnedUntilC: dropped rows survive later ticks (and a restart) until `c`.
func TestMergedClosedPinnedUntilC(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40

	mm, _ := m.Update(collectDoneMsg{rm: core.RenderModel{MergedClosed: []core.MCRow{{Emoji: "🔀", Number: 5, Title: "gone"}}}})
	m = mm.(Model)
	mm, _ = m.Update(collectDoneMsg{rm: core.RenderModel{}}) // next tick: no new drops
	m = mm.(Model)
	if len(m.cached.MergedClosed) != 1 || m.cached.MergedClosed[0].Number != 5 {
		t.Fatalf("#5 should stay pinned across ticks, got %+v", m.cached.MergedClosed)
	}
	if !containsStripped(m.render(), "(pinned until cleared)") || !containsStripped(m.render(), "c clear merged") {
		t.Errorf("pinned rows should be marked, and the tip line should offer c")
	}
	if r := NewModel(a, 0, 600); len(r.cached.MergedClosed) != 1 {
		t.Errorf("pinned rows should survive a restart, got %+v", r.cached.MergedClosed)
	}

	mm, _ = m.Update(key('c'))
	m = mm.(Model)
	if len(m.cached.MergedClosed) != 0 || len(a.LoadDropped().List()) != 0 {
		t.Errorf("c should clear pinned rows (memory + disk)")
	}
	if !strings.Contains(m.transientMsg, "cleared 1 merged/closed") {
		t.Errorf("transient = %q", m.transientMsg)
	}
}

func itoaT(n int) string { return strconv.Itoa(n) }

// TestSweepKeepsUpdatedAtForUnchangedReport: a terminal job whose status file is still on
// disk must keep its UpdatedAt across sweeps. Re-stamping it every tick kept the job
// younger than jobDebounce forever, so its PR was never dispatched again.
func TestSweepKeepsUpdatedAtForUnchangedReport(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	m := NewModel(a, 0, 600)
	const old = "2026-01-01T00:00:00Z"
	m.jobs.Jobs["41"] = core.Job{Number: 41, Kind: "ci", State: core.JobFailed, UpdatedAt: old,
		Summary: "buildkite tools denied", Error: "session reported failure: buildkite tools denied"}
	if err := os.WriteFile(a.StatusFilePath(41), []byte(`{"status":"failed","summary":"buildkite tools denied"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m.sweepArtifacts()
	m.sweepArtifacts()

	j, ok := m.jobs.Get(41)
	if !ok || j.State != core.JobFailed {
		t.Fatalf("#41 should stay failed: ok=%v %+v", ok, j)
	}
	if j.UpdatedAt != old {
		t.Errorf("an unchanged report must not restamp UpdatedAt: got %s, want %s", j.UpdatedAt, old)
	}
}
