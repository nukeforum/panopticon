package tui

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
	"panopticon/internal/wtstatus"
)

// worktreeStatusMsg carries the classification of the SELF rows' worktrees,
// keyed by worktree path. It arrives after the collectDoneMsg that resolved those
// worktrees: classifying runs `git status` in each, which takes seconds on a big
// repo, so it runs as its own command instead of delaying the PR refresh.
type worktreeStatusMsg struct {
	status map[string]wtstatus.Verdict
}

// worktreeStatusCmd classifies the worktrees of the given SELF rows in clone.
func worktreeStatusCmd(clone string, worktrees map[string]string, rows []core.Row) tea.Cmd {
	if clone == "" || len(worktrees) == 0 {
		return nil
	}
	// With no SELF row in a worktree there is nothing to classify, and making the
	// scanner reads the whole process table.
	if !slices.ContainsFunc(rows, func(r core.Row) bool { return worktrees[r.Branch] != "" }) {
		return nil
	}
	return func() tea.Msg {
		return worktreeStatusMsg{status: classifySelfWorktrees(wtstatus.NewScanner(false),
			clone, worktrees, rows, time.Now())}
	}
}

// classifySelfWorktrees runs the wtstatus scan for just the SELF rows' worktrees.
// Every SELF row is an open PR, which panopticon already knows, so the scan's PR
// lookup is answered from rows instead of gh: these worktrees can then come out
// in-use, wip or parked, never merged or dead. A scan error yields nil, and the
// rows show their paths without a state.
func classifySelfWorktrees(sc *wtstatus.Scanner, clone string, worktrees map[string]string,
	rows []core.Row, now time.Time) map[string]wtstatus.Verdict {
	only := map[string]bool{}
	open := map[string]wtstatus.PR{}
	for _, r := range rows {
		if p := worktrees[r.Branch]; p != "" {
			only[p] = true
			open[r.Branch] = wtstatus.PR{HeadRefName: r.Branch, State: wtstatus.PROpen, Number: r.Number}
		}
	}
	if len(only) == 0 {
		return nil
	}
	sc.PRs = func(string, []string) map[string]wtstatus.PR { return open }
	facts, err := sc.Repo(clone, only)
	if err != nil {
		return nil
	}
	out := make(map[string]wtstatus.Verdict, len(facts))
	for _, f := range facts {
		out[f.Path] = wtstatus.Classify(f, now, wtstatus.DefaultThresholds)
	}
	return out
}

// worktreeStateSuffix is the " · state" tail of a SELF row's worktree line: the
// reason too for in-use (who is in it) and wip (what is unsaved), and the state
// alone otherwise, since parked is the expected state of an open PR.
func worktreeStateSuffix(v wtstatus.Verdict, ok bool) string {
	if !ok {
		return ""
	}
	if v.State == wtstatus.InUse || v.State == wtstatus.WIP || v.State == wtstatus.Dangling {
		return " · " + string(v.State) + ": " + v.Reason
	}
	return " · " + string(v.State)
}
