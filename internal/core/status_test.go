package core

import (
	"strings"
	"testing"
	"time"
)

// statusGathered is when the test gather started; statusNow is the render clock.
const statusGathered = "2026-12-18T12:00:00Z"

var statusNow = time.Date(2026, 12, 18, 12, 5, 0, 0, time.UTC)

func sp(s string) *string { return &s }

// selfPR is a SELF PR #1 on main with an id and head commit (enqueueable once ready).
func selfPR(rd, ms string) PRFact {
	return PRFact{Number: 1, AuthoredByMe: true, Title: "t", URL: "u", Base: "main", RD: rd, MS: ms, NodeID: "N1", HeadOid: "h1"}
}

// statusSettings are the settings RowStatuses reads, plus the stores it consults.
type statusSettings struct {
	autofix   string // "" = confirm
	autoQueue bool
	held      bool
	jobs      map[string]Job
	cleared   map[string]ClearedJob
	attempt   *QueueAttempt
}

func statusOf(t *testing.T, p PRFact, stored PriorState, s statusSettings) RowStatus {
	t.Helper()
	got := statusesOf(t, []PRFact{p}, stored, s)
	st, ok := got[p.Number]
	if !ok && p.AuthoredByMe {
		t.Fatalf("no status for SELF PR #%d", p.Number)
	}
	return st
}

func statusesOf(t *testing.T, prs []PRFact, stored PriorState, s statusSettings) map[int]RowStatus {
	t.Helper()
	a := &App{AutoFix: s.autofix, AutoQueue: s.autoQueue, AutoReview: true, BaseBranch: "main", MaxJobs: 1}
	if a.AutoFix == "" {
		a.AutoFix = "confirm"
	}
	if stored == nil {
		stored = PriorState{}
	}
	rm := Derive(Facts{GeneratedAt: statusGathered, PRs: prs}, stored, nil)
	js := &JobStore{Jobs: map[string]Job{}, Cleared: s.cleared}
	for k, j := range s.jobs {
		js.Jobs[k] = j
	}
	qs := &QueueStore{Attempts: map[string]QueueAttempt{}}
	if s.attempt != nil {
		qs.Attempts["1"] = *s.attempt
	}
	held := map[int]bool{}
	if s.held {
		held[1] = true
	}
	return a.RowStatuses(rm, js, qs, held, statusNow)
}

// TestRowStatusesTable is the settings-aware status of a SELF PR over its state and the
// settings: the merge slot (🚂 for queued or being queued) and the next-step tag.
func TestRowStatusesTable(t *testing.T) {
	approvedClean := selfPR("APPROVED", "CLEAN")
	inQueue := approvedClean
	inQueue.InMergeQueue = true
	inQueueBlocked := selfPR("APPROVED", "BLOCKED")
	inQueueBlocked.InMergeQueue = true
	stacked := approvedClean
	stacked.Base = "feature"
	draftReady := approvedClean
	draftReady.IsDraft = true
	unknown := selfPR("APPROVED", "UNKNOWN")
	dirty := selfPR("", "DIRTY")
	draftDirty := dirty
	draftDirty.IsDraft = true
	failing := selfPR("REVIEW_REQUIRED", "BLOCKED")
	failing.Fails = []string{"build"}
	dirtyFailing := dirty
	dirtyFailing.Fails = []string{"build"}
	changes := selfPR("CHANGES_REQUESTED", "BLOCKED")
	waitingReady := approvedClean
	waitingReady.WaitingFeedback = true
	noOid := approvedClean
	noOid.HeadOid, noOid.NodeID = "", ""

	before := "2026-12-18T11:00:00Z" // an attempt the last gather already saw
	after := "2026-12-18T12:01:00Z"  // an attempt made after the last gather started
	recentFail := "2026-12-18T11:50:00Z"
	oldFail := "2026-12-18T11:00:00Z" // > enqueueRetryBackoff before statusNow
	running := map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobRunning}}
	needsInput := map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobNeedsInput}}
	readyReview := map[string]Job{"1": {Number: 1, Kind: "feedback", State: JobReadyReview}}
	failedJob := map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobFailed}}
	otherActive := map[string]Job{"9": {Number: 9, Kind: "rebase", State: JobRunning}}                                                                  // fills MaxJobs=1
	clearedRebase := map[string]ClearedJob{"1": {Kind: "rebase", State: JobNoop, StartedAt: "2026-12-18T12:01:00Z", ClearedAt: "2026-12-18T12:04:00Z"}} // a noop rebase, cleared within the debounce

	cases := []struct {
		name      string
		p         PRFact
		stored    PriorState
		s         statusSettings
		wantMerge string
		wantNext  string
	}{
		// Merge queue.
		{"approved+clean, auto-queue on: queued", approvedClean, nil, statusSettings{autoQueue: true}, "🚂", ""},
		{"approved+clean, auto-queue off: yours to queue", approvedClean, nil, statusSettings{}, "🟢", NextQueue},
		{"approved+clean, auto-queue on but held: yours", approvedClean, nil, statusSettings{autoQueue: true, held: true}, "🟢", NextQueue},
		{"approved+clean off the base branch, auto-queue on: yours to merge", stacked, nil, statusSettings{autoQueue: true}, "🟢", NextMerge},
		{"approved+clean off the base branch, auto-queue off", stacked, nil, statusSettings{}, "🟢", NextMerge},
		{"in the merge queue, auto-queue off: still queued", inQueue, nil, statusSettings{}, "🚂", ""},
		{"in the merge queue while BLOCKED", inQueueBlocked, nil, statusSettings{autoQueue: true}, "🚂", ""},
		{"added after the gather started: queued", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h1", At: after}}, "🚂", ""},
		{"added at the gather's start second: queued", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h1", At: statusGathered}}, "🚂", ""},
		{"added before a gather that saw it out of the queue: dropped", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h1", At: before}}, "🟢", NextDropped},
		{"added at an older head, new push: queued again", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h0", At: before}}, "🚂", ""},
		{"enqueue failed within the backoff", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h1", At: recentFail, Error: "no queue"}}, "🟢", NextEnqueueFailed},
		{"enqueue failed past the backoff: retried, queued", approvedClean, nil,
			statusSettings{autoQueue: true, attempt: &QueueAttempt{HeadOid: "h1", At: oldFail, Error: "no queue"}}, "🚂", ""},
		{"approved, UNKNOWN merge state, nothing known before", unknown, nil, statusSettings{autoQueue: true}, "❔", ""},
		{"approved, UNKNOWN now but CLEAN before: queued", unknown, PriorState{"1": {AuthoredByMe: true, MS: "CLEAN", RD: "APPROVED"}},
			statusSettings{autoQueue: true}, "🚂", ""},
		{"approved+clean draft: no tag", draftReady, nil, statusSettings{autoQueue: true}, "🟢", ""},
		{"no review decision, clean: waits on reviewers", selfPR("", "CLEAN"), nil, statusSettings{autoQueue: true}, "🟢", ""},
		{"review required, blocked: waits on reviewers", selfPR("REVIEW_REQUIRED", "BLOCKED"), nil, statusSettings{}, "⛔", ""},
		{"no head commit known (stub gather): auto-queue can't send it", noOid, nil, statusSettings{autoQueue: true}, "🟢", NextQueue},

		// Jobs.
		{"DIRTY, autofix on, no job: rebase pending", dirty, nil, statusSettings{}, "💥", "⏳ rebase pending"},
		{"DIRTY, autofix auto, all job slots busy: rebase pending", dirty, nil, statusSettings{autofix: "auto", jobs: otherActive}, "💥", "⏳ rebase pending"},
		{"DIRTY, autofix off: yours", dirty, nil, statusSettings{autofix: "off"}, "💥", "👉 rebase"},
		{"DIRTY, autofix on but held: yours", dirty, nil, statusSettings{held: true}, "💥", "👉 rebase"},
		{"DIRTY draft: no tag", draftDirty, nil, statusSettings{}, "💥", ""},
		{"DIRTY with a job: the job's own tag shows", dirty, nil, statusSettings{jobs: running}, "💥", ""},
		{"DIRTY, a noop rebase job just cleared: yours", dirty, nil, statusSettings{cleared: clearedRebase}, "💥", "👉 rebase"},
		{"failing CI, autofix on: CI triage pending", failing, nil, statusSettings{}, "⛔", "⏳ CI triage pending"},
		{"failing CI, autofix off: yours", failing, nil, statusSettings{autofix: "off"}, "⛔", "👉 fix CI"},
		{"DIRTY and failing, autofix off: rebase first", dirtyFailing, nil, statusSettings{autofix: "off"}, "💥", "👉 rebase"},
		{"changes requested, autofix on: feedback pending", changes, nil, statusSettings{}, "⛔", "⏳ feedback job pending"},
		{"changes requested, autofix off: yours", changes, nil, statusSettings{autofix: "off"}, "⛔", "👉 address feedback"},
		{"approved+clean with waiting feedback, auto-queue on", waitingReady, nil, statusSettings{autoQueue: true}, "🚂", "⏳ feedback job pending"},
		{"approved+clean with waiting feedback, auto-queue off: queue first", waitingReady, nil, statusSettings{}, "🟢", NextQueue},

		// An active job keeps an approved, clean PR out of auto-queue: no 🚂, and no
		// queue tag (the row shows the job's own tag). A terminal job does not.
		{"approved+clean, running job: waits for the job", approvedClean, nil, statusSettings{autoQueue: true, jobs: running}, "🟢", ""},
		{"approved+clean, needs_input job: waits for the job", approvedClean, nil, statusSettings{autoQueue: true, jobs: needsInput}, "🟢", ""},
		{"approved+clean, ready_review job: waits for the job", approvedClean, nil, statusSettings{autoQueue: true, jobs: readyReview}, "🟢", ""},
		{"approved+clean, auto-queue off, running job: no queue it", approvedClean, nil, statusSettings{jobs: running}, "🟢", ""},
		{"approved+clean, failed job: queued", approvedClean, nil, statusSettings{autoQueue: true, jobs: failedJob}, "🚂", ""},
		{"approved+clean, another PR's running job: queued", approvedClean, nil, statusSettings{autoQueue: true, jobs: otherActive}, "🚂", ""},
		{"in the merge queue with a running job: still queued", inQueue, nil, statusSettings{autoQueue: true, jobs: running}, "🚂", ""},
		{"approved+clean off the base branch, running job: yours to merge", stacked, nil, statusSettings{autoQueue: true, jobs: running}, "🟢", NextMerge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := statusOf(t, c.p, c.stored, c.s)
			if st.Merge != c.wantMerge || st.Next != c.wantNext {
				t.Errorf("got merge %q next %q, want merge %q next %q", st.Merge, st.Next, c.wantMerge, c.wantNext)
			}
		})
	}
}

// TestRowStatusesReReview: a 🔁 row says ⏳ only when auto-review would start its
// re-review; otherwise it has no status (the list itself says it is yours).
func TestRowStatusesReReview(t *testing.T) {
	other := PRFact{Number: 5, Title: "o", URL: "u5", MyLastActivityAt: sp("2026-12-18T10:00:00Z"), LastCommitAt: sp("2026-12-18T11:00:00Z")}
	draft := other
	draft.Number, draft.IsDraft = 6, true
	t.Run("auto-review on", func(t *testing.T) {
		got := statusesOf(t, []PRFact{other, draft}, nil, statusSettings{})
		if got[5].Next != "⏳ re-review pending" {
			t.Errorf("#5 next = %q, want a pending re-review", got[5].Next)
		}
		if _, ok := got[6]; ok {
			t.Errorf("a draft gets no re-review, so no status: %+v", got[6])
		}
	})
	t.Run("autofix off", func(t *testing.T) {
		if got := statusesOf(t, []PRFact{other}, nil, statusSettings{autofix: "off"}); len(got) != 0 {
			t.Errorf("no re-review starts with autofix off: %+v", got)
		}
	})
	t.Run("job exists", func(t *testing.T) {
		got := statusesOf(t, []PRFact{other}, nil, statusSettings{jobs: map[string]Job{"5": {Number: 5, Kind: "review", State: JobRunning}}})
		if len(got) != 0 {
			t.Errorf("the job's tag shows instead: %+v", got)
		}
	})
	t.Run("auto-review off", func(t *testing.T) {
		a := &App{AutoFix: "confirm", AutoReview: false, BaseBranch: "main", MaxJobs: 1}
		rm := Derive(Facts{GeneratedAt: statusGathered, PRs: []PRFact{other}}, PriorState{}, nil)
		got := a.RowStatuses(rm, &JobStore{Jobs: map[string]Job{}}, &QueueStore{Attempts: map[string]QueueAttempt{}}, nil, statusNow)
		if len(got) != 0 {
			t.Errorf("no re-review starts with auto-review off: %+v", got)
		}
	})
}

// TestRowStatusesEmpty: an empty model has no statuses.
func TestRowStatusesEmpty(t *testing.T) {
	if got := statusesOf(t, nil, nil, statusSettings{autoQueue: true}); len(got) != 0 {
		t.Errorf("empty model: %+v", got)
	}
}

// TestDeriveRowFacts: Derive carries the facts RowStatuses reads onto the row.
func TestDeriveRowFacts(t *testing.T) {
	p := selfPR("APPROVED", "CLEAN")
	p.InMergeQueue, p.Fails = true, []string{"x"}
	rm := Derive(Facts{PRs: []PRFact{p}}, PriorState{}, nil)
	r := rm.Table1[0]
	if r.RD != "APPROVED" || r.MS != "CLEAN" || !r.Failing || !r.InMergeQueue || r.HeadOid != "h1" {
		t.Errorf("row facts = %+v", r)
	}
}

// TestJobGlyphReadyIsYours: every job tag that waits on the user to review starts with
// 📄, and no running tag does — so 📄 always means "yours to review" and a kind's
// running glyph never doubles as its ready one.
func TestJobGlyphReadyIsYours(t *testing.T) {
	for _, kind := range []string{"rebase", "ci", "feedback", "review"} {
		ready := JobGlyph(Job{Kind: kind, State: JobReadyReview})
		if !strings.HasPrefix(ready, "📄 ") {
			t.Errorf("%s ready tag %q does not start with 📄", kind, ready)
		}
		run := JobGlyph(Job{Kind: kind, State: JobRunning})
		if strings.HasPrefix(run, "📄") || strings.Fields(run)[0] == strings.Fields(ready)[0] {
			t.Errorf("%s running tag %q shares its glyph with ready %q", kind, run, ready)
		}
	}
	if g := JobGlyph(Job{Kind: "ci", State: JobRetried}); strings.HasPrefix(g, "🔁") {
		t.Errorf("retried tag %q reuses the 🔁 commits-list glyph", g)
	}
}

// TestWatchLegendCoversRowGlyphs: every glyph a watch row can show — the merge slot,
// the next-step tags, and the leading glyph of each job tag — has a legend entry, and
// poll's key block is unchanged by the watch-only glyphs.
func TestWatchLegendCoversRowGlyphs(t *testing.T) {
	var want []string
	for _, tag := range []string{NextQueue, NextMerge, NextDropped, NextEnqueueFailed} {
		want = append(want, strings.TrimPrefix(tag, "👉 "))
	}
	for _, tag := range yoursTag {
		want = append(want, strings.TrimPrefix(tag, "👉 "))
	}
	want = append(want, "🚂", "⏳", "👉", "pending")
	states := []JobState{JobQueued, JobRunning, JobNeedsInput, JobReadyReview, JobRetried, JobPushing, JobPushed, JobNoop, JobFailed, JobCancelled}
	for _, kind := range []string{"rebase", "ci", "feedback", "review"} {
		for _, st := range states {
			if g := JobGlyph(Job{Kind: kind, State: st}); g != "" {
				want = append(want, strings.Fields(g)[0])
			}
		}
	}
	for _, w := range want {
		if !strings.Contains(WatchKeyBlock, w) {
			t.Errorf("watch legend has no entry for %q", w)
		}
	}
	for _, w := range []string{"🚂", "⏳", "👉"} {
		if strings.Contains(KeyBlock, w) {
			t.Errorf("poll's key block lists the watch-only %q", w)
		}
	}
}
