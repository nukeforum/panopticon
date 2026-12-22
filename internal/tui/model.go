package tui

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	zone "github.com/lrstanley/bubblezone/v2"

	"panopticon/internal/atc"
	"panopticon/internal/core"
	"panopticon/internal/wtstatus"
)

// transientTTLTicks is the number of secondMsg ticks a transient event confirmation
// stays on the Jobs-panel top border before it auto-dismisses.
const transientTTLTicks = 4

// Top-level tabs shown at the top of the screen. Tracker is the accordion PR dashboard
// (all four sections); Jobs is the mux terminal-multiplexer tab. Model.activeTab selects
// between them, and the mux is shown exactly when activeTab == tabJobs (this folds in the
// former muxOpen toggle — there is no separate open/closed bool).
const (
	tabTracker = iota
	tabJobs
	tabATC
)

type secondMsg struct{}

type quitMsg struct{}

type collectDoneMsg struct {
	rm           core.RenderModel
	newStored    core.PriorState
	approvedSelf []int              // SELF PRs now APPROVED — the beg-clear trigger set
	mergedSelf   []core.DispRec     // SELF PRs that merged this tick — reported to the ticketing provider
	worktrees    map[string]string  // branch -> worktree path (from the configured clone)
	leases       map[string]string  // worktree path -> why it is leased (core.WorktreeLeases)
	atcSnap      *atc.Snapshot      // the ATC board, when ATC is in use on this machine
	jobPRs       map[int]core.JobPR // what GitHub said of the jobs' PRs the gather did not list
	stall        core.StallRun      // the gather's stall verdicts and, when on, the ticket upkeep's result
	err          error
	reason       string
}

// begDraftMsg carries the result of a clock/`B`-triggered beg compose: on ok the
// composed message + resolved channel + covered PRs are staged as a review draft;
// otherwise the compose failed and the channel's in-flight marker is cleared so a
// later tick can retry.
type begDraftMsg struct {
	channel string
	prs     []int
	message string
	ok      bool
	err     string
}

// begSentMsg carries the result of posting an accepted beg draft (the SendBegJob
// path). On pushed the draft is cleared and lastBegOn is stamped for each covered PR;
// otherwise the failure is surfaced and the draft is left for another attempt.
type begSentMsg struct {
	channel string
	prs     []int
	pushed  bool
	summary string
	err     string
}

// Model is the Bubble Tea model for `watch`. The framework owns painting, resize
// (WindowSizeMsg) and synchronized output — the Warp fix. The model owns the
// collect timer, the live countdown, notification firing, state persistence, and the
// auto-remediation job lifecycle (interactive muxed sessions on the Jobs tab).
type Model struct {
	app *core.App

	// activeTab is the top-of-screen tab currently shown: tabTracker (the accordion PR
	// dashboard — all four sections) or tabJobs (the mux terminal-multiplexer tab). The
	// mux is shown exactly when activeTab == tabJobs (see muxShown); this folds in the
	// former muxOpen bool.
	activeTab int

	interval   int
	ticksLimit int // 0 = unbounded
	tickCount  int
	countdown  int
	collecting bool
	status     string

	cached core.RenderModel
	stored core.PriorState

	// worktrees maps a SELF PR's branch (headRefName) to its local worktree path,
	// refreshed each gather tick from `git worktree list` in the configured clone. Nil
	// when no clone is configured / git is unavailable; a branch with no entry renders
	// "(no worktree)" on its SELF row's second line.
	worktrees map[string]string
	// leases maps each leased worktree path to why (core.WorktreeLeases), refreshed with
	// worktrees. dispatchJobs starts no job for a PR whose worktree is leased.
	leases map[string]string
	// stalls is the last gather's stall verdict per SELF PR (core.ProcessStalls): the
	// SELF row's stall indicator and reasons line (stall.go).
	stalls map[int]core.StallVerdict
	// stallNotes are stalled-job outcome notes owed for jobs cleared before they were
	// noted (dropJob); stallOutcomeCmds sends them.
	stallNotes []stallNote
	// atc is air traffic control for this machine (internal/atc); nil when it could not
	// be opened, and in tests. atcSnap is the board as last read (atcRead: at least once;
	// atcErr: why the last read failed) and feeds both the ATC tab and the lease check.
	// atcBoard says the board is authoritative for leases: ATC is in use here and the
	// last collect read it, so leases holds only git-worktree locks.
	atc        *atc.Env
	atcSnap    atc.Snapshot
	atcRead    bool
	atcBoard   bool
	atcErr     string
	atcLoading bool
	atcScroll  int
	atcTick    int
	// atcHist is ATC's history (events, waits, the tuner, emulators) for the tab's lower
	// sections. It is read apart from the board and far less often: see refreshATCHistory.
	// atcHistTick is the atcTick at which it was last asked for.
	atcHist        atc.History
	atcHistRead    bool
	atcHistLoading bool
	atcHistTick    int
	// atcFilter narrows the tab's events to those containing it; atcFiltering says the
	// keyboard is typing it. atcLapsed lists the leases that are no longer in force.
	atcFilter    string
	atcFiltering bool
	atcLapsed    bool
	// leaseWaits maps a PR that would have started a job this cycle, but whose worktree
	// is leased, to the lease reason; its SELF row's worktree line says the job waits.
	leaseWaits map[int]string
	// wtStatus maps each SELF worktree path to its wtstatus verdict, refreshed by the
	// worktreeStatusCmd each successful gather starts.
	wtStatus map[string]wtstatus.Verdict

	jobs *core.JobStore
	// jobPRs is GitHub's last answer about each job's PR that the last successful gather
	// did not list (core.App.JobPRs): clearFinished clears the jobs of merged and closed
	// ones. Replaced whole by each successful gather, never changed in place, because the
	// next collect reads it off the UI thread.
	jobPRs    map[int]core.JobPR
	viewing   bool
	actionMsg string // persistent job-status hint (bottom of the Jobs panel)

	// Accordion / two-level cursor. SELF (secSelf) is PINNED OPEN — it always renders as
	// a full panel with its rows and never collapses. The other three (💬 responses,
	// 🔁 commits, Jobs) are the collapsible accordion: at most ONE of THOSE is expanded
	// (a full panel) at a time; the rest are one-line bars. So SELF's rows and one
	// expanded collapsible's rows can show simultaneously.
	//   - SECTION focus (expanded == -1): ↑/↓ move secCursor among all four sections;
	//     →/enter enters ROW focus on secCursor's section (opening it, if a collapsible,
	//     closing any other open collapsible); ←/esc is a no-op.
	//   - ROW focus (expanded >= 0): ↑/↓ move rowCursor among the row-focused section's
	//     rows; ←/esc exits row focus (collapsing a collapsible back to a bar; for SELF
	//     it just drops the row cursor — SELF's rows stay visible); n opens the focused
	//     row's PR URL; per-panel actions operate on the row at rowCursor. Only the
	//     row-focused section (== expanded) shows the "> " row cursor.
	// expanded is therefore the ROW-FOCUSED section (or -1); SELF renders regardless.
	secCursor int // section-level highlight (0..numSections-1)
	expanded  int // index of the row-focused section, or -1 = SECTION focus
	rowCursor int // focused row within the row-focused section

	// Unseen tracking (session-scoped; NEVER persisted). SELF is pinned open (always
	// visible), so it carries NO badge and never accrues unseen — only the three
	// collapsible sections do. For a collapsible that is NOT currently expanded, each
	// collectDoneMsg adds to unseen[s] every element that is NEW (its ID is absent from
	// seen[s], the snapshot taken at the section's last expand) OR flagged changed this
	// cycle (ListRow.New; jobs carry no per-cycle flag, so only newness raises them).
	// Expanding a section clears unseen[s]
	// and re-snapshots seen[s], so the badge resets to 0 and only subsequent new/changed
	// elements re-raise it. Element ID = PR Number (SELF/💬/🔁) or job Number (Jobs).
	// Before a section's first expand seen[s] is empty, so its initial elements all count
	// as new (everything is unseen until you look at it).
	seen   [numSections]map[int]bool
	unseen [numSections]map[int]bool

	// transientMsg is an event confirmation (cleared/cancelled/reconciled/refreshing/
	// beg results) shown at the TOP-RIGHT of the Jobs panel. It auto-dismisses: setting
	// it arms transientTTL, decremented once per secondMsg tick (deterministic, not
	// wall-clock) and cleared at zero.
	transientMsg string
	transientTTL int

	// scroll is the number of body rows scrolled down from the top of the
	// scrollable dashboard body (the pinned header never scrolls). Clamped to
	// [0, maxScroll] at every use; wheel/PgUp/PgDn/Home/End drive it, and ↑/↓ job
	// selection auto-follows so the selected Jobs row is never off-screen.
	scroll int

	// holds (auto-remediation exclusion). Explicit user holds only; a draft PR is
	// auto-held at the eligibility check (see core.EligibleJobs). A mirror of
	// holds.json: `h` on a SELF row and `panopticon hold` / `unhold` change the file
	// (core.SetHolds), and reloadHolds re-reads it each second and before each dispatch.
	// The pointer is shared by every copy of the Model and updated in place.
	holds *core.HoldStore
	// holdsErr is why the last re-read of holds.json failed ("" when it did not); the
	// last good holds stay in force meanwhile (see reloadHolds).
	holdsErr string
	// dropped pins merged/closed rows (dropped.json) above the sections until `c` clears
	// them; mirrored into cached.MergedClosed (see syncDropped).
	dropped *core.DroppedStore

	// beg (review-request) flags + channel-prompt overlay.
	begs          *core.BegStore
	begPromptOpen bool
	begPromptFor  int
	begInput      textinput.Model

	// clone-path editor — a text-input prompt opened from the settings screen's `clone`
	// row (the clone panopticon reads with `git worktree list` to resolve SELF-row
	// worktree paths). Enter sets a.ClonePath (leading ~ expanded) and persists it; Esc
	// cancels. Rendered over the settings panel while open.
	clonePromptOpen bool
	cloneInput      textinput.Model

	// beg drafts: the clock-driven review flow. Each collect tick (and manual `B`)
	// composes an eligible per-channel batch — flagged AND open AND not-approved AND
	// not-begged-today, weekdays only — into an EPHEMERAL draft (begDrafts, one per
	// target channel, never persisted). begComposing dedupes: a channel with a compose
	// in flight OR a draft already pending is not re-composed, so the tick never
	// re-spawns claude for a draft still awaiting review. The user reviews drafts in the
	// full-screen beg-review panel (begReviewOpen, hotkey `d`): ↑/↓ move between drafts
	// (begReviewSel), a/enter posts the selected draft to its channel (reusing the
	// SendBegJob path — stamping lastBegOn on success), x discards it, PgUp/PgDn scroll
	// the selected message (begReviewScroll). Beg NEVER appears as a Jobs entry now;
	// the review panel is the surface (documented choice).
	begDrafts       []core.BegDraft
	begComposing    map[string]bool
	begReviewOpen   bool
	begReviewSel    int
	begReviewScroll int

	// The ticketing provider (see tickets.go): each merged SELF PR is reported to it, and
	// the full-screen tickets panel (ticketsOpen, hotkey `J`) shows its items.
	tickets     ticketsState
	ticketsOpen bool
	ticketsSel  int

	// Merge queue (queue.json; see core/mergequeue.go and queueflow.go): each collect
	// sends the eligible approved SELF PRs to the merge queue. enqueuing marks PRs with
	// an enqueue in flight, so a tick that lands before it returns does not resend them.
	queue     *core.QueueStore
	enqueuing map[int]bool

	// mux tab — a "terminal multiplexer" tab hosting a REGISTRY of concurrent live
	// PTY-backed sessions (a seeded claude session per job, plus optional scratch shells)
	// rendered through vt virtual-terminal emulators. A left side-list shows every
	// session (live/exited glyph + unread dot); the right primary panel renders the
	// focused session's screen. Sessions are auto-created as PRs become eligible, or
	// started with g on a Tracker SELF row.
	//
	// Two-level focus: LIST focus (muxTermFocus == false) navigates the side list; ↑/↓
	// move muxSel, enter/→ makes the selection the primary and enters TERMINAL focus.
	// TERMINAL focus (muxTermFocus == true) forwards all keys/mouse to the primary
	// session's PTY, except the leader key ctrl+b which returns to LIST focus (esc is not
	// a leader — it forwards to the child).
	// ctrl+q leaves the tab (returns to the Tracker tab; sessions keep running); program
	// quit kills them all.
	//
	// Only the primary (muxFocused) session is em.Render()'d each frame; background
	// sessions run their reader/drain goroutines and raise an unread dot on new output.
	//
	// The tab is shown exactly when activeTab == tabJobs (see muxShown); there is no
	// separate open/closed bool.
	muxSessions  []*muxSession
	muxFocused   int  // registry index shown in the primary panel (-1 == none)
	muxSel       int  // LIST-focus selection cursor
	muxTermFocus bool // false == LIST focus, true == TERMINAL focus
	muxNextID    int  // monotonic unique-id source for registry sessions

	// host is where job sessions run: the in-process PTY mux above (ptyHost, default) or
	// Rex blocks (rexHost). See host.go.
	host jobHost
	// launches records each job session's launch, by PR number, so a session that ends
	// before claude could start is launched again (see relaunch.go).
	launches map[int]launchRecord

	// help overlay — a full-screen modal listing every key binding + the glyph
	// legend. When open the dashboard is not drawn (the timer keeps ticking
	// underneath). Toggled by `h`/`?`; dismissed by `h`/`?`/`esc`/`q`. The overlay
	// is taller than most terminals, so it is height-clipped and scrollable:
	// helpScroll is the current top-line offset (↑/↓/k/j · PgUp/PgDn · Home/End ·
	// wheel), reset to 0 each time the overlay opens.
	helpOpen   bool
	helpScroll int

	// settings overlay — a full-screen modal of editable runtime preferences. ↑/↓
	// (k/j) move the selection, ←/→ (or enter) change the selected value (the free-text
	// `clone` row opens the clone-path editor instead); each change is applied to the
	// live App immediately AND persisted to config.json. Opened by `s`; dismissed by
	// `s`/`esc`/`q`.
	settingsOpen bool
	settingsSel  int

	// collector-error panel — a full-screen modal showing the full gather failure
	// (the persisted last-error file). The header only carries a compact "ERROR"
	// token; the detail lives here. Opened by `e`; dismissed by `e`/`esc`/`q`.
	errOpen    bool
	collectErr string // reason of the most recent collector failure ("" when healthy)

	width  int
	height int
}

// NewModel builds the initial watch model on the default in-process PTY host.
func NewModel(a *core.App, ticksLimit, interval int) Model {
	return newModelWithHost(a, ticksLimit, interval, ptyHost{})
}

// newModelWithHost builds the initial watch model with job sessions on host.
func newModelWithHost(a *core.App, ticksLimit, interval int, host jobHost) Model {
	bi := textinput.New()
	bi.Placeholder = "#channel"
	bi.Prompt = "beg to > "
	bi.CharLimit = 200

	ci := textinput.New()
	ci.Placeholder = "~/path/to/clone (empty = none)"
	ci.Prompt = "clone > "
	ci.CharLimit = 1024

	// Startup reconciliation: a job persisted mid-process (queued/running/pushing) has
	// no live session in this fresh process, so its session died with the previous run.
	// Fail such jobs so they stop masquerading as working — clearable with `x`, and
	// re-dispatchable next cycle. needs_input and ready_review (waiting on the user)
	// survive a restart untouched. Persist once and surface a one-line note in the
	// action bar.
	jobs := a.LoadJobs()
	var startupMsg string
	var startupTTL int
	adopted, adoptErr := host.adopt(jobs)
	reconciled := jobs.ReconcileOrphanedJobs(host.hosts)
	if adopted || len(reconciled) > 0 {
		_ = a.SaveJobs(jobs)
	}
	switch {
	case adoptErr != nil:
		startupMsg = host.name() + ": could not check running sessions — " + core.Asciiize(adoptErr.Error())
		startupTTL = transientTTLTicks
	case len(reconciled) > 0:
		startupMsg = fmt.Sprintf("reconciled %d stalled job(s) from a prior run", len(reconciled))
		startupTTL = transientTTLTicks
	}

	dropped := a.LoadDropped()
	m := Model{
		app:          a,
		dropped:      dropped,
		interval:     interval,
		ticksLimit:   ticksLimit,
		countdown:    interval,
		collecting:   true,
		expanded:     -1, // start in SECTION focus (SELF pinned open; collapsibles are bars)
		status:       "running…",
		cached:       core.RenderModel{GeneratedAt: "starting", MergedClosed: dropped.List()},
		stored:       a.ReadStored(),
		jobs:         jobs,
		begs:         a.LoadBegs(),
		begComposing: map[string]bool{},
		holds:        a.LoadHolds(),
		queue:        a.LoadQueue(),
		enqueuing:    map[int]bool{},
		begInput:     bi,
		cloneInput:   ci,
		muxFocused:   -1, // no primary session until one is added
		host:         host,
		launches:     map[int]launchRecord{},
		transientMsg: startupMsg,
		transientTTL: startupTTL,
	}
	startup := m.startTickets(a.Ticketing.Active())
	m.tickets.startup = startup
	if m.tickets.err != "" && m.transientMsg == "" {
		m.setTransient("ticketing: " + m.tickets.err + " (J)")
	}
	return m
}

func tick1s() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return secondMsg{} })
}

func (m Model) collectCmd() tea.Cmd {
	app := m.app
	st := m.stored
	env := m.atc
	jobNums, jobPRs := make([]int, 0, len(m.jobs.Jobs)), m.jobPRs // read here too: the UI thread owns the store
	for _, j := range m.jobs.List() {
		jobNums = append(jobNums, j.Number)
	}
	keepStallTickets := app.StallTickets // read here, on the UI thread: the settings screen writes it
	return func() tea.Msg {
		facts, err := app.Gather()
		if err != nil {
			return collectDoneMsg{err: err, reason: err.Error()}
		}
		mc := app.ComputeMergedClosed(facts.PRs, st)
		rm := core.Derive(facts, st, mc)
		done := collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State), approvedSelf: core.ApprovedSelfPRs(facts),
			mergedSelf: core.MergedSelf(mc, st), worktrees: core.WorktreeMap(app.ClonePath),
			jobPRs: app.JobPRs(jobNums, facts.PRs, mc, jobPRs, time.Now())}
		// Who is working in a worktree: ATC knows, where it is in use, and it is not
		// fooled by an idle Gradle daemon, a parked shell or an emulator helper. Without
		// it, fall back to any process whose cwd is inside the worktree.
		procs := wtstatus.ProcessCwds
		if env != nil && env.Installed() {
			if snap, err := env.Snapshot(); err == nil {
				done.atcSnap = &snap
				procs = func() []wtstatus.Proc { return nil } // git-worktree locks only
			}
		}
		done.leases = core.WorktreeLeases(app.ClonePath, procs, strconv.Itoa(os.Getpid()))
		// Stall verdicts (and, when on, the stall-ticket upkeep, which runs the agentbus
		// CLI) belong off the UI thread too.
		done.stall = app.ProcessStalls(facts, time.Now(), keepStallTickets)
		// The stalled-job signal, with each candidate's prstall ticket and its claimant
		// (one agentbus read, only when some stalled PR is actionable).
		done.rm.StalledSelf = app.StalledCandidates(done.stall.Entries)
		return done
	}
}

func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.collectCmd(), tick1s(), m.host.init()}
	cmds = append(cmds, m.tickets.startup...)
	return tea.Batch(cmds...)
}

// activeJobs returns the current job list (sorted).
func (m Model) jobList() []core.Job { return m.jobs.List() }

func (m Model) jobsByNum() map[int]core.Job {
	out := map[int]core.Job{}
	for _, j := range m.jobs.List() {
		out[j.Number] = j
	}
	return out
}

// muxShown reports whether the Jobs (mux) tab is currently displayed. It folds in the
// former muxOpen bool: the mux tab is shown exactly when activeTab == tabJobs.
func (m Model) muxShown() bool { return m.activeTab == tabJobs }

// attentionCount is the amber tab-badge count: JobStore jobs that are running (a live
// muxed session), waiting on the user (needs_input / ready_review), or failed. Shown on
// BOTH tab labels so a Tracker user sees the Jobs tab wants attention — including the
// moment an auto-created session is queued (running), so the badge lights on create.
func (m Model) attentionCount() int {
	n := 0
	for _, j := range m.jobs.List() {
		switch j.State {
		case core.JobRunning, core.JobNeedsInput, core.JobReadyReview, core.JobFailed:
			n++
		}
	}
	return n
}

// switchToJobs shows the Jobs (mux) tab in LIST focus, deriving a primary session when
// the registry is non-empty. An empty registry shows the mux empty-state pointing the
// user at auto-create / g on a Tracker SELF row.
func (m *Model) switchToJobs() {
	m.viewing = false
	m.activeTab = tabJobs
	m.muxTermFocus = false
	if len(m.muxSessions) > 0 {
		if m.muxFocused < 0 || m.muxFocused >= len(m.muxSessions) {
			m.muxFocused = 0
		}
		m.setPrimary(m.muxFocused)
	}
	// The merged list may be detached-only (no live sessions) — keep the LIST selection
	// in range so a stranded job is navigable/clearable even with an empty registry.
	m.clampMuxSel()
}

// switchToTracker returns to the Tracker (accordion dashboard) tab. Mux sessions keep
// running in the registry — switching tabs never tears them down.
func (m *Model) switchToTracker() {
	m.activeTab = tabTracker
	m.muxTermFocus = false
}

// tabSwitchKey applies a tab-switch key (`1`→Tracker, `2`/`t`→Jobs, `3`/`a`→ATC,
// tab/shift+tab cycle) and reports whether the key was one, with the command the switch
// starts (the ATC tab reads the board as it opens). Shared by every tab's key handler so
// the keys behave identically from each. Under Rex there is no Jobs tab: its keys do
// nothing and the cycle skips it.
func (m *Model) tabSwitchKey(s string) (tea.Cmd, bool) {
	tabs := []int{tabTracker, tabATC}
	if m.host.hasJobsTab() {
		tabs = []int{tabTracker, tabJobs, tabATC}
	}
	to := -1
	switch s {
	case "1":
		to = tabTracker
	case "2", "t":
		if !m.host.hasJobsTab() {
			return nil, false
		}
		to = tabJobs
	case "3", "a":
		to = tabATC
	case "tab", "shift+tab":
		step := 1
		if s == "shift+tab" {
			step = len(tabs) - 1
		}
		for i, tab := range tabs {
			if tab == m.activeTab {
				to = tabs[(i+step)%len(tabs)]
			}
		}
	}
	switch to {
	case tabTracker:
		m.switchToTracker()
	case tabJobs:
		m.switchToJobs()
	case tabATC:
		return m.switchToATC(), true
	default:
		return nil, false
	}
	return nil, true
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		// bubbles v2 replaced the exported textinput.Width field with SetWidth/Width().
		m.begInput.SetWidth(msg.Width - 12)
		m.cloneInput.SetWidth(msg.Width - 12)
		// Keep the primary session in lock-step with the (now narrower) primary panel
		// interior: resize BOTH the emulator grid and the PTY (see muxSession.resize).
		// Background sessions are resized lazily on focus (setPrimary).
		if m.muxShown() {
			if s := m.focusedSession(); s != nil {
				cols, rows := m.muxPrimaryInterior()
				s.resize(cols, rows)
			}
		}
		return m, nil
	case tea.MouseMsg:
		// While the mux tab is open, mouse input is forwarded to the primary session only
		// in TERMINAL focus; in LIST focus (and the dashboard's beg-checkbox / scroll
		// handling) mouse is otherwise swallowed. Documented choice: the side list is
		// keyboard-driven, so mouse never moves the LIST selection.
		if m.muxShown() {
			if m.muxTermFocus {
				if s := m.focusedSession(); s != nil {
					s.sendMouse(msg)
				}
			}
			return m, nil
		}
		// While the help overlay is open the wheel scrolls IT (one page per event, like
		// PgUp/PgDn), not the dashboard underneath.
		if m.helpOpen {
			if wm, ok := msg.(tea.MouseWheelMsg); ok {
				_, page, _ := m.helpViewMetrics()
				switch wm.Button {
				case tea.MouseWheelUp:
					m.helpScroll -= page
				case tea.MouseWheelDown:
					m.helpScroll += page
				}
				m = m.clampHelpScroll()
			}
			return m, nil
		}
		return m.handleMouse(msg)
	case tea.PasteMsg:
		// Bracketed paste. In TERMINAL focus on the Jobs tab, forward the pasted content
		// to the focused session (otherwise it would be silently dropped). Elsewhere paste
		// is not a dashboard input, so it is ignored.
		if m.muxShown() && m.muxTermFocus {
			if s := m.focusedSession(); s != nil {
				s.sendPaste(msg.Content)
			}
		}
		return m, nil
	case tea.KeyPressMsg:
		// Global full-screen modals draw over BOTH tabs, so their key handlers run before
		// the tab dispatch — otherwise a modal open above the Jobs tab would leak its keys
		// to the mux handler.
		if m.helpOpen {
			return m.handleHelpKey(msg)
		}
		// The clone-path editor opens FROM the settings screen (settingsOpen stays true
		// underneath), so its key handler must run before the settings handler.
		if m.clonePromptOpen {
			return m.handleClonePromptKey(msg)
		}
		if m.settingsOpen {
			return m.handleSettingsKey(msg)
		}
		if m.errOpen {
			return m.handleErrorKey(msg)
		}
		if m.begReviewOpen {
			return m.handleBegReviewKey(msg)
		}
		if m.ticketsOpen {
			return m.handleTicketsKey(msg)
		}
		// Tracker-scoped overlays (only openable while on the Tracker tab). They capture
		// keys before the tab dispatch too, so a tab switch never fires under them.
		if m.begPromptOpen {
			return m.handleBegPromptKey(msg)
		}
		// Tab dispatch: the Jobs tab routes through the mux handler; the Tracker tab runs
		// the accordion cascade.
		if m.activeTab == tabJobs {
			return m.handleMuxKey(msg)
		}
		if m.activeTab == tabATC {
			return m.handleATCKey(msg)
		}
		return m.handleKey(msg)
	case atcMergedMsg:
		m.setTransient("ATC could not record the merged worktree: " + msg.err.Error())
		return m, nil
	case atcSnapshotMsg:
		m.atcLoading = false
		if msg.err != nil {
			m.atcErr = msg.err.Error()
		} else {
			m.atcSnap, m.atcRead, m.atcErr = msg.snap, true, ""
		}
		return m, nil
	case atcHistoryMsg:
		m.atcHistLoading = false
		m.atcHist, m.atcHistRead = msg.hist, true
		return m, nil
	case muxOutputMsg:
		// A session produced a new frame (primary snapshot changed) or background output
		// (unread dot). Re-issue that session's waiter to keep the stream alive — even
		// while the tab is closed (sessions live in the registry until removed). The View
		// re-renders after this Update, so the primary/dot update. A signal from a
		// removed session finds no match and is dropped.
		if s := m.sessionByID(msg.id); s != nil {
			return m, waitMux(s)
		}
		return m, nil
	case muxExitedMsg:
		// A child exited on its own → drop it from the registry (its waiter fired once).
		// Fires after an explicit teardown too, but the session is already gone from the
		// registry then, so it is ignored. A job session that ended before claude could
		// start is launched again (relaunchAfterExit).
		for i, s := range m.muxSessions {
			if s.id == msg.id {
				num, code := s.num, s.exitCode()
				(&m).dropSession(i)
				if num != 0 {
					if relaunch := (&m).relaunchAfterExit(num, code); relaunch != nil {
						(&m).setTransient(notStartedNote(num, code))
						return m, relaunch
					}
				}
				(&m).setTransient(fmt.Sprintf("mux #%d — session ended", num))
				break
			}
		}
		return m, nil
	case relaunchMsg:
		return m.handleRelaunch(msg)
	case rexExitMsg, rexWatchEndedMsg, rexWatchRestartMsg:
		if h, ok := m.host.(*rexHost); ok {
			return m.handleRexMsg(h, msg)
		}
		return m, nil
	case quitMsg:
		// Program quit must reap EVERY in-process session — no leaked process/goroutine.
		// (Rex-hosted job sessions are left running for the next watch to adopt.)
		m.host.shutdown(&m)
		m.activeTab = tabTracker
		return m, tea.Quit
	case secondMsg:
		// Age out any transient event confirmation on the tick (deterministic — no
		// wall-clock), regardless of which countdown/collect path this tick takes.
		if m.transientTTL > 0 {
			m.transientTTL--
			if m.transientTTL == 0 {
				m.transientMsg = ""
			}
		}
		// Apply any `panopticon cancel <n>` requests (watch is the sole jobs.json writer
		// while it runs), then keep the mux side-list / SELF-row job glyphs fresh between
		// collects by folding any status artifacts the watched sessions wrote.
		(&m).applyCancelRequests()
		(&m).sweepArtifacts()
		notes := tea.Batch((&m).stallOutcomeCmds()...)
		// Pick up holds set or cleared by `panopticon hold` / `unhold` (the ✋ marker, g).
		(&m).reloadHolds()
		// Keep the board current while it is on screen.
		var board tea.Cmd
		if m.atcTick++; m.activeTab == tabATC {
			var history tea.Cmd
			if m.atcTick%atcRefreshSeconds == 0 {
				board = (&m).refreshATC()
			}
			if m.atcTick-m.atcHistTick >= atcHistorySeconds {
				history = (&m).refreshATCHistory()
			}
			board = tea.Batch(board, history)
		}
		board = tea.Batch(board, notes)
		if m.collecting {
			return m, tea.Batch(tick1s(), board)
		}
		if m.countdown > 0 {
			m.countdown--
			return m, tea.Batch(tick1s(), board)
		}
		m.collecting = true
		m.status = "running…"
		return m, tea.Batch(tick1s(), m.collectCmd(), board)
	case worktreeStatusMsg:
		m.wtStatus = msg.status
		return m, nil
	case collectDoneMsg:
		m.collecting = false
		m.tickCount++
		// Close the Rex tabs that outlived their job record (a failed close, or a record
		// replaced while its tab was open), whether or not the gather worked.
		(&m).retryRexOrphans()
		var cmds []tea.Cmd
		if msg.err != nil {
			// Keep the header compact — just a flag + the affordance; the full reason
			// (and the persisted diagnostic) is viewable in the `e` error panel.
			m.status = "ERROR"
			m.collectErr = msg.reason
		} else {
			m.status = "ok"
			m.collectErr = ""
			m.cached = msg.rm
			if m.dropped.Add(msg.rm.MergedClosed) {
				_ = m.app.SaveDropped(m.dropped)
			}
			(&m).syncDropped()
			cmds = append(cmds, (&m).recordMerged(msg.mergedSelf)...)
			if c := noteMergedCmd(m.atc, mergedWorktrees(m.app.ClonePath, msg.mergedSelf, msg.worktrees)); c != nil {
				cmds = append(cmds, c)
			}
			m.worktrees = msg.worktrees
			m.leases = msg.leases
			m.stalls = core.StallVerdicts(msg.stall.Entries)
			if t := stallTransient(msg.stall); t != "" {
				(&m).setTransient(t)
			}
			if m.atcBoard = msg.atcSnap != nil; m.atcBoard {
				m.atcSnap, m.atcRead, m.atcErr = *msg.atcSnap, true, ""
			}
			if c := worktreeStatusCmd(m.app.ClonePath, msg.worktrees, msg.rm.Table1); c != nil {
				cmds = append(cmds, c)
			}
			m.app.FireNotifications(msg.rm)
			_ = m.app.WriteState(msg.rm)
			m.stored = msg.newStored
			m.jobPRs = msg.jobPRs // for sweepArtifacts below
			// Auto-clear beg flags for PRs that are now APPROVED (operate on the live
			// store to avoid clobbering concurrent UI toggles), then persist + notify.
			if cleared := m.begs.ClearFor(msg.approvedSelf); len(cleared) > 0 {
				_ = m.app.SaveBegs(m.begs)
				(&m).setTransient("beg cleared — " + joinHashNums(cleared) + " approved")
			}
			// Fold any status artifacts the watched sessions wrote, then auto-create
			// background sessions for the newly-eligible intents (queue + badge).
			(&m).sweepArtifacts()
			cmds = append(cmds, (&m).stallOutcomeCmds()...)
			// Holds another process changed since the last second's re-read count now,
			// before anything is dispatched or queued.
			(&m).reloadHolds()
			cmds = append(cmds, (&m).dispatchJobs()...)
			// Send approved, unblocked base-branch PRs to the merge queue.
			cmds = append(cmds, (&m).autoEnqueue()...)
			// Clock-driven beg: compose an eligible per-channel batch into a review draft
			// (deduped so a channel with a pending draft / in-flight compose is skipped).
			cmds = append(cmds, (&m).beginBegCompose(false)...)
		}
		// Accrue per-section unseen items for the newly-collected model (skips the
		// expanded section — the user is looking at it). Done after dispatchJobs so the
		// Jobs element set reflects any jobs queued this cycle.
		(&m).accrueUnseen()
		// A refreshed frame may be shorter (fewer PRs/jobs) — re-clamp so scroll and the
		// row cursor never stick past the new end.
		m = m.clampScroll()
		m = m.clampRowCursor()
		if m.ticksLimit > 0 && m.tickCount >= m.ticksLimit {
			// Paint the final frame before quitting: defer one short tick.
			return m, tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return quitMsg{} })
		}
		m.countdown = m.interval
		return m, tea.Batch(cmds...)
	case stallClaimMsg:
		(&m).applyStallClaim(msg)
		return m, nil
	case stallNoteMsg:
		(&m).applyStallNote(msg)
		return m, nil
	case begDraftMsg:
		// A clock/`B` compose finished. Clear the channel's in-flight marker; on success
		// stage (or replace) the channel's review draft and nudge the user to review.
		delete(m.begComposing, msg.channel)
		if !msg.ok {
			(&m).setTransient(fmt.Sprintf("beg compose for %s failed — %s", msg.channel, msg.err))
			return m, nil
		}
		d := core.BegDraft{Channel: msg.channel, Message: msg.message, PRs: append([]int(nil), msg.prs...)}
		if i := m.draftForChannel(msg.channel); i >= 0 {
			m.begDrafts[i] = d
		} else {
			m.begDrafts = append(m.begDrafts, d)
			sort.Slice(m.begDrafts, func(i, j int) bool { return m.begDrafts[i].Channel < m.begDrafts[j].Channel })
		}
		(&m).clampBegReviewSel()
		(&m).setTransient(fmt.Sprintf("beg draft ready for %s — press d to review", msg.channel))
		return m, nil
	case enqueueDoneMsg:
		(&m).applyEnqueueDone(msg)
		return m, nil
	case ticketWorkDoneMsg:
		cmds := (&m).applyTicketWorkDone(msg)
		return m, tea.Batch(cmds...)
	case begSentMsg:
		// A posted draft came back. On success stamp lastBegOn=today for each covered PR
		// (the once/day guard), drop the draft, and confirm; otherwise leave it to retry.
		if !msg.pushed {
			(&m).setTransient(fmt.Sprintf("beg to %s failed — %s", msg.channel, msg.err))
			return m, nil
		}
		today, _ := core.NowDate()
		for _, n := range msg.prs {
			k := strconv.Itoa(n)
			if f, ok := m.begs.Flags[k]; ok {
				f.LastBegOn = today
				m.begs.Flags[k] = f
			}
		}
		_ = m.app.SaveBegs(m.begs)
		(&m).removeDraftForChannel(msg.channel)
		(&m).clampBegReviewSel()
		if len(m.begDrafts) == 0 {
			m.begReviewOpen = false
		}
		(&m).setTransient(fmt.Sprintf("beg sent to %s (%s)", msg.channel, msg.summary))
		return m, nil
	}
	return m, nil
}

// setTransient posts a transient event confirmation (top-right of the Jobs panel)
// and arms its TTL. Pointer receiver so value-receiver handlers call it via (&m).
func (m *Model) setTransient(msg string) {
	m.transientMsg = msg
	m.transientTTL = transientTTLTicks
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

// RunWatch parses watch options, pins the repo, and runs the Bubble Tea program.
func RunWatch(a *core.App, args []string) int {
	ticks := 0
	intervalOverride := ""
	repoArg := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--once":
			ticks = 1
		case arg == "--ticks":
			i++
			if i < len(args) {
				ticks = atoiDefault(args[i], 1)
			}
		case strings.HasPrefix(arg, "--ticks="):
			ticks = atoiDefault(arg[len("--ticks="):], 1)
		case arg == "--interval":
			i++
			if i < len(args) {
				intervalOverride = args[i]
			}
		case strings.HasPrefix(arg, "--interval="):
			intervalOverride = arg[len("--interval="):]
		case arg == "--repo":
			i++
			if i < len(args) {
				repoArg = args[i]
			}
		case strings.HasPrefix(arg, "--repo="):
			repoArg = arg[len("--repo="):]
		case arg == "--plain" || arg == "--alt":
			// Accepted for backward compat; Bubble Tea owns the TUI, so this is a no-op.
		case arg == "--debug":
			a.Debug = true
		default:
			fmt.Fprintf(a.Err, "panopticon: watch: unknown option '%s'\n", arg)
			return 1
		}
	}

	_ = os.MkdirAll(a.Dir, 0o755)
	lock, ok := a.LockFor("watch")
	if !ok {
		return 1
	}
	defer lock.Release()
	interval, cfgRepo, cfgClone := a.ReadConfig()
	repo := core.ResolveRepoPinned(repoArg, cfgRepo)
	if !core.ValidRepo(repo) {
		fmt.Fprintln(a.Err, "panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first")
		return 1
	}
	a.ResolveContext(repo)
	if a.ClonePath == "" {
		a.ClonePath = cfgClone
	}
	if intervalOverride != "" {
		if n, err := strconv.Atoi(intervalOverride); err == nil {
			interval = n
		} else {
			interval = 0
		}
	}
	if interval < 1 {
		interval = 600
	}
	a.Interval = interval

	// Suppress dry-run notification prints in the TUI (they would corrupt the
	// frame). Real notifications still go out through the notifier.
	a.Out = io.Discard

	// Initialize the global bubblezone manager before building the program so the
	// SELF-PR checkbox zones are registered on the first paint. Alt-screen and mouse
	// cell-motion are no longer program options in bubbletea v2 — they are declared on
	// the View each frame (see Model.View: v.AltScreen / v.MouseMode). Trade-off: with
	// mouse capture on, the terminal's native click-to-select needs a modifier (e.g.
	// Option-drag in Warp) — accepted, since mouse toggling was the explicit ask.
	zone.NewGlobal()
	host, note, err := hostFromEnv(a)
	if err != nil {
		fmt.Fprintf(a.Err, "panopticon: watch: %s\n", err.Error())
		return 1
	}
	m := newModelWithHost(a, ticks, interval, host)
	if env, err := atc.Open(); err == nil {
		m.atc = env
		// The web dashboard runs beside watch (o on the ATC tab opens it) and outlives it:
		// it is the only thing that records emulator memory over time.
		if _, err := env.StartDashboard(); err != nil {
			note = strings.TrimPrefix(note+" · ATC dashboard: "+err.Error(), " · ")
		}
	} else {
		note = strings.TrimPrefix(note+" · ATC: "+err.Error(), " · ")
	}
	if note != "" { // why job sessions are not in Rex; keep any startup message too
		if m.transientMsg != "" {
			note = m.transientMsg + " · " + note
		}
		m.setTransient(note)
	}
	// Pin the color profile to ANSI-256. bubbletea v2 downsamples/strips color at the
	// program renderer based on the detected terminal profile (a non-TTY output would
	// otherwise emit ZERO color); pinning it reproduces v1's forced-ANSI256 renderer so
	// styled output emits deterministic SGR regardless of TTY detection. Per-call gating
	// on a.Color still yields zero SGR when PANOPTICON_COLOR is off (render() emits none).
	p := tea.NewProgram(m, tea.WithColorProfile(colorprofile.ANSI256))
	// The Rex notifier's escape sequences must not land in the middle of a frame, so
	// they go to the terminal through the program's own output (programOutput).
	if rn, ok := a.Notifier.(*core.RexNotifier); ok {
		rn.W = programOutput{p}
	}
	final, err := p.Run()
	// Close the ticketing provider (a side-loaded one is a process) whatever the model
	// it ended with.
	if fm, ok := final.(Model); ok {
		fm.stopTickets()
	} else {
		m.stopTickets()
	}
	if err != nil {
		fmt.Fprintf(a.Err, "panopticon: watch error: %s\n", err.Error())
		return 1
	}
	return 0
}

// programOutput writes raw bytes to the terminal through a running Bubble Tea program:
// each Write becomes a tea.RawMsg, which the program appends to its output buffer under
// the same lock its renderer uses, so the bytes arrive between frames. Writes come from
// Update (the notifier is called on the event loop), and the program's message channel
// is unbuffered, so the send runs on its own goroutine; it returns once the program
// takes the message or quits.
type programOutput struct{ p *tea.Program }

func (o programOutput) Write(b []byte) (int, error) {
	msg := tea.RawMsg{Msg: string(b)}
	go o.p.Send(msg)
	return len(b), nil
}
