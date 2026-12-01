package tui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// accordionModel wires a deterministic model with content in every section (SELF,
// 💬 responses, 🔁 commits, Jobs) so accordion navigation/rendering can be exercised.
func accordionModel(t *testing.T, color bool) Model {
	t.Helper()
	m := settingsModel(t, color)
	m.cached = core.RenderModel{
		GeneratedAt: "t",
		Table1: []core.Row{
			{Number: 41, Title: "SELF-ROW-A", URL: "https://gh/41", Review: "🔴", Merge: "💥"},
			{Number: 42, Title: "SELF-ROW-B", URL: "https://gh/42", Review: "✅", Merge: "🟢"},
		},
		Responses: []core.ListRow{{Number: 51, Title: "RESP-ROW-A", URL: "https://gh/51"}},
		Commits:   []core.ListRow{{Number: 61, Title: "COMMIT-ROW-A", URL: "https://gh/61"}},
	}
	m.jobs.Put(core.Job{Number: 71, Kind: "rebase", State: core.JobRunning, Summary: "x"})
	return m
}

// TestSectionNavExpandCollapse: from the all-collapsed state, ↓/↑ move secCursor
// (clamped); →/enter expands secCursor's section (ROW focus); ←/esc collapses back.
func TestSectionNavExpandCollapse(t *testing.T) {
	m := accordionModel(t, false)
	if m.expanded != -1 || m.rowFocus() {
		t.Fatalf("model must start in SECTION focus (expanded=-1), got expanded=%d", m.expanded)
	}

	step := func(m Model, k rune) Model { nm, _ := m.Update(special(k)); return nm.(Model) }

	// ↓ moves the section cursor; up at the top clamps at 0.
	m = step(m, tea.KeyDown)
	if m.secCursor != 1 {
		t.Errorf("↓ should move secCursor to 1, got %d", m.secCursor)
	}
	m = step(m, tea.KeyUp)
	m = step(m, tea.KeyUp) // already 0 → clamp
	if m.secCursor != 0 {
		t.Errorf("↑ past the top should clamp secCursor at 0, got %d", m.secCursor)
	}
	// ↓ past the end clamps at numSections-1.
	for i := 0; i < numSections+3; i++ {
		m = step(m, tea.KeyDown)
	}
	if m.secCursor != numSections-1 {
		t.Errorf("↓ past the end should clamp secCursor at %d, got %d", numSections-1, m.secCursor)
	}
	// ← / esc at section level are no-ops (never quit, never expand).
	m = step(m, tea.KeyLeft)
	m = step(m, tea.KeyEsc)
	if m.expanded != -1 {
		t.Errorf("←/esc at section level must not expand, expanded=%d", m.expanded)
	}

	// Move back to SELF and enter → expands it (ROW focus, cursor at row 0).
	for m.secCursor > 0 {
		m = step(m, tea.KeyUp)
	}
	m = step(m, tea.KeyEnter)
	if m.expanded != secSelf || !m.rowFocus() || m.rowCursor != 0 {
		t.Errorf("enter should expand SELF into ROW focus at row 0, got expanded=%d rowCursor=%d", m.expanded, m.rowCursor)
	}
	// esc collapses back, leaving the section cursor on the just-collapsed section.
	m = step(m, tea.KeyEsc)
	if m.expanded != -1 || m.secCursor != secSelf {
		t.Errorf("esc should collapse back to SECTION focus on SELF, got expanded=%d secCursor=%d", m.expanded, m.secCursor)
	}
}

// TestAccordionOnlyOneOpen: the row-focused (expanded) section is single-valued — moving
// row focus from one section to another leaves only the latter row-focused. (SELF stays
// shown regardless; TestSelfPinnedOpen covers that.)
func TestAccordionOnlyOneOpen(t *testing.T) {
	m := accordionModel(t, false)
	nm, _ := m.expandSection(secResp)
	m = nm.(Model)
	if m.expanded != secResp {
		t.Fatalf("expandSection(💬) should set expanded=💬, got %d", m.expanded)
	}
	m.rowCursor = 1 // move the cursor so we can prove the reset on the next expand
	nm, _ = m.expandSection(secCommits)
	m = nm.(Model)
	if m.expanded != secCommits {
		t.Errorf("expanding 🔁 must move row focus off 💬 (only one open), got expanded=%d", m.expanded)
	}
	if m.rowCursor != 0 {
		t.Errorf("expanding a section must reset rowCursor to 0, got %d", m.rowCursor)
	}
}

// TestSelfRowSpaceAndEnter: with SELF expanded, space toggles the beg flag on the
// focused PR (opening the channel prompt), and enter opens that PR's URL via the
// PANOPTICON_OPEN_CMD seam (never the real opener).
func TestSelfRowSpaceAndEnter(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "url.txt")
	opener := filepath.Join(bin, "opener.sh")
	if err := os.WriteFile(opener, []byte("#!/bin/bash\nprintf '%s' \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_OPEN_CMD", opener)

	m := accordionModel(t, false)
	nm, _ := m.expandSection(secSelf)
	m = nm.(Model)

	// space toggles the beg flag on the focused PR (#41) → opens the channel prompt.
	nm, _ = m.Update(key(' '))
	m = nm.(Model)
	if !m.begPromptOpen || m.begPromptFor != 41 {
		t.Fatalf("space should toggle beg on the focused PR #41 and open the prompt, got open=%v for=%d", m.begPromptOpen, m.begPromptFor)
	}
	// Close the prompt (Esc) so the base dashboard handles enter next.
	nm, _ = m.Update(special(tea.KeyEsc))
	m = nm.(Model)

	// enter opens the focused PR's URL via the seam.
	nm, cmd := m.Update(special(tea.KeyEnter))
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("enter on a SELF row must return a URL-open command")
	}
	if !strings.Contains(m.transientMsg, "opening #41") {
		t.Errorf("enter should post an opening transient, got %q", m.transientMsg)
	}
	cmd() // run the opener seam
	if b, _ := os.ReadFile(marker); string(b) != "https://gh/41" {
		t.Errorf("open seam did not receive the PR URL, marker=%q", string(b))
	}
}

// TestListRowEnterOpensURL: with 💬 expanded, enter opens the focused PR URL via the
// opener seam.
func TestListRowEnterOpensURL(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "url.txt")
	opener := filepath.Join(bin, "opener.sh")
	if err := os.WriteFile(opener, []byte("#!/bin/bash\nprintf '%s' \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_OPEN_CMD", opener)

	m := accordionModel(t, false)
	nm, _ := m.expandSection(secResp)
	m = nm.(Model)
	nm, cmd := m.Update(special(tea.KeyEnter))
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("enter on a 💬 row must return a URL-open command")
	}
	cmd()
	if b, _ := os.ReadFile(marker); string(b) != "https://gh/51" {
		t.Errorf("open seam did not receive the response PR URL, marker=%q", string(b))
	}
}

// TestUnseenBadgeLifecycle: a collapsed COLLAPSIBLE section shows "(N new)" for
// new/changed elements; expanding it resets the count to 0 (and shows no badge while
// expanded); a later collect that changes an element re-raises it while collapsed.
// Driven through collectDoneMsg (the real accrual path). SELF is pinned open, so it never
// badges — asserted separately here and in TestSelfPinnedOpen.
func TestUnseenBadgeLifecycle(t *testing.T) {
	m := settingsModel(t, false) // color off, scratch dir; SECTION focus (nothing expanded)
	mkRM := func(newRow bool) core.RenderModel {
		return core.RenderModel{GeneratedAt: "t",
			// A SELF row is present to prove SELF never badges regardless of newness.
			Table1: []core.Row{{Number: 41, Changed: true, Title: "self", URL: "u"}},
			Responses: []core.ListRow{
				{Number: 51, New: newRow, Title: "a", URL: "u"},
				{Number: 52, Title: "b", URL: "u"},
			},
		}
	}

	collect := func(m Model, rm core.RenderModel) Model {
		nm, _ := m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State)})
		return nm.(Model)
	}

	// Cycle 1: both 💬 rows are new → unseen = {51,52}; the collapsed 💬 line shows
	// "(2 new)". SELF (pinned open) shows NO badge even though its row is changed.
	m = collect(m, mkRM(false))
	if got := m.unseenCounts()[secResp]; got != 2 {
		t.Fatalf("first collect should mark both 💬 rows unseen, got %d", got)
	}
	if got := m.unseenCounts()[secSelf]; got != 0 {
		t.Fatalf("SELF must never accrue an unseen badge, got %d", got)
	}
	if !containsStripped(m.render(), "(2 new)") {
		t.Errorf("collapsed 💬 line should show the (2 new) badge:\n%s", strippedOut(m.render()))
	}

	// Expand 💬 → the badge resets to 0 and the expanded panel shows no badge.
	nm, _ := m.expandSection(secResp)
	m = nm.(Model)
	if got := m.unseenCounts()[secResp]; got != 0 {
		t.Fatalf("expanding 💬 should reset its unseen count to 0, got %d", got)
	}
	if strings.Contains(strippedOut(m.render()), " new)") {
		t.Errorf("an expanded section must show no unseen badge:\n%s", strippedOut(m.render()))
	}

	// A collect while 💬 is expanded (with #51 new) must NOT accumulate — the user is
	// looking at it.
	m = collect(m, mkRM(true))
	if got := m.unseenCounts()[secResp]; got != 0 {
		t.Errorf("an expanded section must not accumulate unseen items, got %d", got)
	}

	// Collapse, then a subsequent collect that flags #51 new re-raises just #51 (#52 is
	// already seen and unchanged).
	nm, _ = m.collapse()
	m = nm.(Model)
	m = collect(m, mkRM(true))
	if got := m.unseenCounts()[secResp]; got != 1 {
		t.Fatalf("a new element should re-raise the badge while collapsed, got %d", got)
	}
	if !containsStripped(m.render(), "(1 new)") {
		t.Errorf("collapsed 💬 line should show the (1 new) badge:\n%s", strippedOut(m.render()))
	}
}

// TestAccordionRenderingCollapsedAndExpanded: in SECTION focus, SELF (pinned open)
// renders as a ▾ bordered panel while the three collapsibles are ▸ one-liners; expanding
// SELF adds a "> " row cursor on rowCursor; the SELF checkbox zone resolves throughout.
func TestAccordionRenderingCollapsedAndExpanded(t *testing.T) {
	m := accordionModel(t, false)

	// SECTION focus: SELF is a ▾ bordered panel (never a ▸ bar); the other three are ▸
	// one-liners.
	out := strippedOut(m.render())
	if !strings.Contains(out, "▾ SELF PRs") {
		t.Errorf("SELF must render as a ▾ panel even in SECTION focus:\n%s", out)
	}
	if strings.Contains(out, "▸ SELF PRs") {
		t.Errorf("SELF must never render as a ▸ collapsed bar:\n%s", out)
	}
	for _, want := range []string{"▸ 💬 Responses", "▸ 🔁 Your review"} {
		if !strings.Contains(out, want) {
			t.Errorf("collapsed one-liner %q missing:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "╭") {
		t.Errorf("the pinned SELF panel should draw a bordered box:\n%s", out)
	}
	// SELF (pinned open, always visible) carries no unseen badge.
	if strings.Contains(out, "SELF PRs (") || strings.Contains(out, "SELF PRs  (") {
		t.Errorf("SELF must never show a (N new) badge:\n%s", out)
	}

	// Expand SELF: a ▾ disclosure, both rows, and a "> " row cursor on row 0 (#41) but
	// not on row 1 (#42).
	nm, _ := m.expandSection(secSelf)
	m = nm.(Model)
	lines := strings.Split(m.render(), "\n")
	if !containsStripped(m.render(), "▾ SELF PRs") {
		t.Errorf("expanded SELF should carry the ▾ disclosure in the title")
	}
	rowA := lines[rowIndex(lines, "SELF-ROW-A")]
	rowB := lines[rowIndex(lines, "SELF-ROW-B")]
	if !strings.Contains(escRe.ReplaceAllString(rowA, ""), "> ") {
		t.Errorf("row cursor '> ' must mark the focused SELF row (#41): %q", rowA)
	}
	if strings.Contains(escRe.ReplaceAllString(rowB, ""), "> ") {
		t.Errorf("the non-focused SELF row (#42) must NOT carry the row cursor: %q", rowB)
	}
	// The SELF checkbox zone still resolves when SELF is expanded (clicks hit-test).
	for _, r := range m.cached.Table1 {
		id := "beg-" + strconv.Itoa(r.Number)
		if z := waitZone(t, id); z.IsZero() {
			t.Errorf("%s zone must resolve while SELF is expanded", id)
		}
	}
}

// TestAccordionNoOverflow: no rendered line exceeds the usable budget in the collapsed
// state or with any single section expanded, at a wide width, a narrow width, and with
// PANOPTICON_PADDING=0. Color on (SGR must measure as zero-width).
func TestAccordionNoOverflow(t *testing.T) {
	cases := []struct {
		name    string
		width   int
		padding string
	}{
		{"wide-100", 100, ""},
		{"narrow-60-nopad", 60, "0"},
		{"narrow-64", 64, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.padding != "" {
				t.Setenv("PANOPTICON_PADDING", tc.padding)
			}
			base := accordionModel(t, true)
			base.width = tc.width
			// Flag a PR so a colored checkbox + zone marker sit inside the SELF panel.
			base.begs.Flags["41"] = core.BegFlag{Target: "#code-review"}
			for _, exp := range []int{-1, secSelf, secResp, secCommits} {
				m := base
				m.expanded = exp
				out := m.render()
				_, right, _ := m.paddingSpec()
				budget := tc.width - right
				for _, ln := range splitLines(out) {
					if w := visibleWidth(ln); w > budget {
						t.Errorf("expanded=%d: line overflows budget %d (got %d): %q", exp, budget, w, ln)
					}
				}
			}
		})
	}
}

// TestSelfPinnedOpen: SELF always shows its rows (never a ▸ bar) and carries no badge;
// moving off SELF and expanding a collapsible keeps SELF's rows visible; expanding a
// second collapsible closes the first but leaves SELF shown.
func TestSelfPinnedOpen(t *testing.T) {
	m := accordionModel(t, false)

	// Initial (SECTION focus): SELF rows are rendered as a panel — not a one-line bar.
	out := strippedOut(m.render())
	for _, want := range []string{"▾ SELF PRs", "SELF-ROW-A", "SELF-ROW-B"} {
		if !strings.Contains(out, want) {
			t.Errorf("SELF must render its rows in a panel from the start, missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "▸ SELF PRs") {
		t.Errorf("SELF must never render as a ▸ collapsed bar:\n%s", out)
	}
	if m.unseenCounts()[secSelf] != 0 {
		t.Errorf("SELF must carry no unseen badge, got %d", m.unseenCounts()[secSelf])
	}

	// Expand 💬 (a collapsible): SELF's rows stay visible alongside the 💬 rows.
	nm, _ := m.expandSection(secResp)
	m = nm.(Model)
	out = strippedOut(m.render())
	if !strings.Contains(out, "SELF-ROW-A") || !strings.Contains(out, "RESP-ROW-A") {
		t.Errorf("expanding 💬 must show BOTH SELF's rows and 💬's rows:\n%s", out)
	}

	// Expand 🔁: closes 💬 (its rows gone, now a bar) but SELF stays shown.
	nm, _ = m.expandSection(secCommits)
	m = nm.(Model)
	out = strippedOut(m.render())
	if strings.Contains(out, "RESP-ROW-A") {
		t.Errorf("expanding 🔁 must collapse 💬 back to a bar (its rows hidden):\n%s", out)
	}
	if !strings.Contains(out, "COMMIT-ROW-A") || !strings.Contains(out, "SELF-ROW-A") {
		t.Errorf("expanding 🔁 must show 🔁's rows and keep SELF's rows visible:\n%s", out)
	}
}

// TestNUniversalOpener: `n` in ROW focus opens the focused row's PR URL on every panel
// via the PANOPTICON_OPEN_CMD seam — SELF / 💬 / 🔁 use the row's URL; Jobs builds
// https://github.com/<repo>/pull/<n>; a beg job is a no-op with a note.
func TestNUniversalOpener(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "url.txt")
	opener := filepath.Join(bin, "opener.sh")
	if err := os.WriteFile(opener, []byte("#!/bin/bash\nprintf '%s' \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_OPEN_CMD", opener)

	openN := func(sec int) string {
		_ = os.Remove(marker)
		m := accordionModel(t, false)
		nm, _ := m.expandSection(sec)
		m = nm.(Model)
		nm2, cmd := m.Update(key('n'))
		_ = nm2
		if cmd == nil {
			return ""
		}
		cmd() // run the opener seam
		b, _ := os.ReadFile(marker)
		return string(b)
	}

	if got := openN(secSelf); got != "https://gh/41" {
		t.Errorf("n on the focused SELF row (#41) should open its URL, got %q", got)
	}
	if got := openN(secResp); got != "https://gh/51" {
		t.Errorf("n on the focused 💬 row (#51) should open its URL, got %q", got)
	}
	if got := openN(secCommits); got != "https://gh/61" {
		t.Errorf("n on the focused 🔁 row (#61) should open its URL, got %q", got)
	}
}

// TestPanelShortcutRow: the ROW-FOCUSED panel renders its context shortcuts on their own
// bottom row, right-justified flush at the panel's right border, carrying no global keys;
// a shown-but-not-focused SELF panel and the collapsed bars show no shortcut row.
func TestPanelShortcutRow(t *testing.T) {
	base := accordionModel(t, false)

	find := func(out, token string) (string, bool) {
		for _, ln := range strings.Split(strippedOut(out), "\n") {
			if strings.Contains(ln, token) {
				return ln, true
			}
		}
		return "", false
	}

	// Row-focused SELF: shortcut row present and right-justified.
	nm, _ := base.expandSection(secSelf)
	selfM := nm.(Model)
	selfOut := selfM.render()
	line, ok := find(selfOut, "space beg")
	if !ok {
		t.Fatalf("row-focused SELF must render its shortcut row:\n%s", strippedOut(selfOut))
	}
	if !strings.HasSuffix(line, "n/enter open │") {
		t.Errorf("SELF shortcut must be right-justified flush at the panel border, got %q", line)
	}
	for _, g := range []string{"s settings", "h help", "q quit", "r refresh", "B beg"} {
		if strings.Contains(line, g) {
			t.Errorf("global key %q must not appear on the panel shortcut row: %q", g, line)
		}
	}

	// Row-focused 💬: shortcut row present, right-justified.
	nm, _ = base.expandSection(secResp)
	respM := nm.(Model)
	respOut := respM.render()
	line, ok = find(respOut, "n/enter open")
	if !ok {
		t.Fatalf("row-focused 💬 must render its shortcut row:\n%s", strippedOut(respOut))
	}
	if !strings.HasSuffix(line, "n/enter open │") {
		t.Errorf("💬 shortcut must be right-justified flush at the panel border, got %q", line)
	}

	// With 💬 row-focused: SELF is shown but NOT focused → no SELF shortcut row.
	if _, ok := find(respOut, "space beg"); ok {
		t.Errorf("a shown-but-not-focused SELF panel must not render its shortcut row:\n%s", strippedOut(respOut))
	}

	// Width-safe: no line overflows the usable budget.
	_, right, _ := respM.paddingSpec()
	budget := respM.width - right
	for _, ln := range strings.Split(respOut, "\n") {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}
