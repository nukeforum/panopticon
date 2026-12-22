package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// tuiStallStore is an in-memory core.StallTicketStore: open tickets by id, each with its
// PR's title, assignee and the comments made on it.
type tuiStallStore struct {
	tickets  []core.StallTicket
	comments map[int64][]string
	failList error
	failNote error
}

func (f *tuiStallStore) Service() string { return "prstall" }
func (f *tuiStallStore) Tickets() ([]core.StallTicket, error) {
	if f.failList != nil {
		return nil, f.failList
	}
	return append([]core.StallTicket(nil), f.tickets...), nil
}
func (f *tuiStallStore) File(core.NewStallTicket) (int64, error) { return 0, errors.New("unused") }
func (f *tuiStallStore) Label(int64, []string) error             { return errors.New("unused") }
func (f *tuiStallStore) Close(int64, string) error               { return errors.New("unused") }
func (f *tuiStallStore) Announce(string, string) error           { return errors.New("unused") }
func (f *tuiStallStore) Comment(id int64, text string) error {
	if f.failNote != nil {
		return f.failNote
	}
	if f.comments == nil {
		f.comments = map[int64][]string{}
	}
	f.comments[id] = append(f.comments[id], text)
	return nil
}

// stalledModel is a Model with a fake ticket store holding PR #5's open ticket #11.
func stalledModel(t *testing.T) (Model, *tuiStallStore) {
	t.Helper()
	a, _ := seedMuxApp(t, "sleep 30")
	f := &tuiStallStore{tickets: []core.StallTicket{{ID: 11, Title: "Stalled PR widgets#5: t", Open: true}}}
	a.StallStore = f
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	return m, f
}

// TestStallClaim: the claim comments the PR's ticket and records it on the job; a
// failure shows on the status line and on the job, which runs on; a ticket another agent
// claimed since dispatch stops the job and writes nothing on that ticket.
func TestStallClaim(t *testing.T) {
	m, f := stalledModel(t)
	j := core.Job{Number: 5, Kind: "stalled", State: core.JobRunning, SessionID: "s1"}
	m.jobs.Put(j)
	m.applyStallClaim(m.stallClaimCmd(j)().(stallClaimMsg))
	got, _ := m.jobs.Get(5)
	if got.Ticket != 11 || got.TicketErr != "" || got.State != core.JobRunning || len(f.comments[11]) != 1 ||
		!strings.HasPrefix(f.comments[11][0], core.StallClaimNotePrefix) {
		t.Fatalf("claim: %+v comments %v", got, f.comments)
	}

	// A result for an older session of the PR is ignored.
	m.applyStallClaim(stallClaimMsg{num: 5, session: "old", err: errors.New("x")})
	if got, _ := m.jobs.Get(5); got.TicketErr != "" {
		t.Fatalf("stale claim applied: %+v", got)
	}

	// The claim fails: the job runs on, and says why.
	f.failNote = errors.New("agentbus: exit 1")
	m.transientMsg = ""
	m.applyStallClaim(m.stallClaimCmd(j)().(stallClaimMsg))
	got, _ = m.jobs.Get(5)
	if got.State != core.JobRunning || !strings.Contains(got.TicketErr, "agentbus: exit 1") || !strings.Contains(m.transientMsg, "#5 stall ticket claim") {
		t.Fatalf("failed claim: %+v / %q", got, m.transientMsg)
	}

	// Claimed by another agent: the job stops, its ticket is left alone.
	f.failNote = nil
	f.tickets[0].Assignee = "ticket-worker"
	f.comments = nil
	m.applyStallClaim(m.stallClaimCmd(j)().(stallClaimMsg))
	got, _ = m.jobs.Get(5)
	if got.State != core.JobCancelled || got.Ticket != 0 || !got.TicketNoted || !strings.Contains(got.Summary, "claimed by ticket-worker") ||
		len(f.comments) != 0 || !strings.Contains(m.transientMsg, "stalled job stopped") {
		t.Fatalf("claimed by other: %+v comments %v / %q", got, f.comments, m.transientMsg)
	}
	if cmds := m.stallOutcomeCmds(); len(cmds) != 0 {
		t.Fatalf("an outcome note on another agent's ticket: %d", len(cmds))
	}
}

// TestStallOutcomeNotedOnce: a stalled job that ended gets one outcome note on its
// ticket; a checked-off one is kept until then, and cleared after; x on a job that has
// not ended notes that it was cleared.
func TestStallOutcomeNotedOnce(t *testing.T) {
	m, f := stalledModel(t)
	j := core.Job{Number: 5, Kind: "stalled", State: core.JobNoop, Ticket: 11, StallKey: "k", Summary: "waits on alice",
		WaitingOn: []core.WaitingOn{{Who: "alice", What: "approve"}}}
	m.jobs.Put(j)
	m.sweepArtifacts()
	if _, ok := m.jobs.Get(5); !ok {
		t.Fatal("checked-off stalled job cleared before its outcome was noted")
	}
	cmds := m.stallOutcomeCmds()
	if len(cmds) != 1 {
		t.Fatalf("%d notes", len(cmds))
	}
	m.applyStallNote(cmds[0]().(stallNoteMsg))
	if c := f.comments[11]; len(c) != 1 || !strings.Contains(c[0], core.StallOutcomeNotePrefix) || !strings.Contains(c[0], "alice — approve") {
		t.Fatalf("note %v", f.comments)
	}
	if cmds := m.stallOutcomeCmds(); len(cmds) != 0 {
		t.Fatalf("noted twice: %d", len(cmds))
	}
	m.sweepArtifacts()
	if _, ok := m.jobs.Get(5); ok {
		t.Fatal("noted job not cleared")
	}
	if c, ok := m.jobs.Cleared["5"]; !ok || c.StallKey != "k" {
		t.Fatalf("memo %+v", m.jobs.Cleared)
	}

	// A failed note shows on the status line.
	f.failNote = errors.New("bus down")
	m.jobs.Put(core.Job{Number: 6, Kind: "stalled", State: core.JobFailed, Ticket: 12})
	for _, c := range m.stallOutcomeCmds() {
		m.applyStallNote(c().(stallNoteMsg))
	}
	if !strings.Contains(m.transientMsg, "#6 stall ticket #12: outcome note failed — bus down") {
		t.Fatalf("transient %q", m.transientMsg)
	}

	// x on a waiting job: memo, and a "cleared" note.
	f.failNote = nil
	w := core.Job{Number: 7, Kind: "stalled", State: core.JobNeedsInput, Ticket: 13, StallKey: "k7"}
	m.jobs.Put(w)
	m.clearDetached(w)
	if _, ok := m.jobs.Cleared["7"]; !ok {
		t.Fatal("x left no memo")
	}
	for _, c := range m.stallOutcomeCmds() {
		m.applyStallNote(c().(stallNoteMsg))
	}
	if c := f.comments[13]; len(c) != 1 || !strings.Contains(c[0], "cleared by the user while needs_input") {
		t.Fatalf("x note %v", f.comments)
	}
}

// TestCreateStalledJobSession: a stalled intent's job carries the candidate's key,
// blockers and ticket, puts the playbook in place, and claims the ticket.
func TestCreateStalledJobSession(t *testing.T) {
	m, f := stalledModel(t)
	sc := core.StalledCandidate{Number: 5, Key: "k5", Ticket: 11,
		Blockers: []core.StallBlocker{{Who: "user", What: "resolve it", Actionable: true}}}
	cmds := m.createJobSession(core.JobIntent{Number: 5, Kind: "stalled", Stalled: sc})
	for _, s := range m.muxSessions {
		defer s.close()
	}
	j, _ := m.jobs.Get(5)
	if j.Kind != "stalled" || j.StallKey != "k5" || j.Ticket != 11 || len(j.Blockers) != 1 || j.State != core.JobRunning {
		t.Fatalf("job %+v", j)
	}
	if _, err := os.Stat(m.app.StalledPlaybookPath()); err != nil {
		t.Fatalf("playbook: %v", err)
	}
	if len(cmds) == 0 {
		t.Fatal("no commands")
	}
	// The last command is the claim.
	msg, ok := cmds[len(cmds)-1]().(stallClaimMsg)
	if !ok || msg.ticket != 11 || msg.err != nil || len(f.comments[11]) != 1 {
		t.Fatalf("claim %+v %v", msg, f.comments)
	}
}

// TestCreateJobSessionPlaybook: a ci job reads a section of the playbook file, so it is put
// in place for one as for a stalled job, and not for the kinds that don't read it. A failed
// write shows on the status line and the job starts anyway.
func TestCreateJobSessionPlaybook(t *testing.T) {
	for _, c := range []struct {
		kind    string
		blocked bool // the playbook can't be written
		want    bool // the file is there afterwards
	}{
		{kind: "ci", want: true},
		{kind: "ci", blocked: true},
		{kind: "rebase"},
		{kind: "feedback"},
		{kind: "review"},
	} {
		t.Run(fmt.Sprintf("%s blocked=%v", c.kind, c.blocked), func(t *testing.T) {
			m, _ := stalledModel(t)
			p := m.app.StalledPlaybookPath()
			if c.blocked { // a file where its folder should be
				if err := os.WriteFile(filepath.Dir(p), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m.createJobSession(core.JobIntent{Number: 5, Kind: c.kind})
			for _, s := range m.muxSessions {
				defer s.close()
			}
			if j, _ := m.jobs.Get(5); j.Kind != c.kind || j.State != core.JobRunning {
				t.Errorf("job %+v", j)
			}
			if _, err := os.Stat(p); (err == nil) != c.want {
				t.Errorf("playbook there = %v, want %v (%v)", err == nil, c.want, err)
			}
			if got := strings.Contains(m.transientMsg, "#5 stalled playbook: "); got != c.blocked {
				t.Errorf("status line %q, want the failed write there = %v", m.transientMsg, c.blocked)
			}
		})
	}
}

// TestJobsTabShowsWaitingOn: the selected stalled job's side-list row lists who the PR
// waits on, at most waitingOnMax and a count of the rest; an unselected row doesn't.
func TestJobsTabShowsWaitingOn(t *testing.T) {
	a, _ := seedMuxApp(t, "")
	a.Color = false
	m := NewModel(a, 0, 600)
	m.width, m.height = 160, 40
	m.activeTab = tabJobs
	m.jobs.Put(core.Job{Number: 8, Kind: "stalled", State: core.JobNoop, WaitingOn: []core.WaitingOn{
		{Who: "alice", What: "approve"}, {Who: "bob", What: "re-review"}, {Who: "user", What: "OK the reply"}, {Who: "carol", What: "answer"}}})
	m.jobs.Put(core.Job{Number: 9, Kind: "stalled", State: core.JobNeedsInput, Question: "post it?",
		WaitingOn: []core.WaitingOn{{Who: "dave", What: "approve"}}})
	m.muxSel = 0 // #8: detached rows are listed by PR number
	side := strings.Join(m.muxSidePanel(80), "\n")
	for _, want := range []string{"↳ alice - approve", "↳ bob - re-review", "↳ user - OK the reply", "↳ +1 more"} {
		if !strings.Contains(side, want) {
			t.Errorf("side panel lacks %q:\n%s", want, side)
		}
	}
	if strings.Contains(side, "carol") || strings.Contains(side, "dave") {
		t.Errorf("shows more than the selected row's first entries:\n%s", side)
	}
}

// TestJobsTabShowsWaitingOnLive: a stalled job with a live session lists it too.
func TestJobsTabShowsWaitingOnLive(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.Color = false
	m := NewModel(a, 0, 600)
	m.width, m.height = 160, 40
	m.activeTab = tabJobs
	addMuxJob(t, &m, 12, core.JobNeedsInput)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	j, _ := m.jobs.Get(12)
	j.Kind, j.WaitingOn = "stalled", []core.WaitingOn{{Who: "alice", What: "approve"}}
	m.jobs.Put(j)
	m.muxSel, m.muxFocused = 0, 0
	if side := strings.Join(m.muxSidePanel(80), "\n"); !strings.Contains(side, "↳ alice - approve") {
		t.Errorf("live row lacks its waiting-on line:\n%s", side)
	}
}
