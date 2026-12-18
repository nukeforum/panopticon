package tui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	zone "github.com/lrstanley/bubblezone/v2"
	"github.com/mattn/go-runewidth"

	"panopticon/internal/core"
	"panopticon/internal/wtstatus"
)

// Section palette. Muted 256-colors chosen to stay legible on both dark and light
// terminals: SELF is the primary (blue), the two notify lists are secondary
// (responses purple, commits teal), Jobs is a distinct accent (amber). Titles are
// bold in the same hue; a dim grey serves rules and secondary labels.
//
// lipgloss v2 dropped termenv and the per-renderer color profile: Style.Render emits
// the color's SGR unconditionally (no TTY auto-detection or stripping), so a plain
// package-level NewStyle() now produces the deterministic ANSI-256 SGR the old pinned
// colorRenderer forced. lipgloss.Color("39") maps to the ANSI-256 index (38;5;39),
// so the emitted bytes are unchanged. Emission is still gated per call on a.Color
// (see styled/sgr and begCheckbox), so PANOPTICON_COLOR=off produces ZERO SGR.
var (
	headerTitleStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("45")).Bold(true)

	selfBorderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
	selfTitleStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Bold(true)

	respBorderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("170"))
	respTitleStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("170")).Bold(true)

	commitBorderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("37"))
	commitTitleStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("37")).Bold(true)

	jobsBorderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("178"))
	jobsTitleStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("178")).Bold(true)

	ruleStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
)

// styled renders s with style only when color is on; otherwise it returns s
// verbatim so no SGR ever leaks with PANOPTICON_COLOR=off.
func styled(color bool, style lipgloss.Style, s string) string {
	if !color {
		return s
	}
	return style.Render(s)
}

// sgr wraps s in a raw SGR code when color is on (mirrors core.Green's precedent).
// Raw SGR is deterministic and width-safe: escRe/visibleWidth strip it entirely,
// so a wrapped glyph never changes a line's display width. Used for glyph/state
// tint where a whole-line lipgloss style would be overkill.
func sgr(color bool, code, s string) string {
	if !color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// escRe matches OSC (incl. OSC 8 hyperlinks) and any CSI sequence (SGR color,
// plus the cursor/erase sequences a terminal renderer emits) so width
// measurement ignores all zero-width control bytes.
var escRe = regexp.MustCompile("\x1b\\][^\a\x1b]*(?:\x1b\\\\|\a)|\x1b\\[[0-9;?]*[A-Za-z]")

// visibleWidth is the display width of s with escape sequences stripped.
func visibleWidth(s string) int { return core.DisplayWidth(escRe.ReplaceAllString(s, "")) }

// clampLine truncates s to a display width of max, treating OSC/SGR sequences as
// zero-width (copied verbatim) and re-closing an open SGR (e.g. bright-green) so a
// truncated line never leaks color. OSC 8 links sit at the row start and are never
// cut by a right-edge clamp. Fitting lines are returned unchanged.
func clampLine(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if visibleWidth(s) <= max {
		return s
	}
	var b strings.Builder
	width := 0
	openSGR := false
	var prev rune // last base rune, for VS16 (U+FE0F) width promotion (see core.DisplayWidth)
	i := 0
	for i < len(s) {
		if s[i] == 0x1b && i+1 < len(s) {
			if s[i+1] == '[' { // CSI — SGR color, or a bubblezone marker (…z), etc.
				j := i + 2
				// A CSI ends at the first final byte in 0x40–0x7E (covers 'm' for SGR
				// and 'z' for the zone marker) — never scan past it into content.
				for j < len(s) && !(s[j] >= 0x40 && s[j] <= 0x7e) {
					j++
				}
				if j < len(s) {
					j++
				}
				seq := s[i:j]
				b.WriteString(seq)
				// Only an SGR (final 'm') leaves color state that a truncation must
				// re-close; a zone marker is inert and never sets openSGR.
				if strings.HasSuffix(seq, "m") {
					openSGR = seq != "\x1b[0m" && seq != "\x1b[m"
				}
				i = j
				prev = 0
				continue
			}
			if s[i+1] == ']' { // OSC (e.g. OSC 8)
				j := i + 2
				for j < len(s) {
					if s[j] == 0x07 {
						j++
						break
					}
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
				b.WriteString(s[i:j])
				i = j
				prev = 0
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 0xFE0F { // VS16 → promote the preceding base to width 2 (matches DisplayWidth)
			if prev != 0 && runewidth.RuneWidth(prev) == 1 {
				if width+1 > max {
					break
				}
				width++
			}
			b.WriteString(s[i : i+size])
			i += size
			prev = 0
			continue
		}
		rw := runewidth.RuneWidth(r)
		if width+rw > max {
			break
		}
		b.WriteString(s[i : i+size])
		width += rw
		i += size
		prev = r
	}
	if openSGR {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

// padTo right-pads s with spaces to a display width of n, measuring by
// visibleWidth so SGR escapes and zero-width bubblezone markers count as nothing.
// (core.PadRight measures raw width and would over-count those escapes.)
func padTo(s string, n int) string {
	w := visibleWidth(s)
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}

// renderPanel draws a titled, bordered box of total display width innerW+4 around
// inner content lines. It is built entirely from strings using the width-aware
// helpers — NOT lipgloss box sizing — because SELF-table inner lines carry
// zero-width bubblezone markers that lipgloss's width measurement mis-counts
// (the same reason session_pane composes by concatenation). lipgloss is used only
// to color the marker-free border/title runs, so it never measures a marked
// string. Each inner line is clampLine'd to innerW (marker/SGR-safe) then padded
// to exactly innerW, so every emitted row is exactly innerW+4 wide with an intact
// right border.
func renderPanel(color bool, title string, titleStyle, borderStyle lipgloss.Style, inner []string, innerW int) []string {
	return renderPanelAnnotated(color, title, "", titleStyle, borderStyle, inner, innerW)
}

// renderPanelAnnotated is renderPanel with an optional right-aligned top-border
// annotation (topRight). The annotation is dim (rule color) and width-safe: the
// title always wins — if the title + annotation (plus one dash and the surrounding
// spaces) do not both fit, the annotation is clipped or dropped entirely and the
// plain title border is drawn. Every emitted row is exactly innerW+4 wide.
func renderPanelAnnotated(color bool, title, topRight string, titleStyle, borderStyle lipgloss.Style, inner []string, innerW int) []string {
	if innerW < 4 {
		innerW = 4
	}
	W := innerW + 4 // "│ " + innerW + " │"

	// Top border: "╭─ <title> ─…─╮", or with an annotation
	// "╭─ <title> ─…─ <annotation> ─╮" — both exactly W wide.
	t := clampLine(title, innerW-2)
	ann := ""
	if topRight != "" {
		// Reserve at least one dash between title and annotation; the title's cell is
		// fixed first, so a too-wide annotation is clipped (or dropped) — never the title.
		maxAnn := innerW - 4 - visibleWidth(t) - 1
		if maxAnn >= 1 {
			ann = clampLine(topRight, maxAnn)
		}
	}
	var top, bottom, lb, rb string
	if ann != "" {
		// "╭─ "(3) + t + " "(1) + dashes + " "(1) + ann + " ─╮"(3) == W.
		dashes := innerW - 4 - visibleWidth(t) - visibleWidth(ann)
		if dashes < 1 {
			dashes = 1
		}
		if color {
			top = borderStyle.Render("╭─ ") + titleStyle.Render(t) +
				borderStyle.Render(" "+strings.Repeat("─", dashes)+" ") +
				styled(color, ruleStyle, ann) + borderStyle.Render(" ─╮")
		} else {
			top = "╭─ " + t + " " + strings.Repeat("─", dashes) + " " + ann + " ─╮"
		}
	} else {
		dashes := innerW - 1 - visibleWidth(t)
		if dashes < 1 {
			dashes = 1
		}
		if color {
			top = borderStyle.Render("╭─ ") + titleStyle.Render(t) + borderStyle.Render(" "+strings.Repeat("─", dashes)+"╮")
		} else {
			top = "╭─ " + t + " " + strings.Repeat("─", dashes) + "╮"
		}
	}
	if color {
		bottom = borderStyle.Render("╰" + strings.Repeat("─", W-2) + "╯")
		bar := borderStyle.Render("│")
		lb, rb = bar+" ", " "+bar
	} else {
		bottom = "╰" + strings.Repeat("─", W-2) + "╯"
		lb, rb = "│ ", " │"
	}

	out := make([]string, 0, len(inner)+2)
	out = append(out, top)
	for _, raw := range inner {
		out = append(out, lb+padTo(clampLine(raw, innerW), innerW)+rb)
	}
	out = append(out, bottom)
	return out
}

// colorGlyphs tints the status/flag emoji in an already-sized cluster string.
// SGR-only, so the display width is unchanged (escRe strips it). Applied only when
// color is on and never to a bright-green "changed this cycle" row (whose whole-line
// green would be prematurely reset by a nested \x1b[0m).
func colorGlyphs(color bool, s string) string {
	if !color {
		return s
	}
	return glyphReplacer.Replace(s)
}

var glyphReplacer = strings.NewReplacer(
	"✅", "\x1b[32m✅\x1b[0m", // approved — green
	"🟢", "\x1b[32m🟢\x1b[0m", // merge-clean — green
	"🔴", "\x1b[31m🔴\x1b[0m", // changes requested — red
	"💥", "\x1b[31m💥\x1b[0m", // conflict — red
	"❌", "\x1b[31m❌\x1b[0m", // failing CI — red
	"⛔", "\x1b[31m⛔\x1b[0m", // blocked — red
	"🟡", "\x1b[33m🟡\x1b[0m", // unstable — amber
	"🕒", "\x1b[33m🕒\x1b[0m", // stale — amber
	"✉️", "\x1b[2m✉️\x1b[0m", // waiting feedback — dim
	"👀", "\x1b[2m👀\x1b[0m", // awaiting review — dim
	"❔", "\x1b[2m❔\x1b[0m", // unknown — dim
	"📝", "\x1b[2m📝\x1b[0m", // draft — dim
	"✋", "\x1b[33m✋\x1b[0m", // held (no auto-remediation) — amber
	"🚂", "\x1b[36m🚂\x1b[0m", // in / headed for the merge queue — cyan
	"⏳", "\x1b[2m⏳\x1b[0m", // a job panopticon starts once a slot is free — dim
	"👉", "\x1b[33m👉\x1b[0m", // the next step is yours — amber
)

// prStatusGlyphs assembles a PR row's right-hand status glyph cluster (plain, untinted):
// 📝 draft + Review + the settings-aware merge slot (st.Merge, see core.RowStatuses) +
// optional Flags + a ✋ when the PR is held (or a draft, which is auto-held). Shared by
// the SELF panel (which measures/tints it itself and appends the inline job glyph or
// st.Next) and — via prStatusLine — the mux PR-line above the emulator.
func prStatusGlyphs(r core.Row, st core.RowStatus, held bool) string {
	rv := ""
	if r.Draft {
		rv = "📝 "
	}
	merge := st.Merge
	if merge == "" {
		merge = r.Merge // a frameInput built without statuses (buildFrame always sets them)
	}
	rv += r.Review + " " + merge
	if r.Flags != "" {
		rv += " " + r.Flags
	}
	if held || r.Draft {
		rv += " ✋"
	}
	return rv
}

// prStatusLine is prStatusGlyphs tinted for display (colorGlyphs when color is on) — the
// shared Review+Merge+Flags(+✋) status line prepended above the emulator in the mux
// primary panel.
func prStatusLine(color bool, r core.Row, st core.RowStatus, held bool) string {
	return colorGlyphs(color, prStatusGlyphs(r, st, held))
}

// jobStateSGR is the SGR code tinting a job's inline glyph by lifecycle state:
// failed/cancelled red, needs-input amber, ready/pushed green/cyan, in-flight dim.
func jobStateSGR(j core.Job) string {
	switch j.State {
	case core.JobFailed, core.JobCancelled:
		return "31" // red
	case core.JobNeedsInput:
		return "33" // amber
	case core.JobReadyReview:
		return "36" // cyan
	case core.JobPushed, core.JobNoop:
		return "32" // green
	case core.JobPushing:
		return "36" // cyan
	default: // queued / running / retried
		return "2" // dim
	}
}

// colorJobGlyph returns core.JobGlyph(j) tinted by state (SGR-only, width-safe).
func colorJobGlyph(color bool, j core.Job) string {
	return sgr(color, jobStateSGR(j), core.JobGlyph(j))
}

// jobLivenessBadge returns the per-job liveness badge for a Jobs row's glyph, or "" when
// the job warrants none. `live` is whether the job's muxed session is currently running:
//   - live → a green "● live" badge;
//   - in an actively-processing state (queued/running/pushing) but NOT live → an amber
//     "⚠ no live session" marker — the dead/orphaned case (e.g. reloaded after a
//     restart) that lets the user spot a job that only LOOKS like it is working;
//   - needs_input / ready_review (waiting on the USER, not a process) and terminal
//     states → no badge; their glyph already conveys status, so a "stalled" marker
//     there would be a false alarm.
//
// beg jobs never carry a live badge; they are excluded from the stalled marker too. The
// badge is SGR-only, so escRe/visibleWidth strip it to its plain glyph for all width math.
// (Retained as a Phase-2 leftover — the Jobs accordion section it served was retired, so
// it has no current caller; the mux side-list shows liveness now.)
func jobLivenessBadge(color, live bool, j core.Job) string {
	if live {
		return sgr(color, "32", "● live")
	}
	if j.Kind != "beg" && j.InProgressProcessState() {
		return sgr(color, "33", "⚠ no live session")
	}
	return ""
}

// Accordion section indices (fixed render order). SELF (secSelf) is PINNED OPEN — it
// always renders as a full panel and never collapses to a bar. The other two
// (Responses / Commits) are the collapsible accordion: at most one of THOSE is expanded
// at a time (see Model.expanded, which is the row-focused section or -1). The Jobs
// section was retired in Phase 2 — jobs are now interactive muxed sessions on the Jobs
// tab; their status shows in the mux side-list and inline on each SELF row.
const (
	secSelf = iota
	secResp
	secCommits
	numSections
)

// frameInput bundles everything the frame renderer needs for one paint.
type frameInput struct {
	rm        core.RenderModel
	activeTab int  // top-of-screen tab (tabTracker/tabJobs) — drives the pinned tab bar
	noJobsTab bool // the host has no Jobs tab (rex): the tab bar leaves it out
	attention int  // amber Jobs-tab badge count (needs_input/ready_review/failed jobs)
	status    string
	countdown int
	interval  int
	cols      int
	jobs      []core.Job       // sorted list for the Jobs section
	jobsByNum map[int]core.Job // inline Table 1 annotation

	// Accordion / two-level-cursor state.
	secCursor int              // section-level highlight (0..numSections-1)
	expanded  int              // index of the single expanded section, or -1 = none
	rowCursor int              // focused row within the expanded section
	unseen    [numSections]int // per-section unseen counts (badge on COLLAPSED sections)

	viewing      bool   // v: show the expanded Jobs section's focused job summary/diff
	actionMsg    string // persistent job-status hint (bottom of the Jobs panel)
	transientMsg string // transient event confirmation (Jobs section line / top border)
	liveSessions int    // count of live remediation sessions (header indicator)

	// beg (review-request) flags for the SELF PR checkbox column.
	begFlags map[int]core.BegFlag // flagged SELF PRs (keyed by PR number)
	begToday string               // today's date (YYYY-MM-DD) for the begged-today mark

	// begDrafts is the count of composed beg messages awaiting review (the clock-driven
	// flow). When > 0 the pinned header shows a persistent "beg drafts: N ready (d)"
	// indicator pointing at the review panel.
	begDrafts int

	// ticketsWaiting counts the ticketing provider's items waiting on the user; when > 0
	// the pinned header shows "<ticketsTitle>: N waiting on you (J)".
	ticketsWaiting int
	ticketsTitle   string

	// statuses is the settings-aware status of each SELF and 🔁 row (core.RowStatuses):
	// the merge slot and the next-step tag a row without a job shows.
	statuses map[int]core.RowStatus

	// held is the set of EXPLICITLY-held SELF PRs (auto-remediation excluded). A draft
	// PR is also shown held (Row.Draft), so the SELF row marker is held[n] || r.Draft.
	held map[int]bool

	// worktrees maps a SELF PR's branch to its local worktree path (from the configured
	// clone). A branch with no entry renders "(no worktree)" on the row's second line.
	worktrees map[string]string

	// wtStatus maps a worktree path to its wtstatus verdict, shown after the path on
	// the SELF row's second line. A path with no entry shows no state.
	wtStatus map[string]wtstatus.Verdict

	// leaseWaits maps a SELF PR whose job is waiting for its leased worktree to the
	// lease reason (Model.leaseWaits).
	leaseWaits map[int]string

	// stalls is the last gather's stall verdict per SELF PR (Model.stalls).
	stalls map[int]core.StallVerdict
}

// sectionName is the human title of an accordion section (shared by the collapsed
// one-liner and the expanded panel title).
func sectionName(s int) string {
	switch s {
	case secSelf:
		return "SELF PRs"
	case secResp:
		return "💬 Responses to your comments (your PRs)"
	case secCommits:
		return "🔁 Your review may be addressed — new commits (others' PRs)"
	}
	return ""
}

// sectionStyles returns a section's (title, border) lipgloss styles.
func sectionStyles(s int) (lipgloss.Style, lipgloss.Style) {
	switch s {
	case secSelf:
		return selfTitleStyle, selfBorderStyle
	case secResp:
		return respTitleStyle, respBorderStyle
	case secCommits:
		return commitTitleStyle, commitBorderStyle
	}
	return selfTitleStyle, selfBorderStyle
}

// tabBar renders the pinned top-of-screen tab strip: "[ Tracker ●N ]  [ Jobs ●N ]  [ ATC ]"
// (no Jobs label when the host has no Jobs tab; the ATC label carries no badge).
// The active tab is bold+reversed (the collapsed-section-cursor idiom); an inactive
// tab's "●N" attention badge is amber. The badge (count of jobs needing attention) is
// shown on BOTH labels so it stays visible from the Tracker tab. Width-safe (clampLine
// to budget) and color-gated — zero SGR when color is off. Documented visual choice: the
// active label carries the badge inside its reverse run (no nested amber, to avoid an SGR
// reset breaking the reversed span); the reverse already draws the eye.
func tabBar(color bool, active, attention, budget int, jobsTab bool) string {
	badge := ""
	if attention > 0 {
		badge = fmt.Sprintf(" ●%d", attention)
	}
	plain := func(name string, isActive bool) string {
		if color && isActive {
			return lipgloss.NewStyle().Bold(true).Reverse(true).Render("[ " + name + " ]")
		}
		return "[ " + name + " ]"
	}
	label := func(name string, isActive bool) string {
		if !color {
			return "[ " + name + badge + " ]"
		}
		if isActive {
			return lipgloss.NewStyle().Bold(true).Reverse(true).Render("[ " + name + badge + " ]")
		}
		return "[ " + name + sgr(color, "1;33", badge) + " ]"
	}
	bar := " " + label("Tracker", active == tabTracker)
	if jobsTab {
		bar += "  " + label("Jobs", active == tabJobs)
	}
	bar += "  " + plain("ATC", active == tabATC)
	return clampLine(bar, budget)
}

// RenderFrame builds the dashboard frame, split into a PINNED header and a
// SCROLLABLE body. The header (title + status + rule) stays fixed at the top while
// View windows the body to the available height. The four sections (SELF, 💬
// responses, 🔁 commits, Jobs) form an ACCORDION: at most one is expanded (a full
// bordered panel with a ▾ disclosure and a row-cursor highlight); the rest render as
// compact one-line title bars (a ▸ disclosure, the section name, and — when there
// are unseen items — a "(N new)" badge). In SECTION focus (in.expanded < 0) the
// section-level cursor (> / reverse) marks in.secCursor. Column alignment uses
// width-formatted printf so OSC 8 / SGR escapes stay zero-width and column-safe, and
// panel interiors are pre-clamped so borders never overflow the budget. cursorRows
// returns the body-line index of each row in the EXPANDED section (in row order) so
// View can auto-follow the row cursor when scrolling. Bubble Tea owns painting,
// resize and synchronized output.
func RenderFrame(a *core.App, in frameInput) (header, body []string, cursorRows []int) {
	cols := in.cols
	if cols <= 0 {
		cols = 100
	}
	if cols < 60 {
		cols = 60
	}
	color := a.Color
	innerW := cols - 4 // panel border chrome: "│ " + inner + " │"
	if innerW < 10 {
		innerW = 10
	}
	rm := in.rm

	// Pinned header / status bar (never scrolls). The tab bar is the first pinned line,
	// above the title/status — visible on the Tracker tab (the Jobs tab renders it too,
	// in render()).
	header = append(header, tabBar(color, in.activeTab, in.attention, cols, !in.noJobsTab))
	header = append(header, styled(color, headerTitleStyle, fmt.Sprintf(" PANOPTICON    repo %s    @%s", a.RepoDisp, a.MeDisp)))
	header = append(header, fmt.Sprintf(" updated %s    collector: %s    next tick in %ds    interval %ds    autofix %s    sessions: %d live",
		orDash(rm.GeneratedAt), colorStatus(color, in.status), in.countdown, in.interval, a.AutoFix, in.liveSessions))
	// Persistent beg-drafts indicator (only when ≥1 draft awaits review) — its own pinned
	// line so it is never clipped by the width-filled status line above. Amber to match the
	// beg/Jobs accent; width-safe because paintLines clamps every line to the budget.
	if in.begDrafts > 0 {
		header = append(header, sgr(color, "1;178", fmt.Sprintf(" beg drafts: %d ready (d)", in.begDrafts)))
	}
	if in.ticketsWaiting > 0 {
		header = append(header, sgr(color, "1;178", fmt.Sprintf(" %s: %d waiting on you (J)", strings.ToLower(core.Asciiize(in.ticketsTitle)), in.ticketsWaiting)))
	}
	header = append(header, styled(color, ruleStyle, core.Hr(cols)))

	f := body // scrollable body accumulates below; alias kept for readability

	// merged/closed (dim, above the sections) — pinned until `c` clears them.
	for _, mc := range rm.MergedClosed {
		nlink := a.Link(mc.URL, "#"+strconv.Itoa(mc.Number))
		f = append(f, sgr(color, "2", fmt.Sprintf(" %s %s %s (dropped)", mc.Emoji, nlink, core.Trunc(core.Asciiize(mc.Title), cols-12))))
	}
	if len(rm.MergedClosed) > 0 {
		f = append(f, sgr(color, "2", "   (pinned — c to clear)"), "")
	}

	sectionFocus := in.expanded < 0
	for _, s := range []int{secSelf, secResp, secCommits} {
		// SELF is pinned open (always a full panel); a collapsible shows a panel only
		// when it is the row-focused (expanded) section.
		if s == secSelf || in.expanded == s {
			// Full bordered panel with a ▾ disclosure. Only the ROW-FOCUSED section
			// (in.expanded == s) carries a row cursor and contributes the scroll-follow
			// row indices; SELF, when shown but not row-focused, renders its rows plain.
			base := len(f)
			var panel []string
			var rows []int
			switch s {
			case secSelf:
				panel, rows = selfPanel(a, in, innerW)
			case secResp, secCommits:
				panel, rows = listPanel(a, in, s, innerW)
			}
			if in.expanded == s {
				for _, ri := range rows {
					cursorRows = append(cursorRows, base+ri)
				}
			}
			f = append(f, panel...)
			f = append(f, "")
		} else {
			// Collapsed: a one-line title bar.
			line, _ := collapsedSectionLine(a, in, s, sectionFocus, false, cols)
			f = append(f, line)
			f = append(f, "")
		}
	}

	// The transient event confirmation (cleared / beg / refresh / hold / opening / mux)
	// rides its own line at the bottom of the Tracker body — the accordion Jobs section
	// that used to host it was retired in Phase 2.
	if in.transientMsg != "" {
		f = append(f, " "+sgr(color, "2", clampLine(in.transientMsg, innerW)), "")
	}

	body = f
	return header, body, cursorRows
}

// collapsedSectionLine renders a collapsed section as a compact one-line title bar:
// the section-level cursor (> in SECTION focus on in.secCursor, else two spaces), a
// ▸ disclosure, the section name, and a "(N new)" unseen badge. The whole line wears
// the section's color (reverse+bold when the section cursor is on it). When
// hostTransient is set (the collapsed Jobs line and a pending transient) the
// transient is right-justified (dim) if it fits; the bool return reports whether it
// was placed. Width-safe: the content is clampLine'd to budget before styling.
func collapsedSectionLine(a *core.App, in frameInput, s int, sectionFocus, hostTransient bool, budget int) (string, bool) {
	color := a.Color
	focused := sectionFocus && in.secCursor == s
	cursor := "  "
	if focused {
		cursor = "> "
	}
	badge := ""
	if in.unseen[s] > 0 {
		badge = fmt.Sprintf("  (%d new)", in.unseen[s])
	}
	left := cursor + "▸ " + sectionName(s) + badge
	_, borderStyle := sectionStyles(s)
	render := func(txt string) string {
		if !color {
			return txt
		}
		st := borderStyle // the plain section accent (matches the expanded panel border)
		if focused {
			st = st.Bold(true).Reverse(true)
		}
		return st.Render(txt)
	}
	if hostTransient {
		right := clampLine(in.transientMsg, budget/2)
		if gap := budget - visibleWidth(left) - visibleWidth(right); gap >= 1 && visibleWidth(left) <= budget {
			return render(left) + strings.Repeat(" ", gap) + sgr(color, "2", right), true
		}
	}
	return render(clampLine(left, budget)), false
}

// selfPanel renders the EXPANDED SELF panel: the checkbox/# /Title/Status table with
// a row-cursor highlight on in.rowCursor and the SELF-PR beg-<n> checkbox zones
// preserved. It returns the panel lines and, for each SELF row (in Table1 order), its
// index within the returned slice (for scroll auto-follow). Layout mirrors the legacy
// panel with a leading 2-col row cursor absorbed into the width budget.
func selfPanel(a *core.App, in frameInput, innerW int) ([]string, []int) {
	color := a.Color
	rm := in.rm
	rowFocus := in.expanded == secSelf // SELF has the row cursor only when row-focused
	const selfLeadW = 2                // "> " / "  " row cursor
	const selfCheckboxW = 3            // "[ ]" / "[x]" / "[.]"
	const selfNumW = 6
	const selfSepsW = 3 // three single-space column separators
	rightVis := make([]string, len(rm.Table1))
	maxRightW := 0
	for i, r := range rm.Table1 {
		// Right-hand status cluster: the shared PR glyphs (📝 draft + Review + Merge +
		// Flags + ✋ held), plus this Tracker view's inline job glyph when a job exists for
		// the PR, else its next-step tag (the mux PR-line uses prStatusLine, without either).
		st := in.statuses[r.Number]
		rv := prStatusGlyphs(r, st, in.held[r.Number])
		if j, ok := in.jobsByNum[r.Number]; ok {
			rv += "  " + core.JobGlyph(j)
		} else if st.Next != "" {
			rv += "  " + st.Next
		}
		rv += stallBadge(in.stalls, r.Number)
		rightVis[i] = rv
		if w := core.DisplayWidth(rv); w > maxRightW {
			maxRightW = w
		}
	}
	rightW := maxRightW
	if statusW := core.DisplayWidth("Status"); rightW < statusW {
		rightW = statusW
	}
	titlew := innerW - selfLeadW - selfCheckboxW - selfNumW - selfSepsW - rightW
	if titlew < 10 {
		titlew = 10
	}
	var self []string
	var rowIdx []int
	// Header: 2-col cursor placeholder + 3-col checkbox placeholder aligns the # column.
	self = append(self, sgr(color, "2", "  "+"   "+" "+fmt.Sprintf("%-6s", "#")+" "+
		fmt.Sprintf("%-*s", titlew, "Title")+" "+"Status"))
	// subIndent aligns the row's second line (the worktree dir) under the Title column:
	// cursor + checkbox + " " + # + " ".
	subIndent := selfLeadW + selfCheckboxW + 1 + selfNumW + 1
	for i, r := range rm.Table1 {
		if i > 0 {
			self = append(self, "") // blank interior line between data rows (de-crowd)
		}
		rowIdx = append(rowIdx, len(self))
		cursor := "  "
		if rowFocus && i == in.rowCursor {
			cursor = sgr(color, "1;36", "> ") // row cursor — bright cyan
		}
		numcell := a.Link(r.URL, fmt.Sprintf("%-6s", strconv.Itoa(r.Number)))
		title := core.PadRight(core.Trunc(core.Asciiize(r.Title), titlew), titlew)
		cb := begCheckbox(a, r.Number, in.begFlags, in.begToday)
		if zone.DefaultManager != nil {
			cb = zone.Mark("beg-"+strconv.Itoa(r.Number), cb)
		}
		rv := rightVis[i]
		if !r.Changed {
			rv = colorGlyphs(color, rv)
		}
		line := cursor + cb + " " + numcell + " " + title + " " + rv
		if r.Changed {
			line = a.Green(line)
		}
		self = append(self, line)
		// Second line: the worktree directory for the PR's branch, dimmed. Always shown;
		// "(no worktree)" when the branch has no checked-out worktree (or none is resolvable).
		self = append(self, selfWorktreeLine(a, r, in.worktrees, in.wtStatus, in.leaseWaits, subIndent, innerW))
		// Third line, only on a stalled PR: why it may be held.
		if l, ok := selfStallLine(a, in.stalls, r.Number, subIndent, innerW); ok {
			self = append(self, l)
		}
	}
	if len(rm.Table1) == 0 {
		self = append(self, " (no open SELF PRs)")
	}
	// Context-sensitive shortcuts on their own bottom-right row — only when SELF is the
	// row-focused panel (shown-but-not-focused SELF carries no shortcut row).
	if rowFocus {
		self = append(self, "")
		self = append(self, shortcutRow(color, panelShortcuts(secSelf), innerW))
	}
	// SELF is pinned open, so it uses the ▾ disclosure always; in SECTION focus with the
	// section cursor on SELF it also wears the "> " section cursor (mirrors the bars).
	title := "▾ SELF PRs"
	if in.expanded < 0 && in.secCursor == secSelf {
		title = "> ▾ SELF PRs"
	}
	panel := renderPanel(color, title, selfTitleStyle, selfBorderStyle, self, innerW)
	for i := range rowIdx {
		rowIdx[i]++ // renderPanel prepends one top-border line
	}
	return panel, rowIdx
}

// selfWorktreeLine builds a SELF row's dimmed second line: the local worktree path for
// the PR's branch (home abbreviated to ~) followed by its wtstatus state once known, or
// "(no worktree)" when the branch has no resolvable worktree. When the PR's job is
// waiting for the worktree to be free, that note and the lease reason replace the state.
// Indented under the Title column and truncated to the panel width.
func selfWorktreeLine(a *core.App, r core.Row, worktrees map[string]string,
	status map[string]wtstatus.Verdict, leaseWaits map[int]string, indent, innerW int) string {
	text := "(no worktree)"
	if p := worktrees[r.Branch]; p != "" {
		v, ok := status[p]
		suffix := worktreeStateSuffix(v, ok)
		if why, waiting := leaseWaits[r.Number]; waiting {
			suffix = " · busy, job waits: " + why
		}
		text = core.AbbrevHome(p) + suffix
	}
	avail := innerW - indent
	if avail < 4 {
		avail = 4
	}
	text = core.Trunc(text, avail)
	return strings.Repeat(" ", indent) + sgr(a.Color, "2", text)
}

// listPanel renders an EXPANDED 💬/🔁 list panel (# + Title) with a row-cursor
// highlight on in.rowCursor. It returns the panel lines and each row's index within
// the slice (for scroll auto-follow). A leading 2-col row cursor is absorbed into the
// title width budget.
func listPanel(a *core.App, in frameInput, s, innerW int) ([]string, []int) {
	color := a.Color
	var rows []core.ListRow
	if s == secResp {
		rows = in.rm.Responses
	} else {
		rows = in.rm.Commits
	}
	titleStyle, borderStyle := sectionStyles(s)
	// A 🔁 row with a review job carries the job's inline glyph after its title (as a
	// SELF row does), else its next-step tag (a re-review waiting for a slot); the widest
	// one is reserved out of the title column so rows align. tinted is the coloured form.
	glyphs := make([]string, len(rows))
	tinted := make([]string, len(rows))
	glyphW := 0
	if s == secCommits {
		for i, r := range rows {
			if j, ok := in.jobsByNum[r.Number]; ok {
				glyphs[i] = "  " + core.JobGlyph(j)
				tinted[i] = "  " + colorJobGlyph(color, j)
			} else if next := in.statuses[r.Number].Next; next != "" {
				glyphs[i] = "  " + next
				tinted[i] = "  " + colorGlyphs(color, next)
			}
			if w := core.DisplayWidth(glyphs[i]); w > glyphW {
				glyphW = w
			}
		}
	}
	listTitlew := innerW - 9 - glyphW // 2-col cursor + # (6) + space
	if listTitlew < 14 {
		listTitlew = 14
	}
	var inner []string
	var rowIdx []int
	inner = append(inner, sgr(color, "2", "  "+fmt.Sprintf("%-6s", "#")+" "+fmt.Sprintf("%-*s", listTitlew, "Title")))
	for i, r := range rows {
		if i > 0 {
			inner = append(inner, "")
		}
		rowIdx = append(rowIdx, len(inner))
		cursor := "  "
		if i == in.rowCursor {
			cursor = sgr(color, "1;36", "> ")
		}
		numcell := a.Link(r.URL, fmt.Sprintf("%-6s", strconv.Itoa(r.Number)))
		title := fmt.Sprintf("%-*s", listTitlew, core.Trunc(core.Asciiize(r.Title), listTitlew))
		line := cursor + numcell + " " + title
		if glyphs[i] != "" {
			if r.New {
				line += glyphs[i] // the whole line goes green below
			} else {
				line += tinted[i]
			}
		}
		if r.New {
			line = a.Green(line)
		}
		inner = append(inner, line)
	}
	if len(rows) == 0 {
		inner = append(inner, sgr(color, "2", "  (none)"))
	}
	// A list panel is only rendered when it is the row-focused (expanded) section, so it
	// always carries its bottom-right context shortcuts.
	inner = append(inner, "")
	inner = append(inner, shortcutRow(color, panelShortcuts(s), innerW))
	panel := renderPanel(color, "▾ "+sectionName(s), titleStyle, borderStyle, inner, innerW)
	for i := range rowIdx {
		rowIdx[i]++
	}
	return panel, rowIdx
}

// colorStatus tints the collector status token: green when healthy, red on error,
// dim while a tick is in flight. SGR-only and gated on color.
func colorStatus(color bool, s string) string {
	if !color {
		return s
	}
	switch {
	case strings.HasPrefix(s, "ERROR"):
		return sgr(color, "31", s)
	case s == "ok":
		return sgr(color, "32", s)
	default:
		return sgr(color, "2", s)
	}
}

// panelShortcuts returns the context-sensitive row-action key hint for the ROW-FOCUSED
// section s — the keys that act on the focused row / list. It carries ONLY panel-local
// keys; the TUI-wide/global keys (r/B/s/h/q) live on the scroll-indicator line
// (right-justified) and in the `h` help overlay. `n` (the universal "open this PR's
// URL" key) appears on every panel.
func panelShortcuts(s int) string {
	switch s {
	case secSelf:
		return "space beg · h hold · n/enter open"
	case secResp, secCommits:
		return "n/enter open"
	}
	return ""
}

// shortcutRow renders sc as a panel inner line right-justified within innerW, dimmed
// (color-gated) and width-safe: sc is clampLine'd to innerW first so it never overflows
// the panel's inner width, then left-padded to sit flush at the panel's right edge.
func shortcutRow(color bool, sc string, innerW int) string {
	sc = clampLine(sc, innerW)
	return sgr(color, "2", padLeftTo(sc, innerW))
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// begCheckbox renders one SELF PR's beg checkbox: "[ ]" unflagged (dim), "[x]"
// flagged (bright-cyan accent), "[.]" already-begged-today (greyed/dim). The glyph
// itself is always plain-width ASCII (3 cols) so the column budget holds regardless
// of color gating; only the SGR wrappers are gated on a.Color.
func begCheckbox(a *core.App, number int, flags map[int]core.BegFlag, today string) string {
	f, ok := flags[number]
	if !ok {
		return sgr(a.Color, "2", "[ ]") // unflagged — dim
	}
	if today != "" && f.LastBegOn == today {
		return sgr(a.Color, "2", "[.]") // begged today — greyed
	}
	return sgr(a.Color, "96", "[x]") // flagged — bright-cyan accent
}
