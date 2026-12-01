package tui

import (
	"strings"
	"testing"

	"panopticon/internal/core"
)

// (the `key` rune-KeyMsg helper lives in settings_test.go, same package.)

// holdModel builds a watch model with a couple of SELF PRs and SELF row-focused.
func holdModel(t *testing.T) Model {
	t.Helper()
	a := begApp(t) // scratch PANOPTICON_DIR; io.Discard streams
	m := NewModel(a, 0, 600)
	m.width = 120
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 30, Title: "Feature A", URL: "https://gh/30", Review: "👀", Merge: "🟢"},
		{Number: 20, Title: "Feature B", URL: "https://gh/20", Review: "👀", Merge: "🟢"},
	}}
	return m
}

// TestHoldToggleContextSensitive asserts `h` toggles the hold on the focused SELF PR
// ONLY when the SELF panel is row-focused, persists it, and that `h` otherwise opens
// help — while `?` ALWAYS opens help (even while SELF is row-focused).
func TestHoldToggleContextSensitive(t *testing.T) {
	m := holdModel(t)

	// Not row-focused (SECTION focus): `h` opens help, no hold written.
	m.expanded = -1
	mi, _ := m.handleKey(key('h'))
	m = mi.(Model)
	if !m.helpOpen {
		t.Fatalf("h in SECTION focus should open help")
	}
	if len(m.holds.HeldSet()) != 0 {
		t.Fatalf("h in SECTION focus must not hold anything: %+v", m.holds.HeldSet())
	}
	m.helpOpen = false

	// SELF row-focused on row 0 (#30): `h` holds #30 and persists.
	m.expanded = secSelf
	m.rowCursor = 0
	mi, _ = m.handleKey(key('h'))
	m = mi.(Model)
	if m.helpOpen {
		t.Fatalf("h in SELF row-focus should NOT open help")
	}
	if !m.holds.IsHeld(30) {
		t.Fatalf("h should have held #30")
	}
	// Persisted: a fresh load from the same scratch dir sees the hold.
	if !m.app.LoadHolds().IsHeld(30) {
		t.Fatalf("hold #30 was not persisted to holds.json")
	}

	// `h` again unholds #30 (and persists the removal).
	mi, _ = m.handleKey(key('h'))
	m = mi.(Model)
	if m.holds.IsHeld(30) {
		t.Fatalf("second h should have UNheld #30")
	}
	if m.app.LoadHolds().IsHeld(30) {
		t.Fatalf("unhold #30 was not persisted")
	}

	// `?` opens help even while SELF is row-focused (help stays reachable).
	mi, _ = m.handleKey(key('?'))
	m = mi.(Model)
	if !m.helpOpen {
		t.Fatalf("? must ALWAYS open help, even in SELF row-focus")
	}
	if len(m.holds.HeldSet()) != 0 {
		t.Fatalf("? must not toggle a hold: %+v", m.holds.HeldSet())
	}
}

// TestHeldMarkerRendered asserts the ✋ marker shows for an explicitly-held PR AND for
// a draft PR, is absent from a normal PR, and that no SELF row overflows the budget.
func TestHeldMarkerRendered(t *testing.T) {
	m := holdModel(t)
	m.expanded = secSelf
	// #30 explicitly held; #20 is a draft (auto-held); add a third normal PR.
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 30, Title: "Held one", URL: "https://gh/30", Review: "👀", Merge: "🟢"},
		{Number: 20, Title: "Draft one", URL: "https://gh/20", Review: "👀", Merge: "🟢", Draft: true},
		{Number: 10, Title: "Normal one", URL: "https://gh/10", Review: "👀", Merge: "🟢"},
	}}
	m.holds.Toggle(30)

	_, body, _ := m.buildFrame()
	rowFor := func(title string) string {
		for _, ln := range body {
			if strings.Contains(escRe.ReplaceAllString(ln, ""), title) {
				return ln
			}
		}
		t.Fatalf("row for %q not found", title)
		return ""
	}
	if !strings.Contains(rowFor("Held one"), "✋") {
		t.Errorf("explicitly-held row should carry the ✋ marker")
	}
	if !strings.Contains(rowFor("Draft one"), "✋") {
		t.Errorf("draft row should carry the ✋ marker (auto-held)")
	}
	if strings.Contains(rowFor("Normal one"), "✋") {
		t.Errorf("normal row must NOT carry the ✋ marker")
	}
	// No SELF row overflows the content budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range body {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("SELF body line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}

// The job→SELF association band was retired in Phase 2 (association now lives in the PR
// status line above the emulator on the Jobs tab), so its highlight test is gone.
