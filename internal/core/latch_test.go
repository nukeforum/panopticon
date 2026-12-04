package core

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormalizeStatus(t *testing.T) {
	cases := []struct {
		name string
		st   fixStatus
		want JobState
	}{
		{"prepared→ready", fixStatus{Status: "prepared", Summary: "prepared the branch"}, JobReadyReview},
		{"resolved→ready", fixStatus{Status: "resolved"}, JobReadyReview},
		{"done+diff→ready", fixStatus{Status: "done", Diff: "d"}, JobReadyReview},
		{"ok→ready", fixStatus{Status: "ok", Summary: "s"}, JobReadyReview},
		{"unknown+summary→ready", fixStatus{Status: "wibble", Summary: "did work"}, JobReadyReview},
		{"unknown+question→needs_input", fixStatus{Status: "wibble", Question: "which?"}, JobNeedsInput},
		{"needs_input+question→needs_input", fixStatus{Status: "needs_input", Question: "q"}, JobNeedsInput},
		{"needs_input+no-question+work→ready", fixStatus{Status: "needs_input", Summary: "s"}, JobReadyReview},
		{"needs_input+nothing→failed", fixStatus{Status: "needs_input"}, JobFailed},
		{"pushed→pushed", fixStatus{Status: "pushed"}, JobPushed},
		{"retried→retried", fixStatus{Status: "retried", Summary: "flaky"}, JobRetried},
		{"failed→failed", fixStatus{Status: "failed", Summary: "nope"}, JobFailed},
		{"empty→failed", fixStatus{Status: ""}, JobFailed},
		// The production case: a session resumed mid-conversation (told to push
		// outside the original prompt's exact wording) reports the ambiguous
		// English word "done" instead of the literal "pushed" — Pushed:true must
		// still land it on JobPushed, not the ready-review reading "done" would
		// otherwise get (see "done+diff→ready" above, where Pushed is unset).
		{"done+pushed→pushed", fixStatus{Status: "done", Summary: "pushed commit abc123 to origin", Pushed: true}, JobPushed},
		{"unknown+pushed→pushed", fixStatus{Status: "wibble", Pushed: true}, JobPushed},
		// Pushed does not override an explicit, unambiguous negative/blocking signal.
		{"failed+pushed→failed", fixStatus{Status: "failed", Pushed: true}, JobFailed},
		{"needs_input+question+pushed→needs_input", fixStatus{Status: "needs_input", Question: "q", Pushed: true}, JobNeedsInput},
	}
	for _, c := range cases {
		if got := NormalizeStatus(c.st); got != c.want {
			t.Errorf("%s: NormalizeStatus=%s want %s", c.name, got, c.want)
		}
	}
}

// The exact production failure: a resumed session reported status "prepared".
func TestApplyFixOutcomePreparedNotFailed(t *testing.T) {
	a := stubApp(t, "confirm")
	j := a.applyFixOutcome(Job{Number: 37}, fixStatus{Status: "prepared", Summary: "prepared the branch for review", Workspace: "/tmp/wt"})
	if j.State != JobReadyReview {
		t.Fatalf("'prepared' must normalize to ready_review, got %s (err=%q)", j.State, j.Error)
	}
	if j.Summary == "" || j.Workspace != "/tmp/wt" {
		t.Errorf("summary/workspace not surfaced: %+v", j)
	}
}

// TestWorkDirGuardsMissingWorkspace is the regression for the observed crash
// `chdir <workspace>: no such file or directory`: a delegated worktree can be torn
// down between turns, so a stale (nonexistent) Workspace must NOT be used as the
// spawn cwd — it falls back to the clone hint, else "" (inherit).
func TestWorkDirGuardsMissingWorkspace(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live")
	clone := filepath.Join(dir, "clone")
	for _, d := range []string{live, clone} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gone := filepath.Join(dir, "gone") // never created

	a := newTestApp(dir)

	// existing workspace → used as-is.
	if got := a.workDir(Job{Workspace: live}); got != live {
		t.Errorf("existing workspace should be used, got %q", got)
	}
	// missing workspace, no clone → "" (inherit), NOT the dead path.
	a.ClonePath = ""
	if got := a.workDir(Job{Workspace: gone}); got != "" {
		t.Errorf("missing workspace with no clone should yield \"\", got %q", got)
	}
	// missing workspace, existing clone → clone.
	a.ClonePath = clone
	if got := a.workDir(Job{Workspace: gone}); got != clone {
		t.Errorf("missing workspace should fall back to clone, got %q", got)
	}
}

// TestApplyFixOutcomePushedOverridesAmbiguousWord is the exact production incident
// (job #36989): resumed mid-conversation and told to push outside the original
// prompt's exact wording, the session reported status "done" (not the literal
// "pushed"). Before Pushed existed, "done" normalized to ready_review — the mux
// badge kept telling the operator to "steer/push" a branch that was, in fact,
// already pushed. With the session also setting "pushed":true, the job must land
// on JobPushed.
func TestApplyFixOutcomePushedOverridesAmbiguousWord(t *testing.T) {
	a := stubApp(t, "confirm")
	j := a.applyFixOutcome(Job{Number: 36989, State: JobNeedsInput}, fixStatus{
		Status:    "done",
		Summary:   "Pushed commit aac49dee22a to jdoe/ABC-123-example-feature (PR #36989)...",
		Workspace: "/home/jdoe/worktrees/example (branch jdoe/ABC-123-example-feature, pushed to origin)",
		Pushed:    true,
	})
	if j.State != JobPushed {
		t.Fatalf("pushed:true must win over the ambiguous 'done' status, got %s", j.State)
	}
}

// TestApplyReportedStatus: the per-tick artifact sweep flips a needs_input job to
// ready_review the moment the session reports a terminal status (e.g. a no-change
// "prepared" run) — without waiting for the session to end.
func TestApplyReportedStatus(t *testing.T) {
	a := newTestApp(t.TempDir())
	j := Job{Number: 42, State: JobNeedsInput, Question: "which side wins?"}

	// No status file this turn → unchanged, not applied.
	if got, ok := a.ApplyReportedStatus(j); ok || got.State != JobNeedsInput {
		t.Fatalf("no status file → unchanged/false, got %s ok=%v", got.State, ok)
	}

	// Session reports a terminal "prepared" (nothing to change) → ready_review.
	if err := os.WriteFile(a.StatusFilePath(42), []byte(`{"status":"prepared","summary":"no changes needed; already addressed at HEAD"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := a.ApplyReportedStatus(j)
	if !ok || got.State != JobReadyReview {
		t.Fatalf("prepared status → ready_review/true, got %s ok=%v", got.State, ok)
	}
}

// TestApplyReportedStatusUnchangedReport: a status file outlives its report, so the sweep
// folds the same report every tick. Only the first fold is a change; later ones must say
// "unchanged" so the caller does not re-Put (and restamp UpdatedAt on) the job.
func TestApplyReportedStatusUnchangedReport(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.StatusFilePath(42), []byte(`{"status":"failed","summary":"buildkite tools denied"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	j, ok := a.ApplyReportedStatus(Job{Number: 42, Kind: "ci", State: JobRunning})
	if !ok || j.State != JobFailed {
		t.Fatalf("first fold should fail the job and report a change: ok=%v %+v", ok, j)
	}
	again, ok := a.ApplyReportedStatus(j)
	if ok {
		t.Errorf("re-folding the same report must report no change")
	}
	if !reflect.DeepEqual(again, j) {
		t.Errorf("re-folding the same report must leave the job alone:\n got %+v\nwant %+v", again, j)
	}
}
