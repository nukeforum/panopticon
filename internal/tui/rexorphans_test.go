package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"panopticon/internal/core"
)

// Ticket #198: a Rex block whose job record is gone must still be closed. These drive the
// paths that drop or replace a record while its block may be alive, against the fake rex.

func (f *fakeRex) unfail(sub string) {
	if err := os.Remove(filepath.Join(f.dir, "fail_"+sub)); err != nil {
		f.t.Fatal(err)
	}
}

// collectOnce delivers a finished collect (a failed one: the orphan retry runs either
// way, and nothing else is dispatched).
func collectOnce(m Model) Model {
	nm, _ := m.Update(collectDoneMsg{err: errors.New("gather down"), reason: "gather down"})
	return nm.(Model)
}

func storedOrphans(t *testing.T, a *core.App) []core.RexOrphan {
	t.Helper()
	return a.LoadJobs().RexOrphans
}

// TestRexAutoClearCloseFailureRetries: a checked-off job whose tab cannot be closed when
// it auto-clears keeps its block ID (persisted), and each later collect retries the close
// until it succeeds.
func TestRexAutoClearCloseFailureRetries(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	j, _ := m.jobs.Get(37)
	j.State = core.JobNoop
	m.jobs.Put(j)
	f.fail("block_close")

	(&m).sweepArtifacts() // auto-clears #37; its close fails with the block still listed

	if _, ok := m.jobs.Get(37); ok {
		t.Fatalf("the checked-off job is still cleared")
	}
	if !strings.Contains(m.transientMsg, "could not close #37") {
		t.Errorf("the failed close must be on the status line: %q", m.transientMsg)
	}
	o := storedOrphans(t, a)
	if len(o) != 1 || o[0].RexBlockID != "block:1" || o[0].RexSession != "session:pj" || o[0].Number != 37 || o[0].Error == "" {
		t.Fatalf("the block must survive in jobs.json with the error, got %+v", o)
	}

	m.transientMsg = ""
	m = collectOnce(m) // still failing: kept, said again
	if o := storedOrphans(t, a); len(o) != 1 {
		t.Fatalf("a close that fails again keeps the block, got %+v", o)
	}
	if !strings.Contains(m.transientMsg, "could not close the leftover tab of #37") {
		t.Errorf("transient = %q", m.transientMsg)
	}

	f.unfail("block_close")
	closes := len(f.callsTo("block", "close", "block:1"))
	m = collectOnce(m)

	if len(f.callsTo("block", "close", "block:1")) != closes+1 {
		t.Errorf("the next collect must retry the close: %q", f.calls())
	}
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("a closed block is forgotten, got %+v", o)
	}
}

// TestRexAutoClearClosesBlockAtOnce: when the close works, nothing is left behind.
func TestRexAutoClearClosesBlockAtOnce(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	j, _ := m.jobs.Get(37)
	j.State = core.JobPushed
	m.jobs.Put(j)

	(&m).sweepArtifacts()

	if len(f.callsTo("block", "close", "block:1")) != 1 {
		t.Errorf("auto-clear closes the block: %q", f.calls())
	}
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("a block closed at once leaves no orphan, got %+v", o)
	}
}

// TestRexOrphanAlreadyGone: an orphan whose block exited meanwhile (the close fails, Rex
// no longer lists it) is forgotten.
func TestRexOrphanAlreadyGone(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.jobs.RexOrphans = []core.RexOrphan{{Number: 5, Kind: "ci", RexBlockID: "block:gone", RexSession: "session:pj"}}
	f.fail("block_close")

	m = collectOnce(m)

	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("a block Rex no longer lists is gone, got %+v", o)
	}
	if strings.Contains(m.transientMsg, "could not close") {
		t.Errorf("a gone block is not a failure: %q", m.transientMsg)
	}
}

// TestRexOrphanLivenessError: when the close fails and Rex cannot say whether the block
// is alive, the block is kept and the error recorded.
func TestRexOrphanLivenessError(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.jobs.RexOrphans = []core.RexOrphan{{Number: 5, Kind: "ci", RexBlockID: "block:x", RexSession: "session:pj"}}
	f.fail("block_close")
	f.fail("block_ls")

	m = collectOnce(m)

	o := storedOrphans(t, a)
	if len(o) != 1 || !strings.Contains(o[0].Error, "liveness could not be checked") {
		t.Errorf("an unverifiable block is kept with the error, got %+v", o)
	}
	if !strings.Contains(m.transientMsg, "#5") {
		t.Errorf("transient = %q", m.transientMsg)
	}
}

// TestRexNewJobReplacingRecordClosesOldBlock: a new job dispatched for a PR whose old
// job's tab is still open must not lose the old tab: it is closed on the next collect,
// and the new job's tab is left alone.
func TestRexNewJobReplacingRecordClosesOldBlock(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	old, _ := m.jobs.Get(37)
	old.State = core.JobFailed
	old.UpdatedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) // past the debounce
	m.jobs.Jobs["37"] = old

	dispatchOne(t, &m, 37) // block:1 is still alive (re-checked first); a new job starts

	j, _ := m.jobs.Get(37)
	if j.RexBlockID != "block:2" || j.SessionID == old.SessionID {
		t.Fatalf("a new job must have started in its own block, got %+v", j)
	}
	o := storedOrphans(t, a)
	if len(o) != 1 || o[0].RexBlockID != "block:1" || o[0].SessionID != old.SessionID || !strings.Contains(o[0].Why, "replaced by a new rebase job") {
		t.Fatalf("the old job's block must survive the replace, got %+v", o)
	}

	m = collectOnce(m)

	if len(f.callsTo("block", "close", "block:1")) != 1 || len(f.callsTo("block", "close", "block:2")) != 0 {
		t.Errorf("the old block is closed, the new one left running: %q", f.calls())
	}
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("orphans after the close: %+v", o)
	}
	if j, _ := a.LoadJobs().Get(37); j.RexBlockID != "block:2" {
		t.Errorf("the new job keeps its block: %+v", j)
	}
}

// TestRexClearRowCloseFailureRetries: `x` (clearDetached) whose close fails keeps the
// block for the retry.
func TestRexClearRowCloseFailureRetries(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	f.fail("block_close")
	selectJobRow(t, &m, 37)

	m = press(m, 'x')

	if _, ok := a.LoadJobs().Get(37); ok {
		t.Errorf("x still clears the job")
	}
	if o := storedOrphans(t, a); len(o) != 1 || o[0].RexBlockID != "block:1" {
		t.Fatalf("x with a failed close keeps the block, got %+v", o)
	}
	if !strings.Contains(m.transientMsg, "could not close #37") {
		t.Errorf("the failed close must be on the status line: %q", m.transientMsg)
	}
	f.unfail("block_close")
	m = collectOnce(m)
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("the retry closes it, got %+v", o)
	}
}

// TestPTYClearTerminalJobsClosesRexBlocks: X on the PTY Jobs tab clears terminal jobs
// without closing anything itself; their Rex tabs are closed on the next collect.
func TestPTYClearTerminalJobsClosesRexBlocks(t *testing.T) {
	a, f := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "ci", State: core.JobRetried, RexBlockID: "block:live", RexSession: "session:pj"})
	f.setBlocks("block:live")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.activeTab = tabJobs

	nm, _ := m.Update(key('X'))
	m = nm.(Model)

	if _, ok := m.jobs.Get(1); ok {
		t.Fatalf("X clears the terminal job")
	}
	if o := storedOrphans(t, a); len(o) != 1 || o[0].RexBlockID != "block:live" {
		t.Fatalf("X must keep the cleared job's Rex block, got %+v", o)
	}
	m = collectOnce(m)
	if len(f.callsTo("block", "close", "block:live", "-s", "session:pj")) != 1 {
		t.Errorf("the next collect closes it in its own session: %q", f.calls())
	}
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("orphans after the close: %+v", o)
	}
}

// TestPTYOrphanWithoutRexCLI: on the PTY mux with no rex CLI, an orphan is kept with the
// reason and retried later.
func TestPTYOrphanWithoutRexCLI(t *testing.T) {
	a, f := ptyAppWithRex(t,
		core.Job{Number: 1, Kind: "ci", State: core.JobNoop, RexBlockID: "block:live", RexSession: "session:pj"})
	f.setBlocks("block:live")
	m := NewModel(a, 0, 600)
	path := os.Getenv("PATH")
	t.Setenv("PANOPTICON_REX_BIN", "")
	t.Setenv("PATH", t.TempDir())

	(&m).sweepArtifacts() // auto-clear; no rex to close with

	if o := storedOrphans(t, a); len(o) != 1 || !strings.Contains(o[0].Error, "no rex") {
		t.Fatalf("the block is kept with the reason, got %+v", o)
	}
	m = collectOnce(m)
	if o := storedOrphans(t, a); len(o) != 1 || !strings.Contains(m.transientMsg, "could not close the leftover tab of #1") {
		t.Errorf("still kept and said: %+v, transient %q", o, m.transientMsg)
	}

	t.Setenv("PANOPTICON_REX_BIN", f.bin)
	t.Setenv("PATH", path)
	m = collectOnce(m)
	if o := storedOrphans(t, a); len(o) != 0 || len(f.callsTo("block", "close", "block:live")) != 1 {
		t.Errorf("once rex is back the block is closed: %+v, calls %q", o, f.calls())
	}
}

// TestRexCancelCloseFailureKeepsBlockOnJob: a cancel whose close fails leaves the block
// on the (now cancelled) job, not on RexOrphans — the record still holds it.
func TestRexCancelCloseFailureKeepsBlockOnJob(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	f.fail("block_close")
	if err := a.RequestCancel(37); err != nil {
		t.Fatal(err)
	}

	(&m).applyCancelRequests()

	j, _ := a.LoadJobs().Get(37)
	if j.State != core.JobCancelled || j.RexBlockID != "block:1" {
		t.Errorf("the cancelled job keeps its block, got %+v", j)
	}
	if o := storedOrphans(t, a); len(o) != 0 {
		t.Errorf("a block its record still holds is not an orphan, got %+v", o)
	}
	if !strings.Contains(m.transientMsg, "could not close #37") {
		t.Errorf("the failed close must be on the status line: %q", m.transientMsg)
	}
}
