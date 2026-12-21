package core

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeStallStore is an in-memory stall ticket store that behaves as agentbus does for a
// service: it files with the body's first line (80 runes) as the title, records history
// events under the service's name ("filed", a comment's text, "resolved: <why>"), keeps
// labels sorted, and refuses to change a ticket the service didn't file or to close a
// closed one. cap > 0 limits the active tickets it holds.
type fakeStallStore struct {
	now      *time.Time
	tickets  []*fakeTicket
	posts    []string
	cap      int
	failList error
	failFile error
	writes   int
}

type fakeTicket struct {
	StallTicket
	filedBy, body, kind, component string
}

const fakeService = "prstall"

func (f *fakeStallStore) Service() string { return fakeService }

func (f *fakeStallStore) Tickets() ([]StallTicket, error) {
	if f.failList != nil {
		return nil, f.failList
	}
	var out []StallTicket
	for _, t := range f.tickets {
		if t.filedBy == fakeService && t.component == StallComponent {
			c := t.StallTicket
			c.History = append([]StallTicketEvent(nil), t.History...)
			c.Labels = append([]string(nil), t.Labels...)
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeStallStore) File(n NewStallTicket) (int64, error) {
	if f.failFile != nil {
		return 0, f.failFile
	}
	if f.cap > 0 {
		active := 0
		for _, t := range f.tickets {
			if t.Open {
				active++
			}
		}
		if active >= f.cap {
			return 0, ErrStallStoreFull
		}
	}
	f.writes++
	title, _, _ := strings.Cut(n.Body, "\n")
	if r := []rune(title); len(r) > 80 {
		title = string(r[:79]) + "…"
	}
	labels := append([]string(nil), n.Labels...)
	sort.Strings(labels)
	t := &fakeTicket{StallTicket: StallTicket{ID: int64(len(f.tickets) + 1), Title: title, Body: n.Body, Open: true, Labels: labels,
		History: []StallTicketEvent{{By: fakeService}}}, filedBy: fakeService, body: n.Body, kind: n.Kind, component: n.Component}
	f.tickets = append(f.tickets, t)
	return t.ID, nil
}

func (f *fakeStallStore) find(id int64) (*fakeTicket, error) {
	for _, t := range f.tickets {
		if t.ID == id {
			if t.filedBy != fakeService {
				return nil, errors.New("a service may only change tickets it filed")
			}
			return t, nil
		}
	}
	return nil, errors.New("no such ticket")
}

func (f *fakeStallStore) Label(id int64, labels []string) error {
	t, err := f.find(id)
	if err != nil {
		return err
	}
	f.writes++
	t.Labels = append([]string(nil), labels...)
	sort.Strings(t.Labels)
	return nil
}

func (f *fakeStallStore) Comment(id int64, text string) error {
	t, err := f.find(id)
	if err != nil {
		return err
	}
	f.writes++
	t.History = append(t.History, StallTicketEvent{By: fakeService, Note: text})
	return nil
}

func (f *fakeStallStore) Close(id int64, resolution string) error {
	t, err := f.find(id)
	if err != nil {
		return err
	}
	if !t.Open {
		return errors.New("already closed")
	}
	f.writes++
	f.close(t, fakeService, resolution)
	return nil
}

func (f *fakeStallStore) close(t *fakeTicket, by, resolution string) {
	t.Open, t.Closed, t.ClosedBy, t.Resolution = false, *f.now, by, resolution
	t.History = append(t.History, StallTicketEvent{By: by, Note: "resolved: " + resolution})
}

func (f *fakeStallStore) Announce(channel, text string) error {
	if channel != StallChannel {
		return errors.New("wrong channel " + channel)
	}
	f.writes++
	f.posts = append(f.posts, text)
	return nil
}

// drainPosts returns and forgets the channel posts so far.
func (f *fakeStallStore) drainPosts() []string {
	p := f.posts
	f.posts = nil
	return p
}

// stallWorld is a fake store, a fake GitHub and a fake clock.
type stallWorld struct {
	t        *testing.T
	now      time.Time
	store    *fakeStallStore
	prs      []StallPR
	states   map[int]string
	stateErr error
	asked    []int
}

func newStallWorld(t *testing.T) *stallWorld {
	w := &stallWorld{t: t, now: stallT0.Add(2 * time.Hour), states: map[int]string{}}
	w.store = &fakeStallStore{now: &w.now}
	return w
}

func (w *stallWorld) run(dry ...bool) (StallSyncReport, error) {
	open := map[int]bool{}
	var entries []StallEntry
	for _, pr := range w.prs {
		open[pr.Number] = true
		entries = append(entries, StallEntry{PR: pr, Verdict: AssessStall(pr, w.now, time.Hour)})
	}
	o := StallSyncOptions{Repo: "life360/android", Stall: time.Hour, DryRun: len(dry) > 0 && dry[0],
		State: func(n int) (string, error) {
			w.asked = append(w.asked, n)
			if w.stateErr != nil {
				return "", w.stateErr
			}
			return w.states[n], nil
		}}
	return SyncStallTickets(w.store, entries, open, o)
}

func (w *stallWorld) mustRun(dry ...bool) StallSyncReport {
	w.t.Helper()
	r, err := w.run(dry...)
	if err != nil {
		w.t.Fatalf("run: %v", err)
	}
	return r
}

func (w *stallWorld) tickets() []*fakeTicket { return w.store.tickets }

func stallKinds(r StallSyncReport) string {
	var ks []string
	for _, a := range r.Actions {
		ks = append(ks, a.Kind)
	}
	return strings.Join(ks, ",")
}

func TestStallFilesOneTicketPerStalledPRAndPostsOnce(t *testing.T) {
	w := newStallWorld(t)
	quiet, busy := greenPR(7), greenPR(8)
	busy.Comments = []StallEvent{{Author: "bob", At: w.now.Add(-time.Minute)}}
	draft := greenPR(9)
	draft.Draft = true
	w.prs = []StallPR{quiet, busy, draft}

	r := w.mustRun()
	if r.Open != 3 || r.Stalled != 1 || stallKinds(r) != "file" || r.Actions[0].PR != 7 || r.Actions[0].Ticket == 0 {
		t.Fatalf("report %+v", r)
	}
	ts := w.tickets()
	if len(ts) != 1 {
		t.Fatalf("tickets %+v", ts)
	}
	tk := ts[0]
	if tk.Title != "Stalled PR android#7: title" || tk.kind != "review" || tk.component != StallComponent ||
		!strings.Contains(tk.body, "https://example/pull/1") ||
		!strings.Contains(tk.body, "green, approved and quiet, but GitHub won't merge it (BLOCKED)") || !strings.Contains(tk.body, "threshold 1h)") ||
		!strings.Contains(tk.body, "Don't approve, merge or dismiss") || !strings.Contains(tk.body, StallTriageDirective) ||
		!strings.Contains(tk.body, "(panopticon's read, a starting point for triage)") ||
		!strings.HasSuffix(tk.body, "Filed by panopticon, which closes this ticket as soon as the PR is no longer stalled, or merges or closes.") ||
		strings.Contains(tk.body, "prstall") {
		t.Fatalf("ticket %+v", tk)
	}
	if p := w.store.drainPosts(); len(p) != 1 || !strings.Contains(p[0], "android#7 (ticket #1)") || !strings.Contains(p[0], "[quiet]: title") {
		t.Fatalf("posts %q", p)
	}

	// Still stalled an hour later (the busy PR still busy): no repeat ticket, comment or post.
	w.now = w.now.Add(time.Hour)
	w.prs[1].Comments = []StallEvent{{Author: "bob", At: w.now.Add(-time.Minute)}}
	if r := w.mustRun(); stallKinds(r) != "" || r.Changed() {
		t.Fatalf("second run acted: %+v", r)
	}
	if len(w.tickets()) != 1 || len(w.tickets()[0].History) != 1 || len(w.store.drainPosts()) != 0 {
		t.Fatal("second run repeated itself")
	}
}

func TestStallNoLongerStalledClosesTheTicketAndANewStallFilesANewOne(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.mustRun()
	w.store.drainPosts()

	// Activity resumes: the ticket closes as resolved at once, with no post, and stays
	// closed while the PR stays active.
	w.prs[0].Comments = []StallEvent{{Author: "bob", At: w.now}}
	for i := 0; i < 2; i++ {
		r := w.mustRun()
		if want := map[int]string{0: "resumed", 1: ""}[i]; stallKinds(r) != want {
			t.Fatalf("run %d: %q, want %q", i, stallKinds(r), want)
		}
	}
	tk := w.tickets()[0]
	if tk.Open || tk.ClosedBy != fakeService || !strings.HasPrefix(tk.Resolution, "no longer stalled: active <1m ago") {
		t.Fatalf("open %v by %s, resolution %q", tk.Open, tk.ClosedBy, tk.Resolution)
	}
	if p := w.store.drainPosts(); len(p) != 0 {
		t.Fatalf("closing posted %q", p)
	}

	// Quiet again for an hour: a new spell, so a new ticket (the service's own close
	// doesn't park the PR the way a desk close does).
	w.now = w.now.Add(61 * time.Minute)
	if r := w.mustRun(); stallKinds(r) != "file" {
		t.Fatalf("new stall run: %+v", r)
	}
	ts := w.tickets()
	if len(ts) != 2 || !ts[1].Open || stallTicketPR(ts[1].StallTicket, "life360/android") != 7 {
		t.Fatalf("tickets %+v", ts)
	}
	if r := w.mustRun(); stallKinds(r) != "" {
		t.Fatalf("filing repeated: %+v", r)
	}
}

// A ticket the service closed because the PR resumed doesn't block a re-filing even
// when the new stall's clock started before that close: GitHub turned the PR mergeable
// and then blocked again with no activity in between.
func TestStallResumeCloseDoesNotParkTheSameQuietSpell(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.mustRun()
	w.prs[0].MergeState = "CLEAN"
	if r := w.mustRun(); stallKinds(r) != "resumed" {
		t.Fatalf("clean run: %+v", r)
	}
	w.prs[0].MergeState = "BLOCKED"
	w.now = w.now.Add(time.Minute)
	if r := w.mustRun(); stallKinds(r) != "file" || len(w.tickets()) != 2 {
		t.Fatalf("re-block run: %+v", r)
	}
}

func TestStallMergedOrClosedPRClosesOnlyItsOwnTicket(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7), greenPR(8)}
	w.mustRun()
	// A ticket someone else filed with the same title shape must never be touched.
	w.store.tickets = append(w.store.tickets, &fakeTicket{StallTicket: StallTicket{ID: 3, Title: "Stalled PR android#7: by hand", Open: true},
		filedBy: "member", component: StallComponent})
	w.store.drainPosts()

	w.prs = nil
	w.states = map[int]string{7: "MERGED", 8: "CLOSED"}
	r := w.mustRun()
	if stallKinds(r) != "close,close" {
		t.Fatalf("report %+v", r)
	}
	got := map[string]string{}
	for _, tk := range w.tickets() {
		got[tk.Title] = map[bool]string{true: "open", false: "resolved"}[tk.Open] + " " + tk.Resolution
	}
	if got["Stalled PR android#7: title"] != "resolved PR merged" || got["Stalled PR android#8: title"] != "resolved PR closed" {
		t.Fatalf("closes %v", got)
	}
	if !w.tickets()[2].Open {
		t.Fatal("closed a ticket it didn't file")
	}
	if p := w.store.drainPosts(); len(p) != 0 {
		t.Fatalf("closing posted %q", p)
	}
	// A PR that left the list but is still open (say, author changed) is left alone.
	w2 := newStallWorld(t)
	w2.prs = []StallPR{greenPR(7)}
	w2.mustRun()
	w2.prs, w2.states = nil, map[int]string{7: "OPEN"}
	if r := w2.mustRun(); stallKinds(r) != "" || !w2.tickets()[0].Open {
		t.Fatalf("closed an open PR's ticket: %+v", r)
	}
}

func TestStallStoreOrGitHubFailureChangesNothing(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7), greenPR(8)}
	w.mustRun()
	w.store.drainPosts()
	writes := w.store.writes

	w.store.failList = errors.New("agentbus: bus unreadable")
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "bus unreadable") {
		t.Fatalf("err %v", err)
	}
	w.store.failList = nil
	// #8 has resumed (a close would be due) and #7 left the list, but its state lookup
	// fails: the run must stop before writing anything.
	pr8 := greenPR(8)
	pr8.Comments = []StallEvent{{Author: "bob", At: w.now}}
	w.prs = []StallPR{pr8}
	w.stateErr = errors.New("gh: rate limited")
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err %v", err)
	}
	if w.store.writes != writes || len(w.store.drainPosts()) != 0 {
		t.Fatalf("a failed run wrote %d times", w.store.writes-writes)
	}
	for _, tk := range w.tickets() {
		if !tk.Open || len(tk.History) != 1 {
			t.Fatalf("ticket %d changed on a failed run: %+v", tk.ID, tk)
		}
	}
}

func TestStallFilingErrorFailsTheRun(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.store.failFile = errors.New("agentbus: exit 1")
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("err %v", err)
	}
	if len(w.store.drainPosts()) != 0 {
		t.Fatal("posted for a ticket that wasn't filed")
	}
}

func TestStallDryRunWritesNothing(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	r := w.mustRun(true)
	if stallKinds(r) != "file" || r.Actions[0].Ticket != 0 || w.store.writes != 0 || len(w.tickets()) != 0 {
		t.Fatalf("dry run report %+v, %d writes", r, w.store.writes)
	}
	// Dry-running a real change (a merged PR) writes nothing either.
	w.mustRun()
	w.store.drainPosts()
	writes := w.store.writes
	w.prs, w.states = nil, map[int]string{7: "MERGED"}
	if r := w.mustRun(true); stallKinds(r) != "close" {
		t.Fatalf("dry close %+v", r)
	}
	if !w.tickets()[0].Open || w.store.writes != writes {
		t.Fatal("dry run closed a ticket")
	}
}

// No cap: every stalled PR gets a ticket, those held only by scripts and review bots
// first. Each ticket is labelled with its reasons.
func TestStallFilesEveryStalledPRBotHeldFirstWithReasonLabels(t *testing.T) {
	w := newStallWorld(t)
	people, bots := greenPR(1), greenPR(2)
	people.Comments = []StallEvent{{Author: "bob", At: stallT0.Add(20 * time.Minute)}} // the fresher of the two
	people.ReviewDecision = "REVIEW_REQUIRED"
	bots.Reviews = append(bots.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(-time.Hour)})
	w.prs = []StallPR{people, bots}
	r := w.mustRun()
	if stallKinds(r) != "file,file" || r.Actions[0].PR != 2 || r.Actions[1].PR != 1 {
		t.Fatalf("report %+v", r)
	}
	if r.Stalled != 2 || r.Automated != 1 || !strings.Contains(r.Summary(), "2 stalled (1 held only by scripts or bots)") {
		t.Fatalf("summary %q", r.Summary())
	}
	ts := w.tickets()
	if len(ts) != 2 || !strings.Contains(ts[0].body, "Held only by scripts and review bots") ||
		!strings.Contains(ts[0].body, "script report from life360-danger-bot_life360") {
		t.Fatalf("tickets %+v", ts)
	}
	if got := strings.Join(ts[0].Labels, ","); got != "script-report" {
		t.Fatalf("bot-held ticket labels %q", got)
	}
	if got := strings.Join(ts[1].Labels, ","); got != "needs-review" {
		t.Fatalf("person-held ticket labels %q", got)
	}
}

// An unresolved thread a person opened and nobody answered waits on the author, so the
// body must not say nothing waits on a person (android#45097).
func TestStallUnansweredPersonThreadIsNotBotHeld(t *testing.T) {
	w := newStallWorld(t)
	pr := greenPR(1)
	pr.Reviews = append(pr.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(-time.Hour)})
	pr.Threads = []StallThread{{Opener: "alice", LastAuthor: "alice", LastAt: stallT0.Add(-time.Hour)},
		{Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: stallT0.Add(-time.Hour)}}
	w.prs = []StallPR{pr}
	if r := w.mustRun(); r.Automated != 0 {
		t.Fatalf("report %+v", r)
	}
	ts := w.tickets()
	if len(ts) != 1 || strings.Contains(ts[0].body, "Held only by scripts and review bots") ||
		!strings.Contains(ts[0].body, "1 review thread waiting on your reply") ||
		!strings.Contains(ts[0].body, "1 review-bot or script thread waiting on your reply") {
		t.Fatalf("tickets %+v", ts)
	}
	if got := strings.Join(ts[0].Labels, ","); got != "awaiting-reply,awaiting-reply-bot,script-report" {
		t.Fatalf("labels %q", got)
	}
}

// Labels follow the PR: when its reasons change while it stays stalled, the ticket's
// labels change too, with no comment and no post.
func TestStallLabelsFollowTheStallReasons(t *testing.T) {
	w := newStallWorld(t)
	pr := greenPR(7)
	w.prs = []StallPR{pr}
	w.mustRun()
	w.store.drainPosts()
	if got := strings.Join(w.tickets()[0].Labels, ","); got != "quiet" {
		t.Fatalf("labels at filing %q", got)
	}
	history := len(w.tickets()[0].History)
	pr.MergeState, pr.Base = "BEHIND", "feature-base"
	w.prs = []StallPR{pr}
	w.now = w.now.Add(time.Minute)
	if r := w.mustRun(); stallKinds(r) != "label" {
		t.Fatalf("report %+v", r)
	}
	tk := w.tickets()[0]
	if got := strings.Join(tk.Labels, ","); got != "behind-base,stacked" {
		t.Fatalf("labels after the change %q", got)
	}
	if len(tk.History) != history || len(w.store.drainPosts()) != 0 {
		t.Fatalf("a label change made noise: history %d→%d", history, len(tk.History))
	}
	if r := w.mustRun(); stallKinds(r) != "" {
		t.Fatalf("unchanged labels re-set: %+v", r)
	}
}

func TestStallClosedTicketIsNotRefiledForTheSameQuietSpell(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.mustRun()
	w.store.close(w.tickets()[0], "agentbus-support", "waiting on design") // the desk closes it
	w.store.drainPosts()
	w.now = w.now.Add(time.Hour)
	if r := w.mustRun(); stallKinds(r) != "closed-episode" || len(w.tickets()) != 1 || r.Changed() {
		t.Fatalf("re-filed the same spell: %+v", r)
	}
	// New activity, then quiet again: a new spell, so a new ticket.
	w.prs[0].Comments = []StallEvent{{Author: "bob", At: w.now}}
	w.now = w.now.Add(2 * time.Hour)
	if r := w.mustRun(); stallKinds(r) != "file" || len(w.tickets()) != 2 {
		t.Fatalf("new spell: %+v", r)
	}
}

func TestStallTicketPRParsesOnlyOwnRepoTitles(t *testing.T) {
	for title, want := range map[string]int{
		"Stalled PR android#44152: x": 44152, "Stalled PR ios#5: x": 0, "stalled PR android#5: x": 0, "Review PR android#5: x": 0, "": 0,
	} {
		if got := stallTicketPR(StallTicket{Title: title}, "life360/android"); got != want {
			t.Errorf("%q: %d, want %d", title, got, want)
		}
	}
}

func TestStallLongTitlesStayWithinTheBodyCap(t *testing.T) {
	w := newStallWorld(t)
	pr := greenPR(7)
	pr.Title = strings.Repeat("é", 3000)
	w.prs = []StallPR{pr}
	w.mustRun()
	if tk := w.tickets()[0]; len(tk.body) > stallMaxBody || !strings.HasSuffix(tk.body, "…") {
		t.Fatalf("body %d bytes", len(tk.body))
	}
	if p := w.store.drainPosts(); len(p) != 1 || len(p[0]) > stallMaxBody || !strings.HasPrefix(p[0], "stalled PR android#7 (ticket #1), quiet 2h [quiet]: ") {
		t.Fatalf("post %q", p)
	}
}

// Two review bots behind the head are two reasons with one code; the note names the
// code once.
func TestStallCodesListEachCodeOnce(t *testing.T) {
	v := StallVerdict{Reasons: []StallReason{{StallAgentic, "coderabbitai behind"}, {StallScript, "danger"}, {StallAgentic, "claude behind"}}}
	if got, want := strings.Join(StallCodes(v), ", "), "agentic-reviewer, script-report"; got != want {
		t.Fatalf("StallCodes = %q, want %q", got, want)
	}
	if got := StallCodes(StallVerdict{}); len(got) != 0 {
		t.Fatalf("no reasons: %q", got)
	}
	if got := strings.Join(stallLabels(v), ","); got != "agentic-reviewer,script-report" {
		t.Fatalf("labels %q", got)
	}
}

// The triage directive is on every ticket, ahead of the reasons, so a body clipped to
// the cap still carries it.
func TestStallTriageDirectiveSurvivesALongBody(t *testing.T) {
	var reasons []StallReason
	for i := 0; i < 200; i++ {
		reasons = append(reasons, StallReason{StallNeedsReview, strings.Repeat("waiting on someone ", 3)})
	}
	body := StallTicketBody("life360/android", time.Hour,
		StallEntry{StallPR{Number: 9, Title: "t", URL: "https://example/pull/9"}, StallVerdict{Reasons: reasons}})
	if len(body) > stallMaxBody {
		t.Fatalf("body is %d bytes, over the cap", len(body))
	}
	if !strings.HasSuffix(body, "…") {
		t.Fatal("body wasn't clipped; the test proves nothing")
	}
	if !strings.Contains(body, StallTriageDirective) {
		t.Fatal("clipping cut the triage directive")
	}
	if !strings.Contains(StallTriageDirective, "CI failures are never a stall cause") || !strings.Contains(StallTriageDirective, "itemize") ||
		!strings.Contains(StallTriageDirective, "closes this ticket as soon as the PR no longer meets the stalled criteria") ||
		!strings.Contains(StallTriageDirective, "neither are other pipeline issues such as merge conflicts") ||
		!strings.Contains(StallTriageDirective, "Panopticon closes this ticket") || strings.Contains(StallTriageDirective, "prstall") {
		t.Fatalf("directive lost the user's terms: %q", StallTriageDirective)
	}
}

// A ticket whose last note is the pre-2026-12-16 "activity resumed" still counts as
// resumed, so its PR stalling again re-stalls it (a comment and a post, no new ticket).
func TestStallOldResumedNoteStillReStalls(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.mustRun()
	w.store.drainPosts()
	if err := w.store.Comment(w.tickets()[0].ID, "activity resumed: CI not green (PENDING)"); err != nil {
		t.Fatal(err)
	}
	r := w.mustRun()
	if stallKinds(r) != "restall" || len(w.tickets()) != 1 {
		t.Fatalf("old note not taken as resumed: %+v", r)
	}
	tk := w.tickets()[0]
	if n := tk.History[len(tk.History)-1].Note; !strings.HasPrefix(n, "stalled again: quiet for 2h; quiet") {
		t.Fatalf("restall note %q", n)
	}
	if p := w.store.drainPosts(); len(p) != 1 || !strings.HasPrefix(p[0], "stalled again: android#7 (ticket #1): stalled again") {
		t.Fatalf("restall posts %q", p)
	}
	// It is stalled again now, so the next run leaves it be.
	if r := w.mustRun(); stallKinds(r) != "" {
		t.Fatalf("restall repeated: %+v", r)
	}
}

// When the store is full the rest are skipped and counted, and the run still succeeds,
// so later runs file them.
func TestStallFullTicketStoreSkipsTheRestWithoutFailing(t *testing.T) {
	w := newStallWorld(t)
	w.store.cap = 1
	w.prs = []StallPR{greenPR(1), greenPR(2), greenPR(3)}
	r, err := w.run()
	if err != nil {
		t.Fatalf("a full store failed the run: %v", err)
	}
	if stallKinds(r) != "file,full,full" || !strings.Contains(r.Summary(), "not filed (ticket store full) 2") || len(w.tickets()) != 1 {
		t.Fatalf("report %+v / %q", r, r.Summary())
	}
	// Room again: the next run files the rest.
	w.store.cap = 0
	if r := w.mustRun(); stallKinds(r) != "file,file" || len(w.tickets()) != 3 {
		t.Fatalf("after room: %+v", r)
	}
}

// GitHub reports UNKNOWN while it recomputes mergeability (after the base moves, every
// PR at once): that is no verdict, so a stalled ticket is left alone and an unfiled PR
// isn't filed on it.
func TestStallUnknownMergeStateLeavesTicketsAlone(t *testing.T) {
	w := newStallWorld(t)
	w.prs = []StallPR{greenPR(7)}
	w.mustRun()
	writes := w.store.writes
	unknown := greenPR(7)
	unknown.MergeState = "UNKNOWN"
	other := greenPR(8)
	other.MergeState = "UNKNOWN"
	w.prs = []StallPR{unknown, other}
	if r := w.mustRun(); stallKinds(r) != "" {
		t.Fatalf("unknown merge state acted: %+v", r)
	}
	if len(w.tickets()) != 1 || w.store.writes != writes || !w.tickets()[0].Open {
		t.Fatalf("tickets changed: %+v", w.tickets())
	}
	// Once GitHub answers, the verdict follows as usual.
	w.prs = []StallPR{greenPR(7)}
	w.prs[0].MergeState = "CLEAN"
	if r := w.mustRun(); stallKinds(r) != "resumed" {
		t.Fatalf("known state after unknown: %+v", r)
	}
}

// A conflicted PR gets no ticket, and a stalled PR's ticket that then hits a conflict
// is closed as resolved: it no longer meets the stalled criteria.
func TestStallMergeConflictIsNotFiledAndClosesAnOpenTicket(t *testing.T) {
	w := newStallWorld(t)
	dirty := greenPR(8)
	dirty.MergeState = "DIRTY"
	w.prs = []StallPR{greenPR(7), dirty}
	w.mustRun()
	w.store.drainPosts()
	if tk := w.tickets(); len(tk) != 1 || stallTicketPR(tk[0].StallTicket, "life360/android") != 7 {
		t.Fatalf("tickets %+v", tk)
	}
	w.prs[0].MergeState = "DIRTY"
	w.now = w.now.Add(time.Minute)
	if r := w.mustRun(); stallKinds(r) != "resumed" {
		t.Fatalf("report %+v", r)
	}
	tk := w.tickets()[0]
	if tk.Open || !strings.HasPrefix(tk.Resolution, "no longer stalled: merge conflict") {
		t.Fatalf("open %v, resolution %q", tk.Open, tk.Resolution)
	}
	if p := w.store.drainPosts(); len(p) != 0 {
		t.Fatalf("resuming posted %q", p)
	}
}

// The merge queue is a pipeline issue too: a queued PR is not filed, and a stalled
// PR's ticket closes once it is queued.
func TestStallMergeQueueIsNotFiledAndClosesAnOpenTicket(t *testing.T) {
	w := newStallWorld(t)
	queued := greenPR(8)
	queued.InMergeQueue = true
	w.prs = []StallPR{greenPR(7), queued}
	w.mustRun()
	if tk := w.tickets(); len(tk) != 1 || stallTicketPR(tk[0].StallTicket, "life360/android") != 7 {
		t.Fatalf("tickets %+v", tk)
	}
	w.prs[0].InMergeQueue = true
	if r := w.mustRun(); stallKinds(r) != "resumed" || !strings.HasPrefix(w.tickets()[0].Resolution, "no longer stalled: in the merge queue") {
		t.Fatalf("report %+v / %q", r, w.tickets()[0].Resolution)
	}
}

// Nothing open and no tickets: nothing to do, no lookups.
func TestStallEmptyRunDoesNothing(t *testing.T) {
	w := newStallWorld(t)
	r := w.mustRun()
	if stallKinds(r) != "" || r.Open != 0 || len(w.asked) != 0 || w.store.writes != 0 {
		t.Fatalf("empty run %+v", r)
	}
	if got := r.Summary(); got != "0 open, 0 stalled (0 held only by scripts or bots): filed 0, re-stalled 0, resumed 0, closed 0" {
		t.Fatalf("summary %q", got)
	}
}

// AssessStalls judges only SELF facts that carry stall input.
func TestAssessStallsSkipsFactsWithoutStallInput(t *testing.T) {
	in := &StallInput{Author: "me", Rollup: "SUCCESS", ChecksComplete: true}
	facts := Facts{PRs: []PRFact{
		{Number: 1, AuthoredByMe: true, Stall: in},
		{Number: 2, AuthoredByMe: true},             // collect-cmd fact without stall input
		{Number: 3, AuthoredByMe: false, Stall: in}, // OTHERS never
	}}
	got := AssessStalls(facts, nil, stallT0, time.Hour)
	if len(got) != 1 || got[0].PR.Number != 1 || got[0].Verdict.Skip != "no finished checks" {
		t.Fatalf("entries %+v", got)
	}
	if len(AssessStalls(Facts{}, nil, stallT0, time.Hour)) != 0 {
		t.Fatal("no facts, no entries")
	}
}

// AssessStalls hands each PR the previous verdict for its own number only.
func TestAssessStallsPassesEachPRItsOwnPreviousVerdict(t *testing.T) {
	rescan := stallT0.Add(2 * time.Hour)
	now := rescan.Add(10 * time.Minute)
	in := func(pr StallPR) *StallInput {
		return &StallInput{Author: pr.Author, CommittedAt: pr.CommittedAt, Rollup: pr.Rollup, Checks: pr.Checks,
			ChecksComplete: pr.ChecksComplete, Reviews: pr.Reviews}
	}
	pr := greenPR(5)
	pr.Checks = append(pr.Checks, StallCheck{Name: "Cycode: Secrets", Status: "COMPLETED", Result: "SUCCESS", Done: rescan})
	facts := Facts{PRs: []PRFact{{Number: 5, AuthoredByMe: true, RD: pr.ReviewDecision, MS: pr.MergeState, HeadOid: pr.HeadOID, Stall: in(pr)}}}
	green := StallVerdict{HeadOID: pr.HeadOID, CIDone: stallT0}
	if got := AssessStalls(facts, map[int]StallVerdict{6: green}, now, time.Hour); len(got) != 1 || got[0].Verdict.Stalled || !got[0].Verdict.CIDone.Equal(rescan) {
		t.Fatalf("another PR's verdict was used: %+v", got)
	}
	if got := AssessStalls(facts, map[int]StallVerdict{5: green}, now, time.Hour); len(got) != 1 || !got[0].Verdict.Stalled || !got[0].Verdict.CIDone.Equal(stallT0) {
		t.Fatalf("its own verdict was not used: %+v", got)
	}
}

// The ticket body lists the blockers (grouped: who — what, since, threads, review, and
// [agent] / [draft]) after the reasons, and says whether a session can act at all.
func TestStallTicketBodyListsBlockers(t *testing.T) {
	since := time.Date(2026, 12, 21, 17, 53, 0, 0, time.Local)
	v := StallVerdict{Stalled: true, Reasons: []StallReason{{StallAwaitingReplyBot, "2 review-bot or script threads waiting on your reply"}},
		Blockers: []StallBlocker{
			{Class: StallBlockCodeowners, Code: StallAwaitingReplyBot, Who: "life360/gt-subs-android", What: "answer your CODEOWNERS ask (ownership change)", Since: since, Thread: "PRRT_a"},
			{Class: StallBlockCodeowners, Code: StallAwaitingReplyBot, Who: "life360/gt-subs-android", What: "answer your CODEOWNERS ask (ownership change)", Since: since.Add(time.Minute), Thread: "PRRT_b"},
			{Class: StallBlockApprovals, Code: StallNeedsReview, Who: "carol", What: "approve: GitHub still requires approval (1 of 2 counted: alice)"},
		}}
	body := StallTicketBody("life360/android", time.Hour, StallEntry{StallPR{Number: 9, Title: "t", URL: "u"}, v})
	want := "Blockers (all wait on people: nothing for an agent session to do):\n" +
		"- life360/gt-subs-android — answer your CODEOWNERS ask (ownership change) (x2) (since 2026-12-21 17:53 " + since.Format("MST") + "; thread PRRT_a PRRT_b)\n" +
		"- carol — approve: GitHub still requires approval (1 of 2 counted: alice)\n"
	if !strings.Contains(body, want) || strings.Index(body, want) < strings.Index(body, "Why it may be held") {
		t.Fatalf("body lacks the blockers after the reasons, want %q:\n%s", want, body)
	}
	v.Blockers = append(v.Blockers, StallBlocker{Class: StallBlockReviewBot, Who: StallUser, What: "post '@coderabbitai review'", Review: "PRR_cr", Actionable: true},
		StallBlocker{Class: StallBlockNeedsReply, Who: StallUser, What: "reply to alice on B.kt (draft for your OK)", Thread: "PRRT_c", Actionable: true, Draft: true})
	body = StallTicketBody("life360/android", time.Hour, StallEntry{StallPR{Number: 9, Title: "t", URL: "u"}, v})
	for _, w := range []string{"Blockers (an agent session can act on those marked [agent]; [draft] = it drafts a post for the user's OK):\n",
		"- user — post '@coderabbitai review' (review PRR_cr) [agent]\n", "- user — reply to alice on B.kt (draft for your OK) (thread PRRT_c) [agent][draft]\n"} {
		if !strings.Contains(body, w) {
			t.Fatalf("body lacks %q:\n%s", w, body)
		}
	}
	// A verdict without blockers (an old one) gets no section.
	v.Blockers = nil
	if body := StallTicketBody("life360/android", time.Hour, StallEntry{StallPR{Number: 9, Title: "t", URL: "u"}, v}); strings.Contains(body, "Blockers") {
		t.Fatalf("blockers section without blockers:\n%s", body)
	}
}
