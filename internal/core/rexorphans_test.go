package core

import (
	"bytes"
	"strings"
	"testing"
)

// A Rex block ID must never leave the store while the block may be alive: every way a
// job record is removed or replaced keeps its block on RexOrphans, and only RexBlockGone
// forgets it (ticket #198).

func rexJob(n int, kind string, state JobState, block string) Job {
	return Job{Number: n, Kind: kind, State: state, SessionID: "sess-" + block, Branch: "feat",
		Workspace: "/wt/" + block, RexBlockID: block, RexSession: "session:pj"}
}

func orphanBlocks(s *JobStore) []string {
	var out []string
	for _, o := range s.RexOrphans {
		out = append(out, o.RexBlockID)
	}
	return out
}

func TestClearCheckedOffKeepsRexBlock(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(rexJob(1, "ci", JobNoop, "block:1"))
	s.Put(rexJob(2, "rebase", JobPushed, "")) // no block: nothing to keep
	s.Put(rexJob(3, "rebase", JobRunning, "block:3"))

	s.ClearCheckedOff(nil)

	if got := orphanBlocks(s); len(got) != 1 || got[0] != "block:1" {
		t.Fatalf("the cleared noop job's block must stay recorded, got %v", got)
	}
	o := s.RexOrphans[0]
	if o.Number != 1 || o.Kind != "ci" || o.RexSession != "session:pj" || o.SessionID != "sess-block:1" ||
		o.Workspace != "/wt/block:1" || !strings.Contains(o.Why, "auto-cleared") || o.OrphanedAt == "" {
		t.Errorf("orphan must say what the session was and why it is orphaned: %+v", o)
	}
	if _, ok := s.Get(1); ok {
		t.Errorf("the record itself is still cleared")
	}
}

func TestDropKeepsStoredRexBlock(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(rexJob(1, "rebase", JobFailed, "block:1"))
	stale := rexJob(1, "rebase", JobFailed, "") // a caller's copy that predates the block

	s.Drop(stale)

	if got := orphanBlocks(s); len(got) != 1 || got[0] != "block:1" || !strings.Contains(s.RexOrphans[0].Why, "cleared (failed)") {
		t.Errorf("Drop must keep the STORED record's block, got %+v", s.RexOrphans)
	}

	// A record whose block was already confirmed gone leaves nothing behind.
	s.Put(rexJob(2, "rebase", JobFailed, "block:2"))
	s.RexBlockGone(2, "block:2")
	s.Drop(rexJob(2, "rebase", JobFailed, "block:2"))
	if got := orphanBlocks(s); len(got) != 1 {
		t.Errorf("a gone block must not be orphaned, got %v", got)
	}
}

func TestClearTerminalJobsKeepsRexBlocks(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(rexJob(1, "ci", JobRetried, "block:1"))
	s.Put(rexJob(2, "rebase", JobCancelled, "block:2"))
	s.Put(rexJob(3, "rebase", JobReadyReview, "block:3")) // not terminal: kept

	if n := s.ClearTerminalJobs(); n != 2 {
		t.Fatalf("cleared %d, want 2", n)
	}
	got := strings.Join(orphanBlocks(s), ",")
	if !strings.Contains(got, "block:1") || !strings.Contains(got, "block:2") || strings.Contains(got, "block:3") {
		t.Errorf("X must keep each cleared job's block, got %s", got)
	}
}

func TestPutReplacingRecordKeepsOldRexBlock(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(rexJob(1, "ci", JobRetried, "block:1"))

	// A new job for the PR, before its own launch (no block yet) and after it.
	next := Job{Number: 1, Kind: "rebase", State: JobRunning, SessionID: "sess-new"}
	s.Put(next)
	next.RexBlockID, next.RexSession = "block:2", "session:pj"
	s.Put(next)

	if got := orphanBlocks(s); len(got) != 1 || got[0] != "block:1" {
		t.Fatalf("the replaced job's block must stay recorded once, got %v", got)
	}
	if o := s.RexOrphans[0]; o.Kind != "ci" || !strings.Contains(o.Why, "replaced by a new rebase job") {
		t.Errorf("orphan = %+v", o)
	}
	if j, _ := s.Get(1); j.RexBlockID != "block:2" {
		t.Errorf("the new job keeps its own block, got %+v", j)
	}
}

func TestPutSameBlockOrNoneOrphansNothing(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	j := rexJob(1, "rebase", JobRunning, "block:1")
	s.Put(j)
	j.State = JobReadyReview
	s.Put(j) // a status fold keeps the block
	s.Put(Job{Number: 2, Kind: "rebase", State: JobRunning})
	s.Put(Job{Number: 2, Kind: "rebase", State: JobFailed}) // no block before or after

	if len(s.RexOrphans) != 0 {
		t.Errorf("updating a record in place must orphan nothing, got %+v", s.RexOrphans)
	}

	// Rewriting the SAME session's record without its block (instead of RexBlockGone)
	// still keeps the block.
	j.RexBlockID, j.RexSession = "", ""
	s.Put(j)
	if len(s.RexOrphans) != 1 || !strings.Contains(s.RexOrphans[0].Why, "rewritten") {
		t.Errorf("a block dropped by Put must be kept, got %+v", s.RexOrphans)
	}
}

func TestRexBlockGone(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.Put(rexJob(1, "rebase", JobRunning, "block:1"))
	s.Put(rexJob(2, "ci", JobNoop, "block:2"))
	s.ClearCheckedOff(nil) // #2's block → orphan

	if s.RexBlockGone(1, "") || s.RexBlockGone(1, "block:other") || s.RexBlockGone(9, "block:2") {
		t.Errorf("an empty, unknown or other PR's block changes nothing")
	}
	if !s.RexBlockGone(1, "block:1") {
		t.Errorf("forgetting the record's block is a change")
	}
	if j, _ := s.Get(1); j.RexBlockID != "" || j.RexSession != "" || j.State != JobRunning {
		t.Errorf("the record forgets its block and keeps the rest: %+v", j)
	}
	if !s.RexBlockGone(2, "block:2") || s.RexOrphans != nil {
		t.Errorf("an orphan whose block is gone is forgotten, got %+v", s.RexOrphans)
	}
	if len(s.RexOrphans) != 0 {
		t.Errorf("no orphans left")
	}
}

func TestNoteRexOrphanFailure(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{}}
	s.NoteRexOrphanFailure("block:1", "nope") // no orphans: nothing to note, no panic
	s.Put(rexJob(1, "ci", JobNoop, "block:1"))
	s.ClearCheckedOff(nil)

	s.NoteRexOrphanFailure("block:1", "rex block: exit status 1")

	if o := s.RexOrphans[0]; o.Error != "rex block: exit status 1" || o.FailedAt == "" {
		t.Errorf("the failure must be recorded on the orphan: %+v", o)
	}
}

func TestRexOrphansPersistAndList(t *testing.T) {
	a := newTestApp(t.TempDir())
	s := a.LoadJobs()
	s.Put(rexJob(43653, "ci", JobNoop, "01a29a8b"))
	s.ClearCheckedOff(nil)
	s.NoteRexOrphanFailure("01a29a8b", "rex block: busy")
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}

	got := a.LoadJobs()
	if len(got.RexOrphans) != 1 || got.RexOrphans[0].RexBlockID != "01a29a8b" || got.RexOrphans[0].Error == "" {
		t.Fatalf("orphans must round-trip through jobs.json, got %+v", got.RexOrphans)
	}

	var out bytes.Buffer
	a.Out = &out
	a.RunJobsList(nil)
	txt := out.String()
	for _, want := range []string{"No remediation jobs.", "#43653", "block 01a29a8b in session:pj", "auto-cleared (noop)", "worktree /wt/01a29a8b", "last close failed", "rex block: busy"} {
		if !strings.Contains(txt, want) {
			t.Errorf("panopticon jobs must show %q:\n%s", want, txt)
		}
	}

	// With jobs too, the orphans follow the job table.
	got.Put(Job{Number: 7, Kind: "rebase", State: JobRunning})
	_ = a.SaveJobs(got)
	out.Reset()
	a.RunJobsList(nil)
	if txt := out.String(); !strings.Contains(txt, "#7") || !strings.Contains(txt, "block 01a29a8b") ||
		strings.Index(txt, "#7") > strings.Index(txt, "block 01a29a8b") {
		t.Errorf("orphans must be listed after the jobs:\n%s", txt)
	}

	// None: no orphan section.
	empty := newTestApp(t.TempDir())
	out.Reset()
	empty.Out = &out
	empty.RunJobsList(nil)
	if strings.Contains(out.String(), "Rex tabs") {
		t.Errorf("no orphans → no section:\n%s", out.String())
	}
}
