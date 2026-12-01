package tui

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/teatest/v2"

	"panopticon/internal/core"
)

const tuiFacts = `{"generatedAt":"2026-08-13T00:00:00Z","prs":[
  {"number":11,"authoredByMe":true,"title":"Draft feature","url":"https://gh/11","isDraft":true,"rd":"","ms":"CLEAN","c":1,"r":1,"lastReview":null,"fails":[],"stale":false,"myLastActivityAt":"2026-08-01T00:00:00Z","latestOthersActivityAt":"2026-08-02T00:00:00Z","waitingFeedback":true},
  {"number":22,"authoredByMe":false,"title":"Someone elses PR","url":"https://gh/22","myLastActivityAt":"2026-08-01T00:00:00Z","lastCommitAt":"2026-08-03T00:00:00Z"}
],"notifications":[]}`

func setupTUIApp(t *testing.T, color, links string) *core.App {
	t.Helper()
	dir := t.TempDir()
	factsFile := filepath.Join(dir, "facts.json")
	if err := os.WriteFile(factsFile, []byte(tuiFacts), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_COLOR", color)
	t.Setenv("PANOPTICON_HYPERLINKS", links)
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+factsFile)

	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	a.Out = io.Discard
	a.Err = io.Discard
	return a
}

func runOnce(t *testing.T, a *core.App) string {
	t.Helper()
	m := NewModel(a, 1, 600) // --once
	m.expanded = secSelf     // expand the SELF accordion so its rows (glyphs/links) render
	// Pin ANSI-256 so the program renderer preserves color/hyperlink escapes end-to-end
	// (mirrors RunWatch; the teatest output buffer is non-TTY, which v2 would otherwise
	// treat as a no-color profile and strip all SGR/OSC).
	tm := teatest.NewTestModel(t, m, teatest.WithInitialTermSize(120, 50),
		teatest.WithProgramOptions(tea.WithColorProfile(colorprofile.ANSI256)))
	tm.WaitFinished(t, teatest.WithFinalTimeout(10*time.Second))
	b, err := io.ReadAll(tm.FinalOutput(t))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// expandSectionTM drives a running teatest program from the all-collapsed SECTION
// focus into ROW focus on section idx: idx ↓ presses move the section cursor, then
// enter expands it. (Cursor movement is content-independent, so this works before any
// rows exist.)
func expandSectionTM(tm *teatest.TestModel, idx int) {
	for i := 0; i < idx; i++ {
		tm.Send(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	tm.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
}

func TestWatchViewForcedColorAndLinks(t *testing.T) {
	a := setupTUIApp(t, "1", "1") // force color + hyperlinks on
	out := runOnce(t, a)

	if !strings.Contains(out, "SELF PRs") {
		t.Errorf("frame missing SELF table: %q", out)
	}
	if !strings.Contains(out, "📝") {
		t.Errorf("draft glyph missing: %q", out)
	}
	if !strings.Contains(out, "✉️") {
		t.Errorf("waiting-feedback glyph (✉️) missing: %q", out)
	}
	// The glyph legend text ("waiting feedback", etc.) now lives in the `h` help
	// overlay, not the always-on frame — TestHelpOverlayToggleAndContent covers it.
	if strings.Contains(out, "no decision yet") {
		t.Errorf("stale ⚪ 'no decision yet' legend should be gone: %q", out)
	}
	// End-to-end color: forced color must survive the program render pipeline as ANSI
	// SGR. We assert a 256-color panel escape (the SELF blue) rather than the whole-line
	// bright-green: bubbletea v2's cell renderer re-encodes color PER CELL, and the
	// changed-row green (a whole-line \x1b[92m wrap containing inner resets) does not
	// survive as a literal opening escape the way v1's passthrough renderer preserved it.
	// The byte-exact changed-row green (\x1b[92m) is asserted at the content layer in
	// TestWatchViewNoOverflowAtNarrowWidth (on m.render()).
	if !strings.Contains(out, "\x1b[38;5;39m") {
		t.Errorf("forced color did not survive the render pipeline (no ANSI-256 SGR)")
	}
	if !strings.Contains(out, "\x1b]8;;") {
		t.Errorf("OSC 8 hyperlink escape absent")
	}
	// The 💬/🔁 sections are collapsed accordion one-liners here (SELF is the expanded
	// panel), so their section titles are present even though their rows are not drawn.
	if !strings.Contains(out, "💬 Responses to your comments") {
		t.Errorf("responses section missing")
	}
	if !strings.Contains(out, "🔁 Your review may be addressed") {
		t.Errorf("commits section missing")
	}
	// Header content
	for _, want := range []string{"repo acme/widgets", "@tester", "interval 600s", "next tick"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q", want)
		}
	}
	// The expanded SELF panel renders its row title (#+title, no timestamp column — the
	// ListRow/Row types have no timestamp field). The collapsed Commits section does not
	// draw its rows, so "Someone elses PR" is deliberately not asserted here.
	if !strings.Contains(out, "Draft feature") {
		t.Errorf("SELF row title missing: %q", out)
	}
}

func TestWatchViewGatingOffIsClean(t *testing.T) {
	a := setupTUIApp(t, "0", "0") // color + hyperlinks hard-disabled
	out := runOnce(t, a)
	if strings.Contains(out, "\x1b[92m") {
		t.Errorf("green SGR present despite PANOPTICON_COLOR=0")
	}
	if strings.Contains(out, "\x1b]8;;") {
		t.Errorf("OSC 8 present despite PANOPTICON_HYPERLINKS=0")
	}
	// content still renders
	if !strings.Contains(out, "Draft feature") {
		t.Errorf("frame content missing: %q", out)
	}
}

// ---- force refresh (`r`) ----------------------------------------------------

// installGhShimTUI drops a `gh` backstop on PATH (exit 97 + marker). Because the
// refresh drives Gather through PANOPTICON_COLLECT_CMD (set by setupTUIApp), gh is
// bypassed entirely — the marker proves no real gh fired during the refresh.
func installGhShimTUI(t *testing.T) (marker string) {
	t.Helper()
	bin := t.TempDir()
	marker = filepath.Join(bin, "gh-fired")
	sh := "#!/bin/bash\necho fired > " + marker + "\nexit 97\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return marker
}

// TestForceRefreshRegathersAndResetsCountdown asserts `r` in the base dashboard
// state returns the same collect command the countdown fires at zero, resets the
// countdown to a full interval, marks a collect in flight, and drives the gather
// through the stub (no real gh).
func TestForceRefreshRegathersAndResetsCountdown(t *testing.T) {
	a := setupTUIApp(t, "0", "0") // sets PANOPTICON_COLLECT_CMD = cat facts.json
	ghMarker := installGhShimTUI(t)

	m := NewModel(a, 0, 600)
	m.width = 100
	m.collecting = false // simulate the idle state after the initial collect landed
	m.countdown = 123    // a decremented countdown that `r` must reset to the interval

	nm, cmd := m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("r must return a collect command")
	}
	if m.countdown != 600 {
		t.Errorf("r must reset the countdown to the interval 600, got %d", m.countdown)
	}
	if !m.collecting {
		t.Errorf("r must mark a collect in flight (guards double-fire)")
	}
	if !strings.Contains(m.transientMsg, "refresh") {
		t.Errorf("r should set a transient refresh message, got %q", m.transientMsg)
	}

	// Run the returned command: it must yield a collectDoneMsg produced via the stub.
	msg := cmd()
	dm, ok := msg.(collectDoneMsg)
	if !ok {
		t.Fatalf("the refresh command must yield a collectDoneMsg, got %T", msg)
	}
	if dm.err != nil {
		t.Errorf("collect via the stub should not error: %v", dm.err)
	}
	if _, err := os.Stat(ghMarker); err == nil {
		t.Errorf("real gh fired during refresh (the collect-cmd stub seam was bypassed)")
	}

	// A second r WHILE the collect is in flight must not double-fire.
	nm2, cmd2 := m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	if cmd2 != nil {
		t.Errorf("r while collecting must not dispatch a second collect")
	}
	if nm2.(Model).countdown != 600 {
		t.Errorf("the guarded r must leave the countdown untouched")
	}
}

// TestForceRefreshInertInOverlay asserts `r` is not a refresh while an overlay is
// open — the overlay (here, help) handles/swallows it, no collect is issued, and the
// countdown is untouched.
func TestForceRefreshInertInOverlay(t *testing.T) {
	a := setupTUIApp(t, "0", "0")
	m := NewModel(a, 0, 600)
	m.width = 100
	m.collecting = false
	m.countdown = 42
	m.helpOpen = true

	nm, cmd := m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	m = nm.(Model)
	if cmd != nil {
		t.Errorf("r inside the help overlay must not trigger a refresh")
	}
	if m.countdown != 42 {
		t.Errorf("r inside an overlay must not reset the countdown, got %d", m.countdown)
	}
	if m.collecting {
		t.Errorf("r inside an overlay must not start a collect")
	}
	if !m.helpOpen {
		t.Errorf("r inside the help overlay should be swallowed by the overlay, still open")
	}
}

// ---- top-edge padding: the top vpad blank row is never eaten ----------------

// TestTopPaddingReservesSpareRow is the regression for the off-by-one that let the
// alt-screen + trailing "\n" scroll the frame up by one row and eat the top margin.
// With a set height and a tall body, the first rendered row is a blank padding line
// and the total rendered line count stays at height-1 (a spare row is reserved, so
// no bottom-row scroll-off either).
func TestTopPaddingReservesSpareRow(t *testing.T) {
	a := styleApp(t, false)
	const width, height = 100, 20
	m := tallModel(t, a, width, height, 12)

	out := m.render()
	lines := strings.Split(out, "\n")

	// The View string ends with a trailing "\n" → the final split element is empty.
	rowCount := len(lines) - 1

	// Regression: the very first rendered row is blank top padding (vpad=1 default).
	if visibleWidth(lines[0]) != 0 {
		t.Errorf("first rendered row must be blank top padding, got %q", lines[0])
	}
	// The reserved spare row keeps the frame within height-1 (no top-eating scroll,
	// and no bottom-row scroll-off).
	if rowCount > height-1 {
		t.Errorf("rendered frame (%d rows) must stay within height-1 (%d) to keep the top margin", rowCount, height-1)
	}
	// With a body taller than the window the frame fills exactly to the reserved
	// spare row — proving the top blank row is present AND the body still windows.
	if rowCount != height-1 {
		t.Errorf("tall body should fill to exactly height-1 (%d), got %d", height-1, rowCount)
	}
	// The second row is the pinned tab bar (first pinned header line) — exactly one blank
	// row above it — and the title sits on the third row.
	if !strings.Contains(strippedOut(lines[1]), "Tracker") {
		t.Errorf("the pinned tab bar must sit directly under the single top padding row, got %q", lines[1])
	}
	if !strings.Contains(strippedOut(lines[2]), "PANOPTICON") {
		t.Errorf("the title must sit directly under the tab bar, got %q", lines[2])
	}
}

// ---- Jobs section + `a` approve (delegated push via resume) -----------------

// seedJobApp sets up a watch Model app with empty facts (no re-dispatch) and a
// stub session; the job is seeded directly. No git, no clone.
func seedJobApp(t *testing.T, fixCmd string) *core.App {
	t.Helper()
	dir := t.TempDir()
	factsFile := filepath.Join(dir, "facts.json")
	_ = os.WriteFile(factsFile, []byte(`{"generatedAt":"2026-08-13T00:00:00Z","prs":[]}`), 0o644)
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_AUTOFIX", "confirm")
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+factsFile)
	if fixCmd != "" {
		t.Setenv("PANOPTICON_FIX_CMD", fixCmd)
	}
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	a.Out, a.Err = io.Discard, io.Discard
	return a
}

// The Jobs-accordion UI (approve `a`, chat `c`, view `v`, CI-glyph rendering) was retired
// in Phase 2 — jobs are interactive muxed sessions on the Jobs tab now. The underlying
// approve/chat/latch machinery stays in-tree (Phase 3) and is covered by the core tests.

// ---- outer padding + no right-edge overflow (Fix 2 + 3) --------------------

func TestOuterPaddingAndNoOverflow(t *testing.T) {
	const width = 72
	const left, right = 2, 2

	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_COLOR", "1")      // force green on
	t.Setenv("PANOPTICON_HYPERLINKS", "1") // force OSC 8 on

	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"

	// A SELF PR with a long title + failing CI (wide ❌ Status cluster), changed
	// (isNew) so the row is bright-green and OSC 8-linked.
	facts := core.Facts{PRs: []core.PRFact{{
		Number: 37, AuthoredByMe: true, MS: "CLEAN", RD: "CHANGES_REQUESTED",
		URL:   "https://gh/37",
		Title: "A fairly long pull request title that would previously overflow the right edge",
		Fails: []string{"unit-tests"},
	}}}
	rm := core.Derive(facts, core.PriorState{}, nil)

	// Build the model directly (deterministic — no async collect / renderer noise).
	m := NewModel(a, 0, 600)
	m.width = width
	m.cached = rm
	m.jobs.Put(core.Job{Number: 37, Kind: "ci", State: core.JobFailed, Error: "could not resolve"}) // inline "⚠ failed"
	m.expanded = secSelf                                                                            // expand SELF so the row (+ inline job tag) renders

	out := m.render()

	if !strings.Contains(out, "\x1b[92m") {
		t.Errorf("bright-green changed row missing under padding")
	}
	if !strings.Contains(out, "\x1b]8;;") {
		t.Errorf("OSC 8 link missing under padding")
	}
	if !strings.Contains(out, "⚠ failed") {
		t.Errorf("inline job flag not rendered")
	}

	// View ends with a trailing "\n", so Split yields a final empty element.
	lines := strings.Split(out, "\n")

	// Outer padding: blank top row and a blank bottom-pad row (before the trailing).
	if len(lines) < 4 || visibleWidth(lines[0]) != 0 || visibleWidth(lines[len(lines)-2]) != 0 {
		t.Errorf("expected blank top+bottom padding rows (top=%q botpad=%q)", lines[0], lines[len(lines)-2])
	}
	// Left gutter on content: the SELF panel's titled top border sits behind the
	// left gutter (the section is now a bordered, titled panel).
	sawGutter := false
	for _, ln := range lines {
		stripped := escRe.ReplaceAllString(ln, "")
		if strings.HasPrefix(stripped, strings.Repeat(" ", left)+"╭") && strings.Contains(stripped, "SELF PRs") {
			sawGutter = true
		}
	}
	if !sawGutter {
		t.Errorf("SELF PRs panel border lacks the left gutter")
	}
	// No rendered line's display width exceeds the usable width (cols - right).
	budget := width - right
	for _, ln := range lines {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows usable width %d (got %d): %q", budget, w, ln)
		}
	}
}

// The needs-input answer affordance, view→chat, inline-pane and exec-latch tests drove
// the retired accordion Jobs-row keybindings (enter/c/v/L). Those bindings are gone in
// Phase 2 (jobs are muxed sessions); the pane/latch/chat entry points stay in-tree for
// Phase 3. The session-pane machinery is still exercised directly in session_pane_test.go.
