package core

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestSessionTimeoutEnvParsed: PANOPTICON_SESSION_TIMEOUT is honored by NewApp.
func TestSessionTimeoutEnvParsed(t *testing.T) {
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_SESSION_TIMEOUT", "900s")
	a := NewApp(false, false)
	if a.SessionTimeout != 900*time.Second {
		t.Errorf("expected 900s session timeout from env, got %s", a.SessionTimeout)
	}
	// default when unset is 15m.
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_SESSION_TIMEOUT", "")
	a2 := NewApp(false, false)
	if a2.SessionTimeout != 15*time.Minute {
		t.Errorf("expected default 15m session timeout, got %s", a2.SessionTimeout)
	}
}

// ---- clear terminal jobs ----------------------------------------------------

func TestIsTerminalPredicate(t *testing.T) {
	terminal := []JobState{JobPushed, JobRetried, JobFailed, JobCancelled}
	active := []JobState{JobQueued, JobRunning, JobNeedsInput, JobReadyReview, JobPushing}
	for _, s := range terminal {
		if !IsTerminal(s) {
			t.Errorf("%s should be terminal", s)
		}
	}
	for _, s := range active {
		if IsTerminal(s) {
			t.Errorf("%s should NOT be terminal", s)
		}
	}
}

func TestClearTerminalJobs(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{
		"1": {Number: 1, State: JobPushed},
		"2": {Number: 2, State: JobRunning},
		"3": {Number: 3, State: JobFailed},
		"4": {Number: 4, State: JobReadyReview},
		"5": {Number: 5, State: JobCancelled},
	}}
	n := s.ClearTerminalJobs()
	if n != 3 {
		t.Errorf("expected 3 cleared, got %d", n)
	}
	if len(s.Jobs) != 2 {
		t.Errorf("expected 2 survivors, got %d", len(s.Jobs))
	}
	for _, k := range []string{"2", "4"} {
		if _, ok := s.Jobs[k]; !ok {
			t.Errorf("active job %s wrongly cleared", k)
		}
	}
	for _, k := range []string{"1", "3", "5"} {
		if _, ok := s.Jobs[k]; ok {
			t.Errorf("terminal job %s not cleared", k)
		}
	}
}

func TestInProgressProcessState(t *testing.T) {
	inProgress := []JobState{JobQueued, JobRunning, JobPushing}
	notInProgress := []JobState{JobNeedsInput, JobReadyReview, JobPushed, JobRetried, JobFailed, JobCancelled}
	for _, s := range inProgress {
		if !(Job{State: s}).InProgressProcessState() {
			t.Errorf("%s should be an in-progress process state", s)
		}
	}
	for _, s := range notInProgress {
		if (Job{State: s}).InProgressProcessState() {
			t.Errorf("%s should NOT be an in-progress process state", s)
		}
	}
}

// ---- startup reconciliation of restart-orphaned jobs ------------------------

// TestReconcileOrphanedJobs: queued/running/pushing jobs are failed with the restart
// reason (and made non-active/clearable); needs_input, ready_review, and terminal jobs
// survive untouched; the pass is idempotent.
func TestReconcileOrphanedJobs(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{
		"11": {Number: 11, Kind: "rebase", State: JobRunning, Summary: "rebasing"},
		"12": {Number: 12, Kind: "feedback", State: JobPushing},
		"13": {Number: 13, Kind: "rebase", State: JobQueued},
		"20": {Number: 20, Kind: "rebase", State: JobNeedsInput, Question: "which side?"},
		"21": {Number: 21, Kind: "rebase", State: JobReadyReview, Summary: "prepared"},
		"30": {Number: 30, Kind: "rebase", State: JobPushed},
		"31": {Number: 31, Kind: "rebase", State: JobFailed, Error: "boom"},
	}}
	got := s.ReconcileOrphanedJobs(nil)
	if want := []int{11, 12, 13}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reconciled = %v, want %v", got, want)
	}
	for _, n := range []int{11, 12, 13} {
		j, _ := s.Get(n)
		if j.State != JobFailed {
			t.Errorf("#%d should be failed, got %s", n, j.State)
		}
		if j.IsActive() {
			t.Errorf("#%d should no longer be active after reconciliation", n)
		}
		if !strings.Contains(j.Error, "restarted") {
			t.Errorf("#%d error should mention the restart, got %q", n, j.Error)
		}
	}
	if j, _ := s.Get(20); j.State != JobNeedsInput {
		t.Errorf("needs_input must survive a restart, got %s", j.State)
	}
	if j, _ := s.Get(21); j.State != JobReadyReview {
		t.Errorf("ready_review must survive a restart, got %s", j.State)
	}
	if j, _ := s.Get(30); j.State != JobPushed {
		t.Errorf("pushed (terminal) must be untouched, got %s", j.State)
	}
	if j, _ := s.Get(31); j.State != JobFailed || j.Error != "boom" {
		t.Errorf("pre-existing failed must be untouched, got %s/%q", j.State, j.Error)
	}
	if again := s.ReconcileOrphanedJobs(nil); len(again) != 0 {
		t.Errorf("a second pass should reconcile nothing, got %v", again)
	}
}

// TestReconcileOrphanedJobsSparesLiveSessions: a job whose session outlived the previous
// run (live reports true — a Rex block still listed) keeps its running state; one whose
// session is gone is still failed.
func TestReconcileOrphanedJobsSparesLiveSessions(t *testing.T) {
	s := &JobStore{Jobs: map[string]Job{
		"11": {Number: 11, Kind: "rebase", State: JobRunning, RexBlockID: "block:live"},
		"12": {Number: 12, Kind: "rebase", State: JobRunning},
	}}
	got := s.ReconcileOrphanedJobs(func(j Job) bool { return j.RexBlockID != "" })
	if want := []int{12}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reconciled = %v, want %v", got, want)
	}
	if j, _ := s.Get(11); j.State != JobRunning {
		t.Errorf("a live session's job must stay running, got %s", j.State)
	}
}
