package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// A merged or closed PR's job is cleared whatever its state. These run real collects
// (collectCmd, then its message) against a fake gather and a fake gh.

// ghWorld is the fake GitHub: the open PRs the gather lists, and each PR's own state.
type ghWorld struct {
	t   *testing.T
	dir string
}

func newGHWorld(t *testing.T) *ghWorld {
	t.Helper()
	w := &ghWorld{t: t, dir: t.TempDir()}
	gh := filepath.Join(w.dir, "gh")
	w.write("gh", "#!/bin/sh\necho \"$3\" >> '"+w.dir+"/calls'\ncat '"+w.dir+"'/pr_\"$3\" 2>/dev/null || { echo 'HTTP 401' >&2; exit 1; }\n")
	if err := os.Chmod(gh, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", gh)
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat '"+w.dir+"/facts'")
	w.list()
	return w
}

func (w *ghWorld) write(name, body string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// list sets the PRs the gather lists as open.
func (w *ghWorld) list(nums ...int) {
	var prs []string
	for _, n := range nums {
		prs = append(prs, fmt.Sprintf(`{"number":%d,"authoredByMe":true,"title":"t"}`, n))
	}
	w.write("facts", `{"generatedAt":"t","prs":[`+strings.Join(prs, ",")+`]}`)
}

func (w *ghWorld) state(n int, state string) {
	w.write(fmt.Sprintf("pr_%d", n), `{"state":"`+state+`"}`)
}

// lookups is how often GitHub was asked about PR n.
func (w *ghWorld) lookups(n int) int {
	b, _ := os.ReadFile(filepath.Join(w.dir, "calls"))
	c := 0
	for _, l := range strings.Fields(string(b)) {
		if l == fmt.Sprint(n) {
			c++
		}
	}
	return c
}

// collect runs one whole collect. Jobs are never dispatched (autofix is off).
func collect(m Model) Model {
	m.app.AutoFix = "off"
	nm, _ := m.Update(m.collectCmd()())
	return nm.(Model)
}

func endedModel(a *core.App) Model {
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	return m
}

func hasJob(m Model, n int) bool { _, ok := m.jobs.Get(n); return ok }

// TestEndedPRClearsLeftovers: records from before this watch started, whose PRs are in no
// state file, go on the first collect in every waiting or ended state, merged or closed,
// and the status line says which, why, and that a question went.
func TestEndedPRClearsLeftovers(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	w := newGHWorld(t)
	s := a.LoadJobs()
	states := []core.JobState{core.JobNeedsInput, core.JobReadyReview, core.JobFailed, core.JobCancelled, core.JobRetried}
	n := 100
	for _, end := range []string{"MERGED", "CLOSED"} {
		for _, st := range states {
			n++
			s.Put(core.Job{Number: n, Kind: "feedback", State: st, Question: "which one?"})
			w.state(n, end)
		}
	}
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.StatusFilePath(101), []byte(`{"status":"needs_input","question":"which one?"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m := collect(endedModel(a))

	if left := a.LoadJobs(); len(left.Jobs) != 0 || len(left.Cleared) != 0 {
		t.Errorf("left in jobs.json: jobs %+v, memos %+v", left.Jobs, left.Cleared)
	}
	if _, err := os.Stat(a.StatusFilePath(101)); !os.IsNotExist(err) {
		t.Errorf("the status file must go too: %v", err)
	}
	for _, want := range []string{
		"cleared #101: PR merged (job was: needs input, its question is dropped)",
		"cleared #103: PR merged (job was: failed)",
		"cleared #107: PR closed (job was: ready review)",
	} {
		if !strings.Contains(m.transientMsg, want) {
			t.Errorf("status line lacks %q: %q", want, m.transientMsg)
		}
	}
}

// TestNotEndedPRKeepsJob: a job stays while its PR is listed, or is unlisted but open, or
// cannot be looked up, or the gather failed; and those answers are not asked for again on
// the next collect.
func TestNotEndedPRKeepsJob(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	w := newGHWorld(t)
	m := endedModel(a)
	for n, kind := range map[int]string{1: "feedback", 2: "review", 3: "rebase"} {
		m.jobs.Put(core.Job{Number: n, Kind: kind, State: core.JobNeedsInput})
	}
	w.list(1)
	w.state(2, "OPEN") // an OTHERS PR the searches missed; #3's lookup fails
	m = collect(collect(m))
	for n := 1; n <= 3; n++ {
		if !hasJob(m, n) {
			t.Errorf("#%d was cleared without GitHub saying it ended", n)
		}
	}
	if w.lookups(1) != 0 || w.lookups(2) != 1 || w.lookups(3) != 1 {
		t.Errorf("lookups #1 %d, #2 %d, #3 %d; want 0, 1, 1", w.lookups(1), w.lookups(2), w.lookups(3))
	}

	// The gather fails: nothing is looked up or cleared.
	w.state(1, "MERGED")
	w.write("facts", "not json")
	m = collect(m)
	if !hasJob(m, 1) || w.lookups(1) != 0 {
		t.Errorf("a failed gather cleared or looked up #1 (%d lookups)", w.lookups(1))
	}
	w.list()
	if m = collect(m); hasJob(m, 1) {
		t.Error("once the gather works #1 is cleared")
	}
}

// TestEndedPRWaitsForWorkingSession: a queued / running / pushing job with a live session
// is left alone; once it waits for the user it is cleared and its session closed. The
// merged answer is not asked for twice meanwhile. One with no session is cleared at once.
func TestEndedPRWaitsForWorkingSession(t *testing.T) {
	for _, st := range []core.JobState{core.JobQueued, core.JobRunning, core.JobPushing} {
		t.Run(string(st), func(t *testing.T) {
			a, _ := seedMuxApp(t, "sleep 30")
			w := newGHWorld(t)
			w.state(37, "MERGED")
			w.state(38, "MERGED")
			w.state(39, "MERGED")
			m := endedModel(a)
			defer addMuxJob(t, &m, 37, st).close()
			m.jobs.Put(core.Job{Number: 38, Kind: "ci", State: st})
			m.jobs.Put(core.Job{Number: 39, Kind: "ci", State: st}) // claude is away: about to be launched again
			m.launches[39] = launchRecord{waiting: true}

			m = collect(collect(m))
			if !hasJob(m, 37) || len(m.muxSessions) != 1 || !hasJob(m, 39) {
				t.Fatal("a working session was cleared")
			}
			if hasJob(m, 38) {
				t.Error("a job whose session is gone must be cleared")
			}
			if w.lookups(37) != 1 {
				t.Errorf("%d lookups of a merged PR", w.lookups(37))
			}

			j, _ := m.jobs.Get(37)
			j.State = core.JobReadyReview
			m.jobs.Put(j)
			(&m).sweepArtifacts() // the next second's sweep, no collect needed
			if hasJob(m, 37) || len(m.muxSessions) != 0 {
				t.Error("once it waits, the job and its session must go")
			}
			if m.muxSel != 0 {
				t.Errorf("selection %d", m.muxSel)
			}
		})
	}
}

// TestEndedPRKeepsTypedIntoSession: the session the user is typing into stays until they
// leave it.
func TestEndedPRKeepsTypedIntoSession(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	w := newGHWorld(t)
	w.state(37, "CLOSED")
	m := endedModel(a)
	defer addMuxJob(t, &m, 37, core.JobNeedsInput).close()
	m.activeTab, m.muxTermFocus = tabJobs, true
	m.setPrimary(0)
	if m = collect(m); !hasJob(m, 37) || len(m.muxSessions) != 1 {
		t.Fatal("the session being typed into was closed")
	}
	m.muxTermFocus = false
	(&m).sweepArtifacts()
	if hasJob(m, 37) || len(m.muxSessions) != 0 {
		t.Error("it must go once the user leaves the terminal")
	}
}

// TestEndedPRReopened: a closed PR that is reopened while its session works keeps its job;
// a merely cleared one leaves nothing that would hold off a new job.
func TestEndedPRReopened(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	w := newGHWorld(t)
	w.state(37, "CLOSED")
	m := endedModel(a)
	defer addMuxJob(t, &m, 37, core.JobRunning).close()
	m = collect(m)
	w.list(37) // reopened
	m = collect(m)
	j, _ := m.jobs.Get(37)
	j.State = core.JobNeedsInput
	m.jobs.Put(j)
	(&m).sweepArtifacts()
	if !hasJob(m, 37) {
		t.Fatal("cleared on an answer from before the PR was reopened")
	}

	w.list() // closed again: cleared this time, then reopened
	if m = collect(m); hasJob(m, 37) {
		t.Fatal("not cleared")
	}
	w.list(37)
	m = collect(m)
	m.app.AutoFix, m.app.MaxJobs = "confirm", 2
	m.cached.DirtySelf = []int{37}
	(&m).dispatchJobs()
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if !hasJob(m, 37) {
		t.Error("the reopened PR must get a new job at once")
	}
}

// TestEndedPRRexCloseFailure: a waiting job's Rex tab is closed; one that cannot be closed
// goes on RexOrphans, is said last, and is retried.
func TestEndedPRRexCloseFailure(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	w := newGHWorld(t)
	w.state(37, "MERGED")
	m, f, _ := rexModel(t, a)
	dispatchOne(t, &m, 37)
	m = collect(m)
	if !hasJob(m, 37) || len(f.callsTo("block", "close", "block:1")) != 0 {
		t.Fatal("a working Rex session was closed")
	}
	j, _ := m.jobs.Get(37)
	j.State = core.JobNeedsInput
	m.jobs.Put(j)
	f.fail("block_close")

	(&m).sweepArtifacts()

	o := storedOrphans(t, a)
	if hasJob(m, 37) || len(o) != 1 || o[0].RexBlockID != "block:1" || o[0].Error == "" || o[0].Why != "cleared (its PR was merged)" {
		t.Fatalf("job there: %v, orphans %+v", hasJob(m, 37), o)
	}
	if !strings.Contains(m.transientMsg, "could not close #37") {
		t.Errorf("transient %q", m.transientMsg)
	}
	f.unfail("block_close")
	m = collect(m)
	if o := storedOrphans(t, a); len(o) != 0 || len(f.callsTo("block", "close", "block:1")) != 2 {
		t.Errorf("not closed on the retry: %+v", o)
	}
}

// TestEndedPRStalledTicket: a stalled job's outcome goes on its ticket: an ended one is
// kept until it is noted, a waiting one's note says the PR's end cleared it.
func TestEndedPRStalledTicket(t *testing.T) {
	m, f := stalledModel(t)
	m.jobs.Put(core.Job{Number: 5, Kind: "stalled", State: core.JobFailed, Ticket: 11, StallKey: "k", Summary: "no luck"})
	m.jobs.Put(core.Job{Number: 6, Kind: "stalled", State: core.JobNeedsInput, Ticket: 12, StallKey: "k"})
	m.jobPRs = map[int]core.JobPR{5: {State: "MERGED"}, 6: {State: "CLOSED"}}

	(&m).sweepArtifacts()
	if !hasJob(m, 5) || hasJob(m, 6) {
		t.Fatalf("#5 (not noted yet) there: %v, #6 there: %v", hasJob(m, 5), hasJob(m, 6))
	}
	for _, c := range m.stallOutcomeCmds() {
		m.applyStallNote(c().(stallNoteMsg))
	}
	if c := f.comments[11]; len(c) != 1 || !strings.Contains(c[0], "no luck") {
		t.Errorf("#5's note: %v", c)
	}
	if c := f.comments[12]; len(c) != 1 || !strings.Contains(c[0], "cleared because the PR was closed (it was: needs input)") {
		t.Errorf("#6's note: %v", c)
	}
	(&m).sweepArtifacts()
	if hasJob(m, 5) {
		t.Error("#5 must go once it is noted")
	}
	if cmds := m.stallOutcomeCmds(); len(cmds) != 0 {
		t.Errorf("noted twice: %d", len(cmds))
	}
	if len(m.jobs.Cleared) != 0 {
		t.Errorf("a memo would hold off a reopened PR: %+v", m.jobs.Cleared)
	}
}

// TestEndedPRAndCheckedOffTogether: one sweep that clears both kinds says both.
func TestEndedPRAndCheckedOffTogether(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	m := endedModel(a)
	m.jobs.Put(core.Job{Number: 1, Kind: "ci", State: core.JobPushed})
	m.jobs.Put(core.Job{Number: 2, Kind: "ci", State: core.JobFailed})
	m.jobPRs = map[int]core.JobPR{2: {State: "MERGED"}}
	(&m).sweepArtifacts()
	if hasJob(m, 1) || hasJob(m, 2) || m.transientMsg != "auto-cleared checked-off #1 · cleared #2: PR merged (job was: failed)" {
		t.Errorf("transient %q", m.transientMsg)
	}
}
