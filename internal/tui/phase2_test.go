package tui

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// assertNoMuxOverflow fails if any rendered line exceeds the usable width budget.
func assertNoMuxOverflow(t *testing.T, m Model) {
	t.Helper()
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range strings.Split(m.render(), "\n") {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("mux line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}

// TestDispatchAutoCreatesBackgroundSession: a collect tick with an eligible DIRTY PR
// auto-creates a BACKGROUND muxed session (registry grows, activeTab unchanged, job
// running with a generated SessionID, badge lit). No real claude fires.
func TestDispatchAutoCreatesBackgroundSession(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{DirtySelf: []int{37}, Table1: []core.Row{{Number: 37, Title: "t", URL: "u"}}}

	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()

	if len(m.muxSessions) != 1 {
		t.Fatalf("eligible DIRTY PR should auto-create one background session, got %d", len(m.muxSessions))
	}
	if m.activeTab != tabTracker {
		t.Errorf("auto-create must NOT switch tabs (queue + badge), activeTab=%d", m.activeTab)
	}
	j, ok := m.jobs.Get(37)
	if !ok || j.State != core.JobRunning {
		t.Errorf("job #37 should be running, got ok=%v state=%s", ok, j.State)
	}
	if j.SessionID == "" {
		t.Errorf("auto-created job should carry a generated session id")
	}
	if m.attentionCount() == 0 {
		t.Errorf("the tab badge should be lit right after auto-create")
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestDispatchSkipsHeldDraftAndOff: a held or draft PR is not auto-created, and
// AUTOFIX=off creates nothing.
func TestDispatchSkipsHeldDraftAndOff(t *testing.T) {
	// Held PR → no session.
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{DirtySelf: []int{37}, Table1: []core.Row{{Number: 37}}}
	holdOnDisk(t, &m, 37)
	(&m).dispatchJobs()
	if len(m.muxSessions) != 0 {
		t.Errorf("a held PR must not auto-create a session, got %d", len(m.muxSessions))
	}

	// Draft PR → no session (auto-held).
	a2, _ := seedMuxApp(t, "sleep 30")
	a2.AutoFix, a2.MaxJobs = "confirm", 2
	m2 := NewModel(a2, 0, 600)
	m2.width, m2.height = 120, 40
	m2.cached = core.RenderModel{DirtySelf: []int{38}, Table1: []core.Row{{Number: 38, Draft: true}}}
	(&m2).dispatchJobs()
	if len(m2.muxSessions) != 0 {
		t.Errorf("a draft PR must not auto-create a session, got %d", len(m2.muxSessions))
	}

	// AUTOFIX=off → nothing.
	a3, _ := seedMuxApp(t, "sleep 30")
	a3.AutoFix, a3.MaxJobs = "off", 2
	m3 := NewModel(a3, 0, 600)
	m3.width, m3.height = 120, 40
	m3.cached = core.RenderModel{DirtySelf: []int{39}, Table1: []core.Row{{Number: 39}}}
	(&m3).dispatchJobs()
	if len(m3.muxSessions) != 0 {
		t.Errorf("AUTOFIX=off must auto-create nothing, got %d", len(m3.muxSessions))
	}
}

// TestMuxArtifactGlyphs: muxArtifact maps each folded status to its side-list token.
func TestMuxArtifactGlyphs(t *testing.T) {
	cases := []struct {
		st   core.JobState
		want string
	}{
		{core.JobNeedsInput, "needs input"},
		{core.JobReadyReview, "ready"},
		{core.JobPushed, "✅"},
		{core.JobFailed, "⚠"},
	}
	for _, c := range cases {
		if got := muxArtifact(false, core.Job{State: c.st}); !strings.Contains(got, c.want) {
			t.Errorf("state %s → %q, want contains %q", c.st, got, c.want)
		}
	}
	if got := muxArtifact(false, core.Job{State: core.JobRunning}); got != "" {
		t.Errorf("in-flight job should have no artifact token, got %q", got)
	}
}

// TestArtifactSweepFoldsOntoSideList: a watched session that writes a needs_input status
// file has its status folded onto the job by the per-tick sweep; the mux side-list shows
// the artifact and the aggregate attention badge counts it.
func TestArtifactSweepFoldsOntoSideList(t *testing.T) {
	// The stub creates the status file empty and writes it a moment later, as a session may.
	stub := `: > "$PANOPTICON_STATUS_FILE"; sleep 0.3; printf '%s' '{"status":"needs_input","summary":"s","question":"which side wins?"}' > "$PANOPTICON_STATUS_FILE"; sleep 30`
	a, _ := seedMuxApp(t, stub)
	a.AutoFix, a.MaxJobs = "confirm", 2
	var notifyOut bytes.Buffer
	a.Out = &notifyOut
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.activeTab = tabJobs
	m.cached = core.RenderModel{DirtySelf: []int{37}, Table1: []core.Row{{Number: 37, Title: "t"}}}
	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	m.muxSel, m.muxFocused = 0, 0

	// Sweep until the artifact folds, as the collect tick does: the session creates the
	// status file before it writes it, and a sweep of a file not written yet leaves the
	// job as it is.
	waitUntil(t, "a sweep to fold the session's needs_input artifact onto the job", func() bool {
		(&m).sweepArtifacts()
		j, _ := m.jobs.Get(37)
		return j.State == core.JobNeedsInput
	})
	// The side panel is narrow, so the amber ⏸ glyph is the stable signal (the words may
	// be clamped); its presence proves the folded needs_input artifact reached the row.
	if !strings.Contains(strippedOut(m.render()), "⏸") {
		t.Errorf("side-list row should show the needs-input artifact glyph:\n%s", strippedOut(m.render()))
	}
	if m.attentionCount() == 0 {
		t.Errorf("the attention badge should count the needs_input job")
	}
	// The needs_input transition should also fire (here, dry-run print) an OS
	// notification — not just the in-TUI badge, which requires the TUI in view.
	if !strings.Contains(notifyOut.String(), "needs input") || !strings.Contains(notifyOut.String(), "which side wins?") {
		t.Errorf("sweepArtifacts should fire a needs_input notification, got:\n%s", notifyOut.String())
	}
	notifyOut.Reset()
	(&m).sweepArtifacts()
	if notifyOut.Len() != 0 {
		t.Errorf("sweepArtifacts should not re-notify a job already in needs_input, got:\n%s", notifyOut.String())
	}
}

// TestMuxPushInjectsInstruction: `p` (Jobs LIST focus) injects a push instruction into the
// selected job session's PTY (proven via a per-session marker stub). No real claude fires.
func TestMuxPushInjectsInstruction(t *testing.T) {
	marker := t.TempDir()
	stub := fmt.Sprintf(`while IFS= read -r line; do printf '%%s\n' "$line" >> %q/"$PANOPTICON_SESSION_ID"; done`, marker)
	a, shim := seedMuxApp(t, stub)
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.activeTab = tabJobs
	m.cached = core.RenderModel{DirtySelf: []int{37}, Table1: []core.Row{{Number: 37, Title: "t"}}}
	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	m.muxSel, m.muxFocused = 0, 0
	j, _ := m.jobs.Get(37)

	nm, _ := m.Update(key('p'))
	m = nm.(Model)
	if !strings.Contains(m.transientMsg, "push instruction sent to #37") {
		t.Errorf("p should post a push transient, got %q", m.transientMsg)
	}

	mf := filepath.Join(marker, j.SessionID)
	waitUntil(t, "the push instruction to reach the focused PTY", func() bool {
		b, err := os.ReadFile(mf)
		return err == nil && strings.Contains(string(b), "push")
	})
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxPRLineAbovePTY: the primary panel prepends the focused job's PR status line above
// the emulator; a scratch shell shows none; nothing overflows the budget.
func TestMuxPRLineAbovePTY(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.activeTab = tabJobs
	m.cached = core.RenderModel{DirtySelf: []int{1234}, Table1: []core.Row{{Number: 1234, Title: "Fix the thing", Review: "👀", Merge: "🟢"}}}
	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	m.muxSel, m.muxFocused = 0, 0

	out := strippedOut(m.render())
	if !strings.Contains(out, "#1234") || !strings.Contains(out, "Fix the thing") {
		t.Errorf("primary panel should show the focused job's PR line:\n%s", out)
	}
	assertNoMuxOverflow(t, m)

	// Add + focus a scratch shell → the primary shows NO PR line for it.
	nm, _ := m.addShellPane()
	m = nm.(Model)
	if strings.Contains(strippedOut(m.render()), "Fix the thing") {
		t.Errorf("a scratch shell primary must not show a PR line:\n%s", strippedOut(m.render()))
	}
	assertNoMuxOverflow(t, m)
}

// TestManualStartG: `g` on a Tracker SELF row creates a job session for the focused PR
// regardless of eligibility, stays on the Tracker tab, and lights the badge.
func TestManualStartG(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	// #55 is NOT dirty/ci/feedback → not auto-eligible; g starts it anyway.
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 55, Title: "t", URL: "u"}}}
	nm, _ := m.expandSection(secSelf)
	m = nm.(Model)
	nm, _ = m.Update(key('g'))
	m = nm.(Model)
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()

	if len(m.muxSessions) != 1 {
		t.Fatalf("g should create a session regardless of eligibility, got %d", len(m.muxSessions))
	}
	if m.activeTab != tabTracker {
		t.Errorf("g should stay on the Tracker tab, activeTab=%d", m.activeTab)
	}
	if j, ok := m.jobs.Get(55); !ok || j.State != core.JobRunning {
		t.Errorf("g should create a running job for #55, got ok=%v state=%s", ok, j.State)
	}
	if m.attentionCount() == 0 {
		t.Errorf("the badge should be lit after a manual start")
	}
}

// TestManualStartHeldRefusedForcedByG: `g` on a HELD PR refuses (no session, a note);
// `G` forces it.
func TestManualStartHeldRefusedForcedByG(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 55, Title: "t", URL: "u"}}}
	holdOnDisk(t, &m, 55) // held
	nm, _ := m.expandSection(secSelf)
	m = nm.(Model)

	nm, _ = m.Update(key('g'))
	m = nm.(Model)
	if len(m.muxSessions) != 0 {
		t.Fatalf("g on a held PR must refuse, got %d session(s)", len(m.muxSessions))
	}
	if !strings.Contains(m.transientMsg, "held") {
		t.Errorf("g on a held PR should note the hold, got %q", m.transientMsg)
	}

	nm, _ = m.Update(key('G'))
	m = nm.(Model)
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	if len(m.muxSessions) != 1 {
		t.Fatalf("G should force-start a session for a held PR, got %d", len(m.muxSessions))
	}
}

// TestDispatchWaitsForLeasedWorktree: a PR whose worktree another process is working in
// gets no session and its row says the job waits; a free PR still starts. Once the
// lease is gone the waiting PR starts on the next dispatch.
func TestDispatchWaitsForLeasedWorktree(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{DirtySelf: []int{37, 38}, Table1: []core.Row{
		{Number: 37, Title: "busy", URL: "u", Branch: "b37"},
		{Number: 38, Title: "free", URL: "u", Branch: "b38"},
	}}
	m.worktrees = map[string]string{"b37": "/w/37", "b38": "/w/38"}
	m.leases = map[string]string{"/w/37": "process cwd: 11:claude"}
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()

	(&m).dispatchJobs()
	if _, ok := m.jobs.Get(37); ok {
		t.Errorf("#37's worktree is leased: no job should start")
	}
	if j, ok := m.jobs.Get(38); !ok || j.State != core.JobRunning {
		t.Errorf("#38's worktree is free: its job should start, got ok=%v %+v", ok, j)
	}
	if got := m.leaseWaits[37]; got != "process cwd: 11:claude" {
		t.Errorf("#37 should be noted as waiting with the lease reason, got %q", got)
	}
	if _, ok := m.leaseWaits[38]; ok {
		t.Errorf("#38 is not waiting")
	}
	if r := m.render(); !strings.Contains(r, "busy, job waits: process cwd: 11:claude") {
		t.Errorf("the row should say the job waits for the worktree:\n%s", r)
	}

	m.leases = nil
	(&m).dispatchJobs()
	if j, ok := m.jobs.Get(37); !ok || j.State != core.JobRunning {
		t.Errorf("once the worktree is free #37's job should start, got ok=%v %+v", ok, j)
	}
	if len(m.leaseWaits) != 0 {
		t.Errorf("nothing waits once the lease is gone, got %v", m.leaseWaits)
	}
}
