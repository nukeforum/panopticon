package core

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Keeping a stall ticket's blockers current, reading people's review-level comments, and
// reusing the second read of a PR nothing happened on.

// syncBlocked runs the ticket upkeep over prs judged at now with their blockers.
func syncBlocked(t *testing.T, store *fakeStallStore, now time.Time, prs ...StallPR) StallSyncReport {
	t.Helper()
	open := map[int]bool{}
	var entries []StallEntry
	for _, pr := range prs {
		open[pr.Number] = true
		entries = append(entries, StallEntry{PR: pr, Verdict: assessBlocked(pr, now, testStallRules)})
	}
	rep, err := SyncStallTickets(store, entries, open, StallSyncOptions{Repo: "life360/android", Stall: time.Hour,
		State: func(int) (string, error) { return "OPEN", nil }})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return rep
}

// comments are the service's comment notes on ticket i (the filing event has none).
func comments(store *fakeStallStore, i int) []string {
	var out []string
	for _, e := range store.tickets[i].History {
		if e.By == fakeService && e.Note != "" && !strings.HasPrefix(e.Note, "resolved: ") {
			out = append(out, e.Note)
		}
	}
	return out
}

// threadPR is a stalled PR with one person's thread waiting on the author.
func threadPR() StallPR {
	pr := approvedPR()
	pr.Number = 7
	pr.Threads = []StallThread{{ID: "T1", Path: "a/B.kt", Opener: "alice", LastAuthor: "alice", LastAt: stallT0.Add(-40 * time.Minute), Voices: []string{"alice"}}}
	return pr
}

// The ticket gets a comment with the new grouped blockers only when their set changes:
// not on the next run, not when only a since moves or a text changes, and once (not
// twice) when a blocker is added or an actionable one waits on someone else.
func TestStallBlockersCommentOnlyOnMaterialChange(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	pr := threadPR()
	if got := stallKinds(syncBlocked(t, store, now, pr)); got != "file" {
		t.Fatalf("first run %q", got)
	}
	if !strings.Contains(store.tickets[0].body, stallKeyPrefix+StallBlockersKey(assessBlocked(pr, now, testStallRules))) {
		t.Fatalf("the filed body has no blockers key:\n%s", store.tickets[0].body)
	}
	if got := stallKinds(syncBlocked(t, store, now.Add(time.Minute), pr)); got != "" {
		t.Fatalf("unchanged, yet %q", got)
	}

	// Since-only drift: the thread's last comment is older; the stall clock is the same.
	drift := pr
	drift.Threads = append([]StallThread(nil), pr.Threads...)
	drift.Threads[0].LastAt = stallT0.Add(-50 * time.Minute)
	drift.Threads[0].Path = "a/Renamed.kt" // the text names the file: text-only drift too
	if a, b := assessBlocked(pr, now, testStallRules), assessBlocked(drift, now, testStallRules); a.Blockers[0].Since.Equal(b.Blockers[0].Since) || a.Blockers[0].What == b.Blockers[0].What {
		t.Fatal("the fixture should move the since and the text")
	}
	if got := stallKinds(syncBlocked(t, store, now.Add(2*time.Minute), drift)); got != "" {
		t.Fatalf("since- and text-only drift posted %q", got)
	}
	if c := comments(store, 0); len(c) != 0 {
		t.Fatalf("comments %q", c)
	}

	// A new blocker: a second thread.
	more := pr
	more.Threads = append(append([]StallThread(nil), pr.Threads...),
		StallThread{ID: "T2", Path: "c/D.kt", Opener: "bob", LastAuthor: "bob", LastAt: stallT0.Add(-45 * time.Minute), Voices: []string{"bob"}})
	rep := syncBlocked(t, store, now.Add(3*time.Minute), more)
	if got := stallKinds(rep); got != "blockers" || !strings.Contains(rep.Summary(), "blockers updated 1") || !rep.Changed() {
		t.Fatalf("a new blocker: %q (%s)", got, rep.Summary())
	}
	c := comments(store, 0)
	want := assessBlocked(more, now, testStallRules)
	if len(c) != 1 || !strings.Contains(c[0], stallKeyPrefix+StallBlockersKey(want)) || !strings.Contains(c[0], "thread T2") ||
		!strings.Contains(c[0], "- user — fix or answer bob's finding on D.kt") || len(store.drainPosts()) != 1 {
		t.Fatalf("comment %q", c)
	}
	if got := stallKinds(syncBlocked(t, store, now.Add(4*time.Minute), more)); got != "" {
		t.Fatalf("posted the same list again: %q", got)
	}

	// Back to the first set: that differs from the last comment, so it is posted.
	if got := stallKinds(syncBlocked(t, store, now.Add(5*time.Minute), pr)); got != "blockers" {
		t.Fatalf("back to one thread: %q", got)
	}
}

// Each part of the key is material, and since, what, path and order aren't.
func TestStallBlockersKey(t *testing.T) {
	base := StallVerdict{Blockers: []StallBlocker{
		{Class: StallBlockNeedsFix, Code: StallAwaitingReply, Who: StallUser, What: "fix", Thread: "T1", Actionable: true, Since: stallT0},
		{Class: StallBlockApprovals, Code: StallNeedsReview, Who: "reviewers", What: "approve", Since: stallT0},
	}}
	k := StallBlockersKey(base)
	edit := func(f func(*StallBlocker)) string {
		v := StallVerdict{Blockers: append([]StallBlocker(nil), base.Blockers...)}
		f(&v.Blockers[0])
		return StallBlockersKey(v)
	}
	for name, f := range map[string]func(*StallBlocker){
		"class":      func(b *StallBlocker) { b.Class = StallBlockAddressed },
		"code":       func(b *StallBlocker) { b.Code = StallAddressed },
		"who":        func(b *StallBlocker) { b.Who = "alice" },
		"thread":     func(b *StallBlocker) { b.Thread = "T9" },
		"review":     func(b *StallBlocker) { b.Review = "PRR_1" },
		"actionable": func(b *StallBlocker) { b.Actionable = false },
	} {
		if edit(f) == k {
			t.Errorf("%s is material, yet the key is the same", name)
		}
	}
	for name, f := range map[string]func(*StallBlocker){
		"since": func(b *StallBlocker) { b.Since = stallT0.Add(time.Hour) },
		"what":  func(b *StallBlocker) { b.What = "fix it now" },
		"path":  func(b *StallBlocker) { b.Path = "x.kt" },
		"draft": func(b *StallBlocker) { b.Draft = true },
	} {
		if edit(f) != k {
			t.Errorf("%s isn't material, yet the key changed", name)
		}
	}
	rev := StallVerdict{Blockers: []StallBlocker{base.Blockers[1], base.Blockers[0]}}
	if StallBlockersKey(rev) != k {
		t.Error("order changed the key")
	}
	if len(k) != 12 || !stallKeyRe.MatchString(stallKeyPrefix+k) {
		t.Errorf("key %q", k)
	}
}

// What was last posted lives on the ticket, so a restarted panopticon (a new App over the
// same ticket store and stalled.json) doesn't post it again.
func TestStallBlockersNotRepostedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	app := func() *App {
		a := newTestApp(dir)
		a.Repo, a.StallTickets, a.StallStore = "life360/android", true, store
		return a
	}
	facts := stallFacts(now)
	if run := app().ProcessStalls(facts, now, true); run.SyncErr != nil || stallKinds(*run.Report) != "file" {
		t.Fatalf("first run: %+v", run)
	}
	// A change: alice's thread opens on #7.
	facts.PRs[0].Stall.Threads = []StallThread{{ID: "T1", Path: "a/B.kt", Opener: "alice", LastAuthor: "alice",
		LastAt: stallT0.Add(-40 * time.Minute), Voices: []string{"alice"}}}
	if run := app().ProcessStalls(facts, now.Add(time.Minute), true); run.SyncErr != nil || stallKinds(*run.Report) != "label,blockers" {
		t.Fatalf("the change: %+v", run.Report)
	}
	for i := range 2 {
		if run := app().ProcessStalls(facts, now.Add(time.Duration(2+i)*time.Minute), true); run.SyncErr != nil || stallKinds(*run.Report) != "" {
			t.Fatalf("restart %d reposted: %+v", i, run.Report)
		}
	}
	if c := comments(store, 0); len(c) != 1 {
		t.Fatalf("comments %q", c)
	}
}

// A ticket filed before keys existed: its listed blockers, without their since times,
// are what it last said. The same list isn't posted; a different one is, and so is any
// list on a ticket that never had one.
func TestStallBlockersLegacyBodies(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	pr := threadPR()
	v := assessBlocked(pr, now, testStallRules)
	body := StallTicketBody("life360/android", time.Hour, StallEntry{PR: pr, Verdict: v})
	legacy := stallKeyRe.ReplaceAllString(body, "")
	legacy = strings.Replace(legacy, stallKeyPrefix+"\n", "", 1)
	if strings.Contains(legacy, stallKeyPrefix) || !strings.Contains(legacy, "(since ") {
		t.Fatalf("fixture:\n%s", legacy)
	}
	tk := StallTicket{Body: legacy, History: []StallTicketEvent{{By: fakeService}}}
	if stallBlockersChanged(tk, fakeService, v) {
		t.Error("the same list, filed without a key, counted as changed")
	}
	later := threadPR()
	later.Threads[0].LastAt = stallT0.Add(-50 * time.Minute)
	if stallBlockersChanged(tk, fakeService, assessBlocked(later, now, testStallRules)) {
		t.Error("a since-only change on a keyless body counted as changed")
	}
	more := threadPR()
	more.Threads = append(more.Threads, StallThread{ID: "T2", Path: "c/D.kt", Opener: "bob", LastAuthor: "bob", LastAt: stallT0.Add(-45 * time.Minute), Voices: []string{"bob"}})
	if !stallBlockersChanged(tk, fakeService, assessBlocked(more, now, testStallRules)) {
		t.Error("a new blocker on a keyless body went unseen")
	}
	if !stallBlockersChanged(StallTicket{Body: "Stalled PR android#7: x\nWhy it may be held:\n- quiet"}, fakeService, v) {
		t.Error("a body without blockers never listed these")
	}
	// Someone else's note with a key is not the service's word.
	tk.History = append(tk.History, StallTicketEvent{By: "desk", Note: stallKeyPrefix + "000000000000"})
	if stallBlockersChanged(tk, fakeService, v) {
		t.Error("another author's key counted")
	}
}

// Re-analysis leaves the close path alone: a PR that stops being stalled is closed as
// before, with no blockers comment, and one that merges is closed as merged. A stalled PR
// whose blockers couldn't be read gets no comment either.
func TestStallBlockersCloseAndUnreadPaths(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	pr, other := threadPR(), threadPR()
	other.Number = 8
	syncBlocked(t, store, now, pr, other)
	more := pr
	more.Threads = append(append([]StallThread(nil), pr.Threads...), StallThread{ID: "T2", Path: "c/D.kt", Opener: "bob", LastAuthor: "bob",
		LastAt: stallT0.Add(-45 * time.Minute), Voices: []string{"bob"}})
	if got := stallKinds(syncBlocked(t, store, now, more, other)); got != "blockers" {
		t.Fatalf("change: %q", got)
	}
	// #7 gets a new comment by bob: active, no longer stalled.
	active := more
	active.Comments = []StallEvent{{Author: "bob", At: now.Add(9 * time.Minute)}}
	rep := syncBlocked(t, store, now.Add(10*time.Minute), active, other)
	if got := stallKinds(rep); got != "resumed" || store.tickets[0].Open || !strings.HasPrefix(store.tickets[0].Resolution, stallNoteResumed+": active") {
		t.Fatalf("stall cleared: %q, ticket %+v", got, store.tickets[0].StallTicket)
	}
	if c := comments(store, 0); len(c) != 1 {
		t.Fatalf("a blockers comment on the close: %q", c)
	}
	// #8 merges.
	open := map[int]bool{}
	rep, err := SyncStallTickets(store, nil, open, StallSyncOptions{Repo: "life360/android", Stall: time.Hour,
		State: func(int) (string, error) { return "MERGED", nil }})
	if err != nil || stallKinds(rep) != "close" || store.tickets[1].Open || store.tickets[1].Resolution != "PR merged" {
		t.Fatalf("merged: %v %q %+v", err, stallKinds(rep), store.tickets[1].StallTicket)
	}
	// Stalled again with no blockers (their read failed): a restall, no comment.
	store2 := &fakeStallStore{now: &now}
	syncBlocked(t, store2, now, pr)
	v := AssessStall(more, now, time.Hour)
	rep, err = SyncStallTickets(store2, []StallEntry{{PR: more, Verdict: v}}, map[int]bool{7: true}, StallSyncOptions{Repo: "life360/android", Stall: time.Hour})
	if err != nil || stallKinds(rep) != "" {
		t.Fatalf("no blockers read: %v %q", err, stallKinds(rep))
	}
}

// A dry run plans the comment and writes nothing.
func TestStallBlockersDryRun(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	pr := threadPR()
	syncBlocked(t, store, now, pr)
	more := pr
	more.Threads = append(append([]StallThread(nil), pr.Threads...), StallThread{ID: "T2", Path: "c/D.kt", Opener: "bob", LastAuthor: "bob",
		LastAt: stallT0.Add(-45 * time.Minute), Voices: []string{"bob"}})
	writes := store.writes
	rep, err := SyncStallTickets(store, []StallEntry{{PR: more, Verdict: assessBlocked(more, now, testStallRules)}}, map[int]bool{7: true},
		StallSyncOptions{Repo: "life360/android", Stall: time.Hour, DryRun: true})
	if err != nil || stallKinds(rep) != "blockers" || store.writes != writes {
		t.Fatalf("dry run: %v %q, %d writes", err, stallKinds(rep), store.writes-writes)
	}
}

// What a review body asks: a question, a request, or nothing.
func TestStallReviewNoteKind(t *testing.T) {
	for _, c := range []struct{ state, body, want string }{
		{"COMMENTED", "Can we recapture it, or label it as the error state?", stallNoteQuestion},
		{"APPROVED", "LGTM. Why is the timeout 30s?\n\nThanks", stallNoteQuestion},
		{"COMMENTED", "Holding off on approving because of where LogOut is sent (inline).", stallNoteRequest},
		{"COMMENTED", "Please split the migration out.", stallNoteRequest},
		{"COMMENTED", "", ""},
		{"COMMENTED", "   \n", ""},
		{"APPROVED", "Looks good. One non-blocking note on the restored-host back path.", ""},
		{"COMMENTED", "Two notes, not blocking: could you rename it?", ""},
		{"APPROVED", "LGTM on 1490891.", ""},
		{"COMMENTED", "> did you mean this?\nyes, done.", ""},
		{"COMMENTED", "see https://example.com/x?y=1 for context", ""},
		{"COMMENTED", "```kotlin\nval x = a ?: b?\n```\nnice", ""},
		{"COMMENTED", "the `foo?` call is fine", ""},
		{"COMMENTED", "<!-- what? -->Ok", ""},
		{"CHANGES_REQUESTED", "Why this?", ""},
		{"DISMISSED", "Why this?", ""},
		{"COMMENTED", strings.Repeat("a", stallMaxReviewBody) + " why?", ""},
	} {
		if got := stallReviewNoteKind(c.state, c.body); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.state, c.body, got, c.want)
		}
	}
}

// The second pass reads each person's newest review (reviews(author:, last:1)), not the
// author's, a bot's or a script's; the first pass reads no review body.
func TestStallBodiesQueryReadsPeoplesNewestReviews(t *testing.T) {
	pr := approvedPR()
	pr.Reviews = append(pr.Reviews, StallReview{Author: "me", State: "COMMENTED", At: stallT0},
		StallReview{Author: "coderabbitai", State: "COMMENTED", At: stallT0}, StallReview{Author: dangerBot, State: "CHANGES_REQUESTED", At: stallT0},
		StallReview{Author: "alice", State: "COMMENTED", At: stallT0.Add(-3 * time.Hour)})
	pr.Opinions = []StallReview{{Author: "carol", State: "APPROVED", At: stallT0.Add(-4 * time.Hour)}}
	if got := stallReviewers(pr); !reflect.DeepEqual(got, []string{"alice", "bob", "carol"}) {
		t.Fatalf("reviewers %q", got)
	}
	q := buildStallBodiesGraphQL("life360", "android", []StallPR{pr})
	for _, want := range []string{`rv0: reviews(author:"alice",last:1)`, `rv1: reviews(author:"bob",last:1)`, `rv2: reviews(author:"carol",last:1)`} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %s:\n%s", want, q)
		}
	}
	for _, not := range []string{`"me"`, "coderabbitai", dangerBot} {
		if strings.Contains(q, not) {
			t.Errorf("query reads %s's reviews", not)
		}
	}
	if q := buildSelfGraphQL("life360", "android", []int{1}); strings.Contains(q, "body") {
		t.Errorf("the first pass reads a body:\n%s", q)
	}
	many := approvedPR()
	for i := range stallMaxReviewers + 5 {
		many.Reviews = append(many.Reviews, StallReview{Author: "r" + string(rune('a'+i)), State: "COMMENTED", At: stallT0.Add(time.Duration(i) * time.Minute)})
	}
	if got := stallReviewers(many); len(got) != stallMaxReviewers || got[0] != "r"+string(rune('a'+stallMaxReviewers+4)) {
		t.Fatalf("bounded to the newest %d: %q", stallMaxReviewers, got)
	}
}

// The rv aliases are read into review notes: a person's question or request, oldest
// first; a bot's body (CodeRabbit's summary), an empty body and a change request's are
// none.
func TestParseStallBodiesReviewNotes(t *testing.T) {
	raw := []byte(`{"data":{"sb7":{"pullRequest":{"number":7,"reviewThreads":{"nodes":[]},"latestOpinionatedReviews":{"nodes":[]},"comments":{"nodes":[]},
  "rv0":{"nodes":[{"id":"PRR_a","author":{"login":"alice","__typename":"User"},"state":"COMMENTED","submittedAt":"2026-12-15T10:00:00Z","body":"Why 30s?"}]},
  "rv1":{"nodes":[{"id":"PRR_b","author":{"login":"bob","__typename":"User"},"state":"APPROVED","submittedAt":"2026-12-15T09:00:00Z","body":"Please add a test."}]},
  "rv2":{"nodes":[{"id":"PRR_c","author":{"login":"carol","__typename":"User"},"state":"COMMENTED","submittedAt":"2026-12-15T09:30:00Z","body":""}]},
  "rv3":{"nodes":[{"id":"PRR_r","author":{"login":"coderabbitai","__typename":"Bot"},"state":"COMMENTED","submittedAt":"2026-12-15T09:40:00Z","body":"**Actionable comments posted: 3** Should this be?"}]},
  "rv4":{"nodes":[{"id":"PRR_g","author":{"login":"github-actions","__typename":"Bot"},"state":"COMMENTED","submittedAt":"2026-12-15T09:41:00Z","body":"Why?"}]},
  "rv5":{"nodes":[{"id":"PRR_d","author":{"login":"dave","__typename":"User"},"state":"CHANGES_REQUESTED","submittedAt":"2026-12-15T09:42:00Z","body":"Why?"}]},
  "rv6":{"nodes":[]}}}}}`)
	got, err := parseStallBodies(raw)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	want := []StallReviewNote{{ID: "PRR_b", Author: "bob", At: at("2026-12-15T09:00:00Z"), Kind: stallNoteRequest},
		{ID: "PRR_a", Author: "alice", At: at("2026-12-15T10:00:00Z"), Kind: stallNoteQuestion}}
	if !reflect.DeepEqual(got[7].ReviewNotes, want) {
		t.Fatalf("notes %+v", got[7].ReviewNotes)
	}
}

// A person's question in a review body waits on the author's reply (c, drafted); a
// request waits on a fix or answer (b). The author's later PR comment, review or thread
// reply clears it, and so does the same person's later review.
func TestStallReviewNoteBlockers(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	asked := stallT0.Add(-20 * time.Minute)
	base := approvedPR()
	base.Reviews = append(base.Reviews, StallReview{Author: "carol", State: "COMMENTED", At: asked})
	base.ReviewNotes = []StallReviewNote{{ID: "PRR_q", Author: "carol", At: asked, Kind: stallNoteQuestion}}
	v := assessBlocked(base, now, testStallRules)
	var note *StallBlocker
	for i, b := range v.Blockers {
		if b.Review == "PRR_q" {
			note = &v.Blockers[i]
		}
	}
	if note == nil || blockerKey(*note) != "needs-reply awaiting-reply user +agent +draft" || !note.Since.Equal(asked) ||
		note.What != "reply to carol's review comment (draft for your OK)" {
		t.Fatalf("question: %+v", v.Blockers)
	}
	req := base
	req.ReviewNotes = []StallReviewNote{{ID: "PRR_q", Author: "carol", At: asked, Kind: stallNoteRequest}}
	if got := blockerKeys(assessBlocked(req, now, testStallRules)); got != "needs-fix awaiting-reply user +agent" {
		t.Fatalf("request: %s", got)
	}
	for name, edit := range map[string]func(*StallPR){
		"author's PR comment": func(pr *StallPR) { pr.Comments = []StallEvent{{Author: "me", At: asked.Add(time.Minute)}} },
		"author's review": func(pr *StallPR) {
			pr.Reviews = append(pr.Reviews, StallReview{Author: "me", State: "COMMENTED", At: asked.Add(time.Minute)})
		},
		"author's thread reply": func(pr *StallPR) {
			pr.Threads = []StallThread{{ID: "T1", Resolved: true, Opener: "carol", LastAuthor: "me", LastAt: asked.Add(time.Minute)}}
		},
		"carol's later review": func(pr *StallPR) {
			pr.Reviews = append(pr.Reviews, StallReview{Author: "carol", State: "APPROVED", CommitOID: "headsha1", At: asked.Add(time.Minute)})
		},
	} {
		pr := base
		pr.Reviews = append([]StallReview(nil), base.Reviews...)
		edit(&pr)
		if got := blockerKeys(assessBlocked(pr, now, testStallRules)); strings.Contains(got, "needs-reply") {
			t.Errorf("%s should clear it: %s", name, got)
		}
	}
	// Someone else's later comment, and the author's earlier one, don't.
	pr := base
	pr.Comments = []StallEvent{{Author: "bob", At: asked.Add(time.Minute)}, {Author: "me", At: asked.Add(-time.Minute)}}
	if got := blockerKeys(assessBlocked(pr, now.Add(time.Hour), testStallRules)); !strings.Contains(got, "needs-reply") {
		t.Errorf("an unrelated comment cleared it: %s", got)
	}
}

// The ruleset is read on every gather that has a stalled PR, even when every PR's bodies
// are reused, and never kept between gathers.
func TestStallRulesReadEveryGather(t *testing.T) {
	a := newTestApp(t.TempDir())
	var bodyCalls [][]int
	rules := 0
	a.StallBodies = func(prs []StallPR) (map[int]StallBodies, error) {
		bodyCalls = append(bodyCalls, stallNumbers(prs))
		return noStallBodies(prs)
	}
	a.StallRules = func(string) (StallRules, error) {
		rules++
		return StallRules{Approvals: rules}, nil // each read differs
	}
	now := stallT0.Add(2 * time.Hour)
	for i := range 3 {
		run := a.ProcessStalls(stallFacts(now), now.Add(time.Duration(i)*time.Minute), false)
		if run.BlockersErr != nil {
			t.Fatal(run.BlockersErr)
		}
		if rules != i+1 {
			t.Fatalf("gather %d: %d rules reads", i+1, rules)
		}
	}
	if !reflect.DeepEqual(bodyCalls, [][]int{{7}}) {
		t.Fatalf("bodies %v: only the first gather should read them", bodyCalls)
	}
}

// When the second read of a stalled PR still holds.
func TestStallBodiesReusable(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	pr := approvedPR()
	v := AssessStall(pr, now, time.Hour)
	prev := StalledRecord{Verdict: v, Bodies: &StallBodies{}, BodiesRead: now.Add(-time.Hour)}
	prev.Verdict.Blockers = []StallBlocker{{Class: StallBlockQuiet}}
	crPR := pr // CodeRabbit's change request stands
	crPR.Reviews = append(append([]StallReview(nil), pr.Reviews...), StallReview{Author: "coderabbitai", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(-50 * time.Minute)})
	crDone := crPR // … then it approved
	crDone.Reviews = append(append([]StallReview(nil), crPR.Reviews...), StallReview{Author: "coderabbitai", State: "APPROVED", CommitOID: "headsha1", At: stallT0.Add(-45 * time.Minute)})
	for _, c := range []struct {
		name string
		pr   StallPR
		edit func(*StalledRecord, *StallVerdict)
		want bool
	}{
		{"nothing new", pr, func(*StalledRecord, *StallVerdict) {}, true},
		{"new head", pr, func(_ *StalledRecord, v *StallVerdict) { v.HeadOID = "headsha2" }, false},
		{"no head", pr, func(p *StalledRecord, v *StallVerdict) { p.Verdict.HeadOID, v.HeadOID = "", "" }, false},
		{"new activity", pr, func(_ *StalledRecord, v *StallVerdict) { v.Since = v.Since.Add(time.Minute) }, false},
		{"no previous read", pr, func(p *StalledRecord, _ *StallVerdict) { p.Bodies = nil }, false},
		{"not stalled before", pr, func(p *StalledRecord, _ *StallVerdict) { p.Verdict.Stalled = false }, false},
		{"no blockers before", pr, func(p *StalledRecord, _ *StallVerdict) { p.Verdict.Blockers = nil }, false},
		{"CodeRabbit can edit, read 1h ago", crPR, func(*StalledRecord, *StallVerdict) {}, false},
		{"CodeRabbit can edit, read 15m ago", crPR, func(p *StalledRecord, _ *StallVerdict) { p.BodiesRead = now.Add(-StallCodeRabbitReread) }, false},
		{"CodeRabbit can edit, read 14m ago", crPR, func(p *StalledRecord, _ *StallVerdict) { p.BodiesRead = now.Add(-14 * time.Minute) }, true},
		{"CodeRabbit approved, read 1h ago", crDone, func(*StalledRecord, *StallVerdict) {}, true},
	} {
		p, cur := prev, v
		p.Verdict.Blockers = append([]StallBlocker(nil), prev.Verdict.Blockers...)
		c.edit(&p, &cur)
		if got := stallBodiesReusable(c.pr, cur, p, now); got != c.want {
			t.Errorf("%s: reusable %v, want %v", c.name, got, c.want)
		}
	}
}

// Across gathers: the first reads the stalled PR's bodies, the next ones reuse them from
// stalled.json (the blockers they gave, review notes included, are the same), until the
// PR has new activity; then it is read again. With CodeRabbit's change request standing
// it is read again after StallCodeRabbitReread, from the time of the read, not of reuse.
func TestProcessStallsReusesTheSecondRead(t *testing.T) {
	a := newTestApp(t.TempDir())
	var reads []time.Time
	clock := stallT0
	note := StallReviewNote{ID: "PRR_q", Author: "alice", At: stallT0.Add(-30 * time.Minute), Kind: stallNoteQuestion}
	a.StallBodies = func(prs []StallPR) (map[int]StallBodies, error) {
		reads = append(reads, clock)
		out := map[int]StallBodies{}
		for _, pr := range prs {
			out[pr.Number] = StallBodies{ReviewNotes: []StallReviewNote{note}}
		}
		return out, nil
	}
	now := stallT0.Add(2 * time.Hour)
	facts := stallFacts(now)
	gather := func(at time.Time) StallRun {
		t.Helper()
		clock = at
		run := a.ProcessStalls(facts, at, false)
		if run.BlockersErr != nil || run.WriteErr != nil {
			t.Fatalf("run %+v", run)
		}
		return run
	}
	first := gather(now)
	second := gather(now.Add(5 * time.Minute))
	if len(reads) != 1 {
		t.Fatalf("reads %v", reads)
	}
	if !reflect.DeepEqual(first.Entries[0].Verdict.Blockers, second.Entries[0].Verdict.Blockers) ||
		!strings.Contains(blockerKeys(second.Entries[0].Verdict), "needs-reply") {
		t.Fatalf("reused blockers differ:\n%+v\n%+v", first.Entries[0].Verdict.Blockers, second.Entries[0].Verdict.Blockers)
	}
	f, _ := a.ReadStalled()
	if r := f.Records()[7]; r.Bodies == nil || !r.BodiesRead.Equal(now) || len(r.Bodies.ReviewNotes) != 1 {
		t.Fatalf("stalled.json keeps the read: %+v", r)
	}
	// New activity on #7 (a review an hour and a half ago moves the clock; still stalled).
	facts.PRs[0].Stall.Reviews = append(facts.PRs[0].Stall.Reviews, StallReview{Author: "bob", State: "COMMENTED", At: stallT0.Add(30 * time.Minute)})
	gather(now.Add(6 * time.Minute))
	if len(reads) != 2 {
		t.Fatalf("new activity should read again: %v", reads)
	}
	// CodeRabbit's change request stands: re-read 15 minutes after the last read.
	facts.PRs[0].Stall.Reviews = append(facts.PRs[0].Stall.Reviews, StallReview{Author: "coderabbitai", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(31 * time.Minute)})
	gather(now.Add(7 * time.Minute)) // new activity again: read at +7m
	for _, m := range []int{10, 15, 21} {
		gather(now.Add(time.Duration(m) * time.Minute))
	}
	if len(reads) != 3 {
		t.Fatalf("reads within 15m of the last: %v", reads)
	}
	gather(now.Add(22 * time.Minute))
	if len(reads) != 4 || !reads[3].Equal(now.Add(22*time.Minute)) {
		t.Fatalf("CodeRabbit re-read: %v", reads)
	}
}

// A failed rules read on a gather that would reuse the bodies still fails: no blockers,
// and the next gather reads the bodies again.
func TestProcessStallsReuseAndFailedRules(t *testing.T) {
	a := newTestApp(t.TempDir())
	n := 0
	a.StallBodies = func(prs []StallPR) (map[int]StallBodies, error) { n++; return noStallBodies(prs) }
	now := stallT0.Add(2 * time.Hour)
	a.ProcessStalls(stallFacts(now), now, false)
	a.StallRules = func(string) (StallRules, error) { return StallRules{}, errors.New("gh: 502") }
	if run := a.ProcessStalls(stallFacts(now), now.Add(time.Minute), false); run.BlockersErr == nil || run.Entries[0].Verdict.Blockers != nil {
		t.Fatalf("run %+v", run)
	}
	a.StallRules = func(string) (StallRules, error) { return testStallRules, nil }
	a.ProcessStalls(stallFacts(now), now.Add(2*time.Minute), false)
	if n != 2 {
		t.Fatalf("%d body reads, want 2", n)
	}
}
