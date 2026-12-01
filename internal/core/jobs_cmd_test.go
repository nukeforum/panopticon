package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobsCLIListCancel(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadJobs()
	s.Put(Job{Number: 5, Kind: "rebase", State: JobReadyReview, Branch: "feature", Base: "main",
		Summary: "resolved cleanly", Workspace: "/tmp/wt-5", Diff: "--- a\n+++ b\n@@\n-old\n+new\n"})
	s.Put(Job{Number: 6, Kind: "rebase", State: JobFailed, Error: "conflict too complex"})
	_ = a.SaveJobs(s)

	var out bytes.Buffer
	a.Out = &out
	a.RunJobsList(nil)
	got := out.String()
	if !strings.Contains(got, "#5") || !strings.Contains(got, "ready to review") {
		t.Errorf("jobs list missing ready job: %s", got)
	}
	if !strings.Contains(got, "#6") || !strings.Contains(got, "failed") {
		t.Errorf("jobs list missing failed job: %s", got)
	}

	out.Reset()
	a.RunCancel([]string{"6"})
	if j, _ := a.LoadJobs().Get(6); j.State != JobCancelled {
		t.Errorf("cancel did not persist: %+v", j)
	}
}

// TestPollDoesNotDispatch: poll gathers/renders/persists but dispatches NO remediation
// (jobs are interactive muxed sessions in watch only), regardless of autofix mode, and
// runs no git.
func TestPollDoesNotDispatch(t *testing.T) {
	fakeGhRefs(t)
	gitMarker := installGitShim(t)

	dir := t.TempDir()
	facts := filepath.Join(dir, "facts.json")
	_ = os.WriteFile(facts, []byte(`{"generatedAt":"2026-08-13T00:00:00Z","prs":[{"number":37,"authoredByMe":true,"title":"t","url":"u","isDraft":false,"rd":"","ms":"DIRTY","c":0,"r":0,"lastReview":null,"fails":[],"stale":false,"myLastActivityAt":null,"latestOthersActivityAt":null}]}`), 0o644)

	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	defer func() { ghLogin = oldLogin }()

	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_AUTOFIX", "confirm")
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+facts)

	a := NewApp(false, false)
	var out, errb bytes.Buffer
	a.Out, a.Err = &out, &errb
	if err := a.WriteConfig(600, "acme/widgets", ""); err != nil {
		t.Fatal(err)
	}
	if code := a.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d err=%s", code, errb.String())
	}
	if strings.Contains(out.String(), "Auto-remediation") {
		t.Errorf("poll must not dispatch remediation: %s", out.String())
	}
	if _, ok := a.LoadJobs().Get(37); ok {
		t.Errorf("poll should create no job (dispatch removed)")
	}
	assertNoGit(t, gitMarker)
}

func TestPollOffNoDispatch(t *testing.T) {
	fakeGhRefs(t)

	dir := t.TempDir()
	facts := filepath.Join(dir, "facts.json")
	_ = os.WriteFile(facts, []byte(`{"generatedAt":"x","prs":[{"number":37,"authoredByMe":true,"title":"t","url":"u","ms":"DIRTY"}]}`), 0o644)

	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	defer func() { ghLogin = oldLogin }()

	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_AUTOFIX", "off")
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+facts)

	a := NewApp(false, false)
	var out, errb bytes.Buffer
	a.Out, a.Err = &out, &errb
	if err := a.WriteConfig(600, "acme/widgets", ""); err != nil {
		t.Fatal(err)
	}
	a.RunPoll(nil)
	if strings.Contains(out.String(), "Auto-remediation") {
		t.Errorf("AUTOFIX=off should not dispatch: %s", out.String())
	}
	if _, ok := a.LoadJobs().Get(37); ok {
		t.Errorf("AUTOFIX=off should create no job")
	}
}
