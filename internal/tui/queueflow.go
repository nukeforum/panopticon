package tui

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// enqueueDoneMsg carries the outcome of one merge-queue enqueue (core.EnqueuePR).
type enqueueDoneMsg struct {
	c   core.QueueCandidate
	err error
}

// queueNow is the clock the enqueue flow reads (a var so tests can pin it).
var queueNow = time.Now

// autoEnqueue starts an enqueue for each PR core.EligibleEnqueue picks this tick,
// skipping any whose enqueue is still in flight, and prunes the attempt log of PRs that
// are no longer open. Called on each successful collect.
func (m *Model) autoEnqueue() []tea.Cmd {
	open := map[int]bool{}
	for _, r := range m.cached.Table1 {
		open[r.Number] = true
	}
	if m.queue.Prune(open) {
		_ = m.app.SaveQueue(m.queue)
	}
	var cmds []tea.Cmd
	for _, c := range m.app.EligibleEnqueue(m.cached, m.queue, m.jobs, m.holds.HeldSet(), queueNow()) {
		if m.enqueuing[c.Number] {
			continue
		}
		m.enqueuing[c.Number] = true
		app := m.app
		cmds = append(cmds, func() tea.Msg { return enqueueDoneMsg{c: c, err: app.EnqueuePR(c)} })
	}
	return cmds
}

// applyEnqueueDone logs the attempt (so the same head commit is not re-sent), persists
// it, and tells the user.
func (m *Model) applyEnqueueDone(msg enqueueDoneMsg) {
	delete(m.enqueuing, msg.c.Number)
	m.queue.Record(msg.c, msg.err, queueNow())
	_ = m.app.SaveQueue(m.queue)
	m.app.NotifyEnqueued(msg.c, msg.err)
	if msg.err != nil {
		m.setTransient(fmt.Sprintf("merge queue: #%d not added — %s", msg.c.Number, core.Asciiize(msg.err.Error())))
		return
	}
	m.setTransient(fmt.Sprintf("merge queue: added #%d", msg.c.Number))
}

// rowStatuses is core.RowStatuses for the current model: the settings-aware merge slot
// and next-step tag of each SELF and 🔁 row, read with the enqueue flow's clock.
func (m Model) rowStatuses() map[int]core.RowStatus {
	return m.app.RowStatuses(m.cached, m.jobs, m.queue, m.holds.HeldSet(), queueNow())
}
