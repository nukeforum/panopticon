package tui

import (
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	zone "github.com/lrstanley/bubblezone/v2"

	"panopticon/internal/core"
)

// errorPanel renders the full-screen collector-error modal: the most recent gather
// failure reason plus the persisted panopticon-last-error.txt (which carries the gh
// command + stderr, e.g. an HTTP 503). Amber-bordered; word-wrapped; color-gated.
func (m Model) errorPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	var inner []string
	if m.collectErr != "" {
		inner = append(inner, sgr(color, "1", "Most recent collector error"))
		inner = append(inner, core.WrapWidth(core.Asciiize(m.collectErr), innerW)...)
		inner = append(inner, "")
	} else {
		inner = append(inner, sgr(color, "1", "Collector is healthy"))
		inner = append(inner, "The last gather succeeded. Showing the last recorded failure (if any):")
		inner = append(inner, "")
	}
	inner = append(inner, sgr(color, "1", "panopticon-last-error.txt"))
	if b, err := os.ReadFile(m.app.LastErrorFile); err == nil && strings.TrimSpace(string(b)) != "" {
		for _, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			inner = append(inner, core.WrapWidth(core.Asciiize(ln), innerW)...)
		}
	} else {
		inner = append(inner, "(no error file — the collector has not failed)")
	}
	inner = append(inner, "")
	inner = append(inner, sgr(color, "2", "e / esc / q to close"))
	return renderPanel(color, "Collector Error", jobsTitleStyle, jobsBorderStyle, inner, innerW)
}

// paddingSpec returns the outer TUI margins (left/right gutter, top/bottom rows),
// derived from the live App padding preference (resolved at startup env > config >
// default 2, and mutated live by the settings screen). Padding 0 disables all
// margins; a positive n sets the gutter to n with one top/bottom blank row.
func (m Model) paddingSpec() (left, right, vpad int) {
	n := m.app.Padding
	if n <= 0 {
		return 0, 0, 0
	}
	return n, n, 1
}

// View satisfies the bubbletea v2 Model interface, which now returns a tea.View
// (a struct) instead of a string. The dashboard string is built by render(); here it
// is wrapped and the runtime terminal modes are declared on the view — v2 moved
// alt-screen and mouse enabling off the program constructor and onto the per-frame
// View (v.AltScreen / v.MouseMode), replacing the old tea.WithAltScreen /
// tea.WithMouseCellMotion program options.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// render builds the full dashboard frame as a plain string (the pre-v2 View body).
// Kept as a string-returning method so the rendering unit tests can assert on the
// output directly.
func (m Model) render() string {
	left, right, vpad := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	// Global full-screen modals draw INSTEAD of everything (over BOTH tabs). The collect
	// timer keeps ticking underneath but is not painted. These are checked before the tab
	// dispatch so they are reachable from both tabs.
	if m.helpOpen {
		lines, viewH, maxScroll := m.helpViewMetrics()
		if m.height <= 0 {
			// Pre-first-WindowSizeMsg (e.g. View() tests): draw the whole overlay unclipped.
			return m.paintLines(lines, left, vpad, budget)
		}
		sc := m.helpScroll
		if sc > maxScroll {
			sc = maxScroll
		}
		if sc < 0 {
			sc = 0
		}
		end := sc + viewH
		if end > len(lines) {
			end = len(lines)
		}
		out := append([]string{}, lines[sc:end]...)
		out = append(out, scrollIndicator(m.app.Color, sc, end, len(lines), budget))
		return m.paintLines(out, left, vpad, budget)
	}
	if m.errOpen {
		return m.paintLines(m.errorPanel(budget), left, vpad, budget)
	}
	if m.settingsOpen {
		lines := m.settingsPanel(budget)
		// The clone-path editor composes below the settings panel (settings stays open
		// underneath), mirroring the channel prompt's layout.
		if m.clonePromptOpen {
			lines = append(append([]string{}, lines...), m.clonePromptPanel()...)
		}
		return m.paintLines(lines, left, vpad, budget)
	}
	// Full-screen beg-review modal (Tracker-scoped, but a full modal — draw it instead of
	// everything while it is open).
	if m.begReviewOpen {
		return m.paintLines(m.begReviewPanel(budget), left, vpad, budget)
	}
	if m.ticketsOpen {
		return m.paintLines(m.ticketsPanel(budget), left, vpad, budget)
	}
	// Jobs tab: the tab bar as the top line, then the mux terminal-multiplexer panel
	// INSTEAD of the accordion dashboard.
	if m.activeTab == tabJobs {
		lines := []string{tabBar(m.app.Color, m.activeTab, m.attentionCount(), budget, true)}
		lines = append(lines, m.muxPanel(budget)...)
		return m.paintLines(lines, left, vpad, budget)
	}
	if m.activeTab == tabATC {
		return m.paintLines(m.atcView(budget, vpad), left, vpad, budget)
	}
	// Tracker tab: the accordion dashboard. RenderFrame prepends the tab bar as the first
	// (pinned) header line.
	header, body, _ := m.buildFrame()

	// The channel-prompt overlay owns the layout: draw the FULL frame (pinned header +
	// entire body, unclipped) and compose the prompt below it. Dashboard scrolling does
	// not apply while it is open.
	if m.begPromptOpen {
		lines := append(append([]string{}, header...), body...)
		lines = append(lines, m.begPromptPanel()...)
		return m.paintLines(lines, left, vpad, budget)
	}

	// Dashboard: pinned header, then a height-clipped window of the scrollable body,
	// then a scroll indicator. Before the first WindowSizeMsg (m.height<=0) the whole
	// body is shown unclipped so non-interactive View() tests see the full frame.
	lines := append([]string{}, header...)
	if m.height <= 0 {
		lines = append(lines, body...)
		return m.paintLines(lines, left, vpad, budget)
	}
	// Reserve 1 row for the indicator AND 1 spare row: the terminal's alt-screen plus
	// paintLines' trailing "\n" would otherwise scroll the frame up by one and eat the
	// top vpad blank line. Keeping the total rendered line count at <= m.height-1
	// guarantees the top margin stays visible (no bottom-row scroll-off either).
	bodyViewH := m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	maxScroll := len(body) - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	sc := m.scroll
	if sc > maxScroll {
		sc = maxScroll
	}
	if sc < 0 {
		sc = 0
	}
	end := sc + bodyViewH
	if end > len(body) {
		end = len(body)
	}
	lines = append(lines, body[sc:end]...)
	lines = append(lines, scrollIndicator(m.app.Color, sc, end, len(body), budget))
	return m.paintLines(lines, left, vpad, budget)
}

// buildFrame renders the current dashboard frame split into a pinned header and a
// scrollable body, plus the body-line index of each row in the expanded section (for
// row-cursor auto-follow). It mirrors View()'s content budget so the body row count
// the scroll math sees is the same layout View draws.
func (m Model) buildFrame() (header, body []string, cursorRows []int) {
	left, right, _ := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	begToday, _ := core.NowDate()
	return RenderFrame(m.app, frameInput{
		rm:             m.cached,
		activeTab:      m.activeTab,
		noJobsTab:      !m.host.hasJobsTab(),
		attention:      m.attentionCount(),
		held:           m.holds.HeldSet(),
		statuses:       m.rowStatuses(),
		status:         m.status,
		countdown:      m.countdown,
		interval:       m.interval,
		cols:           budget,
		jobs:           m.jobList(),
		jobsByNum:      m.jobsByNum(),
		secCursor:      m.secCursor,
		expanded:       m.expanded,
		rowCursor:      m.rowCursor,
		unseen:         m.unseenCounts(),
		viewing:        m.viewing,
		actionMsg:      m.actionMsg,
		transientMsg:   m.transientMsg,
		liveSessions:   m.host.liveCount(m),
		begFlags:       m.begFlagsByNum(),
		begToday:       begToday,
		begDrafts:      len(m.begDrafts),
		ticketsWaiting: m.ticketsAttention(),
		ticketsTitle:   m.ticketsTitle(),
		worktrees:      m.worktrees,
		wtStatus:       m.wtStatus,
		leaseWaits:     m.leaseWaits,
		stalls:         m.stalls,
	})
}

// scrollMetrics returns the body row count, the visible body height for the current
// window, and the max scroll offset. With m.height<=0 (pre-first-WindowSizeMsg) the
// whole body is visible, so maxScroll is 0.
func (m Model) scrollMetrics() (bodyLen, bodyViewH, maxScroll int) {
	_, _, vpad := m.paddingSpec()
	header, body, _ := m.buildFrame()
	bodyLen = len(body)
	if m.height <= 0 {
		return bodyLen, bodyLen, 0
	}
	bodyViewH = m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	maxScroll = bodyLen - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	return bodyLen, bodyViewH, maxScroll
}

// helpViewMetrics returns the rendered help-overlay lines, the visible window height,
// and the max scroll offset for the current size. Mirrors scrollMetrics but for the
// header-less full-screen help panel (reserving the trailing indicator + spare row so
// the top margin stays visible, exactly like the dashboard body). With m.height<=0
// (pre-first-WindowSizeMsg) the whole overlay is visible, so maxScroll is 0.
func (m Model) helpViewMetrics() (lines []string, viewH, maxScroll int) {
	left, right, vpad := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	lines = m.helpPanel(budget)
	if m.height <= 0 {
		return lines, len(lines), 0
	}
	viewH = m.height - 2*vpad - 2
	if viewH < 1 {
		viewH = 1
	}
	maxScroll = len(lines) - viewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	return lines, viewH, maxScroll
}

// clampHelpScroll re-clamps m.helpScroll into [0, maxScroll] for the current overlay
// height. Called after any help-overlay scroll change.
func (m Model) clampHelpScroll() Model {
	_, _, maxScroll := m.helpViewMetrics()
	if m.helpScroll > maxScroll {
		m.helpScroll = maxScroll
	}
	if m.helpScroll < 0 {
		m.helpScroll = 0
	}
	return m
}

// clampScroll re-clamps m.scroll into [0, maxScroll] for the current body/height.
// Called after any scroll change and whenever the body may have shrunk (fewer PRs).
func (m Model) clampScroll() Model {
	_, _, maxScroll := m.scrollMetrics()
	if m.scroll > maxScroll {
		m.scroll = maxScroll
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
	return m
}

// followRowCursor adjusts m.scroll minimally so the expanded section's focused row is
// inside the visible body window. A no-op before the first WindowSizeMsg, when nothing
// is expanded, or with no addressable row.
func (m Model) followRowCursor() Model {
	if m.height <= 0 || m.expanded < 0 {
		return m
	}
	_, _, vpad := m.paddingSpec()
	header, body, cursorRows := m.buildFrame()
	if m.rowCursor < 0 || m.rowCursor >= len(cursorRows) {
		return m.clampScroll()
	}
	bodyViewH := m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	idx := cursorRows[m.rowCursor]
	if idx < m.scroll {
		m.scroll = idx // reveal from the top
	} else if idx >= m.scroll+bodyViewH {
		m.scroll = idx - bodyViewH + 1 // reveal at the bottom edge
	}
	maxScroll := len(body) - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	if m.scroll > maxScroll {
		m.scroll = maxScroll
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
	return m
}

// scrollIndicator renders the always-present last body row: the scroll status on the
// LEFT (an off-screen ▲/▼ marker + the visible row span + the scroll-key reminders)
// and the TUI-wide/global key hints RIGHT-justified so they sit flush at the right
// edge. Because View reserves this row even when nothing is off-screen, the global
// hints (help/settings/quit especially) are always visible at runtime.
//
// Width-adaptive priority (never exceeds budget, measured by visibleWidth): the
// scroll POSITION and the global hints are always kept; when the line is too narrow
// the lowest-value pieces drop first — the scroll-KEY reminders
// (wheel · PgUp/PgDn · Home/End), then the least-critical globals (r refresh · B beg),
// then the globals abbreviate to `s · h · q` — keeping h/s/q discoverable as long as
// possible. If even the abbreviated globals plus the position can't fit, the position
// is dropped and the abbreviated globals alone are right-justified (h/s/q win).
func scrollIndicator(color bool, scroll, end, total, budget int) string {
	up, down := " ", " "
	if scroll > 0 {
		up = "▲"
	}
	if end < total {
		down = "▼"
	}
	pos := fmt.Sprintf(" %s%s rows %d–%d of %d", up, down, scroll+1, end, total)
	leftFull := pos + " · wheel · PgUp/PgDn · Home/End"

	const (
		globalsFull   = "r refresh · B beg · s settings · h help · q quit"
		globalsMid    = "s settings · h help · q quit"
		globalsAbbrev = "s · h · q"
	)

	// Try the widest left/right combination that fits the budget, right-justified.
	for _, c := range []struct{ left, right string }{
		{leftFull, globalsFull},
		{pos, globalsFull},
		{pos, globalsMid},
		{pos, globalsAbbrev},
	} {
		if line, ok := justifyEdges(c.left, c.right, budget); ok {
			return sgr(color, "2", line)
		}
	}
	// Fallback: keep the global hints discoverable even when the position no longer
	// fits — right-justify the abbreviated globals alone.
	return sgr(color, "2", clampLine(padLeftTo(globalsAbbrev, budget), budget))
}

// justifyEdges places left flush at the start and right flush at the end of a
// budget-wide line, separated by at least one space. It reports false when the two
// segments (plus a single-space gap) cannot fit, so the caller can degrade. The
// returned line is exactly budget wide, so it never overflows.
func justifyEdges(left, right string, budget int) (string, bool) {
	gap := budget - visibleWidth(left) - visibleWidth(right)
	if gap < 1 {
		return "", false
	}
	return left + strings.Repeat(" ", gap) + right, true
}

// padLeftTo right-justifies s within a display width of n (left-padding with spaces).
func padLeftTo(s string, n int) string {
	w := visibleWidth(s)
	if w >= n {
		return s
	}
	return strings.Repeat(" ", n-w) + s
}

// paintLines applies the outer padding (blank top/bottom rows + left gutter),
// clamps every line to the content budget by display width so nothing spills into
// the right gutter, and registers/strips bubblezone markers for mouse hit-testing.
// The zone.Scan is guarded so tests that never init the global manager render (and
// behave) identically.
func (m Model) paintLines(lines []string, left, vpad, budget int) string {
	indent := strings.Repeat(" ", left)
	out := make([]string, 0, len(lines)+2*vpad)
	for i := 0; i < vpad; i++ {
		out = append(out, "")
	}
	for _, ln := range lines {
		out = append(out, indent+clampLine(ln, budget))
	}
	for i := 0; i < vpad; i++ {
		out = append(out, "")
	}
	rendered := strings.Join(out, "\n") + "\n"
	if zone.DefaultManager != nil {
		return zone.Scan(rendered)
	}
	return rendered
}

// helpPanel builds the full-screen help overlay: every key binding and what it
// does, the mouse action, the context-specific overlay keys, and the glyph legend
// (core.WatchKeyBlock). It is boxed in the SELF panel's colored
// style (color honored via a.Color). Long rows are word-wrapped at the panel's
// inner width via core.WrapWidth so nothing is clipped; short rows keep their
// aligned key column verbatim. Bound to `h`/`?`; dismissed by `h`/`?`/`esc`/`q`.
func (m Model) helpPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4 // panel chrome: "│ " + inner + " │"
	if innerW < 10 {
		innerW = 10
	}
	rows := []struct{ keys, desc string }{
		{"↑/↓ or k/j", "SECTION focus (no collapsible open): move the section highlight among SELF, 💬, 🔁, Jobs. ROW focus (a section row-focused): move the row cursor within it (auto-scrolls to keep it in view)."},
		{"→ / enter", "SECTION focus: enter ROW focus on the highlighted section at its first row. A collapsible opens (accordion — closes any other); SELF is pinned open, so this just adds the row cursor."},
		{"← / esc", "ROW focus: exit row focus. A collapsible collapses back to a one-line bar; SELF stays open (its rows never hide) and just drops the row cursor. SECTION focus: no-op (use q / ctrl+c to quit)."},
		{"n", "ROW focus: open the focused row's PR URL in your browser — the universal opener on EVERY panel (SELF / 💬 / 🔁 / Jobs). A Jobs row's URL is built from the watched repo + PR number; a beg job batches several PRs (no single PR), so n is a no-op there."},
		{"wheel", "page-scroll the dashboard body (exactly like PgUp/PgDn — never moves a cursor)."},
		{"PgUp/PgDn", "scroll the dashboard body a page at a time"},
		{"Home / End", "jump to the top / bottom of the dashboard body"},
		{"SELF row", "space toggles the review-beg flag on the focused PR (opens a channel prompt on flag-on) · g starts a job session for the PR right now regardless of eligibility (G forces past a hold) — it runs on the Jobs tab and lights the badge · h holds/unholds the PR — a held PR takes NO automated remediation and is not added to the merge queue (drafts are always held; ✋ marks a held or draft row) · enter (or n) opens the PR's URL in your browser."},
		{"💬 / 🔁 row", "enter (or n) opens the focused PR's URL in your browser (read-only otherwise)."},
		{"B", "beg now (manual override) — run the clock trigger immediately: compose the eligible flagged SELF PRs (open, not approved, not begged today; Mon–Fri only) into one review draft per channel. Begging is also clock-driven: every collect tick composes eligible drafts automatically. Compose-only — nothing is sent until you accept a draft."},
		{"d", "open the beg-review panel — review the pending composed drafts (one per channel). ↑/↓ move between drafts, a/enter POST the selected draft to its channel, x discard it, PgUp/PgDn scroll the message, d/esc/q close. The pinned header shows 'beg drafts: N ready (d)' whenever drafts await review."},
		{"J", "open the tickets panel — the ticketing provider's items, one per merged SELF PR it took up (the provider decides what each one does to its ticket). It opens on the first item waiting on you: ↑/↓ select, enter runs the selected item's first action, and the other keys an item lists run theirs; o opens the selected ticket's page in the browser; J/esc/q close. The pinned header shows '<provider>: N waiting on you (J)'. With no provider active, or one that failed to start, the panel says so and why. Pick the provider on the settings screen (s), row tickets."},
		{"3 / a", "go to the ATC tab — air traffic control's board for this machine's Claude Code sessions (read-only): running builds and who waits for a slot, the worktrees and emulators in use and by whom, free disk space, and whether low disk is holding builds back; and under the board what its logs say happened lately: how long sessions waited in line, what the tuner decided about the build limit and why, each emulator's last restart and memory trend, and the recent events. r re-reads it; ↑/↓ PgUp/PgDn Home/End scroll; l shows or hides leases that have lapsed or whose session is gone; / types a filter for the events (it searches every line of the log's tail, routine ones included; enter keeps it, esc clears it — while it is typed, letters and digits are the filter's, not tab switches); o opens ATC's web dashboard in the browser (watch starts it; if it has gone, o starts it again and the next o opens it); 1 returns to the Tracker. tab/shift+tab cycle through the tabs."},
		{"1/2/tab", "switch top-of-screen tabs: 1 → Tracker (the PR dashboard), 2 → Jobs (the mux). tab/shift+tab cycle between them. The tab bar (top line) shows both labels with the active one highlighted and an amber ●N attention badge = jobs that are running / needs_input / ready_review / failed."},
		{"t", "go to the Jobs (mux) tab — a terminal multiplexer where each remediation job IS an interactive muxed session. A left side-list shows the merged live-sessions ∪ detached-jobs list, each joined with its JobStore artifact (live ●/exited ○ glyph, unread dot, and the folded status: ⏸ needs input / 📄 ready / ✅ pushed or nothing to do / ⚠ failed). A checked-off (✅) job auto-clears on the next collect tick, so later PR feedback can start a fresh session. A DETACHED job — a stored job with NO live session (a pre-restructure job, or one whose session died / a prior panopticon exited) — shows as a dim ◌ … detached row below the live ones, so a stranded job is never invisible; the right primary panel renders the focused session with its PR status line above the emulator. Sessions are auto-created as PRs become eligible (autofix confirm/auto — queued in the background, never stealing focus) or started manually with g on a Tracker SELF row. LIST focus: ↑/↓ select · enter/→ on a live row focus the terminal on the selection, on a detached row RE-ATTACHES it (claude --resume — the row becomes live; a detached job with no session id is a no-op, clear it with x) · p push (inject a push instruction into the session) · x clear a terminal job / kill+drop a live one / remove a detached job from the store (any state) · X clear all terminal jobs (including detached ones) · + add a scratch shell pane · 1/2/tab switch tabs · h/s/e overlays. TERMINAL focus: every key & mouse event forwards to the session (including 1/2/tab and esc, and bracketed paste); the leader key ctrl+b returns to LIST focus. ctrl+q returns to the Tracker tab (sessions keep running); quitting panopticon kills them all."},
		{"c", "clear the pinned merged/closed rows (🔀 / 🚪 above the sections) — they stay pinned across ticks and restarts until cleared"},
		{"r", "force an immediate refresh — re-gather now and reset the countdown to a full interval"},
		{"s", "open the settings overlay — edit runtime preferences (interval, autofix, beg-send, max jobs, color, notifications, padding, and clone — the local clone read for SELF worktree dirs, edited via a text prompt); changes apply live and persist to config.json (repo is read-only)."},
		{"e", "open the collector-error panel — the full gather diagnostics (reason + gh command + stderr) when the header shows ERROR"},
		{"h", "context-sensitive: when the SELF panel is ROW-focused, hold/unhold the focused SELF PR (a held PR takes no auto-remediation and is not auto-queued); everywhere else, toggle this help overlay."},
		{"?", "toggle this help overlay — ALWAYS (even while the SELF panel is row-focused, so help stays reachable when h means hold)."},
		{"q / ctrl+c", "quit panopticon"},
	}
	const keyW = 11
	var inner []string
	inner = append(inner, sgr(color, "1", "Key bindings"))
	if m.host.hasJobsTab() {
		inner = append(inner, helpPara("Three tabs across the top: Tracker (the PR dashboard described below), Jobs (the mux terminal-multiplexer) and ATC (who is building and working where on this machine). 1 → Tracker · 2 → Jobs · 3 → ATC · tab/shift+tab cycle · t → Jobs. The tab bar carries an amber ●N badge (jobs needing attention: running / needs_input / ready_review / failed) on both labels.", innerW)...)
	} else {
		inner = append(inner, helpPara("Job sessions run as Rex tabs (PANOPTICON_MUX_BACKEND=rex), so there is no Jobs tab: each SELF row's inline glyph shows its job, and g / p / x on the row act on it. Two tabs across the top: Tracker (described below) and ATC (who is building and working where on this machine). 1 → Tracker · 3 → ATC · tab cycles.", innerW)...)
	}
	inner = append(inner, helpPara("The dashboard: SELF PRs is PINNED OPEN — always a full panel with its rows, and it carries no unseen badge. The other two (💬 responses, 🔁 commits) are an ACCORDION: each collapses to a one-line title bar with an unseen \"(N new)\" badge, and at most one of them is expanded (a full panel) at a time. So SELF's rows and one expanded collapsible's rows can show together. A two-level cursor moves between sections (SECTION focus) and within the row-focused section's rows (ROW focus). The row-focused panel shows its context-sensitive row-action keys on their own row at its bottom-right.", innerW)...)
	inner = append(inner, "")
	if !m.host.hasJobsTab() {
		// rex: no Jobs tab, and the SELF row's job keys act on the jobs' Rex tabs.
		kept := rows[:0:0]
		for _, r := range rows {
			switch r.keys {
			case "1/2/tab", "t":
				continue
			case "SELF row":
				r.desc = "space toggles the review-beg flag on the focused PR (opens a channel prompt on flag-on) · g starts a job session for the PR in a new Rex tab (G forces past a hold); on a PR whose job is running, g focuses its tab, and resumes the session in a new tab if it ended · p types the push instruction into the job's tab and presses Enter · x closes the job's tab and clears the job · h holds/unholds the PR — a held PR takes NO automated remediation and is not added to the merge queue (drafts are always held; ✋ marks a held or draft row) · enter (or n) opens the PR's URL in your browser."
			}
			kept = append(kept, r)
		}
		rows = kept
	}
	for _, r := range rows {
		inner = append(inner, helpRow(r.keys, r.desc, keyW, innerW)...)
	}
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Mouse"))
	inner = append(inner, helpPara("click a SELF PR's [ ] / [x] checkbox (SELF is always shown) to flag / unflag it for a review-beg (flagging opens a channel prompt); the wheel page-scrolls the body", innerW)...)
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Overlay keys (context-specific)"))
	if m.host.hasJobsTab() {
		inner = append(inner, helpPara("Jobs/mux tab (2 or t) — the side-list merges live sessions with detached jobs (a stored job with no live session, shown as a dim ◌ detached row). LIST focus: ↑/↓ select · enter/→ focus terminal (live) or re-attach via claude --resume (detached) · p push · x clear/kill a live row or remove a detached job (any state) · X clear all terminal jobs (incl. detached) · + shell · 1/2/tab switch tabs · h/s/e overlays. TERMINAL focus: keys & mouse → session (including 1/2/tab, esc, and paste) · ctrl+b returns to the list. ctrl+q returns to the Tracker tab (sessions keep running)", innerW)...)
	}
	inner = append(inner, helpPara("channel prompt — Enter confirm channel · Esc cancel (leaves it unflagged)", innerW)...)
	inner = append(inner, helpPara("beg review (d) — ↑/↓ select draft · a/enter post to channel · x discard · PgUp/PgDn scroll · Esc close", innerW)...)
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Glyph legend"))
	for _, ln := range strings.Split(core.WatchKeyBlock, "\n") {
		inner = append(inner, core.WrapWidth(ln, innerW)...)
	}
	inner = append(inner, core.WrapWidth(stallLegend, innerW)...)
	return renderPanel(color, "Key Bindings & Legend", selfTitleStyle, selfBorderStyle, inner, innerW)
}

// helpRow formats one key-binding entry as a fixed-width key column followed by the
// description, word-wrapped with a HANGING INDENT so continuation lines align under
// the description column instead of falling back to column 0.
func helpRow(keys, desc string, keyW, innerW int) []string {
	indent := 2 + keyW + 1 // "  " + key column + " "
	wrapW := innerW - indent
	if wrapW < 8 {
		wrapW = 8
	}
	frags := core.WrapWidth(desc, wrapW)
	if len(frags) == 0 {
		frags = []string{""}
	}
	out := make([]string, 0, len(frags))
	out = append(out, fmt.Sprintf("  %-*s %s", keyW, keys, frags[0]))
	pad := strings.Repeat(" ", indent)
	for _, f := range frags[1:] {
		out = append(out, pad+f)
	}
	return out
}

// helpPara wraps a prose help line to innerW, indenting every line (including
// continuations) by 2 so it reads as one block and never wraps back to column 0.
func helpPara(text string, innerW int) []string {
	const indent = 2
	wrapW := innerW - indent
	if wrapW < 8 {
		wrapW = 8
	}
	frags := core.WrapWidth(text, wrapW)
	out := make([]string, 0, len(frags))
	pad := strings.Repeat(" ", indent)
	for _, f := range frags {
		out = append(out, pad+f)
	}
	return out
}
