package tui

import (
	"strings"
	"testing"

	"panopticon/internal/core"
)

// TestSelfRowWorktreeLine asserts each SELF PR row carries a dimmed second line: the
// worktree path for a branch that has one (home abbreviated to ~), and "(no worktree)"
// for a branch that does not.
func TestSelfRowWorktreeLine(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	m.cached.Table1 = []core.Row{
		{Number: 41, Title: "Has a worktree", URL: "https://gh/41", Branch: "jdoe/ABC-1", Review: "🔴", Merge: "💥"},
		{Number: 37, Title: "No worktree", URL: "https://gh/37", Branch: "jdoe/ABC-2", Review: "✅", Merge: "🟢"},
	}
	m.worktrees = map[string]string{"jdoe/ABC-1": "/Users/x/projs/worktrees/vaquita"}
	m.expanded = secSelf

	lines := strings.Split(m.render(), "\n")
	i41 := rowIndex(lines, "Has a worktree")
	i37 := rowIndex(lines, "No worktree")
	if i41 < 0 || i37 < 0 {
		t.Fatalf("SELF rows not found (%d/%d)", i41, i37)
	}
	// The worktree path (present) sits on the line directly below its title row.
	if !strings.Contains(strippedOut(lines[i41+1]), "/projs/worktrees/vaquita") {
		t.Errorf("expected the worktree path under #41, got %q", lines[i41+1])
	}
	// The branch with no worktree shows "(no worktree)".
	if !strings.Contains(strippedOut(lines[i37+1]), "(no worktree)") {
		t.Errorf("expected \"(no worktree)\" under #37, got %q", lines[i37+1])
	}
}

// TestSelfRowWorktreeNilMap confirms a nil worktree map (no clone configured) degrades
// to "(no worktree)" on every SELF row rather than panicking.
func TestSelfRowWorktreeNilMap(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	m.worktrees = nil
	m.expanded = secSelf
	out := strippedOut(m.render())
	if !strings.Contains(out, "(no worktree)") {
		t.Errorf("nil worktree map should render \"(no worktree)\": %q", out)
	}
}
