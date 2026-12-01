package tui

import (
	"strings"
	"testing"
)

// indicatorLine returns the (SGR-stripped) scroll-indicator body row from a rendered
// View — the one that carries the scroll position ("rows N–M of T").
func indicatorLine(t *testing.T, out string) string {
	t.Helper()
	for _, ln := range strings.Split(strippedOut(out), "\n") {
		if strings.Contains(ln, "rows ") && strings.Contains(ln, " of ") {
			return ln
		}
	}
	t.Fatalf("scroll-indicator line not found in:\n%s", strippedOut(out))
	return ""
}

// hsqDiscoverable reports whether the help/settings/quit global hints are present in
// some form (full labels, or the abbreviated `s · h · q`) on the given line.
func hsqDiscoverable(line string) bool {
	hasS := strings.Contains(line, "s settings") || strings.Contains(line, "s · ")
	hasH := strings.Contains(line, "h help") || strings.Contains(line, "· h · ")
	hasQ := strings.Contains(line, "q quit") || strings.Contains(line, "· q")
	return hasS && hasH && hasQ
}

// TestScrollIndicatorRightJustifiesGlobals asserts the scroll-indicator line keeps the
// scroll position on the LEFT and right-justifies the global hints (help/settings/quit
// among them) on the same line, within budget.
func TestScrollIndicatorRightJustifiesGlobals(t *testing.T) {
	a := styleApp(t, false)
	m := tallModel(t, a, 100, 20, 12)
	out := m.render()
	ind := indicatorLine(t, out)

	// Scroll position on the left.
	if !strings.Contains(ind, "rows ") || !strings.Contains(ind, " of ") {
		t.Errorf("indicator must show the scroll position on the left: %q", ind)
	}
	// Global hints on the right, discoverable and after (right of) the position.
	if !hsqDiscoverable(ind) {
		t.Errorf("indicator must carry the help/settings/quit global hints: %q", ind)
	}
	posAt := strings.Index(ind, "rows ")
	qAt := strings.LastIndex(ind, "q ")
	if qAt <= posAt {
		t.Errorf("global hints must be right-justified AFTER the scroll position: %q", ind)
	}
	// The line stays within the usable budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	if w := visibleWidth(ind); w > budget {
		t.Errorf("indicator overflows budget %d (got %d): %q", budget, w, ind)
	}
	// The job-specific keys are NOT on the indicator line.
	if strings.Contains(ind, "a approve") {
		t.Errorf("job-specific keys must stay on the Jobs hint, not the indicator: %q", ind)
	}
}

// TestScrollIndicatorNarrowKeepsGlobals asserts that at a narrow width the indicator
// line still fits within budget and keeps h/s/q discoverable (abbreviated if needed).
func TestScrollIndicatorNarrowKeepsGlobals(t *testing.T) {
	a := styleApp(t, false)
	m := tallModel(t, a, 50, 20, 12)
	out := m.render()
	ind := indicatorLine(t, out)

	if !hsqDiscoverable(ind) {
		t.Errorf("narrow indicator must still keep h/s/q discoverable: %q", ind)
	}
	// No line may overflow the (narrow) budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range strings.Split(out, "\n") {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}
