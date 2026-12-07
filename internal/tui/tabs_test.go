package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"panopticon/internal/core"
)

// TestTabSwitchKeys: 1→Tracker, 2→Jobs, tab/shift+tab cycle, and t→Jobs set activeTab
// from the Tracker base handler; the rendered tab bar shows both labels with the active
// one bold+reversed.
func TestTabSwitchKeys(t *testing.T) {
	a := styleApp(t, true) // color on so we can assert the active-tab emphasis
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40

	// Default tab is Tracker.
	if m.activeTab != tabTracker {
		t.Fatalf("initial activeTab = %d, want tabTracker", m.activeTab)
	}
	// The Tracker tab bar shows both labels, Tracker emphasized.
	trackerBar := strings.Split(m.render(), "\n")[1] // [0] is the top padding row
	if !strings.Contains(strippedOut(trackerBar), "[ Tracker ]") || !strings.Contains(strippedOut(trackerBar), "[ Jobs ]") {
		t.Errorf("tab bar should show both labels, got %q", strippedOut(trackerBar))
	}
	if !strings.Contains(trackerBar, "\x1b[1;7m[ Tracker ]") {
		t.Errorf("active Tracker label should be bold+reversed, got %q", trackerBar)
	}

	steps := []struct {
		key  tea.KeyPressMsg
		want int
	}{
		{tea.KeyPressMsg{Code: '2', Text: "2"}, tabJobs},
		{tea.KeyPressMsg{Code: '1', Text: "1"}, tabTracker},
		{tea.KeyPressMsg{Code: uv.KeyTab}, tabJobs},                      // cycle from Tracker
		{tea.KeyPressMsg{Code: uv.KeyTab, Mod: uv.ModShift}, tabTracker}, // cycle back
		{tea.KeyPressMsg{Code: 't', Text: "t"}, tabJobs},                 // back-compat: t → Jobs
		{tea.KeyPressMsg{Code: '1', Text: "1"}, tabTracker},
	}
	for _, s := range steps {
		nm, _ := m.Update(s.key)
		m = nm.(Model)
		if m.activeTab != s.want {
			t.Errorf("after %q activeTab = %d, want %d", s.key.String(), m.activeTab, s.want)
		}
	}

	// Switch to Jobs and confirm the Jobs label is now the emphasized one in the tab bar
	// rendered above the mux panel.
	nm, _ := m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	m = nm.(Model)
	jobsBar := strings.Split(m.render(), "\n")[1]
	if !strings.Contains(jobsBar, "\x1b[1;7m[ Jobs ]") {
		t.Errorf("on the Jobs tab the Jobs label should be bold+reversed, got %q", jobsBar)
	}
	if strings.Contains(strippedOut(m.render()), "SELF PRs") {
		t.Errorf("the Tracker dashboard must NOT be drawn on the Jobs tab")
	}
}

// TestTabBarAttentionBadge exercises the amber ●N badge helper directly: no attention →
// no badge; attention → the badge on BOTH labels; and the strip is width-safe (clamped
// to the budget) and color-gated.
func TestTabBarAttentionBadge(t *testing.T) {
	if strings.Contains(strippedOut(tabBar(false, tabTracker, 0, 80, true)), "●") {
		t.Errorf("no attention jobs must render no badge")
	}
	bar := strippedOut(tabBar(false, tabTracker, 2, 80, true))
	if n := strings.Count(bar, "●2"); n != 2 {
		t.Errorf("badge ●2 should appear on BOTH labels, got %d in %q", n, bar)
	}
	// Width-safe: never exceed the budget even when narrow.
	narrow := tabBar(true, tabJobs, 3, 12, true)
	if w := visibleWidth(narrow); w > 12 {
		t.Errorf("tab bar must not exceed budget 12, got width %d: %q", w, narrow)
	}
	// Color off → zero SGR.
	if strings.Contains(tabBar(false, tabTracker, 4, 80, true), "\x1b") {
		t.Errorf("color off must emit zero SGR")
	}
}

// TestTabBarBadgeFromJobStore: a JobStore holding needs_input / ready_review / failed
// jobs drives the attention count, and both tab labels render ●N; a pushed (terminal-ok)
// job does not count.
func TestTabBarBadgeFromJobStore(t *testing.T) {
	a := styleApp(t, false)
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.jobs.Put(core.Job{Number: 41, Kind: "rebase", State: core.JobNeedsInput})
	m.jobs.Put(core.Job{Number: 42, Kind: "rebase", State: core.JobFailed})
	m.jobs.Put(core.Job{Number: 43, Kind: "rebase", State: core.JobReadyReview})
	m.jobs.Put(core.Job{Number: 44, Kind: "rebase", State: core.JobPushed}) // terminal-ok: no attention

	if got := m.attentionCount(); got != 3 {
		t.Fatalf("attentionCount = %d, want 3", got)
	}
	out := strippedOut(m.render())
	if n := strings.Count(out, "●3"); n < 2 {
		t.Errorf("both tab labels should show ●3, got %d occurrences", n)
	}

	// Draining the attention-worthy jobs removes the badge entirely.
	m.jobs = &core.JobStore{Jobs: map[string]core.Job{}}
	if strings.Contains(strippedOut(m.render()), "●") {
		t.Errorf("an empty attention set must render no badge")
	}
}

// TestOverlaysReachableFromBothTabs: h (help), s (settings), and e (error) open their
// full-screen overlays from BOTH the Tracker tab and the Jobs (mux, LIST-focus) tab.
func TestOverlaysReachableFromBothTabs(t *testing.T) {
	cases := []struct {
		name  string
		key   tea.KeyPressMsg
		check func(Model) bool
	}{
		{"help", tea.KeyPressMsg{Code: 'h', Text: "h"}, func(m Model) bool { return m.helpOpen }},
		{"settings", tea.KeyPressMsg{Code: 's', Text: "s"}, func(m Model) bool { return m.settingsOpen }},
		{"error", tea.KeyPressMsg{Code: 'e', Text: "e"}, func(m Model) bool { return m.errOpen }},
	}
	for _, tab := range []int{tabTracker, tabJobs} {
		for _, c := range cases {
			a := styleApp(t, false)
			m := NewModel(a, 0, 600)
			m.width, m.height = 100, 40
			m.activeTab = tab
			m.muxTermFocus = false // Jobs tab in LIST focus
			nm, _ := m.Update(c.key)
			m = nm.(Model)
			if !c.check(m) {
				t.Errorf("tab %d: %s overlay should open on %q", tab, c.name, c.key.String())
			}
		}
	}
}

// TestTerminalFocusForwardsSwitchKeys: in mux TERMINAL focus a 1/2/tab keypress forwards
// to the PTY and does NOT switch tabs; the same keys DO switch from LIST focus. No real
// claude fires.
func TestTerminalFocusForwardsSwitchKeys(t *testing.T) {
	marker := t.TempDir()
	stub := fmt.Sprintf(`while IFS= read -r line; do printf '%%s\n' "$line" >> %q/"$PANOPTICON_SESSION_ID"; done`, marker)
	a, shim := seedMuxApp(t, stub)
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobNeedsInput, SessionID: "sess-37", Workspace: t.TempDir(), Question: "q"})

	m = openJobMux(t, m, 0)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	// Enter TERMINAL focus on the only session.
	m.muxSel = 0
	nm, _ := m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	if !m.muxTermFocus {
		t.Fatal("expected TERMINAL focus after enter")
	}

	// 1 / 2 / tab in TERMINAL focus must NOT switch tabs.
	for _, k := range []tea.KeyPressMsg{{Code: '1', Text: "1"}, {Code: '2', Text: "2"}, {Code: uv.KeyTab}} {
		nm, _ = m.Update(k)
		m = nm.(Model)
		if m.activeTab != tabJobs || !m.muxTermFocus {
			t.Fatalf("TERMINAL focus must not switch on %q (activeTab=%d term=%v)", k.String(), m.activeTab, m.muxTermFocus)
		}
	}
	// The forwarded printable digits reached the focused PTY (prove forwarding, not switching).
	nm, _ = m.Update(tea.KeyPressMsg{Code: uv.KeyEnter})
	m = nm.(Model)
	fm := filepath.Join(marker, fmt.Sprintf("sess-%d", m.muxSessions[0].num))
	waitUntil(t, "forwarded digits to reach the focused PTY", func() bool {
		b, err := os.ReadFile(fm)
		return err == nil && strings.Contains(string(b), "12")
	})

	// From LIST focus the SAME key switches tabs.
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'b', Mod: uv.ModCtrl}) // leader → LIST focus
	m = nm.(Model)
	if m.muxTermFocus {
		t.Fatal("ctrl+b should return to LIST focus")
	}
	nm, _ = m.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	m = nm.(Model)
	if m.activeTab != tabTracker {
		t.Fatalf("`1` from LIST focus should switch to Tracker, got activeTab=%d", m.activeTab)
	}

	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}
