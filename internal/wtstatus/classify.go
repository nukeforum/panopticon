// Package wtstatus puts every linked git worktree into exactly one state —
// dangling, in-use, wip, merged, dead or parked — and plans the cleanup of the
// removable ones. It backs `panopticon worktrees`, the standalone
// `worktree-status` binary, and the state shown on each SELF row's worktree line.
//
// Nothing is stored: every state is derived on each run from signals that can't
// go stale (process cwds, git and Claude Code transcript mtimes, PR state, git
// ancestry). See README.md § "Worktree status".
package wtstatus

import (
	"fmt"
	"strings"
	"time"
)

// State is a worktree's classification. States lists them in precedence order.
type State string

const (
	Dangling State = "dangling"
	InUse    State = "in-use"
	WIP      State = "wip"
	Merged   State = "merged"
	Dead     State = "dead"
	Parked   State = "parked"
)

// States is every State, in the order Classify tests them (and reports group them).
var States = []State{Dangling, InUse, WIP, Merged, Dead, Parked}

// ParseState returns the State named s, or an error naming the valid ones.
func ParseState(s string) (State, error) {
	for _, st := range States {
		if string(st) == s {
			return st, nil
		}
	}
	names := make([]string, len(States))
	for i, st := range States {
		names[i] = string(st)
	}
	return "", fmt.Errorf("unknown state %q (want one of %s)", s, strings.Join(names, ", "))
}

// PR states as gh reports them.
const (
	PROpen   = "OPEN"
	PRMerged = "MERGED"
	PRClosed = "CLOSED"
)

// Facts is everything Classify needs about one worktree, gathered up front so
// that Classify stays a pure function.
type Facts struct {
	Repo     string `json:"repo"`             // primary worktree of the owning repo; "" for an orphan
	Path     string `json:"path"`             // worktree directory
	Branch   string `json:"branch,omitempty"` // "" when detached, or for an orphan
	Head     string `json:"head,omitempty"`
	Orphan   bool   `json:"orphan"`   // a directory under the root that no repo registered
	Missing  bool   `json:"missing"`  // registered, but the directory is gone
	Prunable bool   `json:"prunable"` // git reports the registration as broken
	Locked   bool   `json:"locked"`

	Holders      []string  `json:"holders,omitempty"`      // "pid:command" with cwd inside
	LastActivity time.Time `json:"last_activity,omitzero"` // zero when unknown

	Dirty    int  `json:"dirty"`    // changed + untracked file count
	Unpushed int  `json:"unpushed"` // commits reachable from HEAD but from no remote ref
	InBase   bool `json:"in_base"`  // HEAD is an ancestor of the base branch

	PRState  string `json:"pr_state,omitempty"` // PROpen | PRMerged | PRClosed | ""
	PRNumber int    `json:"pr_number,omitempty"`
	// PRHeadContainsHead: HEAD is the PR's head commit or an ancestor of it, so
	// nothing here postdates what the PR merged.
	PRHeadContainsHead bool `json:"pr_head_contains_head"`
}

// Verdict is a State plus the human reason for it.
type Verdict struct {
	State  State  `json:"state"`
	Reason string `json:"reason"`
}

// Thresholds tunes Classify's time-based rules.
type Thresholds struct {
	Active time.Duration // activity more recent than this counts as in-use
	Idle   time.Duration // a clean, pushed worktree with no PR idle this long is dead
}

// DefaultThresholds: 2 hours active, 14 days idle.
var DefaultThresholds = Thresholds{Active: 2 * time.Hour, Idle: 14 * 24 * time.Hour}

// Classify returns f's state. The first matching rule wins, and the order is
// the safety argument: any sign of life (dangling aside) or of unsaved work is
// caught before merged or dead is considered.
func Classify(f Facts, now time.Time, th Thresholds) Verdict {
	switch {
	case f.Orphan:
		return Verdict{Dangling, "orphan directory: no repo has it registered"}
	case f.Missing || f.Prunable:
		return Verdict{Dangling, "registered, but its directory is missing or broken"}
	case len(f.Holders) > 0:
		return Verdict{InUse, "process cwd: " + strings.Join(first(f.Holders, 3), ", ")}
	case f.Locked:
		return Verdict{InUse, "locked with git worktree lock"}
	}
	known := !f.LastActivity.IsZero()
	idle := now.Sub(f.LastActivity)
	if known && idle < th.Active {
		return Verdict{InUse, fmt.Sprintf("active %.1fh ago", idle.Hours())}
	}
	if f.Dirty > 0 {
		return Verdict{WIP, fmt.Sprintf("%d uncommitted file(s)", f.Dirty)}
	}
	if f.PRState == PRMerged && f.PRHeadContainsHead {
		return Verdict{Merged, fmt.Sprintf("PR #%d merged", f.PRNumber)}
	}
	if f.InBase {
		// A fresh branch with no commits yet is also "in base": give it the idle
		// window before calling it finished.
		if f.Branch != "" && f.PRState == "" && known && idle < th.Idle {
			return Verdict{Parked, "no commits beyond base yet, idle " + days(idle)}
		}
		return Verdict{Merged, "HEAD is already in the base branch"}
	}
	if f.Unpushed > 0 {
		why := ""
		if f.PRState == PRMerged {
			why = fmt.Sprintf(" after merged PR #%d", f.PRNumber)
		}
		return Verdict{WIP, fmt.Sprintf("%d commit(s) on no remote%s", f.Unpushed, why)}
	}
	switch f.PRState {
	case PRClosed:
		return Verdict{Dead, fmt.Sprintf("PR #%d closed unmerged; all commits pushed", f.PRNumber)}
	case PROpen:
		return Verdict{Parked, fmt.Sprintf("PR #%d open", f.PRNumber)}
	}
	if !known {
		return Verdict{Dead, "no PR, idle unknown, all commits pushed"}
	}
	if idle >= th.Idle {
		return Verdict{Dead, "no PR, idle " + days(idle) + ", all commits pushed"}
	}
	return Verdict{Parked, "no PR, idle " + days(idle)}
}

func days(d time.Duration) string { return fmt.Sprintf("%.0fd", d.Hours()/24) }

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
