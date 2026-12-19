package atc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"panopticon/internal/wtstatus"
)

// Progressive clean-up. A worktree whose pull request has merged is finished, and
// leaving it until the disk is short means one long clean-up with every build held.
// Instead the watcher that sees the merge reports the worktree here (NoteMerged), and
// the service removes it once nothing uses it (MergedSweep). A worktree that is still
// in use, or holds work that is not in the merge, waits and is tried again.

// MergedWorktree is the worktree of a pull request that has merged.
type MergedWorktree struct {
	PR     int    `json:"pr"`
	Repo   string `json:"repo"`   // the clone the worktree belongs to
	Path   string `json:"path"`   // the worktree's folder
	Branch string `json:"branch"` // the pull request's head branch
	Head   string `json:"head"`   // the pull request's last commit
	// Since is when the merge was reported; Waiting is why the last sweep left the
	// worktree where it is ("" before the first sweep).
	Since   float64 `json:"since"`
	Waiting string  `json:"waiting,omitempty"`
	// Partial: git stopped partway through removing it, having already dropped it as a
	// worktree; what is left is a plain folder that the next sweep deletes.
	Partial bool `json:"partial,omitempty"`
}

// Name is the worktree's folder name, which is how ATC knows a worktree.
func (w MergedWorktree) Name() string { return pyBase(strings.TrimRight(w.Path, "/")) }

type mergedOutcome int

const (
	mergedWaiting mergedOutcome = iota // not now; try again
	mergedRemoved                      // the worktree is gone
	mergedDropped                      // no longer this pull request's worktree: forget it
	mergedPartial                      // git dropped the worktree but its folder is still there
)

func (e *Env) loadMerged() []MergedWorktree {
	var list []MergedWorktree
	readJSON(e.mergedPath(), &list)
	return list
}

// NoteMerged is the hook for whoever sees a pull request merge: it puts the worktrees
// in line to be removed. Reporting one twice changes nothing. It removes nothing itself.
func (e *Env) NoteMerged(merged []MergedWorktree) error {
	if !e.Disk.CleanupMerged || len(merged) == 0 {
		return nil
	}
	return e.locked(func() error {
		list := e.loadMerged()
		known := map[string]bool{}
		for _, w := range list {
			known[w.Path] = true
		}
		added := false
		for _, w := range merged {
			w.Path = strings.TrimRight(w.Path, "/")
			if w.Path == "" || w.Repo == "" || w.Branch == "" || known[w.Path] {
				continue
			}
			known[w.Path], added = true, true
			w.Since, w.Waiting = e.Now(), ""
			list = append(list, w)
			if err := e.logEvent("merged", F("worktree", w.Name()), F("pr", w.PR)); err != nil {
				return err
			}
		}
		if !added {
			return nil
		}
		return writeFile(e.mergedPath(), encode(list, true))
	})
}

// claimed says why ATC's board keeps the worktree at path: a session holds or waits
// for it, or a build runs in it.
func (s Snapshot) claimed(path string) string {
	if why := s.HolderOf(path, nil); why != "" {
		return why
	}
	key := pyBase(strings.TrimRight(path, "/"))
	for _, w := range s.Worktrees {
		if w.Key == key && len(w.Queue) > 0 {
			return "session " + w.Queue[0].Name + " is waiting for it"
		}
	}
	return ""
}

// MergedSweep tries each merged worktree in line: one that nothing uses and whose work
// is all in the merge is removed, with its branch; the others wait for the next sweep.
// Each removal, and the first reason a worktree has to wait, is logged and printed.
func (e *Env) MergedSweep(out io.Writer) error {
	pending := e.loadMerged()
	if !e.Disk.CleanupMerged || len(pending) == 0 {
		return nil
	}
	if e.cleaning() != 0 {
		return nil // the full clean-up is removing worktrees: stay out of its way
	}
	type result struct {
		outcome mergedOutcome
		why     string
	}
	results := map[string]result{}
	for _, w := range pending {
		// Read the board afresh for each: removing the one before can take a minute.
		snap, err := e.Snapshot()
		if err != nil {
			return err
		}
		r := result{mergedWaiting, snap.claimed(w.Path)}
		if r.why == "" {
			r.outcome, r.why = e.removeMerged(w)
		}
		results[w.Path] = r
		switch r.outcome {
		case mergedRemoved:
			free, _ := e.DiskSpace(e.Home)
			if err := e.logEvent("cleanup-merged", F("worktree", w.Name()), F("pr", w.PR),
				F("free_gb", round1(float64(free)/gigabyte))); err != nil {
				return err
			}
			if strings.HasPrefix(r.why, "finished after") || strings.HasPrefix(r.why, wtstatus.TracedNote) {
				fmt.Fprintf(out, "CLEANUP removed %s (PR #%d merged): %s\n", w.Name(), w.PR, r.why)
			} else {
				fmt.Fprintf(out, "CLEANUP removed %s (PR #%d merged)\n", w.Name(), w.PR)
			}
		case mergedDropped:
			if err := e.logEvent("cleanup-merged-dropped", F("worktree", w.Name()), F("pr", w.PR), F("why", r.why)); err != nil {
				return err
			}
			fmt.Fprintf(out, "CLEANUP leaves %s (PR #%d) alone: %s\n", w.Name(), w.PR, r.why)
		case mergedPartial:
			if !w.Partial {
				if err := e.logEvent("cleanup-merged-partial", F("worktree", w.Name()), F("pr", w.PR), F("why", r.why)); err != nil {
					return err
				}
				fmt.Fprintf(out, "CLEANUP could not finish removing %s (PR #%d), and will try again: %s\n", w.Name(), w.PR, r.why)
			}
		case mergedWaiting:
			if w.Waiting == "" {
				if err := e.logEvent("cleanup-merged-waiting", F("worktree", w.Name()), F("pr", w.PR), F("why", r.why)); err != nil {
					return err
				}
				fmt.Fprintf(out, "CLEANUP waits to remove %s (PR #%d): %s\n", w.Name(), w.PR, r.why)
			}
		}
	}
	// The list may have grown while the sweep ran: fold the results into it as it is now.
	return e.locked(func() error {
		var keep []MergedWorktree
		for _, w := range e.loadMerged() {
			r, tried := results[w.Path]
			if tried && (r.outcome == mergedRemoved || r.outcome == mergedDropped) {
				continue
			}
			if tried {
				w.Waiting, w.Partial = r.why, r.outcome == mergedPartial
			}
			keep = append(keep, w)
		}
		if len(keep) == 0 {
			if err := os.Remove(e.mergedPath()); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		return writeFile(e.mergedPath(), encode(keep, true))
	})
}

// MergedReport prints the merged worktrees still in line.
func (e *Env) MergedReport(out io.Writer) error {
	pending := e.loadMerged()
	if !e.Disk.CleanupMerged {
		fmt.Fprintln(out, "Removing merged pull requests' worktrees is turned off (disk.cleanup_merged).")
	}
	if len(pending) == 0 {
		fmt.Fprintln(out, "No merged worktree is waiting to be removed.")
		return nil
	}
	for _, w := range pending {
		why := w.Waiting
		if why == "" {
			why = "not tried yet"
		}
		fmt.Fprintf(out, "%-34s PR #%-6d merged %s ago: %s\n", w.Name(), w.PR, minutes(e.Now()-w.Since), why)
	}
	return nil
}

// gitRemover is the real removeMerged: wtstatus decides, with the same rules as the
// full clean-up, and removes, with the same code.
type gitRemover struct {
	now func() time.Time
	// scanner is nil outside tests: each call then reads the live process table.
	scanner *wtstatus.Scanner
	// applier is the zero value outside tests: it runs the real git.
	applier wtstatus.Applier
}

// finish is the second try at a folder the sweep before could not delete: git dropped
// the worktree then, so it is no longer there to be examined, and the mark on the entry
// is all that says the folder was a finished worktree.
func (g gitRemover) finish(w MergedWorktree) (mergedOutcome, string) {
	switch err := wtstatus.RemoveLeftover(w.Repo, w.Path); {
	case errors.Is(err, wtstatus.ErrCheckout):
		return mergedDropped, err.Error()
	case err != nil:
		return mergedPartial, "git stopped partway and the rest could not be deleted: " + err.Error()
	}
	if out, err := exec.Command("git", "-C", w.Repo, "branch", "-D", w.Branch).CombinedOutput(); err != nil {
		return mergedRemoved, wtstatus.FinishedNote + "; its branch is still there: " + strings.TrimSpace(string(out))
	}
	return mergedRemoved, wtstatus.FinishedNote
}

func (g gitRemover) remove(w MergedWorktree) (mergedOutcome, string) {
	if _, err := os.Stat(w.Path); os.IsNotExist(err) {
		return mergedDropped, "its folder is already gone"
	}
	s := g.scanner
	if s == nil {
		s = wtstatus.NewScanner(false)
	}
	// The watcher saw the merge, so the answer gh would give is known. The head commit
	// matters: a worktree with commits the pull request never had is not finished.
	s.PRs = func(string, []string) map[string]wtstatus.PR {
		return map[string]wtstatus.PR{w.Branch: {HeadRefName: w.Branch, HeadRefOid: w.Head, State: wtstatus.PRMerged, Number: w.PR}}
	}
	facts, err := s.Repo(w.Repo, map[string]bool{w.Path: true})
	if err != nil {
		return mergedWaiting, "could not be examined: " + err.Error()
	}
	if len(facts) == 0 && w.Partial {
		return g.finish(w)
	}
	if len(facts) == 0 {
		return mergedDropped, "git no longer has it as a worktree"
	}
	f := facts[0]
	if f.Branch != w.Branch {
		return mergedDropped, fmt.Sprintf("it is on %q now, not the merged branch", f.Branch)
	}
	verdict := wtstatus.Classify(f, g.now(), wtstatus.DefaultThresholds)
	if verdict.State != wtstatus.Merged {
		return mergedWaiting, string(verdict.State) + ": " + verdict.Reason
	}
	return g.take(s, f, verdict)
}

// removeFinished is remove for a worktree with no pull request to go by: it goes only
// if it has no commit that some other branch does not also have, nothing uncommitted,
// and wtstatus finds nothing else against it.
func (g gitRemover) removeFinished(repo, path string) (mergedOutcome, string) {
	s := g.scanner
	if s == nil {
		s = wtstatus.NewScanner(false)
	}
	s.PRs = nil
	facts, err := s.Repo(repo, map[string]bool{path: true})
	if err != nil {
		return mergedWaiting, "could not be examined: " + err.Error()
	}
	if len(facts) == 0 {
		return mergedDropped, "git does not have it as a worktree"
	}
	f := facts[0]
	// A subagent's worktree is usually cut from the branch its parent session is on,
	// not from the base branch. If another branch or remote already holds its HEAD,
	// it has no commit of its own, which is all "in the base branch" is asked for.
	if !f.InBase && f.Head != "" {
		for _, ref := range strings.Fields(git(repo, "", "for-each-ref", "--contains", f.Head, "--format=%(refname)")) {
			if ref != "refs/heads/"+f.Branch {
				f.InBase = true
				break
			}
		}
	}
	// wtstatus gives a new branch with no commits two weeks before calling it
	// finished, in case its work is yet to start. A subagent's is not: once it has
	// sat untouched it holds nothing, so the wait is the "in use" one.
	th := wtstatus.DefaultThresholds
	th.Idle = th.Active
	verdict := wtstatus.Classify(f, g.now(), th)
	if verdict.State != wtstatus.Merged {
		return mergedWaiting, string(verdict.State) + ": " + verdict.Reason
	}
	return g.take(s, f, verdict)
}

// take removes a worktree that has just been judged finished, with its branch.
func (g gitRemover) take(s *wtstatus.Scanner, f wtstatus.Facts, verdict wtstatus.Verdict) (mergedOutcome, string) {
	w := MergedWorktree{Repo: f.Repo, Path: f.Path}
	steps := wtstatus.Plan([]wtstatus.Row{{Facts: f, Verdict: verdict}}, []wtstatus.State{wtstatus.Merged})
	var log strings.Builder
	skipped, failed := g.applier.Apply(steps, s.LiveRecheck(wtstatus.DefaultThresholds, time.Minute, g.now), &log)
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	finished := strings.Contains(log.String(), wtstatus.FinishedNote)
	if skipped+failed > 0 {
		// Git dropped the worktree and then failed. Either its folder could not be
		// deleted, which the next sweep tries again, or only its branch is left.
		if left, err := s.Repo(w.Repo, map[string]bool{w.Path: true}); failed > 0 && err == nil && len(left) == 0 {
			const undeleted = "the rest could not be deleted"
			if at := strings.LastIndex(last, undeleted); at >= 0 {
				return mergedPartial, "git stopped partway and " + last[at:]
			}
			if finished {
				return mergedRemoved, wtstatus.FinishedNote + "; its branch is still there: " + last
			}
		}
		return mergedWaiting, last
	}
	if finished {
		return mergedRemoved, wtstatus.FinishedNote + written(log.String())
	}
	if said := traced(log.String()); said != "" {
		return mergedRemoved, said
	}
	return mergedRemoved, verdict.Reason
}

// traced is the clean-up's line about a removal it traced, "" when it traced none.
func traced(log string) string {
	for _, line := range strings.Split(log, "\n") {
		if at := strings.Index(line, wtstatus.TracedNote); at >= 0 {
			return strings.TrimSpace(line[at:])
		}
	}
	return ""
}

// written is what the clean-up's log says of the folder git abandoned (what was written
// into it meanwhile, and where git stopped), as a clause to follow the finished note. "" when the log does not say.
func written(log string) string {
	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, wtstatus.FinishedNote) {
			continue
		}
		for _, note := range []string{wtstatus.WrittenNote, wtstatus.NothingWrittenNote} {
			if at := strings.Index(line, note); at >= 0 {
				return "; " + strings.TrimSuffix(strings.TrimSpace(line[at:]), ")")
			}
		}
	}
	return ""
}
