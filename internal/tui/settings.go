package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// settings rows (fixed order shown in the settings overlay).
const (
	setInterval = iota
	setAutofix
	setBegSend
	setMaxJobs
	setModel
	setAutoReview
	setReviewModel
	setTickets
	setAutoQueue
	setStallTickets
	setColor
	setNotify
	setPadding
	setClone
	setRepo
	numSettings // the active ticketing provider's own rows follow (ticketSettings)
)

// settingsRows is the number of rows: the fixed ones, then the ticketing provider's.
func (m Model) settingsRows() int { return numSettings + len(m.tickets.settings) }

// handleSettingsKey routes keys while the settings overlay is open. ↑/↓ (k/j) move
// the selection; ←/→ change the selected value (enums cycle, toggles flip, numerics
// step); enter cycles/toggles forward. `s`/`esc`/`q` dismiss; ctrl+c quits.
func (m Model) handleSettingsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "s", "esc", "q":
		m.settingsOpen = false
		return m, nil
	case "up", "k":
		if m.settingsSel > 0 {
			m.settingsSel--
		}
		return m, nil
	case "down", "j":
		if m.settingsSel < m.settingsRows()-1 {
			m.settingsSel++
		}
		return m, nil
	case "left":
		return m, (&m).applySetting(-1)
	case "right", "enter":
		return m, (&m).applySetting(+1)
	}
	return m, nil
}

// applySetting mutates the selected setting by dir (+1 forward / -1 back), applies
// it to the live App (and the model's interval/countdown) immediately, and persists
// the full config. The repo row is read-only. The tickets row switches the ticketing
// provider, and the provider's own rows go to it: both may start work.
func (m *Model) applySetting(dir int) tea.Cmd {
	if m.settingsSel >= numSettings {
		return m.applyTicketSetting(m.settingsSel-numSettings, dir)
	}
	switch m.settingsSel {
	case setInterval:
		m.interval = clampInt(m.interval+dir*60, 60, 3600)
		m.app.Interval = m.interval
		m.countdown = m.interval
	case setAutofix:
		m.app.AutoFix = cycle(m.app.AutoFix, autofixModes, dir)
	case setBegSend:
		m.app.BegSend = cycle(m.app.BegSend, begSendModes, dir)
	case setMaxJobs:
		v := m.app.MaxJobs + dir
		if v < 1 {
			v = 1
		}
		m.app.MaxJobs = v
	case setModel:
		m.app.FixModel = cycle(m.app.FixModel, fixModels, dir)
	case setAutoReview:
		m.app.AutoReview = !m.app.AutoReview
	case setReviewModel:
		m.app.ReviewModel = cycle(m.app.ReviewModel, reviewModels, dir)
	case setTickets:
		return m.switchTickets(cycle(m.tickets.choice, m.app.Ticketing.Choices(), dir))
	case setAutoQueue:
		m.app.AutoQueue = !m.app.AutoQueue
	case setStallTickets:
		m.app.StallTickets = !m.app.StallTickets
	case setColor:
		m.app.Color = !m.app.Color
	case setNotify:
		m.app.NotifyEnabled = !m.app.NotifyEnabled
	case setPadding:
		v := m.app.Padding + dir
		if v < 0 {
			v = 0
		}
		m.app.Padding = v
	case setClone:
		// Free-text path: open the clone-path editor instead of stepping. The value is
		// set + persisted when the editor's Enter fires, so no persist here.
		m.openClonePrompt()
		return nil
	case setRepo:
		return nil // read-only — no change, no persist
	}
	m.persistSettings()
	return nil
}

// switchTickets makes choice the active ticketing provider, persists it, and starts it.
func (m *Model) switchTickets(choice string) tea.Cmd {
	m.app.Ticketing.Provider = choice
	if err := m.app.SaveTicketing(); err != nil {
		m.setTransient("could not save the ticketing choice: " + err.Error())
	}
	cmds := m.startTickets(choice)
	if m.settingsSel >= m.settingsRows() {
		m.settingsSel = m.settingsRows() - 1
	}
	switch {
	case m.tickets.err != "":
		m.setTransient("tickets: " + m.tickets.err)
	case m.tickets.p == nil:
		m.setTransient("tickets off — merged PRs update no tickets")
	default:
		m.setTransient("tickets: " + m.tickets.p.Title())
	}
	return tea.Batch(cmds...)
}

// applyTicketSetting steps the ticketing provider's own setting i through its choices.
func (m *Model) applyTicketSetting(i, dir int) tea.Cmd {
	p := m.tickets.p
	if p == nil || i < 0 || i >= len(m.tickets.settings) {
		return nil
	}
	st := m.tickets.settings[i]
	if len(st.Choices) == 0 {
		return nil
	}
	o, err := p.Set(st.Key, cycle(st.Value, st.Choices, dir))
	if err != nil {
		m.setTransient(fmt.Sprintf("%s: %s", p.Title(), err))
		return nil
	}
	cmds := m.ticketOutcome(o)
	m.refreshTickets()
	return tea.Batch(cmds...)
}

// ticketsChoiceLabel shows the active choice; a side-loaded provider is named by what it
// told panopticon, a failed one is marked.
func (m Model) ticketsChoiceLabel() string {
	label := m.tickets.choice
	if label == "" {
		label = "off"
	}
	if label == "exec" && m.tickets.p != nil {
		label += " (" + m.tickets.p.Name() + ")"
	}
	if m.tickets.err != "" && m.tickets.p == nil {
		label += "  (not running — J for why)"
	}
	return label
}

var (
	autofixModes = []string{"off", "confirm", "auto"}
	begSendModes = []string{"direct", "draft"}
	// fixModels are the claude --model aliases the model rows cycle through; "" leaves
	// the choice to claude (shown as "default"). A full model id set via
	// PANOPTICON_FIX_MODEL / PANOPTICON_REVIEW_MODEL or config.json is honored but is not
	// one of these steps.
	fixModels = []string{"", "fable", "opus", "sonnet", "haiku"}
	// reviewModels are the review model row's steps. There is no "default" step: an unset
	// review model means core.DefaultReviewModel, so claude's own choice can't be stored.
	reviewModels = fixModels[1:]
)

// cycle returns the next value after cur in opts, moving dir steps with wraparound.
// If cur is not in opts, it starts from the first entry.
func cycle(cur string, opts []string, dir int) string {
	idx := 0
	for i, o := range opts {
		if o == cur {
			idx = i
			break
		}
	}
	n := len(opts)
	idx = ((idx+dir)%n + n) % n
	return opts[idx]
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// persistSettings writes the live App preferences back to config.json (preserving
// repo/clonePath already stored), atomic temp+rename via WriteFullConfig.
func (m Model) persistSettings() {
	c := m.app.ReadFullConfig()
	c.IntervalSeconds = m.interval
	c.AutoFix = m.app.AutoFix
	c.BegSend = m.app.BegSend
	c.MaxJobs = m.app.MaxJobs
	c.FixModel = m.app.FixModel
	c.ReviewModel = m.app.ReviewModel
	aq := m.app.AutoQueue
	c.AutoQueue = &aq
	stt := m.app.StallTickets
	c.StallTickets = &stt
	ar := m.app.AutoReview
	c.AutoReview = &ar
	col := m.app.Color
	c.Color = &col
	nt := m.app.NotifyEnabled
	c.Notify = &nt
	pad := m.app.Padding
	c.Padding = &pad
	c.ClonePath = m.app.ClonePath
	_ = m.app.WriteFullConfig(c)
}

// settingRow is one row of the settings screen: its label, current value, and what it
// changes (shown under the list for the selected row, and in the help overlay).
type settingRow struct{ label, val, desc string }

// settingList is the settings screen's rows, in the setXxx order, then the ticketing
// provider's own.
func (m Model) settingList() []settingRow {
	rows := []settingRow{
		{"interval", fmt.Sprintf("%ds", m.interval),
			"How often panopticon re-gathers PR state from GitHub. A shorter interval means fresher data but more `gh` calls each cycle."},
		{"autofix", m.app.AutoFix,
			"Controls auto-remediation jobs: off disables them, confirm queues each for your approval, auto runs them unattended. A PR whose job waits for a free slot shows ⏳ on its row; one no job will take shows 👉 and what is left for you."},
		{"beg-send", m.app.BegSend,
			"How an approved review request reaches Slack: direct posts it immediately, draft leaves it for you to send from Slack."},
		{"max jobs", strconv.Itoa(m.app.MaxJobs),
			"The maximum number of auto-remediation jobs allowed to run at the same time. A job waiting for you whose session has ended (its tab closed, or lost with a previous run) takes no slot until you re-attach it."},
		{"model", orDefault(m.app.FixModel),
			"The Claude model new job sessions on your own PRs (and beg compose/send) start in: default lets claude pick, or choose fable, opus, sonnet or haiku. A running or re-attached session keeps the model it started with."},
		{"auto-review", onOff(m.app.AutoReview),
			"Starts a re-review session on others' PRs you reviewed or commented on once they get a new commit (the 🔁 list), within the autofix mode and max jobs. Off stops new re-reviews from starting; a re-review already running is left alone."},
		{"review model", orDefault(m.app.ReviewModel),
			"The Claude model re-review sessions on others' PRs start in, set apart from your own PRs' jobs: fable, opus (the default), sonnet or haiku. A running or re-attached session keeps the model it started with."},
		{"tickets", m.ticketsChoiceLabel(),
			"The ticketing provider merged SELF PRs are reported to (its items are in the J panel): off, one compiled into this build, or exec, the program config.json's ticketing.exec names. Switching stops the current provider (work it was running is picked up again the next time it starts) and starts the chosen one. Its own settings, if any, are the rows at the bottom."},
		{"auto-queue", onOff(m.app.AutoQueue),
			"Adds your PRs that target " + m.app.BaseBranch + " to the merge queue once they are approved with nothing blocking them (merge state clean, no failing check, not a draft, not held, no active job). A PR GitHub takes back out of the queue is not re-added until you push a new commit. A queued PR shows 🚂 on its row; with this off, a ready one shows 👉 queue it."},
		{"stall tickets", onOff(m.app.StallTickets),
			"Keeps one agentbus ticket per stalled PR (⌛ on its row): filed and announced on #pr-stalled when it stalls, labelled with its reasons, closed as soon as it stops being stalled or merges, and filed anew if it stalls again. Off by default; the ⌛ indicator and `panopticon stalled` work either way. Takes effect at the next gather."},
		{"color", onOff(m.app.Color),
			"Toggles ANSI color output. When off, panopticon emits plain text with zero escape codes."},
		{"notifications", onOff(m.app.NotifyEnabled),
			"Toggles desktop notifications for new responses, new commits, and job state changes."},
		{"padding", strconv.Itoa(m.app.Padding),
			"The outer margin, in columns, around the dashboard. 0 removes all margins and uses the full terminal."},
		{"clone", orDash(core.AbbrevHome(m.app.ClonePath)),
			"The local git clone panopticon reads with `git worktree list` to resolve each SELF row's worktree directory (and passes to remediation sessions as a hint). Press →/enter to edit; leave empty to disable (SELF rows then show \"(no worktree)\")."},
		{"repo", orDash(m.app.RepoDisp) + "  (read-only)",
			"The GitHub repository being watched. Read-only here — set it with `panopticon start --repo owner/name`."},
	}
	for _, st := range m.tickets.settings {
		help := st.Help
		if help == "" {
			help = st.Label + " (" + m.ticketsTitle() + ")."
		}
		rows = append(rows, settingRow{
			strings.ToLower(m.ticketsTitle()) + " " + st.Label, st.Value, help})
	}
	return rows
}

// settingsPanel builds the full-screen settings overlay: one editable row per
// preference (current value shown), the selected row cursored, and the selected row's
// explanation. Boxed in the SELF panel style; color-gated and width-safe (renderPanel
// clamps and pads each inner line). Bound to `s`; its keys are on the tip line.
func (m Model) settingsPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	rows := m.settingList()
	const labelW = 14
	var inner []string
	inner = append(inner, sgr(color, "1", "Runtime preferences"))
	inner = append(inner, "")
	for i, r := range rows {
		cursor := "  "
		if i == m.settingsSel {
			cursor = sgr(color, "1;36", "> ")
		}
		line := fmt.Sprintf("%s%-*s %s", cursor, labelW, r.label, r.val)
		if i == m.settingsSel {
			line = sgr(color, "1", line)
		}
		inner = append(inner, line)
	}
	inner = append(inner, "")
	inner = append(inner, sgr(color, "2", "Changes apply live and persist to config.json."))
	inner = append(inner, helpPara("Startup precedence is env > config.json > built-in default: an env var (e.g. PANOPTICON_AUTOFIX) still wins at launch; otherwise the value you set here is restored.", innerW)...)
	// Footer: the explanation of the currently-selected setting, word-wrapped to the
	// inner width and set off by a blank line + a dim label. Only the selected row's
	// description is shown, so ↑/↓ swaps the footer text to match the selection.
	if m.settingsSel >= 0 && m.settingsSel < len(rows) {
		sel := rows[m.settingsSel]
		inner = append(inner, "")
		inner = append(inner, sgr(color, "2", "About \""+sel.label+"\""))
		inner = append(inner, helpPara(sel.desc, innerW)...)
	}
	return renderPanel(color, "Settings", selfTitleStyle, selfBorderStyle, inner, innerW)
}

// orDefault shows an unset model as "default" (claude's own choice).
func orDefault(model string) string {
	if model == "" {
		return "default"
	}
	return model
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// openClonePrompt opens the clone-path editor pre-filled with the current clone
// (home abbreviated to ~ for readability; Enter expands it back), focused at the end.
func (m *Model) openClonePrompt() {
	m.clonePromptOpen = true
	m.cloneInput.SetValue(core.AbbrevHome(m.app.ClonePath))
	m.cloneInput.CursorEnd()
	m.cloneInput.Focus()
}

// handleClonePromptKey routes keys while the clone-path editor is open. Enter sets
// a.ClonePath (a leading ~ expanded, empty allowed = "no clone") and persists it; Esc
// cancels; other keys edit the input. The settings screen stays open underneath.
func (m Model) handleClonePromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.clonePromptOpen = false
		m.cloneInput.Blur()
		(&m).setTransient("clone unchanged")
		return m, nil
	case "ctrl+c":
		return m, tea.Quit
	case "enter":
		path := core.ExpandHome(strings.TrimSpace(m.cloneInput.Value()))
		changed := path != m.app.ClonePath
		m.app.ClonePath = path
		(&m).persistSettings()
		var cmds []tea.Cmd
		if changed && m.tickets.p != nil {
			// The provider was told the clone when it opened: reopen it on the new one.
			cmds = (&m).startTickets(m.tickets.choice)
		}
		if path == "" {
			(&m).setTransient("clone cleared — SELF rows show (no worktree)")
		} else {
			(&m).setTransient("clone set to " + core.AbbrevHome(path))
		}
		m.clonePromptOpen = false
		m.cloneInput.Blur()
		return m, tea.Batch(cmds...)
	default:
		var cmd tea.Cmd
		m.cloneInput, cmd = m.cloneInput.Update(msg)
		return m, cmd
	}
}

// clonePromptPanel is the clone-path editor shown below the settings panel: a
// textinput pre-filled with the current clone (empty = none). Its keys (enter saves,
// esc cancels) are on the tip line.
func (m Model) clonePromptPanel() []string {
	var f []string
	f = append(f, "")
	f = append(f, "── clone path — read by `git worktree list` for SELF worktree dirs ──")
	f = append(f, m.cloneInput.View())
	f = append(f, "  (empty = no clone)")
	return f
}
