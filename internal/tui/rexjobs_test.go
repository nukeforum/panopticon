package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// fakeRex is a stand-in `rex` binary backed by files in dir: `blocks` holds the IDs of
// the blocks that exist (one per line), `calls` logs every invocation's argv (one word per
// line, each invocation ended by an @@END@@ line), a file fail_<subcommand> makes that
// subcommand fail, and fail_once_<subcommand> makes only its next call fail. run creates
// block:1, block:2, …; block close removes the block; whoami reports FAKE_WHOAMI_BLOCK
// (default: REX_BLOCK).
type fakeRex struct {
	t   *testing.T
	dir string
	bin string
}

const fakeRexScript = `#!/bin/sh
D=%DIR%
for a in "$@"; do printf '%s\n' "$a" >> "$D/calls"; done
echo '@@END@@' >> "$D/calls"
sub="$1"; [ "$1" = block ] && sub="block_$2"
if [ -e "$D/fail_$sub" ]; then echo "fake rex: $sub failed" >&2; exit 1; fi
if [ -e "$D/fail_once_$sub" ]; then rm "$D/fail_once_$sub"; echo "fake rex: $sub failed once" >&2; exit 1; fi
touch "$D/blocks"
case "$sub" in
  run)
    n=$(( $(cat "$D/n" 2>/dev/null || echo 0) + 1 )); echo $n > "$D/n"
    echo "block:$n" >> "$D/blocks"
    printf '{"block_ids":["block:%s"]}\n' "$n" ;;
  block_close)
    grep -vx "$3" "$D/blocks" > "$D/blocks.tmp"; mv "$D/blocks.tmp" "$D/blocks" ;;
  block_ls)
    printf '{"blocks":['; sep=''
    while read -r b; do printf '%s{"block_id":"%s"}' "$sep" "$b"; sep=','; done < "$D/blocks"
    printf ']}\n' ;;
  ls) printf '{"sessions":[{"session_id":"session:pj","label":"panopticon-jobs"}]}\n' ;;
  whoami) printf '{"session_id":"session:me","block_id":"%s"}\n' "${FAKE_WHOAMI_BLOCK-$REX_BLOCK}" ;;
  events) ;;
esac
`

func newFakeRex(t *testing.T) *fakeRex {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "rex")
	if err := os.WriteFile(bin, []byte(strings.ReplaceAll(fakeRexScript, "%DIR%", dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeRex{t: t, dir: dir, bin: bin}
}

// calls returns each invocation's argv.
func (f *fakeRex) calls() [][]string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	var out [][]string
	var cur []string
	for _, w := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if w == "@@END@@" {
			out = append(out, cur)
			cur = nil
			continue
		}
		if w != "" {
			cur = append(cur, w)
		}
	}
	return out
}

// callsTo returns the invocations whose argv starts with prefix.
func (f *fakeRex) callsTo(prefix ...string) [][]string {
	var out [][]string
	for _, c := range f.calls() {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeRex) fail(sub string) {
	if err := os.WriteFile(filepath.Join(f.dir, "fail_"+sub), nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeRex) setBlocks(ids ...string) {
	if err := os.WriteFile(filepath.Join(f.dir, "blocks"), []byte(strings.Join(ids, "\n")+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// rexModel builds a watch model on a rexHost backed by a fake rex. The model is not
// Init()ed, so no exit-event stream runs unless a test starts one.
func rexModel(t *testing.T, a *core.App) (Model, *fakeRex, *rexHost) {
	t.Helper()
	f := newFakeRex(t)
	h := newRexHost(&core.RexMux{Bin: f.bin, Session: "session:pj"}, a, "panopticon-jobs")
	t.Cleanup(h.stopWatch)
	m := newModelWithHost(a, 0, 600, h)
	m.width, m.height = 120, 40
	return m, f, h
}

func dispatchOne(t *testing.T, m *Model, num int) {
	t.Helper()
	m.app.AutoFix, m.app.MaxJobs = "confirm", 2
	m.cached = core.RenderModel{DirtySelf: []int{num}, Table1: []core.Row{{Number: num, Branch: "feat", Base: "main"}}}
	m.dispatchJobs()
}

func TestRexDispatchLaunchesBlock(t *testing.T) {
	a, shim := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)

	if len(m.muxSessions) != 0 {
		t.Errorf("rex backend must not start in-process sessions, got %d", len(m.muxSessions))
	}
	j, ok := m.jobs.Get(37)
	if !ok || j.State != core.JobRunning || j.RexBlockID != "block:1" {
		t.Fatalf("job = %+v (ok=%v), want running on block:1", j, ok)
	}
	if stored, _ := a.LoadJobs().Get(37); stored.RexBlockID != "block:1" {
		t.Errorf("block ID must be persisted, got %q", stored.RexBlockID)
	}
	runs := f.callsTo("run")
	if len(runs) != 1 {
		t.Fatalf("want one rex run, got %q", f.calls())
	}
	argv := strings.Join(runs[0], " ")
	if strings.Contains(argv, "--split") {
		t.Errorf("job sessions open as tabs, never splits: %s", argv)
	}
	for _, want := range []string{"--focus=false", "--label #37 rebase", "-s session:pj",
		"PANOPTICON_STATUS_FILE=" + a.StatusFilePath(37), "PANOPTICON_SESSION_ID=" + j.SessionID} {
		if !strings.Contains(argv, want) {
			t.Errorf("rex run argv missing %q: %s", want, argv)
		}
	}
	if n := m.host.liveCount(m); n != 1 {
		t.Errorf("liveCount = %d, want 1", n)
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

func TestRexStartFailureFailsJob(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	f.fail("run")
	dispatchOne(t, &m, 37)
	j, _ := m.jobs.Get(37)
	if j.State != core.JobFailed || !strings.Contains(j.Error, "could not start session") || j.RexBlockID != "" {
		t.Errorf("a failed launch must fail the job with no block, got %+v", j)
	}
}

func selectJobRow(t *testing.T, m *Model, num int) {
	t.Helper()
	m.activeTab = tabJobs
	for i, r := range m.mergedRows() {
		if r.detached() && r.job.Number == num {
			m.muxSel = i
			return
		}
	}
	t.Fatalf("no Jobs row for #%d", num)
}

func press(m Model, code rune) Model {
	nm, _ := m.handleMuxListKey(tea.KeyPressMsg{Code: code})
	return nm.(Model)
}

func TestRexPushTypesIntoBlock(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	selectJobRow(t, &m, 37)

	m = press(m, 'p')

	sends := f.callsTo("send", "-b", "block:1")
	if len(sends) != 1 {
		t.Fatalf("want one send to block:1, got %q", f.calls())
	}
	// rex reads everything after "--" as TEXT and accepts one: the instruction must be the
	// last word, right after "--", with every flag before it.
	s := sends[0]
	if len(s) < 2 || s[len(s)-2] != "--" || !strings.Contains(s[len(s)-1], "force-with-lease") {
		t.Errorf("the push instruction must be the only word after --, got %q", s)
	}
	if keys := f.callsTo("send-key", "-b", "block:1", "enter"); len(keys) != 1 {
		t.Errorf("the instruction must be submitted with Enter, got %q", f.calls())
	}
	if !strings.Contains(m.transientMsg, "push instruction sent to #37") {
		t.Errorf("transient = %q", m.transientMsg)
	}
}

func TestRexPushWithoutBlockSendsNothing(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview})
	selectJobRow(t, &m, 37)

	m = press(m, 'p')

	if len(f.callsTo("send")) != 0 {
		t.Errorf("no block → nothing to type into, got %q", f.calls())
	}
	if !strings.Contains(m.transientMsg, "no running session") {
		t.Errorf("transient = %q", m.transientMsg)
	}
}

func TestRexCancelClosesBlock(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	if err := a.RequestCancel(37); err != nil {
		t.Fatal(err)
	}

	(&m).applyCancelRequests()

	if len(f.callsTo("block", "close", "block:1")) != 1 {
		t.Errorf("cancel must close the job's block, got %q", f.calls())
	}
	j, _ := a.LoadJobs().Get(37)
	if j.State != core.JobCancelled || j.RexBlockID != "" {
		t.Errorf("persisted job = %+v, want cancelled with no block", j)
	}
}

func TestRexCloseFailureKeepsBlock(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	f.fail("block_close")
	j, _ := m.jobs.Get(37)

	m.host.stop(&m, j)

	if j, _ := m.jobs.Get(37); j.RexBlockID != "block:1" {
		t.Errorf("a block that could not be closed (still listed) must keep its ID, got %q", j.RexBlockID)
	}
	if !strings.Contains(m.transientMsg, "could not close #37") {
		t.Errorf("transient = %q", m.transientMsg)
	}
}

func TestRexCloseOfVanishedBlockCountsAsStopped(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	f.fail("block_close")
	f.setBlocks() // the block exited on its own just before the close
	j, _ := m.jobs.Get(37)

	m.host.stop(&m, j)

	if j, _ := m.jobs.Get(37); j.RexBlockID != "" {
		t.Errorf("a block that is already gone counts as stopped, got %q", j.RexBlockID)
	}
}

func TestRexExitFailsJobThatNeverReported(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, _, h := rexModel(t, a)
	dispatchOne(t, &m, 37)

	nm, cmd := m.handleRexMsg(h, rexExitMsg{core.RexExit{BlockID: "block:1", ExitCode: 3}})
	m = nm.(Model)

	j, _ := a.LoadJobs().Get(37)
	if j.State != core.JobFailed || !strings.Contains(j.Error, "code 3") || j.RexBlockID != "" {
		t.Errorf("persisted job = %+v, want failed (code 3) with no block", j)
	}
	if cmd == nil {
		t.Errorf("the event reader must be re-issued after an exit")
	}
}

func TestRexExitKeepsReportedOutcome(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, _, h := rexModel(t, a)
	dispatchOne(t, &m, 37)
	if err := os.WriteFile(a.StatusFilePath(37), []byte(`{"status":"resolved","summary":"rebased"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	nm, _ := m.handleRexMsg(h, rexExitMsg{core.RexExit{BlockID: "block:1", ExitCode: 0}})
	m = nm.(Model)

	if j, _ := m.jobs.Get(37); j.State != core.JobReadyReview || j.RexBlockID != "" {
		t.Errorf("a session that reported before exiting keeps that outcome, got %+v", j)
	}
}

func TestRexExitForUnknownBlockIsIgnored(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, _, h := rexModel(t, a)
	dispatchOne(t, &m, 37)

	nm, _ := m.handleRexMsg(h, rexExitMsg{core.RexExit{BlockID: "block:other", ExitCode: 1}})
	m = nm.(Model)

	if j, _ := m.jobs.Get(37); j.State != core.JobRunning || j.RexBlockID != "block:1" {
		t.Errorf("an exit of some other block must not touch #37, got %+v", j)
	}
}

func TestRexStartupAdoptsLiveBlocks(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	prior := a.LoadJobs()
	prior.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:live"})
	prior.Put(core.Job{Number: 2, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:gone"})
	if err := a.SaveJobs(prior); err != nil {
		t.Fatal(err)
	}
	f := newFakeRex(t)
	f.setBlocks("block:live")
	h := newRexHost(&core.RexMux{Bin: f.bin, Session: "session:pj"}, a, "panopticon-jobs")
	t.Cleanup(h.stopWatch)

	newModelWithHost(a, 0, 600, h)

	stored := a.LoadJobs()
	if j, _ := stored.Get(1); j.State != core.JobRunning || j.RexBlockID != "block:live" {
		t.Errorf("a job whose block is still running must be adopted, got %+v", j)
	}
	if j, _ := stored.Get(2); j.State != core.JobFailed || j.RexBlockID != "" {
		t.Errorf("a job whose block is gone must be reconciled as failed, got %+v", j)
	}
}

func TestRexStartupLivenessErrorKeepsJobs(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	prior := a.LoadJobs()
	prior.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:x"})
	_ = a.SaveJobs(prior)
	f := newFakeRex(t)
	f.fail("block_ls")
	h := newRexHost(&core.RexMux{Bin: f.bin, Session: "session:pj"}, a, "panopticon-jobs")
	t.Cleanup(h.stopWatch)

	m := newModelWithHost(a, 0, 600, h)

	if j, _ := m.jobs.Get(1); j.State != core.JobRunning || j.RexBlockID != "block:x" {
		t.Errorf("unverifiable liveness must not fail a job, got %+v", j)
	}
	if !strings.Contains(m.transientMsg, "could not check running sessions") {
		t.Errorf("the failed check must be shown, transient = %q", m.transientMsg)
	}
}

func TestRexQuitLeavesBlocksRunning(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	dispatchOne(t, &m, 37)

	m.Update(quitMsg{})

	if len(f.callsTo("block", "close")) != 0 {
		t.Errorf("quitting must leave Rex-hosted sessions running, got %q", f.calls())
	}
	if h.ctx.Err() == nil {
		t.Errorf("quitting must stop the exit-event stream")
	}
}

func TestRexReattach(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.jobs.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobReadyReview, RexBlockID: "block:9"})
	m.jobs.Put(core.Job{Number: 2, Kind: "rebase", State: core.JobReadyReview, SessionID: core.NewSessionID()})
	m.jobs.Put(core.Job{Number: 3, Kind: "rebase", State: core.JobReadyReview})

	selectJobRow(t, &m, 1)
	m = press(m, uv.KeyEnter)
	if len(f.callsTo("focus", "block:9")) != 1 || len(f.callsTo("run")) != 0 {
		t.Errorf("a running block is focused, not relaunched: %q", f.calls())
	}

	selectJobRow(t, &m, 2)
	m = press(m, uv.KeyEnter)
	// PANOPTICON_MUX_CMD stands in for claude, so check the RESUME command's env: it
	// carries the job's session id and, unlike a new session, no seed.
	j2, _ := m.jobs.Get(2)
	runs := f.callsTo("run")
	if len(runs) != 1 {
		t.Fatalf("an ended session is resumed in a new block: %q", f.calls())
	}
	argv := strings.Join(runs[0], " ")
	if !strings.Contains(argv, "PANOPTICON_SESSION_ID="+j2.SessionID) || strings.Contains(argv, "PANOPTICON_SEED=") {
		t.Errorf("want the resume command for #2's session, got %s", argv)
	}
	if j, _ := a.LoadJobs().Get(2); j.RexBlockID == "" || j.RexSession != "session:pj" {
		t.Errorf("the resumed block and its session must be recorded and persisted: %+v", j)
	}

	selectJobRow(t, &m, 3)
	m = press(m, uv.KeyEnter)
	if len(f.callsTo("run")) != 1 || !strings.Contains(m.transientMsg, "no session id") {
		t.Errorf("no session id → nothing to resume; calls %q, transient %q", f.calls(), m.transientMsg)
	}
}

func TestRexClearRowClosesBlock(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	selectJobRow(t, &m, 37)

	m = press(m, 'x')

	if len(f.callsTo("block", "close", "block:1")) != 1 {
		t.Errorf("clearing a Rex-hosted job must close its block, got %q", f.calls())
	}
	if _, ok := a.LoadJobs().Get(37); ok {
		t.Errorf("the job must be removed from the store")
	}
}

func TestRexWatchRestartFindsMissedExits(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	dispatchOne(t, &m, 37)
	f.setBlocks() // block:1 exited while the stream was down

	nm, cmd := m.handleRexMsg(h, rexWatchRestartMsg{})
	m = nm.(Model)

	if j, _ := m.jobs.Get(37); j.State != core.JobFailed || j.RexBlockID != "" {
		t.Errorf("an exit missed during the gap must still end the job, got %+v", j)
	}
	if cmd == nil {
		t.Errorf("the event reader must be re-issued after a restart")
	}
}

func TestRexWatchEndAfterQuitIsQuiet(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, _, h := rexModel(t, a)
	h.cancel()
	if _, cmd := m.handleRexMsg(h, rexWatchEndedMsg{err: os.ErrClosed}); cmd != nil {
		t.Errorf("a stream that ended because we quit must not be retried")
	}
}

// hostEnv clears every variable host selection reads, so a test sets only what it means
// (these tests may themselves be running inside a Rex pane).
func hostEnv(t *testing.T, f *fakeRex) {
	t.Helper()
	for _, k := range []string{"PANOPTICON_MUX_BACKEND", "PANOPTICON_REX_SESSION", "REX_BLOCK", "FAKE_WHOAMI_BLOCK"} {
		t.Setenv(k, "")
	}
	t.Setenv("PANOPTICON_REX_BIN", f.bin)
}

func mustHost(t *testing.T, a *core.App) (jobHost, string) {
	t.Helper()
	h, note, err := hostFromEnv(a)
	if err != nil {
		t.Fatal(err)
	}
	if rh, ok := h.(*rexHost); ok {
		t.Cleanup(rh.stopWatch)
	}
	return h, note
}

func TestHostFromEnvExplicit(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	f := newFakeRex(t)
	hostEnv(t, f)

	t.Setenv("PANOPTICON_MUX_BACKEND", "pty")
	t.Setenv("REX_BLOCK", "block:me")
	t.Setenv("FAKE_WHOAMI_BLOCK", "block:me")
	if h, _ := mustHost(t, a); h.name() != core.BackendPTY {
		t.Errorf("explicit pty wins even inside Rex, got %s", h.name())
	}
	t.Setenv("PANOPTICON_MUX_BACKEND", "tmux")
	if _, _, err := hostFromEnv(a); err == nil {
		t.Errorf("an unknown backend must be refused")
	}

	hostEnv(t, f)
	t.Setenv("PANOPTICON_MUX_BACKEND", "rex")
	h, _ := mustHost(t, a)
	if rh := h.(*rexHost); rh.label != "panopticon-jobs" || rh.rx.Session != "session:pj" {
		t.Errorf("explicit rex outside Rex uses panopticon-jobs: label=%q session=%q", rh.label, rh.rx.Session)
	}

	t.Setenv("PANOPTICON_REX_SESSION", "mine")
	h, _ = mustHost(t, a)
	if rh := h.(*rexHost); rh.label != "mine" || rh.rx.Session != "mine" {
		t.Errorf("explicit session: label=%q session=%q", rh.label, rh.rx.Session)
	}

	f.fail("ls")
	t.Setenv("PANOPTICON_REX_SESSION", "")
	if _, _, err := hostFromEnv(a); err == nil {
		t.Errorf("explicit rex that cannot reach Rex must refuse to start")
	}
}

func TestHostFromEnvAuto(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	f := newFakeRex(t)

	hostEnv(t, f)
	if h, note := mustHost(t, a); h.name() != core.BackendPTY || note != "" {
		t.Errorf("outside Rex, auto is the PTY mux with nothing to explain: %s %q", h.name(), note)
	}

	hostEnv(t, f)
	t.Setenv("REX_BLOCK", "block:me")
	t.Setenv("FAKE_WHOAMI_BLOCK", "block:me")
	h, note := mustHost(t, a)
	rh, ok := h.(*rexHost)
	if !ok || rh.rx.Session != "session:me" || rh.self != "block:me" || note != "" {
		t.Fatalf("in a confirmed Rex pane, auto hosts jobs in this session: %T %+v %q", h, rh, note)
	}
	if len(f.callsTo("new")) != 0 {
		t.Errorf("no panopticon-jobs session may be created when running in Rex: %q", f.calls())
	}

	hostEnv(t, f)
	t.Setenv("REX_BLOCK", "block:stale")
	t.Setenv("FAKE_WHOAMI_BLOCK", "block:other") // Rex resolves some other pane
	h, note = mustHost(t, a)
	if h.name() != core.BackendPTY || !strings.Contains(note, "does not know that pane") {
		t.Errorf("a stale REX_BLOCK falls back to the PTY mux and says so: %s %q", h.name(), note)
	}
	if len(f.callsTo("new")) != 0 {
		t.Errorf("auto must never create panopticon-jobs: %q", f.calls())
	}

	hostEnv(t, f)
	t.Setenv("REX_BLOCK", "block:me")
	f.fail("whoami")
	h, note = mustHost(t, a)
	if h.name() != core.BackendPTY || !strings.Contains(note, "Rex did not answer") {
		t.Errorf("an unreachable Rex falls back to the PTY mux and says so: %s %q", h.name(), note)
	}

	hostEnv(t, f)
	t.Setenv("REX_BLOCK", "block:me")
	t.Setenv("PANOPTICON_REX_BIN", "")
	t.Setenv("PATH", t.TempDir())
	h, note = mustHost(t, a)
	if h.name() != core.BackendPTY || !strings.Contains(note, "no rex CLI") {
		t.Errorf("no rex CLI falls back to the PTY mux and says so: %s %q", h.name(), note)
	}
}

func TestRexJobsTabShowsRunningBlocksAsLive(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.Color = false
	m, _, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	m.jobs.Put(core.Job{Number: 38, Kind: "ci", State: core.JobReadyReview})
	m.activeTab = tabJobs

	out := strings.Join(m.muxPanel(m.muxBudget()), "\n")
	for _, want := range []string{"1 in Rex (panopticon-jobs)", "1 detached", "● #37 rebase (rex)", "◌ #38 ci"} {
		if !strings.Contains(out, want) {
			t.Errorf("Jobs tab missing %q:\n%s", want, out)
		}
	}
	assertNoMuxOverflow(t, m)
}

func TestRexTrackerKeys(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix = "confirm"
	m, f, _ := rexModel(t, a)
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 37, Branch: "feat", Base: "main"}}}
	m.expanded, m.rowCursor = 0, 0 // SELF row-focused on #37

	key := func(s string) {
		t.Helper()
		var k tea.KeyPressMsg
		if s == "tab" {
			k = tea.KeyPressMsg{Code: uv.KeyTab}
		} else {
			k = tea.KeyPressMsg{Code: rune(s[0]), Text: s}
		}
		nm, _ := m.Update(k)
		m = nm.(Model)
	}

	key("p")
	if !strings.Contains(m.transientMsg, "no job") || len(f.callsTo("send")) != 0 {
		t.Errorf("p with no job: transient %q, calls %q", m.transientMsg, f.calls())
	}
	key("g")
	if j, _ := m.jobs.Get(37); j.RexBlockID != "block:1" || !strings.Contains(m.transientMsg, "started #37 in Rex") {
		t.Fatalf("g must start the job in Rex: %+v, transient %q", j, m.transientMsg)
	}
	key("g")
	if len(f.callsTo("focus", "block:1")) != 1 || len(f.callsTo("run")) != 1 {
		t.Errorf("g on a running job focuses its pane: %q", f.calls())
	}
	key("p")
	if len(f.callsTo("send", "-b", "block:1")) != 1 {
		t.Errorf("p on the SELF row pushes into the job's pane: %q", f.calls())
	}
	key("2")
	if m.activeTab != tabTracker {
		t.Errorf("there is no Jobs tab to switch to under rex, activeTab=%d", m.activeTab)
	}
	key("tab")
	if m.activeTab != tabATC {
		t.Errorf("under rex, tab goes from the Tracker straight to ATC, activeTab=%d", m.activeTab)
	}
	if out := m.render(); strings.Contains(out, "[ Jobs") || !strings.Contains(out, "[ ATC ]") {
		t.Errorf("under rex the tab bar offers ATC and no Jobs tab:\n%s", out)
	}
	key("tab")
	if m.activeTab != tabTracker {
		t.Errorf("tab cycles back to the Tracker, activeTab=%d", m.activeTab)
	}
	if out := m.render(); strings.Contains(out, "[ Jobs") || !strings.Contains(out, "[ Tracker") { // the label carries the job badge
		t.Errorf("the Tracker's tab bar has no Jobs tab under rex:\n%s", out)
	}
	key("x")
	if _, ok := m.jobs.Get(37); ok || len(f.callsTo("block", "close", "block:1")) != 1 {
		t.Errorf("x closes the pane and clears the job: calls %q", f.calls())
	}
}

func TestPTYTrackerKeysUnchanged(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 37}}}
	m.jobs.Put(core.Job{Number: 37, Kind: "rebase", State: core.JobReadyReview})
	m.expanded, m.rowCursor = 0, 0
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = nm.(Model)
	if _, ok := m.jobs.Get(37); !ok {
		t.Errorf("under the PTY mux, x on a SELF row must not clear the job")
	}
	if out := m.render(); !strings.Contains(out, "[ Jobs") {
		t.Errorf("the PTY mux keeps its tab bar")
	}
}

// ---- PTY host and Rex-hosted jobs -------------------------------------------------

// ptyAppWithRex builds an app for a PTY-host model whose rex CLI is a fake, with jobs.json already
// holding jobs a rex-backed watch started.
func ptyAppWithRex(t *testing.T, jobs ...core.Job) (*core.App, *fakeRex) {
	t.Helper()
	a, _ := seedMuxApp(t, "sleep 30")
	f := newFakeRex(t)
	t.Setenv("PANOPTICON_REX_BIN", f.bin)
	t.Setenv("PANOPTICON_REX_SESSION", "")
	prior := a.LoadJobs()
	for _, j := range jobs {
		prior.Put(j)
	}
	if err := a.SaveJobs(prior); err != nil {
		t.Fatal(err)
	}
	return a, f
}

func TestPTYStartupLeavesLiveRexJobsAlone(t *testing.T) {
	a, f := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:live", RexSession: "session:pj"},
		core.Job{Number: 2, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:gone", RexSession: "session:pj"},
		core.Job{Number: 3, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:x", RexSession: "session:killed"},
		core.Job{Number: 4, Kind: "rebase", State: core.JobRunning},
	)
	f.setBlocks("block:live", "block:x")

	m := NewModel(a, 0, 600)

	if j, _ := m.jobs.Get(1); j.State != core.JobRunning || j.RexBlockID != "block:live" {
		t.Errorf("a job still running in Rex must not be failed or released: %+v", j)
	}
	if j, _ := m.jobs.Get(2); j.State != core.JobFailed || j.RexBlockID != "" || j.RexSession != "" {
		t.Errorf("a job whose Rex tab is gone is released and reconciled: %+v", j)
	}
	if j, _ := m.jobs.Get(3); j.State != core.JobFailed || j.RexBlockID != "" {
		t.Errorf("a job whose Rex session is gone is released and reconciled: %+v", j)
	}
	if j, _ := m.jobs.Get(4); j.State != core.JobFailed {
		t.Errorf("a PTY job from a prior run is still reconciled as before: %+v", j)
	}
	if n := m.host.liveCount(m); n != 1 {
		t.Errorf("the header counts the job running in Rex: %d", n)
	}
}

func TestPTYStartupWithoutRexKeepsRexJobs(t *testing.T) {
	a, _ := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:live", RexSession: "session:pj"})
	t.Setenv("PANOPTICON_REX_BIN", "")
	t.Setenv("PATH", t.TempDir())

	m := NewModel(a, 0, 600)

	if j, _ := m.jobs.Get(1); j.State != core.JobRunning || j.RexBlockID != "block:live" {
		t.Errorf("without a rex CLI the Rex job is left exactly as it was: %+v", j)
	}
	if !strings.Contains(m.transientMsg, "1 job(s) run in Rex") {
		t.Errorf("the startup message says why: %q", m.transientMsg)
	}
}

func TestPTYDoesNotDriveRexJobs(t *testing.T) {
	a, f := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "rebase", State: core.JobReadyReview, RexBlockID: "block:live", RexSession: "session:pj", SessionID: core.NewSessionID()})
	f.setBlocks("block:live")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	selectJobRow(t, &m, 1)

	m = press(m, uv.KeyEnter)
	if len(m.muxSessions) != 0 || !strings.Contains(m.transientMsg, "runs in a Rex tab") {
		t.Errorf("enter must not resume a second session: sessions=%d transient=%q", len(m.muxSessions), m.transientMsg)
	}
	m.transientMsg = "" // so the hint below is p's own
	m = press(m, 'p')
	if len(f.callsTo("send")) != 0 || !strings.Contains(m.transientMsg, "runs in a Rex tab") {
		t.Errorf("p must not push from the PTY mux: calls=%q transient=%q", f.calls(), m.transientMsg)
	}

	m.activeTab = tabJobs
	a.Color = false
	out := strings.Join(m.muxPanel(m.muxBudget()), "\n")
	if !strings.Contains(out, "● #1 rebase (rex)") || !strings.Contains(out, "1 in Rex") || strings.Contains(out, "detached") {
		t.Errorf("the Jobs tab shows the job as running in Rex, not detached:\n%s", out)
	}

	m = press(m, 'x')
	if len(f.callsTo("block", "close", "block:live", "-s", "session:pj")) != 1 {
		t.Errorf("x closes the job's Rex tab, in its own session: %q", f.calls())
	}
	if _, ok := a.LoadJobs().Get(1); ok {
		t.Errorf("x clears the job")
	}
}

// TestRexJobsAddressedInTheirOwnSession: a rex-backed watch running in another session
// (here: panopticon moved to a different Rex session) still finds, focuses, pushes to
// and closes a job's block in the session it was started in.
func TestRexJobsAddressedInTheirOwnSession(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	prior := a.LoadJobs()
	prior.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:old", RexSession: "session:pj"})
	_ = a.SaveJobs(prior)
	f := newFakeRex(t)
	f.setBlocks("block:old")
	h := newRexHost(&core.RexMux{Bin: f.bin, Session: "session:new"}, a, "this session")
	t.Cleanup(h.stopWatch)

	m := newModelWithHost(a, 0, 600, h)
	m.width, m.height = 120, 40

	if j, _ := m.jobs.Get(1); j.State != core.JobRunning || j.RexBlockID != "block:old" {
		t.Fatalf("the block is checked in its own session, so the job survives: %+v", j)
	}
	if len(f.callsTo("block", "ls", "--json", "-s", "session:pj")) != 1 {
		t.Errorf("liveness must be checked in the job's session: %q", f.calls())
	}
	j, _ := m.jobs.Get(1)
	nm, _ := h.reattach(m, j)
	m = nm.(Model)
	if len(f.callsTo("focus", "block:old", "-s", "session:pj")) != 1 {
		t.Errorf("focus targets the job's session: %q", f.calls())
	}
	if err := h.push(&m, muxRow{job: j}, "go"); err != nil || len(f.callsTo("send", "-b", "block:old", "-s", "session:pj")) != 1 {
		t.Errorf("push targets the job's session: err=%v calls=%q", err, f.calls())
	}
	h.stop(&m, j)
	if len(f.callsTo("block", "close", "block:old", "-s", "session:pj")) != 1 {
		t.Errorf("close targets the job's session: %q", f.calls())
	}
	dispatchOne(t, &m, 2)
	if j2, _ := m.jobs.Get(2); j2.RexSession != "session:new" {
		t.Errorf("a new job records the session it was started in: %+v", j2)
	}
}
