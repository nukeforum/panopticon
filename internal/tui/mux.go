package tui

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"

	"panopticon/internal/core"
)

// muxFrameBudget coalesces child-output damage into at most one repaint per this
// interval (~40 Hz). A chatty child never drives a repaint per byte: the reader marks
// the screen dirty, and the frame goroutine renders at most once per budget window.
const muxFrameBudget = 25 * time.Millisecond

// muxInputBuf bounds the pending forwarded-input queue. Full = the child is not
// draining its input; further keys are dropped (backpressure) rather than stalling
// the UI thread. Comfortably larger than any human keystroke burst.
const muxInputBuf = 256

// muxSideTotalWidth is the preferred total (bordered) width of the left session-list
// panel. It is clamped down for narrow terminals so the primary keeps a usable share.
// Wide enough to show a job row's artifact glyph (e.g. "> ● #1234 rebase  📄 ready").
const muxSideTotalWidth = 30

// muxPRLines is the number of inner rows the primary panel reserves ABOVE the emulator
// for the PR status line + its rule (see muxPRLines/muxPrimaryPanel). muxPrimaryInterior
// subtracts these from the emulator's row budget so the grid shrinks exactly and the
// panel height is unchanged whether or not a PR line is drawn (a scratch shell reserves
// the rows blank).
const muxPRLines = 2

// muxTraceDir enables TEMPORARY diagnostic capture for the PTY→vt pipeline: when
// PANOPTICON_MUX_TRACE names a directory, each session appends timestamped raw
// child bytes (mux-<id>.raw.log) and the vt emulator's own "unhandled sequence"
// diagnostics (mux-<id>.vt.log) plus its rendered frame on every change
// (mux-<id>.frame.log) there. Off (empty) by default — zero-cost, no file
// touched. Added to chase down a stale/ghost-hint rendering artifact; remove
// once root-caused. tracer.
var muxTraceDir = os.Getenv("PANOPTICON_MUX_TRACE")

// muxTraceLog opens (append, creating if needed) mux-<id>.<tag>.log under
// muxTraceDir, or returns nil if tracing is off or the file can't be opened.
// tracer.
func muxTraceLog(id int, tag string) *log.Logger {
	if muxTraceDir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(muxTraceDir, fmt.Sprintf("mux-%d.%s.log", id, tag)), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	return log.New(f, "", log.LstdFlags|log.Lmicroseconds)
}

// muxOutputMsg signals that a mux session produced a new rendered frame (its snapshot
// changed) OR — for a non-focused/background session — that new output arrived so its
// unread dot can be raised. It mirrors the session-pane paneStreamMsg idiom: a goroutine
// hands signals to the program over a buffered channel drained by a blocking tea.Cmd
// (waitMux), re-issued after each signal. Routed by the session's unique id (num is not
// unique — shell panes share num 0).
type muxOutputMsg struct{ id int }

// muxExitedMsg fires when a child process exits on its own (EOF on the PTY), so the
// registry can drop it. It also fires after an explicit teardown (the waiter closes
// after cmd.Wait), but the handler ignores it then because the session is already gone
// from the registry.
type muxExitedMsg struct{ id int }

// muxSession holds one live PTY-backed child rendered through a vt virtual-terminal
// emulator (the pipeline proven by the Phase-0 spike). The reader goroutine feeds
// child bytes into the emulator; a frame goroutine coalesces damage into rendered
// snapshots; the drain goroutine forwards the emulator's encoded input (and its
// auto-replies to DSR/DA queries) to the PTY; a single input goroutine serializes
// key/mouse sends. The emulator is NOT goroutine-safe, so every SCREEN operation is
// serialized by emMu; the rendered snapshot is published under snapMu and copied by
// the View.
//
// Phase 2: the model holds a registry of these. Only the PRIMARY (focused == 1) session
// is em.Render()'d each frame; background sessions keep their reader/drain goroutines
// running (so they never block) but skip rendering and instead raise unread == 1 on new
// output so the side list can show an unread dot.
type muxSession struct {
	id   int    // unique per-session id (registry routing; num is not unique)
	num  int    // job number (0 for a scratch shell pane)
	kind string // job kind ("rebase"/"ci-fix"/…) or "shell"
	cmd  *exec.Cmd
	ptmx *os.File

	emMu sync.Mutex // serializes every emulator screen op (Write/Render/Resize/SendKey/SendMouse)
	em   *vt.Emulator
	// emIn is the write end of the emulator's input pipe (em.InputPipe()). close() closes
	// it to unblock the drain's em.Read instead of calling em.Close(), which writes
	// x/vt's unsynchronized `closed` flag that the drain's em.Read reads (a data race).
	emIn io.Closer

	snapMu   sync.Mutex
	snapshot []string // last rendered screen, one ANSI-styled string per row

	cols, rows int // current emulator interior dimensions (guarded by emMu)

	dirty   int32 // set by the reader when child bytes arrive; swapped by the frame loop
	focused int32 // 1 == this is the primary (rendered) session; 0 == background
	unread  int32 // 1 == background output arrived since last focused; cleared on focus

	out    chan muxOutputMsg       // frame-ready / unread signals (buffered, coalesced)
	input  chan func(*vt.Emulator) // ordered key/mouse sends, applied under emMu
	quit   chan struct{}           // closed on teardown to stop the frame/input goroutines
	waited chan struct{}           // closed after cmd.Wait returns (leak-free teardown assertion)
	// drained is closed when the drain goroutine (emulator input → PTY) returns — which
	// only happens once close() shuts the emulator input pipe (leak-free teardown assertion).
	drained chan struct{}

	traceFrame *log.Logger // PANOPTICON_MUX_TRACE diagnostic sink; nil unless tracing is on. tracer.

	closeOnce sync.Once
}

// newMuxSession launches cmd under a PTY sized to cols×rows, wires the emulator, and
// starts the reader/drain/frame/input/waiter goroutines. It mirrors the spike's
// pipeline verbatim (reader draining PTY→emulator; drain forwarding emulator→PTY;
// damage-coalesced repaint). The caller owns teardown via (*muxSession).close.
func newMuxSession(cmd *exec.Cmd, id, num int, kind string, cols, rows int) (*muxSession, error) {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	// StartWithSize sets Setsid+Setctty on the child, so it is its own session /
	// process-group leader — teardown's SIGKILL to -pid reaps the whole group.
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return nil, err
	}
	em := vt.NewEmulator(cols, rows)
	emIn, ok := em.InputPipe().(io.Closer)
	if !ok {
		// x/vt changed its input-pipe type; teardown could no longer unblock the drain.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = ptmx.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("x/vt emulator input pipe (%T) is not closable", em.InputPipe())
	}
	s := &muxSession{
		id:      id,
		num:     num,
		kind:    kind,
		cmd:     cmd,
		ptmx:    ptmx,
		em:      em,
		emIn:    emIn,
		cols:    cols,
		rows:    rows,
		out:     make(chan muxOutputMsg, 1),
		input:   make(chan func(*vt.Emulator), muxInputBuf),
		quit:    make(chan struct{}),
		waited:  make(chan struct{}),
		drained: make(chan struct{}),
	}

	// PANOPTICON_MUX_TRACE diagnostic wiring (off by default; see muxTraceDir). tracer.
	if l := muxTraceLog(id, "vt"); l != nil {
		s.em.SetLogger(l)
	}
	s.traceFrame = muxTraceLog(id, "frame")
	rawTrace := muxTraceLog(id, "raw")

	// reader: PTY → emulator (ANSI parse into the cell grid); marks the screen dirty.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				if rawTrace != nil {
					rawTrace.Printf("%q", buf[:n]) // tracer
				}
				s.emMu.Lock()
				_, _ = s.em.Write(buf[:n])
				s.emMu.Unlock()
				atomic.StoreInt32(&s.dirty, 1)
			}
			if rerr != nil {
				return
			}
		}
	}()

	// drain: emulator input pipe → PTY. Carries SendKey/SendText encodings AND the
	// emulator's auto-replies to child queries (DSR/DA) — mandatory or the child stalls.
	go func() {
		defer close(s.drained)
		_, _ = io.Copy(ptmx, s.em)
	}()

	// input: apply ordered key/mouse sends under emMu (SendKey/SendText/SendMouse read
	// emulator mode state, so they must not race the reader's Write).
	go func() {
		for {
			select {
			case <-s.quit:
				return
			case fn := <-s.input:
				s.emMu.Lock()
				fn(s.em)
				s.emMu.Unlock()
			}
		}
	}()

	// frame: coalesce damage to a frame budget; publish a snapshot + signal on change.
	go s.frameLoop()

	// waiter: reap the child; closing waited lets teardown assert no process leak and
	// lets the model drop the session when the child exits on its own.
	go func() { _ = cmd.Wait(); close(s.waited) }()

	return s, nil
}

// exitCode is the child's exit status, or -1 when a signal ended it. It waits for the
// child to be reaped (waited), so call it once the session has exited.
func (s *muxSession) exitCode() int {
	<-s.waited
	return s.cmd.ProcessState.ExitCode()
}

// startMuxSessionNew launches a NEW interactive seeded session for job j (claude
// --session-id <uuid> "<seed>", or the PANOPTICON_MUX_CMD stub) as a registry entry with
// the given unique id. Used by auto-create / manual-start; j.SessionID must already be a
// generated UUID.
func startMuxSessionNew(a *core.App, j core.Job, seed string, id, cols, rows int) (*muxSession, error) {
	kind := j.Kind
	if kind == "" {
		kind = "session"
	}
	return newMuxSession(a.MuxCommandNew(j, seed), id, j.Number, kind, cols, rows)
}

// startMuxSessionResume RE-ATTACHES a detached job as a live registry entry: an
// interactive `claude --resume <j.SessionID>` (or the PANOPTICON_MUX_CMD stub) with the
// given unique id. Mirrors startMuxSessionNew's PTY plumbing; the caller guards an empty
// SessionID before calling (MuxCommandResume cannot resume without one).
func startMuxSessionResume(a *core.App, j core.Job, id, cols, rows int) (*muxSession, error) {
	kind := j.Kind
	if kind == "" {
		kind = "session"
	}
	return newMuxSession(a.MuxCommandResume(j), id, j.Number, kind, cols, rows)
}

// startMuxShell launches a scratch $SHELL pane (or the PANOPTICON_MUX_CMD stub in tests)
// as a registry entry with the given unique id. num 0 / kind "shell" mark it as a
// non-job pane (it never dedupes against a job).
func startMuxShell(a *core.App, id, cols, rows int) (*muxSession, error) {
	return newMuxSession(a.MuxShellCommand(), id, 0, "shell", cols, rows)
}

// frameLoop renders a fresh snapshot at most once per muxFrameBudget, and only when the
// reader flagged new child output — damage-driven repaint, not a fixed sleep. Only the
// PRIMARY (focused) session is em.Render()'d; a background session skips the render and
// instead raises its unread flag so the side list can show a dot. Either way it signals
// so the model repaints (the primary snapshot changed, or a background dot must appear).
func (s *muxSession) frameLoop() {
	t := time.NewTicker(muxFrameBudget)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
			if atomic.SwapInt32(&s.dirty, 0) == 0 {
				continue // no new child output this window
			}
			if atomic.LoadInt32(&s.focused) == 0 {
				// Background session: skip the (potentially costly) render, just raise the
				// unread dot and nudge the model to repaint the side list.
				atomic.StoreInt32(&s.unread, 1)
				s.signal()
				continue
			}
			s.emMu.Lock()
			lines := renderEmulator(s.em, s.rows)
			s.emMu.Unlock()
			if s.traceFrame != nil {
				s.traceFrame.Printf("frame:\n%q", strings.Join(lines, "\n")) // tracer
			}
			s.snapMu.Lock()
			s.snapshot = lines
			s.snapMu.Unlock()
			s.signal()
		}
	}
}

// signal nudges the model with a coalesced frame-ready / unread notification.
func (s *muxSession) signal() {
	select {
	case s.out <- muxOutputMsg{id: s.id}:
	default: // a signal is already queued; coalesce
	}
}

// renderEmulator returns the emulator's ANSI-styled screen as exactly rows lines
// (the caller resizes the emulator to the panel interior, so each line is already
// ≤ cols cells wide). Caller holds emMu.
func renderEmulator(em *vt.Emulator, rows int) []string {
	raw := em.Render()
	lines := strings.Split(raw, "\n")
	if len(lines) > rows {
		lines = lines[:rows]
	}
	out := make([]string, 0, rows)
	out = append(out, lines...)
	for len(out) < rows {
		out = append(out, "")
	}
	return out
}

// frame returns a copy of the last published snapshot (lock-free for the emulator —
// the View never touches em directly).
func (s *muxSession) frame() []string {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	return append([]string(nil), s.snapshot...)
}

// setFocused marks this session the primary (rendered) one or a background one. Becoming
// primary forces a render next tick (so a session that was backgrounded — and therefore
// not rendered — paints immediately once shown).
func (s *muxSession) setFocused(f bool) {
	if f {
		atomic.StoreInt32(&s.focused, 1)
		atomic.StoreInt32(&s.unread, 0)
		atomic.StoreInt32(&s.dirty, 1)
	} else {
		atomic.StoreInt32(&s.focused, 0)
	}
}

// isUnread reports whether background output arrived since this session was last focused.
func (s *muxSession) isUnread() bool { return atomic.LoadInt32(&s.unread) == 1 }

// live reports whether the child process is still running (its waiter has not reaped it).
func (s *muxSession) live() bool {
	select {
	case <-s.waited:
		return false
	default:
		return true
	}
}

// title is the side-list / primary-panel label for the session.
func (s *muxSession) title() string {
	if s.kind == "shell" || s.num == 0 {
		return "shell"
	}
	return fmt.Sprintf("#%d %s", s.num, s.kind)
}

// enqueue queues an emulator input op (applied in order, under emMu, by the input
// goroutine). Non-blocking: a full queue (stalled child) drops the op rather than
// stalling the UI thread; teardown drops anything pending.
func (s *muxSession) enqueue(fn func(*vt.Emulator)) {
	select {
	case s.input <- fn:
	case <-s.quit:
	default:
	}
}

// sendKey forwards one Bubble Tea key press to the child (encoded by the emulator).
func (s *muxSession) sendKey(k tea.KeyPressMsg) {
	s.enqueue(func(em *vt.Emulator) { sendTeaKey(em, k) })
}

// sendText forwards a literal string to the child (SendText), then an Enter — used by the
// `p` push affordance to inject a push instruction into the session's PTY.
func (s *muxSession) sendText(t string) {
	s.enqueue(func(em *vt.Emulator) { em.SendText(t) })
	s.sendKey(tea.KeyPressMsg{Code: uv.KeyEnter})
}

// sendTeaKey encodes a Bubble Tea key press into the emulator's input pipe. Printable
// input (including shifted symbols) goes through SendText: the emulator's SendKey
// emits nothing when a Shift modifier is present (its table matches only Mod==0 or a
// Ctrl/special key). Ctrl/Alt-modified and special keys go through SendKey, whose
// mode-aware encoding (application cursor/keypad modes) yields the child's expected
// escape sequences. Exported to the package for the input-encoding table test.
func sendTeaKey(em *vt.Emulator, k tea.KeyPressMsg) {
	if k.Mod&(uv.ModCtrl|uv.ModAlt) == 0 && k.Text != "" {
		em.SendText(k.Text)
		return
	}
	em.SendKey(uv.KeyPressEvent(uv.Key(tea.Key(k))))
}

// sendPaste forwards bracketed-paste content to the child. The emulator wraps it in
// the paste-mode markers when the child has bracketed paste enabled, and sends it raw
// otherwise — so pasting into a focused session (e.g. a multi-line commit message)
// reaches the child intact rather than being dropped.
func (s *muxSession) sendPaste(t string) {
	s.enqueue(func(em *vt.Emulator) { em.Paste(t) })
}

// sendMouse forwards one Bubble Tea mouse event to the child. The emulator no-ops the
// send unless the child has enabled a mouse-reporting mode, so this is safe to call
// unconditionally.
func (s *muxSession) sendMouse(msg tea.MouseMsg) {
	var ev vt.Mouse
	switch e := msg.(type) {
	case tea.MouseClickMsg:
		ev = uv.MouseClickEvent(uv.Mouse(e.Mouse()))
	case tea.MouseReleaseMsg:
		ev = uv.MouseReleaseEvent(uv.Mouse(e.Mouse()))
	case tea.MouseWheelMsg:
		ev = uv.MouseWheelEvent(uv.Mouse(e.Mouse()))
	case tea.MouseMotionMsg:
		ev = uv.MouseMotionEvent(uv.Mouse(e.Mouse()))
	default:
		return
	}
	s.enqueue(func(em *vt.Emulator) { em.SendMouse(ev) })
}

// resize keeps the emulator grid and the PTY winsize in lock-step (the spike gotcha:
// BOTH em.Resize AND pty.Setsize) and forces a repaint at the new size.
func (s *muxSession) resize(cols, rows int) {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	s.emMu.Lock()
	s.cols, s.rows = cols, rows
	s.em.Resize(cols, rows)
	s.emMu.Unlock()
	_ = pty.Setsize(s.ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	atomic.StoreInt32(&s.dirty, 1)
}

// close tears the session down with no leaked goroutine or process: it stops the
// frame/input goroutines, SIGKILLs the child's whole process group (Setsid leader),
// closes the PTY (unblocks the reader) and the emulator's input pipe (unblocks the drain
// and any pending SendText). The waiter goroutine then reaps the child and closes waited.
// Idempotent.
//
// Closing the input pipe is mandatory to unblock the drain's blocking em.Read (otherwise
// that goroutine leaks). It is done through emIn, NOT em.Close(): x/vt's Emulator is not
// goroutine-safe, and Close() writes its plain `closed` bool while the drain's Read reads
// it — a real data race. Closing the pipe writer gives the same effect (the drain's Read
// returns EOF; a blocked SendText write returns ErrClosedPipe) through io.Pipe, which IS
// goroutine-safe. All of THIS package's emulator access is otherwise serialized by emMu;
// close() intentionally does NOT take emMu (the input goroutine may hold it blocked in
// SendText until the drain reads, so taking it here would deadlock the teardown).
func (s *muxSession) close() {
	s.closeOnce.Do(func() {
		close(s.quit)
		if s.cmd != nil && s.cmd.Process != nil {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		}
		if s.ptmx != nil {
			_ = s.ptmx.Close()
		}
		if s.emIn != nil {
			_ = s.emIn.Close()
		}
	})
}

// waitMux blocks on the session's signal channel and returns a repaint msg; it is
// re-issued after each (mirrors the session-pane waitPane idiom). It unblocks on
// teardown (quit closed) with a nil msg so the goroutine never leaks.
func waitMux(s *muxSession) tea.Cmd {
	return func() tea.Msg {
		select {
		case msg := <-s.out:
			return msg
		case <-s.quit:
			return nil
		}
	}
}

// waitMuxExit fires muxExitedMsg once the child has exited (waiter closed waited).
func waitMuxExit(s *muxSession) tea.Cmd {
	id := s.id
	return func() tea.Msg {
		<-s.waited
		return muxExitedMsg{id: id}
	}
}

// -- Registry helpers on Model ------------------------------------------------

// focusedSession returns the primary session (shown in the right panel), or nil.
func (m Model) focusedSession() *muxSession {
	if m.muxFocused >= 0 && m.muxFocused < len(m.muxSessions) {
		return m.muxSessions[m.muxFocused]
	}
	return nil
}

// sessionByID returns the registry session with id, or nil.
func (m Model) sessionByID(id int) *muxSession {
	for _, s := range m.muxSessions {
		if s.id == id {
			return s
		}
	}
	return nil
}

// muxRow is one row of the merged Jobs side-list: either a LIVE registry session
// (live != nil) or a DETACHED job (live == nil, job valid) — a JobStore entry with no
// live session (a pre-restructure job, or one whose session died / a prior panopticon
// exited). Live rows come first (registry order — so a live row's merged index equals its
// registry index, keeping muxSel/muxFocused/setPrimary consistent); detached rows follow,
// sorted by PR number.
type muxRow struct {
	live *muxSession
	job  core.Job
}

// detached reports whether this row is a detached job (no live session).
func (r muxRow) detached() bool { return r.live == nil }

// mergedRows builds the merged Jobs side-list = live sessions ∪ detached jobs: every
// live registry session (in registry order) followed by every DETACHED job (a JobStore
// entry whose PR number has no live session), sorted ascending by PR number. Dedupe: a
// job WITH a live session appears ONCE, as the live row; a scratch shell (num 0) never
// dedupes a job. Synthetic non-PR jobs (Number <= 0, e.g. a stray beg record) are
// skipped. muxSel and LIST navigation span this merged list.
func (m Model) mergedRows() []muxRow {
	liveNums := map[int]bool{}
	for _, s := range m.muxSessions {
		if s.num != 0 {
			liveNums[s.num] = true
		}
	}
	rows := make([]muxRow, 0, len(m.muxSessions))
	for _, s := range m.muxSessions {
		rows = append(rows, muxRow{live: s})
	}
	var detached []core.Job
	for _, j := range m.jobs.List() {
		if j.Number <= 0 || liveNums[j.Number] {
			continue
		}
		detached = append(detached, j)
	}
	sort.Slice(detached, func(i, j int) bool { return detached[i].Number < detached[j].Number })
	for _, j := range detached {
		rows = append(rows, muxRow{job: j})
	}
	return rows
}

// clampMuxSel keeps the LIST selection within the merged list after it shrinks (a
// detached clear, a terminal-sweep, a session drop).
func (m *Model) clampMuxSel() {
	n := len(m.mergedRows())
	if m.muxSel >= n {
		m.muxSel = n - 1
	}
	if m.muxSel < 0 {
		m.muxSel = 0
	}
}

// reattachDetached RE-ATTACHES a detached job: it starts a live resume session (via
// MuxCommandResume — claude --resume <sessionId>), adds it to the registry, and focuses
// it, so the row flips from detached to live and drops out of the detached set. A job
// with an empty SessionID cannot be resumed → no-op with a transient note. On a start
// failure the job stays detached (still clearable with x).
func (m Model) reattachDetached(j core.Job) (tea.Model, tea.Cmd) {
	if strings.TrimSpace(j.SessionID) == "" {
		(&m).setTransient(fmt.Sprintf("#%d: no session id to resume; x to clear", j.Number))
		return m, nil
	}
	_, cmds, err := (&m).launchJob(j, launchSpec{resume: true})
	if err != nil {
		(&m).setTransient("mux: could not resume — " + core.Asciiize(err.Error()))
		return m, nil
	}
	(&m).setPrimary(len(m.muxSessions) - 1)
	m.muxTermFocus = true
	(&m).setTransient(fmt.Sprintf("re-attached #%d — resuming session", j.Number))
	return m, tea.Batch(cmds...)
}

// clearDetached removes a detached job from the store (regardless of state — terminal OR
// a stranded non-terminal like ready_review) and persists it, then re-clamps the LIST
// selection. This is the in-TUI clear for a job with no live session (the old accordion
// `x`); a live row's `x` keeps its kill+drop path (killSelected).
func (m *Model) clearDetached(j core.Job) {
	// Said first, so a failed close below has the last word. A "detached" row may still
	// have a running Rex block; one stop cannot close stays on RexOrphans (dropJob).
	m.setTransient(fmt.Sprintf("cleared #%d", j.Number))
	m.host.stop(m, j)
	m.dropJob(j)
	_ = m.app.SaveJobs(m.jobs)
	m.clampMuxSel()
}

// setPrimary makes registry index idx the primary (rendered) session: it moves the
// list selection there, focuses that session (clearing its unread dot and forcing a
// render), lazily resizes it to the current primary interior, and backgrounds the rest.
func (m *Model) setPrimary(idx int) {
	if idx < 0 || idx >= len(m.muxSessions) {
		return
	}
	m.muxFocused = idx
	m.muxSel = idx
	cols, rows := m.muxPrimaryInterior()
	for i, s := range m.muxSessions {
		if i == idx {
			s.setFocused(true)
			s.resize(cols, rows)
		} else {
			s.setFocused(false)
		}
	}
}

// killSelected is the `x` action on the Jobs tab: CLEAR a terminal job (drop its session
// and remove it from the store) or KILL+DROP a live session (a scratch shell, or an
// active job session — its job record persists). Then it re-clamps the selection and
// re-derives the primary (handled by dropSession).
func (m *Model) killSelected() {
	idx := m.muxSel
	if idx < 0 || idx >= len(m.muxSessions) {
		return
	}
	s := m.muxSessions[idx]
	num := s.num
	kind := s.kind
	if num != 0 {
		if j, ok := m.jobs.Get(num); ok && j.IsTerminal() {
			m.dropSession(idx)
			m.dropJob(j)
			_ = m.app.SaveJobs(m.jobs)
			m.setTransient(fmt.Sprintf("cleared #%d", num))
			return
		}
	}
	m.dropSession(idx)
	if kind == "shell" || num == 0 {
		m.setTransient("killed shell pane")
	} else {
		m.setTransient(fmt.Sprintf("killed mux #%d", num))
	}
}

// pushSelected is the `p` push affordance (Jobs LIST focus): it has the host type the
// job's publish instruction (core.PushInstruction: push the head branch, or post a review
// job's review) into the selected job's session — its PTY, or its Rex block. A scratch
// shell pane is not a job, so `p` only explains that there; so does a row with no
// running session.
func (m *Model) pushSelected() {
	rows := m.mergedRows()
	if m.muxSel < 0 || m.muxSel >= len(rows) {
		return
	}
	m.pushRow(rows[m.muxSel])
}

// selectedRexJob reports whether the selected Jobs row is a job hosted in a Rex tab.
func (m Model) selectedRexJob() bool {
	rows := m.mergedRows()
	return m.muxSel >= 0 && m.muxSel < len(rows) && rows[m.muxSel].detached() && rows[m.muxSel].job.RexBlockID != ""
}

// pushRow types the job's push (or post) instruction into r's session (see
// pushSelected); the rex Tracker's `p` on a SELF or 🔁 row calls it directly.
func (m *Model) pushRow(r muxRow) {
	j := r.job
	if !r.detached() {
		j, _ = m.jobs.Get(r.live.num) // a live row carries only its session; a shell has no job
	}
	if err := m.host.push(m, r, m.app.PushInstruction(j)); err != nil {
		m.setTransient("push: " + core.Asciiize(err.Error()))
		return
	}
	num := r.job.Number
	if !r.detached() {
		num = r.live.num
	}
	m.setTransient(fmt.Sprintf("push instruction sent to #%d", num))
}

// dropSession closes session idx (idempotent teardown) and removes it from the registry,
// keeping muxSel / muxFocused valid. Shared by `x` (kill) and self-exit (drop).
func (m *Model) dropSession(idx int) {
	if idx < 0 || idx >= len(m.muxSessions) {
		return
	}
	m.muxSessions[idx].close()
	m.muxSessions = append(m.muxSessions[:idx], m.muxSessions[idx+1:]...)
	if len(m.muxSessions) == 0 {
		m.muxSel = 0
		m.muxFocused = -1
		m.muxTermFocus = false
		return
	}
	if m.muxSel >= len(m.muxSessions) {
		m.muxSel = len(m.muxSessions) - 1
	}
	// Re-derive the primary index after the slice shifted.
	switch {
	case m.muxFocused == idx:
		// The primary itself was removed — show the (clamped) selection instead.
		m.muxTermFocus = false
		m.setPrimary(m.muxSel)
	case m.muxFocused > idx:
		m.muxFocused--
	}
}

// muxBudget is the usable content width for the mux tab (terminal minus outer padding,
// floored to match render()).
func (m Model) muxBudget() int {
	left, right, _ := m.paddingSpec()
	budget := m.width - left - right
	if budget < 20 {
		budget = 20
	}
	return budget
}

// muxSplit divides the tab budget into the (bordered) side-list width and the
// (bordered) primary width. The side is the preferred fixed width, clamped to never
// exceed half the budget and never fall below a readable floor; the primary takes the
// remainder. side+primary == budget, and each is ≥ 8 (renderPanel's minimum box), so
// the composed row is never wider than the budget.
func (m Model) muxSplit() (side, primary int) {
	budget := m.muxBudget()
	side = muxSideTotalWidth
	if half := budget / 2; side > half {
		side = half
	}
	if side < 8 {
		side = 8
	}
	primary = budget - side
	if primary < 8 {
		primary = 8
	}
	return side, primary
}

// muxPrimaryInterior computes the emulator cols×rows for the primary (right) panel: cols
// is the primary box interior (its total minus border chrome), rows fills the vertical
// space minus the title line, the two borders, the tip line, and one spare row (so the
// alt-screen's trailing newline never scrolls the top margin off).
func (m Model) muxPrimaryInterior() (cols, rows int) {
	_, _, vpad := m.paddingSpec()
	_, primary := m.muxSplit()
	cols = primary - 4 // renderPanel chrome: "│ " + innerW + " │" == innerW+4
	if cols < 4 {
		cols = 4
	}
	h := m.height
	if h <= 0 {
		h = 40 // sensible fallback before the first WindowSizeMsg
	}
	// tab bar + title + top border + bottom border + tip line + one spare, plus the PR
	// status line + rule reserved above the emulator (muxPRLines).
	rows = h - 2*vpad - 6 - muxPRLines
	if rows < 4 {
		rows = 4
	}
	return cols, rows
}

// addShellPane adds a scratch $SHELL pane (PANOPTICON_MUX_CMD stub in tests) to the
// registry and focuses it. Nice-to-have LIST action (`+` / `s`).
func (m Model) addShellPane() (tea.Model, tea.Cmd) {
	cols, rows := m.muxPrimaryInterior()
	s, err := startMuxShell(m.app, m.muxNextID, cols, rows)
	if err != nil {
		(&m).setTransient("mux: could not start shell — " + core.Asciiize(err.Error()))
		return m, nil
	}
	m.muxNextID++
	m.muxSessions = append(m.muxSessions, s)
	(&m).setPrimary(len(m.muxSessions) - 1)
	(&m).setTransient(fmt.Sprintf("added shell pane — %d session(s)", len(m.muxSessions)))
	return m, tea.Batch(waitMux(s), waitMuxExit(s))
}

// handleMuxKey routes keys while the Jobs (mux) tab is shown, with a two-level focus
// model:
//   - ctrl+q ALWAYS switches back to the Tracker tab WITHOUT tearing sessions down (they
//     keep running in the registry).
//   - TERMINAL focus: all keys forward to the primary session's PTY, EXCEPT the leader
//     key ctrl+b, which returns to LIST focus without reaching the child. esc is NOT a
//     leader — it forwards to the child (the muxed TUI relies on it). This is also why the
//     tab-switch keys (1/2/tab) must NOT be intercepted in TERMINAL focus — they belong to
//     the running program; the user returns to LIST focus first.
//   - LIST focus: the global overlay openers (h/? help, s settings, e error) and the
//     tab-switch keys (1/2/tab/shift+tab, plus t) are honored first so they behave the
//     same on both tabs; then ↑/↓ (k/j) move the selection, enter/→ focus the terminal,
//     x kills+removes it, + adds a scratch shell pane.
func (m Model) handleMuxKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.Mod&uv.ModCtrl != 0 && msg.Code == 'q' {
		(&m).switchToTracker()
		(&m).setTransient(fmt.Sprintf("left mux tab — %d session(s) still running", len(m.muxSessions)))
		return m, nil
	}
	if m.muxTermFocus {
		// Leader / return key: ctrl+b returns to LIST focus, not delivered to the child.
		// esc is NOT a leader — it forwards to the child like any other key, because the
		// muxed session (e.g. Claude Code) relies on esc, and stealing it here would break
		// that TUI's own esc handling.
		if msg.Mod&uv.ModCtrl != 0 && msg.Code == 'b' {
			m.muxTermFocus = false
			return m, nil
		}
		// TERMINAL focus forwards EVERYTHING else (including 1/2/tab) to the PTY.
		if s := m.focusedSession(); s != nil {
			s.sendKey(msg)
		}
		return m, nil
	}
	// LIST focus. Global overlays remain reachable from the Jobs tab.
	switch msg.String() {
	case "h", "?":
		m.helpOpen = true
		return m, nil
	case "s":
		// `s` opens Settings on both tabs (cross-tab consistency). A scratch shell pane is
		// added with `+` in the mux (see handleMuxListKey).
		m.settingsOpen = true
		m.settingsSel = 0
		return m, nil
	case "e":
		m.errOpen = true
		return m, nil
	case "X":
		// Clear ALL terminal jobs at once (moved here from the Tracker — jobs live on the
		// Jobs tab now). ClearTerminalJobs sweeps the whole store, so terminal DETACHED
		// jobs (cancelled/failed/pushed/retried leftovers with no live session) are cleared
		// too; re-clamp the LIST selection since the merged list may have shrunk.
		n := m.jobs.ClearTerminalJobs()
		if n > 0 {
			_ = m.app.SaveJobs(m.jobs)
			(&m).clampMuxSel()
		}
		(&m).setTransient(fmt.Sprintf("cleared %d terminal job(s)", n))
		return m, nil
	}
	// Tab switching from LIST focus.
	if cmd, ok := (&m).tabSwitchKey(msg.String()); ok {
		return m, cmd
	}
	return m.handleMuxListKey(msg)
}

// handleMuxListKey routes keys in LIST focus (navigating the side list).
func (m Model) handleMuxListKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.Code == uv.KeyUp || msg.Code == 'k':
		if m.muxSel > 0 {
			m.muxSel--
		}
		return m, nil
	case msg.Code == uv.KeyDown || msg.Code == 'j':
		if m.muxSel < len(m.mergedRows())-1 {
			m.muxSel++
		}
		return m, nil
	case msg.Code == uv.KeyEnter || msg.Code == uv.KeyRight:
		// LIVE row → focus the terminal (unchanged); DETACHED row → re-attach it.
		rows := m.mergedRows()
		if m.muxSel < 0 || m.muxSel >= len(rows) {
			return m, nil
		}
		if r := rows[m.muxSel]; r.detached() {
			return m.reattachJob(r.job)
		}
		(&m).setPrimary(m.muxSel) // a live row's merged index == its registry index
		m.muxTermFocus = true
		return m, nil
	case msg.Code == 'x':
		// LIVE row → kill+drop (or clear a terminal job); DETACHED row → remove from store.
		rows := m.mergedRows()
		if m.muxSel < 0 || m.muxSel >= len(rows) {
			return m, nil
		}
		if r := rows[m.muxSel]; r.detached() {
			(&m).clearDetached(r.job)
			return m, nil
		}
		(&m).killSelected() // muxSel is a live row → a valid registry index
		return m, nil
	case msg.Code == 'p':
		// `p` push affordance: inject the push instruction into the selected job session.
		// Under the PTY mux, `p` with no live session stays a silent no-op (as it always
		// was), except on a job running in Rex, where it says why it can't push. Under rex,
		// a job is always a detached row, so there `p` always tries.
		if len(m.muxSessions) > 0 || m.host.name() != core.BackendPTY || m.selectedRexJob() {
			(&m).pushSelected()
		}
		return m, nil
	case msg.Code == '+':
		// `+` adds a scratch shell pane. (`s` is Settings on both tabs — see handleMuxKey.)
		return m.addShellPane()
	}
	return m, nil
}

// muxPanel renders the full mux tab: a title line and the side-list + primary panels
// composed with lipgloss.JoinHorizontal (render adds the tip line below). The dashboard is NOT
// drawn underneath (render() dispatches here exclusively while the tab is open).
//
// Width-safety: both panels are built with renderPanel, which clampLine's + padTo's
// every inner row to an exact interior width using the project's escape-aware width
// helpers (escRe), so each row's VISIBLE width is uniform per block. Because the
// emulator emits only standard SGR (which ansi.StringWidth — lipgloss's measure — also
// treats as zero-width, agreeing with escRe), JoinHorizontal measures each block at its
// true bordered width; side+primary == budget, so no composed row exceeds the budget.
// The primary's emulator rows are additionally clamped defensively (the emulator is
// resized to the primary interior, so they are already the right width).
func (m Model) muxPanel(budget int) []string {
	color := m.app.Color
	merged := m.mergedRows()
	if len(merged) == 0 {
		innerW := budget - 4
		if innerW < 10 {
			innerW = 10
		}
		inner := []string{
			sgr(color, "1", "No job sessions yet."),
			"",
			"Auto-remediation opens interactive sessions here as PRs become eligible",
			"(autofix confirm/auto). Start one manually with g on a Tracker SELF row.",
		}
		return renderPanel(color, "Mux — no sessions", jobsTitleStyle, jobsBorderStyle, inner, innerW)
	}

	side, primary := m.muxSplit()
	_, rows := m.muxPrimaryInterior()
	sideBlock := strings.Join(m.muxSidePanel(side), "\n")
	primaryBlock := strings.Join(m.muxPrimaryPanel(primary, rows), "\n")
	joined := lipgloss.JoinHorizontal(lipgloss.Top, sideBlock, primaryBlock)

	title := fmt.Sprintf("Mux — %d session(s)", len(m.muxSessions))
	// Rex-hosted jobs are merged rows without an in-process session: count the ones still
	// running in Rex apart from the truly detached ones (on either host).
	inRex := 0
	for _, r := range merged {
		if r.detached() && m.host.hosts(r.job) {
			inRex++
		}
	}
	if h, ok := m.host.(*rexHost); ok {
		title += fmt.Sprintf(", %d in Rex (%s)", inRex, h.label)
	} else if inRex > 0 {
		title += fmt.Sprintf(", %d in Rex", inRex)
	}
	if d := len(merged) - len(m.muxSessions) - inRex; d > 0 {
		title += fmt.Sprintf(", %d detached", d)
	}
	out := make([]string, 0, rows+4)
	out = append(out, sgr(color, "1", title))
	out = append(out, strings.Split(joined, "\n")...)
	return out
}

// muxArtifact returns the folded-artifact status token for a job's side-list row: amber
// "⏸ needs input" (+question), cyan "📄 ready — steer/push", green "✅", red "⚠" (+error);
// "" for in-flight/other states. SGR-only, so escRe/visibleWidth strip it for width math.
func muxArtifact(color bool, j core.Job) string {
	switch j.State {
	case core.JobNeedsInput:
		s := "⏸ needs input"
		if j.Question != "" {
			s += ": " + core.Asciiize(j.Question)
		}
		return sgr(color, "33", s)
	case core.JobReadyReview:
		return sgr(color, "36", "📄 ready — steer/push")
	case core.JobPushed:
		return sgr(color, "32", "✅")
	case core.JobNoop:
		return sgr(color, "32", "✅ nothing to do")
	case core.JobFailed:
		s := "⚠"
		if j.Error != "" {
			s += " " + core.Asciiize(j.Error)
		}
		return sgr(color, "31", s)
	}
	return ""
}

// waitingOnMax is how many of a job's waiting-on entries the side list shows.
const waitingOnMax = 3

// waitingOnLines are the selected job's waiting-on entries (a stalled job's report of who
// must do what), one dim "↳ who — what" line each under its row, at most waitingOnMax
// and a "+N more" line; the panel clamps them to its width.
func waitingOnLines(color bool, j core.Job) []string {
	var out []string
	for i, w := range j.WaitingOn {
		if i == waitingOnMax {
			out = append(out, sgr(color, "2", fmt.Sprintf("    ↳ +%d more (panopticon jobs)", len(j.WaitingOn)-waitingOnMax)))
			break
		}
		out = append(out, sgr(color, "2", "    ↳ "+core.Asciiize(w.Line())))
	}
	return out
}

// muxSidePanel renders the left session list: the merged live-sessions ∪ detached-jobs
// list (see mergedRows). A LIVE row carries the LIST cursor, a live ●/exited ○ glyph, an
// unread • dot (background output), the "#<n> <kind>" title, and the folded-artifact
// status token — e.g. "> ● #1234 rebase  📄 ready" (scratch shell panes show no artifact).
// A DETACHED row (a JobStore entry with no live session) is dim, marked "◌ … detached"
// with its "#<n> <kind>" title and the same folded-artifact status — e.g.
// "  ◌ #1234 rebase detached  📄 ready" — so a stranded job is visible, re-attachable
// (enter), and clearable (x).
func (m Model) muxSidePanel(sideTotal int) []string {
	color := m.app.Color
	innerW := sideTotal - 4
	if innerW < 4 {
		innerW = 4
	}
	var inner []string
	for i, r := range m.mergedRows() {
		cursor := "  "
		if i == m.muxSel {
			cursor = sgr(color, "1;36", "> ")
		}
		if r.detached() {
			// A DETACHED job: a dim ◌ marker (distinct from live ●/exited ○) + a dim title,
			// then the same folded artifact. Kept compact so the artifact fits the narrow
			// side panel; the panel title's "N detached" count names the state in full.
			j := r.job
			label := strings.TrimSpace(fmt.Sprintf("#%d %s", j.Number, j.Kind))
			row := cursor + sgr(color, "2", "◌ "+label)
			if m.host.hosts(j) {
				// Running in a Rex block: live, not detached.
				row = cursor + sgr(color, "32", "●") + " " + label + sgr(color, "2", " (rex)")
			}
			if art := muxArtifact(color, j); art != "" {
				row += "  " + art
			}
			inner = append(inner, row)
			if i == m.muxSel {
				inner = append(inner, waitingOnLines(color, j)...)
			}
			continue
		}
		s := r.live
		glyph := sgr(color, "32", "●") // live — green
		if !s.live() {
			glyph = sgr(color, "2", "○") // exited — dim
		}
		dot := ""
		if i != m.muxFocused && s.isUnread() {
			dot = sgr(color, "1;33", " •") // unread background output — amber
		}
		row := cursor + glyph + " " + s.title() + dot
		// Join with the JobStore artifact (the sole status home) for a job session.
		var waiting []string
		if s.num != 0 {
			if j, ok := m.jobs.Get(s.num); ok {
				if art := muxArtifact(color, j); art != "" {
					row += "  " + art
				}
				if i == m.muxSel {
					waiting = waitingOnLines(color, j)
				}
			}
		}
		inner = append(inner, row)
		inner = append(inner, waiting...)
	}
	return renderPanel(color, "Sessions", jobsTitleStyle, jobsBorderStyle, inner, innerW)
}

// muxPRLine builds the muxPRLines inner rows shown ABOVE the emulator for the focused
// session: for a job session that maps to a real PR (num != 0) it is "#1234  <title>
// <prStatusLine>" + a dim rule; a PR no longer in the tracked table falls back to a dim
// "#<n> (no longer tracked)" + rule; a scratch shell (num 0) or no session reserves the
// two rows blank. Always returns exactly muxPRLines rows so the panel height is stable.
func (m Model) muxPRLine(s *muxSession, innerW int) []string {
	color := m.app.Color
	rule := sgr(color, "2", clampLine(strings.Repeat("─", innerW), innerW))
	if s == nil || s.num == 0 {
		return []string{"", ""}
	}
	for _, r := range m.cached.Table1 {
		if r.Number == s.num {
			title := core.Trunc(core.Asciiize(r.Title), innerW/2)
			line := fmt.Sprintf("#%d  %s  %s", r.Number, title, prStatusLine(color, r, m.rowStatuses()[r.Number], m.holds.HeldSet()[r.Number]))
			return []string{clampLine(line, innerW), rule}
		}
	}
	// A review job's PR is someone else's: it is tracked on the 🔁 list, with no status cluster.
	for _, r := range m.cached.Commits {
		if r.Number == s.num {
			line := fmt.Sprintf("#%d  %s  🔁 new commits", r.Number, core.Trunc(core.Asciiize(r.Title), innerW/2))
			return []string{clampLine(line, innerW), rule}
		}
	}
	return []string{sgr(color, "2", clampLine(fmt.Sprintf("#%d (no longer tracked)", s.num), innerW)), rule}
}

// muxPrimaryPanel renders the right primary panel: for a job session, the focused PR's
// status line + a rule above the emulator, then the session's snapshot; a scratch shell
// reserves the two PR rows blank. Everything is clamped/padded to exactly the interior,
// with the session title and a LIST/TERMINAL focus-mode annotation on the top border.
func (m Model) muxPrimaryPanel(primaryTotal, rows int) []string {
	color := m.app.Color
	innerW := primaryTotal - 4
	if innerW < 4 {
		innerW = 4
	}
	var frame []string
	title := "no session"
	if m.host.name() == core.BackendRex {
		title = "job sessions run in Rex — enter focuses one"
	}
	s := m.focusedSession()
	if s != nil {
		frame = s.frame()
		title = s.title()
	}
	inner := make([]string, 0, rows+muxPRLines)
	inner = append(inner, m.muxPRLine(s, innerW)...)
	for i := 0; i < rows; i++ {
		if i < len(frame) {
			// Defensive clamp: the emulator is resized to innerW, so rows are already
			// ≤ innerW, but clamp anyway before renderPanel re-clamps + pads.
			inner = append(inner, clampLine(frame[i], innerW))
		} else {
			inner = append(inner, "")
		}
	}
	mode := "LIST"
	if m.muxTermFocus {
		mode = "TERMINAL"
	}
	return renderPanelAnnotated(color, title, mode, jobsTitleStyle, jobsBorderStyle, inner, innerW)
}
