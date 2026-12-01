package core

import (
	"os"
	"path/filepath"
	"testing"
)

// TestParseWorktreePorcelain covers the branch->path extraction: a checked-out
// branch maps to its path, detached and bare entries are skipped, and empty output
// yields nil.
func TestParseWorktreePorcelain(t *testing.T) {
	out := `worktree /Users/x/projs/android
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
	if got := m["develop"]; got != "/Users/x/projs/android" {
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
