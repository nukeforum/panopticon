package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// TestHelpOverlayToggleAndContent verifies `h` (and `?`) toggle a full-screen help
// modal that lists a representative set of key bindings + the glyph legend, and
// that `esc`/`h` dismiss it back to the dashboard. The overlay replaces the
// dashboard (SELF panel is not drawn underneath).
func TestHelpOverlayToggleAndContent(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	m.expanded = -1 // SECTION focus: `h` opens help (in SELF row-focus it would hold)

	// Dashboard first: no overlay title, and the always-on glyph legend is gone.
	base := m.render()
	if strings.Contains(base, "Key Bindings & Legend") {
		t.Fatalf("help overlay title leaked onto the dashboard")
	}

	// Open with 'h'.
	mm, _ := m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m = mm.(Model)
	if !m.helpOpen {
		t.Fatalf("'h' did not open the help overlay")
	}
	out := m.render()
	if !strings.Contains(out, "Key Bindings & Legend") {
		t.Errorf("overlay title missing: %q", out)
	}
	// The dashboard must NOT be painted underneath the modal (header status line +
	// Jobs panel are dashboard-only).
	if strings.Contains(out, "next tick in") || strings.Contains(out, "Jobs (auto-remediation)") {
		t.Errorf("dashboard should not be drawn while the help overlay is open")
	}
	// Representative bindings + glyph legend content (lowercase 'changes requested'
	// only appears in the legend, not the sample PR title).
	for _, want := range []string{
		"push", "beg", "quit", "checkbox", "focus the terminal",
		"changes requested", "awaiting review", "conflict",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help overlay missing %q", want)
		}
	}

	// Esc dismisses -> dashboard returns.
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = mm.(Model)
	if m.helpOpen {
		t.Fatalf("esc did not dismiss the help overlay")
	}
	if !strings.Contains(m.render(), "SELF PRs") {
		t.Errorf("dashboard did not return after dismissing help")
	}

	// '?' opens it; 'h' dismisses it.
	mm, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	m = mm.(Model)
	if !m.helpOpen {
		t.Fatalf("'?' did not open the help overlay")
	}
	mm, _ = m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m = mm.(Model)
	if m.helpOpen {
		t.Fatalf("'h' did not dismiss the help overlay")
	}
}

// TestHelpOverlayNoOverflow asserts the help modal never overflows the usable
// width (left gutter + content clamped to width-right) at a wide size and at
// narrow sizes, including PANOPTICON_PADDING=0. Color is forced on so SGR is
// present and must still be measured as zero-width.
func TestHelpOverlayNoOverflow(t *testing.T) {
	cases := []struct {
		name    string
		width   int
		padding string
	}{
		{"wide-100x40", 100, ""},
		{"narrow-60-nopad", 60, "0"},
		{"narrow-60", 60, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.padding != "" {
				t.Setenv("PANOPTICON_PADDING", tc.padding)
			}
			a := styleApp(t, true)
			m := sampleModel(t, a, tc.width)
			m.expanded = -1 // SECTION focus so `h` opens help (see context-sensitivity)
			mm, _ := m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
			m = mm.(Model)
			out := m.render()
			if !strings.Contains(out, "Key Bindings & Legend") {
				t.Fatalf("overlay not rendered at %s", tc.name)
			}
			_, right, _ := m.paddingSpec()
			budget := tc.width - right
			for _, ln := range strings.Split(out, "\n") {
				if w := visibleWidth(ln); w > budget {
					t.Errorf("overlay line overflows budget %d (got %d): %q", budget, w, ln)
				}
			}
		})
	}
}

// TestHelpOverlayScroll asserts the help modal is height-clipped and scrollable at
// a short terminal: the tall overlay does not paint every line at once, PgDn/End
// reveal the bottom (the glyph legend, which lives last), Home/PgUp return to the
// top (the panel title), and the offset clamps at both ends.
func TestHelpOverlayScroll(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	m.width, m.height = 100, 20 // short window so the overlay overflows
	m.expanded = -1             // SECTION focus so `h` opens help

	mm, _ := m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m = mm.(Model)
	if !m.helpOpen {
		t.Fatalf("'h' did not open the help overlay")
	}

	full, _, maxScroll := m.helpViewMetrics()
	if maxScroll <= 0 {
		t.Fatalf("expected the overlay to overflow height 20 (maxScroll=%d, lines=%d)", maxScroll, len(full))
	}

	// At the top: the panel title shows; the glyph legend (last content) is clipped off.
	top := strippedOut(m.render())
	if !strings.Contains(top, "Key Bindings & Legend") {
		t.Errorf("panel title should be visible at the top of the overlay")
	}
	if strings.Contains(top, "awaiting review") {
		t.Errorf("glyph legend should be clipped off at the top of a short overlay")
	}
	// The scroll indicator advertises there is more below.
	if !strings.Contains(top, "▼") {
		t.Errorf("expected a ▼ off-screen marker at the top of a scrollable overlay")
	}

	// End jumps to the bottom: the glyph legend becomes visible, the title scrolls off.
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = mm.(Model)
	if m.helpScroll != maxScroll {
		t.Fatalf("End should pin helpScroll to maxScroll %d, got %d", maxScroll, m.helpScroll)
	}
	bottom := strippedOut(m.render())
	if !strings.Contains(bottom, "awaiting review") {
		t.Errorf("glyph legend should be visible after scrolling to the bottom")
	}

	// End clamps — a further PgDn does not move past maxScroll.
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m = mm.(Model)
	if m.helpScroll != maxScroll {
		t.Errorf("helpScroll should clamp at maxScroll %d, got %d", maxScroll, m.helpScroll)
	}

	// Home returns to the top and clamps at 0.
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyHome})
	m = mm.(Model)
	if m.helpScroll != 0 {
		t.Fatalf("Home should reset helpScroll to 0, got %d", m.helpScroll)
	}
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m = mm.(Model)
	if m.helpScroll != 0 {
		t.Errorf("helpScroll should clamp at 0, got %d", m.helpScroll)
	}

	// Re-opening resets the offset to the top.
	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = mm.(Model)
	mm, _ = m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"}) // dismiss
	m = mm.(Model)
	mm, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"}) // reopen
	m = mm.(Model)
	if m.helpScroll != 0 {
		t.Errorf("reopening the overlay should reset helpScroll to 0, got %d", m.helpScroll)
	}
}

// TestFrameDecrowded asserts the de-crowding change: the always-on frame no
// longer carries the 5-line core.KeyBlock glyph legend, and a blank separator
// line sits between stacked panels (here: after the SELF panel, before the next).
func TestFrameDecrowded(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	out := m.render()

	// KeyBlock glyph legend is gone from the always-on frame (its content now
	// lives only in the `h` overlay).
	if strings.Contains(out, "marks ") {
		t.Errorf("dashboard frame still contains the KeyBlock 'marks ' line")
	}
	if strings.Contains(out, "closed/unmerged (dropped)") {
		t.Errorf("dashboard frame still contains KeyBlock legend content")
	}

	// A blank separator line sits between the SELF panel and the next panel.
	lines := strings.Split(out, "\n")
	stripped := func(s string) string { return escRe.ReplaceAllString(s, "") }
	selfTop := -1
	for i, ln := range lines {
		if strings.Contains(stripped(ln), "SELF PRs") {
			selfTop = i
			break
		}
	}
	if selfTop < 0 {
		t.Fatalf("SELF panel not found in frame")
	}
	selfBottom := -1
	for i := selfTop + 1; i < len(lines); i++ {
		if strings.Contains(stripped(lines[i]), "╰") {
			selfBottom = i
			break
		}
	}
	if selfBottom < 0 || selfBottom+2 >= len(lines) {
		t.Fatalf("SELF panel bottom border not found")
	}
	// A separator row is blank content behind the left gutter (only spaces).
	if strings.TrimSpace(stripped(lines[selfBottom+1])) != "" {
		t.Errorf("expected a blank separator after the SELF panel, got %q", lines[selfBottom+1])
	}
	// The next section follows the separator. Under the accordion it is a collapsed
	// one-liner (a ▸ disclosure) rather than another bordered panel.
	if !strings.Contains(stripped(lines[selfBottom+2]), "▸") {
		t.Errorf("expected the next (collapsed) section after the separator, got %q", lines[selfBottom+2])
	}
}

// TestHelpRowHangingIndent locks the fix for the jumbled key bindings: a long
// description word-wraps with a HANGING INDENT so continuation lines align under
// the description column, never falling back to column 0.
func TestHelpRowHangingIndent(t *testing.T) {
	const keyW, innerW = 11, 60
	rows := helpRow("enter / c",
		"attach and steer the selected job's live session which is a deliberately long description that must wrap across several lines",
		keyW, innerW)
	if len(rows) < 2 {
		t.Fatalf("expected the long description to wrap into multiple lines, got %d", len(rows))
	}
	if !strings.HasPrefix(rows[0], "  enter / c") {
		t.Errorf("first line should start with the padded key column, got %q", rows[0])
	}
	indent := strings.Repeat(" ", 2+keyW+1) // "  " + key column + " " = 14
	for i, ln := range rows[1:] {
		if !strings.HasPrefix(ln, indent) {
			t.Errorf("continuation line %d not hanging-indented under the description column: %q", i+1, ln)
		}
		if strings.TrimSpace(ln) == "" {
			t.Errorf("continuation line %d is blank", i+1)
		}
	}
	for _, ln := range rows {
		if visibleWidth(ln) > innerW {
			t.Errorf("help row line exceeds innerW %d (%d): %q", innerW, visibleWidth(ln), ln)
		}
	}
}
