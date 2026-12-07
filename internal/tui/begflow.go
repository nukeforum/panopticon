package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// composeBegCmd runs one channel batch's compose phase off the UI thread (the existing
// StartBegJob compose, on a throwaway Job that is NEVER stored in jobs.json) and returns
// the composed message as a begDraftMsg to stage for review.
func (m Model) composeBegCmd(b core.BegBatch) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		j := app.StartBegJob(core.NewBegJob(b))
		if j.State == core.JobReadyReview {
			return begDraftMsg{channel: j.BegChannel, prs: j.BegPRs, message: j.BegMessage, ok: true}
		}
		return begDraftMsg{channel: core.NormalizeChannel(b.Target), prs: b.PRs, ok: false, err: j.Error}
	}
}

// sendBegDraftCmd posts an accepted draft off the UI thread by reusing the SendBegJob
// send path on a throwaway ready_review Job built from the draft (honoring
// PANOPTICON_BEG_SEND and the PANOPTICON_BEG_CMD stub seam — no real post in tests).
func (m Model) sendBegDraftCmd(d core.BegDraft) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		min := 0
		for i, n := range d.PRs {
			if i == 0 || n < min {
				min = n
			}
		}
		j := core.Job{Number: -min, Kind: "beg", State: core.JobReadyReview,
			BegChannel: d.Channel, BegMessage: d.Message, BegPRs: append([]int(nil), d.PRs...)}
		j = app.SendBegJob(j)
		if j.State == core.JobPushed {
			return begSentMsg{channel: d.Channel, prs: d.PRs, pushed: true, summary: j.Summary}
		}
		return begSentMsg{channel: d.Channel, prs: d.PRs, pushed: false, err: j.Error}
	}
}

// draftForChannel returns the index of the pending review draft for chan, or -1.
func (m Model) draftForChannel(ch string) int {
	for i, d := range m.begDrafts {
		if d.Channel == ch {
			return i
		}
	}
	return -1
}

// removeDraftForChannel drops the pending draft for chan (if any).
func (m *Model) removeDraftForChannel(ch string) {
	if i := m.draftForChannel(ch); i >= 0 {
		m.begDrafts = append(m.begDrafts[:i], m.begDrafts[i+1:]...)
	}
}

// clampBegReviewSel keeps the review-panel selection in range after a draft is staged,
// discarded, or sent.
func (m *Model) clampBegReviewSel() {
	if m.begReviewSel >= len(m.begDrafts) {
		m.begReviewSel = len(m.begDrafts) - 1
	}
	if m.begReviewSel < 0 {
		m.begReviewSel = 0
	}
}

// beginBegCompose computes the clock-eligible per-channel batches from the current
// render model (flagged AND open AND not-approved AND not-begged-today, weekdays only)
// and dispatches ONE compose command per channel that has neither a pending draft nor a
// compose already in flight — so the tick never re-spawns claude for a draft still
// awaiting review. Shared by the collect tick (manual=false, silent) and `B`
// (manual=true, which reports the guard reason / dedupe note in the action bar).
func (m *Model) beginBegCompose(manual bool) []tea.Cmd {
	today, wd := core.NowDate()
	rows := make([]core.BegRow, 0, len(m.cached.Table1))
	for _, r := range m.cached.Table1 {
		rows = append(rows, core.BegRow{Number: r.Number, URL: r.URL, Approved: r.Review == "✅"})
	}
	batches, reason := m.begs.ClockBatches(today, wd, rows)
	if len(batches) == 0 {
		if manual {
			m.setTransient(reason)
		}
		return nil
	}
	if m.begComposing == nil {
		m.begComposing = map[string]bool{}
	}
	var cmds []tea.Cmd
	var started []string
	for _, b := range batches {
		ch := core.NormalizeChannel(b.Target)
		if m.begComposing[ch] || m.draftForChannel(ch) >= 0 {
			continue // already composing, or a draft awaits review for this channel
		}
		m.begComposing[ch] = true
		cmds = append(cmds, m.composeBegCmd(b))
		started = append(started, ch)
	}
	if manual {
		if len(started) == 0 {
			m.setTransient("beg drafts already pending for those channel(s) — press d to review")
		} else {
			m.setTransient(fmt.Sprintf("begging across %s — composing…", strings.Join(started, ", ")))
		}
	}
	return cmds
}

// handleBegReviewKey routes keys while the full-screen beg-review panel is open. Modal:
// ↑/↓ (k/j) move between pending drafts; a/enter POST the selected draft to its channel
// (reusing the send path); x discards the selected draft; PgUp/PgDn scroll the selected
// message; `d`/`esc`/`q` close; ctrl+c quits.
func (m Model) handleBegReviewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "d", "esc", "q":
		m.begReviewOpen = false
		return m, nil
	case "up", "k":
		if m.begReviewSel > 0 {
			m.begReviewSel--
			m.begReviewScroll = 0
		}
		return m, nil
	case "down", "j":
		if m.begReviewSel < len(m.begDrafts)-1 {
			m.begReviewSel++
			m.begReviewScroll = 0
		}
		return m, nil
	case "pgup":
		m.begReviewScroll -= 5
		if m.begReviewScroll < 0 {
			m.begReviewScroll = 0
		}
		return m, nil
	case "pgdown", "pgdn":
		m.begReviewScroll += 5
		return m, nil
	case "a", "enter":
		if m.begReviewSel < 0 || m.begReviewSel >= len(m.begDrafts) {
			return m, nil
		}
		d := m.begDrafts[m.begReviewSel]
		(&m).setTransient(fmt.Sprintf("posting beg to %s…", d.Channel))
		return m, m.sendBegDraftCmd(d)
	case "x":
		if m.begReviewSel < 0 || m.begReviewSel >= len(m.begDrafts) {
			return m, nil
		}
		d := m.begDrafts[m.begReviewSel]
		m.begDrafts = append(m.begDrafts[:m.begReviewSel], m.begDrafts[m.begReviewSel+1:]...)
		(&m).clampBegReviewSel()
		m.begReviewScroll = 0
		(&m).setTransient(fmt.Sprintf("discarded beg draft for %s", d.Channel))
		if len(m.begDrafts) == 0 {
			m.begReviewOpen = false
		}
		return m, nil
	}
	return m, nil
}

// begReviewPanel renders the full-screen beg-review modal: the list of pending drafts
// (each = target channel + covered PRs, the selected one cursored) and, below, the
// selected draft's composed message word-wrapped and PgUp/PgDn-scrollable. Amber-bordered
// (the beg accent), color-gated, and width-safe (renderPanel clamps each inner line).
func (m Model) begReviewPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	var inner []string
	inner = append(inner, sgr(color, "1", fmt.Sprintf("Beg drafts — %d pending review", len(m.begDrafts))))
	inner = append(inner, sgr(color, "2", "↑/↓ select · a/enter post · x discard · PgUp/PgDn scroll · d/esc/q close"))
	inner = append(inner, "")
	for i, d := range m.begDrafts {
		cursor := "  "
		label := fmt.Sprintf("%s  (%s)", d.Channel, joinHashNums(d.PRs))
		if i == m.begReviewSel {
			cursor = sgr(color, "1;36", "> ")
			label = sgr(color, "1", label)
		}
		inner = append(inner, cursor+label)
	}
	if m.begReviewSel >= 0 && m.begReviewSel < len(m.begDrafts) {
		d := m.begDrafts[m.begReviewSel]
		inner = append(inner, "")
		inner = append(inner, sgr(color, "1", "Message for "+d.Channel))
		wrapped := core.WrapWidth(core.Asciiize(d.Message), innerW-2)
		start := m.begReviewScroll
		if start > len(wrapped) {
			start = len(wrapped)
		}
		if start < 0 {
			start = 0
		}
		for _, ln := range wrapped[start:] {
			inner = append(inner, "  "+ln)
		}
	}
	return renderPanel(color, "Beg Review", jobsTitleStyle, jobsBorderStyle, inner, innerW)
}

// toggleBeg flips a SELF PR's beg flag. Toggle-OFF clears the flag entirely and
// persists; toggle-ON opens the channel prompt (pre-filled with the last target)
// and defers the actual flag write to setBegTarget on Enter. Exposed for tests.
func (m *Model) toggleBeg(prNum int) {
	k := strconv.Itoa(prNum)
	if _, ok := m.begs.Flags[k]; ok {
		delete(m.begs.Flags, k)
		_ = m.app.SaveBegs(m.begs)
		m.setTransient(fmt.Sprintf("unflagged #%d (beg cleared)", prNum))
		return
	}
	m.begPromptOpen = true
	m.begPromptFor = prNum
	pre := m.begs.LastTarget
	if pre == "" {
		pre = m.app.BegChannel
	}
	m.begInput.SetValue(pre)
	m.begInput.CursorEnd()
	m.begInput.Focus()
}

// setBegTarget stores a PR's beg flag for target (fresh — lastBegOn=""), updates
// the store's LastTarget, and persists. Exposed for tests.
func (m *Model) setBegTarget(prNum int, target string) {
	target = core.NormalizeChannel(target)
	if target == "" {
		return
	}
	k := strconv.Itoa(prNum)
	m.begs.Flags[k] = core.BegFlag{Target: target, LastBegOn: ""}
	m.begs.LastTarget = target
	_ = m.app.SaveBegs(m.begs)
}

// handleBegPromptKey routes keys while the channel prompt is open. Enter stores
// the flag for the pending PR; Esc cancels (the PR stays unflagged).
func (m Model) handleBegPromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.begPromptOpen = false
		m.begInput.Blur()
		(&m).setTransient(fmt.Sprintf("#%d left unflagged", m.begPromptFor))
		return m, nil
	case "ctrl+c":
		return m, tea.Quit
	case "enter":
		target := strings.TrimSpace(m.begInput.Value())
		if target == "" {
			return m, nil // require a channel
		}
		(&m).setBegTarget(m.begPromptFor, target)
		(&m).setTransient(fmt.Sprintf("flagged #%d for %s", m.begPromptFor, core.NormalizeChannel(target)))
		m.begPromptOpen = false
		m.begInput.Blur()
		return m, nil
	default:
		var cmd tea.Cmd
		m.begInput, cmd = m.begInput.Update(msg)
		return m, cmd
	}
}

// triggerBeg is the `B` manual "beg now" override: it runs the SAME clock-trigger
// eligibility (weekday + per-PR once/day + open + not-approved, via ClockBatches over
// the live render model) immediately, staging a review draft per eligible channel.
// Compose-only — nothing is sent until the user accepts a draft in the review panel.
func (m Model) triggerBeg() (tea.Model, tea.Cmd) {
	cmds := (&m).beginBegCompose(true)
	if len(cmds) == 0 {
		return m, nil
	}
	return m, tea.Batch(cmds...)
}

// joinHashNums renders [1,2] as "#1, #2".
func joinHashNums(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = "#" + strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

// begFlagsByNum adapts the beg store (keyed by PR-number string) to the int-keyed
// map the frame's checkbox column consumes.
func (m Model) begFlagsByNum() map[int]core.BegFlag {
	out := make(map[int]core.BegFlag, len(m.begs.Flags))
	for k, f := range m.begs.Flags {
		if n, err := strconv.Atoi(k); err == nil {
			out[n] = f
		}
	}
	return out
}

// begPromptPanel is the channel-prompt overlay shown on toggle-on: a textinput
// pre-filled with the last target, Enter to confirm, Esc to cancel (unflagged).
func (m Model) begPromptPanel() []string {
	var f []string
	f = append(f, "")
	f = append(f, fmt.Sprintf("── beg #%d — which channel? ──", m.begPromptFor))
	f = append(f, m.begInput.View())
	f = append(f, "  (Enter = flag for review-beg · Esc = cancel, leaves it unflagged)")
	return f
}
