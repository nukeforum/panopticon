package tui

import (
	"strconv"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// barCols returns the rune-column positions of the vertical separator │ in s, with
// SGR/OSC escapes stripped. Every rune up to and including the three interior
// separators is width-1 (ASCII checkbox/#/title cells), so a rune index equals the
// display column there — which is all this test compares.
func barCols(s string) []int {
	var c []int
	for i, r := range []rune(escRe.ReplaceAllString(s, "")) {
		if r == '│' {
			c = append(c, i)
		}
	}
	return c
}

// crossCols returns the rune-column positions of the rule crossing ┼ in s.
func crossCols(s string) []int {
	var c []int
	for i, r := range []rune(escRe.ReplaceAllString(s, "")) {
		if r == '┼' {
			c = append(c, i)
		}
	}
	return c
}

// TestSelfTableNoSeparators asserts the reverted SELF panel is space-separated: its
// header and data rows carry ONLY the two panel-border │ (no interior column
// separators), there is no ┼ header rule anywhere, nothing overflows the width
// budget, and a visible checkbox's beg-<n> zone still resolves after render.
func TestSelfTableNoSeparators(t *testing.T) {
	a := styleApp(t, false) // color off → plain box-drawing, no SGR to reason about
	m := NewModel(a, 0, 600)
	m.width = 100
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Table1: []core.Row{
			{Number: 41, Title: "SELF-ROW-A", URL: "https://gh/41", Review: "🔴", Merge: "💥"},
			{Number: 42, Title: "SELF-ROW-B", URL: "https://gh/42", Review: "✅", Merge: "🟢"},
		},
	}
	m.expanded = secSelf // expand SELF so its table renders
	out := m.render()
	lines := strings.Split(out, "\n")

	hdr := rowIndex(lines, "Title")
	if hdr < 0 {
		t.Fatalf("SELF column header not found")
	}
	rowA := lines[rowIndex(lines, "SELF-ROW-A")]
	rowB := lines[rowIndex(lines, "SELF-ROW-B")]

	// The first data row sits directly under the header — no rule row between them.
	if first := rowIndex(lines, "SELF-ROW-A"); first != hdr+1 {
		t.Errorf("expected the first SELF data row directly under the header (hdr %d, row %d)", hdr, first)
	}
	// Header + both data rows carry EXACTLY the two panel-border │ — no interior
	// column separators — and no ┼ rule crossing appears anywhere.
	for name, ln := range map[string]string{"header": lines[hdr], "rowA": rowA, "rowB": rowB} {
		if bars := barCols(ln); len(bars) != 2 {
			t.Errorf("%s should carry only the 2 panel-border │ (no interior separators), got %v", name, bars)
		}
	}
	for _, ln := range lines {
		if len(crossCols(ln)) != 0 {
			t.Errorf("no ┼ header rule should be drawn in the reverted SELF panel, got %q", ln)
		}
	}

	// Width safety: no rendered line exceeds the usable budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range lines {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}

	// Color OFF must emit zero SGR/CSI escapes.
	if strings.Contains(out, "\x1b[") {
		t.Errorf("SGR/CSI escape present despite PANOPTICON_COLOR=0")
	}

	// A visible checkbox's beg-<n> zone still resolves (clicks still hit-test).
	for _, r := range m.cached.Table1 {
		id := "beg-" + strconv.Itoa(r.Number)
		if z := waitZone(t, id); z.IsZero() {
			t.Errorf("%s zone must resolve after the boxed SELF render", id)
		}
	}
}

// TestListTableNoSeparators asserts the reverted 💬/🔁 list panels are space-separated:
// header and data rows carry only the two panel-border │ (no interior separator) and
// no ┼ rule sits above the first data row.
func TestListTableNoSeparators(t *testing.T) {
	a := styleApp(t, false)
	m := NewModel(a, 0, 600)
	m.width = 100
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Responses: []core.ListRow{
			{Number: 51, Title: "RESP-ROW-A", URL: "https://gh/51"},
			{Number: 52, Title: "RESP-ROW-B", URL: "https://gh/52"},
		},
	}
	m.expanded = secResp // expand the Responses list so its table renders
	lines := strings.Split(m.render(), "\n")

	aIdx := rowIndex(lines, "RESP-ROW-A")
	if aIdx < 2 {
		t.Fatalf("RESP-ROW-A not found (idx %d)", aIdx)
	}
	rowA := lines[aIdx]
	hdrLine := lines[aIdx-1] // header directly above the first data row (no rule between)

	if !strings.Contains(escRe.ReplaceAllString(hdrLine, ""), "Title") {
		t.Fatalf("expected the list column header directly above the first data row, got %q", hdrLine)
	}
	if len(crossCols(hdrLine)) != 0 {
		t.Errorf("no ┼ rule should sit above the responses list, got %q", hdrLine)
	}
	if bars := barCols(hdrLine); len(bars) != 2 {
		t.Errorf("list header should carry only the 2 panel-border │, got %v", bars)
	}
	if bars := barCols(rowA); len(bars) != 2 {
		t.Errorf("list data row should carry only the 2 panel-border │, got %v", bars)
	}
}
