package tui

import (
	"fmt"
	"strings"

	"panopticon/internal/core"
)

// help.go draws the help overlay (h / ?) and `panopticon --help`'s key list from the key
// table (bindings.go): each help section is a short account of a topic and the keys
// whose group it is.

// helpGroup is a section of the help overlay.
type helpGroup int

const (
	grpTabs helpGroup = iota
	grpTracker
	grpSelfRow
	grpJobs
	grpLifecycle
	grpATC
	grpSettings
	grpTickets
	grpBeg
	grpHosting
	grpOverlays
)

// helpSection is one section of the help overlay: its title, what it says before its
// keys, and the host it applies to.
type helpSection struct {
	group helpGroup
	title string
	host  hostNeed
	intro func(m Model) []string
}

// helpSections are the help overlay's sections, in order. Each says what someone running
// panopticon needs to know about the topic, tersely, with the doc that has the rest.
var helpSections = []helpSection{
	{group: grpTabs, title: "Tabs", intro: func(m Model) []string {
		if !m.host.hasJobsTab() {
			return []string{"Tracker: your PRs and what each one needs. Job sessions run in Rex tabs here (see Hosting), so there is no Jobs tab. ATC: who is building and working where on this machine. ●N on the Tracker label counts the jobs that are running, need input, are ready for you, or failed."}
		}
		return []string{"Tracker: your PRs and what each one needs. Jobs: the claude session each job runs in. ATC: who is building and working where on this machine. ●N on the tab labels counts the jobs that are running, need input, are ready for you, or failed."}
	}},
	{group: grpTracker, title: "Tracker tab", intro: func(Model) []string {
		return []string{
			"SELF PRs (yours) is always open, its title counting them. 💬 lists replies to your comments on your PRs, 🔁 the PRs you reviewed that got new commits; each folds to one line with an (N new) count, and one at a time is open. SECTION focus moves between the sections, ROW focus within one. 🔀 / 🚪 rows above them merged or closed, and stay until c. The header counts beg drafts to review, ticket items waiting on you, and live sessions.",
			"The line at the foot of every screen shows the keys that work there and then.",
		}
	}},
	{group: grpSelfRow, title: "SELF row", intro: func(Model) []string {
		return []string{"A row is the beg checkbox, the PR, its status glyphs (legend below) and its job's glyph; under it, the PR's worktree and its state."}
	}},
	{group: grpJobs, title: "Jobs tab", host: jobsTabHost, intro: func(Model) []string {
		return []string{"Each job is a live claude session. LIST focus picks one, TERMINAL focus types into it, and the top border says which. A ◌ detached row is a job with no session (it ended, or panopticon restarted): enter resumes it."}
	}},
	{group: grpLifecycle, title: "Jobs: what they do", intro: func(m Model) []string {
		push := "p on its Jobs row"
		clear := "x clears a job and ends its session; X, on the Jobs tab, clears every finished one."
		if !m.host.hasJobsTab() {
			push = "p on its SELF row"
			clear = "x on its row clears a job and closes its Rex tab."
		}
		return []string{
			"A job starts when a SELF PR needs one, one per PR, up to max jobs: rebase for a merge conflict, ci for a failing check (it fixes the branch, or retries a flaky build), feedback for requested changes, stalled for a stalled PR an agent can move (it follows the playbook file and claims the PR's stall ticket; a ticket another agent claimed keeps it off). review starts when a PR you reviewed gets a new commit (auto-review). g starts one by hand. A held or draft PR gets none, nor does one whose worktree another session is using.",
			"autofix decides how far a job goes: off starts none; confirm (the default) prepares the change and stops; auto pushes it. The session reports its state: ⏸ needs input (only when you must decide or act), 📄 ready (" + push + " pushes it, or posts the review), ✅ pushed or nothing to do (cleared on the next tick), ⚠ failed.",
			clear + " A job is cleared by itself once its PR is merged or closed. From a shell, panopticon jobs lists them and panopticon cancel <n> cancels one. Docs: internal/core/jobs.md.",
		}
	}},
	{group: grpATC, title: "ATC tab", intro: func(Model) []string {
		return []string{"What air traffic control knows about this machine's Claude Code sessions, read-only: running builds and who waits for a slot, the worktrees and emulators in use, free disk and whether it is holding builds back; below, what its logs say happened lately. Read every 3 s while shown. Docs: internal/atc/README.md."}
	}},
	{group: grpSettings, title: "Settings (s)", intro: func(Model) []string {
		return []string{"Each change applies at once and is saved to config.json; at startup a PANOPTICON_* env var still wins over it."}
	}},
	{group: grpTickets, title: "Tickets panel (J)", intro: func(Model) []string {
		return []string{"panopticon updates no ticketing system itself: each merged SELF PR goes to the ticketing provider chosen on the settings screen (tickets), and its items show here. The keys an item offers come from the provider. Docs: ticketing/README.md."}
	}},
	{group: grpBeg, title: "Review-beg", intro: func(Model) []string {
		return []string{"Flag a SELF PR (space, or click its [ ]) to ask a Slack channel for reviews. On weekdays each tick composes one draft per channel for the flagged PRs that are open, not approved and not begged today; nothing is posted until you post it in d. Docs: internal/core/beg.md."}
	}},
	{group: grpHosting, title: "Hosting: built-in or Rex", intro: func(m Model) []string {
		now := "built-in (the Jobs tab)"
		if !m.host.hasJobsTab() {
			now = "Rex tabs"
		}
		return []string{fmt.Sprintf("Job sessions run in the built-in multiplexer, on the Jobs tab, or, when watch runs in a Rex pane, as Rex tabs: then there is no Jobs tab, and g / p / x on a SELF row (p / x on a 🔁 row) act on the job's tab. Quitting ends built-in sessions; Rex tabs keep running and the next watch adopts them. PANOPTICON_MUX_BACKEND=pty or rex picks one. This run: %s. Docs: internal/tui/README.md.", now)}
	}},
	{group: grpOverlays, title: "Help and panels", intro: func(Model) []string {
		return []string{"Mouse: the wheel scrolls a page; a click on a SELF row's [ ] flags it for a beg; in TERMINAL focus the mouse goes to the session."}
	}},
}

// helpKeyW is the help overlay's key column width.
const helpKeyW = 11

// helpPanel builds the full-screen help overlay: each help section's account and the
// keys of its group that this run's host has (from the key table), then the settings,
// the glyph legend (core.WatchKeyBlock, then the stalled line) and the docs. Boxed in the SELF panel's
// style; long rows wrap with a hanging indent. Bound to h / ?.
func (m Model) helpPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4 // panel chrome: "│ " + inner + " │"
	if innerW < 10 {
		innerW = 10
	}
	jobsTab := m.host.hasJobsTab()
	var inner []string
	for _, sec := range helpSections {
		if !sec.host.fits(jobsTab) {
			continue
		}
		inner = append(inner, sgr(color, "1", sec.title))
		for _, p := range sec.intro(m) {
			inner = append(inner, helpPara(p, innerW)...)
		}
		for _, b := range bindings {
			if b.group == sec.group && b.host.fits(jobsTab) {
				inner = append(inner, helpRow(b.label, b.help, helpKeyW, innerW)...)
			}
		}
		if sec.group == grpSettings {
			for _, st := range m.settingList() {
				inner = append(inner, helpRow(st.label, st.desc, 14, innerW)...)
			}
		}
		inner = append(inner, "")
	}
	inner = append(inner, sgr(color, "1", "Glyph legend"))
	for _, ln := range strings.Split(core.WatchKeyBlock, "\n") {
		inner = append(inner, core.WrapWidth(ln, innerW)...)
	}
	inner = append(inner, core.WrapWidth(stallLegend, innerW)...)
	return renderPanel(color, helpTitle, selfTitleStyle, selfBorderStyle, inner, innerW)
}

// helpTitle is the help overlay's panel title.
const helpTitle = "Help: keys, topics & glyph legend"

// KeyReference is the key list `panopticon --help` prints: every binding in the key
// table, by help section, wrapped to width. Keys one host lacks are marked.
func KeyReference(width int) string {
	var out []string
	for _, sec := range helpSections {
		var rows []string
		for _, b := range bindings {
			if b.group != sec.group {
				continue
			}
			desc := b.help
			switch {
			case b.host == jobsTabHost && sec.host != jobsTabHost:
				desc += " (Built-in hosting only.)"
			case b.host == rexTabsHost:
				desc += " (Rex hosting only.)"
			}
			rows = append(rows, helpRow(b.label, desc, helpKeyW, width)...)
		}
		if len(rows) == 0 {
			continue
		}
		title := sec.title
		if sec.host == jobsTabHost {
			title += " (built-in hosting)"
		}
		out = append(out, title)
		out = append(out, rows...)
	}
	return strings.Join(out, "\n") + "\n"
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
