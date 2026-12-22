package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// dispatchJobs auto-creates a BACKGROUND muxed session per eligible intent on each
// collect tick. The decision logic (EligibleJobs) is unchanged — it still honors holds,
// drafts, MaxJobs and per-PR priority — but instead of a headless `claude -p` run each
// intent becomes an interactive muxed session (Phase 2): the session is added to the
// registry WITHOUT switching activeTab (queue + badge; attentionCount surfaces it on both
// tab labels). AUTOFIX=off dispatches nothing. A PR whose worktree is leased (another
// process is working in it) is skipped this cycle and noted in leaseWaits. A PR whose
// last job ended while this collect was running is skipped too: the collect may have read
// it before that job's work, so the next one decides.
//
// The MaxJobs cap counts only the jobs that take a slot (core.Job.TakesSlot): a job
// waiting on the user whose session is not live (jobSessionLive) takes none. Rex blocks
// are re-checked first (host.recheck), so a closed Rex tab frees its job's slot.
func (m *Model) dispatchJobs() []tea.Cmd {
	m.leaseWaits = nil
	if m.app.AutoFix == "off" {
		return nil
	}
	m.host.recheck(m)
	now := time.Now()
	held := m.holds.HeldSet()
	live := m.jobSessionLive
	leased, why := m.leasedPRs()
	if len(leased) > 0 {
		for _, in := range m.app.EligibleJobs(m.cached, m.jobs, held, nil, live, now) {
			if leased[in.Number] {
				if m.leaseWaits == nil {
					m.leaseWaits = map[int]string{}
				}
				m.leaseWaits[in.Number] = why[in.Number]
			}
		}
	}
	todo := m.app.EligibleJobs(m.cached, m.jobs, held, leased, live, now)
	if len(todo) == 0 {
		return nil
	}
	var cmds []tea.Cmd
	for _, intent := range todo {
		cmds = append(cmds, m.createJobSession(intent)...)
	}
	_ = m.app.SaveJobs(m.jobs)
	return cmds
}

// leasedPRs returns the PRs (SELF rows and re-review candidates) whose worktree is
// leased, and each one's lease reason.
func (m *Model) leasedPRs() (map[int]bool, map[int]string) {
	if len(m.leases) == 0 && !m.atcBoard {
		return nil, nil
	}
	leased, why := map[int]bool{}, map[int]string{}
	check := func(n int, branch string) {
		path := m.worktrees[branch]
		if path == "" {
			return
		}
		r := m.leases[path]
		if r == "" && m.atcBoard {
			// The PR's own job session does not hold the worktree against its next job:
			// a finished job whose claude is still open would otherwise block it.
			own := map[string]bool{}
			if j, ok := m.jobs.Get(n); ok && j.SessionID != "" {
				own[j.SessionID] = true
			}
			r = m.atcSnap.HolderOf(path, own)
		}
		if r != "" {
			leased[n], why[n] = true, r
		}
	}
	for _, r := range m.cached.Table1 {
		check(r.Number, r.Branch)
	}
	for _, r := range m.cached.ReviewOthers {
		check(r.Number, r.Branch)
	}
	return leased, why
}

// createJobSession creates a background interactive muxed session for one job intent: a
// running Job with a generated SessionID and a seeded interactive `claude` (via
// MuxCommandNew / the PANOPTICON_MUX_CMD stub) added to the registry. It never switches
// tabs and never steals focus. Head/base come from the PR's SELF row or re-review
// candidate in the last gather (already fetched — no extra gh call), so the prompt names
// the real branches. Returns the session's waiters, or nil on a start failure (recorded
// as a failed job).
func (m *Model) createJobSession(intent core.JobIntent) []tea.Cmd {
	j := core.Job{
		Number: intent.Number, Kind: intent.Kind, State: core.JobRunning,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		FailSig:   intent.FailSig, BuildURLs: intent.BuildURLs,
		SessionID: core.NewSessionID(), Model: m.app.ModelFor(intent.Kind),
	}
	j.Branch, j.Base = m.cached.PRBranches(j.Number)
	j.HeadOid = m.cached.HeadOf(j.Number)
	if j.Kind == "stalled" {
		j.StallKey, j.Blockers, j.Ticket, j.TicketErr = intent.Stalled.Key, intent.Stalled.Blockers, intent.Stalled.Ticket, intent.Stalled.TicketErr
	}
	if j.Kind == "stalled" || j.Kind == "ci" {
		// The session reads the playbook file (a ci job one section of it): put the
		// shipped one there, unless the user has their own.
		if err := m.app.EnsureStalledPlaybook(); err != nil {
			m.setTransient(fmt.Sprintf("#%d stalled playbook: %s", j.Number, core.Asciiize(err.Error())))
		}
	}
	// The status file is keyed by PR number: drop a prior session's report so this one
	// is not instantly folded to that session's final state.
	m.app.RemoveStatusFile(j.Number)
	seed := m.app.SeedFor(j)
	j, cmds, err := m.launchJob(j, launchSpec{seed: seed})
	if err != nil {
		j.State = core.JobFailed
		j.Error = "could not start session: " + core.Asciiize(err.Error())
		m.jobs.Put(j)
		return nil
	}
	m.jobs.Put(j)
	if j.Kind == "stalled" && m.app.StallStore != nil {
		cmds = append(cmds, m.stallClaimCmd(j))
	}
	return cmds
}

// manualIntentFor derives a manual-start intent for a PR from the current render model,
// using the same priority as EligibleJobs (core.RenderModel.SignalKind: rebase DIRTY > ci
// failing > feedback), else a plain rebase (the operator explicitly asked to start it).
func (m Model) manualIntentFor(prNum int) core.JobIntent {
	switch m.cached.SignalKind(prNum) {
	case "ci":
		for _, cf := range m.cached.CIFailures {
			if cf.Number == prNum {
				return core.JobIntent{Number: prNum, Kind: "ci", FailSig: core.SignatureOf(cf.Checks), BuildURLs: cf.URLs}
			}
		}
	case "feedback":
		return core.JobIntent{Number: prNum, Kind: "feedback"}
	case "stalled":
		for _, c := range m.cached.StalledSelf {
			if c.Number == prNum {
				return core.JobIntent{Number: prNum, Kind: "stalled", Stalled: c}
			}
		}
	}
	return core.JobIntent{Number: prNum, Kind: "rebase"}
}

// manualStartJob is the `g` (start) / `G` (force) manual override on a Tracker SELF row:
// it creates a job session for the focused PR REGARDLESS of eligibility, honoring an
// active hold unless force is set, then stays on the Tracker tab with the badge lit. A PR
// that already has an active job is not duplicated.
func (m Model) manualStartJob(prNum int, force bool) (tea.Model, tea.Cmd) {
	if !force && m.holds.HeldSet()[prNum] {
		(&m).setTransient(fmt.Sprintf("#%d is held — h to unhold, or G to force", prNum))
		return m, nil
	}
	if j, ok := m.jobs.Get(prNum); ok && j.IsActive() {
		if !m.host.hasJobsTab() {
			// rex: bring up the job's tab, resuming its session if it ended.
			return m.reattachJob(j)
		}
		(&m).setTransient(fmt.Sprintf("#%d already has an active job — see the Jobs tab", prNum))
		return m, nil
	}
	cmds := (&m).createJobSession(m.manualIntentFor(prNum))
	_ = m.app.SaveJobs(m.jobs)
	if !m.host.hasJobsTab() {
		if j, _ := m.jobs.Get(prNum); j.State == core.JobFailed {
			(&m).setTransient(fmt.Sprintf("#%d: %s", prNum, j.Error))
		} else {
			(&m).setTransient(fmt.Sprintf("started #%d in Rex — g again focuses it", prNum))
		}
		return m, tea.Batch(cmds...)
	}
	(&m).setTransient(fmt.Sprintf("started #%d — running on the Jobs tab (badge)", prNum))
	return m, tea.Batch(cmds...)
}

// sweepArtifacts is the per-tick notification-artifact sweep: for each known job it reads
// the job's status file (if the watched session wrote one) and folds {glyph, summary,
// state} onto the job via ApplyReportedStatus. This is the sole status home — the mux
// side-list and the SELF-row inline glyph both read the folded JobStore. It first clears
// the finished jobs (clearFinished).
func (m *Model) sweepArtifacts() {
	changed := m.clearFinished()
	for _, j := range m.jobs.List() {
		wasNeedsInput := j.State == core.JobNeedsInput
		if nj, ok := m.app.ApplyReportedStatus(j); ok {
			if nj.State == core.JobNeedsInput && !wasNeedsInput {
				m.app.NotifyJobNeedsInput(nj)
			}
			m.jobs.Put(nj)
			changed = true
		}
	}
	if changed {
		_ = m.app.SaveJobs(m.jobs)
	}
}

// applyCancelRequests applies `panopticon cancel <n>` requests from the CLI: it stops the
// job's live session (if any), marks the job cancelled, persists, and acknowledges the
// request (the CLI waits on that). A request for a PR with no job is just acknowledged.
func (m *Model) applyCancelRequests() {
	reqs := m.app.PendingCancelRequests()
	if len(reqs) == 0 {
		return
	}
	for _, n := range reqs {
		if j, ok := m.jobs.Get(n); ok {
			m.setTransient(fmt.Sprintf("cancelled #%d (panopticon cancel)", n)) // a failed close below has the last word
			m.host.stop(m, j)
			j, _ = m.jobs.Get(n) // stop may have updated the record (rex: block ID cleared)
			m.jobs.Put(m.app.CancelJob(j))
		}
	}
	if err := m.app.SaveJobs(m.jobs); err != nil {
		// Leave the requests pending (the CLI must not report an unpersisted cancel);
		// the next tick retries the save.
		m.setTransient("cancel: could not save jobs.json — " + core.Asciiize(err.Error()))
		return
	}
	for _, n := range reqs {
		m.app.ClearCancelRequest(n)
	}
}

// clearFinished clears the jobs nobody needs any more: those that were ALREADY checked off
// (pushed / nothing to do) before this sweep, so a ✅ stays visible for one full cycle, and
// those whose PR GitHub says is merged or closed (endedJobs), whatever their state. It
// drops each one's live session and status file. A checked-off job leaves a memo so a
// later dispatch waits for new activity (core.ClearCheckedOff / EligibleJobs); an ended
// PR's job leaves none (core.ClearEnded). Two jobs wait: the one whose session the user is
// typing into (TERMINAL focus), until they leave it, and a stalled one whose outcome is not
// on its ticket yet, for stallOutcomeCmds. A cleared job's Rex tab that cannot be closed
// stays on RexOrphans (retryRexOrphans) and its failure is what the status line shows.
// Reports whether the store changed.
func (m *Model) clearFinished() bool {
	typing := -1
	if m.activeTab == tabJobs && m.muxTermFocus {
		if s := m.focusedSession(); s != nil {
			typing = s.num
		}
	}
	keep := func(n int) bool {
		j, _ := m.jobs.Get(n)
		return n == typing || stallNotePending(j)
	}
	var notes []string
	cleared := m.jobs.ClearCheckedOff(keep)
	if len(cleared) > 0 {
		nums := make([]int, 0, len(cleared))
		for _, j := range cleared {
			nums = append(nums, j.Number)
		}
		notes = append(notes, "auto-cleared checked-off "+joinHashNums(nums))
	}
	for _, j := range m.endedJobs(keep) {
		how := m.jobPRs[j.Number].Ended()
		state := strings.ReplaceAll(string(j.State), "_", " ")
		m.jobs.ClearEnded(j.Number, how)
		m.oweStallNote(j, fmt.Sprintf("cleared because the PR was %s (it was: %s)", how, state))
		note := fmt.Sprintf("cleared #%d: PR %s (job was: %s", j.Number, how, state)
		if j.State == core.JobNeedsInput {
			note += ", its question is dropped"
		}
		notes = append(notes, note+")")
		cleared = append(cleared, j)
	}
	if len(cleared) == 0 {
		return false
	}
	// Said before the teardown, so a tab that cannot be closed has the last word.
	m.setTransient(strings.Join(notes, " · "))
	for _, j := range cleared {
		m.app.RemoveStatusFile(j.Number)
		m.host.stop(m, j)
	}
	m.clampMuxSel()
	return true
}

// endedJobs are the jobs to clear because GitHub said their PR is merged or closed
// (jobPRs), without those keep exempts. One whose session is working (queued / running /
// pushing, with a live session or one about to be launched again) is left until it ends or
// waits for the user.
func (m *Model) endedJobs(keep func(int) bool) []core.Job {
	var out []core.Job
	for _, j := range m.jobs.List() {
		if m.jobPRs[j.Number].Ended() == "" || keep(j.Number) {
			continue
		}
		if j.InProgressProcessState() && (m.jobSessionLive(j) || m.relaunchPending(j.Number)) {
			continue
		}
		out = append(out, j)
	}
	return out
}

// syncDropped mirrors the pinned merged/closed rows into the render model the frame reads.
func (m *Model) syncDropped() {
	m.cached.MergedClosed = m.dropped.List()
}

// jobSessionLive reports whether j's session is live right now, without I/O: a live
// registry session for its PR (the PTY mux), or a Rex block the host records as running
// (host.hosts).
func (m Model) jobSessionLive(j core.Job) bool {
	if m.host.hosts(j) {
		return true
	}
	for _, s := range m.muxSessions {
		if s.num != 0 && s.num == j.Number && s.live() {
			return true
		}
	}
	return false
}

// liveMuxCount is the number of live registry sessions (feeds the header "sessions: N
// live" indicator now that jobs run as muxed sessions rather than headless runs).
func (m Model) liveMuxCount() int {
	n := 0
	for _, s := range m.muxSessions {
		if s.live() {
			n++
		}
	}
	return n
}

// reloadHolds re-reads holds.json into m.holds, so a hold set or cleared by `panopticon
// hold` / `unhold` while watch runs takes effect. It runs each second and on each
// collect just before dispatchJobs and autoEnqueue. A file that cannot be read keeps the
// last good holds in force (dropping them would start jobs on held PRs) and says so once.
func (m *Model) reloadHolds() {
	s, err := m.app.ReadHolds()
	if err != nil {
		if msg := core.Asciiize(err.Error()); msg != m.holdsErr {
			m.holdsErr = msg
			m.setTransient("holds.json: " + msg + " — keeping the last holds")
		}
		return
	}
	m.holdsErr = ""
	*m.holds = *s
}
