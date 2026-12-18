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
// output directly. Every screen ends with the tip line (tipLine), pinned to the
// window's last usable row.
func (m Model) render() string {
	left, right, vpad := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	paint := func(lines []string) string {
		return m.paintLines(m.pinFooter(lines, vpad), left, vpad, budget)
	}
	// withTips ends a screen that has no status of its own with the tip line; the
	// transient (what a key just did) is the status, as these screens show it nowhere else.
	withTips := func(lines []string) string {
		return paint(append(append([]string{}, lines...), m.tipLine(budget, m.transientStatus())))
	}
	// Global full-screen modals draw INSTEAD of everything (over BOTH tabs). The collect
	// timer keeps ticking underneath but is not painted. These are checked before the tab
	// dispatch so they are reachable from both tabs.
	if m.helpOpen {
		lines, viewH, maxScroll := m.helpViewMetrics()
		if m.height <= 0 {
			// Pre-first-WindowSizeMsg (e.g. View() tests): draw the whole overlay unclipped.
			return paint(append(append([]string{}, lines...), m.tipLine(budget, scrollPos(0, len(lines), len(lines)))))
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
		out = append(out, m.tipLine(budget, scrollPos(sc, end, len(lines))))
		return paint(out)
	}
	if m.errOpen {
		return withTips(m.errorPanel(budget))
	}
	if m.settingsOpen {
		lines := m.settingsPanel(budget)
		// The clone-path editor composes below the settings panel (settings stays open
		// underneath), mirroring the channel prompt's layout.
		if m.clonePromptOpen {
			lines = append(append([]string{}, lines...), m.clonePromptPanel()...)
		}
		return withTips(lines)
	}
	// Full-screen beg-review modal (Tracker-scoped, but a full modal — draw it instead of
	// everything while it is open).
	if m.begReviewOpen {
		return withTips(m.begReviewPanel(budget))
	}
	if m.ticketsOpen {
		// The panel shows the transient itself.
		return paint(append(m.ticketsPanel(budget), m.tipLine(budget, "")))
	}
	// Jobs tab: the tab bar as the top line, then the mux terminal-multiplexer panel
	// INSTEAD of the accordion dashboard.
	if m.activeTab == tabJobs {
		lines := []string{tabBar(m.app.Color, m.activeTab, m.attentionCount(), budget, true)}
		lines = append(lines, m.muxPanel(budget)...)
		return withTips(lines)
	}
	if m.activeTab == tabATC {
		return paint(m.atcView(budget, vpad))
	}
	// Tracker tab: the accordion dashboard. RenderFrame prepends the tab bar as the first
	// (pinned) header line.
	header, body, _ := m.buildFrame()

	// The channel-prompt overlay owns the layout: draw the FULL frame (pinned header +
	// entire body, unclipped) and compose the prompt below it. Dashboard scrolling does
	// not apply while it is open; the prompt stays in view above the tip line.
	if m.begPromptOpen {
		lines := append(append([]string{}, header...), body...)
		lines = append(lines, m.begPromptPanel()...)
		if rows := m.height - 2*vpad - 2; m.height > 0 && len(lines) > rows {
			lines = lines[len(lines)-rows:]
		}
		return withTips(lines)
	}

	// Dashboard: pinned header, then a height-clipped window of the scrollable body,
	// then the tip line with the scroll position. Before the first WindowSizeMsg
	// (m.height<=0) the whole body is shown unclipped so non-interactive View() tests see
	// the full frame.
	lines := append([]string{}, header...)
	if m.height <= 0 {
		lines = append(lines, body...)
		lines = append(lines, m.tipLine(budget, scrollPos(0, len(body), len(body))))
		return paint(lines)
	}
	// Reserve 1 row for the tip line AND 1 spare row: the terminal's alt-screen plus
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
	lines = append(lines, m.tipLine(budget, scrollPos(sc, end, len(body))))
	return paint(lines)
}

// transientStatus is the tip line's status on a screen with no other place for the
// transient event confirmation (the Tracker body and the tickets panel have their own).
func (m Model) transientStatus() string {
	if m.transientMsg == "" {
		return ""
	}
	return " " + m.transientMsg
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

// scrollPos is the tip line's status on a scrolling screen: an off-screen ▲/▼ marker
// and the visible row span; "" when everything is in view.
func scrollPos(scroll, end, total int) string {
	if scroll <= 0 && end >= total {
		return ""
	}
	up, down := " ", " "
	if scroll > 0 {
		up = "▲"
	}
	if end < total {
		down = "▼"
	}
	return fmt.Sprintf(" %s%s rows %d–%d of %d", up, down, scroll+1, end, total)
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
