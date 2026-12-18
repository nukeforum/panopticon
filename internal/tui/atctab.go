package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/atc"
	"panopticon/internal/core"
)

// The ATC tab: what air traffic control (internal/atc) knows about the machine's Claude
// Code sessions — running builds and who waits for a slot, worktrees and emulators in
// use, free disk, and under those what its logs say happened lately (waits, the build
// limit, emulator restarts and memory, recent events). Read-only: it shows a Snapshot and
// a History and changes nothing.

const (
	// atcRefreshSeconds is how often the board is re-read while the ATC tab is shown.
	atcRefreshSeconds = 3
	// atcHistorySeconds is how often the history is: it reads megabytes of logs and
	// changes slowly, so it does not ride on the board's read.
	atcHistorySeconds = 30
	atcEventRows      = 40 // events listed while nothing is searched for
	atcLimitRows      = 5
	atcSparkWidth     = 24
)

type atcSnapshotMsg struct {
	snap atc.Snapshot
	err  error
}

type atcHistoryMsg struct{ hist atc.History }

// atcCmd reads the board off the UI goroutine (it reads the process table and asks adb).
func (m Model) atcCmd() tea.Cmd {
	env := m.atc
	if env == nil {
		return nil
	}
	return func() tea.Msg {
		snap, err := env.Snapshot()
		return atcSnapshotMsg{snap: snap, err: err}
	}
}

// refreshATC starts a board read unless one is already under way.
func (m *Model) refreshATC() tea.Cmd {
	if m.atc == nil || m.atcLoading {
		return nil
	}
	m.atcLoading = true
	return m.atcCmd()
}

// refreshATCHistory starts a read of the history unless one is already under way.
func (m *Model) refreshATCHistory() tea.Cmd {
	env := m.atc
	if env == nil || m.atcHistLoading {
		return nil
	}
	m.atcHistLoading, m.atcHistTick = true, m.atcTick
	return func() tea.Msg { return atcHistoryMsg{hist: env.History()} }
}

func (m *Model) switchToATC() tea.Cmd {
	m.viewing = false
	m.activeTab = tabATC
	m.muxTermFocus = false
	board := m.refreshATC()
	if m.atcHistRead && m.atcTick-m.atcHistTick < atcHistorySeconds {
		return board // read while the tab was last open, and still fresh
	}
	return tea.Batch(board, m.refreshATCHistory())
}

// handleATCKey routes keys on the ATC tab: the events filter while it is being typed,
// then the global overlays, tab switching, refresh, the toggles and scrolling.
func (m Model) handleATCKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if m.atcFiltering {
		switch {
		case key == "esc":
			m.atcFilter, m.atcFiltering = "", false
			return m, nil
		case key == "enter":
			m.atcFiltering = false
			return m, nil
		case key == "backspace":
			if runes := []rune(m.atcFilter); len(runes) > 0 {
				m.atcFilter = string(runes[:len(runes)-1])
			}
			return m, nil
		case msg.Text != "": // letters and digits are the filter's now, not the tabs'
			m.atcFilter += msg.Text
			return m, nil
		}
		// Keys that type nothing (arrows, PgUp, tab, ctrl+c) do what they always do.
	}
	switch key {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?", "h":
		m.helpOpen, m.helpScroll = true, 0
	case "s":
		m.settingsOpen, m.settingsSel = true, 0
	case "r":
		return m, tea.Batch((&m).refreshATC(), (&m).refreshATCHistory())
	case "/":
		m.atcFiltering = true
		_, _, m.atcScroll = m.atcBody() // bring what is being filtered into view
	case "esc":
		m.atcFilter = ""
	case "l":
		m.atcLapsed = !m.atcLapsed
	case "o":
		return (&m).openDashboard()
	case "up", "k":
		m.atcScroll--
	case "down", "j":
		m.atcScroll++
	case "pgup":
		m.atcScroll -= 10
	case "pgdown", "pgdn":
		m.atcScroll += 10
	case "home":
		m.atcScroll = 0
	case "end":
		m.atcScroll = 1 << 30 // clamped when drawn
	default:
		if cmd, ok := (&m).tabSwitchKey(key); ok {
			m.atcFiltering = false // the filter stays; the keyboard is the other tab's now
			return m, cmd
		}
	}
	if m.atcScroll < 0 {
		m.atcScroll = 0
	}
	return m, nil
}

// openDashboard opens the web dashboard in the browser. When none is running it starts
// one and says so: it takes a moment to listen, so the page is opened by the next press.
func (m *Model) openDashboard() (tea.Model, tea.Cmd) {
	if m.atc == nil {
		return *m, nil
	}
	if url := m.atc.DashboardURL(); url != "" {
		return *m, openURLCmd(url)
	}
	if _, err := m.atc.StartDashboard(); err != nil {
		m.setTransient("ATC dashboard: " + err.Error())
	} else {
		m.setTransient("starting the ATC dashboard — press o again to open it")
	}
	return *m, nil
}

// atcBody is the tab's content: the pinned header, the scrolled body (the board, then
// the history), and the body row at which the events begin.
func (m Model) atcBody() (header, body []string, eventsAt int) {
	color := m.app.Color
	show := atcShow{lapsed: m.atcLapsed, filter: m.atcFilter, filtering: m.atcFiltering}
	header, body = atcLines(m.atcSnap, show, color)
	if !m.atcHistRead {
		return header, append(body, "", sgr(color, "1", " HISTORY"), "   reading the logs…"), len(body) + 1
	}
	history, at := atcHistoryLines(m.atcHist, m.atcSnap, show, color)
	return header, append(body, history...), len(body) + at
}

// atcView is the ATC tab's lines: the tab bar and a summary pinned on top, then as much
// of the board and the history as fits, scrolled by atcScroll, then the tip line. Its
// status is the filter being typed, else what a key just did (o starting the dashboard),
// after the visible row span when the content scrolls.
func (m Model) atcView(budget, vpad int) []string {
	color := m.app.Color
	lines := []string{tabBar(color, m.activeTab, m.attentionCount(), budget, m.host.hasJobsTab())}
	switch {
	case m.atc == nil:
		return append(lines, "", " ATC is not available in this run.", m.tipLine(budget, m.transientStatus()))
	case m.atcErr != "":
		lines = append(lines, sgr(color, "1;31", " ATC: could not read the board — "+m.atcErr))
	case !m.atcRead:
		return append(lines, "", " Reading the board…", m.tipLine(budget, m.transientStatus()))
	}
	header, body, _ := m.atcBody()
	lines = append(lines, header...)
	room := len(body)
	if m.height > 0 {
		// The window less the tip line and the spare row every screen keeps (pinFooter).
		room = max(m.height-len(lines)-2*vpad-2, 1)
	}
	start := min(m.atcScroll, max(len(body)-room, 0))
	end := min(start+room, len(body))
	lines = append(lines, body[start:end]...)
	status := m.transientStatus()
	if m.atcFiltering {
		status = " filter: " + m.atcFilter + "▏"
	}
	if end < len(body) || start > 0 {
		if status != "" {
			status = " ·" + status
		}
		status = fmt.Sprintf(" rows %d–%d of %d", start+1, end, len(body)) + status
	}
	return append(lines, m.tipLine(budget, status))
}

// span is a duration in the short form the board uses: 45s, 6m, 2h05m, 3d04h.
func span(seconds float64) string {
	s := int(seconds)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", max(s, 0))
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd%02dh", s/86400, s%86400/3600)
}

func gigabytes(bytes uint64) string { return fmt.Sprintf("%.1f GB", float64(bytes)/(1<<30)) }

// atcWhen is a moment as a reader of the board at now wants it: the time of day, with
// the date only when it was not today.
func atcWhen(t, now float64, layout string) string {
	if t == 0 {
		return "?"
	}
	at, today := time.Unix(int64(t), 0), time.Unix(int64(now), 0)
	if at.YearDay() != today.YearDay() || at.Year() != today.Year() {
		layout = "Jan 02 " + layout
	}
	return at.Format(layout)
}

func waitersText(queue []atc.Waiter) string {
	parts := make([]string, len(queue))
	for i, w := range queue {
		parts[i] = fmt.Sprintf("%s (%s", w.Name, span(w.Waited))
		if w.Reserved {
			parts[i] += ", its turn"
		}
		parts[i] += ")"
	}
	return strings.Join(parts, ", ")
}

// atcShow is what the user has asked the tab to show.
type atcShow struct {
	lapsed    bool   // list the leases that are no longer in force
	filter    string // only events containing this
	filtering bool   // the filter is being typed
}

// atcLines renders a snapshot: header is the pinned summary, body the sections. Only
// worktrees that are held, reserved or waited for are listed unless show.lapsed: a
// lease that has lapsed is history, not state.
func atcLines(s atc.Snapshot, show atcShow, color bool) (header, body []string) {
	title := func(text string) string { return sgr(color, "1", " "+text) }
	disk := "disk ?"
	if s.Disk.TotalBytes > 0 {
		disk = fmt.Sprintf("disk %s free of %s", gigabytes(s.Disk.FreeBytes), gigabytes(s.Disk.TotalBytes))
		if s.Disk.Trend != "" {
			disk += ", " + s.Disk.Trend
		}
	}
	header = []string{fmt.Sprintf(" ATC    builds %d of %d (%d free)    module-build slot %d of %d    %s    read %s",
		len(s.Builds), s.Limit, s.FreeSlots, countLane(s.Builds), s.LaneSlots, disk,
		time.Unix(int64(s.Now), 0).Format("15:04:05"))}
	if s.Disk.Hold != "" {
		if s.Disk.Cleaning {
			header = append(header, sgr(color, "1;31", " BUILDS HELD — "+s.Disk.Hold), "   clean-up "+s.Disk.Progress)
		} else {
			header = append(header, sgr(color, "1;31", " BUILDS HELD — "+s.Disk.Hold+" (panopticon atc cleanup)"))
		}
	}
	header = append(header, "")

	holder := map[string]atc.ResourceView{}
	for _, w := range s.Worktrees {
		holder[w.Key] = w
	}
	body = append(body, title("BUILDS"))
	if len(s.Builds) == 0 {
		body = append(body, "   none running")
	}
	for _, b := range s.Builds {
		who, lane := "no lease", ""
		if w, ok := holder[b.Name]; ok && w.Holder != "" {
			who = w.Holder
		}
		if b.Lane {
			lane = "  module-build slot"
		}
		body = append(body, fmt.Sprintf("   %-34s %-9s pid %-7s %s%s", b.Name, b.Elapsed, b.PID, who, lane))
	}
	if len(s.BuildQueue) > 0 {
		body = append(body, "   waiting for a slot: "+waitersText(s.BuildQueue))
	}
	if len(s.LaneQueue) > 0 {
		body = append(body, "   waiting for the module-build slot: "+waitersText(s.LaneQueue))
	}

	var used, lapsed []atc.ResourceView
	for _, w := range s.Worktrees {
		switch {
		case w.Held || len(w.Queue) > 0:
			used = append(used, w)
		case w.Holder != "": // a line everyone has left has no lease to show
			lapsed = append(lapsed, w)
		}
	}
	heading := title(fmt.Sprintf("WORKTREES IN USE (%d)", len(used)))
	if len(lapsed) > 0 && !show.lapsed {
		heading += sgr(color, "2", fmt.Sprintf("  %d lapsed or gone not shown (l)", len(lapsed)))
	}
	body = append(body, "", heading)
	if len(used) == 0 {
		body = append(body, "   none")
	}
	for _, w := range used {
		line := fmt.Sprintf("   %-34s %-9s %s", w.Key, w.State, w.Holder)
		if w.Holder != "" {
			line += ", active " + span(w.Idle) + " ago"
		}
		if len(w.Queue) > 0 {
			line += "  ← waiting: " + waitersText(w.Queue)
		}
		body = append(body, line)
	}
	if show.lapsed {
		body = append(body, sgr(color, "2", fmt.Sprintf("   no longer in force (%d):", len(lapsed))))
		for _, w := range lapsed {
			body = append(body, sgr(color, "2", fmt.Sprintf("   %-34s %s, last held by %s, active %s ago", w.Key, w.State, w.Holder, span(w.Idle))))
		}
	}

	body = append(body, "", title(fmt.Sprintf("EMULATORS (%d)", len(s.Emulators))))
	if len(s.Emulators) == 0 && len(s.Roster) == 0 {
		body = append(body, "   none attached")
	}
	for _, e := range s.Emulators {
		size := "not measured"
		if e.Measured {
			size = fmt.Sprintf("%-18s %4.1f GB  up %s", e.AVD, e.FootprintMB/1024, span(e.Uptime))
		}
		state := "free"
		switch {
		case e.Held:
			state = "in use by " + e.Holder + ", active " + span(e.Idle) + " ago"
		case strings.HasPrefix(e.State, "RESERVED"):
			state = strings.ToLower(e.State[:1]) + e.State[1:]
		}
		line := fmt.Sprintf("   %-14s %s  %s", e.Key, size, state)
		if e.Due {
			line += sgr(color, "1;33", "  restart due")
		}
		if len(e.Queue) > 0 {
			line += "  ← waiting: " + waitersText(e.Queue)
		}
		body = append(body, line)
	}
	for _, down := range s.Roster {
		body = append(body, fmt.Sprintf("   %-14s ", down.Serial)+sgr(color, "1;33", down.Text))
	}

	if len(s.Merged) > 0 {
		body = append(body, "", title(fmt.Sprintf("MERGED, TO BE REMOVED (%d)", len(s.Merged))))
		for _, w := range s.Merged {
			why := w.Waiting
			if why == "" {
				why = "not tried yet"
			}
			body = append(body, fmt.Sprintf("   %-34s PR #%-6d merged %s ago  %s", w.Name(), w.PR, span(s.Now-w.Since), why))
		}
	}

	if len(s.Disk.Ledger) > 0 {
		body = append(body, "", title(fmt.Sprintf("WHERE THE SPACE IS (measured %s ago)", span(s.Now-s.Disk.LedgerAt))))
		for _, row := range s.Disk.Ledger {
			change := ""
			if row.Compared {
				change = fmt.Sprintf("%+.1f", row.ChangeGB)
			}
			body = append(body, fmt.Sprintf("   %8.1f GB  %7s  %s", row.GB, change, row.Path))
		}
	}
	return header, body
}

// atcWaitKinds names the kinds of resource a session can wait in line for.
var atcWaitKinds = map[string]string{"build": "build slot", "lane": "module-build slot", "emu": "emulator", "wt": "worktree"}

// atcHistoryLines renders the history's sections under the board, and says at which of
// its lines the events begin. s is the board they sit under: it says which emulators
// are attached and what the limit is now.
func atcHistoryLines(h atc.History, s atc.Snapshot, show atcShow, color bool) (lines []string, eventsAt int) {
	title := func(text string) string { return sgr(color, "1", " "+text) }
	for _, problem := range h.Problems {
		lines = append(lines, "", sgr(color, "1;31", " History: could not work out "+problem))
	}

	lines = append(lines, "", title(fmt.Sprintf("WAITS IN LINE, LAST %dH", int(h.Window/3600))))
	waited := false
	for _, w := range h.Waits {
		var parts []string
		if w.Granted > 0 {
			parts = append(parts, fmt.Sprintf("%d granted after %s on average", w.Granted, span(w.Average)))
		}
		if w.Left > 0 {
			parts = append(parts, fmt.Sprintf("%d gave up", w.Left))
		}
		if w.Expired > 0 {
			parts = append(parts, fmt.Sprintf("%d missed their turn", w.Expired))
		}
		if w.Dropped > 0 {
			parts = append(parts, fmt.Sprintf("%d lapsed unlogged", w.Dropped))
		}
		if w.Waiting > 0 {
			parts = append(parts, fmt.Sprintf("%d in line now for %s on average", w.Waiting, span(w.WaitingAverage)))
		}
		if len(parts) == 0 {
			continue
		}
		name := atcWaitKinds[w.Kind]
		if name == "" {
			name = w.Kind
		}
		waited = true
		lines = append(lines, fmt.Sprintf("   %-18s %s", name, strings.Join(parts, " · ")))
	}
	if !waited {
		lines = append(lines, "   nobody waited in line")
	}

	lines = append(lines, "", title(fmt.Sprintf("BUILD LIMIT (%d now, %d at most)", s.Limit, h.MaxLimit)))
	switch {
	case h.Tuning == "":
		lines = append(lines, fmt.Sprintf("   no tuner samples in the last %dh: `panopticon atc serve` takes them", int(h.Window/3600)))
	case h.TuneOld:
		lines = append(lines, sgr(color, "1;33", fmt.Sprintf("   the tuner last sampled %s (%s ago): is `panopticon atc serve` running?",
			atcWhen(h.TunedAt, h.Now, "15:04"), span(h.Now-h.TunedAt))), "   then: "+h.Tuning)
	default:
		lines = append(lines, fmt.Sprintf("   now (%s): %s", atcWhen(h.TunedAt, h.Now, "15:04"), h.Tuning))
	}
	for i, d := range h.Limits {
		if i == atcLimitRows {
			break
		}
		line := fmt.Sprintf("   %-12s ", atcWhen(d.Time, h.Now, "15:04"))
		switch d.Action {
		case "held":
			line += fmt.Sprintf("held at %d: %s", d.Limit, d.Why)
			if d.Windows > 1 {
				line += fmt.Sprintf(" (%d times since %s)", d.Windows, atcWhen(d.Since, h.Now, "15:04"))
			}
		case "raised":
			line += fmt.Sprintf("raised to %d: %s", d.Limit, d.Why)
		default:
			line += fmt.Sprintf("%s to %d %s", d.Action, d.Limit, d.Why)
		}
		lines = append(lines, line)
	}
	if len(h.Limits) == 0 {
		lines = append(lines, "   no decision about the limit in the logs")
	}

	lines = append(lines, "", title("EMULATOR HISTORY"))
	switch {
	case h.MemoryFrom == 0:
		lines = append(lines, "   no memory history: it is recorded only while the web dashboard runs (panopticon atc dashboard)")
	case h.MemoryOld:
		lines = append(lines, sgr(color, "1;33", fmt.Sprintf("   memory history stops at %s (%s ago): it is recorded only while the web dashboard runs",
			atcWhen(h.MemoryTo, h.Now, "15:04"), span(h.Now-h.MemoryTo))))
	default:
		lines = append(lines, sgr(color, "2", fmt.Sprintf("   memory %s to %s, each on its own scale; a restart is due at %.1f GB",
			atcWhen(h.MemoryFrom, h.Now, "15:04"), atcWhen(h.MemoryTo, h.Now, "15:04"), h.ThresholdMB/1024)))
	}
	// The attached emulators, and any that has gone since it was measured or restarted
	// within the history: one that did not come back from a restart is the one to see.
	listed := map[string]bool{}
	for _, e := range s.Emulators {
		listed[e.Key] = true
	}
	history := map[string]atc.EmulatorHistory{}
	for _, e := range h.Emulators {
		history[e.Serial] = e
		if len(e.Memory) > 0 || (e.Restart != nil && e.Restart.At >= h.Now-h.Window) {
			listed[e.Serial] = true
		}
	}
	serials := make([]string, 0, len(listed))
	for serial := range listed {
		serials = append(serials, serial)
	}
	sort.Strings(serials)
	if len(serials) == 0 {
		lines = append(lines, "   no emulators")
	}
	for _, serial := range serials {
		e := history[serial]
		line := fmt.Sprintf("   %-14s ", serial)
		if h.MemoryFrom != 0 {
			line += memoryTrend(e.Memory, h) + "  "
		}
		lines = append(lines, line+restartText(e, h.Now, color))
	}

	var shown []atc.Event
	decisions := 0
	for _, ev := range h.Events {
		if !ev.Routine {
			decisions++
		}
		switch {
		case show.filter != "" && ev.Matches(show.filter):
			shown = append(shown, ev)
		case show.filter == "" && !ev.Routine && len(shown) < atcEventRows:
			shown = append(shown, ev)
		}
	}
	heading := title("RECENT EVENTS")
	switch {
	case show.filtering || show.filter != "":
		cursor := ""
		if show.filtering {
			cursor = "▏"
		}
		heading += fmt.Sprintf("  filter: %s%s  %d of the last %d match", show.filter, cursor, len(shown), len(h.Events))
	case len(h.Events) > 0:
		heading += sgr(color, "2", fmt.Sprintf("  %d of %d decisions; / searches all of the last %d lines", len(shown), decisions, len(h.Events)))
	}
	eventsAt = len(lines) + 1
	lines = append(lines, "", heading)
	switch {
	case len(h.Events) == 0:
		lines = append(lines, "   no events logged")
	case len(shown) == 0 && show.filter != "":
		lines = append(lines, "   nothing matches")
	case len(shown) == 0:
		lines = append(lines, "   nothing but routine lines; / searches them")
	}
	for _, ev := range shown {
		line := strings.TrimRight(fmt.Sprintf("   %-15s %-22s %-24s %-16s %s", atcWhen(ev.Time, h.Now, "15:04:05"), ev.Name, ev.Resource, ev.Session, ev.Detail), " ")
		switch {
		case ev.Name == "error" || ev.Name == "recycle-failed":
			line = sgr(color, "31", line)
		case strings.HasPrefix(ev.Name, "deny") || ev.Name == "stop-blocked":
			line = sgr(color, "33", line)
		case ev.Routine:
			line = sgr(color, "2", line)
		}
		lines = append(lines, line)
	}
	return lines, eventsAt
}

// memoryTrend is one emulator's memory over the history as a row of bars, each column a
// share of the time the history covers (blank where nothing was measured), then its
// size now and its range. The bars run from the emulator's own lowest to its highest,
// over at least a gigabyte so that a flat line stays flat.
func memoryTrend(points []atc.MemoryPoint, h atc.History) string {
	if len(points) == 0 {
		return fmt.Sprintf("%-*s", atcSparkWidth+26, "not measured")
	}
	columns := atcSparkWidth
	if h.MemoryEvery > 0 { // a short history gets one column per measurement, not a sparse row
		columns = min(columns, int((h.MemoryTo-h.MemoryFrom)/h.MemoryEvery)+1)
	}
	low, high := points[0].MB, points[0].MB
	for _, p := range points {
		low, high = min(low, p.MB), max(high, p.MB)
	}
	floor := min(low, high-1024)
	bars := []rune("▁▂▃▄▅▆▇█")
	row := []rune(strings.Repeat(" ", atcSparkWidth))
	for _, p := range points { // a later point in the same column replaces an earlier one
		column := 0
		if h.MemoryTo > h.MemoryFrom {
			column = min(int((p.T-h.MemoryFrom)/(h.MemoryTo-h.MemoryFrom)*float64(columns)), columns-1)
		}
		row[max(column, 0)] = bars[int((p.MB-floor)/(high-floor)*float64(len(bars)-1)+0.5)]
	}
	now := points[len(points)-1].MB
	return fmt.Sprintf("%s %-25s", string(row), fmt.Sprintf("%.1f GB (%.1f to %.1f)", now/1024, low/1024, high/1024))
}

// restartText is an emulator's latest restart: when, why, and what it freed.
func restartText(e atc.EmulatorHistory, now float64, color bool) string {
	r := e.Restart
	if r == nil {
		return "no restart in the log"
	}
	when, why := atcWhen(r.At, now, "15:04"), r.Why
	if why == "" {
		why = "trigger not logged"
	}
	was := ""
	if r.BeforeMB > 0 {
		was = fmt.Sprintf(", was %.1f GB", r.BeforeMB/1024)
	}
	switch r.Outcome {
	case "running":
		return "restarting since " + when + " (" + why + ")" + was
	case "failed":
		return sgr(color, "1;31", "restart FAILED "+when) + " (" + why + ")" + was
	case "recycled":
		text := "restarted " + when + " (" + why + ")" + was
		if r.BeforeMB > 0 && r.AfterMB > 0 {
			text += fmt.Sprintf(", freed about %.1f GB", (r.BeforeMB-r.AfterMB)/1024)
		}
		return text
	}
	return "restart started " + when + ", no result logged"
}

func countLane(builds []atc.BuildView) int {
	n := 0
	for _, b := range builds {
		if b.Lane {
			n++
		}
	}
	return n
}

// mergedWorktrees pairs each merged SELF PR with its worktree in clone, for ATC to
// remove once nothing uses it. A PR with no worktree, or whose branch is unknown, has
// nothing to remove.
func mergedWorktrees(clone string, merged []core.DispRec, worktrees map[string]string) []atc.MergedWorktree {
	var out []atc.MergedWorktree
	for _, d := range merged {
		if path := worktrees[d.Branch]; clone != "" && d.Branch != "" && path != "" {
			out = append(out, atc.MergedWorktree{PR: d.Number, Repo: clone, Path: path, Branch: d.Branch, Head: d.Head})
		}
	}
	return out
}

// atcMergedMsg reports that ATC could not be told about merged worktrees.
type atcMergedMsg struct{ err error }

// noteMergedCmd tells ATC, where it is in use, which worktrees' PRs have merged.
func noteMergedCmd(env *atc.Env, merged []atc.MergedWorktree) tea.Cmd {
	if env == nil || len(merged) == 0 || !env.Installed() {
		return nil
	}
	return func() tea.Msg {
		if err := env.NoteMerged(merged); err != nil {
			return atcMergedMsg{err: err}
		}
		return nil
	}
}
