package tui

import (
	"fmt"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
	"panopticon/pluginkit"
)

// A job session can end before claude ever started. Claude Code's npm autoupdate
// reinstalls claude in place, even at the same version, every few minutes: for several
// seconds claude is not on PATH, and then for a moment it is only partly written. A
// session launched then ends at once with exit code 127 (`worktree`'s exec, or Rex's
// `env`, found no claude) or 126 (found one it could not execute). Both hosts hand such an
// exit to relaunchAfterExit, which launches the same session command again about every
// second until claude is back or pluginkit.ClaudeStartWait has passed since the first
// launch (the headless sessions' RunSessionRetry waits the same). Meanwhile the job stays
// running: it is not failed, and as an active job it never gets a second one.

// notStartedWithin is how soon after its launch a session's 127/126 exit still means
// claude never started. A launch through `worktree -r <PR URL>` spends a second or two in
// `gh pr view` (and a fetch for a PR without a local branch) before it execs claude;
// plain claude or Rex's `env` fails in milliseconds. A claude that did start runs an
// interactive session with a seed prompt, which takes far longer than this to end, and
// it does not exit 127 or 126 itself. A later exit is not retried: past this bound a
// relaunch with the same --session-id could find that session already on disk.
const notStartedWithin = 10 * time.Second

// relaunchEvery is how long to wait before launching a not-started session again, and
// relaunchWait how long, from the first launch, to keep trying. Tests shorten both.
var (
	relaunchEvery = time.Second
	relaunchWait  = pluginkit.ClaudeStartWait
)

// launchSpec is the session command a job was launched with: a NEW session with its seed
// prompt (MuxCommandNew), or a resume of its session (MuxCommandResume).
type launchSpec struct {
	resume bool
	seed   string
}

// launchRecord is a job session's launches since the last one a user or dispatch asked
// for: first is that launch, last the latest try. waiting is set while a relaunch is
// scheduled (the session ended before claude started).
type launchRecord struct {
	launchSpec
	first, last time.Time
	waiting     bool
}

// relaunchMsg: time to launch job num's session again. first names the launch chain it
// belongs to, so a tick left over from an earlier chain is ignored.
type relaunchMsg struct {
	num   int
	first time.Time
}

// notStartedExit reports whether a session's exit code says its program could not be
// started: 127 is a shell's or env's "command not found", 126 "found but not executable".
// It is the exit-code counterpart of pluginkit.NotStarted.
func notStartedExit(code int) bool { return code == 127 || code == 126 }

// launchJob launches j's session on the host and records it as a fresh launch, the start
// of a new relaunch chain.
func (m *Model) launchJob(j core.Job, spec launchSpec) (core.Job, []tea.Cmd, error) {
	// Taken before the launch: a session may write its status file at once (reportedSince).
	now := time.Now()
	j, cmds, err := m.host.launch(m, j, spec)
	if err != nil {
		return j, nil, err
	}
	m.launches[j.Number] = launchRecord{launchSpec: spec, first: now, last: now}
	return j, cmds, nil
}

// relaunchAfterExit decides, for job num's session that just exited with code, whether it
// ended before claude started and should be launched again. If so it returns the
// command that does that after relaunchEvery; otherwise nil, and the session ends as it
// always has. It relaunches only a 127/126 exit within notStartedWithin of the latest
// launch, by a session that wrote no status, while relaunchWait has not passed since the
// first launch. This is the one place that decision is made, for both hosts.
func (m *Model) relaunchAfterExit(num, code int) tea.Cmd {
	l, ok := m.launches[num]
	delete(m.launches, num)
	if !ok || l.waiting {
		return nil
	}
	now := time.Now()
	if !notStartedExit(code) || now.Sub(l.last) > notStartedWithin || m.reportedSince(num, l.first) ||
		now.Add(relaunchEvery).After(l.first.Add(relaunchWait)) {
		return nil
	}
	l.waiting = true
	m.launches[num] = l
	first := l.first
	return tea.Tick(relaunchEvery, func(time.Time) tea.Msg { return relaunchMsg{num: num, first: first} })
}

// reportedSince reports whether job num's session wrote its status file at or after t. A
// new session's launch removes the previous report first; a resumed one may find an
// older report there, which does not count.
func (m *Model) reportedSince(num int, t time.Time) bool {
	fi, err := os.Stat(m.app.StatusFilePath(num))
	return err == nil && !fi.ModTime().Before(t)
}

// relaunchPending reports whether job num's session is waiting to be launched again.
func (m Model) relaunchPending(num int) bool { return m.launches[num].waiting }

// handleRelaunch launches a waiting job session again, unless the job was cleared,
// cancelled or otherwise left the running states while it waited. A launch that fails
// fails the job, as a failed first launch does (createJobSession).
func (m Model) handleRelaunch(msg relaunchMsg) (tea.Model, tea.Cmd) {
	l, ok := m.launches[msg.num]
	if !ok || !l.waiting || !l.first.Equal(msg.first) {
		return m, nil
	}
	delete(m.launches, msg.num)
	j, ok := m.jobs.Get(msg.num)
	if !ok || !j.InProgressProcessState() {
		return m, nil
	}
	now := time.Now()
	nj, cmds, err := m.host.launch(&m, j, l.launchSpec)
	if err != nil {
		j.State = core.JobFailed
		j.Error = "could not start session: " + core.Asciiize(err.Error())
		m.jobs.Put(j)
		_ = m.app.SaveJobs(m.jobs)
		(&m).setTransient(fmt.Sprintf("#%d: %s", j.Number, j.Error))
		return m, nil
	}
	l.waiting, l.last = false, now
	m.launches[msg.num] = l
	m.jobs.Put(nj)
	_ = m.app.SaveJobs(m.jobs)
	return m, tea.Batch(cmds...)
}

// reattachJob opens a detached job's session through the host (see jobHost.reattach),
// except while its session is waiting to be launched again: a resume then would start a
// second session for the PR.
func (m Model) reattachJob(j core.Job) (tea.Model, tea.Cmd) {
	if m.relaunchPending(j.Number) {
		(&m).setTransient(fmt.Sprintf("#%d: waiting for claude to come back, then its session starts again", j.Number))
		return m, nil
	}
	return m.host.reattach(m, j)
}

// notStartedNote is the transient shown when a session is to be launched again.
func notStartedNote(num, code int) string {
	return fmt.Sprintf("#%d: claude did not start (exit %d), launching its session again", num, code)
}
