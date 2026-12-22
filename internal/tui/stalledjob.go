package tui

import (
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// Stalled jobs' prstall tickets (core/stalledjob.go). A stalled job claims its PR's open
// ticket when it starts and comments its outcome there when it ends. Both run the
// agentbus CLI, so they run as commands, off the UI thread; their failures show on the
// status line and never stop the job, except a ticket another agent claimed since the
// dispatch read: then the job stops and the PR is left to that agent.

// stallClaimMsg is a stalled job's claim result. session tells a stale result (the PR's
// job was replaced meanwhile) from this job's.
type stallClaimMsg struct {
	num     int
	session string
	ticket  int64
	err     error
}

// stallNoteMsg is the result of commenting a stalled job's outcome on its ticket.
type stallNoteMsg struct {
	num    int
	ticket int64
	err    error
}

// stallClaimCmd claims j's ticket (core.App.ClaimStallTicket).
func (m *Model) stallClaimCmd(j core.Job) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		id, err := app.ClaimStallTicket(j)
		return stallClaimMsg{num: j.Number, session: j.SessionID, ticket: id, err: err}
	}
}

// applyStallClaim records a claim result on its job: the ticket, or why claiming failed
// (status line and job), or, when another agent holds the ticket, stops the job.
func (m *Model) applyStallClaim(msg stallClaimMsg) {
	j, ok := m.jobs.Get(msg.num)
	if !ok || j.SessionID != msg.session {
		return
	}
	var claimed *core.StallClaimedError
	switch {
	case errors.As(msg.err, &claimed):
		m.host.stop(m, j)
		if cur, ok := m.jobs.Get(msg.num); ok {
			j = cur // stop may have updated the record (rex: block ID cleared)
		}
		j = m.app.CancelJob(j)
		j.Ticket, j.TicketNoted = 0, true // someone else's ticket: no outcome note on it
		j.Summary = claimed.Error() + ": the PR is left to it"
		m.setTransient(fmt.Sprintf("#%d: stalled job stopped — %s", msg.num, claimed.Error()))
	case msg.err != nil:
		j.Ticket = msg.ticket
		j.TicketErr = "claim: " + core.Asciiize(msg.err.Error())
		m.setTransient(fmt.Sprintf("#%d stall ticket %s", msg.num, j.TicketErr))
	default:
		j.Ticket, j.TicketErr = msg.ticket, ""
	}
	m.jobs.Put(j)
	_ = m.app.SaveJobs(m.jobs)
}

// stallNotePending reports whether j's outcome is still to go on its ticket: a stalled
// job that claimed one and has ended. clearFinished keeps such a job until it is noted.
func stallNotePending(j core.Job) bool {
	return j.Kind == "stalled" && j.Ticket != 0 && !j.TicketNoted && j.IsTerminal()
}

// stallNote is an outcome note owed for a stalled job whose record is gone (oweStallNote).
type stallNote struct {
	job core.Job
	how string
}

// stallOutcomeCmds comments the outcome of every stalled job that ended since the last
// call on its ticket, marking each noted first so it is noted once, and sends the notes
// oweStallNote queued. watch calls it after each artifact sweep.
func (m *Model) stallOutcomeCmds() []tea.Cmd {
	var cmds []tea.Cmd
	for _, n := range m.stallNotes {
		cmds = append(cmds, m.stallNoteCmd(n.job, n.how))
	}
	m.stallNotes = nil
	noted := false
	for _, j := range m.jobs.List() {
		if !stallNotePending(j) {
			continue
		}
		j.TicketNoted = true
		m.jobs.Put(j)
		cmds = append(cmds, m.stallNoteCmd(j, ""))
		noted = true
	}
	if noted {
		_ = m.app.SaveJobs(m.jobs)
	}
	return cmds
}

// stallNoteCmd comments j's outcome (core.StallOutcomeNote; how overrides its state).
func (m *Model) stallNoteCmd(j core.Job, how string) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		return stallNoteMsg{num: j.Number, ticket: j.Ticket, err: app.NoteStallOutcome(j, how)}
	}
}

// applyStallNote shows a failed outcome note on the status line.
func (m *Model) applyStallNote(msg stallNoteMsg) {
	if msg.err != nil {
		m.setTransient(fmt.Sprintf("#%d stall ticket #%d: outcome note failed — %s", msg.num, msg.ticket, core.Asciiize(msg.err.Error())))
	}
}

// dropJob removes j's record as `x` does (core.JobStore.Drop, which leaves a stalled
// job's memo), and queues the outcome note of a stalled job whose outcome is not on its
// ticket yet (stallOutcomeCmds sends it).
func (m *Model) dropJob(j core.Job) {
	m.jobs.Drop(j)
	m.oweStallNote(j, "cleared by the user while "+string(j.State))
}

// oweStallNote queues the outcome note of a stalled job whose record is being cleared, if
// its outcome is not on its ticket yet; how says how it ended.
func (m *Model) oweStallNote(j core.Job, how string) {
	if j.Kind == "stalled" && j.Ticket != 0 && !j.TicketNoted {
		m.stallNotes = append(m.stallNotes, stallNote{job: j, how: how})
	}
}
