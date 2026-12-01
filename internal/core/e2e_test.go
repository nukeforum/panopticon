package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestE2EStartPollChangeCycle drives start -> poll through the hermetic
// PANOPTICON_COLLECT_CMD facts-JSON seam (no gh, no network).
func TestE2EStartPollChangeCycle(t *testing.T) {
	dir := t.TempDir()
	fixtures := t.TempDir()

	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "tester", "" }
	defer func() { ghLogin = oldLogin }()

	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")

	baseline := `{"generatedAt":"2026-08-13T00:00:00Z","prs":[{"number":1,"authoredByMe":true,"title":"My PR","url":"https://gh/1","isDraft":true,"rd":"REVIEW_REQUIRED","ms":"CLEAN","c":1,"r":1,"lastReview":null,"fails":[],"stale":false,"myLastActivityAt":null,"latestOthersActivityAt":null}]}`
	baseFile := writeFile(t, fixtures, "baseline.json", baseline)
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+baseFile)

	// --- start ---
	a := NewApp(false, false)
	var out, errb bytes.Buffer
	a.Out, a.Err = &out, &errb
	if code := a.RunStart([]string{"--repo", "acme/widgets"}); code != 0 {
		t.Fatalf("start exit %d; err=%s", code, errb.String())
	}
	cfgBytes, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if !strings.Contains(string(cfgBytes), `"repo":"acme/widgets"`) {
		t.Errorf("config repo not pinned: %s", cfgBytes)
	}
	if !strings.Contains(out.String(), "panopticon start — repo acme/widgets") {
		t.Errorf("start header missing: %s", out.String())
	}
	stBytes, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if !strings.Contains(string(stBytes), `"1"`) {
		t.Errorf("baseline state missing PR 1: %s", stBytes)
	}
	if strings.Contains(out.String(), "[notify:dry]") {
		t.Errorf("baseline should not notify: %s", out.String())
	}

	// --- poll: rd flip REVIEW_REQUIRED -> APPROVED ---
	changed := `{"generatedAt":"2026-08-13T01:00:00Z","prs":[{"number":1,"authoredByMe":true,"title":"My PR","url":"https://gh/1","isDraft":false,"rd":"APPROVED","ms":"CLEAN","c":1,"r":1,"lastReview":null,"fails":[],"stale":false,"myLastActivityAt":null,"latestOthersActivityAt":null}]}`
	changedFile := writeFile(t, fixtures, "changed.json", changed)
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+changedFile)

	a2 := NewApp(false, false)
	var out2, errb2 bytes.Buffer
	a2.Out, a2.Err = &out2, &errb2
	if code := a2.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d; err=%s", code, errb2.String())
	}
	s := out2.String()
	if !strings.Contains(s, "Changes this cycle (1)") {
		t.Errorf("expected change-cycle summary: %s", s)
	}
	if !strings.Contains(s, "✅ #1 approved") {
		t.Errorf("expected approved notification line: %s", s)
	}
	if !strings.Contains(s, `[notify:dry] terminal-notifier`) {
		t.Errorf("expected dry-run notifier command: %s", s)
	}
}

// TestE2ECollectCmdBadJSON confirms a malformed facts payload fails gracefully:
// poll exits non-zero, writes last-error.txt, and leaves state untouched.
func TestE2ECollectCmdBadJSON(t *testing.T) {
	dir := t.TempDir()
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "tester", "" }
	defer func() { ghLogin = oldLogin }()

	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_COLLECT_CMD", "echo 'not json at all'")

	a := NewApp(false, false)
	var out, errb bytes.Buffer
	a.Out, a.Err = &out, &errb
	if err := a.WriteConfig(600, "acme/widgets", ""); err != nil {
		t.Fatal(err)
	}
	if code := a.RunPoll(nil); code != 1 {
		t.Fatalf("expected poll exit 1 on bad JSON, got %d", code)
	}
	if !strings.Contains(errb.String(), "collection failed") {
		t.Errorf("expected collection-failed stderr: %s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "panopticon-last-error.txt")); err != nil {
		t.Errorf("expected last-error diagnostics file")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err == nil {
		t.Errorf("state.json should not be written on failure")
	}
}

// TestGatherLoginFailureRecordsDiagnostic: when gh can't resolve the login (e.g. a
// GitHub HTTP 503), the reason AND gh's diagnostic must both land in the last-error
// file — previously the diagnostic was dropped (empty stderr), so the file said
// login resolution failed but not why.
func TestGatherLoginFailureRecordsDiagnostic(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "acme/widgets")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	// No PANOPTICON_COLLECT_CMD → native gh path; ghLogin fails with a diagnostic.
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "?", "gh: No server is currently available (HTTP 503)" }
	defer func() { ghLogin = oldLogin }()

	a := NewApp(false, false)
	if a.Repo == "" {
		a.Repo = "acme/widgets"
	}
	if _, err := a.Gather(); err == nil {
		t.Fatal("expected Gather to fail on unresolved login")
	} else if !strings.Contains(err.Error(), "HTTP 503") {
		t.Errorf("Gather error should carry the login diagnostic, got: %v", err)
	}
	b, rerr := os.ReadFile(a.LastErrorFile)
	if rerr != nil {
		t.Fatalf("read last-error file: %v", rerr)
	}
	got := string(b)
	if !strings.Contains(got, "could not resolve login") || !strings.Contains(got, "HTTP 503") {
		t.Errorf("last-error file must record the reason AND the gh 503 diagnostic, got:\n%s", got)
	}
}
