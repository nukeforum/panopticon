package tui

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	zone "github.com/lrstanley/bubblezone/v2"

	"panopticon/internal/core"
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
)

type secondMsg struct{}

type quitMsg struct{}

type collectDoneMsg struct {
	rm           core.RenderModel
	newStored    core.PriorState
	approvedSelf []int             // SELF PRs now APPROVED — the beg-clear trigger set
	worktrees    map[string]string // branch -> worktree path (from the configured clone)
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

	jobs      *core.JobStore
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
	// auto-held at the eligibility check (see core.EligibleJobs). Toggled by `h` when
	// the SELF panel is row-focused; persisted to holds.json on toggle.
	holds *core.HoldStore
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
	// (the persisted last-error file). The header only carries a compact "ERROR (e)"
	// token; the detail lives here. Opened by `e`; dismissed by `e`/`esc`/`q`.
	errOpen    bool
	collectErr string // reason of the most recent collector failure ("" when healthy)

	width  int
	height int
}

// settings rows (fixed order shown in the settings overlay).
const (
	setInterval = iota
	setAutofix
	setBegSend
	setMaxJobs
	setColor
	setNotify
	setPadding
	setClone
	setRepo
	numSettings
)

// NewModel builds the initial watch model.
func NewModel(a *core.App, ticksLimit, interval int) Model {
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
	if reconciled := jobs.ReconcileOrphanedJobs(); len(reconciled) > 0 {
		_ = a.SaveJobs(jobs)
		startupMsg = fmt.Sprintf("reconciled %d stalled job(s) from a prior run", len(reconciled))
		startupTTL = transientTTLTicks
	}

	dropped := a.LoadDropped()
	return Model{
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
		begInput:     bi,
		cloneInput:   ci,
		muxFocused:   -1, // no primary session until one is added
		transientMsg: startupMsg,
		transientTTL: startupTTL,
	}
}

func tick1s() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return secondMsg{} })
}

func (m Model) collectCmd() tea.Cmd {
	app := m.app
	st := m.stored
	return func() tea.Msg {
		facts, err := app.Gather()
		if err != nil {
			return collectDoneMsg{err: err, reason: err.Error()}
		}
		mc := app.ComputeMergedClosed(facts.PRs, st)
		rm := core.Derive(facts, st, mc)
		return collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State), approvedSelf: core.ApprovedSelfPRs(facts), worktrees: core.WorktreeMap(app.ClonePath)}
	}
}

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

func (m Model) Init() tea.Cmd {
	return tea.Batch(m.collectCmd(), tick1s())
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

// tabSwitchKey applies a tab-switch key (`1`→Tracker, `2`/`t`→Jobs, tab/shift+tab cycle)
// and reports whether the key was a tab-switch key. Shared by the Tracker base handler
// and the mux LIST-focus handler so the keys behave identically from either tab.
func (m *Model) tabSwitchKey(s string) bool {
	switch s {
	case "1":
		m.switchToTracker()
		return true
	case "2", "t":
		m.switchToJobs()
		return true
	case "tab", "shift+tab":
		if m.activeTab == tabTracker {
			m.switchToJobs()
		} else {
			m.switchToTracker()
		}
		return true
	}
	return false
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
		return m.handleKey(msg)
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
		// registry then, so it is ignored.
		for i, s := range m.muxSessions {
			if s.id == msg.id {
				num := s.num
				(&m).dropSession(i)
				(&m).setTransient(fmt.Sprintf("mux #%d — session ended", num))
				break
			}
		}
		return m, nil
	case quitMsg:
		// Program quit must reap EVERY registry session — no leaked process/goroutine.
		for _, s := range m.muxSessions {
			s.close()
		}
		m.muxSessions = nil
		m.muxFocused = -1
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
		if m.collecting {
			return m, tick1s()
		}
		if m.countdown > 0 {
			m.countdown--
			return m, tick1s()
		}
		m.collecting = true
		m.status = "running…"
		return m, tea.Batch(tick1s(), m.collectCmd())
	case collectDoneMsg:
		m.collecting = false
		m.tickCount++
		var cmds []tea.Cmd
		if msg.err != nil {
			// Keep the header compact — just a flag + the affordance; the full reason
			// (and the persisted diagnostic) is viewable in the `e` error panel.
			m.status = "ERROR (e)"
			m.collectErr = msg.reason
		} else {
			m.status = "ok"
			m.collectErr = ""
			m.cached = msg.rm
			if m.dropped.Add(msg.rm.MergedClosed) {
				_ = m.app.SaveDropped(m.dropped)
			}
			(&m).syncDropped()
			m.worktrees = msg.worktrees
			m.app.FireNotifications(msg.rm)
			_ = m.app.WriteState(msg.rm)
			m.stored = msg.newStored
			// Auto-clear beg flags for PRs that are now APPROVED (operate on the live
			// store to avoid clobbering concurrent UI toggles), then persist + notify.
			if cleared := m.begs.ClearFor(msg.approvedSelf); len(cleared) > 0 {
				_ = m.app.SaveBegs(m.begs)
				(&m).setTransient("beg cleared — " + joinHashNums(cleared) + " approved")
			}
			// Fold any status artifacts the watched sessions wrote, then auto-create
			// background sessions for the newly-eligible intents (queue + badge).
			(&m).sweepArtifacts()
			cmds = append(cmds, (&m).dispatchJobs()...)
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

// setTransient posts a transient event confirmation (top-right of the Jobs panel)
// and arms its TTL. Pointer receiver so value-receiver handlers call it via (&m).
func (m *Model) setTransient(msg string) {
	m.transientMsg = msg
	m.transientTTL = transientTTLTicks
}

// dispatchJobs auto-creates a BACKGROUND muxed session per eligible intent on each
// collect tick. The decision logic (EligibleJobs) is unchanged — it still honors holds,
// drafts, MaxJobs and per-PR priority — but instead of a headless `claude -p` run each
// intent becomes an interactive muxed session (Phase 2): the session is added to the
// registry WITHOUT switching activeTab (queue + badge; attentionCount surfaces it on both
// tab labels). AUTOFIX=off dispatches nothing.
func (m *Model) dispatchJobs() []tea.Cmd {
	if m.app.AutoFix == "off" {
		return nil
	}
	todo := m.app.EligibleJobs(m.cached, m.jobs, m.holds.HeldSet(), time.Now())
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

// createJobSession creates a background interactive muxed session for one job intent: a
// running Job with a generated SessionID and a seeded interactive `claude` (via
// MuxCommandNew / the PANOPTICON_MUX_CMD stub) added to the registry. It never switches
// tabs and never steals focus. Head/base come from the PR's row in the last gather
// (already fetched — no extra gh call), so the seed names the real branches. Returns the
// session's waiters, or nil on a start failure (recorded as a failed job).
func (m *Model) createJobSession(intent core.JobIntent) []tea.Cmd {
	j := core.Job{
		Number: intent.Number, Kind: intent.Kind, State: core.JobRunning,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		FailSig:   intent.FailSig, BuildURLs: intent.BuildURLs,
		SessionID: core.NewSessionID(),
	}
	for _, r := range m.cached.Table1 {
		if r.Number == j.Number {
			j.Branch, j.Base = r.Branch, r.Base
			break
		}
	}
	// The status file is keyed by PR number: drop a prior session's report so this one
	// is not instantly folded to that session's final state.
	m.app.RemoveStatusFile(j.Number)
	seed := m.app.SeedFor(j)
	cols, rows := m.muxPrimaryInterior()
	s, err := startMuxSessionNew(m.app, j, seed, m.muxNextID, cols, rows)
	if err != nil {
		j.State = core.JobFailed
		j.Error = "could not start session: " + core.Asciiize(err.Error())
		m.jobs.Put(j)
		return nil
	}
	m.muxNextID++
	m.muxSessions = append(m.muxSessions, s)
	m.jobs.Put(j)
	return []tea.Cmd{waitMux(s), waitMuxExit(s)}
}

// manualIntentFor derives a manual-start intent for a PR from the current render model,
// using the same priority as EligibleJobs (rebase DIRTY > ci failing > feedback), else a
// plain rebase (the operator explicitly asked to start it).
func (m Model) manualIntentFor(prNum int) core.JobIntent {
	for _, n := range m.cached.DirtySelf {
		if n == prNum {
			return core.JobIntent{Number: prNum, Kind: "rebase"}
		}
	}
	for _, cf := range m.cached.CIFailures {
		if cf.Number == prNum {
			return core.JobIntent{Number: prNum, Kind: "ci", FailSig: core.SignatureOf(cf.Checks), BuildURLs: cf.URLs}
		}
	}
	for _, n := range m.cached.FeedbackSelf {
		if n == prNum {
			return core.JobIntent{Number: prNum, Kind: "feedback"}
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
		(&m).setTransient(fmt.Sprintf("#%d already has an active job — see the Jobs tab", prNum))
		return m, nil
	}
	cmds := (&m).createJobSession(m.manualIntentFor(prNum))
	_ = m.app.SaveJobs(m.jobs)
	(&m).setTransient(fmt.Sprintf("started #%d — running on the Jobs tab (badge)", prNum))
	return m, tea.Batch(cmds...)
}

// sweepArtifacts is the per-tick notification-artifact sweep: for each known job it reads
// the job's status file (if the watched session wrote one) and folds {glyph, summary,
// state} onto the job via ApplyReportedStatus. This is the sole status home — the mux
// side-list and the SELF-row inline glyph both read the folded JobStore.
func (m *Model) sweepArtifacts() {
	changed := m.clearCheckedOff()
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
			for i, s := range m.muxSessions {
				if s.num == n && s.kind != "shell" {
					m.dropSession(i)
					break
				}
			}
			m.jobs.Put(m.app.CancelJob(j))
			m.setTransient(fmt.Sprintf("cancelled #%d (panopticon cancel)", n))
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

// clearCheckedOff auto-clears jobs that were ALREADY checked off (pushed / nothing to do)
// before this sweep — so a ✅ stays visible for one full cycle — dropping each one's live
// session and status file, and leaving a memo so a later dispatch waits for new activity
// (core.ClearCheckedOff / EligibleJobs). The session the user is typing into (TERMINAL
// focus) is kept until they leave it. Reports whether the store changed.
func (m *Model) clearCheckedOff() bool {
	typing := -1
	if m.activeTab == tabJobs && m.muxTermFocus {
		if s := m.focusedSession(); s != nil {
			typing = s.num
		}
	}
	cleared := m.jobs.ClearCheckedOff(func(n int) bool { return n == typing })
	if len(cleared) == 0 {
		return false
	}
	nums := make([]int, 0, len(cleared))
	for _, j := range cleared {
		nums = append(nums, j.Number)
		m.app.RemoveStatusFile(j.Number)
		for i := len(m.muxSessions) - 1; i >= 0; i-- {
			if m.muxSessions[i].num == j.Number {
				m.dropSession(i)
			}
		}
	}
	m.clampMuxSel()
	m.setTransient("auto-cleared checked-off " + joinHashNums(nums))
	return true
}

// syncDropped mirrors the pinned merged/closed rows into the render model the frame reads.
func (m *Model) syncDropped() {
	m.cached.MergedClosed = m.dropped.List()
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

// rowFocus reports whether a section is expanded (ROW focus). Otherwise the two-level
// cursor is at section level (SECTION focus).
func (m Model) rowFocus() bool { return m.expanded >= 0 }

// handleKey routes base-dashboard keys. Global keys (quit/help/settings/error/refresh/
// beg/clear-all/scroll) are handled first regardless of focus; the movement + action
// keys then dispatch to the SECTION- or ROW-focus handler.
func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?":
		// `?` ALWAYS opens the full-screen help overlay — kept reachable even while
		// the SELF panel is row-focused (where `h` is repurposed to hold).
		m.helpOpen = true
		m.helpScroll = 0
		return m, nil
	case "h":
		// Context-sensitive: when the SELF panel is ROW-focused, `h` toggles the hold
		// on the focused SELF PR (excluding it from auto-remediation). Otherwise it
		// opens the help overlay (its default meaning everywhere else).
		if m.rowFocus() && m.expanded == secSelf {
			return m.toggleHoldFocused()
		}
		m.helpOpen = true
		m.helpScroll = 0
		return m, nil
	case "s":
		// Open the full-screen settings overlay (editable runtime preferences).
		m.settingsOpen = true
		m.settingsSel = 0
		return m, nil
	case "1", "2", "tab", "shift+tab", "t":
		// Top-of-screen tab switching (Tracker ⇄ Jobs). `1`→Tracker, `2`→Jobs,
		// tab/shift+tab cycle, and `t` goes to the Jobs (mux) tab (back-compat). Switching
		// to Jobs mirrors the old `t` open: LIST focus, and a primary session is derived if
		// the registry is non-empty (the empty registry shows the empty-state).
		(&m).tabSwitchKey(msg.String())
		return m, nil
	case "e":
		// Open the collector-error panel (full gather diagnostics, off the header).
		m.errOpen = true
		return m, nil
	case "r":
		// Force refresh: fire the SAME gather the countdown issues at zero, and reset
		// the countdown to a full interval. Guarded on m.collecting so a manual refresh
		// never double-fires a collect that is already in flight.
		if m.collecting {
			(&m).setTransient("refresh already in progress…")
			return m, nil
		}
		m.collecting = true
		m.status = "running…"
		m.countdown = m.interval
		(&m).setTransient("refreshing…")
		return m, m.collectCmd()
	case "B":
		return m.triggerBeg()
	case "c":
		// Unpin the merged/closed rows (they stay pinned across ticks/restarts until now).
		if n := m.dropped.Clear(); n > 0 {
			_ = m.app.SaveDropped(m.dropped)
			(&m).syncDropped()
			(&m).setTransient(fmt.Sprintf("cleared %d merged/closed", n))
			m = m.clampScroll()
		} else {
			(&m).setTransient("no merged/closed to clear")
		}
		return m, nil
	case "d":
		// Open the full-screen beg-review panel (accept posts, reject discards). Only
		// meaningful when ≥1 draft is pending; otherwise note it and stay on the dashboard.
		if len(m.begDrafts) == 0 {
			(&m).setTransient("no beg drafts to review")
			return m, nil
		}
		m.begReviewOpen = true
		m.begReviewScroll = 0
		(&m).clampBegReviewSel()
		return m, nil
	case "pgup":
		// Wheel/PgUp/PgDn/Home/End move ONLY the scroll offset — never a cursor.
		_, page, _ := m.scrollMetrics()
		m.scroll -= page
		return m.clampScroll(), nil
	case "pgdown", "pgdn":
		_, page, _ := m.scrollMetrics()
		m.scroll += page
		return m.clampScroll(), nil
	case "home":
		m.scroll = 0
		return m, nil
	case "end":
		_, _, maxScroll := m.scrollMetrics()
		m.scroll = maxScroll
		return m, nil
	}
	if m.rowFocus() {
		return m.handleRowKey(msg)
	}
	return m.handleSectionKey(msg)
}

// handleSectionKey routes movement/expand keys in SECTION focus: ↑/↓ (k/j) move the
// section cursor (clamped); →/enter enters ROW focus on secCursor's section (opening it
// if it is a collapsible — closing any other; SELF is already shown, so this just adds
// the row cursor); ←/esc is a no-op (quit stays on q/ctrl+c).
func (m Model) handleSectionKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		if m.secCursor > 0 {
			m.secCursor--
		}
		return m, nil
	case "down", "j":
		if m.secCursor < numSections-1 {
			m.secCursor++
		}
		return m, nil
	case "right", "enter":
		return m.expandSection(m.secCursor)
	case "left", "esc":
		return m, nil // no-op at section level (do not quit)
	}
	return m, nil
}

// handleRowKey routes movement/collapse keys in ROW focus, the universal `n` opener,
// then delegates per-panel primary/secondary actions to the row-focused section's
// handler. ↑/↓ (k/j) move the row cursor (clamped, auto-scrolled into view); ←/esc exits
// row focus (collapsing a collapsible; SELF's rows stay); n opens the focused PR's URL.
func (m Model) handleRowKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	sec := m.expanded
	switch msg.String() {
	case "up", "k":
		if m.rowCursor > 0 {
			m.rowCursor--
		}
		return m.followRowCursor(), nil
	case "down", "j":
		if m.rowCursor < m.rowCount(sec)-1 {
			m.rowCursor++
		}
		return m.followRowCursor(), nil
	case "left", "esc":
		return m.collapse()
	case "n":
		// Universal opener: open the focused row's PR URL, on EVERY panel.
		return m.openFocusedPR(sec)
	}
	switch sec {
	case secSelf:
		return m.handleSelfRowKey(msg)
	case secResp, secCommits:
		return m.handleListRowKey(msg, sec)
	}
	return m, nil
}

// handleSelfRowKey applies the per-row SELF actions to the PR at rowCursor: space
// toggles the beg flag (opening the channel prompt on toggle-on); enter opens the PR
// URL via the opener seam (n does the same, handled universally in handleRowKey).
func (m Model) handleSelfRowKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	rows := m.cached.Table1
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	switch msg.String() {
	case "space":
		// bubbletea v2's Key.String() returns "space" for the space bar (v1 returned " ").
		(&m).toggleBeg(r.Number)
		if m.begPromptOpen {
			return m, textinput.Blink
		}
		return m, nil
	case "g":
		// Manual start: create a job session for this PR regardless of eligibility
		// (honors an active hold; stays on the Tracker with the badge lit).
		return m.manualStartJob(r.Number, false)
	case "G":
		// Force start: create a session even if the PR is held.
		return m.manualStartJob(r.Number, true)
	case "enter":
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	}
	return m, nil
}

// toggleHoldFocused flips the hold on the SELF PR at rowCursor and persists it. A
// held PR is excluded from all auto-remediation (see core.EligibleJobs); the hold is
// scoped to remediation dispatch only — beg and notifications are unaffected. Reached
// via `h` when the SELF panel is row-focused (see handleKey). `m.holds` is a pointer,
// so the value-receiver copy shares the same store (mirrors the beg pattern).
func (m Model) toggleHoldFocused() (tea.Model, tea.Cmd) {
	rows := m.cached.Table1
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	if m.holds.Toggle(r.Number) {
		_ = m.app.SaveHolds(m.holds)
		(&m).setTransient(fmt.Sprintf("held #%d — no auto-remediation", r.Number))
	} else {
		_ = m.app.SaveHolds(m.holds)
		(&m).setTransient(fmt.Sprintf("unheld #%d — auto-remediation resumed", r.Number))
	}
	return m, nil
}

// handleListRowKey applies the per-row 💬/🔁 action: enter opens the focused PR URL
// via the opener seam (these panels are read-only otherwise).
func (m Model) handleListRowKey(msg tea.KeyMsg, sec int) (tea.Model, tea.Cmd) {
	var rows []core.ListRow
	if sec == secResp {
		rows = m.cached.Responses
	} else {
		rows = m.cached.Commits
	}
	if m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return m, nil
	}
	r := rows[m.rowCursor]
	if msg.String() == "enter" {
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	}
	return m, nil
}

// openFocusedPR is the universal `n` opener: it opens the focused row's PR URL via the
// opener seam, for every panel. SELF / 💬 / 🔁 rows carry a URL directly; Jobs rows carry
// only a PR Number, so the URL is built from the watched repo — except a beg job (a
// synthetic negative Number batching multiple PRs), which has no single PR URL and is a
// no-op with a note.
func (m Model) openFocusedPR(sec int) (tea.Model, tea.Cmd) {
	switch sec {
	case secSelf:
		rows := m.cached.Table1
		if m.rowCursor < 0 || m.rowCursor >= len(rows) {
			return m, nil
		}
		r := rows[m.rowCursor]
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	case secResp, secCommits:
		rows := m.cached.Responses
		if sec == secCommits {
			rows = m.cached.Commits
		}
		if m.rowCursor < 0 || m.rowCursor >= len(rows) {
			return m, nil
		}
		r := rows[m.rowCursor]
		(&m).setTransient(fmt.Sprintf("opening #%d…", r.Number))
		return m, openURLCmd(r.URL)
	}
	return m, nil
}

// expandSection enters ROW focus on section s (for a collapsible this opens it,
// collapsing any other open collapsible — accordion; SELF is already shown so this just
// adds the row cursor), with the row cursor at the top, marks the section seen
// (resetting its unseen badge and snapshotting its current element IDs — a no-op for the
// badge-less SELF), and scrolls the top row into view.
func (m Model) expandSection(s int) (tea.Model, tea.Cmd) {
	m.expanded = s
	m.secCursor = s
	m.rowCursor = 0
	m.viewing = false
	(&m).markSeen(s)
	return m.followRowCursor(), nil
}

// collapse exits ROW focus back to SECTION focus, leaving the section cursor on the
// section just left. A collapsible collapses back to a one-line bar; SELF (pinned open)
// simply drops its row cursor while its rows stay visible.
func (m Model) collapse() (tea.Model, tea.Cmd) {
	if m.expanded >= 0 {
		m.secCursor = m.expanded
	}
	m.expanded = -1
	m.viewing = false
	return m, nil
}

// rowCount is the number of row-cursor-addressable rows in section s.
func (m Model) rowCount(s int) int {
	switch s {
	case secSelf:
		return len(m.cached.Table1)
	case secResp:
		return len(m.cached.Responses)
	case secCommits:
		return len(m.cached.Commits)
	}
	return 0
}

// unseenElem is one element considered for the unseen badge: its stable ID and
// whether it changed this cycle.
type unseenElem struct {
	id      int
	changed bool
}

// elementsFor lists section s's current elements (id + changed-this-cycle flag).
func (m Model) elementsFor(s int) []unseenElem {
	switch s {
	case secSelf:
		out := make([]unseenElem, 0, len(m.cached.Table1))
		for _, r := range m.cached.Table1 {
			out = append(out, unseenElem{r.Number, r.Changed})
		}
		return out
	case secResp:
		out := make([]unseenElem, 0, len(m.cached.Responses))
		for _, r := range m.cached.Responses {
			out = append(out, unseenElem{r.Number, r.New})
		}
		return out
	case secCommits:
		out := make([]unseenElem, 0, len(m.cached.Commits))
		for _, r := range m.cached.Commits {
			out = append(out, unseenElem{r.Number, r.New})
		}
		return out
	}
	return nil
}

// accrueUnseen adds NEW-or-changed elements to each non-expanded section's unseen set
// (see the Model.seen/unseen doc for the exact rule).
func (m *Model) accrueUnseen() {
	for s := 0; s < numSections; s++ {
		if s == secSelf || s == m.expanded {
			// SELF is pinned open (always visible) so it never accrues an unseen badge;
			// the expanded collapsible is the one the user is looking at — skip both.
			continue
		}
		for _, e := range m.elementsFor(s) {
			if !m.seen[s][e.id] || e.changed {
				if m.unseen[s] == nil {
					m.unseen[s] = map[int]bool{}
				}
				m.unseen[s][e.id] = true
			}
		}
	}
}

// markSeen clears section s's unseen set and snapshots its current element IDs as the
// new "seen" baseline (called on expand).
func (m *Model) markSeen(s int) {
	set := map[int]bool{}
	for _, e := range m.elementsFor(s) {
		set[e.id] = true
	}
	m.seen[s] = set
	m.unseen[s] = nil
}

// unseenCounts returns the badge count (unseen set size) per section.
func (m Model) unseenCounts() [numSections]int {
	var c [numSections]int
	for s := 0; s < numSections; s++ {
		c[s] = len(m.unseen[s])
	}
	return c
}

// openURLCmd opens url in the OS browser via a test seam: when PANOPTICON_OPEN_CMD is
// set it runs `bash -c "<cmd> <url>"` (never the real opener — the seam tests use),
// else the platform opener (`open` on darwin, `xdg-open` elsewhere). It swallows the
// result (best-effort) and emits no message.
func openURLCmd(url string) tea.Cmd {
	if url == "" {
		return nil
	}
	return func() tea.Msg {
		if c := os.Getenv("PANOPTICON_OPEN_CMD"); c != "" {
			_ = exec.Command("bash", "-c", c+" "+url).Run()
			return nil
		}
		opener := "xdg-open"
		if runtime.GOOS == "darwin" {
			opener = "open"
		}
		_ = exec.Command(opener, url).Run()
		return nil
	}
}

// handleHelpKey routes keys while the full-screen help overlay is open. It is a
// modal: `h`/`?`/`esc`/`q` dismiss it (returning to the dashboard), `ctrl+c`
// quits the program, the scroll keys (↑/↓ or k/j · PgUp/PgDn · Home/End) move the
// clipped window through the (taller-than-screen) overlay, and every other key is
// swallowed.
func (m Model) handleHelpKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "h", "?", "esc", "q":
		m.helpOpen = false
		return m, nil
	case "up", "k":
		m.helpScroll--
	case "down", "j":
		m.helpScroll++
	case "pgup":
		_, page, _ := m.helpViewMetrics()
		m.helpScroll -= page
	case "pgdown", "pgdn":
		_, page, _ := m.helpViewMetrics()
		m.helpScroll += page
	case "home":
		m.helpScroll = 0
	case "end":
		_, _, maxScroll := m.helpViewMetrics()
		m.helpScroll = maxScroll
	default:
		return m, nil
	}
	return m.clampHelpScroll(), nil
}

// handleErrorKey routes keys while the collector-error panel is open. Modal:
// `e`/`esc`/`q` dismiss, `ctrl+c` quits, everything else is swallowed.
func (m Model) handleErrorKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "e", "esc", "q":
		m.errOpen = false
		return m, nil
	}
	return m, nil
}

// errorPanel renders the full-screen collector-error modal: the most recent gather
// failure reason plus the persisted panopticon-last-error.txt (which carries the gh
// command + stderr, e.g. an HTTP 503). Amber-bordered; word-wrapped; color-gated.
func (m Model) errorPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	var inner []string
	if m.collectErr != "" {
		inner = append(inner, sgr(color, "1", "Most recent collector error"))
		inner = append(inner, core.WrapWidth(core.Asciiize(m.collectErr), innerW)...)
		inner = append(inner, "")
	} else {
		inner = append(inner, sgr(color, "1", "Collector is healthy"))
		inner = append(inner, "The last gather succeeded. Showing the last recorded failure (if any):")
		inner = append(inner, "")
	}
	inner = append(inner, sgr(color, "1", "panopticon-last-error.txt"))
	if b, err := os.ReadFile(m.app.LastErrorFile); err == nil && strings.TrimSpace(string(b)) != "" {
		for _, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			inner = append(inner, core.WrapWidth(core.Asciiize(ln), innerW)...)
		}
	} else {
		inner = append(inner, "(no error file — the collector has not failed)")
	}
	inner = append(inner, "")
	inner = append(inner, sgr(color, "2", "e / esc / q to close"))
	return renderPanel(color, "Collector Error", jobsTitleStyle, jobsBorderStyle, inner, innerW)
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

// clampRowCursor re-clamps the row cursor into range after the expanded section's row
// list shrinks (a clear / clear-all / shorter refresh), then re-follows so the
// surviving row stays on screen. A no-op in SECTION focus (nothing expanded).
func (m Model) clampRowCursor() Model {
	if m.expanded < 0 {
		return m
	}
	n := m.rowCount(m.expanded)
	if m.rowCursor >= n {
		m.rowCursor = n - 1
	}
	if m.rowCursor < 0 {
		m.rowCursor = 0
	}
	return m.followRowCursor()
}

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
		if m.settingsSel < numSettings-1 {
			m.settingsSel++
		}
		return m, nil
	case "left":
		(&m).applySetting(-1)
		return m, nil
	case "right", "enter":
		(&m).applySetting(+1)
		return m, nil
	}
	return m, nil
}

// applySetting mutates the selected setting by dir (+1 forward / -1 back), applies
// it to the live App (and the model's interval/countdown) immediately, and persists
// the full config. The repo row is read-only.
func (m *Model) applySetting(dir int) {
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
		return
	case setRepo:
		return // read-only — no change, no persist
	}
	m.persistSettings()
}

var (
	autofixModes = []string{"off", "confirm", "auto"}
	begSendModes = []string{"direct", "draft"}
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
	col := m.app.Color
	c.Color = &col
	nt := m.app.NotifyEnabled
	c.Notify = &nt
	pad := m.app.Padding
	c.Padding = &pad
	c.ClonePath = m.app.ClonePath
	_ = m.app.WriteFullConfig(c)
}

// settingsPanel builds the full-screen settings overlay: one editable row per
// preference (current value shown), the selected row cursored, plus a header hint.
// Boxed in the SELF panel style; color-gated and width-safe (renderPanel clamps and
// pads each inner line). Bound to `s`; dismissed by `s`/`esc`/`q`.
func (m Model) settingsPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	rows := []struct{ label, val, desc string }{
		{"interval", fmt.Sprintf("%ds", m.interval),
			"How often panopticon re-gathers PR state from GitHub. A shorter interval means fresher data but more `gh` calls each cycle."},
		{"autofix", m.app.AutoFix,
			"Controls auto-remediation jobs: off disables them, confirm queues each for your approval, auto runs them unattended."},
		{"beg-send", m.app.BegSend,
			"How an approved review request reaches Slack: direct posts it immediately, draft leaves it for you to send from Slack."},
		{"max jobs", strconv.Itoa(m.app.MaxJobs),
			"The maximum number of auto-remediation jobs allowed to run at the same time."},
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
	const labelW = 14
	var inner []string
	inner = append(inner, sgr(color, "1", "Runtime preferences"))
	inner = append(inner, sgr(color, "2", "↑/↓ move · ←/→ (or enter) change · s/esc close"))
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

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// selfPRNums returns the SELF PR numbers currently rendered in Table 1.
func (m Model) selfPRNums() []int {
	out := make([]int, 0, len(m.cached.Table1))
	for _, r := range m.cached.Table1 {
		out = append(out, r.Number)
	}
	return out
}

// overlayOpen reports whether any modal overlay (channel prompt / settings / error /
// beg-review / Jobs tab) is active — mouse toggles are ignored while one is open.
func (m Model) overlayOpen() bool {
	return m.begPromptOpen || m.settingsOpen || m.clonePromptOpen || m.errOpen || m.begReviewOpen || m.muxShown()
}

// handleMouse routes mouse events on the dashboard: the scroll wheel PAGE-scrolls the
// body (exactly like PgUp/PgDn — one bodyViewH page per event) and NEVER moves any
// cursor, and a left-click release over a SELF PR's checkbox zone toggles its beg
// flag. Mouse input is ignored while an overlay is open. bubbletea v2 split the single
// tea.MouseMsg struct into a tea.MouseMsg INTERFACE with concrete event types: a
// tea.MouseWheelMsg (carrying Button == MouseWheelUp/Down) for the wheel, matched
// first, and a tea.MouseReleaseMsg for the click-release checkbox path.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.overlayOpen() {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			_, page, _ := m.scrollMetrics()
			m.scroll -= page
			return m.clampScroll(), nil
		case tea.MouseWheelDown:
			_, page, _ := m.scrollMetrics()
			m.scroll += page
			return m.clampScroll(), nil
		}
	case tea.MouseReleaseMsg:
		for _, n := range m.selfPRNums() {
			if zone.Get("beg-" + strconv.Itoa(n)).InBounds(msg) {
				(&m).toggleBeg(n)
				if m.begPromptOpen {
					return m, textinput.Blink
				}
				return m, nil
			}
		}
	}
	return m, nil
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
		pre = "#code-review"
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
		m.app.ClonePath = path
		(&m).persistSettings()
		if path == "" {
			(&m).setTransient("clone cleared — SELF rows show (no worktree)")
		} else {
			(&m).setTransient("clone set to " + core.AbbrevHome(path))
		}
		m.clonePromptOpen = false
		m.cloneInput.Blur()
		return m, nil
	default:
		var cmd tea.Cmd
		m.cloneInput, cmd = m.cloneInput.Update(msg)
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

// paddingSpec returns the outer TUI margins (left/right gutter, top/bottom rows),
// derived from the live App padding preference (resolved at startup env > config >
// default 2, and mutated live by the settings screen). Padding 0 disables all
// margins; a positive n sets the gutter to n with one top/bottom blank row.
func (m Model) paddingSpec() (left, right, vpad int) {
	n := m.app.Padding
	if n <= 0 {
		return 0, 0, 0
	}
	return n, n, 1
}

// View satisfies the bubbletea v2 Model interface, which now returns a tea.View
// (a struct) instead of a string. The dashboard string is built by render(); here it
// is wrapped and the runtime terminal modes are declared on the view — v2 moved
// alt-screen and mouse enabling off the program constructor and onto the per-frame
// View (v.AltScreen / v.MouseMode), replacing the old tea.WithAltScreen /
// tea.WithMouseCellMotion program options.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// render builds the full dashboard frame as a plain string (the pre-v2 View body).
// Kept as a string-returning method so the rendering unit tests can assert on the
// output directly.
func (m Model) render() string {
	left, right, vpad := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	// Global full-screen modals draw INSTEAD of everything (over BOTH tabs). The collect
	// timer keeps ticking underneath but is not painted. These are checked before the tab
	// dispatch so they are reachable from both tabs.
	if m.helpOpen {
		lines, viewH, maxScroll := m.helpViewMetrics()
		if m.height <= 0 {
			// Pre-first-WindowSizeMsg (e.g. View() tests): draw the whole overlay unclipped.
			return m.paintLines(lines, left, vpad, budget)
		}
		sc := m.helpScroll
		if sc > maxScroll {
			sc = maxScroll
		}
		if sc < 0 {
			sc = 0
		}
		end := sc + viewH
		if end > len(lines) {
			end = len(lines)
		}
		out := append([]string{}, lines[sc:end]...)
		out = append(out, scrollIndicator(m.app.Color, sc, end, len(lines), budget))
		return m.paintLines(out, left, vpad, budget)
	}
	if m.errOpen {
		return m.paintLines(m.errorPanel(budget), left, vpad, budget)
	}
	if m.settingsOpen {
		lines := m.settingsPanel(budget)
		// The clone-path editor composes below the settings panel (settings stays open
		// underneath), mirroring the channel prompt's layout.
		if m.clonePromptOpen {
			lines = append(append([]string{}, lines...), m.clonePromptPanel()...)
		}
		return m.paintLines(lines, left, vpad, budget)
	}
	// Full-screen beg-review modal (Tracker-scoped, but a full modal — draw it instead of
	// everything while it is open).
	if m.begReviewOpen {
		return m.paintLines(m.begReviewPanel(budget), left, vpad, budget)
	}
	// Jobs tab: the tab bar as the top line, then the mux terminal-multiplexer panel
	// INSTEAD of the accordion dashboard.
	if m.activeTab == tabJobs {
		lines := []string{tabBar(m.app.Color, m.activeTab, m.attentionCount(), budget)}
		lines = append(lines, m.muxPanel(budget)...)
		return m.paintLines(lines, left, vpad, budget)
	}
	// Tracker tab: the accordion dashboard. RenderFrame prepends the tab bar as the first
	// (pinned) header line.
	header, body, _ := m.buildFrame()

	// The channel-prompt overlay owns the layout: draw the FULL frame (pinned header +
	// entire body, unclipped) and compose the prompt below it. Dashboard scrolling does
	// not apply while it is open.
	if m.begPromptOpen {
		lines := append(append([]string{}, header...), body...)
		lines = append(lines, m.begPromptPanel()...)
		return m.paintLines(lines, left, vpad, budget)
	}

	// Dashboard: pinned header, then a height-clipped window of the scrollable body,
	// then a scroll indicator. Before the first WindowSizeMsg (m.height<=0) the whole
	// body is shown unclipped so non-interactive View() tests see the full frame.
	lines := append([]string{}, header...)
	if m.height <= 0 {
		lines = append(lines, body...)
		return m.paintLines(lines, left, vpad, budget)
	}
	// Reserve 1 row for the indicator AND 1 spare row: the terminal's alt-screen plus
	// paintLines' trailing "\n" would otherwise scroll the frame up by one and eat the
	// top vpad blank line. Keeping the total rendered line count at <= m.height-1
	// guarantees the top margin stays visible (no bottom-row scroll-off either).
	bodyViewH := m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	maxScroll := len(body) - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	sc := m.scroll
	if sc > maxScroll {
		sc = maxScroll
	}
	if sc < 0 {
		sc = 0
	}
	end := sc + bodyViewH
	if end > len(body) {
		end = len(body)
	}
	lines = append(lines, body[sc:end]...)
	lines = append(lines, scrollIndicator(m.app.Color, sc, end, len(body), budget))
	return m.paintLines(lines, left, vpad, budget)
}

// buildFrame renders the current dashboard frame split into a pinned header and a
// scrollable body, plus the body-line index of each row in the expanded section (for
// row-cursor auto-follow). It mirrors View()'s content budget so the body row count
// the scroll math sees is the same layout View draws.
func (m Model) buildFrame() (header, body []string, cursorRows []int) {
	left, right, _ := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	begToday, _ := core.NowDate()
	return RenderFrame(m.app, frameInput{
		rm:           m.cached,
		activeTab:    m.activeTab,
		attention:    m.attentionCount(),
		held:         m.holds.HeldSet(),
		status:       m.status,
		countdown:    m.countdown,
		interval:     m.interval,
		cols:         budget,
		jobs:         m.jobList(),
		jobsByNum:    m.jobsByNum(),
		secCursor:    m.secCursor,
		expanded:     m.expanded,
		rowCursor:    m.rowCursor,
		unseen:       m.unseenCounts(),
		viewing:      m.viewing,
		actionMsg:    m.actionMsg,
		transientMsg: m.transientMsg,
		liveSessions: m.liveMuxCount(),
		begFlags:     m.begFlagsByNum(),
		begToday:     begToday,
		begDrafts:    len(m.begDrafts),
		worktrees:    m.worktrees,
	})
}

// scrollMetrics returns the body row count, the visible body height for the current
// window, and the max scroll offset. With m.height<=0 (pre-first-WindowSizeMsg) the
// whole body is visible, so maxScroll is 0.
func (m Model) scrollMetrics() (bodyLen, bodyViewH, maxScroll int) {
	_, _, vpad := m.paddingSpec()
	header, body, _ := m.buildFrame()
	bodyLen = len(body)
	if m.height <= 0 {
		return bodyLen, bodyLen, 0
	}
	bodyViewH = m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	maxScroll = bodyLen - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	return bodyLen, bodyViewH, maxScroll
}

// helpViewMetrics returns the rendered help-overlay lines, the visible window height,
// and the max scroll offset for the current size. Mirrors scrollMetrics but for the
// header-less full-screen help panel (reserving the trailing indicator + spare row so
// the top margin stays visible, exactly like the dashboard body). With m.height<=0
// (pre-first-WindowSizeMsg) the whole overlay is visible, so maxScroll is 0.
func (m Model) helpViewMetrics() (lines []string, viewH, maxScroll int) {
	left, right, vpad := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	lines = m.helpPanel(budget)
	if m.height <= 0 {
		return lines, len(lines), 0
	}
	viewH = m.height - 2*vpad - 2
	if viewH < 1 {
		viewH = 1
	}
	maxScroll = len(lines) - viewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	return lines, viewH, maxScroll
}

// clampHelpScroll re-clamps m.helpScroll into [0, maxScroll] for the current overlay
// height. Called after any help-overlay scroll change.
func (m Model) clampHelpScroll() Model {
	_, _, maxScroll := m.helpViewMetrics()
	if m.helpScroll > maxScroll {
		m.helpScroll = maxScroll
	}
	if m.helpScroll < 0 {
		m.helpScroll = 0
	}
	return m
}

// clampScroll re-clamps m.scroll into [0, maxScroll] for the current body/height.
// Called after any scroll change and whenever the body may have shrunk (fewer PRs).
func (m Model) clampScroll() Model {
	_, _, maxScroll := m.scrollMetrics()
	if m.scroll > maxScroll {
		m.scroll = maxScroll
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
	return m
}

// followRowCursor adjusts m.scroll minimally so the expanded section's focused row is
// inside the visible body window. A no-op before the first WindowSizeMsg, when nothing
// is expanded, or with no addressable row.
func (m Model) followRowCursor() Model {
	if m.height <= 0 || m.expanded < 0 {
		return m
	}
	_, _, vpad := m.paddingSpec()
	header, body, cursorRows := m.buildFrame()
	if m.rowCursor < 0 || m.rowCursor >= len(cursorRows) {
		return m.clampScroll()
	}
	bodyViewH := m.height - len(header) - 2*vpad - 2
	if bodyViewH < 1 {
		bodyViewH = 1
	}
	idx := cursorRows[m.rowCursor]
	if idx < m.scroll {
		m.scroll = idx // reveal from the top
	} else if idx >= m.scroll+bodyViewH {
		m.scroll = idx - bodyViewH + 1 // reveal at the bottom edge
	}
	maxScroll := len(body) - bodyViewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	if m.scroll > maxScroll {
		m.scroll = maxScroll
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
	return m
}

// scrollIndicator renders the always-present last body row: the scroll status on the
// LEFT (an off-screen ▲/▼ marker + the visible row span + the scroll-key reminders)
// and the TUI-wide/global key hints RIGHT-justified so they sit flush at the right
// edge. Because View reserves this row even when nothing is off-screen, the global
// hints (help/settings/quit especially) are always visible at runtime.
//
// Width-adaptive priority (never exceeds budget, measured by visibleWidth): the
// scroll POSITION and the global hints are always kept; when the line is too narrow
// the lowest-value pieces drop first — the scroll-KEY reminders
// (wheel · PgUp/PgDn · Home/End), then the least-critical globals (r refresh · B beg),
// then the globals abbreviate to `s · h · q` — keeping h/s/q discoverable as long as
// possible. If even the abbreviated globals plus the position can't fit, the position
// is dropped and the abbreviated globals alone are right-justified (h/s/q win).
func scrollIndicator(color bool, scroll, end, total, budget int) string {
	up, down := " ", " "
	if scroll > 0 {
		up = "▲"
	}
	if end < total {
		down = "▼"
	}
	pos := fmt.Sprintf(" %s%s rows %d–%d of %d", up, down, scroll+1, end, total)
	leftFull := pos + " · wheel · PgUp/PgDn · Home/End"

	const (
		globalsFull   = "r refresh · B beg · s settings · h help · q quit"
		globalsMid    = "s settings · h help · q quit"
		globalsAbbrev = "s · h · q"
	)

	// Try the widest left/right combination that fits the budget, right-justified.
	for _, c := range []struct{ left, right string }{
		{leftFull, globalsFull},
		{pos, globalsFull},
		{pos, globalsMid},
		{pos, globalsAbbrev},
	} {
		if line, ok := justifyEdges(c.left, c.right, budget); ok {
			return sgr(color, "2", line)
		}
	}
	// Fallback: keep the global hints discoverable even when the position no longer
	// fits — right-justify the abbreviated globals alone.
	return sgr(color, "2", clampLine(padLeftTo(globalsAbbrev, budget), budget))
}

// justifyEdges places left flush at the start and right flush at the end of a
// budget-wide line, separated by at least one space. It reports false when the two
// segments (plus a single-space gap) cannot fit, so the caller can degrade. The
// returned line is exactly budget wide, so it never overflows.
func justifyEdges(left, right string, budget int) (string, bool) {
	gap := budget - visibleWidth(left) - visibleWidth(right)
	if gap < 1 {
		return "", false
	}
	return left + strings.Repeat(" ", gap) + right, true
}

// padLeftTo right-justifies s within a display width of n (left-padding with spaces).
func padLeftTo(s string, n int) string {
	w := visibleWidth(s)
	if w >= n {
		return s
	}
	return strings.Repeat(" ", n-w) + s
}

// paintLines applies the outer padding (blank top/bottom rows + left gutter),
// clamps every line to the content budget by display width so nothing spills into
// the right gutter, and registers/strips bubblezone markers for mouse hit-testing.
// The zone.Scan is guarded so tests that never init the global manager render (and
// behave) identically.
func (m Model) paintLines(lines []string, left, vpad, budget int) string {
	indent := strings.Repeat(" ", left)
	out := make([]string, 0, len(lines)+2*vpad)
	for i := 0; i < vpad; i++ {
		out = append(out, "")
	}
	for _, ln := range lines {
		out = append(out, indent+clampLine(ln, budget))
	}
	for i := 0; i < vpad; i++ {
		out = append(out, "")
	}
	rendered := strings.Join(out, "\n") + "\n"
	if zone.DefaultManager != nil {
		return zone.Scan(rendered)
	}
	return rendered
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

// clonePromptPanel is the clone-path editor shown below the settings panel: a
// textinput pre-filled with the current clone, Enter to save (empty = none), Esc to
// cancel.
func (m Model) clonePromptPanel() []string {
	var f []string
	f = append(f, "")
	f = append(f, "── clone path — read by `git worktree list` for SELF worktree dirs ──")
	f = append(f, m.cloneInput.View())
	f = append(f, "  (Enter = save · empty = no clone · Esc = cancel)")
	return f
}

// helpPanel builds the full-screen help overlay: every key binding and what it
// does, the mouse action, the context-specific overlay keys, and the glyph legend
// (reused verbatim from core.KeyBlock). It is boxed in the SELF panel's colored
// style (color honored via a.Color). Long rows are word-wrapped at the panel's
// inner width via core.WrapWidth so nothing is clipped; short rows keep their
// aligned key column verbatim. Bound to `h`/`?`; dismissed by `h`/`?`/`esc`/`q`.
func (m Model) helpPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4 // panel chrome: "│ " + inner + " │"
	if innerW < 10 {
		innerW = 10
	}
	rows := []struct{ keys, desc string }{
		{"↑/↓ or k/j", "SECTION focus (no collapsible open): move the section highlight among SELF, 💬, 🔁, Jobs. ROW focus (a section row-focused): move the row cursor within it (auto-scrolls to keep it in view)."},
		{"→ / enter", "SECTION focus: enter ROW focus on the highlighted section at its first row. A collapsible opens (accordion — closes any other); SELF is pinned open, so this just adds the row cursor."},
		{"← / esc", "ROW focus: exit row focus. A collapsible collapses back to a one-line bar; SELF stays open (its rows never hide) and just drops the row cursor. SECTION focus: no-op (use q / ctrl+c to quit)."},
		{"n", "ROW focus: open the focused row's PR URL in your browser — the universal opener on EVERY panel (SELF / 💬 / 🔁 / Jobs). A Jobs row's URL is built from the watched repo + PR number; a beg job batches several PRs (no single PR), so n is a no-op there."},
		{"wheel", "page-scroll the dashboard body (exactly like PgUp/PgDn — never moves a cursor)."},
		{"PgUp/PgDn", "scroll the dashboard body a page at a time"},
		{"Home / End", "jump to the top / bottom of the dashboard body"},
		{"SELF row", "space toggles the review-beg flag on the focused PR (opens a channel prompt on flag-on) · g starts a job session for the PR right now regardless of eligibility (G forces past a hold) — it runs on the Jobs tab and lights the badge · h holds/unholds the PR — a held PR takes NO automated remediation (drafts are always held; ✋ marks a held or draft row) · enter (or n) opens the PR's URL in your browser."},
		{"💬 / 🔁 row", "enter (or n) opens the focused PR's URL in your browser (read-only otherwise)."},
		{"B", "beg now (manual override) — run the clock trigger immediately: compose the eligible flagged SELF PRs (open, not approved, not begged today; Mon–Fri only) into one review draft per channel. Begging is also clock-driven: every collect tick composes eligible drafts automatically. Compose-only — nothing is sent until you accept a draft."},
		{"d", "open the beg-review panel — review the pending composed drafts (one per channel). ↑/↓ move between drafts, a/enter POST the selected draft to its channel, x discard it, PgUp/PgDn scroll the message, d/esc/q close. The pinned header shows 'beg drafts: N ready (d)' whenever drafts await review."},
		{"1/2/tab", "switch top-of-screen tabs: 1 → Tracker (the PR dashboard), 2 → Jobs (the mux). tab/shift+tab cycle between them. The tab bar (top line) shows both labels with the active one highlighted and an amber ●N attention badge = jobs that are running / needs_input / ready_review / failed."},
		{"t", "go to the Jobs (mux) tab — a terminal multiplexer where each remediation job IS an interactive muxed session. A left side-list shows the merged live-sessions ∪ detached-jobs list, each joined with its JobStore artifact (live ●/exited ○ glyph, unread dot, and the folded status: ⏸ needs input / 📄 ready / ✅ pushed or nothing to do / ⚠ failed). A checked-off (✅) job auto-clears on the next collect tick, so later PR feedback can start a fresh session. A DETACHED job — a stored job with NO live session (a pre-restructure job, or one whose session died / a prior panopticon exited) — shows as a dim ◌ … detached row below the live ones, so a stranded job is never invisible; the right primary panel renders the focused session with its PR status line above the emulator. Sessions are auto-created as PRs become eligible (autofix confirm/auto — queued in the background, never stealing focus) or started manually with g on a Tracker SELF row. LIST focus: ↑/↓ select · enter/→ on a live row focus the terminal on the selection, on a detached row RE-ATTACHES it (claude --resume — the row becomes live; a detached job with no session id is a no-op, clear it with x) · p push (inject a push instruction into the session) · x clear a terminal job / kill+drop a live one / remove a detached job from the store (any state) · X clear all terminal jobs (including detached ones) · + add a scratch shell pane · 1/2/tab switch tabs · h/s/e overlays. TERMINAL focus: every key & mouse event forwards to the session (including 1/2/tab and esc, and bracketed paste); the leader key ctrl+b returns to LIST focus. ctrl+q returns to the Tracker tab (sessions keep running); quitting panopticon kills them all."},
		{"c", "clear the pinned merged/closed rows (🔀 / 🚪 above the sections) — they stay pinned across ticks and restarts until cleared"},
		{"r", "force an immediate refresh — re-gather now and reset the countdown to a full interval"},
		{"s", "open the settings overlay — edit runtime preferences (interval, autofix, beg-send, max jobs, color, notifications, padding, and clone — the local clone read for SELF worktree dirs, edited via a text prompt); changes apply live and persist to config.json (repo is read-only)."},
		{"e", "open the collector-error panel — the full gather diagnostics (reason + gh command + stderr) when the header shows ERROR"},
		{"h", "context-sensitive: when the SELF panel is ROW-focused, hold/unhold the focused SELF PR (a held PR takes no auto-remediation); everywhere else, toggle this help overlay."},
		{"?", "toggle this help overlay — ALWAYS (even while the SELF panel is row-focused, so help stays reachable when h means hold)."},
		{"q / ctrl+c", "quit panopticon"},
	}
	const keyW = 11
	var inner []string
	inner = append(inner, sgr(color, "1", "Key bindings"))
	inner = append(inner, helpPara("Two tabs across the top: Tracker (the PR dashboard described below) and Jobs (the mux terminal-multiplexer). 1 → Tracker · 2 → Jobs · tab/shift+tab cycle · t → Jobs. The tab bar carries an amber ●N badge (jobs needing attention: running / needs_input / ready_review / failed) on both labels.", innerW)...)
	inner = append(inner, helpPara("The dashboard: SELF PRs is PINNED OPEN — always a full panel with its rows, and it carries no unseen badge. The other two (💬 responses, 🔁 commits) are an ACCORDION: each collapses to a one-line title bar with an unseen \"(N new)\" badge, and at most one of them is expanded (a full panel) at a time. So SELF's rows and one expanded collapsible's rows can show together. A two-level cursor moves between sections (SECTION focus) and within the row-focused section's rows (ROW focus). The row-focused panel shows its context-sensitive row-action keys on their own row at its bottom-right.", innerW)...)
	inner = append(inner, "")
	for _, r := range rows {
		inner = append(inner, helpRow(r.keys, r.desc, keyW, innerW)...)
	}
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Mouse"))
	inner = append(inner, helpPara("click a SELF PR's [ ] / [x] checkbox (SELF is always shown) to flag / unflag it for a review-beg (flagging opens a channel prompt); the wheel page-scrolls the body", innerW)...)
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Overlay keys (context-specific)"))
	inner = append(inner, helpPara("Jobs/mux tab (2 or t) — the side-list merges live sessions with detached jobs (a stored job with no live session, shown as a dim ◌ detached row). LIST focus: ↑/↓ select · enter/→ focus terminal (live) or re-attach via claude --resume (detached) · p push · x clear/kill a live row or remove a detached job (any state) · X clear all terminal jobs (incl. detached) · + shell · 1/2/tab switch tabs · h/s/e overlays. TERMINAL focus: keys & mouse → session (including 1/2/tab, esc, and paste) · ctrl+b returns to the list. ctrl+q returns to the Tracker tab (sessions keep running)", innerW)...)
	inner = append(inner, helpPara("channel prompt — Enter confirm channel · Esc cancel (leaves it unflagged)", innerW)...)
	inner = append(inner, helpPara("beg review (d) — ↑/↓ select draft · a/enter post to channel · x discard · PgUp/PgDn scroll · Esc close", innerW)...)
	inner = append(inner, "")
	inner = append(inner, sgr(color, "1", "Glyph legend"))
	for _, ln := range strings.Split(core.KeyBlock, "\n") {
		inner = append(inner, core.WrapWidth(ln, innerW)...)
	}
	return renderPanel(color, "Key Bindings & Legend", selfTitleStyle, selfBorderStyle, inner, innerW)
}

// helpRow formats one key-binding entry as a fixed-width key column followed by the
// description, word-wrapped with a HANGING INDENT so continuation lines align under
// the description column instead of falling back to column 0.
func helpRow(keys, desc string, keyW, innerW int) []string {
	indent := 2 + keyW + 1 // "  " + key column + " "
	wrapW := innerW - indent
	if wrapW < 8 {
		wrapW = 8
	}
	frags := core.WrapWidth(desc, wrapW)
	if len(frags) == 0 {
		frags = []string{""}
	}
	out := make([]string, 0, len(frags))
	out = append(out, fmt.Sprintf("  %-*s %s", keyW, keys, frags[0]))
	pad := strings.Repeat(" ", indent)
	for _, f := range frags[1:] {
		out = append(out, pad+f)
	}
	return out
}

// helpPara wraps a prose help line to innerW, indenting every line (including
// continuations) by 2 so it reads as one block and never wraps back to column 0.
func helpPara(text string, innerW int) []string {
	const indent = 2
	wrapW := innerW - indent
	if wrapW < 8 {
		wrapW = 8
	}
	frags := core.WrapWidth(text, wrapW)
	out := make([]string, 0, len(frags))
	pad := strings.Repeat(" ", indent)
	for _, f := range frags {
		out = append(out, pad+f)
	}
	return out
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
	// frame). Real notifications still fire via terminal-notifier/osascript.
	a.Out = io.Discard

	// Initialize the global bubblezone manager before building the program so the
	// SELF-PR checkbox zones are registered on the first paint. Alt-screen and mouse
	// cell-motion are no longer program options in bubbletea v2 — they are declared on
	// the View each frame (see Model.View: v.AltScreen / v.MouseMode). Trade-off: with
	// mouse capture on, the terminal's native click-to-select needs a modifier (e.g.
	// Option-drag in Warp) — accepted, since mouse toggling was the explicit ask.
	zone.NewGlobal()
	m := NewModel(a, ticks, interval)
	// Pin the color profile to ANSI-256. bubbletea v2 downsamples/strips color at the
	// program renderer based on the detected terminal profile (a non-TTY output would
	// otherwise emit ZERO color); pinning it reproduces v1's forced-ANSI256 renderer so
	// styled output emits deterministic SGR regardless of TTY detection. Per-call gating
	// on a.Color still yields zero SGR when PANOPTICON_COLOR is off (render() emits none).
	p := tea.NewProgram(m, tea.WithColorProfile(colorprofile.ANSI256))
	if _, err := p.Run(); err != nil {
		fmt.Fprintf(a.Err, "panopticon: watch error: %s\n", err.Error())
		return 1
	}
	return 0
}
