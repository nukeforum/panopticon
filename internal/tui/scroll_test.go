package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// tallModel builds a deterministic dashboard whose scrollable body is far taller
// than the given window height, so the scroll math has a positive maxScroll. The
// first SELF PR carries a near-top marker and the (late) commits panel carries a
// near-bottom marker so windowing can be observed.
func tallModel(t *testing.T, a *core.App, width, height, selfRows int) Model {
	t.Helper()
	m := NewModel(a, 0, 600)
	m.width, m.height = width, height
	var t1 []core.Row
	for i := 1; i <= selfRows; i++ {
		t1 = append(t1, core.Row{
			Number: i, Title: fmt.Sprintf("Self PR number %d", i),
			URL: fmt.Sprintf("https://gh/%d", i), Review: "🔴", Merge: "💥",
		})
	}
	m.cached = core.RenderModel{
		GeneratedAt: "2026-08-14T00:00:00Z",
		Table1:      t1,
		Responses: []core.ListRow{
			{Number: 100, Title: "response row one", URL: "https://gh/100"},
			{Number: 101, Title: "response row two", URL: "https://gh/101"},
		},
		Commits: []core.ListRow{{Number: 200, Title: "COMMIT-MARKER-LATE", URL: "https://gh/200"}},
	}
	m.expanded = secSelf // expand SELF so its many rows form a tall (scrollable) body
	return m
}

// stripped renders out with all SGR/OSC escapes removed for content matching.
func strippedOut(out string) string { return escRe.ReplaceAllString(out, "") }

func containsLine(out, sub string) bool { return strings.Contains(strippedOut(out), sub) }

// isBlankInterior reports whether a panel row is a blank interior line — only the
// left/right border cells and spaces, no content.
func isBlankInterior(line string) bool {
	s := escRe.ReplaceAllString(line, "")
	return strings.Contains(s, "│") && strings.Trim(s, "│ ") == ""
}

func rowIndex(lines []string, sub string) int {
	for i, ln := range lines {
		if strings.Contains(escRe.ReplaceAllString(ln, ""), sub) {
			return i
		}
	}
	return -1
}

// TestInterRowSpacing asserts a blank interior line separates consecutive data rows
// in the SELF, 💬 Responses, and 🔁 Commits panels (the de-crowd), and that no blank
// is injected between a panel's column-header row and its first data row. Under the
// accordion only one section renders as a full panel at a time, so each section is
// expanded in turn and its own row pair is checked.
func TestInterRowSpacing(t *testing.T) {
	a := styleApp(t, false) // color off → plain borders, easy interior matching
	m := NewModel(a, 0, 600)
	m.width = 100
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Table1: []core.Row{
			{Number: 41, Title: "SELF-ROW-A", URL: "https://gh/41", Review: "🔴", Merge: "💥"},
			{Number: 42, Title: "SELF-ROW-B", URL: "https://gh/42", Review: "✅", Merge: "🟢"},
		},
		Responses: []core.ListRow{
			{Number: 51, Title: "RESP-ROW-A", URL: "https://gh/51"},
			{Number: 52, Title: "RESP-ROW-B", URL: "https://gh/52"},
		},
		Commits: []core.ListRow{
			{Number: 61, Title: "COMMIT-ROW-A", URL: "https://gh/61"},
			{Number: 62, Title: "COMMIT-ROW-B", URL: "https://gh/62"},
		},
	}

	for _, pair := range []struct {
		sec  int
		a, b string
	}{
		{secSelf, "SELF-ROW-A", "SELF-ROW-B"},
		{secResp, "RESP-ROW-A", "RESP-ROW-B"},
		{secCommits, "COMMIT-ROW-A", "COMMIT-ROW-B"},
	} {
		m.expanded = pair.sec
		allLines := strings.Split(m.render(), "\n")
		// SELF is pinned open (always rendered first), so scope the search to the
		// section's OWN panel — slice from its ▾ title so SELF's header/rows above a
		// collapsible don't shadow the section under test.
		base := rowIndex(allLines, "▾ "+sectionName(pair.sec))
		if base < 0 {
			t.Fatalf("panel title for section %d not found", pair.sec)
		}
		lines := allLines[base:]
		i1 := rowIndex(lines, pair.a)
		i2 := rowIndex(lines, pair.b)
		if i1 < 0 || i2 < 0 {
			t.Fatalf("rows %q/%q not both found (%d/%d)", pair.a, pair.b, i1, i2)
		}
		// SELF rows carry a second (worktree) line, so the blank separator sits one row
		// lower than for the single-line 💬/🔁 rows.
		blankAt := i1 + 1
		if pair.sec == secSelf {
			if !strings.Contains(escRe.ReplaceAllString(lines[i1+1], ""), "(no worktree)") {
				t.Errorf("expected the worktree line directly under %q, got %q", pair.a, lines[i1+1])
			}
			blankAt = i1 + 2
		}
		if i2 != blankAt+1 {
			t.Errorf("%q and %q are not separated by exactly one interior line (idx %d → %d)", pair.a, pair.b, i1, i2)
		}
		if !isBlankInterior(lines[blankAt]) {
			t.Errorf("expected a blank interior line between %q and %q, got %q", pair.a, pair.b, lines[blankAt])
		}
		// The first data row sits DIRECTLY under the column header — no header rule and
		// no de-crowd blank around the header block.
		hdr := rowIndex(lines, "Title")
		if hdr < 0 || i1 != hdr+1 {
			t.Errorf("expected the first data row directly under the header (hdr %d, row %d)", hdr, i1)
		}
		if strings.Contains(escRe.ReplaceAllString(lines[hdr+1], ""), "┼") {
			t.Errorf("panel must not contain a ┼ header rule, got %q", lines[hdr+1])
		}
	}
}

// TestSelfHeaderStatusLabelNotClamped is the regression for the SELF column header
// overshooting the panel interior by one column when the widest glyph cluster is
// narrower than the "Status" label (review + merge only = width 5). The header must
// render the full "Status" label, and no line may exceed the usable width.
func TestSelfHeaderStatusLabelNotClamped(t *testing.T) {
	a := styleApp(t, false) // color off → plain borders, easy matching
	m := NewModel(a, 0, 600)
	m.width = 100 // m.height left 0 → unclipped whole-frame render
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Table1: []core.Row{
			// Narrow right cluster: review + merge only (no flags/draft/job glyph) = 5
			// cols — one narrower than the 6-col "Status" label, the failing case.
			{Number: 41, Title: "narrow cluster PR", URL: "https://gh/41", Review: "✉️", Merge: "🟢"},
		},
	}
	m.expanded = secSelf // expand SELF so the column header + rows render
	out := m.render()

	if !containsLine(out, "Status") {
		t.Errorf("SELF column header must show the full \"Status\" label (was clamped):\n%s", strippedOut(out))
	}
	_, right, _ := m.paddingSpec()
	for _, ln := range strings.Split(out, "\n") {
		if w := visibleWidth(ln); w > m.width-right {
			t.Errorf("line overflows usable width %d (got %d): %q", m.width-right, w, ln)
		}
	}
}

// TestScrollKeysClampAndPaging asserts PgDn increases scroll by a page, PgUp
// decreases, Home jumps to 0, End jumps to maxScroll, and all stay within
// [0, maxScroll].
func TestScrollKeysClampAndPaging(t *testing.T) {
	a := styleApp(t, false)
	m := tallModel(t, a, 100, 20, 12)

	_, page, maxScroll := m.scrollMetrics()
	if page <= 0 || maxScroll <= page {
		t.Fatalf("test needs a tall body: page=%d maxScroll=%d", page, maxScroll)
	}

	pg := func(m Model, kt rune) Model {
		nm, _ := m.Update(tea.KeyPressMsg{Code: kt})
		return nm.(Model)
	}

	m = pg(m, tea.KeyPgDown)
	if m.scroll != page {
		t.Errorf("PgDn should scroll one page: want %d, got %d", page, m.scroll)
	}
	m = pg(m, tea.KeyPgDown)
	m = pg(m, tea.KeyPgDown)
	if m.scroll != maxScroll {
		t.Errorf("PgDn past the end should clamp to maxScroll %d, got %d", maxScroll, m.scroll)
	}
	m = pg(m, tea.KeyPgUp)
	if m.scroll != maxScroll-page {
		t.Errorf("PgUp should scroll back one page: want %d, got %d", maxScroll-page, m.scroll)
	}
	m = pg(m, tea.KeyHome)
	if m.scroll != 0 {
		t.Errorf("Home should jump to 0, got %d", m.scroll)
	}
	m = pg(m, tea.KeyPgUp)
	if m.scroll != 0 {
		t.Errorf("PgUp at the top should stay clamped at 0, got %d", m.scroll)
	}
	m = pg(m, tea.KeyEnd)
	if m.scroll != maxScroll {
		t.Errorf("End should jump to maxScroll %d, got %d", maxScroll, m.scroll)
	}
}

// TestScrollShrinkingBodyReclamps asserts that when the body shrinks (fewer PRs) a
// scroll offset parked at the old end is re-clamped to the new, smaller maxScroll.
func TestScrollShrinkingBodyReclamps(t *testing.T) {
	a := styleApp(t, false)
	m := tallModel(t, a, 100, 20, 12)
	_, _, bigMax := m.scrollMetrics()
	m.scroll = bigMax
	if bigMax == 0 {
		t.Fatalf("precondition: tall body must have a positive maxScroll")
	}

	// Shrink the body: two SELF rows, no notify lists.
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Table1: []core.Row{
			{Number: 1, Title: "only one", URL: "https://gh/1", Review: "✅", Merge: "🟢"},
			{Number: 2, Title: "and two", URL: "https://gh/2", Review: "✅", Merge: "🟢"},
		},
	}
	_, _, smallMax := m.scrollMetrics()
	if smallMax >= bigMax {
		t.Fatalf("shrunk body should have a smaller maxScroll (big=%d small=%d)", bigMax, smallMax)
	}
	m2 := m.clampScroll()
	if m2.scroll != smallMax {
		t.Errorf("shrinking body should re-clamp scroll to new maxScroll %d, got %d", smallMax, m2.scroll)
	}
}

// TestMouseWheelScroll asserts the mouse wheel PAGE-scrolls the body (exactly like
// PgDn/PgUp — a full bodyViewH per event) and never moves a cursor, matching the
// bubbletea v1.3.10 wheel event shape (Button == MouseButtonWheelUp/Down, Action ==
// MouseActionPress).
func TestMouseWheelScroll(t *testing.T) {
	a := styleApp(t, false)
	m := tallModel(t, a, 100, 20, 12)

	_, page, maxScroll := m.scrollMetrics()
	if page <= 0 || maxScroll <= page {
		t.Fatalf("test needs a tall body: page=%d maxScroll=%d", page, maxScroll)
	}
	secCursor0, rowCursor0 := m.secCursor, m.rowCursor

	down := tea.MouseWheelMsg{Button: tea.MouseWheelDown}
	up := tea.MouseWheelMsg{Button: tea.MouseWheelUp}

	nm, _ := m.Update(down)
	m = nm.(Model)
	if m.scroll != page {
		t.Errorf("wheel down should scroll one full page (%d), got %d", page, m.scroll)
	}
	// The wheel must NOT move any cursor.
	if m.secCursor != secCursor0 || m.rowCursor != rowCursor0 {
		t.Errorf("wheel must not move a cursor (sec %d→%d, row %d→%d)", secCursor0, m.secCursor, rowCursor0, m.rowCursor)
	}
	nm, _ = m.Update(down)
	m = nm.(Model)
	nm, _ = m.Update(down)
	m = nm.(Model)
	if m.scroll != maxScroll {
		t.Errorf("wheel down past the end should clamp to maxScroll %d, got %d", maxScroll, m.scroll)
	}
	nm, _ = m.Update(up)
	m = nm.(Model)
	if m.scroll != maxScroll-page {
		t.Errorf("wheel up should scroll back one page: want %d, got %d", maxScroll-page, m.scroll)
	}
	// Wheel up past the top clamps at 0.
	for i := 0; i < 5; i++ {
		nm, _ = m.Update(up)
		m = nm.(Model)
	}
	if m.scroll != 0 {
		t.Errorf("wheel up past the top should clamp at 0, got %d", m.scroll)
	}
}

// TestScrollWindowingFitsHeightAndRevealsRows asserts that with a tall body and a
// small height: the rendered frame fits within the window height, the 2 pinned
// header lines sit at the very top, a near-top body row is visible while a near-
// bottom row is hidden at scroll 0, and scrolling to the end reveals that bottom row.
func TestScrollWindowingFitsHeightAndRevealsRows(t *testing.T) {
	a := styleApp(t, false)
	const width, height = 100, 20
	m := tallModel(t, a, width, height, 12)

	// Scroll 0: fits height, header pinned at top, near-top visible, bottom hidden.
	out := m.render()
	lines := strings.Split(out, "\n")
	// View ends with a trailing "\n" → last element is empty; the real rows precede it.
	rowCount := len(lines) - 1
	if rowCount > height {
		t.Errorf("rendered frame (%d rows) must fit within window height %d", rowCount, height)
	}
	// vpad=1 (default) blank row first, then the pinned tab bar, then the title line,
	// then the status line.
	if !strings.Contains(strippedOut(lines[1]), "Tracker") {
		t.Errorf("pinned tab bar not at the top: %q", lines[1])
	}
	if !strings.Contains(strippedOut(lines[2]), "PANOPTICON") {
		t.Errorf("pinned header title not second: %q", lines[2])
	}
	if !strings.Contains(strippedOut(lines[3]), "updated") {
		t.Errorf("pinned header status line not third: %q", lines[3])
	}
	if !containsLine(out, "Self PR number 1 ") {
		t.Errorf("near-top SELF row should be visible at scroll 0")
	}
	if containsLine(out, "Self PR number 12") {
		t.Errorf("near-bottom SELF row should be hidden at scroll 0")
	}
	// Indicator advertises more-below.
	if !containsLine(out, "▼") {
		t.Errorf("scroll indicator should show a more-below affordance at scroll 0")
	}

	// End: the near-bottom row is revealed, near-top row is now hidden.
	nm, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = nm.(Model)
	out2 := m.render()
	if !containsLine(out2, "Self PR number 12") {
		t.Errorf("End should reveal the near-bottom SELF row")
	}
	if !containsLine(out2, "▲") {
		t.Errorf("scroll indicator should show a more-above affordance at the end")
	}
	// Header is STILL pinned at the top after scrolling (tab bar first, then the title).
	lines2 := strings.Split(out2, "\n")
	if !strings.Contains(strippedOut(lines2[1]), "Tracker") {
		t.Errorf("tab bar must stay pinned at the top after scrolling: %q", lines2[1])
	}
	if !strings.Contains(strippedOut(lines2[2]), "PANOPTICON") {
		t.Errorf("header must stay pinned at the top after scrolling: %q", lines2[2])
	}
	if (len(lines2) - 1) > height {
		t.Errorf("scrolled frame (%d rows) must still fit height %d", len(lines2)-1, height)
	}
}

// TestAutoFollowSelectionScrolls asserts that moving the row selection below the fold in
// a tall (expanded) collapsible auto-scrolls the body so the selected row is brought into
// view. (The Jobs accordion was retired in Phase 2; the 💬 Responses panel exercises the
// same section-agnostic auto-follow.)
func TestAutoFollowSelectionScrolls(t *testing.T) {
	a := styleApp(t, false)
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 20
	resp := make([]core.ListRow, 0, 12)
	for i := 1; i <= 12; i++ {
		resp = append(resp, core.ListRow{Number: i, Title: fmt.Sprintf("RESPROW-%02d", i), URL: "u"})
	}
	m.cached = core.RenderModel{GeneratedAt: "t", Responses: resp}
	m.expanded, m.rowCursor = secResp, 0 // ROW focus on the (tall) 💬 panel

	rows := m.cached.Responses
	// Track the last (bottom) row by its unique title (RESPROW-12 does not collide).
	lastMark := "RESPROW-12"

	// At the top the last row is below the fold.
	if containsLine(m.render(), lastMark) {
		t.Fatalf("precondition: last row %q should start below the fold", lastMark)
	}

	// Move the row cursor to the last row (auto-follow scrolls it into view).
	for i := 0; i < len(rows)-1; i++ {
		nm, _ := m.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
		m = nm.(Model)
	}
	if m.rowCursor != len(rows)-1 {
		t.Fatalf("row cursor should be on the last row, got %d", m.rowCursor)
	}
	if m.scroll == 0 {
		t.Errorf("auto-follow should have scrolled the body (scroll still 0)")
	}
	if !containsLine(m.render(), lastMark) {
		t.Errorf("focused last row %q must be visible after auto-follow", lastMark)
	}
}

// TestScrollWindowNoOverflow asserts that with the body windowed (height set) and
// the scroll indicator rendered, no line exceeds the usable width — at a wide size,
// a narrow size, and with PANOPTICON_PADDING=0. Scroll is parked mid-body so both
// ▲ and ▼ affordances are present.
func TestScrollWindowNoOverflow(t *testing.T) {
	cases := []struct {
		name    string
		width   int
		padding string
	}{
		{"wide-120", 120, ""},
		{"narrow-60-nopad", 60, "0"},
		{"narrow-64", 64, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.padding != "" {
				t.Setenv("PANOPTICON_PADDING", tc.padding)
			}
			a := styleApp(t, true) // color on → SGR present, must measure as zero-width
			m := tallModel(t, a, tc.width, 18, 12)
			_, _, maxScroll := m.scrollMetrics()
			m.scroll = maxScroll / 2 // mid-body: both ▲ and ▼ show
			out := m.render()
			if !containsLine(out, "▲") || !containsLine(out, "▼") {
				t.Fatalf("mid-body scroll should show both affordances")
			}
			_, right, _ := m.paddingSpec()
			budget := tc.width - right
			for _, ln := range strings.Split(out, "\n") {
				if w := visibleWidth(ln); w > budget {
					t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
				}
			}
		})
	}
}

// TestZoneResolvesAfterScroll asserts a visible SELF checkbox's beg-<n> zone still
// hit-tests after a SCROLLED render (windowing runs before zone.Scan, so visible
// marks resolve; off-screen ones are simply not emitted).
func TestZoneResolvesAfterScroll(t *testing.T) {
	a := styleApp(t, true) // color on — same path production uses
	m := tallModel(t, a, 100, 20, 12)
	m.scroll = 2 // scroll a couple rows: PR #1 becomes the first visible SELF row

	_ = m.render() // registers zones via zone.Scan on the windowed output

	// PR #1's row is at the top of the visible window, so its checkbox zone resolves.
	if z := waitZone(t, "beg-1"); z.IsZero() {
		t.Errorf("visible checkbox zone beg-1 must resolve after a scrolled render")
	}
}
