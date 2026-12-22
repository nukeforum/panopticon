package tui

import (
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// jobHost is where remediation job sessions run. The Jobs-tab key handlers and the
// dispatch/sweep code talk to the host instead of to a backend directly:
//
//   - ptyHost (what standalone panopticon has always done, and the default outside Rex)
//     runs each session in-process under a PTY, rendered by the Jobs-tab multiplexer.
//   - rexHost (the default inside a Rex pane, or PANOPTICON_MUX_BACKEND=rex) hosts each
//     session as a Rex block; Rex owns the terminal, and the job's RexBlockID and
//     RexSession record where it lives.
//
// Scratch shell panes (`+`) are always in-process PTY panes and are not a host concern.
// Methods take the Model because the PTY backend's registry lives on it.
type jobHost interface {
	// name identifies the backend ("pty" or "rex") for messages.
	name() string
	// hasJobsTab reports whether the Jobs tab exists. Under Rex the sessions are Rex tabs,
	// so the tab is dropped and its job keys (g/p/x) act on Tracker SELF rows instead.
	hasJobsTab() bool
	// init returns the host's startup command (e.g. an exit-event stream), or nil.
	init() tea.Cmd
	// adopt runs once at startup, before orphan reconciliation, to reconcile the persisted
	// store with sessions that are still running. It reports whether the store changed,
	// and any error that left some job's liveness unchecked.
	adopt(store *core.JobStore) (bool, error)
	// hosts reports whether j's session is live in this host right now, without I/O.
	hosts(j core.Job) bool
	// recheck asks, with I/O, whether the sessions hosts believes live still are, and
	// ends (Model.sessionEnded) the jobs whose sessions are gone. A session whose
	// liveness cannot be checked is kept. dispatchJobs runs it before counting slots.
	recheck(m *Model)
	// launch starts j's session from spec: a NEW one with its seed prompt, or a resume. It
	// returns the job as it should be stored and the commands that keep the session's
	// stream alive. It neither focuses the session nor records the launch (see
	// Model.launchJob).
	launch(m *Model, j core.Job, spec launchSpec) (core.Job, []tea.Cmd, error)
	// reattach opens a DETACHED job's session (enter on a detached Jobs row).
	reattach(m Model, j core.Job) (tea.Model, tea.Cmd)
	// push types instr into the session of the selected Jobs row.
	push(m *Model, r muxRow, instr string) error
	// stop ends j's session if it has one. j may already be gone from the store (its Rex
	// block, if any, is then on RexOrphans until stop confirms it closed).
	stop(m *Model, j core.Job)
	// rexMux returns a Rex driver for the blocks recorded in the store (retryRexOrphans),
	// or why there is none.
	rexMux() (*core.RexMux, error)
	// liveCount is the number of live job/shell sessions for the header.
	liveCount(m Model) int
	// shutdown runs on program quit.
	shutdown(m *Model)
}

// hostFromEnv builds the host PANOPTICON_MUX_BACKEND selects, plus a note for the
// startup message when the choice is worth explaining.
//
//   - pty: the in-process mux.
//   - rex: Rex blocks. An unreachable Rex is an error: watch refuses to start rather than
//     run the jobs somewhere the user did not ask for.
//   - auto (unset): rex when panopticon runs in a Rex pane (REX_BLOCK, confirmed by
//     `rex whoami`), else pty. Being inside Rex is only a default, so when Rex cannot be
//     used the jobs go to the in-process mux and the note says why.
//
// Under rex, each job session gets its own tab in, in order: PANOPTICON_REX_SESSION;
// else panopticon's own Rex session, when it runs in a Rex pane; else (explicit rex only)
// a `panopticon-jobs` session, created on first use.
func hostFromEnv(a *core.App) (jobHost, string, error) {
	backend, err := core.ResolveMuxBackend()
	if err != nil {
		return nil, "", err
	}
	switch backend {
	case core.BackendPTY:
		return ptyHost{}, "", nil
	case core.BackendRex:
		rx, err := core.NewRexMux()
		if err != nil {
			return nil, "", err
		}
		h, err := rexHostFor(a, rx, true)
		if err != nil {
			return nil, "", fmt.Errorf("rex backend: %w", err)
		}
		return h, "", nil
	}
	if os.Getenv("REX_BLOCK") == "" {
		return ptyHost{}, "", nil // not in Rex
	}
	const fallback = " — job sessions use the in-process mux (PANOPTICON_MUX_BACKEND=rex to insist)"
	rx, err := core.NewRexMux()
	if err != nil {
		return ptyHost{}, "in a Rex pane, but no rex CLI" + fallback, nil
	}
	h, err := rexHostFor(a, rx, false)
	if err != nil {
		return ptyHost{}, "in a Rex pane, but Rex did not answer (" + core.Asciiize(err.Error()) + ")" + fallback, nil
	}
	if h == nil {
		return ptyHost{}, "REX_BLOCK is set but Rex does not know that pane" + fallback, nil
	}
	return h, "", nil
}

// rexHostFor resolves where a rex host puts job tabs: PANOPTICON_REX_SESSION, else
// panopticon's own session. With neither, it creates/uses `panopticon-jobs` when
// fallback is set, and otherwise returns nil (auto mode: not really running in Rex).
func rexHostFor(a *core.App, rx *core.RexMux, fallback bool) (*rexHost, error) {
	label, self := rx.Session, "" // PANOPTICON_REX_SESSION, used as given
	if label == "" {
		sess, pane, err := ownRexPane(rx)
		if err != nil {
			return nil, err
		}
		switch {
		case pane != "":
			rx.Session, label, self = sess, "this session", pane
		case !fallback:
			return nil, nil
		default:
			label = rexJobsSession
			if _, err := rx.EnsureSession(label); err != nil {
				return nil, err
			}
		}
	}
	h := newRexHost(rx, a, label)
	h.self = self
	return h, nil
}

// ownRexPane returns panopticon's own Rex pane and its session, or "" when panopticon is
// not running in a Rex pane (no REX_BLOCK, or one Rex no longer knows — an inherited,
// stale value). It fails only when Rex cannot answer at all.
func ownRexPane(rx *core.RexMux) (session, pane string, err error) {
	pane = os.Getenv("REX_BLOCK")
	if pane == "" {
		return "", "", nil
	}
	sess, block, err := rx.Whoami()
	if err != nil {
		return "", "", err
	}
	if block != pane || sess == "" {
		return "", "", nil
	}
	return sess, pane, nil
}

// rexJobsSession is where job blocks go when panopticon is not in a Rex pane and
// PANOPTICON_REX_SESSION is unset.
const rexJobsSession = "panopticon-jobs"

// ptyHost is the in-process PTY multiplexer backend. Its own sessions die with panopticon.
// A job with a Rex block (started by a rex-backed watch) is left alone: it counts as
// running elsewhere, so it is never failed as orphaned, resumed a second time, or pushed
// to from here. At startup, if a rex CLI is available, jobs whose Rex tab is gone are
// released back to normal handling; x / cancel / auto-clear close a job's Rex tab.
type ptyHost struct{}

func (ptyHost) hasJobsTab() bool { return true }
func (ptyHost) name() string     { return core.BackendPTY }
func (ptyHost) init() tea.Cmd    { return nil }

// rexMux: the PTY mux has no Rex of its own; a rex CLI, if there is one, reaches the
// blocks a rex-backed watch started.
func (ptyHost) rexMux() (*core.RexMux, error) { return core.NewRexMux() }

// hosts: no in-process session survives a restart, but a Rex-hosted one does.
func (ptyHost) hosts(j core.Job) bool { return j.RexBlockID != "" }

func (ptyHost) liveCount(m Model) int { return m.liveMuxCount() + rexJobCount(m) }

// recheck: the in-process sessions report their own exits; only the Rex tabs of jobs a
// rex-backed watch started need asking. Without a rex CLI they are left as they are (the
// startup message already said so).
func (ptyHost) recheck(m *Model) {
	if rexJobCount(*m) == 0 {
		return
	}
	rx, err := core.NewRexMux()
	if err != nil {
		return
	}
	m.recheckRexBlocks(rx, rexTabGone)
}

// rexOnly explains that j's session can only be driven from a Rex-backed watch.
func rexOnly(j core.Job) error {
	return fmt.Errorf("#%d runs in a Rex tab; run watch in a Rex pane (or PANOPTICON_MUX_BACKEND=rex) to manage it", j.Number)
}

func (ptyHost) adopt(store *core.JobStore) (bool, error) {
	n := 0
	for _, j := range store.List() {
		if j.RexBlockID != "" {
			n++
		}
	}
	if n == 0 {
		return false, nil
	}
	rx, err := core.NewRexMux()
	if err != nil {
		return false, fmt.Errorf("%d job(s) run in Rex, left as they are: %w", n, err)
	}
	return adoptRexJobs(rx, store)
}

func (ptyHost) reattach(m Model, j core.Job) (tea.Model, tea.Cmd) {
	if j.RexBlockID != "" {
		(&m).setTransient(core.Asciiize(rexOnly(j).Error()))
		return m, nil
	}
	return m.reattachDetached(j)
}

// launch adds j's session to the registry as a background session.
func (ptyHost) launch(m *Model, j core.Job, spec launchSpec) (core.Job, []tea.Cmd, error) {
	cols, rows := m.muxPrimaryInterior()
	var s *muxSession
	var err error
	if spec.resume {
		s, err = startMuxSessionResume(m.app, j, m.muxNextID, cols, rows)
	} else {
		s, err = startMuxSessionNew(m.app, j, spec.seed, m.muxNextID, cols, rows)
	}
	if err != nil {
		return j, nil, err
	}
	m.muxNextID++
	m.muxSessions = append(m.muxSessions, s)
	return j, []tea.Cmd{waitMux(s), waitMuxExit(s)}, nil
}

func (ptyHost) push(m *Model, r muxRow, instr string) error {
	if r.detached() && r.job.RexBlockID != "" {
		return rexOnly(r.job)
	}
	if r.detached() {
		return fmt.Errorf("select a live job session (re-attach a detached job first)")
	}
	if r.live.num == 0 {
		return fmt.Errorf("select a job session (not a shell pane)")
	}
	r.live.sendText(instr)
	return nil
}

// stop drops every registry session for j's PR (scratch shells have num 0, so they never
// match a job), and closes j's Rex tab if it has one.
func (ptyHost) stop(m *Model, j core.Job) {
	for i := len(m.muxSessions) - 1; i >= 0; i-- {
		if m.muxSessions[i].num == j.Number {
			m.dropSession(i)
		}
	}
	if j.RexBlockID == "" {
		return
	}
	rx, err := core.NewRexMux()
	if err != nil {
		m.jobs.NoteRexOrphanFailure(j.RexBlockID, core.Asciiize(err.Error()))
		m.setTransient(fmt.Sprintf("#%d's Rex tab is still open (no rex CLI to close it)", j.Number))
		return
	}
	closeRexJob(m, rx, j)
}

func (ptyHost) shutdown(m *Model) {
	for _, s := range m.muxSessions {
		s.close()
	}
	m.muxSessions = nil
	m.muxFocused = -1
}
