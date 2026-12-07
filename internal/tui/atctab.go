package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/atc"
	"panopticon/internal/core"
)

// The ATC tab: what air traffic control (internal/atc) knows about the machine's Claude
// Code sessions — running builds and who waits for a slot, worktrees and emulators in
// use, and free disk. Read-only: it shows a Snapshot and changes nothing.

// atcRefreshSeconds is how often the board is re-read while the ATC tab is shown.
const atcRefreshSeconds = 3

type atcSnapshotMsg struct {
	snap atc.Snapshot
	err  error
}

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

func (m *Model) switchToATC() tea.Cmd {
	m.viewing = false
	m.activeTab = tabATC
	m.muxTermFocus = false
	return m.refreshATC()
}

// handleATCKey routes keys on the ATC tab: the global overlays, tab switching, refresh
// and scrolling.
func (m Model) handleATCKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key := msg.String(); key {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?", "h":
		m.helpOpen, m.helpScroll = true, 0
	case "s":
		m.settingsOpen, m.settingsSel = true, 0
	case "r":
		return m, (&m).refreshATC()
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
			return m, cmd
		}
	}
	if m.atcScroll < 0 {
		m.atcScroll = 0
	}
	return m, nil
}

// atcView is the ATC tab's lines: the tab bar and a summary pinned on top, then as much
// of the board as fits, scrolled by atcScroll.
func (m Model) atcView(budget, vpad int) []string {
	color := m.app.Color
	lines := []string{tabBar(color, m.activeTab, m.attentionCount(), budget, m.host.hasJobsTab())}
	switch {
	case m.atc == nil:
		return append(lines, "", " ATC is not available in this run.")
	case m.atcErr != "":
		lines = append(lines, sgr(color, "1;31", " ATC: could not read the board — "+m.atcErr))
	case !m.atcRead:
		return append(lines, "", " Reading the board…")
	}
	header, body := atcLines(m.atcSnap, color)
	lines = append(lines, header...)
	room := len(body)
	if m.height > 0 {
		room = max(m.height-len(lines)-2*vpad-1, 1)
	}
	start := min(m.atcScroll, max(len(body)-room, 0))
	end := min(start+room, len(body))
	lines = append(lines, body[start:end]...)
	hint := " r refresh · ↑/↓ scroll · 1 Tracker · s settings · h help · q quit"
	if end < len(body) || start > 0 {
		hint = fmt.Sprintf(" rows %d–%d of %d ·", start+1, end, len(body)) + hint
	}
	return append(lines, sgr(color, "2", hint))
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

// atcLines renders a snapshot: header is the pinned summary, body the sections. Only
// worktrees that are held, reserved or waited for are listed; a lease that has lapsed is
// history, not state.
func atcLines(s atc.Snapshot, color bool) (header, body []string) {
	title := func(text string) string { return sgr(color, "1", " "+text) }
	disk := "disk ?"
	if s.Disk.TotalBytes > 0 {
		disk = fmt.Sprintf("disk %s free of %s", gigabytes(s.Disk.FreeBytes), gigabytes(s.Disk.TotalBytes))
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

	var used []atc.ResourceView
	for _, w := range s.Worktrees {
		if w.Held || len(w.Queue) > 0 {
			used = append(used, w)
		}
	}
	body = append(body, "", title(fmt.Sprintf("WORKTREES IN USE (%d)", len(used))))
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

	body = append(body, "", title(fmt.Sprintf("EMULATORS (%d)", len(s.Emulators))))
	if len(s.Emulators) == 0 {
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
	return header, body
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
