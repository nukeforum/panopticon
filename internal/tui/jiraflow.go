package tui

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// jiraDoneMsg carries a finished Jira session (prepare or apply) back to Update, the
// sole writer of the Jira store. from is the in-flight state the entry was in, so a
// result for an entry the user dismissed or restarted meanwhile is dropped.
type jiraDoneMsg struct {
	u    core.JiraUpdate
	from core.JiraState
}

// jiraNow is the clock the Jira flow stamps and expires plans by (a test seam).
var jiraNow = time.Now

// runJiraCmd runs an update's first session off the UI thread: auto or prepare, by the
// jira-approval setting (core.RunJira).
func (m Model) runJiraCmd(u core.JiraUpdate) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		return jiraDoneMsg{u: app.RunJira(u, jiraNow()), from: core.JiraPreparing}
	}
}

// applyJiraCmd runs an apply session off the UI thread.
func (m Model) applyJiraCmd(u core.JiraUpdate) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		return jiraDoneMsg{u: app.ApplyJira(u), from: core.JiraApplying}
	}
}

// recordMerged stores a Jira update for each newly merged SELF PR and starts the first
// session for each one whose title names a ticket.
func (m *Model) recordMerged(merged []core.DispRec) []tea.Cmd {
	if !m.app.JiraEnabled() {
		return nil
	}
	added := m.jira.AddMerged(merged)
	if len(added) == 0 {
		return nil
	}
	_ = m.app.SaveJira(m.jira)
	var cmds []tea.Cmd
	for _, u := range added {
		if u.State == core.JiraPreparing {
			cmds = append(cmds, m.runJiraCmd(u))
		}
	}
	m.setTransient(fmt.Sprintf("%d merged PR(s) — checking Jira (J to review)", len(added)))
	return cmds
}

// applyJiraDone folds a finished session into the store, unless the entry has since
// been dismissed or moved on.
func (m *Model) applyJiraDone(msg jiraDoneMsg) {
	cur, ok := m.jira.Get(msg.u.PR)
	if !ok || cur.State != msg.from {
		return
	}
	m.jira.Put(msg.u)
	_ = m.app.SaveJira(m.jira)
	switch msg.u.State {
	case core.JiraReady:
		m.setTransient(fmt.Sprintf("%s update needs your approval — press J to review", msg.u.Key))
	case core.JiraDone:
		m.setTransient(fmt.Sprintf("%s — %s", msg.u.Key, msg.u.Summary))
	case core.JiraFailed:
		m.setTransient(fmt.Sprintf("%s update failed — J for details", msg.u.Key))
	}
}

// startJiraRun re-runs an entry's first session against the ticket as it is now: a fresh
// plan (approve), or applying what is still needed (auto).
func (m *Model) startJiraRun(u core.JiraUpdate) tea.Cmd {
	u.State, u.Summary, u.Writes, u.PreparedAt = core.JiraPreparing, "", nil, ""
	m.jira.Put(u)
	_ = m.app.SaveJira(m.jira)
	return m.runJiraCmd(u)
}

// clampJiraSel keeps the panel selection in range.
func (m *Model) clampJiraSel() {
	if n := len(m.jira.Updates); m.jiraSel >= n {
		m.jiraSel = n - 1
	}
	if m.jiraSel < 0 {
		m.jiraSel = 0
	}
}

// selectFirstReadyJira points the panel at the first update awaiting approval, else
// keeps the current selection in range.
func (m *Model) selectFirstReadyJira() {
	for i, u := range m.jira.List() {
		if u.State == core.JiraReady {
			m.jiraSel = i
			return
		}
	}
	m.clampJiraSel()
}

// selectedJira returns the panel's selected update.
func (m Model) selectedJira() (core.JiraUpdate, bool) {
	list := m.jira.List()
	if m.jiraSel < 0 || m.jiraSel >= len(list) {
		return core.JiraUpdate{}, false
	}
	return list[m.jiraSel], true
}

// handleJiraKey routes keys while the full-screen Jira panel is open: ↑/↓ (k/j) select;
// a/enter accept the selected ready update (applying its planned writes, or re-checking
// a plan too old to apply); r re-check; x dismiss; J/esc/q close; ctrl+c quits. The
// outcome of each key shows on the panel's status line (setTransient).
func (m Model) handleJiraKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "J", "esc", "q":
		m.jiraOpen = false
		return m, nil
	case "up", "k":
		if m.jiraSel > 0 {
			m.jiraSel--
		}
		return m, nil
	case "down", "j":
		if m.jiraSel < len(m.jira.Updates)-1 {
			m.jiraSel++
		}
		return m, nil
	}
	u, ok := m.selectedJira()
	if !ok {
		return m, nil
	}
	busy := u.State == core.JiraPreparing || u.State == core.JiraApplying
	switch msg.String() {
	case "a", "enter":
		if u.State != core.JiraReady {
			(&m).setTransient(fmt.Sprintf("#%d has nothing to apply — it is %s", u.PR, u.State))
			return m, nil
		}
		if u.Expired(jiraNow()) {
			(&m).setTransient(fmt.Sprintf("%s plan is over a day old — re-checking the ticket first", u.Key))
			return m, (&m).startJiraRun(u)
		}
		u.State = core.JiraApplying
		m.jira.Put(u)
		_ = m.app.SaveJira(m.jira)
		(&m).setTransient(fmt.Sprintf("applying to %s… (this takes a minute)", u.Key))
		return m, m.applyJiraCmd(u)
	case "r":
		if busy || u.Key == "" {
			(&m).setTransient(fmt.Sprintf("#%d cannot be re-checked now (%s)", u.PR, u.State))
			return m, nil
		}
		(&m).setTransient(fmt.Sprintf("re-checking %s…", u.Key))
		return m, (&m).startJiraRun(u)
	case "x":
		if busy {
			(&m).setTransient(fmt.Sprintf("#%d is %s — wait for it to finish", u.PR, u.State))
			return m, nil
		}
		// Dismissing a ready entry just drops its plan: nothing was written.
		m.jira.Remove(u.PR)
		_ = m.app.SaveJira(m.jira)
		(&m).clampJiraSel()
		(&m).setTransient(fmt.Sprintf("dismissed Jira update for #%d", u.PR))
		if len(m.jira.Updates) == 0 {
			m.jiraOpen = false
		}
		return m, nil
	}
	return m, nil
}

// jiraStateLabel is the panel's per-entry state tag. A first session in flight reads
// "updating" when it applies writes itself (auto), "preparing" when it only plans them.
func jiraStateLabel(color bool, approval string, u core.JiraUpdate) string {
	switch u.State {
	case core.JiraReady:
		return sgr(color, "1;178", "ready — a to apply")
	case core.JiraDone:
		return sgr(color, "32", "done")
	case core.JiraFailed:
		return sgr(color, "31", "failed — r to retry")
	case core.JiraSkipped:
		return sgr(color, "2", "skipped")
	}
	if u.State == core.JiraPreparing && approval != "approve" {
		return sgr(color, "2", "updating…")
	}
	return sgr(color, "2", string(u.State)+"…")
}

// jiraPanel renders the full-screen Jira modal: every merged SELF PR's update (the
// selected one cursored) and, below, the selected one's summary and the exact planned
// writes an accept would apply, with a status line for the last key's outcome.
func (m Model) jiraPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	inner := []string{
		sgr(color, "1", fmt.Sprintf("Jira updates for merged PRs — %d awaiting approval", m.jira.Pending())),
		sgr(color, "2", "↑/↓ select · a/enter apply the listed writes · r re-check · x dismiss · J/esc/q close"),
	}
	// The dashboard's transient line is hidden under this full-screen panel, so the
	// outcome of a key press (or a finished session) is shown here instead.
	if m.transientMsg != "" {
		inner = append(inner, sgr(color, "1;36", "» "+core.Asciiize(m.transientMsg)))
	}
	inner = append(inner, "")
	list := m.jira.List()
	if len(list) == 0 {
		inner = append(inner, "  (none — merged SELF PRs show up here)")
	}
	for i, u := range list {
		cursor, key := "  ", u.Key
		if key == "" {
			key = "(no key)"
		}
		label := fmt.Sprintf("#%d  %-10s ", u.PR, key)
		if i == m.jiraSel {
			cursor, label = sgr(color, "1;36", "> "), sgr(color, "1", label)
		}
		inner = append(inner, cursor+label+jiraStateLabel(color, m.app.JiraApproval, u))
	}
	if u, ok := m.selectedJira(); ok {
		inner = append(inner, "", sgr(color, "1", core.Asciiize(u.Title)))
		for _, ln := range core.WrapWidth(core.Asciiize(u.Summary), innerW-2) {
			inner = append(inner, "  "+ln)
		}
		if u.State == core.JiraReady {
			note := "Applying runs exactly these writes (nothing has been written yet):"
			if u.Expired(jiraNow()) {
				note = "This plan is over a day old; applying re-checks the ticket first."
			}
			inner = append(inner, "", sgr(color, "1", note))
			for _, w := range u.Writes {
				for k, ln := range core.WrapWidth(core.Asciiize(w.Summary), innerW-4) {
					prefix := "  • "
					if k > 0 {
						prefix = "    "
					}
					inner = append(inner, prefix+ln)
				}
			}
		}
	}
	return renderPanel(color, "Jira", jobsTitleStyle, jobsBorderStyle, inner, innerW)
}
