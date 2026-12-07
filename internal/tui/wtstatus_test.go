package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"panopticon/internal/core"
	"panopticon/internal/wtstatus"
)

// TestSelfRowWorktreeState asserts the SELF row's worktree line carries the
// worktree's wtstatus state: with its reason for in-use and wip, bare for parked,
// and nothing at all before the first worktreeStatusMsg arrives.
func TestSelfRowWorktreeState(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 140)
	m.cached.Table1 = []core.Row{
		{Number: 41, Title: "Busy one", URL: "https://gh/41", Branch: "b/busy", Review: "🔴", Merge: "💥"},
		{Number: 42, Title: "Unsaved one", URL: "https://gh/42", Branch: "b/wip", Review: "🔴", Merge: "💥"},
		{Number: 43, Title: "Quiet one", URL: "https://gh/43", Branch: "b/quiet", Review: "🔴", Merge: "💥"},
		{Number: 44, Title: "Unscanned one", URL: "https://gh/44", Branch: "b/new", Review: "🔴", Merge: "💥"},
	}
	m.worktrees = map[string]string{
		"b/busy": "/w/busy", "b/wip": "/w/wip", "b/quiet": "/w/quiet", "b/new": "/w/new",
	}
	next, _ := m.Update(worktreeStatusMsg{status: map[string]wtstatus.Verdict{
		"/w/busy":  {State: wtstatus.InUse, Reason: "process cwd: 1:claude"},
		"/w/wip":   {State: wtstatus.WIP, Reason: "3 uncommitted file(s)"},
		"/w/quiet": {State: wtstatus.Parked, Reason: "PR #43 open"},
	}})
	m = next.(Model)
	m.expanded = secSelf

	lines := strings.Split(m.render(), "\n")
	under := func(title string) string {
		i := rowIndex(lines, title)
		if i < 0 {
			t.Fatalf("row %q not found", title)
		}
		return strippedOut(lines[i+1])
	}
	if got := under("Busy one"); !strings.Contains(got, "/w/busy · in-use: process cwd: 1:claude") {
		t.Errorf("busy: %q", got)
	}
	if got := under("Unsaved one"); !strings.Contains(got, "/w/wip · wip: 3 uncommitted file(s)") {
		t.Errorf("wip: %q", got)
	}
	if got := under("Quiet one"); !strings.Contains(got, "/w/quiet · parked") || strings.Contains(got, "PR #43") {
		t.Errorf("parked: %q, want the bare state", got)
	}
	if got := under("Unscanned one"); strings.Contains(got, "·") {
		t.Errorf("unscanned: %q, want the path alone", got)
	}
}

func TestWorktreeStatusCmdNeedsCloneAndWorktrees(t *testing.T) {
	rows := []core.Row{{Number: 1, Branch: "b"}}
	if worktreeStatusCmd("", map[string]string{"b": "/w"}, rows) != nil {
		t.Error("no clone: want no command")
	}
	if worktreeStatusCmd("/clone", nil, rows) != nil {
		t.Error("no worktrees: want no command")
	}
	if worktreeStatusCmd("/clone", map[string]string{"other": "/w"}, rows) != nil {
		t.Error("no SELF row has a worktree: want no command")
	}
	if worktreeStatusCmd("/clone", map[string]string{"b": "/w"}, rows) == nil {
		t.Error("a SELF row with a worktree: want a command")
	}
}

// TestClassifySelfWorktrees runs the real scan on a temp repo: a SELF row's clean,
// pushed, long-idle worktree is parked (its PR is open), never dead; a worktree no
// SELF row points at is not scanned.
func TestClassifySelfWorktrees(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t", "GIT_CONFIG_GLOBAL": "/dev/null"} {
		t.Setenv(k, v)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command(args[0], args[1:]...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	bare, repo := filepath.Join(root, "o.git"), filepath.Join(root, "repo")
	run(root, "git", "init", "-q", "--bare", "-b", "develop", bare)
	run(root, "git", "clone", "-q", bare, repo)
	run(repo, "git", "commit", "-q", "--allow-empty", "-m", "base")
	run(repo, "git", "push", "-q", "origin", "HEAD:develop")
	mine, other := filepath.Join(root, "mine"), filepath.Join(root, "other")
	run(repo, "git", "worktree", "add", "-q", "-b", "b/mine", mine)
	run(mine, "git", "commit", "-q", "--allow-empty", "-m", "work")
	run(mine, "git", "push", "-q", "-u", "origin", "b/mine")
	run(repo, "git", "worktree", "add", "-q", "-b", "b/other", other)
	old := time.Now().Add(-60 * 24 * time.Hour)
	for _, n := range []string{"index", "HEAD", "logs/HEAD"} {
		_ = os.Chtimes(filepath.Join(repo, ".git", "worktrees", "mine", n), old, old)
	}

	sc := &wtstatus.Scanner{ClaudeProjects: filepath.Join(root, "none"), Parallel: 2}
	got := classifySelfWorktrees(sc, repo,
		map[string]string{"b/mine": mine, "b/other": other},
		[]core.Row{{Number: 7, Branch: "b/mine"}}, time.Now())
	if len(got) != 1 {
		t.Fatalf("got %v, want only the SELF row's worktree", got)
	}
	if v := got[mine]; v.State != wtstatus.Parked || !strings.Contains(v.Reason, "#7") {
		t.Errorf("mine: %+v, want parked on open PR #7", v)
	}
	if classifySelfWorktrees(sc, filepath.Join(root, "nope"), map[string]string{"b/mine": mine},
		[]core.Row{{Number: 7, Branch: "b/mine"}}, time.Now()) != nil {
		t.Error("a scan error should yield nil")
	}
}
