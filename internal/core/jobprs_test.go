package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// prStateGh is a fake gh whose answer for PR n is the content of file n in the returned
// dir (no file: the lookup fails). It logs each PR asked for in file "calls".
func prStateGh(t *testing.T) (dir string, asked func() string) {
	t.Helper()
	dir = t.TempDir()
	script := "#!/bin/sh\necho \"$3\" >> '" + dir + "/calls'\ncat '" + dir + "'/\"$3\" 2>/dev/null || { echo 'HTTP 401' >&2; exit 1; }\n"
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", gh)
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
	return dir, func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		_ = os.Remove(filepath.Join(dir, "calls"))
		return strings.Join(strings.Fields(string(b)), " ")
	}
}

func setPRState(t *testing.T, dir string, n int, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, itoa(n)), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestJobPRsAnswers: only GitHub's MERGED or CLOSED ends a PR. A listed PR, an open one
// the gather did not list, a failed lookup and an answer that names no known state do not.
func TestJobPRsAnswers(t *testing.T) {
	dir, asked := prStateGh(t)
	a := stubApp(t, "confirm")
	setPRState(t, dir, 1, `{"state":"MERGED"}`)
	setPRState(t, dir, 2, `{"state":"CLOSED"}`)
	setPRState(t, dir, 3, `{"state":"OPEN"}`)
	setPRState(t, dir, 5, `{}`)
	setPRState(t, dir, 6, `{"state":"ODD"}`)
	setPRState(t, dir, 7, `{"state":"MERGED"}`) // listed: the list wins, and nothing is asked

	mc := []DispRec{{Number: 8, Disposition: "merged"}, {Number: 9, Disposition: "closed"}, {Number: 3, Disposition: ""}}
	got := a.JobPRs([]int{1, 2, 3, 4, 5, 6, 7, 8, 9, -4}, []PRFact{{Number: 7}}, mc, nil, time.Now())

	want := map[int]string{1: "merged", 2: "closed", 3: "", 4: "", 5: "", 6: "", 7: "", 8: "merged", 9: "closed"}
	for n, w := range want {
		if e := got[n].Ended(); e != w {
			t.Errorf("#%d ended %q, want %q (%+v)", n, e, w, got[n])
		}
	}
	if _, ok := got[7]; ok {
		t.Errorf("a listed PR has no entry: %+v", got[7])
	}
	if c := asked(); c != "1 2 3 4 5 6" {
		t.Errorf("asked for %q: not a listed PR, one ComputeMergedClosed resolved, or a beg job", c)
	}
}

// TestJobPRsLookupsAreBounded: MERGED is asked once, OPEN again after jobPROpenRecheck,
// CLOSED on each gather, and a failing lookup backs off, up to a limit.
func TestJobPRsLookupsAreBounded(t *testing.T) {
	dir, asked := prStateGh(t)
	a := stubApp(t, "confirm")
	setPRState(t, dir, 1, `{"state":"MERGED"}`)
	setPRState(t, dir, 2, `{"state":"CLOSED"}`)
	setPRState(t, dir, 3, `{"state":"OPEN"}`)
	now := time.Now()
	jobs := []int{1, 2, 3, 4} // #4 fails
	prs := map[int]JobPR(nil)
	step := func(after time.Duration, want string) {
		t.Helper()
		now = now.Add(after)
		prs = a.JobPRs(jobs, nil, nil, prs, now)
		if c := asked(); c != want {
			t.Errorf("after %s: asked %q, want %q", after, c, want)
		}
	}
	step(0, "1 2 3 4")
	step(time.Minute, "2")
	step(4*time.Minute, "2 4")  // 5m after the first failure
	step(9*time.Minute, "2")    // the second waits 10m
	step(time.Minute, "2 4")    // 15m
	step(15*time.Minute, "2 3") // 30m: OPEN again
	for range 10 {
		now = now.Add(24 * time.Hour)
		prs = a.JobPRs(jobs, nil, nil, prs, now)
	}
	if wait := prs[4].Next.Sub(now); wait != jobPRRetry<<jobPRRetryDoublings {
		t.Errorf("the backoff must stop growing: %s", wait)
	}
	if prs[1].Ended() != "merged" {
		t.Errorf("the kept answer still says merged: %+v", prs[1])
	}
	asked()

	// A lookup that works again resets the backoff; one that fails takes back "closed".
	setPRState(t, dir, 4, `{"state":"OPEN"}`)
	_ = os.Remove(filepath.Join(dir, "2"))
	step(24*time.Hour, "2 3 4")
	if prs[4].Fails != 0 || prs[2].Ended() != "" {
		t.Errorf("#4 %+v, #2 %+v", prs[4], prs[2])
	}
}

// TestJobPRsReopened: a closed PR that is listed again, or that GitHub says is open again,
// is not ended any more.
func TestJobPRsReopened(t *testing.T) {
	dir, _ := prStateGh(t)
	a := stubApp(t, "confirm")
	closed := map[int]JobPR{1: {State: "CLOSED"}, 2: {State: "CLOSED"}}
	setPRState(t, dir, 1, `{"state":"CLOSED"}`)
	setPRState(t, dir, 2, `{"state":"OPEN"}`)
	got := a.JobPRs([]int{1, 2}, []PRFact{{Number: 1}}, nil, closed, time.Now())
	if got[1].Ended() != "" || got[2].Ended() != "" {
		t.Errorf("reopened PRs still ended: %+v", got)
	}
	if closed[1].State != "CLOSED" || len(closed) != 2 {
		t.Errorf("prev was modified: %+v", closed)
	}
}

// TestDispositionNeedsAState: gh output that names no known state resolves nothing.
func TestDispositionNeedsAState(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	for _, out := range []string{`{}`, `{"state":""}`, `{"state":"ODD"}`} {
		dispositionGh(t, out, 0)
		if mc := a.ComputeMergedClosed(nil, PriorState{"42": {}}); len(mc) != 0 {
			t.Errorf("%s: reported as %+v", out, mc)
		}
	}
}

// TestClearEnded: every state's record goes, with its Rex block kept on RexOrphans and no
// memo left, for a stalled job either; memos of earlier jobs stay.
func TestClearEnded(t *testing.T) {
	for _, st := range []JobState{JobQueued, JobRunning, JobNeedsInput, JobReadyReview, JobPushing, JobPushed, JobRetried, JobNoop, JobFailed, JobCancelled} {
		s := &JobStore{Jobs: map[string]Job{}, Cleared: map[string]ClearedJob{"5": {Kind: "ci", State: JobNoop}}}
		s.Put(Job{Number: 5, Kind: "stalled", State: st, StallKey: "k", RexBlockID: "block:1"})
		s.ClearEnded(5, "closed")
		if len(s.Jobs) != 0 {
			t.Errorf("%s: record kept", st)
		}
		if _, ok := s.memo(5, "stalled"); ok {
			t.Errorf("%s: a memo would hold off a reopened PR", st)
		}
		if _, ok := s.memo(5, "ci"); !ok && st != JobPushed { // a push had dropped it already
			t.Errorf("%s: an earlier job's memo went too", st)
		}
		if len(s.RexOrphans) != 1 || s.RexOrphans[0].Why != "cleared (its PR was closed)" {
			t.Errorf("%s: orphans %+v", st, s.RexOrphans)
		}
	}
	s := &JobStore{Jobs: map[string]Job{}}
	s.ClearEnded(5, "merged") // no record: nothing to do
	if len(s.RexOrphans) != 0 {
		t.Error(fmt.Sprint(s.RexOrphans))
	}
}
