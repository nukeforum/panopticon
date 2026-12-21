package tui

import (
	"sort"
	"strconv"
	"strings"

	"panopticon/internal/core"
)

// bindings.go is the one key table. Every key a handler reads has a row here, saying
// where it works (keyCtx), what the help overlay says about it, and what the tip line
// shows for it. The help overlay (help.go), the tip line at the foot of every screen
// (tipLine) and `panopticon --help` (KeyReference) are all drawn from it, so they cannot
// drift apart; keytable_test.go checks the table against the handlers' code. To add a
// key: handle it, then add its row to bindings.

// keyCtx is a place keys are read: a tab and its focus, or an open panel. Each place is
// one bit, so a binding can name every place it works.
type keyCtx uint32

const (
	ctxSections  keyCtx = 1 << iota // Tracker tab, SECTION focus
	ctxSelfRow                      // Tracker tab, a SELF row focused
	ctxRespRow                      // Tracker tab, a 💬 row focused
	ctxCommitRow                    // Tracker tab, a 🔁 row focused
	ctxJobsList                     // Jobs tab, LIST focus
	ctxJobsTerm                     // Jobs tab, TERMINAL focus
	ctxATC                          // ATC tab
	ctxATCFilter                    // ATC tab, typing an events filter
	ctxHelp                         // help overlay
	ctxSettings                     // settings screen
	ctxClone                        // the settings screen's clone-path editor
	ctxError                        // collector-error panel
	ctxBegReview                    // beg-review panel
	ctxBegPrompt                    // beg channel prompt
	ctxTickets                      // tickets panel
)

const (
	ctxRows    = ctxSelfRow | ctxRespRow | ctxCommitRow
	ctxTracker = ctxSections | ctxRows
	// ctxTabs is everywhere the tab keys switch tabs.
	ctxTabs = ctxTracker | ctxJobsList | ctxATC
	// ctxQuits is everywhere ctrl+c quits: every place but the Jobs tab, which reads it
	// as a key code (LIST) or hands it to the session (TERMINAL).
	ctxQuits = ctxTracker | ctxATC | ctxATCFilter | ctxHelp | ctxSettings | ctxClone |
		ctxError | ctxBegReview | ctxBegPrompt | ctxTickets
)

// keyContext names where the next key goes. It follows Update's dispatch order: the
// modals first, then the active tab and its focus.
func (m Model) keyContext() keyCtx {
	switch {
	case m.helpOpen:
		return ctxHelp
	case m.clonePromptOpen:
		return ctxClone
	case m.settingsOpen:
		return ctxSettings
	case m.errOpen:
		return ctxError
	case m.begReviewOpen:
		return ctxBegReview
	case m.ticketsOpen:
		return ctxTickets
	case m.begPromptOpen:
		return ctxBegPrompt
	case m.activeTab == tabJobs && m.muxTermFocus:
		return ctxJobsTerm
	case m.activeTab == tabJobs:
		return ctxJobsList
	case m.activeTab == tabATC && m.atcFiltering:
		return ctxATCFilter
	case m.activeTab == tabATC:
		return ctxATC
	}
	switch m.expanded {
	case secSelf:
		return ctxSelfRow
	case secResp:
		return ctxRespRow
	case secCommits:
		return ctxCommitRow
	}
	return ctxSections
}

// hostNeed says which job host a binding needs: some keys exist only with the Jobs tab
// (the built-in PTY multiplexer), some only without it (Rex).
type hostNeed int

const (
	anyHost     hostNeed = iota
	jobsTabHost          // the built-in PTY mux, with its Jobs tab
	rexTabsHost          // job sessions in Rex tabs: no Jobs tab
)

func (h hostNeed) fits(jobsTab bool) bool {
	switch h {
	case jobsTabHost:
		return jobsTab
	case rexTabsHost:
		return !jobsTab
	}
	return true
}

// binding is one row of the key table.
type binding struct {
	// keys are the msg.String() values the handlers match. Empty for input that is
	// only described (typed text, the keys a ticket item offers, TERMINAL forwarding).
	keys []string
	// label is how help and the tip line write the keys, e.g. "↑/↓" or "a/enter".
	label string
	// help is the help overlay's (and --help's) description.
	help string
	// ctx is every place the key does what help says.
	ctx  keyCtx
	host hostNeed
	// group is the help section the binding is listed in.
	group helpGroup
	// tip is the tip-line text; "" keeps the binding off the tip line. tipFor, when set,
	// replaces it with text for the model's state ("hold" / "unhold"), or "" to leave the
	// key off while it would do nothing (no row, nothing to clear).
	tip    string
	tipFor func(m Model) string
	// prio orders the tip line at narrow widths: lower is kept longer.
	prio int
	// everywhere marks a key that works on every tab (tabs, settings, refresh): the tip
	// line shows it after this place's own keys.
	everywhere bool
}

// Tip priorities: what the tip line keeps first when the screen is narrow.
const (
	prioKeep   = iota // leaving: help, quit, close
	prioAction        // what this place is for
	prioMove          // moving around in it
	prioMore          // the rest of this place's keys
	prioGlobal        // keys that work everywhere and are seldom needed (tabs, refresh)
	prioScroll        // scrolling
)

// tipText is the binding's tip for m's state, "" when it is not to be shown.
func (b binding) tipText(m Model) string {
	if b.tipFor != nil {
		return b.tipFor(m)
	}
	return b.tip
}

// when gates a tip on a condition about the model.
func when(cond func(m Model) bool, tip string) func(Model) string {
	return func(m Model) string {
		if cond(m) {
			return tip
		}
		return ""
	}
}

// focusedSelf is the SELF row under the row cursor.
func (m Model) focusedSelf() (core.Row, bool) {
	if m.rowCursor < 0 || m.rowCursor >= len(m.cached.Table1) {
		return core.Row{}, false
	}
	return m.cached.Table1[m.rowCursor], true
}

// focusedRowNum is the PR number under the row cursor in the row-focused section.
func (m Model) focusedRowNum() (int, bool) {
	switch m.expanded {
	case secSelf:
		r, ok := m.focusedSelf()
		return r.Number, ok
	case secResp, secCommits:
		rows := m.cached.Responses
		if m.expanded == secCommits {
			rows = m.cached.Commits
		}
		if m.rowCursor >= 0 && m.rowCursor < len(rows) {
			return rows[m.rowCursor].Number, true
		}
	}
	return 0, false
}

// rowJob is the job of the focused Tracker row's PR, for the Rex-only p / x keys.
func (m Model) rowJob() (core.Job, bool) {
	n, ok := m.focusedRowNum()
	if !ok {
		return core.Job{}, false
	}
	return m.jobs.Get(n)
}

// selectedMuxRow is the Jobs tab's selected side-list row.
func (m Model) selectedMuxRow() (muxRow, bool) {
	rows := m.mergedRows()
	if m.muxSel < 0 || m.muxSel >= len(rows) {
		return muxRow{}, false
	}
	return rows[m.muxSel], true
}

// startTip is g's tip on the focused SELF row: what g would do there, if anything.
func startTip(m Model) string {
	r, ok := m.focusedSelf()
	if !ok || m.holds.HeldSet()[r.Number] {
		return ""
	}
	if j, ok := m.jobs.Get(r.Number); ok && j.IsActive() {
		if m.host.hasJobsTab() {
			return "" // already running: the Jobs tab has it
		}
		return "focus job"
	}
	return "start job"
}

// forceTip is G's tip: shown on a held PR with no active job, where g refuses.
func forceTip(m Model) string {
	r, ok := m.focusedSelf()
	if !ok || !m.holds.HeldSet()[r.Number] {
		return ""
	}
	if j, ok := m.jobs.Get(r.Number); ok && j.IsActive() && m.host.hasJobsTab() {
		return ""
	}
	return "force start"
}

// publishTip is p's tip on a job: push its change, or post a review job's review.
func publishTip(j core.Job) string {
	if j.Kind == "review" {
		return "post review"
	}
	return "push"
}

// muxEnterTip is enter's tip on the Jobs side list.
func muxEnterTip(m Model) string {
	r, ok := m.selectedMuxRow()
	switch {
	case !ok:
		return ""
	case !r.detached():
		return "focus"
	case m.host.hosts(r.job), strings.TrimSpace(r.job.SessionID) == "", m.relaunchPending(r.job.Number):
		return "" // in Rex, nothing to resume, or waiting for claude: enter only explains
	}
	return "re-attach"
}

// muxPushTip is p's tip on the Jobs side list: only a live job session takes a push.
func muxPushTip(m Model) string {
	r, ok := m.selectedMuxRow()
	if !ok || r.detached() || r.live.num == 0 {
		return ""
	}
	j, _ := m.jobs.Get(r.live.num)
	return publishTip(j)
}

// muxClearTip is x's tip on the Jobs side list: what x would do to the selected row.
func muxClearTip(m Model) string {
	r, ok := m.selectedMuxRow()
	switch {
	case !ok:
		return ""
	case r.detached():
		return "remove"
	case r.live.num == 0:
		return "close shell"
	}
	if j, ok := m.jobs.Get(r.live.num); ok && j.IsTerminal() {
		return "clear"
	}
	return "kill"
}

// anyTerminalJob reports whether X has something to clear.
func (m Model) anyTerminalJob() bool {
	for _, j := range m.jobs.List() {
		if j.IsTerminal() {
			return true
		}
	}
	return false
}

// trackerScrolls reports whether the Tracker body is taller than the window.
func (m Model) trackerScrolls() bool {
	_, _, maxScroll := m.scrollMetrics()
	return maxScroll > 0
}

// helpScrolls reports whether the help overlay is taller than the window.
func (m Model) helpScrolls() bool {
	_, _, maxScroll := m.helpViewMetrics()
	return maxScroll > 0
}

// atcShown reports whether the ATC tab has a board to act on.
func (m Model) atcShown() bool { return m.atc != nil && m.atcRead }

// bindings is the key table, in the order the help overlay lists it and the tip line
// shows it. It is filled in by init: its tips read the help overlay, which reads it.
var bindings []binding

func init() { bindings = keyTable() }

func keyTable() []binding {
	return []binding{
		// Tabs.
		{keys: []string{"1"}, label: "1", group: grpTabs, ctx: ctxTabs,
			help:   "Tracker tab.",
			tipFor: when(func(m Model) bool { return m.activeTab != tabTracker }, "Tracker"), prio: prioGlobal, everywhere: true},
		{keys: []string{"2", "t"}, label: "2", group: grpTabs, ctx: ctxTabs, host: jobsTabHost,
			help:   "Jobs tab (t too).",
			tipFor: when(func(m Model) bool { return m.activeTab != tabJobs }, "Jobs"), prio: prioGlobal, everywhere: true},
		{keys: []string{"3", "a"}, label: "3", group: grpTabs, ctx: ctxTabs,
			help:   "ATC tab (a too).",
			tipFor: when(func(m Model) bool { return m.activeTab != tabATC }, "ATC"), prio: prioGlobal, everywhere: true},
		{keys: []string{"tab", "shift+tab"}, label: "tab", group: grpTabs, ctx: ctxTabs | ctxATCFilter,
			help:   "Next tab; shift+tab the one before. Works while an ATC filter is typed, too.",
			tipFor: when(func(m Model) bool { return m.keyContext() == ctxATCFilter }, "leave"), prio: prioGlobal, everywhere: true},

		// Tracker: moving.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpTracker, ctx: ctxSections,
			help: "SECTION focus: move between SELF, 💬 and 🔁.",
			tip:  "section", prio: prioMove},
		{keys: []string{"right", "enter"}, label: "→/enter", group: grpTracker, ctx: ctxSections,
			help: "SECTION focus: focus the section's rows (a folded section opens, folding any other).",
			tip:  "open", prio: prioAction},
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpTracker, ctx: ctxRows,
			help:   "ROW focus: move the row cursor (the body scrolls to keep it in view).",
			tipFor: when(func(m Model) bool { return m.rowCount(m.expanded) > 1 }, "row"), prio: prioMove},
		{keys: []string{"left", "esc"}, label: "←/esc", group: grpTracker, ctx: ctxRows,
			help: "ROW focus: back to SECTION focus (a folded section folds again; SELF stays open).",
			tip:  "back", prio: prioMove},
		{keys: []string{"enter", "n"}, label: "enter/n", group: grpTracker, ctx: ctxRows,
			help:   "ROW focus: open the focused PR in the browser.",
			tipFor: when(func(m Model) bool { _, ok := m.focusedRowNum(); return ok }, "open PR"), prio: prioAction},
		{keys: []string{"pgup", "pgdown", "pgdn"}, label: "PgUp/PgDn", group: grpTracker, ctx: ctxTracker,
			help:   "Scroll the body a page (so does the wheel). Only the cursor keys move a cursor.",
			tipFor: when(Model.trackerScrolls, "scroll"), prio: prioScroll},
		{keys: []string{"home", "end"}, label: "Home/End", group: grpTracker, ctx: ctxTracker,
			help: "Top or bottom of the body."},
		{keys: []string{"r"}, label: "r", group: grpTracker, ctx: ctxTracker,
			help: "Gather now and restart the countdown.",
			tip:  "refresh", prio: prioGlobal, everywhere: true},
		{keys: []string{"e"}, label: "e", group: grpTracker, ctx: ctxTracker | ctxJobsList,
			help:   "Collector-error panel: the last gather failure, with the gh command and its stderr.",
			tipFor: when(func(m Model) bool { return m.collectErr != "" }, "error"), prio: prioAction},
		{keys: []string{"c"}, label: "c", group: grpTracker, ctx: ctxTracker,
			help:   "Clear the pinned merged/closed rows (🔀 / 🚪) above the sections.",
			tipFor: when(func(m Model) bool { return len(m.cached.MergedClosed) > 0 }, "clear merged"), prio: prioMore},

		// SELF row.
		{keys: []string{"space"}, label: "space", group: grpSelfRow, ctx: ctxSelfRow,
			help: "Flag or unflag the PR for a review-beg; flagging asks for the channel.",
			tipFor: func(m Model) string {
				r, ok := m.focusedSelf()
				if !ok {
					return ""
				}
				if _, flagged := m.begs.Flags[strconv.Itoa(r.Number)]; flagged {
					return "unflag beg"
				}
				return "flag beg"
			}, prio: prioAction},
		{keys: []string{"g"}, label: "g", group: grpSelfRow, ctx: ctxSelfRow,
			help:   "Start a job session for the PR now, whatever its state (a held PR refuses; see G). With Rex, on a PR whose job is running, focus its tab, or resume its ended session in a new one.",
			tipFor: startTip, prio: prioAction},
		{keys: []string{"G"}, label: "G", group: grpSelfRow, ctx: ctxSelfRow,
			help:   "Start a job session even though the PR is held.",
			tipFor: forceTip, prio: prioAction},
		{keys: []string{"h"}, label: "h", group: grpSelfRow, ctx: ctxSelfRow,
			help: "Hold or unhold the PR: a held PR gets no jobs and is not added to the merge queue (drafts are always held; ✋ marks both). From a shell: panopticon hold / unhold <pr>, and panopticon holds lists them. In a SELF row h is hold, not help: ? is help everywhere.",
			tipFor: func(m Model) string {
				r, ok := m.focusedSelf()
				switch {
				case !ok:
					return ""
				case m.holds.HeldSet()[r.Number]:
					return "unhold"
				}
				return "hold"
			}, prio: prioAction},
		{keys: []string{"p"}, label: "p", group: grpSelfRow, ctx: ctxSelfRow | ctxCommitRow, host: rexTabsHost,
			help: "Type the job's push instruction into its Rex tab (a review job's: post the review).",
			tipFor: func(m Model) string {
				if j, ok := m.rowJob(); ok {
					return publishTip(j)
				}
				return ""
			}, prio: prioAction},
		{keys: []string{"x"}, label: "x", group: grpSelfRow, ctx: ctxSelfRow | ctxCommitRow, host: rexTabsHost,
			help:   "Close the job's Rex tab and clear the job.",
			tipFor: when(func(m Model) bool { _, ok := m.rowJob(); return ok }, "clear job"), prio: prioMore},

		// Tracker: panels and other global keys.
		{keys: []string{"B"}, label: "B", group: grpBeg, ctx: ctxTracker,
			help: "Beg now: compose a review request for each channel's eligible flagged PRs (open, not approved, not begged today; Mon–Fri). Each tick does the same on its own.",
			tip:  "beg now", prio: prioGlobal, everywhere: true},
		{keys: []string{"d"}, label: "d", group: grpBeg, ctx: ctxTracker,
			help:   "Beg-review panel: the composed drafts, one per channel. Nothing is posted until you post it there.",
			tipFor: when(func(m Model) bool { return len(m.begDrafts) > 0 }, "beg drafts"), prio: prioAction},
		{keys: []string{"J"}, label: "J", group: grpTickets, ctx: ctxTracker,
			help: "Tickets panel: the ticketing provider's items, one per merged SELF PR it took up. Opens on the first item waiting on you.",
			tipFor: func(m Model) string {
				if m.ticketsAttention() > 0 {
					return "tickets waiting"
				}
				return "tickets"
			}, prio: prioMore},

		// Everywhere-ish.
		{keys: []string{"s"}, label: "s", group: grpSettings, ctx: ctxTracker | ctxJobsList | ctxATC,
			help: "Settings screen.",
			tip:  "settings", prio: prioMore, everywhere: true},
		{keys: []string{"?"}, label: "?", group: grpOverlays, ctx: ctxTracker | ctxJobsList | ctxATC,
			help: "This help, from every tab.",
			tip:  "help", prio: prioKeep},
		{keys: []string{"h"}, label: "h", group: grpOverlays, ctx: ctxSections | ctxRespRow | ctxCommitRow | ctxJobsList | ctxATC,
			help: "Help too, except in a SELF row (hold)."},
		{keys: []string{"q", "ctrl+c"}, label: "q", group: grpOverlays, ctx: ctxTracker | ctxATC,
			help: "Quit panopticon (ctrl+c too). Built-in job sessions end with it; Rex tabs keep running.",
			tip:  "quit", prio: prioKeep},
		{keys: []string{"ctrl+c"}, label: "ctrl+c", group: grpOverlays, ctx: ctxQuits,
			help: "Quit, from every panel and while typing; not on the Jobs tab (ctrl+q, then q)."},

		// Jobs tab: LIST focus.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help:   "LIST: select a session.",
			tipFor: when(func(m Model) bool { return len(m.mergedRows()) > 1 }, "select"), prio: prioMove},
		{keys: []string{"enter", "right"}, label: "enter/→", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help:   "LIST: focus the session's terminal; on a ◌ detached row, re-attach it (claude --resume).",
			tipFor: muxEnterTip, prio: prioAction},
		{keys: []string{"p"}, label: "p", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help:   "LIST: type the push instruction into the selected session (a review job's: post the review).",
			tipFor: muxPushTip, prio: prioAction},
		{keys: []string{"x"}, label: "x", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help:   "LIST: clear a finished job, kill a running session (its job stays), close a shell, or remove a detached job.",
			tipFor: muxClearTip, prio: prioAction},
		{keys: []string{"X"}, label: "X", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help:   "LIST: clear every finished job, detached ones included.",
			tipFor: when(Model.anyTerminalJob, "clear finished"), prio: prioMore},
		{keys: []string{"+"}, label: "+", group: grpJobs, ctx: ctxJobsList, host: jobsTabHost,
			help: "LIST: add a scratch $SHELL pane.",
			tip:  "shell", prio: prioMore},
		{keys: []string{"ctrl+q"}, label: "ctrl+q", group: grpJobs, ctx: ctxJobsList | ctxJobsTerm, host: jobsTabHost,
			help: "Back to the Tracker; sessions keep running. q does not quit from this tab.",
			tip:  "Tracker", prio: prioKeep},
		// Jobs tab: TERMINAL focus.
		{label: "any key", group: grpJobs, ctx: ctxJobsTerm, host: jobsTabHost,
			help: "TERMINAL: every key, paste and mouse event goes to the session, esc and the tab keys included.",
			tip:  "→ session", prio: prioAction},
		{keys: []string{"ctrl+b"}, label: "ctrl+b", group: grpJobs, ctx: ctxJobsTerm, host: jobsTabHost,
			help: "TERMINAL: back to LIST focus.",
			tip:  "list", prio: prioKeep},

		// ATC tab.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpATC, ctx: ctxATC | ctxATCFilter,
			help:   "Scroll the board and its history (also while a filter is typed).",
			tipFor: when(Model.atcShown, "scroll"), prio: prioMove},
		{keys: []string{"pgup", "pgdown", "pgdn"}, label: "PgUp/PgDn", group: grpATC, ctx: ctxATC | ctxATCFilter,
			help: "Scroll ten lines."},
		{keys: []string{"home", "end"}, label: "Home/End", group: grpATC, ctx: ctxATC | ctxATCFilter,
			help: "Top or bottom."},
		{keys: []string{"r"}, label: "r", group: grpATC, ctx: ctxATC,
			help:   "Read the board and the logs again.",
			tipFor: when(func(m Model) bool { return m.atc != nil }, "refresh"), prio: prioMore},
		{keys: []string{"/"}, label: "/", group: grpATC, ctx: ctxATC,
			help:   "Type a filter for the recent events. It searches every line of the log's tail, routine ones included, ignoring case.",
			tipFor: when(Model.atcShown, "filter events"), prio: prioAction},
		{keys: []string{"esc"}, label: "esc", group: grpATC, ctx: ctxATC | ctxATCFilter,
			help: "Clear the events filter (while typing: clear it and stop).",
			tipFor: func(m Model) string {
				if m.atcFiltering || m.atcFilter != "" {
					return "clear filter"
				}
				return ""
			}, prio: prioAction},
		{keys: []string{"enter"}, label: "enter", group: grpATC, ctx: ctxATCFilter,
			help: "Keep the typed filter and stop typing.",
			tip:  "keep filter", prio: prioKeep},
		{keys: []string{"backspace"}, label: "backspace", group: grpATC, ctx: ctxATCFilter,
			help: "Delete the filter's last character."},
		{label: "letters", group: grpATC, ctx: ctxATCFilter,
			help: "While a filter is typed, letters and digits are the filter's, not tab or action keys."},
		{keys: []string{"l"}, label: "l", group: grpATC, ctx: ctxATC,
			help: "Show or hide the leases that have lapsed or whose session is gone.",
			tipFor: func(m Model) string {
				switch {
				case !m.atcShown():
					return ""
				case m.atcLapsed:
					return "hide lapsed"
				}
				return "show lapsed"
			}, prio: prioMore},
		{keys: []string{"o"}, label: "o", group: grpATC, ctx: ctxATC,
			help:   "Open ATC's web dashboard; if none is running, start one (o again opens it).",
			tipFor: when(func(m Model) bool { return m.atc != nil }, "dashboard"), prio: prioMore},

		// Settings screen.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpSettings, ctx: ctxSettings,
			help: "Select a setting; its explanation shows below the list.",
			tip:  "select", prio: prioMove},
		{keys: []string{"left", "right"}, label: "←/→", group: grpSettings, ctx: ctxSettings,
			help: "Change the selected value: enums cycle, toggles flip, numbers step. On clone, open the path editor.",
			tipFor: func(m Model) string {
				switch i := m.settingsSel - numSettings; {
				case m.settingsSel == setRepo:
					return ""
				case m.settingsSel == setClone:
					return "edit"
				case i >= 0 && (i >= len(m.tickets.settings) || len(m.tickets.settings[i].Choices) == 0):
					return "" // a provider setting with nothing to step through
				}
				return "change"
			}, prio: prioAction},
		{keys: []string{"enter"}, label: "enter", group: grpSettings, ctx: ctxSettings,
			help: "Same as →."},
		{keys: []string{"s", "esc", "q"}, label: "s/esc", group: grpSettings, ctx: ctxSettings,
			help: "Close the settings screen.",
			tip:  "close", prio: prioKeep},
		// Clone-path editor.
		{label: "type", group: grpSettings, ctx: ctxClone,
			help: "Clone editor: type the path (a leading ~ is your home; empty turns the clone off)."},
		{keys: []string{"enter"}, label: "enter", group: grpSettings, ctx: ctxClone,
			help: "Clone editor: save the path.",
			tip:  "save", prio: prioKeep},
		{keys: []string{"esc"}, label: "esc", group: grpSettings, ctx: ctxClone,
			help: "Clone editor: cancel, keeping the old path.",
			tip:  "cancel", prio: prioKeep},

		// Tickets panel.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpTickets, ctx: ctxTickets,
			help:   "Select an item.",
			tipFor: when(func(m Model) bool { return len(m.tickets.items) > 1 }, "select"), prio: prioMove},
		{keys: []string{"enter"}, label: "enter", group: grpTickets, ctx: ctxTickets,
			help: "Run the selected item's first action.",
			tipFor: func(m Model) string {
				if it, ok := m.selectedTicket(); ok && m.tickets.p != nil && len(it.Actions) > 0 {
					return core.Asciiize(it.Actions[0].Label)
				}
				return ""
			}, prio: prioAction},
		{label: "item keys", group: grpTickets, ctx: ctxTickets,
			help: "The other keys the selected item offers; the tip line lists them."},
		{keys: []string{"o"}, label: "o", group: grpTickets, ctx: ctxTickets,
			help: "Open the selected item's page in the browser.",
			tipFor: func(m Model) string {
				if it, ok := m.selectedTicket(); ok && m.tickets.p != nil {
					if _, err := ticketURL(it.URL); err == nil {
						return "open page"
					}
				}
				return ""
			}, prio: prioMore},
		{keys: []string{"J", "esc", "q"}, label: "J/esc", group: grpTickets, ctx: ctxTickets,
			help: "Close the tickets panel.",
			tip:  "close", prio: prioKeep},

		// Beg-review panel and channel prompt.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpBeg, ctx: ctxBegReview,
			help:   "Beg review: select a draft.",
			tipFor: when(func(m Model) bool { return len(m.begDrafts) > 1 }, "select"), prio: prioMove},
		{keys: []string{"a", "enter"}, label: "a/enter", group: grpBeg, ctx: ctxBegReview,
			help: "Beg review: post the selected draft to its channel (beg-send decides: post, or a Slack draft).",
			tip:  "post", prio: prioAction},
		{keys: []string{"x"}, label: "x", group: grpBeg, ctx: ctxBegReview,
			help: "Beg review: discard the selected draft (another day can compose it again).",
			tip:  "discard", prio: prioAction},
		{keys: []string{"pgup", "pgdown", "pgdn"}, label: "PgUp/PgDn", group: grpBeg, ctx: ctxBegReview,
			help: "Beg review: scroll the message.",
			tip:  "scroll", prio: prioScroll},
		{keys: []string{"d", "esc", "q"}, label: "d/esc", group: grpBeg, ctx: ctxBegReview,
			help: "Close the beg-review panel.",
			tip:  "close", prio: prioKeep},
		{label: "type", group: grpBeg, ctx: ctxBegPrompt,
			help: "Channel prompt (after space flags a PR): type the channel."},
		{keys: []string{"enter"}, label: "enter", group: grpBeg, ctx: ctxBegPrompt,
			help:   "Channel prompt: flag the PR for that channel.",
			tipFor: when(func(m Model) bool { return strings.TrimSpace(m.begInput.Value()) != "" }, "flag"), prio: prioKeep},
		{keys: []string{"esc"}, label: "esc", group: grpBeg, ctx: ctxBegPrompt,
			help: "Channel prompt: cancel; the PR stays unflagged.",
			tip:  "cancel", prio: prioKeep},

		// Help overlay and error panel.
		{keys: []string{"up", "k", "down", "j"}, label: "↑/↓", group: grpOverlays, ctx: ctxHelp,
			help:   "Help: scroll a line (PgUp/PgDn a page, Home/End the ends, the wheel a page).",
			tipFor: when(Model.helpScrolls, "scroll"), prio: prioMove},
		{keys: []string{"pgup", "pgdown", "pgdn", "home", "end"}, label: "PgUp/PgDn", group: grpOverlays, ctx: ctxHelp,
			help:   "Help: a page; Home/End the top or the bottom.",
			tipFor: when(Model.helpScrolls, "page"), prio: prioScroll},
		{keys: []string{"?", "h", "esc", "q"}, label: "?/esc", group: grpOverlays, ctx: ctxHelp,
			help: "Close help (h and q too).",
			tip:  "close", prio: prioKeep},
		{keys: []string{"e", "esc", "q"}, label: "e/esc", group: grpOverlays, ctx: ctxError,
			help: "Close the collector-error panel.",
			tip:  "close", prio: prioKeep},
	}
}

// tip is one entry of the tip line.
type tip struct {
	label, text string
	prio        int
	rank        int // where on the line: this place's keys, the everywhere keys, leaving
}

func (t tip) String() string { return t.label + " " + t.text }

// tips lists the keys that do something where the next key goes: the bindings for this
// place and host whose tip is not empty for the model's state, plus the keys the
// selected ticket item offers. They are in table order, except that the keys that work
// everywhere (tabs, settings) come after this place's own, and leaving (help, quit,
// close) comes last.
func (m Model) tips() []tip {
	var out []tip
	for _, b := range m.tipBindings() {
		out = append(out, tip{b.label, b.tipText(m), b.prio, tipRank(b)})
	}
	if m.keyContext() == ctxTickets && m.tickets.p != nil {
		if it, ok := m.selectedTicket(); ok {
			// The first action is enter's; the item's own key for it is listed too.
			for _, a := range it.Actions {
				out = append(out, tip{core.Asciiize(a.Key), core.Asciiize(a.Label), prioAction, 0})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].rank < out[j].rank })
	return out
}

// tipBindings are the bindings the tip line shows now: those for the place the next key
// goes and this run's host whose tip is not empty in the model's state.
func (m Model) tipBindings() []binding {
	ctx, jobsTab := m.keyContext(), m.host.hasJobsTab()
	var out []binding
	for _, b := range bindings {
		if b.ctx&ctx != 0 && b.host.fits(jobsTab) && b.tipText(m) != "" {
			out = append(out, b)
		}
	}
	return out
}

// tipRank places a binding's tip on the line: this place's keys, then the everywhere
// keys, then the leaving ones (help, quit, close).
func tipRank(b binding) int {
	switch {
	case b.prio == prioKeep:
		return 2
	case b.everywhere:
		return 1
	}
	return 0
}

// tipSep separates the tip line's entries.
const tipSep = " · "

// tipLine is the one line of key tips at the foot of every screen: status on the left
// (the scroll position, or what a key just did) and, right-justified, the keys that work
// here. When they do not all fit, whole entries are dropped, the lowest priority first;
// the status goes before the top-priority keys do, and a status cut short is cut at a
// word. Never wider than budget.
func (m Model) tipLine(budget int, status string) string {
	return sgr(m.app.Color, "2", fitTips(m.tips(), status, budget))
}

// fitTips lays out the tip line (see tipLine) without color.
func fitTips(ts []tip, status string, budget int) string {
	status = strings.TrimRight(status, " ")
	if len(ts) == 0 {
		return clipWords(status, budget)
	}
	// Admission order: by priority, table order within one.
	order := make([]int, len(ts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return ts[order[a]].prio < ts[order[b]].prio })
	// fit admits tips in priority order while they fit in room, then lays them out in
	// table order. It reports how many it admitted.
	fit := func(room int) (string, int) {
		keep := make([]bool, len(ts))
		width, n := 0, 0
		for _, i := range order {
			w := visibleWidth(ts[i].String())
			if n > 0 {
				w += visibleWidth(tipSep)
			}
			if width+w > room {
				break
			}
			keep[i], width, n = true, width+w, n+1
		}
		var parts []string
		for i, t := range ts {
			if keep[i] {
				parts = append(parts, t.String())
			}
		}
		return strings.Join(parts, tipSep), n
	}
	if status != "" {
		// The whole status and every key.
		if right, n := fit(budget - visibleWidth(status) - 1); n == len(ts) {
			if line, ok := justifyEdges(status, right, budget); ok {
				return line
			}
		}
		// The status cut to half the line at most, and the keys by priority: the status
		// gives way before the top-priority keys do.
		st := clipWords(status, budget/2)
		if right, n := fit(budget - visibleWidth(st) - 1); n >= topTier(ts) {
			if line, ok := justifyEdges(st, right, budget); ok {
				return line
			}
		}
	}
	if right, n := fit(budget); n > 0 {
		return padLeftTo(right, budget)
	}
	return clipWords(ts[order[0]].String(), budget)
}

// topTier counts the tips of the best priority present: the ones the status gives way to.
func topTier(ts []tip) int {
	best, n := -1, 0
	for _, t := range ts {
		switch {
		case best < 0 || t.prio < best:
			best, n = t.prio, 1
		case t.prio == best:
			n++
		}
	}
	return n
}

// clipWords cuts s to at most w columns at a word boundary, marking the cut with "…".
func clipWords(s string, w int) string {
	if visibleWidth(s) <= w {
		return s
	}
	if w < 1 {
		return ""
	}
	lead := s[:len(s)-len(strings.TrimLeft(s, " "))]
	words := strings.Fields(s)
	out := ""
	for _, word := range words {
		next := word
		if out != "" {
			next = out + " " + word
		}
		if visibleWidth(lead+next)+1 > w { // room for the "…"
			break
		}
		out = next
	}
	if out == "" {
		return clampLine("…", w)
	}
	return lead + out + "…"
}

// pinFooter puts lines' last line (the tip line) on the window's last usable row: the
// lines above it are padded, or cut, to fill the rows the frame has (the window less the
// outer padding and one spare row, the same height every screen keeps). Before the first
// WindowSizeMsg there is no window: the lines are left as they are.
func (m Model) pinFooter(lines []string, vpad int) []string {
	if m.height <= 0 || len(lines) == 0 {
		return lines
	}
	rows := m.height - 2*vpad - 1
	if rows < 1 {
		rows = 1
	}
	body, footer := lines[:len(lines)-1], lines[len(lines)-1]
	if len(body) > rows-1 {
		body = body[:max(rows-1, 0)]
	}
	out := append([]string{}, body...)
	for len(out) < rows-1 {
		out = append(out, "")
	}
	return append(out, footer)
}
