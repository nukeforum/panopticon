package tui

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	zone "github.com/lrstanley/bubblezone/v2"

	"panopticon/internal/core"
)

// rowFocus reports whether a section is expanded (ROW focus). Otherwise the two-level
// cursor is at section level (SECTION focus).
func (m Model) rowFocus() bool { return m.expanded >= 0 }

// handleKey routes base-dashboard keys. Global keys (quit/help/settings/error/refresh/
// beg/clear-all/scroll) are handled first regardless of focus; the movement + action
// keys then dispatch to the SECTION- or ROW-focus handler.
func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?":
		// `?` ALWAYS opens the full-screen help overlay — kept reachable even while
		// the SELF panel is row-focused (where `h` is repurposed to hold).
		m.helpOpen = true
		m.helpScroll = 0
		return m, nil
	case "h":
		// Context-sensitive: when the SELF panel is ROW-focused, `h` toggles the hold
		// on the focused SELF PR (excluding it from auto-remediation). Otherwise it
		// opens the help overlay (its default meaning everywhere else).
		if m.rowFocus() && m.expanded == secSelf {
			return m.toggleHoldFocused()
		}
		m.helpOpen = true
		m.helpScroll = 0
		return m, nil
	case "s":
		// Open the full-screen settings overlay (editable runtime preferences).
		m.settingsOpen = true
		m.settingsSel = 0
		return m, nil
	case "1", "2", "3", "a", "tab", "shift+tab", "t":
		// Top-of-screen tab switching. `1`→Tracker, `2`→Jobs, `3`/`a`→ATC, tab/shift+tab
		// cycle, and `t` goes to the Jobs (mux) tab (back-compat). Switching to Jobs
		// mirrors the old `t` open: LIST focus, and a primary session is derived if the
		// registry is non-empty (the empty registry shows the empty-state).
		cmd, _ := (&m).tabSwitchKey(msg.String())
		return m, cmd
	case "e":
		// Open the collector-error panel (full gather diagnostics, off the header).
		m.errOpen = true
		return m, nil
	case "r":
		// Force refresh: fire the SAME gather the countdown issues at zero, and reset
		// the countdown to a full interval. Guarded on m.collecting so a manual refresh
		// never double-fires a collect that is already in flight.
		if m.collecting {
			(&m).setTransient("refresh already in progress…")
			return m, nil
		}
		m.collecting = true
		m.status = "running…"
		m.countdown = m.interval
		(&m).setTransient("refreshing…")
		return m, m.collectCmd()
	case "B":
		return m.triggerBeg()
	case "c":
		// Unpin the merged/closed rows (they stay pinned across ticks/restarts until now).
		if n := m.dropped.Clear(); n > 0 {
			_ = m.app.SaveDropped(m.dropped)
			(&m).syncDropped()
			(&m).setTransient(fmt.Sprintf("cleared %d merged/closed", n))
			m = m.clampScroll()
		} else {
			(&m).setTransient("no merged/closed to clear")
		}
		return m, nil
	case "d":
		// Open the full-screen beg-review panel (accept posts, reject discards). Only
		// meaningful when ≥1 draft is pending; otherwise note it and stay on the dashboard.
		if len(m.begDrafts) == 0 {
			(&m).setTransient("no beg drafts to review")
			return m, nil
		}
		m.begReviewOpen = true
		m.begReviewScroll = 0
		(&m).clampBegReviewSel()
		return m, nil
	case "J":
		// Open the full-screen tickets panel (the ticketing provider's items) on the first
		// item waiting on the user, if any.
		m.ticketsOpen = true
		(&m).refreshTickets()
		(&m).selectFirstAttention()
		return m, nil
	case "pgup":
		// Wheel/PgUp/PgDn/Home/End move ONLY the scroll offset — never a cursor.
		_, page, _ := m.scrollMetrics()
		m.scroll -= page
		return m.clampScroll(), nil
	case "pgdown", "pgdn":
		_, page, _ := m.scrollMetrics()
		m.scroll += page
		return m.clampScroll(), nil
	case "home":
		m.scroll = 0
		return m, nil
	case "end":
		_, _, maxScroll := m.scrollMetrics()
		m.scroll = maxScroll
		return m, nil
	}
	if m.rowFocus() {
		return m.handleRowKey(msg)
	}
	return m.handleSectionKey(msg)
}

// handleSectionKey routes movement/expand keys in SECTION focus: ↑/↓ (k/j) move the
// section cursor (clamped); →/enter enters ROW focus on secCursor's section (opening it
// if it is a collapsible — closing any other; SELF is already shown, so this just adds
// the row cursor); ←/esc is a no-op (quit stays on q/ctrl+c).
func (m Model) handleSectionKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		if m.secCursor > 0 {
			m.secCursor--
		}
		return m, nil
	case "down", "j":
		if m.secCursor < numSections-1 {
			m.secCursor++
		}
		return m, nil
	case "right", "enter":
		return m.expandSection(m.secCursor)
	case "left", "esc":
		return m, nil // no-op at section level (do not quit)
	}
	return m, nil
}

// handleRowKey routes movement/collapse keys in ROW focus, the universal `n` opener,
// then delegates per-panel primary/secondary actions to the row-focused section's
// handler. ↑/↓ (k/j) move the row cursor (clamped, auto-scrolled into view); ←/esc exits
// row focus (collapsing a collapsible; SELF's rows stay); n opens the focused PR's URL.
func (m Model) handleRowKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	sec := m.expanded
	switch msg.String() {
	case "up", "k":
		if m.rowCursor > 0 {
			m.rowCursor--
		}
		return m.followRowCursor(), nil
	case "down", "j":
		if m.rowCursor < m.rowCount(sec)-1 {
			m.rowCursor++
		}
		return m.followRowCursor(), nil
	case "left", "esc":
		return m.collapse()
	case "n":
		// Universal opener: open the focused row's PR URL, on EVERY panel.
		return m.openFocusedPR(sec)
	}
	switch sec {
	case secSelf:
		return m.handleSelfRowKey(msg)
	case secResp, secCommits:
		return m.handleListRowKey(msg, sec)
	}
	return m, nil
}

// handleSelfRowKey applies the per-row SELF actions to the PR at rowCursor: space
// toggles the beg flag (opening the channel prompt on toggle-on); enter opens the PR
// URL via the opener seam (n does the same, handled universally in handleRowKey).
func (m Model) handleSelfRowKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	rows := m.cached.Table1
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	switch msg.String() {
	case "space":
		// bubbletea v2's Key.String() returns "space" for the space bar (v1 returned " ").
		(&m).toggleBeg(r.Number)
		if m.begPromptOpen {
			return m, textinput.Blink
		}
		return m, nil
	case "g":
		// Manual start: create a job session for this PR regardless of eligibility
		// (honors an active hold; stays on the Tracker with the badge lit).
		return m.manualStartJob(r.Number, false)
	case "G":
		// Force start: create a session even if the PR is held.
		return m.manualStartJob(r.Number, true)
	case "enter":
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	case "p", "x":
		(&m).rowJobKey(msg.String(), r.Number, "g starts one")
	}
	return m, nil
}

// rowJobKey is `p` (publish: push, or post a review) / `x` (clear) on a Tracker row's job.
// Only without a Jobs tab (rex), where the row is the job's only handle; noJob is the hint
// when the PR has none.
func (m *Model) rowJobKey(key string, num int, noJob string) {
	if m.host.hasJobsTab() {
		return
	}
	j, ok := m.jobs.Get(num)
	if !ok {
		m.setTransient(fmt.Sprintf("#%d has no job — %s", num, noJob))
		return
	}
	if key == "p" {
		m.pushRow(muxRow{job: j})
	} else {
		m.clearDetached(j)
	}
}

// toggleHoldFocused flips the hold on the SELF PR at rowCursor and persists it. A
// held PR is excluded from all auto-remediation (see core.EligibleJobs) and from the
// merge queue (core.EligibleEnqueue); beg and notifications are unaffected. Reached
// via `h` when the SELF panel is row-focused (see handleKey). The flip is of what the
// row shows, written with core.SetHolds, which changes only this PR's entry on disk:
// a hold another process (panopticon hold) set on another PR is kept.
func (m Model) toggleHoldFocused() (tea.Model, tea.Cmd) {
	rows := m.cached.Table1
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	hold := !m.holds.IsHeld(r.Number)
	_, now, err := m.app.SetHolds([]int{r.Number}, hold)
	if err != nil {
		(&m).setTransient(fmt.Sprintf("#%d: hold not changed — %s", r.Number, core.Asciiize(err.Error())))
		return m, nil
	}
	*m.holds = *now
	m.holdsErr = ""
	if hold {
		(&m).setTransient(fmt.Sprintf("held #%d — no auto-remediation", r.Number))
	} else {
		(&m).setTransient(fmt.Sprintf("unheld #%d — auto-remediation resumed", r.Number))
	}
	return m, nil
}

// handleListRowKey applies the per-row 💬/🔁 action: enter opens the focused PR URL
// via the opener seam; on a 🔁 row, p / x act on its review job (see rowJobKey).
func (m Model) handleListRowKey(msg tea.KeyMsg, sec int) (tea.Model, tea.Cmd) {
	var rows []core.ListRow
	if sec == secResp {
		rows = m.cached.Responses
	} else {
		rows = m.cached.Commits
	}
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	switch msg.String() {
	case "enter":
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	case "p", "x":
		if sec == secCommits {
			(&m).rowJobKey(msg.String(), r.Number, "re-reviews start on their own")
		}
	}
	return m, nil
}

// openFocusedPR is the universal `n` opener: it opens the focused row's PR URL via the
// opener seam, for every panel. SELF / 💬 / 🔁 rows carry a URL directly; Jobs rows carry
// only a PR Number, so the URL is built from the watched repo — except a beg job (a
// synthetic negative Number batching multiple PRs), which has no single PR URL and is a
// no-op with a note.
func (m Model) openFocusedPR(sec int) (tea.Model, tea.Cmd) {
	switch sec {
	case secSelf:
		rows := m.cached.Table1
		if m.rowCursor < 0 || m.rowCursor >= len(rows) {
			return m, nil
		}
		r := rows[m.rowCursor]
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	case secResp, secCommits:
		rows := m.cached.Responses
		if sec == secCommits {
			rows = m.cached.Commits
		}
		if m.rowCursor < 0 || m.rowCursor >= len(rows) {
			return m, nil
		}
		r := rows[m.rowCursor]
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	}
	return m, nil
}

// expandSection enters ROW focus on section s (for a collapsible this opens it,
// collapsing any other open collapsible — accordion; SELF is already shown so this just
// adds the row cursor), with the row cursor at the top, marks the section seen
// (resetting its unseen badge and snapshotting its current element IDs — a no-op for the
// badge-less SELF), and scrolls the top row into view.
func (m Model) expandSection(s int) (tea.Model, tea.Cmd) {
	m.expanded = s
	m.secCursor = s
	m.rowCursor = 0
	m.viewing = false
	(&m).markSeen(s)
	return m.followRowCursor(), nil
}

// collapse exits ROW focus back to SECTION focus, leaving the section cursor on the
// section just left. A collapsible collapses back to a one-line bar; SELF (pinned open)
// simply drops its row cursor while its rows stay visible.
func (m Model) collapse() (tea.Model, tea.Cmd) {
	if m.expanded >= 0 {
		m.secCursor = m.expanded
	}
	m.expanded = -1
	m.viewing = false
	return m, nil
}

// rowCount is the number of row-cursor-addressable rows in section s.
func (m Model) rowCount(s int) int {
	switch s {
	case secSelf:
		return len(m.cached.Table1)
	case secResp:
		return len(m.cached.Responses)
	case secCommits:
		return len(m.cached.Commits)
	}
	return 0
}

// unseenElem is one element considered for the unseen badge: its stable ID and
// whether it changed this cycle.
type unseenElem struct {
	id      int
	changed bool
}

// elementsFor lists section s's current elements (id + changed-this-cycle flag).
func (m Model) elementsFor(s int) []unseenElem {
	switch s {
	case secSelf:
		out := make([]unseenElem, 0, len(m.cached.Table1))
		for _, r := range m.cached.Table1 {
			out = append(out, unseenElem{r.Number, r.Changed})
		}
		return out
	case secResp:
		out := make([]unseenElem, 0, len(m.cached.Responses))
		for _, r := range m.cached.Responses {
			out = append(out, unseenElem{r.Number, r.New})
		}
		return out
	case secCommits:
		out := make([]unseenElem, 0, len(m.cached.Commits))
		for _, r := range m.cached.Commits {
			out = append(out, unseenElem{r.Number, r.New})
		}
		return out
	}
	return nil
}

// accrueUnseen adds NEW-or-changed elements to each non-expanded section's unseen set
// (see the Model.seen/unseen doc for the exact rule).
func (m *Model) accrueUnseen() {
	for s := 0; s < numSections; s++ {
		if s == secSelf || s == m.expanded {
			// SELF is pinned open (always visible) so it never accrues an unseen badge;
			// the expanded collapsible is the one the user is looking at — skip both.
			continue
		}
		for _, e := range m.elementsFor(s) {
			if !m.seen[s][e.id] || e.changed {
				if m.unseen[s] == nil {
					m.unseen[s] = map[int]bool{}
				}
				m.unseen[s][e.id] = true
			}
		}
	}
}

// markSeen clears section s's unseen set and snapshots its current element IDs as the
// new "seen" baseline (called on expand).
func (m *Model) markSeen(s int) {
	set := map[int]bool{}
	for _, e := range m.elementsFor(s) {
		set[e.id] = true
	}
	m.seen[s] = set
	m.unseen[s] = nil
}

// unseenCounts returns the badge count (unseen set size) per section.
func (m Model) unseenCounts() [numSections]int {
	var c [numSections]int
	for s := 0; s < numSections; s++ {
		c[s] = len(m.unseen[s])
	}
	return c
}

// openURLCmd opens url in the OS browser via a test seam: when PANOPTICON_OPEN_CMD is
// set it runs `bash -c "<cmd> <url>"` (never the real opener — the seam tests use),
// else the platform opener (`open` on darwin, `xdg-open` elsewhere). It swallows the
// result (best-effort) and emits no message.
func openURLCmd(url string) tea.Cmd {
	if url == "" {
		return nil
	}
	return func() tea.Msg {
		if c := os.Getenv("PANOPTICON_OPEN_CMD"); c != "" {
			_ = exec.Command("bash", "-c", c+" "+url).Run()
			return nil
		}
		opener := "xdg-open"
		if runtime.GOOS == "darwin" {
			opener = "open"
		}
		_ = exec.Command(opener, url).Run()
		return nil
	}
}

// handleHelpKey routes keys while the full-screen help overlay is open. It is a
// modal: `h`/`?`/`esc`/`q` dismiss it (returning to the dashboard), `ctrl+c`
// quits the program, the scroll keys (↑/↓ or k/j · PgUp/PgDn · Home/End) move the
// clipped window through the (taller-than-screen) overlay, and every other key is
// swallowed.
func (m Model) handleHelpKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "h", "?", "esc", "q":
		m.helpOpen = false
		return m, nil
	case "up", "k":
		m.helpScroll--
	case "down", "j":
		m.helpScroll++
	case "pgup":
		_, page, _ := m.helpViewMetrics()
		m.helpScroll -= page
	case "pgdown", "pgdn":
		_, page, _ := m.helpViewMetrics()
		m.helpScroll += page
	case "home":
		m.helpScroll = 0
	case "end":
		_, _, maxScroll := m.helpViewMetrics()
		m.helpScroll = maxScroll
	default:
		return m, nil
	}
	return m.clampHelpScroll(), nil
}

// handleErrorKey routes keys while the collector-error panel is open. Modal:
// `e`/`esc`/`q` dismiss, `ctrl+c` quits, everything else is swallowed.
func (m Model) handleErrorKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "e", "esc", "q":
		m.errOpen = false
		return m, nil
	}
	return m, nil
}

// clampRowCursor re-clamps the row cursor into range after the expanded section's row
// list shrinks (a clear / clear-all / shorter refresh), then re-follows so the
// surviving row stays on screen. A no-op in SECTION focus (nothing expanded).
func (m Model) clampRowCursor() Model {
	if m.expanded < 0 {
		return m
	}
	n := m.rowCount(m.expanded)
	if m.rowCursor >= n {
		m.rowCursor = n - 1
	}
	if m.rowCursor < 0 {
		m.rowCursor = 0
	}
	return m.followRowCursor()
}

// selfPRNums returns the SELF PR numbers currently rendered in Table 1.
func (m Model) selfPRNums() []int {
	out := make([]int, 0, len(m.cached.Table1))
	for _, r := range m.cached.Table1 {
		out = append(out, r.Number)
	}
	return out
}

// overlayOpen reports whether any modal overlay (channel prompt / settings / error /
// beg-review / tickets / Jobs tab) is active — mouse toggles are ignored while one is open.
func (m Model) overlayOpen() bool {
	return m.begPromptOpen || m.settingsOpen || m.clonePromptOpen || m.errOpen || m.begReviewOpen || m.ticketsOpen || m.muxShown()
}

// handleMouse routes mouse events on the dashboard: the scroll wheel PAGE-scrolls the
// body (exactly like PgUp/PgDn — one bodyViewH page per event) and NEVER moves any
// cursor, and a left-click release over a SELF PR's checkbox zone toggles its beg
// flag. Mouse input is ignored while an overlay is open. bubbletea v2 split the single
// tea.MouseMsg struct into a tea.MouseMsg INTERFACE with concrete event types: a
// tea.MouseWheelMsg (carrying Button == MouseWheelUp/Down) for the wheel, matched
// first, and a tea.MouseReleaseMsg for the click-release checkbox path.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.overlayOpen() {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			_, page, _ := m.scrollMetrics()
			m.scroll -= page
			return m.clampScroll(), nil
		case tea.MouseWheelDown:
			_, page, _ := m.scrollMetrics()
			m.scroll += page
			return m.clampScroll(), nil
		}
	case tea.MouseReleaseMsg:
		for _, n := range m.selfPRNums() {
			if zone.Get("beg-" + strconv.Itoa(n)).InBounds(msg) {
				(&m).toggleBeg(n)
				if m.begPromptOpen {
					return m, textinput.Blink
				}
				return m, nil
			}
		}
	}
	return m, nil
}
