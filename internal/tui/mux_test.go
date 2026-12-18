package tui

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"

	uv "github.com/charmbracelet/ultraviolet"

	"panopticon/internal/core"
)

// installClaudeShimTUI drops a `claude` backstop (exit 97 + marker) on PATH so mux/beg
// tests can assert no real session ran while a stub seam is in use.
func installClaudeShimTUI(t *testing.T) (marker string) {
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

// seedMuxApp builds a watch app wired with the mux stub seam PANOPTICON_MUX_CMD (so
// no real claude ever spawns) and a real claude backstop shim (exit 97) on PATH so a
// test can assert no real claude fired.
func seedMuxApp(t *testing.T, muxCmd string) (*core.App, string) {
	t.Helper()
	shim := installClaudeShimTUI(t)
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_REPO", "")
	if muxCmd != "" {
		t.Setenv("PANOPTICON_MUX_CMD", muxCmd)
	}
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	return a, shim
}

// waitForFrame polls the session snapshot until pred is satisfied (or the deadline).
func waitForFrame(t *testing.T, s *muxSession, pred func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pred(strings.Join(s.frame(), "\n")) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for mux frame; last snapshot:\n%s", strings.Join(s.frame(), "\n"))
}

// waitUntil polls pred until true or the deadline, failing with desc on timeout.
func waitUntil(t *testing.T, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestMuxPipelineRendersCannedAnsi drives the hard pipeline end to end: a
// PANOPTICON_MUX_CMD stub emits canned ANSI (alt-screen + a positioned string + a
// red-colored run) → the PTY feeds it through the vt emulator → the rendered snapshot
// contains the expected content, the alt-screen flag is set, and the colored cell
// carries the expected SGR. Only the FOCUSED session renders, so the session is
// focused before waiting. No real claude fires.
func TestMuxPipelineRendersCannedAnsi(t *testing.T) {
	// \033[?1049h enter alt-screen; \033[2;3H move to row2,col3; red "RED"; reset;
	// \033[4;1H move to row4,col1; "PLAINTEXT". Then sleep so the child stays alive
	// (the reader keeps the PTY open) while we inspect the rendered grid.
	stub := `printf '\033[?1049h\033[2;3H\033[31mRED\033[0m\033[4;1HPLAINTEXT'; sleep 5`
	a, shim := seedMuxApp(t, stub)

	j := core.Job{Number: 37, Kind: "rebase", SessionID: "sess-1", Workspace: t.TempDir()}
	s, err := startMuxSessionNew(a, j, "seed", 1, 40, 10)
	if err != nil {
		t.Fatalf("startMuxSessionNew: %v", err)
	}
	defer s.close()
	s.setFocused(true) // only the primary renders; make this session the primary

	waitForFrame(t, s, func(out string) bool {
		return strings.Contains(out, "RED") && strings.Contains(out, "PLAINTEXT")
	})

	// Alt-screen flag + the colored cell fidelity (checked directly on the emulator
	// grid, under the same lock the render path uses).
	s.emMu.Lock()
	alt := s.em.IsAltScreen()
	cell := s.em.CellAt(2, 1) // row2,col3 → x=2,y=1 (0-indexed) == 'R'
	s.emMu.Unlock()
	if !alt {
		t.Errorf("expected alt-screen active after \\033[?1049h")
	}
	if cell == nil || cell.Content != "R" {
		t.Fatalf("expected 'R' at (2,1), got %+v", cell)
	}
	if basic, ok := cellFg(cell).(ansi.BasicColor); !ok || basic != ansi.Red {
		t.Errorf("expected red fg on the 'R' cell, got %T(%v)", cellFg(cell), cellFg(cell))
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

func cellFg(c *uv.Cell) color.Color {
	if c == nil {
		return nil
	}
	return c.Style.Fg
}

// openJobMux creates a seeded muxed session for the job at row rowCursor (jobList order,
// descending), adds it to the registry, and shows it as the primary on the Jobs tab —
// the same registry/primary wiring dispatchJobs / manualStartJob use to accumulate
// sessions (the old openMux `m`-attach was removed in Phase 3).
func openJobMux(t *testing.T, m Model, rowCursor int) Model {
	t.Helper()
	jobs := m.jobList()
	if rowCursor < 0 || rowCursor >= len(jobs) {
		t.Fatalf("openJobMux: rowCursor %d out of range (%d jobs)", rowCursor, len(jobs))
	}
	j := jobs[rowCursor]
	cols, rows := m.muxPrimaryInterior()
	s, err := startMuxSessionNew(m.app, j, m.app.SeedFor(j), m.muxNextID, cols, rows)
	if err != nil {
		t.Fatalf("startMuxSessionNew: %v", err)
	}
	m.muxNextID++
	m.muxSessions = append(m.muxSessions, s)
	m.activeTab = tabJobs
	m.muxTermFocus = false
	(&m).setPrimary(len(m.muxSessions) - 1)
	return m
}

// TestMuxRegistryAccumulateAndNavigate: two `m`-opens accumulate into the registry
// (they do NOT replace each other); the side list renders both sessions with titles +
// live glyphs; ↑/↓ move the LIST selection; enter focuses the terminal on the selected
// session. The dashboard is not drawn while the tab is open. No real claude fires.
func TestMuxRegistryAccumulateAndNavigate(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-37", Workspace: t.TempDir(), Question: "q"})
	m.jobs.Put(core.Job{Number: 38, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-38", Workspace: t.TempDir(), Question: "q"})

	// First `m` (jobList is sorted DESC, so row 0 is #38) opens the tab with one session.
	m = openJobMux(t, m, 0)
	if !m.muxShown() || len(m.muxSessions) != 1 {
		t.Fatalf("first `m` should open the tab with one session, got open=%v n=%d", m.muxShown(), len(m.muxSessions))
	}
	// Leave the tab, then add a SECOND session — it must ACCUMULATE, not replace.
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	m = nm.(Model)
	if m.muxShown() {
		t.Fatal("ctrl+q should leave the mux tab")
	}
	m = openJobMux(t, m, 1) // row 1 is #37
	if len(m.muxSessions) != 2 {
		t.Fatalf("second `m` should accumulate to two sessions, got %d", len(m.muxSessions))
	}
	for _, s := range m.muxSessions {
		defer s.close()
	}

	// Side list renders both titles + a live glyph; dashboard absent.
	out := m.render()
	if !strings.Contains(out, "#37 rebase") || !strings.Contains(out, "#38 rebase") {
		t.Errorf("side list should render both session titles; got:\n%s", out)
	}
	if !strings.Contains(out, "Sessions") {
		t.Errorf("side-list panel title 'Sessions' missing")
	}
	if strings.Contains(out, "SELF PRs") {
		t.Errorf("dashboard should NOT be drawn under the mux tab")
	}

	// The last-added session is the primary + selection, in LIST focus.
	if m.muxTermFocus {
		t.Errorf("after `m` the tab should be in LIST focus")
	}
	selBefore := m.muxSel

	// ↑ moves the LIST selection (does not change the primary yet).
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyUp})
	m = nm.(Model)
	if m.muxSel == selBefore {
		t.Errorf("↑ should move the LIST selection from %d", selBefore)
	}
	// enter focuses the terminal on the selected session.
	primaryWant := m.muxSel
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	if !m.muxTermFocus {
		t.Errorf("enter should enter TERMINAL focus")
	}
	if m.muxFocused != primaryWant {
		t.Errorf("enter should make the selected session (%d) the primary, got %d", primaryWant, m.muxFocused)
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxTerminalFocusRouting: in TERMINAL focus, forwarded input reaches ONLY the
// focused session's PTY (proven by a per-session marker file keyed on the child's
// PANOPTICON_SESSION_ID); the leader key (ctrl+b) returns to LIST focus without reaching
// the child; ctrl+q leaves the tab with the sessions still running in the registry.
func TestMuxTerminalFocusRouting(t *testing.T) {
	marker := t.TempDir()
	// Each stubbed child appends every line it reads on stdin to marker/<session-id>, so
	// the test can prove which PTY received the forwarded input.
	stub := fmt.Sprintf(`while IFS= read -r line; do printf '%%s\n' "$line" >> %q/"$PANOPTICON_SESSION_ID"; done`, marker)
	a, shim := seedMuxApp(t, stub)
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-37", Workspace: t.TempDir(), Question: "q"})
	m.jobs.Put(core.Job{Number: 38, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-38", Workspace: t.TempDir(), Question: "q"})

	m = openJobMux(t, m, 0)
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	m = nm.(Model)
	m = openJobMux(t, m, 1)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if len(m.muxSessions) != 2 {
		t.Fatalf("expected two sessions, got %d", len(m.muxSessions))
	}

	// Focus the terminal on session index 0 (whichever job that is).
	m.muxSel = 0
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	if !m.muxTermFocus || m.muxFocused != 0 {
		t.Fatalf("expected TERMINAL focus on index 0, got term=%v focused=%d", m.muxTermFocus, m.muxFocused)
	}
	focusedID := m.muxSessions[0].num
	otherID := m.muxSessions[1].num

	// Forward a printable line + Enter to the child; it reaches only the focused PTY.
	nm, _ = m.Update(tea.KeyPressMsg{Text: "PING"})
	m = nm.(Model)
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)

	focusedMarker := filepath.Join(marker, fmt.Sprintf("sess-%d", focusedID))
	otherMarker := filepath.Join(marker, fmt.Sprintf("sess-%d", otherID))
	waitUntil(t, "forwarded input to reach the focused PTY", func() bool {
		b, err := os.ReadFile(focusedMarker)
		return err == nil && strings.Contains(string(b), "PING")
	})
	if b, err := os.ReadFile(otherMarker); err == nil && strings.Contains(string(b), "PING") {
		t.Errorf("input leaked to the NON-focused session's PTY: %q", string(b))
	}

	// Bracketed paste is forwarded to the focused PTY (the trailing newline flushes the
	// stub's line reader). The stub has not enabled bracketed paste, so the content
	// arrives raw.
	nm, _ = m.Update(tea.PasteMsg{Content: "PASTED\n"})
	m = nm.(Model)
	waitUntil(t, "pasted content to reach the focused PTY", func() bool {
		b, err := os.ReadFile(focusedMarker)
		return err == nil && strings.Contains(string(b), "PASTED")
	})

	// esc is NOT a leader anymore: it forwards to the child and does NOT return to LIST
	// focus (the muxed TUI relies on esc).
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEscape})
	m = nm.(Model)
	if !m.muxTermFocus {
		t.Errorf("esc must NOT return to LIST focus — it forwards to the child")
	}

	// The leader key (ctrl+b, the only one) returns to LIST focus without reaching the child.
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'b', Mod: uv.ModCtrl})
	m = nm.(Model)
	if m.muxTermFocus {
		t.Errorf("ctrl+b should return to LIST focus")
	}
	// ctrl+q leaves the tab; the sessions keep running in the registry.
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	m = nm.(Model)
	if m.muxShown() {
		t.Errorf("ctrl+q should leave the tab")
	}
	if len(m.muxSessions) != 2 {
		t.Errorf("ctrl+q must leave sessions running in the registry, got %d", len(m.muxSessions))
	}
	if !m.muxSessions[0].live() || !m.muxSessions[1].live() {
		t.Errorf("sessions should still be alive after ctrl+q")
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxUnreadDot: a background (non-primary) session that emits output gets an unread
// flag; the focused session does not; focusing the background one clears it. Both share
// the stub, but a short delay ensures output arrives AFTER the second open has
// backgrounded the first session (deterministic ordering).
func TestMuxUnreadDot(t *testing.T) {
	// Emit AFTER a short delay so, by the time output arrives, the first-opened session
	// has been backgrounded by the second open.
	a, shim := seedMuxApp(t, `sleep 0.3; printf 'HELLO'; sleep 5`)
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-37", Workspace: t.TempDir(), Question: "q"})
	m.jobs.Put(core.Job{Number: 38, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-38", Workspace: t.TempDir(), Question: "q"})

	m = openJobMux(t, m, 0)
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	m = nm.(Model)
	m = openJobMux(t, m, 1) // second open backgrounds the first; index 1 is primary
	for _, s := range m.muxSessions {
		defer s.close()
	}
	bg := m.muxSessions[0]      // backgrounded
	primary := m.muxSessions[1] // primary
	if m.muxFocused != 1 {
		t.Fatalf("expected index 1 to be primary, got %d", m.muxFocused)
	}

	waitUntil(t, "background session to raise its unread flag", func() bool {
		return bg.isUnread()
	})
	if primary.isUnread() {
		t.Errorf("the focused (primary) session should NOT carry an unread flag")
	}
	// The side list shows the unread dot for the background session only.
	if !strings.Contains(m.render(), "•") {
		t.Errorf("expected an unread dot in the side list")
	}

	// Focus the background session → clears its unread flag.
	m.muxSel = 0
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	if bg.isUnread() {
		t.Errorf("focusing a session should clear its unread flag")
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxKillAndQuitTeardown: `x` tears down + removes the selected session (its child is
// reaped, no leak); leaving the tab keeps the rest running; program quit (quitMsg) kills
// ALL remaining sessions. No real claude fires.
func TestMuxKillAndQuitTeardown(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30") // lingers so we can prove we KILL it
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-37", Workspace: t.TempDir(), Question: "q"})
	m.jobs.Put(core.Job{Number: 38, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-38", Workspace: t.TempDir(), Question: "q"})

	m = openJobMux(t, m, 0)
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	m = nm.(Model)
	m = openJobMux(t, m, 1)
	if len(m.muxSessions) != 2 {
		t.Fatalf("expected two sessions, got %d", len(m.muxSessions))
	}

	// `x` (LIST focus) kills + removes the selected session.
	killed := m.muxSessions[m.muxSel]
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = nm.(Model)
	if len(m.muxSessions) != 1 {
		t.Fatalf("`x` should remove one session, got %d", len(m.muxSessions))
	}
	select {
	case <-killed.waited:
	case <-time.After(10 * time.Second):
		t.Fatal("killed session's child was not reaped (process/goroutine leak)")
	}

	remaining := m.muxSessions[0]
	if !remaining.live() {
		t.Errorf("the surviving session should still be alive")
	}

	// Program quit kills ALL remaining sessions.
	nm, _ = m.Update(quitMsg{})
	m = nm.(Model)
	if len(m.muxSessions) != 0 {
		t.Errorf("quit should clear the registry, got %d", len(m.muxSessions))
	}
	select {
	case <-remaining.waited:
	case <-time.After(10 * time.Second):
		t.Fatal("program quit did not reap all sessions (process/goroutine leak)")
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxToggleEmptyState: `t` opens the mux tab from the dashboard even with an empty
// registry, showing an empty-state that points the user at `m`; ctrl+q leaves it.
func TestMuxToggleEmptyState(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40

	nm, _ := m.Update(tea.KeyPressMsg{Code: 't', Text: "t"})
	m = nm.(Model)
	if !m.muxShown() {
		t.Fatal("`t` should open the mux tab")
	}
	out := m.render()
	if !strings.Contains(out, "No job sessions yet") {
		t.Errorf("empty-state message missing:\n%s", out)
	}
	if strings.Contains(out, "SELF PRs") {
		t.Errorf("dashboard should not be drawn under the empty mux tab")
	}
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'q', Mod: uv.ModCtrl})
	if nm.(Model).muxShown() {
		t.Errorf("ctrl+q should leave the mux tab")
	}
}

// TestMuxDetachedSurfacing: a JobStore job with NO live registry session renders as a
// DETACHED row (dim ◌ … detached marker + its artifact state), while a job WITH a live
// session shows ONCE as a live row (no duplicate detached row). No real claude fires.
func TestMuxDetachedSurfacing(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	// #38 will get a LIVE session; #37 stays detached (ready_review — the stranded case).
	m.jobs.Put(core.Job{Number: 38, Kind: "rebase", State: core.JobRunning, SessionID: "sess-38", Workspace: t.TempDir()})
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview, SessionID: "sess-37", Workspace: t.TempDir()})

	// jobList is sorted DESC → row 0 is #38: open a live session for it only.
	m = openJobMux(t, m, 0)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if len(m.muxSessions) != 1 {
		t.Fatalf("expected one live session, got %d", len(m.muxSessions))
	}

	rows := m.mergedRows()
	if len(rows) != 2 {
		t.Fatalf("merged list should have 1 live + 1 detached = 2 rows, got %d", len(rows))
	}
	if rows[0].detached() {
		t.Errorf("row 0 should be the live #38, got detached")
	}
	if !rows[1].detached() || rows[1].job.Number != 37 {
		t.Errorf("row 1 should be detached #37, got %+v", rows[1])
	}

	out := m.render()
	if !strings.Contains(out, "◌") || !strings.Contains(out, "detached") {
		t.Errorf("detached row should carry a ◌ detached marker:\n%s", out)
	}
	if !strings.Contains(out, "#37 rebase") {
		t.Errorf("detached #37 row missing:\n%s", out)
	}
	if !strings.Contains(out, "📄 ready") {
		t.Errorf("detached #37 should show its ready_review artifact:\n%s", out)
	}
	// Dedupe: #38 has a live session, so it must NOT also appear as a detached row.
	if strings.Contains(out, "#38 rebase detached") {
		t.Errorf("a job with a live session must not also render detached:\n%s", out)
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxReattachDetached: enter on a detached row (with a SessionID) spawns a RESUME
// session via the stub — the registry grows, the row becomes live and focused. The stub
// records that PANOPTICON_SEED is UNSET, proving MuxCommandResume (claude --resume, no
// seed) was used rather than MuxCommandNew. A detached job with an empty SessionID is a
// no-op with a note. No real claude fires.
func TestMuxReattachDetached(t *testing.T) {
	marker := t.TempDir()
	seedFile := filepath.Join(marker, "seed")
	// The stub records whether PANOPTICON_SEED was set (resume sets none), then lingers.
	stub := fmt.Sprintf(`printf '%%s' "${PANOPTICON_SEED-UNSET}" > %q; sleep 30`, seedFile)
	a, shim := seedMuxApp(t, stub)

	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview, SessionID: "sess-37", Workspace: t.TempDir()})
	m.activeTab = tabJobs
	(&m).clampMuxSel()
	m.muxSel = 0
	if rows := m.mergedRows(); len(rows) != 1 || !rows[0].detached() {
		t.Fatalf("precondition: one detached row expected, got %+v", rows)
	}

	nm, cmd := m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if len(m.muxSessions) != 1 {
		t.Fatalf("enter on a detached row should spawn a resume session, got %d", len(m.muxSessions))
	}
	if m.muxSessions[0].num != 37 {
		t.Errorf("resumed session should carry the job number, got #%d", m.muxSessions[0].num)
	}
	if m.muxFocused != 0 {
		t.Errorf("re-attached session should be focused (muxFocused=0), got %d", m.muxFocused)
	}
	// The row is now live — it must NOT be in the detached set anymore.
	if rows := m.mergedRows(); len(rows) != 1 || rows[0].detached() {
		t.Errorf("after re-attach the row should be live (not detached), got %+v", rows)
	}
	// Drive the returned waiters just enough to keep the stream alive (no assertion).
	_ = cmd

	// Prove the RESUME command (not the seeded NEW command) launched the child.
	// The stub's redirection creates the file before printf writes to it: wait for content.
	waitUntil(t, "the resume stub to record its seed env", func() bool {
		b, err := os.ReadFile(seedFile)
		return err == nil && len(b) > 0
	})
	b, _ := os.ReadFile(seedFile)
	if strings.TrimSpace(string(b)) != "UNSET" {
		t.Errorf("re-attach must use MuxCommandResume (no PANOPTICON_SEED); got seed=%q", string(b))
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxReattachEmptySessionID: enter on a detached row whose SessionID is empty cannot
// resume — it is a no-op (registry unchanged) with a transient note.
func TestMuxReattachEmptySessionID(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 40, Kind: "rebase", State: core.JobReadyReview, SessionID: ""})
	m.activeTab = tabJobs
	m.muxSel = 0

	nm, _ := m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	if len(m.muxSessions) != 0 {
		t.Fatalf("a detached job with no session id must not spawn a session, got %d", len(m.muxSessions))
	}
	if !strings.Contains(m.transientMsg, "no session id to resume") {
		t.Errorf("expected a no-session-id note, got %q", m.transientMsg)
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxClearDetached: x on a detached row deletes the store entry regardless of state
// (a stranded ready_review), writing the removal to the scratch PANOPTICON_DIR — a reload
// confirms it is gone. X sweeps TERMINAL detached jobs (cancelled) while leaving a
// non-terminal detached one. No real claude fires.
func TestMuxClearDetached(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	// A stranded non-terminal job (the user's case) — no live session.
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview, SessionID: "sess-37"})
	m.activeTab = tabJobs
	m.muxSel = 0

	nm, _ := m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = nm.(Model)
	if _, ok := m.jobs.Get(37); ok {
		t.Errorf("x on a detached row should delete the store entry")
	}
	// The removal was persisted to the scratch dir — a reload confirms it.
	if _, ok := a.LoadJobs().Get(37); ok {
		t.Errorf("cleared detached job should be gone from jobs.json on reload")
	}
	if !strings.Contains(m.transientMsg, "cleared #37") {
		t.Errorf("expected a cleared-#37 note, got %q", m.transientMsg)
	}

	// X sweeps terminal detached jobs but keeps a non-terminal one.
	m.jobs.Put(core.Job{Number: 50, Kind: "rebase", State: core.JobCancelled, SessionID: "sess-50"})
	m.jobs.Put(core.Job{Number: 51, Kind: "rebase", State: core.JobReadyReview, SessionID: "sess-51"})
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'X', Text: "X"})
	m = nm.(Model)
	if _, ok := m.jobs.Get(50); ok {
		t.Errorf("X should sweep the terminal detached job #50")
	}
	if _, ok := m.jobs.Get(51); !ok {
		t.Errorf("X must NOT clear the non-terminal detached job #51")
	}
	if _, ok := a.LoadJobs().Get(50); ok {
		t.Errorf("X sweep of #50 should be persisted to jobs.json")
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxDetachedAttentionBadge: a stranded ready_review job with no live session still
// counts toward attentionCount so the amber tab badge lights and the job is discoverable
// (and now clearable) on the Jobs tab.
func TestMuxDetachedAttentionBadge(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview, SessionID: "sess-37"})
	if len(m.muxSessions) != 0 {
		t.Fatalf("no live sessions expected, got %d", len(m.muxSessions))
	}
	if n := m.attentionCount(); n != 1 {
		t.Errorf("a stranded ready_review detached job should count toward attentionCount, got %d", n)
	}
}

// TestMuxInputEncoding is the table test on the input encoder: a Bubble Tea key press
// is encoded through the emulator (SendText for printable input, SendKey for
// special/Ctrl keys) and drained via em.Read — the exact bytes that would be forwarded
// to the PTY. Printable/shifted chars, special keys, and a Ctrl combo are covered.
func TestMuxInputEncoding(t *testing.T) {
	cases := []struct {
		name string
		key  tea.KeyPressMsg
		want string
	}{
		{"lower a", tea.KeyPressMsg{Code: 'a', Text: "a"}, "a"},
		{"shift A", tea.KeyPressMsg{Code: 'a', ShiftedCode: 'A', Text: "A", Mod: uv.ModShift}, "A"},
		{"space", tea.KeyPressMsg{Code: uv.KeySpace, Text: " "}, " "},
		{"enter", tea.KeyPressMsg{Code: uv.KeyEnter}, "\r"},
		{"tab", tea.KeyPressMsg{Code: uv.KeyTab}, "\t"},
		{"escape", tea.KeyPressMsg{Code: uv.KeyEscape}, "\x1b"},
		{"up arrow", tea.KeyPressMsg{Code: uv.KeyUp}, "\x1b[A"},
		{"home", tea.KeyPressMsg{Code: uv.KeyHome}, "\x1b[H"},
		{"end", tea.KeyPressMsg{Code: uv.KeyEnd}, "\x1b[F"},
		{"ctrl+c", tea.KeyPressMsg{Code: 'c', Mod: uv.ModCtrl}, "\x03"},
		{"ctrl+a (readline home)", tea.KeyPressMsg{Code: 'a', Mod: uv.ModCtrl}, "\x01"},
		{"ctrl+e (readline end)", tea.KeyPressMsg{Code: 'e', Mod: uv.ModCtrl}, "\x05"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := drainKey(c.key); got != c.want {
				t.Errorf("encode %s = %q, want %q", c.name, got, c.want)
			}
		})
	}
}

// drainKey encodes one key through a throwaway emulator and reads the bytes it would
// forward to the PTY (SendKey/SendText write into a synchronous pipe drained by Read).
func drainKey(k tea.KeyPressMsg) string {
	em := vt.NewEmulator(20, 3)
	go sendTeaKey(em, k) // SendText/SendKey block on the pipe until Read drains it
	buf := make([]byte, 64)
	n, _ := em.Read(buf)
	return string(buf[:n])
}

// TestMuxResizeAppliesBoth: resize updates BOTH the emulator grid (em.Resize) and the
// PTY winsize (pty.Setsize) — the spike gotcha. Asserted via the emulator dimensions
// and by reading the PTY size back.
func TestMuxResizeAppliesBoth(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	j := core.Job{Number: 37, SessionID: "sess-1", Workspace: t.TempDir()}
	s, err := startMuxSessionNew(a, j, "seed", 1, 80, 24)
	if err != nil {
		t.Fatalf("startMuxSessionNew: %v", err)
	}
	defer s.close()

	s.resize(100, 40)

	// em.Resize applied.
	s.emMu.Lock()
	w, h := s.em.Width(), s.em.Height()
	s.emMu.Unlock()
	if w != 100 || h != 40 {
		t.Errorf("em.Resize not applied: got %dx%d, want 100x40", w, h)
	}
	// pty.Setsize applied.
	rows, cols, gerr := pty.Getsize(s.ptmx)
	if gerr != nil {
		t.Fatalf("pty.Getsize: %v", gerr)
	}
	if rows != 40 || cols != 100 {
		t.Errorf("pty.Setsize not applied: got %dx%d, want 40x100", rows, cols)
	}
}

// TestMuxLayoutNoOverflow: with the mux tab open (a preset two-session registry) the
// side list + primary panel compose via JoinHorizontal, no rendered line exceeds the
// usable width budget at WIDE and NARROW widths, and the dashboard is NOT drawn
// underneath. Hermetic — no PTY: sessions carry a preset snapshot (including an
// over-wide line that must be clamped).
func TestMuxLayoutNoOverflow(t *testing.T) {
	const right = 2 // default padding gutter
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_NOTIFY", "0")
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"

	facts := core.Facts{PRs: []core.PRFact{{
		Number: 37, AuthoredByMe: true, MS: "CLEAN", URL: "https://gh/37",
		Title: "A SELF PR that must NOT show while the mux tab is open",
	}}}
	rm := core.Derive(facts, core.PriorState{}, nil)

	preset := []*muxSession{
		{id: 1, num: 37, kind: "rebase", snapshot: []string{
			"a normal session line",
			strings.Repeat("over-wide-content ", 40), // far wider than the primary interior
			"\x1b[31mred styled\x1b[0m line",
		}},
		{id: 2, num: 0, kind: "shell", snapshot: []string{"$ echo hi"}},
	}

	for _, width := range []int{100, 46} {
		m := NewModel(a, 0, 600)
		m.width, m.height = width, 40
		m.cached = rm
		m.activeTab = tabJobs
		m.muxSessions = preset
		m.muxFocused = 0
		m.muxSel = 0

		out := m.render()

		if !strings.Contains(out, "#37 rebase") {
			t.Errorf("width %d: primary/side title '#37 rebase' missing", width)
		}
		if !strings.Contains(out, "│") {
			t.Errorf("width %d: bordered panel vertical edge missing", width)
		}
		if strings.Contains(out, "SELF PRs") {
			t.Errorf("width %d: dashboard (SELF PRs) should not be drawn under the mux tab", width)
		}
		budget := width - right
		for _, ln := range strings.Split(out, "\n") {
			if w := visibleWidth(ln); w > budget {
				t.Errorf("width %d: line overflows usable width %d (got %d): %q", width, budget, w, ln)
			}
		}
	}
}

// TestMuxCloseUnblocksDrain: teardown must end the drain goroutine (emulator input →
// PTY), which blocks in em.Read until the emulator's input pipe is closed. close() does
// that via the pipe writer rather than em.Close() (whose unsynchronized `closed` write
// races the drain's Read under -race); dropping the pipe close would leak the goroutine.
func TestMuxCloseUnblocksDrain(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	s, err := startMuxSessionNew(a, core.Job{Number: 41, Kind: "rebase", SessionID: "sess-41"}, "seed", 1, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.drained:
		t.Fatal("drain exited before teardown — it should block on the live session's input")
	case <-time.After(50 * time.Millisecond):
	}
	s.close()
	select {
	case <-s.drained:
	case <-time.After(5 * time.Second):
		t.Fatal("close() did not unblock the drain goroutine (goroutine leak)")
	}
	select {
	case <-s.waited:
	case <-time.After(10 * time.Second):
		t.Fatal("child was not reaped")
	}
}
