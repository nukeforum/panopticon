package tui

import (
	"os"
	"strings"
	"testing"
	"time"

	"panopticon/internal/core"
)

// writeExec drops an executable script at path (0o755), failing the test on error.
func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// waitFor polls cond every 5ms up to d, failing the test if it never holds.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", d)
}

// TestJobLivenessBadge exercises the pure state→badge classification: a live session
// shows the live badge; an in-progress non-beg job with no session shows the stalled
// marker; user-waiting and terminal states (and beg jobs) show neither.
func TestJobLivenessBadge(t *testing.T) {
	if b := jobLivenessBadge(false, true, core.Job{Kind: "rebase", State: core.JobRunning}); !strings.Contains(b, "● live") {
		t.Errorf("a live session should show the live badge, got %q", b)
	}
	for _, s := range []core.JobState{core.JobQueued, core.JobRunning, core.JobPushing} {
		b := jobLivenessBadge(false, false, core.Job{Kind: "rebase", State: s})
		if !strings.Contains(b, "no live session") {
			t.Errorf("%s with no session should show the stalled marker, got %q", s, b)
		}
	}
	for _, s := range []core.JobState{core.JobNeedsInput, core.JobReadyReview, core.JobPushed, core.JobRetried, core.JobFailed, core.JobCancelled} {
		if b := jobLivenessBadge(false, false, core.Job{Kind: "rebase", State: s}); b != "" {
			t.Errorf("%s should show no liveness badge, got %q", s, b)
		}
	}
	// beg jobs never register a session, so an in-progress beg must NOT show a stalled
	// marker (it would be a permanent false positive).
	if b := jobLivenessBadge(false, false, core.Job{Kind: "beg", State: core.JobRunning}); b != "" {
		t.Errorf("in-progress beg job should show no stalled marker, got %q", b)
	}
}

// TestStartupReconcilesOrphanedRunningJob: NewModel, reading a scratch jobs.json that
// holds a running + a pushing job, reconciles both to failed (clearable, restart
// reason), leaves needs_input / ready_review untouched, surfaces an action-bar note,
// and persists the reconciled store to disk.
func TestStartupReconcilesOrphanedRunningJob(t *testing.T) {
	a := styleApp(t, false) // scratch PANOPTICON_DIR
	s := a.LoadJobs()
	s.Put(core.Job{Number: 41, Kind: "rebase", State: core.JobRunning, Summary: "rebasing"})
	s.Put(core.Job{Number: 42, Kind: "feedback", State: core.JobPushing, Summary: "pushing"})
	s.Put(core.Job{Number: 43, Kind: "rebase", State: core.JobNeedsInput, Question: "which side?"})
	s.Put(core.Job{Number: 44, Kind: "rebase", State: core.JobReadyReview, Summary: "prepared"})
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}

	m := NewModel(a, 0, 600)

	for _, n := range []int{41, 42} {
		j, ok := m.jobs.Get(n)
		if !ok || j.State != core.JobFailed {
			t.Errorf("#%d should be reconciled to failed, got ok=%v state=%s", n, ok, j.State)
		}
		if !j.IsTerminal() {
			t.Errorf("#%d should be terminal (clearable) after reconciliation", n)
		}
		if !strings.Contains(j.Error, "restarted") {
			t.Errorf("#%d should carry the restart reason, got %q", n, j.Error)
		}
	}
	if j, _ := m.jobs.Get(43); j.State != core.JobNeedsInput {
		t.Errorf("needs_input must survive a restart, got %s", j.State)
	}
	if j, _ := m.jobs.Get(44); j.State != core.JobReadyReview {
		t.Errorf("ready_review must survive a restart, got %s", j.State)
	}
	if !strings.Contains(m.transientMsg, "reconciled") {
		t.Errorf("startup should surface a reconciliation note as a transient, got %q", m.transientMsg)
	}
	// The reconciled store must be persisted (a fresh load from disk reflects it).
	if j, _ := a.LoadJobs().Get(41); j.State != core.JobFailed {
		t.Errorf("reconciled store must be persisted to disk; #41 = %s", j.State)
	}
}
