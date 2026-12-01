package tui

import (
	"strconv"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// addMuxJob seeds a JobStore entry for a job and starts its (stubbed) muxed session,
// returning the session. The caller is responsible for closing it.
func addMuxJob(t *testing.T, m *Model, num int, state core.JobState) *muxSession {
	t.Helper()
	j := core.Job{Number: num, Kind: "rebase", State: state, SessionID: core.NewSessionID(), Workspace: t.TempDir()}
	m.jobs.Put(j)
	cols, rows := m.muxPrimaryInterior()
	s, err := startMuxSessionNew(m.app, j, "seed", m.muxNextID, cols, rows)
	if err != nil {
		t.Fatalf("startMuxSessionNew: %v", err)
	}
	m.muxNextID++
	m.muxSessions = append(m.muxSessions, s)
	return s
}

// TestMuxXClearsTerminalJob: `x` on the Jobs tab, over a job whose record is TERMINAL,
// drops the session and removes the job from the store.
func TestMuxXClearsTerminalJob(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.activeTab = tabJobs
	addMuxJob(t, &m, 37, core.JobPushed) // terminal
	for _, s := range m.muxSessions {
		defer s.close()
	}
	m.muxSel, m.muxFocused = 0, 0

	mm, _ := m.Update(key('x'))
	m = mm.(Model)
	if _, ok := m.jobs.Get(37); ok {
		t.Errorf("terminal job #37 should be CLEARED from the store by x")
	}
	if len(m.muxSessions) != 0 {
		t.Errorf("x should drop the session, got %d", len(m.muxSessions))
	}
	if !strings.Contains(m.transientMsg, "cleared #37") {
		t.Errorf("x should post a clear transient, got %q", m.transientMsg)
	}
}

// TestMuxXKillsLiveSession: `x` on a live (non-terminal) job session kills+drops the
// session; the job record persists.
func TestMuxXKillsLiveSession(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.activeTab = tabJobs
	killed := addMuxJob(t, &m, 37, core.JobRunning) // active
	m.muxSel, m.muxFocused = 0, 0

	mm, _ := m.Update(key('x'))
	m = mm.(Model)
	if len(m.muxSessions) != 0 {
		t.Errorf("x should kill+drop the live session, got %d", len(m.muxSessions))
	}
	if _, ok := m.jobs.Get(37); !ok {
		t.Errorf("killing a live job session must leave the job record")
	}
	if !strings.Contains(m.transientMsg, "killed mux #37") {
		t.Errorf("x should post a kill transient, got %q", m.transientMsg)
	}
	select {
	case <-killed.waited:
	default:
		// close() was called by dropSession; the waiter reaps asynchronously — fine.
	}
}

// TestMuxXClearAllTerminal: `X` on the Jobs tab clears every terminal job, leaving active
// ones (moved here from the Tracker in Phase 2).
func TestMuxXClearAllTerminal(t *testing.T) {
	a := styleApp(t, false)
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.activeTab = tabJobs
	m.jobs.Put(core.Job{Number: 37, State: core.JobPushed})
	m.jobs.Put(core.Job{Number: 36, State: core.JobFailed})
	m.jobs.Put(core.Job{Number: 35, State: core.JobRunning})
	m.jobs.Put(core.Job{Number: 34, State: core.JobCancelled})

	mm, _ := m.Update(key('X'))
	m = mm.(Model)
	if _, ok := m.jobs.Get(35); !ok {
		t.Errorf("active job #35 should survive clear-all")
	}
	for _, n := range []int{37, 36, 34} {
		if _, ok := m.jobs.Get(n); ok {
			t.Errorf("terminal job #%d should have been cleared by X", n)
		}
	}
	if !strings.Contains(m.transientMsg, "cleared 3 terminal job(s)") {
		t.Errorf("X should report 3 cleared, got %q", m.transientMsg)
	}
}

// TestHeaderSessionsIndicator: the pinned status line reflects the live-session count.
func TestHeaderSessionsIndicator(t *testing.T) {
	a := styleApp(t, false)
	for _, n := range []int{0, 2} {
		hdr, _, _ := RenderFrame(a, frameInput{
			rm:           core.RenderModel{GeneratedAt: "t"},
			status:       "ok",
			cols:         100,
			liveSessions: n,
		})
		joined := strings.Join(hdr, "\n")
		want := "sessions: " + strconv.Itoa(n) + " live"
		if !strings.Contains(joined, want) {
			t.Errorf("header missing %q, got: %q", want, joined)
		}
	}
}

// TestHeaderSessionsIndicatorInFrame: buildFrame feeds the live mux-session count into the
// header (idle → 0).
func TestHeaderSessionsIndicatorInFrame(t *testing.T) {
	m := settingsModel(t, false)
	m.width = 160 // wide enough that the (longer) status line is not clamped
	out := m.render()
	if !strings.Contains(out, "sessions: 0 live") {
		t.Errorf("idle dashboard header should show 'sessions: 0 live': %q", out)
	}
}
