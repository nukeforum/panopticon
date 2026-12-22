package core

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stalledIntents is EligibleJobs as "<kind>#<n>" strings, in order.
func stalledIntents(a *App, rm RenderModel, s *JobStore, held, leased map[int]bool) []string {
	var out []string
	for _, in := range a.EligibleJobs(rm, s, held, leased, nil, time.Now()) {
		out = append(out, fmt.Sprintf("%s#%d", in.Kind, in.Number))
	}
	return out
}

func stalledApp(t *testing.T, maxJobs int) *App {
	t.Helper()
	a := stubApp(t, "confirm")
	a.MaxJobs = maxJobs
	a.AutoReview = true
	return a
}

// TestEligibleJobsStalled: a stalled candidate dispatches a stalled job, within the
// rules every kind follows (holds, drafts, leases, MaxJobs, one job per PR), after
// rebase, ci and feedback and before review, and not when another agent claimed its ticket.
func TestEligibleJobsStalled(t *testing.T) {
	cand := func(n int) StalledCandidate { return StalledCandidate{Number: n, Key: "k"} }
	cases := []struct {
		name         string
		rm           RenderModel
		store        *JobStore
		held, leased map[int]bool
		maxJobs      int
		want         string
	}{
		{name: "actionable stalled PR", rm: RenderModel{StalledSelf: []StalledCandidate{cand(1)}}, want: "[stalled#1]"},
		{name: "no candidate (not actionable)", rm: RenderModel{}, want: "[]"},
		{name: "held", rm: RenderModel{StalledSelf: []StalledCandidate{cand(1)}}, held: map[int]bool{1: true}, want: "[]"},
		{name: "draft", rm: RenderModel{Table1: []Row{{Number: 1, Draft: true}}, StalledSelf: []StalledCandidate{cand(1)}}, want: "[]"},
		{name: "leased", rm: RenderModel{StalledSelf: []StalledCandidate{cand(1)}}, leased: map[int]bool{1: true}, want: "[]"},
		{name: "MaxJobs", rm: RenderModel{StalledSelf: []StalledCandidate{cand(1), cand(2), cand(3)}}, maxJobs: 2, want: "[stalled#1 stalled#2]"},
		{name: "active job on the PR", rm: RenderModel{StalledSelf: []StalledCandidate{cand(1)}},
			store: &JobStore{Jobs: map[string]Job{"1": {Number: 1, Kind: "feedback", State: JobNeedsInput}}}, want: "[]"},
		{name: "claimed by another agent", rm: RenderModel{StalledSelf: []StalledCandidate{{Number: 1, Key: "k", Ticket: 9, ClaimedBy: "ticket-worker"}}}, want: "[]"},
		{name: "claimed for panopticon", rm: RenderModel{StalledSelf: []StalledCandidate{{Number: 1, Key: "k", Ticket: 9, ClaimedBy: "prstall"}}}, want: "[stalled#1]"},
		{name: "unclaimed ticket", rm: RenderModel{StalledSelf: []StalledCandidate{{Number: 1, Key: "k", Ticket: 9}}}, want: "[stalled#1]"},
		{name: "rebase first on the same PR", rm: RenderModel{DirtySelf: []int{1}, StalledSelf: []StalledCandidate{cand(1)}}, want: "[rebase#1]"},
		{name: "ci first on the same PR", rm: RenderModel{CIFailures: []CIFailure{{Number: 1, Checks: []string{"x"}}}, StalledSelf: []StalledCandidate{cand(1)}}, want: "[ci#1]"},
		{name: "feedback first on the same PR", rm: RenderModel{FeedbackSelf: []int{1}, StalledSelf: []StalledCandidate{cand(1)}}, want: "[feedback#1]"},
		{name: "feedback first across PRs", rm: RenderModel{FeedbackSelf: []int{2}, StalledSelf: []StalledCandidate{cand(1)}}, maxJobs: 1, want: "[feedback#2]"},
		{name: "rebase first across PRs", rm: RenderModel{DirtySelf: []int{2}, StalledSelf: []StalledCandidate{cand(1)}}, maxJobs: 1, want: "[rebase#2]"},
		{name: "stalled before review", rm: RenderModel{ReviewOthers: []ReviewCandidate{{Number: 3}}, StalledSelf: []StalledCandidate{cand(1)}}, maxJobs: 1, want: "[stalled#1]"},
		{name: "both, room for both", rm: RenderModel{ReviewOthers: []ReviewCandidate{{Number: 3}}, FeedbackSelf: []int{2}, StalledSelf: []StalledCandidate{cand(1)}}, maxJobs: 3,
			want: "[feedback#2 stalled#1 review#3]"},
	}
	for _, c := range cases {
		if c.maxJobs == 0 {
			c.maxJobs = 5
		}
		if c.store == nil {
			c.store = &JobStore{Jobs: map[string]Job{}}
		}
		a := stalledApp(t, c.maxJobs)
		if got := fmt.Sprint(stalledIntents(a, c.rm, c.store, c.held, c.leased)); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// The intent carries the candidate (key, blockers, ticket) for the job.
	a := stalledApp(t, 2)
	sc := StalledCandidate{Number: 4, Key: "k4", Ticket: 7, Blockers: []StallBlocker{{Who: "user", What: "x", Actionable: true}}}
	in := a.EligibleJobs(RenderModel{StalledSelf: []StalledCandidate{sc}}, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, time.Now())
	if len(in) != 1 || in[0].Stalled.Key != "k4" || in[0].Stalled.Ticket != 7 || len(in[0].Stalled.Blockers) != 1 {
		t.Fatalf("intent %+v", in)
	}
	// AutoFix off: nothing.
	a.AutoFix = "off"
	if got := stalledIntents(a, RenderModel{StalledSelf: []StalledCandidate{sc}}, &JobStore{Jobs: map[string]Job{}}, nil, nil); len(got) != 0 {
		t.Fatalf("autofix off dispatched %v", got)
	}
}

// stallEntry is a stalled PR #n with the given blockers.
func stallEntry(n int, stalled bool, bs ...StallBlocker) StallEntry {
	return StallEntry{PR: StallPR{Number: n, HeadOID: "h"}, Verdict: StallVerdict{Stalled: stalled, Blockers: bs}}
}

// TestStalledCandidates: only stalled PRs with an actionable blocker are candidates, a
// draft-only list among them; each carries its open ticket and its claimant.
func TestStalledCandidates(t *testing.T) {
	a := stubApp(t, "confirm")
	actionable := StallBlocker{Who: "user", What: "resolve", Actionable: true}
	draft := StallBlocker{Who: "user", What: "reply (draft)", Actionable: true, Draft: true}
	people := StallBlocker{Who: "alice", What: "approve"}
	entries := []StallEntry{
		stallEntry(1, true, actionable, people),
		stallEntry(2, true, people),
		stallEntry(3, true, draft),
		stallEntry(4, false, actionable),
	}
	got := a.StalledCandidates(entries)
	if len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 || got[0].Key == "" || len(got[0].Blockers) != 2 {
		t.Fatalf("candidates %+v", got)
	}
	if got[0].Ticket != 0 || got[0].TicketErr != "" {
		t.Fatalf("no store: no ticket, no error: %+v", got[0])
	}

	now := time.Now()
	f := &fakeStallStore{now: &now}
	a.StallStore = f
	for _, n := range []int{1, 3} {
		if _, err := f.File(NewStallTicket{Kind: "review", Component: StallComponent, Body: fmt.Sprintf("Stalled PR widgets#%d: t\nbody", n)}); err != nil {
			t.Fatal(err)
		}
	}
	f.tickets[1].Assignee = "ticket-worker"
	got = a.StalledCandidates(entries)
	if got[0].Ticket != 1 || got[0].ClaimedBy != "" || got[0].ClaimedByOther() {
		t.Fatalf("#1: %+v", got[0])
	}
	if got[1].Ticket != 2 || got[1].ClaimedBy != "ticket-worker" || !got[1].ClaimedByOther() {
		t.Fatalf("#3: %+v", got[1])
	}
	// The claimed one gets no job; the other does.
	if in := stalledIntents(stalledApp(t, 5), RenderModel{StalledSelf: got}, &JobStore{Jobs: map[string]Job{}}, nil, nil); fmt.Sprint(in) != "[stalled#1]" {
		t.Fatalf("dispatched %v", in)
	}
	// A failed read is on each candidate, which still dispatches.
	f.failList = errors.New("agentbus down")
	got = a.StalledCandidates(entries)
	if got[0].TicketErr != "agentbus down" || got[0].Ticket != 0 {
		t.Fatalf("read error: %+v", got[0])
	}
	// No candidate: no read.
	f.failList = nil
	if got := a.StalledCandidates([]StallEntry{stallEntry(2, true, people)}); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// keyPR is a stalled PR with one of every event the key reads.
func keyPR() StallPR {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	return StallPR{
		Number: 5, HeadOID: "abc", ReviewDecision: "REVIEW_REQUIRED",
		Reviews:  []StallReview{{Author: "alice", State: "APPROVED", At: t0}},
		Threads:  []StallThread{{LastAuthor: "coderabbitai", LastAt: t0.Add(time.Minute)}},
		Comments: []StallEvent{{Author: "bob", At: t0.Add(2 * time.Minute)}},
	}
}

// TestStallJobKey: every part of the key changes it; what it doesn't read doesn't.
func TestStallJobKey(t *testing.T) {
	base := StallJobKey(keyPR(), "")
	same := keyPR()
	same.Title, same.Prev = "renamed", StallVerdict{Stalled: true}
	same.Checks = []StallCheck{{Name: "scan", Result: "SUCCESS", Done: time.Now()}}
	if StallJobKey(same, "") != base {
		t.Fatalf("unread fields changed the key")
	}
	later := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	parts := map[string]func(*StallPR) string{
		"head": func(p *StallPR) string { p.HeadOID = "def"; return "" },
		"human comment": func(p *StallPR) string {
			p.Comments = append(p.Comments, StallEvent{Author: "carol", At: later})
			return ""
		},
		"bot comment": func(p *StallPR) string {
			p.Comments = append(p.Comments, StallEvent{Author: "coderabbitai", At: later})
			return ""
		},
		"thread reply": func(p *StallPR) string { p.Threads[0].LastAt = later; return "" },
		"review": func(p *StallPR) string {
			p.Reviews = append(p.Reviews, StallReview{Author: "dave", State: "COMMENTED", At: later})
			return ""
		},
		"review state": func(p *StallPR) string {
			p.Reviews[0].State = "CHANGES_REQUESTED"
			return ""
		},
		"review decision": func(p *StallPR) string { p.ReviewDecision = "APPROVED"; return "" },
		"queue":           func(p *StallPR) string { p.InMergeQueue = true; return "" },
		"answered":        func(p *StallPR) string { return "decision-1" },
	}
	for name, change := range parts {
		pr := keyPR()
		ans := change(&pr)
		if k := StallJobKey(pr, ans); k == base {
			t.Errorf("%s: key unchanged (%s)", name, k)
		}
	}
}

// TestStalledMemo: a stalled job, ended or cleared, holds its PR off while the key is
// the one it started under, and only then.
func TestStalledMemo(t *testing.T) {
	a := stalledApp(t, 2)
	base := StallJobKey(keyPR(), "")
	rmFor := func(key string) RenderModel {
		return RenderModel{StalledSelf: []StalledCandidate{{Number: 5, Key: key}}}
	}
	changed := func(f func(*StallPR)) string {
		pr := keyPR()
		f(&pr)
		return StallJobKey(pr, "")
	}
	newKeys := map[string]string{
		"head":     changed(func(p *StallPR) { p.HeadOID = "def" }),
		"activity": changed(func(p *StallPR) { p.Comments[0].At = p.Comments[0].At.Add(time.Hour) }),
		"reviews":  changed(func(p *StallPR) { p.ReviewDecision = "CHANGES_REQUESTED" }),
		"queue":    changed(func(p *StallPR) { p.InMergeQueue = true }),
		"answered": StallJobKey(keyPR(), "d1"),
	}
	stores := map[string]func() *JobStore{
		"cleared noop": func() *JobStore {
			s := &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "stalled", State: JobNoop, StallKey: base}}}
			s.ClearCheckedOff(nil)
			return s
		},
		"cleared pushed": func() *JobStore {
			s := &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "stalled", State: JobPushed, StallKey: base}}}
			s.ClearCheckedOff(nil)
			return s
		},
		"failed in the store": func() *JobStore {
			return &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "stalled", State: JobFailed, StallKey: base, UpdatedAt: "2000-01-01T00:00:00Z"}}}
		},
		"dropped with x while waiting": func() *JobStore {
			s := &JobStore{Jobs: map[string]Job{}}
			s.Drop(Job{Number: 5, Kind: "stalled", State: JobNeedsInput, StallKey: base})
			return s
		},
		"cleared with X": func() *JobStore {
			s := &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "stalled", State: JobCancelled, StallKey: base}}}
			if n := s.ClearTerminalJobs(); n != 1 {
				t.Fatalf("X cleared %d", n)
			}
			return s
		},
	}
	for sname, mk := range stores {
		if got := stalledIntents(a, rmFor(base), mk(), nil, nil); len(got) != 0 {
			t.Errorf("%s: unchanged key re-dispatched %v", sname, got)
		}
		for kname, k := range newKeys {
			if got := fmt.Sprint(stalledIntents(a, rmFor(k), mk(), nil, nil)); got != "[stalled#5]" {
				t.Errorf("%s: %s changed, got %s", sname, kname, got)
			}
		}
	}
	// Another kind's memo doesn't hold a stalled job off; Drop leaves none for other kinds.
	s := &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "feedback", State: JobPushed}}}
	s.ClearCheckedOff(nil)
	if got := fmt.Sprint(stalledIntents(a, rmFor(base), s, nil, nil)); got != "[stalled#5]" {
		t.Errorf("feedback memo: %s", got)
	}
	s = &JobStore{Jobs: map[string]Job{"5": {Number: 5, Kind: "rebase", State: JobNeedsInput}}}
	s.Drop(s.Jobs["5"])
	if _, ok := s.Cleared["5"]; ok || len(s.Jobs) != 0 {
		t.Errorf("rebase drop: %+v", s)
	}
}

// fileStallTicket files PR n's ticket in f and returns its id.
func fileStallTicket(t *testing.T, f *fakeStallStore, n int) int64 {
	t.Helper()
	id, err := f.File(NewStallTicket{Kind: "review", Component: StallComponent, Body: fmt.Sprintf("Stalled PR widgets#%d: t\nbody", n)})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestClaimStallTicket: the claim comments on the PR's open ticket; a ticket another
// agent claimed is not touched and stops the job; none, or no store, is no claim.
func TestClaimStallTicket(t *testing.T) {
	a := stubApp(t, "confirm")
	j := Job{Number: 5, Kind: "stalled", SessionID: "sess-1"}
	if id, err := a.ClaimStallTicket(j); id != 0 || err != nil {
		t.Fatalf("no store: %d %v", id, err)
	}
	now := time.Now()
	f := &fakeStallStore{now: &now}
	a.StallStore = f
	if id, err := a.ClaimStallTicket(j); id != 0 || err != nil || f.writes != 0 {
		t.Fatalf("no ticket: %d %v writes %d", id, err, f.writes)
	}
	fileStallTicket(t, f, 4)
	id := fileStallTicket(t, f, 5)
	got, err := a.ClaimStallTicket(j)
	if err != nil || got != id {
		t.Fatalf("claim: %d %v", got, err)
	}
	h := f.tickets[1].History
	if last := h[len(h)-1].Note; !strings.HasPrefix(last, StallClaimNotePrefix) || !strings.Contains(last, "#5") || !strings.Contains(last, "sess-1") {
		t.Fatalf("claim note %q", last)
	}
	if len(f.tickets[0].History) != 1 {
		t.Fatalf("#4's ticket touched: %+v", f.tickets[0].History)
	}
	// Claimed by another agent: no comment, a StallClaimedError.
	f.tickets[1].Assignee = "ticket-worker"
	writes := f.writes
	got, err = a.ClaimStallTicket(j)
	var ce *StallClaimedError
	if !errors.As(err, &ce) || ce.By != "ticket-worker" || ce.Ticket != id || got != id || f.writes != writes {
		t.Fatalf("claimed by other: %d %v writes %d->%d", got, err, writes, f.writes)
	}
	// Claimed under panopticon's own name: claimed again (commented).
	f.tickets[1].Assignee = "panopticon"
	if _, err := a.ClaimStallTicket(j); err != nil || f.writes != writes+1 {
		t.Fatalf("panopticon's claim: %v", err)
	}
	// A closed ticket is not claimed; a failed read is an error.
	f.tickets[1].Open = false
	if got, err := a.ClaimStallTicket(j); got != 0 || err != nil {
		t.Fatalf("closed: %d %v", got, err)
	}
	f.failList = errors.New("down")
	if _, err := a.ClaimStallTicket(j); err == nil {
		t.Fatal("read error not returned")
	}
}

// TestNoteStallOutcome: the outcome comment names the end state, the summary and each
// waiting-on entry, on the ticket the job claimed; a job without one writes nothing.
func TestNoteStallOutcome(t *testing.T) {
	a := stubApp(t, "confirm")
	now := time.Now()
	f := &fakeStallStore{now: &now}
	a.StallStore = f
	id := fileStallTicket(t, f, 5)
	j := Job{Number: 5, Kind: "stalled", State: JobNoop, Summary: "resolved 2 threads", Ticket: id,
		WaitingOn: []WaitingOn{{Who: "alice", What: "approve", Since: "2026-12-20"}, {Who: "life360/gt-onboarding-android", What: "clear FUE2", Draft: "Could you clear…"}}}
	if err := a.NoteStallOutcome(j, ""); err != nil {
		t.Fatal(err)
	}
	h := f.tickets[0].History
	note := h[len(h)-1].Note
	for _, want := range []string{StallOutcomeNotePrefix, "noop", "#5", "resolved 2 threads", "alice — approve (since 2026-12-20)",
		"life360/gt-onboarding-android — clear FUE2 [draft: Could you clear…]"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	if err := a.NoteStallOutcome(j, "cleared by the user while needs_input"); err != nil {
		t.Fatal(err)
	}
	if h := f.tickets[0].History; !strings.Contains(h[len(h)-1].Note, "cleared by the user while needs_input") {
		t.Errorf("how not used: %q", h[len(h)-1].Note)
	}
	writes := f.writes
	j.Ticket = 0
	if err := a.NoteStallOutcome(j, ""); err != nil || f.writes != writes {
		t.Fatalf("no ticket wrote: %v", err)
	}
}

// TestEnsureStalledPlaybook: the shipped playbook is written when there is none and
// replaces any unedited shipped copy; a file that is anything else stays as it is.
func TestEnsureStalledPlaybook(t *testing.T) {
	want := shippedPlaybook(defaultStalledPlaybook)
	if !bytes.Contains(want, []byte("When run as a panopticon `stalled` job")) {
		t.Fatal("the embedded playbook isn't the stalled-PR playbook")
	}
	old := shippedPlaybook([]byte("# an older playbook\n"))
	type tc struct {
		name   string
		have   []byte // nil: no file
		stays  bool
		behind bool // StalledPlaybookBehind before the call
	}
	cases := []tc{
		{name: "absent"},
		{name: "current", have: want},
		{name: "older copy", have: old},
		{name: "edited current copy", have: append(bytes.Clone(want), "my edits"...), stays: true},
		{name: "edited older copy", have: append(bytes.Clone(old), "my edits"...), stays: true, behind: true},
		{name: "the user's own", have: []byte("my playbook"), stays: true, behind: true},
		{name: "empty", have: []byte{}, stays: true, behind: true},
	}
	// The versions shipped before copies had a header, as they were written.
	for _, c := range []string{"35fa503", "57786d1", "392cd3c"} {
		b, err := os.ReadFile(filepath.Join("testdata", "playbooks", "stalled-"+c+".md"))
		if err != nil {
			t.Fatal(err)
		}
		cases = append(cases, tc{name: c, have: b},
			tc{name: c + " edited", have: append(bytes.Clone(b), '\n'), stays: true, behind: true})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := stubApp(t, "confirm")
			p := a.StalledPlaybookPath()
			if c.have != nil {
				writePlaybook(t, p, c.have)
			}
			if behind, err := a.StalledPlaybookBehind(); err != nil || behind != c.behind {
				t.Errorf("behind %v, want %v (err %v)", behind, c.behind, err)
			}
			for range 2 { // the second call finds what the first left
				if err := a.EnsureStalledPlaybook(); err != nil {
					t.Fatal(err)
				}
				exp := want
				if c.stays {
					exp = c.have
				}
				if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, exp) {
					t.Fatalf("got %d bytes, want %d (err %v)", len(got), len(exp), err)
				}
			}
			if left, _ := os.ReadDir(filepath.Dir(p)); len(left) != 1 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func writePlaybook(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureStalledPlaybookErrors: a file that can't be read, or an old copy that can't
// be replaced, is an error, and the file is still there as it was.
func TestEnsureStalledPlaybookErrors(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file modes")
	}
	old := shippedPlaybook([]byte("# an older playbook\n"))
	for _, c := range []struct {
		name string
		lock func(p string) (path string, mode os.FileMode)
	}{
		{"unreadable file", func(p string) (string, os.FileMode) { return p, 0 }},
		{"unwritable folder", func(p string) (string, os.FileMode) { return filepath.Dir(p), 0o555 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := stubApp(t, "confirm")
			p := a.StalledPlaybookPath()
			writePlaybook(t, p, old)
			locked, mode := c.lock(p)
			if err := os.Chmod(locked, mode); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(locked, 0o755)
			if err := a.EnsureStalledPlaybook(); !errors.Is(err, os.ErrPermission) {
				t.Errorf("err %v, want a permission error", err)
			}
			if err := os.Chmod(locked, 0o755); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, old) {
				t.Errorf("file changed: %q (err %v)", got, err)
			}
		})
	}
}

// TestEnsureStalledPlaybookKeepsSymlink: a symlink is the user's arrangement, even to an
// old shipped copy: neither it nor its target changes.
func TestEnsureStalledPlaybookKeepsSymlink(t *testing.T) {
	a := stubApp(t, "confirm")
	p := a.StalledPlaybookPath()
	target := filepath.Join(t.TempDir(), "mine.md")
	old := shippedPlaybook([]byte("# an older playbook\n"))
	writePlaybook(t, target, old)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureStalledPlaybook(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(p); err != nil || got != target {
		t.Errorf("link %q, err %v", got, err)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, old) {
		t.Errorf("target changed: %q", got)
	}
}

// TestJobsListPlaybookBehind: `panopticon jobs` names an edited playbook that isn't based
// on the shipped version, and says nothing about an up-to-date one.
func TestJobsListPlaybookBehind(t *testing.T) {
	a := newTestApp(t.TempDir())
	list := func() string {
		var out bytes.Buffer
		a.Out = &out
		if code := a.RunJobsList(nil); code != 0 {
			t.Fatalf("exit %d", code)
		}
		return out.String()
	}
	if got := list(); strings.Contains(got, "playbook") {
		t.Errorf("no file: %s", got)
	}
	if err := a.EnsureStalledPlaybook(); err != nil {
		t.Fatal(err)
	}
	if got := list(); strings.Contains(got, "playbook") {
		t.Errorf("current: %s", got)
	}
	writePlaybook(t, a.StalledPlaybookPath(), []byte("my playbook"))
	if got := list(); !strings.Contains(got, "not based on the shipped version: "+a.StalledPlaybookPath()) ||
		!strings.Contains(got, "the next stalled or ci job writes the shipped one") {
		t.Errorf("behind: %s", got)
	}
}

// TestStalledSeedAndContract: the seed names the task and lists stage 1's blockers; the
// contract names the playbook file, agentbus rules, the bot-round limits and the push
// protocol, hold and unhold included.
func TestStalledSeedAndContract(t *testing.T) {
	a := stubApp(t, "confirm")
	since := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	j := Job{Number: 42, Kind: "stalled", Branch: "feat/x", Base: "develop", Blockers: []StallBlocker{
		{Who: "user", What: "verify the fix at the head and resolve coderabbitai's thread on A.kt", Since: since, Actionable: true, Thread: "T1"},
		{Who: "user", What: "verify the fix at the head and resolve coderabbitai's thread on A.kt", Since: since, Actionable: true, Thread: "T2"},
		{Who: "user", What: "reply to alice on B.kt (draft for your OK)", Actionable: true, Draft: true},
		{Who: "bob", What: "re-review: changes requested", Since: since},
	}}
	seed := a.SeedFor(j)
	for _, want := range []string{
		"Resolve stalled PR #42", a.PRURL(42),
		"user — verify the fix at the head and resolve coderabbitai's thread on A.kt (x2) — since " + since.Local().Format("2006-01-02 15:04 MST") + " [agent]",
		"user — reply to alice on B.kt (draft for your OK) [agent][draft]",
		"bob — re-review: changes requested — since",
	} {
		if !strings.Contains(seed, want) {
			t.Errorf("seed lacks %q:\n%s", want, seed)
		}
	}
	if strings.Contains(seed, "bob — re-review: changes requested — since "+since.Local().Format("2006-01-02 15:04 MST")+" [agent]") {
		t.Errorf("a people blocker is marked [agent]:\n%s", seed)
	}
	if s := a.SeedFor(Job{Number: 42, Kind: "stalled"}); !strings.Contains(s, "Resolve stalled PR #42") || !strings.Contains(s, "no blockers") {
		t.Errorf("seed without blockers: %s", s)
	}

	c := a.SystemPromptFor(j)
	for _, want := range []string{
		"stalled job on PR #42",
		a.StalledPlaybookPath(),
		"`agentbus rules`",
		"wait up to 1h for its reply", "at most 3 such rounds",
		"`panopticon hold 42` before you make a commit you have not pushed",
		"before you push a fix or resolve a thread when that will resolve the PR's last open thread",
		"never push while the PR is in the merge queue",
		"`git ls-remote origin refs/heads/feat/x` equals your sha",
		`only then reply "Done in <sha>"`,
		"`panopticon unhold 42` only after `git ls-remote` confirms the fix sha is on origin",
		"ATC lease",
		"Never approve a PR, dismiss a review, or re-trigger claude[bot] without the user's OK",
		`"waiting_on": [{"who"`,
		"Do not push a code change until the user tells you to",
		needsInputRule,
	} {
		if !strings.Contains(c, want) {
			t.Errorf("contract lacks %q:\n%s", want, c)
		}
	}
	if strings.Contains(c, "# Stalled-PR resolution") {
		t.Error("the contract embeds the playbook instead of pointing at it")
	}
	// The settings reach the contract; auto mode lets it push.
	a.StallBotWait, a.StallBotRounds, a.AutoFix = 30*time.Minute, 5, "auto"
	c = a.SystemPromptFor(j)
	if !strings.Contains(c, "wait up to 30m for its reply") || !strings.Contains(c, "at most 5 such rounds") ||
		!strings.Contains(c, "You may push the head branch once a fix is ready") {
		t.Errorf("settings not in the contract:\n%s", c)
	}
}

// TestStalledDescriptionPermission: the contract allows description corrections without an
// OK in both modes that start jobs, with their limits, and keeps posts to people behind
// the user's OK; the shipped playbook lists them as pre-approved in section 5. The other
// kinds' contracts say nothing of it.
func TestStalledDescriptionPermission(t *testing.T) {
	for _, mode := range []string{"confirm", "auto"} {
		c := stubApp(t, mode).SystemPromptFor(Job{Number: 42, Kind: "stalled", Branch: "feat/x"})
		for _, want := range []string{
			"You may correct the PR's description without asking",
			"only on the user's own PRs",
			"change only the part that is outdated, wrong or missing and keep the rest",
			"re-read the live description right before you write it",
			"add no @mention, team ask or request to anyone",
			"say in your summary what you changed",
			"Anything addressed to a person needs the user's OK of its exact text first",
		} {
			if !strings.Contains(c, want) {
				t.Errorf("%s: contract lacks %q", mode, want)
			}
		}
		if c := stubApp(t, mode).SystemPromptFor(Job{Number: 42, Kind: "ci"}); strings.Contains(c, "description without asking") {
			t.Errorf("%s: the ci contract has the stalled job's permission", mode)
		}
	}

	_, after, ok := strings.Cut(string(defaultStalledPlaybook), "The rest is pre-approved:\n")
	if !ok {
		t.Fatal("the playbook has no pre-approved list")
	}
	list, _, _ := strings.Cut(after, "\n- ") // up to the next top-level bullet
	for _, want := range []string{
		"parts of the PR description (section 2)",
		"Only on the user's own PRs",
		"Re-read the live body right before you write it",
		"Add no @mentions, team asks or requests to people",
		"Say in the summary what you changed",
	} {
		if !strings.Contains(list, want) {
			t.Errorf("the playbook's pre-approved list lacks %q:\n%s", want, list)
		}
	}
}

// TestStallBotConfig: config.json's stallBotWait and stallBotRounds, defaulted, and an
// unusable value refused.
func TestStallBotConfig(t *testing.T) {
	cases := []struct {
		c      Config
		wait   time.Duration
		rounds int
		bad    bool
	}{
		{Config{}, time.Hour, 3, false},
		{Config{StallBotWait: "45m", StallBotRounds: 2}, 45 * time.Minute, 2, false},
		{Config{StallBotWait: "soon"}, time.Hour, 3, true},
		{Config{StallBotWait: "-1h"}, time.Hour, 3, true},
		{Config{StallBotRounds: -1}, time.Hour, 3, true},
	}
	for _, c := range cases {
		w, r, err := stallBotConfig(c.c)
		if w != c.wait || r != c.rounds || (err != nil) != c.bad {
			t.Errorf("%+v: %v %d %v", c.c, w, r, err)
		}
	}
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	if err := os.WriteFile(dir+"/config.json", []byte(`{"intervalSeconds":600,"repo":"a/b","stallBotWait":"20m","stallBotRounds":4}`), 0o644); err != nil {
		t.Fatal(err)
	}
	a := NewApp(false, false)
	if a.StallBotWait != 20*time.Minute || a.StallBotRounds != 4 || a.ConfigErr != nil {
		t.Fatalf("NewApp: %v %d %v", a.StallBotWait, a.StallBotRounds, a.ConfigErr)
	}
	if err := os.WriteFile(dir+"/config.json", []byte(`{"intervalSeconds":600,"repo":"a/b","stallBotWait":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if a := NewApp(false, false); a.ConfigErr == nil {
		t.Fatal("bad stallBotWait accepted")
	}
}

// TestWaitingOnRoundTrip: the status file's waiting_on lands on the job, survives
// jobs.json, is replaced by the next report, and `panopticon jobs` lists it.
func TestWaitingOnRoundTrip(t *testing.T) {
	a := stubApp(t, "confirm")
	j := Job{Number: 6, Kind: "stalled", State: JobRunning}
	status := `{"status":"nothing_to_do","summary":"only people can move it","waiting_on":[` +
		`{"who":"alice","what":"approve","since":"2026-12-20T10:00:00Z"},{"who":"user","what":"OK the reply","draft":"Thanks, done"}]}`
	if err := os.WriteFile(a.StatusFilePath(6), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
	nj, changed := a.ApplyReportedStatus(j)
	want := []WaitingOn{{Who: "alice", What: "approve", Since: "2026-12-20T10:00:00Z"}, {Who: "user", What: "OK the reply", Draft: "Thanks, done"}}
	if !changed || nj.State != JobNoop || fmt.Sprint(nj.WaitingOn) != fmt.Sprint(want) {
		t.Fatalf("applied %+v changed=%v", nj, changed)
	}
	if _, again := a.ApplyReportedStatus(nj); again {
		t.Fatal("the same report applied twice counts as a change")
	}
	s := a.LoadJobs()
	s.Put(nj)
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	back, _ := a.LoadJobs().Get(6)
	if fmt.Sprint(back.WaitingOn) != fmt.Sprint(want) {
		t.Fatalf("jobs.json lost waiting_on: %+v", back.WaitingOn)
	}
	var out bytes.Buffer
	a.Out = &out
	if a.RunJobsList(nil) != 0 || !strings.Contains(out.String(), "waiting on alice — approve (since 2026-12-20T10:00:00Z)") ||
		!strings.Contains(out.String(), "waiting on user — OK the reply [draft: Thanks, done]") || !strings.Contains(out.String(), "✅ nothing to do") {
		t.Fatalf("jobs list:\n%s", out.String())
	}
	// A later report without the list clears it.
	if err := os.WriteFile(a.StatusFilePath(6), []byte(`{"status":"needs_input","question":"post it?"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if nj, _ = a.ApplyReportedStatus(back); nj.WaitingOn != nil || nj.State != JobNeedsInput {
		t.Fatalf("replaced: %+v", nj)
	}
}

// TestStalledJobGlyphAndRowStatus: a stalled job has its own glyph; a candidate with no
// job shows ⏳ stall job pending, and nothing of its own when panopticon won't start one.
func TestStalledJobGlyphAndRowStatus(t *testing.T) {
	if g := JobGlyph(Job{Kind: "stalled", State: JobRunning}); g != "🧭 resolving stall" {
		t.Errorf("running glyph %q", g)
	}
	if g := JobGlyph(Job{Kind: "stalled", State: JobReadyReview}); g != "📄 stall work ready to review" {
		t.Errorf("ready glyph %q", g)
	}
	a := stalledApp(t, 2)
	rm := RenderModel{Table1: []Row{{Number: 1}, {Number: 2}}, StalledSelf: []StalledCandidate{{Number: 1, Key: "k"}, {Number: 2, Key: "k", ClaimedBy: "ticket-worker"}}}
	st := a.RowStatuses(rm, &JobStore{Jobs: map[string]Job{}}, &QueueStore{}, nil, time.Now())
	if st[1].Next != "⏳ stall job pending" || st[2].Next != "" {
		t.Fatalf("row statuses %+v", st)
	}
	if rm.SignalKind(1) != "stalled" {
		t.Fatalf("signal kind %q", rm.SignalKind(1))
	}
}
