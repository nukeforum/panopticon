package tui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// rexHost hosts job sessions as Rex blocks (in a Rex pane, or PANOPTICON_MUX_BACKEND=rex;
// see hostFromEnv). It keeps no per-session state of its own: a job's RexBlockID and
// RexSession record where its session lives, and an empty RexBlockID means the session
// is not running. Rex reports program exits
// on an event stream (WatchExits), which this host turns into rexExitMsg.
//
// Unlike the PTY mux, quitting panopticon leaves Rex-hosted sessions running; the next
// watch adopts the ones whose blocks are still listed.
type rexHost struct {
	rx     *core.RexMux
	label  string // the hosting Rex session, as the user would name it
	self   string // panopticon's own pane when it runs in the hosting session, else ""
	app    *core.App
	ctx    context.Context
	cancel context.CancelFunc
	events chan tea.Msg   // rexExitMsg / rexWatchEndedMsg, read by waitEvent
	watch  sync.WaitGroup // the running exit-event stream goroutine, if any
}

// rexExitMsg: the program in a Rex block exited on its own.
type rexExitMsg struct{ exit core.RexExit }

// rexWatchEndedMsg: the exit-event stream stopped. Exits in the gap are found by the
// liveness re-check that runs when the stream is restarted.
type rexWatchEndedMsg struct{ err error }

// rexWatchRestartMsg: time to restart the exit-event stream.
type rexWatchRestartMsg struct{}

// rexWatchRetry is the delay before restarting a failed exit-event stream.
const rexWatchRetry = 5 * time.Second

func newRexHost(rx *core.RexMux, a *core.App, label string) *rexHost {
	ctx, cancel := context.WithCancel(context.Background())
	return &rexHost{rx: rx, label: label, app: a, ctx: ctx, cancel: cancel, events: make(chan tea.Msg, 16)}
}

func (h *rexHost) hasJobsTab() bool { return false }

func (h *rexHost) name() string { return core.BackendRex }

// init starts the exit-event stream and the command that reads it.
func (h *rexHost) init() tea.Cmd {
	h.startWatch()
	return h.waitEvent()
}

func (h *rexHost) startWatch() {
	h.watch.Add(1)
	go func() {
		defer h.watch.Done()
		err := h.rx.WatchExits(h.ctx, func(x core.RexExit) {
			select {
			case h.events <- rexExitMsg{x}:
			case <-h.ctx.Done():
			}
		})
		select {
		case h.events <- rexWatchEndedMsg{err}:
		case <-h.ctx.Done():
		}
	}()
}

// waitEvent delivers the next host event; it returns nil once the host is shut down so
// the goroutine never outlives the program.
func (h *rexHost) waitEvent() tea.Cmd {
	return func() tea.Msg {
		select {
		case msg := <-h.events:
			return msg
		case <-h.ctx.Done():
			return nil
		}
	}
}

func (h *rexHost) adopt(store *core.JobStore) (bool, error) { return adoptRexJobs(h.rx, store) }

// adoptRexJobs drops the Rex block of every job whose block no longer exists in the
// session it was started in (it ended while no rex-backed watch was running). A job whose
// liveness cannot be checked keeps its block and the error is returned, so a transient
// Rex failure never fails a running job. Shared by both hosts.
func adoptRexJobs(rx *core.RexMux, store *core.JobStore) (bool, error) {
	changed := false
	var firstErr error
	for _, j := range store.List() {
		if j.RexBlockID == "" {
			continue
		}
		alive, err := rx.BlockAlive(j.RexSession, j.RexBlockID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !alive {
			store.Put(withoutRexBlock(j))
			changed = true
		}
	}
	return changed, firstErr
}

// withoutRexBlock records that j's Rex block is gone.
func withoutRexBlock(j core.Job) core.Job {
	j.RexBlockID, j.RexSession = "", ""
	return j
}

// closeRexJob closes j's Rex tab (in the session it lives in) and clears the record. A
// close that fails because the block is already gone counts as closed; any other failure
// keeps the record (the block may still be running) and is shown. Shared by both hosts.
func closeRexJob(m *Model, rx *core.RexMux, j core.Job) {
	if err := rx.In(j.RexSession).Close(j.RexBlockID); err != nil {
		if alive, aerr := rx.BlockAlive(j.RexSession, j.RexBlockID); aerr != nil || alive {
			m.setTransient(fmt.Sprintf("rex: could not close #%d — %s", j.Number, core.Asciiize(err.Error())))
			return
		}
	}
	if cur, ok := m.jobs.Get(j.Number); ok && cur.RexBlockID == j.RexBlockID {
		m.jobs.Put(withoutRexBlock(cur))
	}
}

// rexTabGone is why a job's session ended when its block disappeared with no exit event.
const rexTabGone = "session ended without reporting a status (its Rex tab was closed)"

// recheckRexBlocks asks Rex whether each job's block still exists and ends (sessionEnded,
// with why) every job whose block is gone. Rex sends no exit event for a block that is
// closed rather than exited, such as a tab the user closed, so without this check such a
// job would keep its RexBlockID, and look live, until the next startup. A block whose
// liveness cannot be checked is kept. Shared by both hosts.
func (m *Model) recheckRexBlocks(rx *core.RexMux, why string) {
	for _, j := range m.jobs.List() {
		if j.RexBlockID == "" {
			continue
		}
		if alive, err := rx.BlockAlive(j.RexSession, j.RexBlockID); err == nil && !alive {
			m.sessionEnded(j, why)
		}
	}
}

// rexJobCount is the number of jobs with a recorded Rex tab (RexBlockID); a tab closed by
// hand counts until the next recheck notices.
func rexJobCount(m Model) int {
	n := 0
	for _, j := range m.jobs.List() {
		if j.RexBlockID != "" {
			n++
		}
	}
	return n
}

func (h *rexHost) hosts(j core.Job) bool { return j.RexBlockID != "" }

// recheck re-checks every hosted job's block (recheckRexBlocks).
func (h *rexHost) recheck(m *Model) { m.recheckRexBlocks(h.rx, rexTabGone) }

func rexLabel(j core.Job) string { return fmt.Sprintf("#%d %s", j.Number, j.Kind) }

// launch starts j's session in a new block, without focus.
func (h *rexHost) launch(m *Model, j core.Job, spec launchSpec) (core.Job, []tea.Cmd, error) {
	c := m.app.MuxCommandNew(j, spec.seed)
	if spec.resume {
		c = m.app.MuxCommandResume(j)
	}
	id, err := h.rx.Launch(rexLabel(j), c)
	if err != nil {
		return j, nil, err
	}
	j.RexBlockID, j.RexSession = id, h.rx.Session
	return j, nil, nil
}

// reattach focuses a job's running block, or, when its session has ended, resumes the
// claude session in a new block.
func (h *rexHost) reattach(m Model, j core.Job) (tea.Model, tea.Cmd) {
	if j.RexBlockID != "" {
		if err := h.rx.In(j.RexSession).Focus(j.RexBlockID); err != nil {
			(&m).setTransient("rex: could not focus — " + core.Asciiize(err.Error()))
			return m, nil
		}
		if h.self != "" {
			(&m).setTransient(fmt.Sprintf("focused #%d's Rex tab", j.Number))
		} else {
			(&m).setTransient(fmt.Sprintf("focused #%d in Rex session %s", j.Number, h.label))
		}
		return m, nil
	}
	if j.SessionID == "" {
		(&m).setTransient(fmt.Sprintf("#%d: no session id to resume; x to clear", j.Number))
		return m, nil
	}
	j, _, err := (&m).launchJob(j, launchSpec{resume: true})
	if err != nil {
		(&m).setTransient("rex: could not resume — " + core.Asciiize(err.Error()))
		return m, nil
	}
	m.jobs.Put(j)
	_ = m.app.SaveJobs(m.jobs)
	(&m).setTransient(fmt.Sprintf("re-attached #%d — resuming in Rex", j.Number))
	return m, nil
}

func (h *rexHost) push(m *Model, r muxRow, instr string) error {
	if !r.detached() {
		// Under the rex backend the only in-process rows are scratch shells.
		return fmt.Errorf("select a job session (not a shell pane)")
	}
	if r.job.RexBlockID == "" {
		return fmt.Errorf("#%d has no running session — enter to re-attach", r.job.Number)
	}
	return h.rx.In(r.job.RexSession).Push(r.job.RexBlockID, instr)
}

// stop closes j's block (see closeRexJob).
func (h *rexHost) stop(m *Model, j core.Job) {
	if j.RexBlockID != "" {
		closeRexJob(m, h.rx, j)
	}
}

// liveCount counts running Rex-hosted job sessions plus in-process scratch shells.
func (h *rexHost) liveCount(m Model) int { return m.liveMuxCount() + rexJobCount(m) }

// shutdown stops the event stream and the scratch shells. Rex-hosted job sessions are
// deliberately left running; the next watch adopts them.
func (h *rexHost) shutdown(m *Model) {
	h.stopWatch()
	ptyHost{}.shutdown(m)
}

// stopWatch ends the exit-event stream and waits for its goroutine (and rex process).
func (h *rexHost) stopWatch() {
	h.cancel()
	h.watch.Wait()
}

// sessionEnded records that j's session is gone. The status artifact is folded first, so
// a session that reported before exiting keeps that outcome; a job still in an
// actively-processing state after that had its session end without saying how it went,
// and is failed (with why) rather than left looking busy.
func (m *Model) sessionEnded(j core.Job, why string) {
	m.jobs.Put(withoutRexBlock(j))
	m.sweepArtifacts()
	if cur, ok := m.jobs.Get(j.Number); ok && cur.InProgressProcessState() {
		cur.State = core.JobFailed
		cur.Error = why
		cur.Summary = why
		m.jobs.Put(cur)
	}
	_ = m.app.SaveJobs(m.jobs)
	m.setTransient(fmt.Sprintf("#%d — Rex session ended", j.Number))
}

// handleRexMsg processes a host event and returns the command that waits for the next.
func (m Model) handleRexMsg(h *rexHost, msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case rexExitMsg:
		for _, j := range m.jobs.List() {
			if j.RexBlockID == msg.exit.BlockID {
				if relaunch := (&m).relaunchAfterExit(j.Number, msg.exit.ExitCode); relaunch != nil {
					// The block closed with its program; the job keeps running meanwhile.
					m.jobs.Put(withoutRexBlock(j))
					_ = m.app.SaveJobs(m.jobs)
					(&m).setTransient(notStartedNote(j.Number, msg.exit.ExitCode))
					return m, tea.Batch(h.waitEvent(), relaunch)
				}
				(&m).sessionEnded(j, fmt.Sprintf("session exited (code %d) without reporting a status", msg.exit.ExitCode))
				break
			}
		}
		return m, h.waitEvent()
	case rexWatchEndedMsg:
		if errors.Is(msg.err, context.Canceled) || h.ctx.Err() != nil {
			return m, nil
		}
		(&m).setTransient("rex: exit detection stopped, retrying — " + core.Asciiize(fmt.Sprint(msg.err)))
		return m, tea.Tick(rexWatchRetry, func(time.Time) tea.Msg { return rexWatchRestartMsg{} })
	case rexWatchRestartMsg:
		if h.ctx.Err() != nil {
			return m, nil
		}
		h.startWatch()
		// Exits during the gap were missed: re-check every hosted job's block.
		(&m).recheckRexBlocks(h.rx, "session ended without reporting a status (while exit detection was down)")
		return m, h.waitEvent()
	}
	return m, nil
}
