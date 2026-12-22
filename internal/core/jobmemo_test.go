package core

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// memoNow is the dispatch time of these tests; job times are offsets from it.
var memoNow = time.Now().UTC().Truncate(time.Second)

func memoAt(d time.Duration) string { return memoNow.Add(d).Format(time.RFC3339) }

// memoRM is PR #5 showing the given kinds' signals at head, under stall key "K", failing
// checks "S" and human activity othersAt.
func memoRM(head, othersAt string, kinds ...string) RenderModel {
	rm := RenderModel{Table1: []Row{{Number: 5, HeadOid: head}}, OthersActivityAt: map[int]string{5: othersAt}}
	for _, k := range kinds {
		switch k {
		case "rebase":
			rm.DirtySelf = []int{5}
		case "ci":
			rm.CIFailures = []CIFailure{{Number: 5, Checks: []string{"S"}}}
		case "feedback":
			rm.FeedbackSelf = []int{5}
		case "stalled":
			rm.StalledSelf = []StalledCandidate{{Number: 5, Key: "K"}}
		case "review":
			rm.ReviewOthers = []ReviewCandidate{{Number: 5, LastCommitAt: memoAt(-3 * time.Hour)}}
		}
	}
	return rm
}

// memoJob is a job on PR #5 as memoRM's signal of its kind would start it at head h1.
func memoJob(kind string, state JobState) Job {
	j := Job{Number: 5, Kind: kind, State: state, StartedAt: memoAt(-time.Hour), HeadOid: "h1"}
	switch kind {
	case "ci":
		j.FailSig = "S"
	case "stalled":
		j.StallKey = "K"
	}
	return j
}

// runMemoJob takes a job through the store as watch does: running, ended, auto-cleared
// when checked off (an unfinished one stays, as a leftover record).
func runMemoJob(s *JobStore, kind string, end JobState) {
	s.Put(memoJob(kind, JobRunning))
	s.Put(memoJob(kind, end))
	s.ClearCheckedOff(nil)
}

func memoIntents(t *testing.T, rm RenderModel, s *JobStore) string {
	t.Helper()
	a := stalledApp(t, 5)
	var out []string
	for _, in := range a.EligibleJobs(rm, s, nil, nil, nil, memoNow) {
		out = append(out, in.Kind)
	}
	return fmt.Sprint(out)
}

// TestMemoSurvivesOtherKind is android#43664: a stalled job ended with nothing to do, a
// feedback job ran after it, and the stalled job ran again under the same stall key.
func TestMemoSurvivesOtherKind(t *testing.T) {
	old, fresh := memoAt(-2*time.Hour), memoAt(-10*time.Minute)

	s := &JobStore{Jobs: map[string]Job{}}
	runMemoJob(s, "stalled", JobNoop)
	runMemoJob(s, "feedback", JobNoop)
	both := memoRM("h1", old, "feedback", "stalled")
	if got := memoIntents(t, both, s); got != "[]" {
		t.Errorf("stalled, feedback: %s ran again on nothing new", got)
	}
	changed := memoRM("h1", old, "feedback", "stalled")
	changed.StalledSelf[0].Key = "K2"
	if got := memoIntents(t, changed, s); got != "[stalled]" {
		t.Errorf("new stall key: got %s", got)
	}

	s = &JobStore{Jobs: map[string]Job{}}
	runMemoJob(s, "feedback", JobNoop)
	runMemoJob(s, "stalled", JobNoop)
	if got := memoIntents(t, both, s); got != "[]" {
		t.Errorf("feedback, stalled: %s ran again on nothing new", got)
	}
	if got := memoIntents(t, memoRM("h1", fresh, "feedback", "stalled"), s); got != "[feedback]" {
		t.Errorf("new human activity: got %s", got)
	}
}

// TestMemoKindPairs: after a job of kind A ended with nothing to do and a job of kind B
// ended after it, A's signal, unchanged, starts no A job; but a rebase or ci one does
// once B pushed, since its memo was about the head B replaced.
func TestMemoKindPairs(t *testing.T) {
	kinds := []string{"rebase", "ci", "feedback", "stalled", "review"}
	for _, a := range kinds {
		for _, b := range kinds {
			if a == b {
				continue
			}
			for _, end := range []JobState{JobNoop, JobPushed} {
				s := &JobStore{Jobs: map[string]Job{}}
				runMemoJob(s, a, JobNoop)
				runMemoJob(s, b, end)
				want := "[]"
				if end == JobPushed && (a == "rebase" || a == "ci") {
					want = "[" + a + "]"
				}
				if got := memoIntents(t, memoRM("", memoAt(-2*time.Hour), a), s); got != want {
					t.Errorf("%s noop, %s %s: got %s, want %s", a, b, end, got, want)
				}
			}
		}
	}
}

// TestMemoUnreportedPush: a rebase or ci memo also stops blocking when the head moved
// since another kind's job started, though that job never reported a push. A head that
// moved with no other job since doesn't count: that rule is the kind's own, unchanged.
func TestMemoUnreportedPush(t *testing.T) {
	for _, k := range []string{"rebase", "ci"} {
		s := &JobStore{Jobs: map[string]Job{}}
		runMemoJob(s, k, JobNoop)
		if got := memoIntents(t, memoRM("h2", "", k), s); got != "[]" {
			t.Errorf("%s: a head moved with no job since: got %s", k, got)
		}
		runMemoJob(s, "stalled", JobNoop)
		runMemoJob(s, "feedback", JobNoop) // the memo moves again, and keeps its head
		for head, want := range map[string]string{"h1": "[]", "": "[]", "h2": "[" + k + "]"} {
			if got := memoIntents(t, memoRM(head, "", k), s); got != want {
				t.Errorf("%s at head %q: got %s, want %s", k, head, got, want)
			}
		}
	}
}

// TestMemoOfReplacedRecord: an ended job whose record was never cleared leaves its memo
// when a job of another kind replaces it.
func TestMemoOfReplacedRecord(t *testing.T) {
	replaced := func(kind string, end JobState, ended time.Duration) *JobStore {
		j := memoJob(kind, end)
		j.UpdatedAt = memoAt(ended)
		s := &JobStore{Jobs: map[string]Job{"5": j}}
		other := "stalled"
		if kind == "stalled" {
			other = "feedback"
		}
		runMemoJob(s, other, JobNoop)
		return s
	}
	old := memoAt(-2 * time.Hour)
	cases := []struct {
		kind  string
		end   JobState
		ended time.Duration
		want  string
	}{
		{"stalled", JobFailed, -2 * time.Hour, "[]"},
		{"stalled", JobCancelled, -2 * time.Hour, "[]"},
		{"stalled", JobNoop, -2 * time.Hour, "[]"},
		{"ci", JobFailed, -2 * time.Hour, "[]"},
		{"ci", JobRetried, -2 * time.Hour, "[]"},
		{"ci", JobNoop, -2 * time.Hour, "[]"},
		{"ci", JobPushed, -2 * time.Hour, "[ci]"},
		{"feedback", JobNoop, -2 * time.Hour, "[]"},
		{"feedback", JobPushed, -2 * time.Hour, "[]"},
		// Failed: only the debounce, as while the record was there.
		{"feedback", JobFailed, -5 * time.Minute, "[]"},
		{"feedback", JobFailed, -31 * time.Minute, "[feedback]"},
		{"review", JobCancelled, -5 * time.Minute, "[]"},
		{"review", JobCancelled, -31 * time.Minute, "[review]"},
		{"rebase", JobFailed, -5 * time.Minute, "[]"},
		{"rebase", JobFailed, -31 * time.Minute, "[rebase]"},
	}
	for _, c := range cases {
		if got := memoIntents(t, memoRM("h1", old, c.kind), replaced(c.kind, c.end, c.ended)); got != c.want {
			t.Errorf("%s %s %s ago: got %s, want %s", c.kind, c.end, -c.ended, got, c.want)
		}
	}
}

// TestMemoWithLeftoverRecord: an ended record of another kind still in the store does not
// bypass a kind's memo, nor add to it once its own debounce is over.
func TestMemoWithLeftoverRecord(t *testing.T) {
	for _, k := range []string{"rebase", "ci", "feedback", "stalled", "review"} {
		left := "feedback"
		if k == "feedback" {
			left = "stalled"
		}
		s := &JobStore{Jobs: map[string]Job{}}
		runMemoJob(s, k, JobNoop)
		runMemoJob(s, left, JobFailed)
		j := s.Jobs["5"]
		j.UpdatedAt = memoAt(-2 * time.Hour)
		s.Jobs["5"] = j
		rm := memoRM("h1", memoAt(-2*time.Hour), k)
		if got := memoIntents(t, rm, s); got != "[]" {
			t.Errorf("%s memo bypassed by a failed %s record: %s", k, left, got)
		}
		s.forget(5, k)
		if got := memoIntents(t, rm, s); got != "["+k+"]" {
			t.Errorf("%s without its memo: got %s", k, got)
		}
	}
}

// TestPutForgetsOwnKindOnly: storing a job drops its kind's memo, wherever it is kept.
func TestPutForgetsOwnKindOnly(t *testing.T) {
	for _, k := range []string{"stalled", "feedback"} {
		s := &JobStore{Jobs: map[string]Job{}}
		runMemoJob(s, "stalled", JobNoop)
		runMemoJob(s, "feedback", JobNoop)
		s.Put(memoJob(k, JobRunning))
		for _, other := range []string{"stalled", "feedback"} {
			if _, ok := s.memo(5, other); ok != (other != k) {
				t.Errorf("Put(%s): %s memo present = %t (%+v)", k, other, ok, s.Cleared)
			}
		}
	}
}

// TestMemoFileFromOlderBinary: a jobs.json with the one memo per PR of older binaries
// keeps it, through a job of another kind and a save and load.
func TestMemoFileFromOlderBinary(t *testing.T) {
	a := stalledApp(t, 5)
	legacy := `{"jobs":{},"cleared":{"5":{"kind":"stalled","state":"noop","stallKey":"K","startedAt":"2026-12-22T09:00:00Z","clearedAt":"2026-12-22T09:11:00Z"}}}`
	if err := os.WriteFile(a.JobsPath, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	s := a.LoadJobs()
	rm := memoRM("h1", memoAt(-2*time.Hour), "stalled", "feedback")
	if got := memoIntents(t, rm, s); got != "[feedback]" {
		t.Fatalf("legacy memo: got %s", got)
	}
	runMemoJob(s, "feedback", JobNoop)
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	s = a.LoadJobs()
	if len(s.Cleared) != 2 {
		t.Fatalf("round trip: %+v", s.Cleared)
	}
	if got := memoIntents(t, rm, s); got != "[]" {
		t.Errorf("after the round trip: got %s", got)
	}
}

// TestMemoFileReadByOlderBinary: an older binary parses the file, finds the latest memo
// where it looks for the one memo, and writes the others back; what it stores under the
// bare number is then the newer of two memos of a kind.
func TestMemoFileReadByOlderBinary(t *testing.T) {
	a := stalledApp(t, 5)
	s := &JobStore{Jobs: map[string]Job{}}
	runMemoJob(s, "stalled", JobNoop)
	runMemoJob(s, "feedback", JobNoop)
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(a.JobsPath)
	if err != nil {
		t.Fatal(err)
	}
	// The store as of 6a3b77c: one memo per PR number.
	type oldMemo struct {
		Kind      string `json:"kind"`
		State     string `json:"state"`
		FailSig   string `json:"failSig,omitempty"`
		StallKey  string `json:"stallKey,omitempty"`
		StartedAt string `json:"startedAt"`
		ClearedAt string `json:"clearedAt"`
	}
	var old struct {
		Jobs    map[string]json.RawMessage `json:"jobs"`
		Cleared map[string]oldMemo         `json:"cleared,omitempty"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatalf("an older binary can't read the file: %v\n%s", err, b)
	}
	if c := old.Cleared["5"]; c.Kind != "feedback" || c.State != "noop" {
		t.Fatalf("the latest memo is not where an older binary looks: %s", b)
	}
	// It runs a stalled job under a new key, and clears it.
	old.Cleared["5"] = oldMemo{Kind: "stalled", State: "noop", StallKey: "K9"}
	if b, err = json.Marshal(old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.JobsPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	s = a.LoadJobs()
	rm := memoRM("h1", "", "stalled")
	if got := memoIntents(t, rm, s); got != "[stalled]" {
		t.Errorf("the older memo of the kind won: %s", got)
	}
	rm.StalledSelf[0].Key = "K9"
	if got := memoIntents(t, rm, s); got != "[]" {
		t.Errorf("the newer memo of the kind doesn't block: %s", got)
	}
}

// TestMemoUnknownKind: an empty memo, or one of a kind this binary doesn't know, blocks
// nothing and is no obstacle to storing others.
func TestMemoUnknownKind(t *testing.T) {
	all := []string{"rebase", "ci", "feedback", "stalled", "review"}
	for _, c := range []ClearedJob{{}, {Kind: "future", State: JobNoop, StallKey: "K", FailSig: "S"}} {
		for _, k := range all {
			s := &JobStore{Jobs: map[string]Job{}, Cleared: map[string]ClearedJob{"5": c}}
			rm := memoRM("h1", memoAt(-2*time.Hour), k)
			if got := memoIntents(t, rm, s); got != "["+k+"]" {
				t.Errorf("memo %+v, %s: got %s", c, k, got)
			}
			runMemoJob(s, k, JobNoop)
			if got := memoIntents(t, rm, s); got != "[]" {
				t.Errorf("memo %+v, after a %s job: got %s", c, k, got)
			}
		}
	}
}
