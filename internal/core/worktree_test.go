package core

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"panopticon/internal/wtstatus"
)

// TestParseWorktreePorcelain covers the branch->path extraction: a checked-out
// branch maps to its path, detached and bare entries are skipped, and empty output
// yields nil.
func TestParseWorktreePorcelain(t *testing.T) {
	out := `worktree /Users/x/src/app
HEAD abc123
branch refs/heads/develop

worktree /Users/x/projs/worktrees/vaquita
HEAD def456
branch refs/heads/jdoe/ABC-456-example-fix

worktree /Users/x/projs/worktrees/detached
HEAD 999999
detached

worktree /Users/x/projs/bare
bare
`
	m := parseWorktreePorcelain([]byte(out))
	if got := m["develop"]; got != "/Users/x/src/app" {
		t.Errorf("develop path wrong: %q", got)
	}
	if got := m["jdoe/ABC-456-example-fix"]; got != "/Users/x/projs/worktrees/vaquita" {
		t.Errorf("feature branch path wrong: %q", got)
	}
	if len(m) != 2 {
		t.Errorf("detached/bare entries should be skipped, got %d entries: %v", len(m), m)
	}
	if parseWorktreePorcelain(nil) != nil {
		t.Errorf("empty output should yield nil")
	}
}

// TestWorktreeMapSeam exercises WorktreeMap through the PANOPTICON_WORKTREE_CMD test
// seam (no real git), and confirms an unset clone with no seam yields nil.
func TestWorktreeMapSeam(t *testing.T) {
	t.Setenv("PANOPTICON_WORKTREE_CMD", `printf 'worktree /w/a\nbranch refs/heads/feature-x\n\n'`)
	m := WorktreeMap("")
	if m["feature-x"] != "/w/a" {
		t.Fatalf("seam map wrong: %v", m)
	}

	os.Unsetenv("PANOPTICON_WORKTREE_CMD")
	if WorktreeMap("") != nil {
		t.Errorf("no clone + no seam should yield nil")
	}
	if WorktreeMap(filepath.Join(t.TempDir(), "does-not-exist")) != nil {
		t.Errorf("non-existent clone should yield nil")
	}
}

// TestAbbrevHome rewrites a leading $HOME to ~ and leaves other paths alone.
func TestAbbrevHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	if got := AbbrevHome(filepath.Join(home, "projs", "wt")); got != "~/projs/wt" {
		t.Errorf("home abbrev wrong: %q", got)
	}
	if got := AbbrevHome("/opt/other"); got != "/opt/other" {
		t.Errorf("non-home path should be unchanged: %q", got)
	}
	if got := AbbrevHome(""); got != "" {
		t.Errorf("empty path should be unchanged: %q", got)
	}
}

// TestExpandHome expands a leading ~ (bare or ~/…) to $HOME and round-trips with
// AbbrevHome; other paths are unchanged.
func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	if got := ExpandHome("~/projs/x"); got != filepath.Join(home, "projs", "x") {
		t.Errorf("~/ expansion wrong: %q", got)
	}
	if got := ExpandHome("~"); got != home {
		t.Errorf("bare ~ expansion wrong: %q", got)
	}
	if got := ExpandHome("/abs/path"); got != "/abs/path" {
		t.Errorf("absolute path should be unchanged: %q", got)
	}
	if got := ExpandHome(""); got != "" {
		t.Errorf("empty path should be unchanged: %q", got)
	}
	// Round-trip: Abbrev then Expand returns the original absolute path.
	abs := filepath.Join(home, "projs", "android")
	if got := ExpandHome(AbbrevHome(abs)); got != abs {
		t.Errorf("round-trip failed: %q -> %q", abs, got)
	}
}

// TestWorktreeLeases: a worktree is leased when a process other than self has its cwd in
// it (or below it), or when it is git-worktree-locked. A sibling path sharing a prefix
// is not "inside", self alone does not lease, and a free worktree is absent.
func TestWorktreeLeases(t *testing.T) {
	t.Setenv("PANOPTICON_WORKTREE_CMD", `printf '%s\n' \
		'worktree /w/main' 'branch refs/heads/develop' '' \
		'worktree /w/a' 'branch refs/heads/a' '' \
		'worktree /w/ab' 'branch refs/heads/ab' '' \
		'worktree /w/locked' 'branch refs/heads/l' 'locked' '' \
		'worktree /w/mine' 'branch refs/heads/m' '' \
		'worktree /w/free' 'branch refs/heads/f' ''`)
	procs := func() []wtstatus.Proc {
		return []wtstatus.Proc{
			{PID: "11", Command: "claude", Cwd: "/w/a/app/src"},
			{PID: "99", Command: "panopticon", Cwd: "/w/mine"},
			{PID: "12", Command: "zsh", Cwd: "/elsewhere"},
		}
	}
	got := WorktreeLeases("", procs, "99")
	want := map[string]string{
		"/w/a":      "process cwd: 11:claude",
		"/w/locked": "locked with git worktree lock",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("leases =\n %v\nwant\n %v", got, want)
	}

	t.Setenv("PANOPTICON_WORKTREE_CMD", `printf '%s\n' 'worktree /w/a' 'branch refs/heads/a' ''`)
	if got := WorktreeLeases("", func() []wtstatus.Proc { return nil }, "99"); got != nil {
		t.Errorf("nothing in use should yield nil, got %v", got)
	}

	os.Unsetenv("PANOPTICON_WORKTREE_CMD")
	called := false
	if got := WorktreeLeases("", func() []wtstatus.Proc { called = true; return nil }, "99"); got != nil || called {
		t.Errorf("no clone: want nil without reading the process table, got %v (read=%v)", got, called)
	}
}
