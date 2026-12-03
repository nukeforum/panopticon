package wtstatus

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Row is a worktree's facts with its verdict.
type Row struct {
	Facts
	Verdict
}

// Step is one unit of cleanup. Remove steps delete a worktree (and its branch,
// if any); a prune step runs `git worktree prune` in Repo.
type Step struct {
	Repo   string
	Path   string // "" for a prune step
	Branch string
	State  State
}

// Cmds is the git commands the step runs, in order.
func (s Step) Cmds() [][]string {
	if s.Path == "" {
		return [][]string{{"git", "-C", s.Repo, "worktree", "prune"}}
	}
	c := [][]string{{"git", "-C", s.Repo, "worktree", "remove", s.Path}}
	// merged: its content is in base. dead: every commit is on a remote
	// (Unpushed == 0 is part of the dead rule), so the branch is recoverable.
	if s.Branch != "" {
		c = append(c, []string{"git", "-C", s.Repo, "branch", "-D", s.Branch})
	}
	return c
}

// Removable is the default set of states GC acts on.
var Removable = []State{Merged, Dead, Dangling}

// Plan returns the cleanup for rows in the given states. Orphan directories
// are never deleted (only reported), and in-use, wip and parked worktrees are
// never touched whatever states says.
func Plan(rows []Row, states []State) []Step {
	want := map[State]bool{}
	for _, s := range states {
		if s == Merged || s == Dead || s == Dangling {
			want[s] = true
		}
	}
	var steps []Step
	prune := map[string]bool{}
	for _, r := range rows {
		if !want[r.State] {
			continue
		}
		if r.State == Dangling {
			if !r.Orphan {
				prune[r.Repo] = true
			}
			continue
		}
		steps = append(steps, Step{Repo: r.Repo, Path: r.Path, Branch: r.Branch, State: r.State})
	}
	repos := make([]string, 0, len(prune))
	for r := range prune {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	for _, r := range repos {
		steps = append(steps, Step{Repo: r, State: Dangling})
	}
	return steps
}

// Recheck reports, just before a removal, why the worktree is no longer safe to
// remove ("" when it still is). The scan can be minutes old by then.
type Recheck func(Step) string

// LiveRecheck re-reads the signals that can change in minutes: processes with
// their cwd inside (process table refreshed at most every refresh), and git or
// Claude activity within th.Active. Uncommitted changes need no recheck:
// `git worktree remove` refuses a dirty worktree by itself.
func (s *Scanner) LiveRecheck(th Thresholds, refresh time.Duration, now func() time.Time) Recheck {
	var readAt time.Time
	var subagents map[string]time.Time
	commons := map[string]map[string]string{} // repo -> admin dirs
	return func(st Step) string {
		if st.Path == "" {
			return ""
		}
		// lsof and the subagent-transcript glob each cost about a second on a
		// busy machine: share one read across the steps of a refresh window.
		if now().Sub(readAt) > refresh {
			s.Procs, subagents, readAt = s.ReadProcs(), s.subagentTranscripts(), now()
		}
		for _, p := range s.Procs {
			if p.Cwd == st.Path || strings.HasPrefix(p.Cwd, st.Path+"/") {
				return "process cwd: " + p.PID + ":" + p.Command
			}
		}
		admins, ok := commons[st.Repo]
		if !ok {
			if c, err := gitOut(st.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
				admins = adminDirs(strings.TrimSpace(c))
			}
			commons[st.Repo] = admins
		}
		last := latest(adminActivity(admins[st.Path]), s.transcript(st.Path),
			subagents[filepath.Base(st.Path)])
		if !last.IsZero() && now().Sub(last) < th.Active {
			return fmt.Sprintf("became active %.0fm ago", now().Sub(last).Minutes())
		}
		return ""
	}
}

// Apply runs steps in order, logging each command to log. A step whose recheck
// objects is skipped, and a failed `worktree remove` skips that step's branch
// deletion. It returns how many steps were skipped or failed.
func Apply(steps []Step, recheck Recheck, log io.Writer) (skipped, failed int) {
	for i, st := range steps {
		if recheck != nil {
			if why := recheck(st); why != "" {
				fmt.Fprintf(log, "[%d/%d] skip %s: %s\n", i+1, len(steps), st.Path, why)
				skipped++
				continue
			}
		}
		for _, c := range st.Cmds() {
			fmt.Fprintf(log, "[%d/%d] %s\n", i+1, len(steps), strings.Join(c, " "))
			out, err := exec.Command(c[0], c[1:]...).CombinedOutput()
			if err != nil {
				fmt.Fprintf(log, "  FAILED: %v: %s\n", err, strings.TrimSpace(string(out)))
				failed++
				break
			}
		}
	}
	return skipped, failed
}
