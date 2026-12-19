package atc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"panopticon/internal/wtstatus"
)

// remover stands in for git: it records what it was asked to remove and answers as told.
type remover struct {
	asked   []string
	outcome mergedOutcome
	why     string
	during  func() // runs while a removal is under way
}

func (r *remover) remove(w MergedWorktree) (mergedOutcome, string) {
	r.asked = append(r.asked, w.Name())
	if r.during != nil {
		r.during()
	}
	return r.outcome, r.why
}

func mergedFixture(t *testing.T) (*Env, *machine, *remover) {
	t.Helper()
	e, w := fixture(t)
	r := &remover{outcome: mergedRemoved}
	e.removeMerged = r.remove
	return e, w, r
}

func merged(e *Env, name string, pr int) MergedWorktree {
	return MergedWorktree{PR: pr, Repo: "/clone", Path: worktree(e, name), Branch: "b-" + name, Head: "abc"}
}

func sweep(t *testing.T, e *Env) string {
	t.Helper()
	var out strings.Builder
	if err := e.MergedSweep(&out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func inLine(list []MergedWorktree) string {
	var out []string
	for _, w := range list {
		out = append(out, w.Name())
	}
	return strings.Join(out, ",")
}

func TestNoteMergedQueuesEachWorktreeOnceAndRemovesNothing(t *testing.T) {
	e, _, r := mergedFixture(t)
	alpha := merged(e, "alpha", 7)
	noBranch := merged(e, "beta", 8)
	noBranch.Branch = ""
	for i := 0; i < 2; i++ {
		if err := e.NoteMerged([]MergedWorktree{alpha, noBranch}); err != nil {
			t.Fatal(err)
		}
	}
	if got := inLine(e.loadMerged()); got != "alpha" {
		t.Errorf("one entry for the worktree with a known branch, got %q", got)
	}
	if n := strings.Count(events(t, e), `"event": "merged", "worktree": "alpha", "pr": 7`); n != 1 {
		t.Errorf("the merge is logged once, got %d:\n%s", n, events(t, e))
	}
	if len(r.asked) != 0 {
		t.Errorf("reporting a merge removes nothing: %v", r.asked)
	}
	if e.loadMerged()[0].Since != e.Now() {
		t.Errorf("the entry is stamped with when it was reported: %+v", e.loadMerged()[0])
	}
}

func TestNoteMergedDoesNothingWhenTurnedOff(t *testing.T) {
	e, _, r := mergedFixture(t)
	e.Disk.CleanupMerged = false
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	if len(e.loadMerged()) != 0 || events(t, e) != "" {
		t.Errorf("nothing is queued or logged: %v %q", e.loadMerged(), events(t, e))
	}
	// An entry left from before the setting was turned off is not acted on either.
	write(t, e.mergedPath(), string(encode([]MergedWorktree{merged(e, "old", 1)}, true)))
	if out := sweep(t, e); out != "" || len(r.asked) != 0 {
		t.Errorf("a sweep with the setting off removes nothing: %q %v", out, r.asked)
	}
}

func TestSweepRemovesAFreeMergedWorktree(t *testing.T) {
	e, w, r := mergedFixture(t)
	w.free = 123 << 30
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	out := sweep(t, e)
	if inLine(e.loadMerged()) != "" || strings.Join(r.asked, ",") != "alpha" {
		t.Errorf("the worktree is removed and forgotten: left %q, asked %v", inLine(e.loadMerged()), r.asked)
	}
	if !strings.Contains(out, "CLEANUP removed alpha (PR #7 merged)") ||
		!strings.Contains(events(t, e), `"event": "cleanup-merged", "worktree": "alpha", "pr": 7, "free_gb": 123.0`) {
		t.Errorf("the removal is printed and logged:\n%s\n%s", out, events(t, e))
	}
	if _, err := os.Stat(e.mergedPath()); !os.IsNotExist(err) {
		t.Errorf("an empty line leaves no file behind: %v", err)
	}
	if out := sweep(t, e); out != "" || len(r.asked) != 1 {
		t.Errorf("a sweep with nothing in line does nothing: %q %v", out, r.asked)
	}
}

func TestSweepLeavesAWorktreeATCKnowsIsInUse(t *testing.T) {
	for name, claim := range map[string]func(t *testing.T, e *Env, w *machine, dir string) string{
		"held by a session": func(t *testing.T, e *Env, _ *machine, dir string) string {
			if reason := edit(t, e, "sess-1", dir); reason != "" {
				t.Fatal(reason)
			}
			return "in use by session s1"
		},
		"a build runs in it": func(_ *testing.T, _ *Env, w *machine, dir string) string {
			w.builds[dir] = 555
			return "a build is running in it (pid 555)"
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, w, r := mergedFixture(t)
			alpha := merged(e, "alpha", 7)
			want := claim(t, e, w, alpha.Path)
			if err := e.NoteMerged([]MergedWorktree{alpha}); err != nil {
				t.Fatal(err)
			}
			first, second := sweep(t, e), sweep(t, e)
			if len(r.asked) != 0 {
				t.Fatalf("git is never asked to remove a worktree in use: %v", r.asked)
			}
			if !strings.Contains(first, "CLEANUP waits to remove alpha (PR #7): "+want) || second != "" ||
				strings.Count(events(t, e), `"event": "cleanup-merged-waiting"`) != 1 {
				t.Errorf("the wait is reported once:\n%q\n%q\n%s", first, second, events(t, e))
			}
			if list := e.loadMerged(); len(list) != 1 || list[0].Waiting != want {
				t.Errorf("it stays in line with the reason: %+v", list)
			}

			// Once the claim is gone, the next sweep removes it.
			delete(w.builds, alpha.Path)
			w.now += e.Workspaces.LeaseSeconds + 1
			if out := sweep(t, e); !strings.Contains(out, "CLEANUP removed alpha") || inLine(e.loadMerged()) != "" {
				t.Errorf("a worktree nothing uses any more is removed: %q, left %q", out, inLine(e.loadMerged()))
			}
		})
	}
}

func TestSweepLeavesAWorktreeASessionWaitsFor(t *testing.T) {
	snap := Snapshot{Worktrees: []ResourceView{{Key: "alpha", Queue: []Waiter{{Name: "s2"}}}, {Key: "beta"}}}
	if got := snap.claimed("/w/alpha/"); got != "session s2 is waiting for it" {
		t.Errorf("a worktree with a session in line is claimed, got %q", got)
	}
	if got := snap.claimed("/w/beta"); got != "" {
		t.Errorf("a lapsed lease with nobody in line claims nothing, got %q", got)
	}
}

func TestSweepKeepsWhatGitWillNotRemoveYet(t *testing.T) {
	e, _, r := mergedFixture(t)
	r.outcome, r.why = mergedWaiting, "wip: 2 uncommitted file(s)"
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	out := sweep(t, e)
	if list := e.loadMerged(); len(list) != 1 || list[0].Waiting != r.why || !strings.Contains(out, "waits to remove alpha (PR #7): wip: 2 uncommitted") {
		t.Errorf("unsaved work keeps the worktree in line: %+v %q", list, out)
	}
	r.why = "in-use: active 0.1h ago"
	if out := sweep(t, e); out != "" || e.loadMerged()[0].Waiting != r.why {
		t.Errorf("a changed reason is recorded without being announced again: %q %+v", out, e.loadMerged())
	}
	var report strings.Builder
	e.MergedReport(&report)
	if !strings.Contains(report.String(), "alpha") || !strings.Contains(report.String(), "PR #7") || !strings.Contains(report.String(), r.why) {
		t.Errorf("the report lists it with the reason: %q", report.String())
	}
}

func TestSweepForgetsAWorktreeThatIsNoLongerThePullRequests(t *testing.T) {
	e, _, r := mergedFixture(t)
	r.outcome, r.why = mergedDropped, `it is on "next" now, not the merged branch`
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	out := sweep(t, e)
	if inLine(e.loadMerged()) != "" || !strings.Contains(out, "CLEANUP leaves alpha (PR #7) alone") ||
		!strings.Contains(events(t, e), `"event": "cleanup-merged-dropped"`) || strings.Contains(events(t, e), `"event": "cleanup-merged",`) {
		t.Errorf("it is forgotten, not reported as removed: %q\n%s", out, events(t, e))
	}
}

func TestSweepStandsAsideForTheFullCleanup(t *testing.T) {
	e, _, r := mergedFixture(t)
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	write(t, e.cleanupPath(), `{"pid": 4242, "started": 1}`)
	if out := sweep(t, e); out != "" || len(r.asked) != 0 || inLine(e.loadMerged()) != "alpha" {
		t.Errorf("nothing is removed while the full clean-up runs: %q %v", out, r.asked)
	}
}

func TestSweepKeepsAMergeReportedWhileItRuns(t *testing.T) {
	e, _, r := mergedFixture(t)
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	r.during = func() {
		r.during = nil
		if err := e.NoteMerged([]MergedWorktree{merged(e, "late", 9)}); err != nil {
			t.Fatal(err)
		}
	}
	sweep(t, e)
	if got := inLine(e.loadMerged()); got != "late" {
		t.Errorf("the worktree reported during the sweep is still in line, got %q", got)
	}
}

func TestSnapshotListsMergedWorktreesInLine(t *testing.T) {
	e, _, _ := mergedFixture(t)
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	snap, err := e.Snapshot()
	if err != nil || inLine(snap.Merged) != "alpha" {
		t.Errorf("the board shows what is in line: %+v, %v", snap.Merged, err)
	}
}

// gitRepo is a clone with a pushed base branch, for the tests of the real remover.
type gitRepo struct {
	t    *testing.T
	root string
	repo string
}

func newGitRepo(t *testing.T) *gitRepo {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t",
		"GIT_COMMITTER_EMAIL": "t@t", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
	} {
		t.Setenv(k, v)
	}
	g := &gitRepo{t: t, root: root, repo: filepath.Join(root, "repo")}
	bare := filepath.Join(root, "origin.git")
	g.git(root, "init", "-q", "--bare", "-b", "develop", bare)
	g.git(root, "clone", "-q", bare, g.repo)
	g.commit(g.repo, "base.txt")
	g.git(g.repo, "push", "-q", "origin", "HEAD:develop")
	g.git(g.repo, "fetch", "-q")
	return g
}

func (g *gitRepo) git(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *gitRepo) commit(dir, file string) {
	write(g.t, filepath.Join(dir, file), file)
	g.git(dir, "add", file)
	g.git(dir, "commit", "-q", "-m", file)
}

// pushed is a worktree on its own branch with one commit, pushed: a pull request's
// worktree after a squash merge (the commit itself never reaches the base branch).
func (g *gitRepo) pushed(name string) MergedWorktree {
	path := filepath.Join(g.root, "wt", name)
	g.git(g.repo, "worktree", "add", "-q", "-b", name, path)
	g.commit(path, name+".txt")
	g.git(path, "push", "-q", "origin", name)
	return MergedWorktree{PR: 7, Repo: g.repo, Path: path, Branch: name, Head: g.git(path, "rev-parse", "HEAD")}
}

// remover is the real one, with no processes and a clock hours ahead: the worktree was
// made a moment ago, and one touched within two hours counts as in use.
func (g *gitRepo) remover(ahead time.Duration) gitRemover {
	return gitRemover{now: func() time.Time { return time.Now().Add(ahead) },
		scanner: &wtstatus.Scanner{ClaudeProjects: filepath.Join(g.root, "projects"),
			ReadProcs: func() []wtstatus.Proc { return nil }, Parallel: 1}}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestGitRemoverRemovesAFinishedWorktreeAndItsBranch(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("done")
	outcome, why := g.remover(3 * time.Hour).remove(w)
	if outcome != mergedRemoved || exists(w.Path) {
		t.Fatalf("a clean, pushed, merged worktree is removed: outcome %d (%s), still there: %v", outcome, why, exists(w.Path))
	}
	if branches := g.git(g.repo, "branch", "--list", "done"); branches != "" {
		t.Errorf("its branch goes too, got %q", branches)
	}
	if outcome, why := g.remover(3 * time.Hour).remove(w); outcome != mergedDropped {
		t.Errorf("a worktree already gone is forgotten: %d (%s)", outcome, why)
	}
}

func TestGitRemoverKeepsWorkThatIsNotInTheMerge(t *testing.T) {
	for name, change := range map[string]func(g *gitRepo, w MergedWorktree) string{
		"an uncommitted file": func(g *gitRepo, w MergedWorktree) string {
			write(g.t, filepath.Join(w.Path, "scratch.txt"), "x")
			return "wip: 1 uncommitted file(s)"
		},
		"a commit made after the pull request's last": func(g *gitRepo, w MergedWorktree) string {
			g.commit(w.Path, "later.txt")
			return "wip: 1 commit(s) on no remote after merged PR #7"
		},
		"a pushed commit the pull request never had": func(g *gitRepo, w MergedWorktree) string {
			g.commit(w.Path, "later.txt")
			g.git(w.Path, "push", "-q", "origin", w.Branch)
			return "parked: "
		},
		"touched within two hours": func(*gitRepo, MergedWorktree) string { return "in-use: active " },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitRepo(t)
			w := g.pushed("feature")
			want := change(g, w)
			ahead := 3 * time.Hour
			if strings.HasPrefix(want, "in-use") {
				ahead = 0
			}
			outcome, why := g.remover(ahead).remove(w)
			if outcome != mergedWaiting || !strings.HasPrefix(why, want) {
				t.Errorf("outcome %d, reason %q; want waiting with %q", outcome, why, want)
			}
			if !exists(w.Path) || g.git(g.repo, "branch", "--list", "feature") == "" {
				t.Error("the worktree and its branch are untouched")
			}
		})
	}
}

func TestGitRemoverKeepsAWorktreeAProcessIsIn(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	r := g.remover(3 * time.Hour)
	r.scanner.Procs = []wtstatus.Proc{{PID: "42", Command: "zsh", Cwd: w.Path + "/app"}}
	if outcome, why := r.remove(w); outcome != mergedWaiting || !strings.HasPrefix(why, "in-use: process cwd: 42:zsh") || !exists(w.Path) {
		t.Errorf("a process inside keeps it: %d %q", outcome, why)
	}
}

func TestGitRemoverForgetsAWorktreeMovedToAnotherBranch(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	g.git(w.Path, "switch", "-q", "-c", "next")
	outcome, why := g.remover(3 * time.Hour).remove(w)
	if outcome != mergedDropped || !strings.Contains(why, `"next"`) || !exists(w.Path) {
		t.Errorf("a worktree reused for other work is left alone and forgotten: %d %q", outcome, why)
	}
}

// abandon stands in for a `git worktree remove` that fails partway: git has dropped the
// worktree, and part of its folder is still there. Every other command runs for real.
func (g *gitRepo) abandon(w MergedWorktree) wtstatus.Applier {
	return wtstatus.Applier{Run: func(c []string) ([]byte, error) {
		if c[len(c)-2] != "remove" {
			return exec.Command(c[0], c[1:]...).CombinedOutput()
		}
		for _, path := range []string{filepath.Join(w.Path, ".git"), filepath.Join(g.repo, ".git", "worktrees", filepath.Base(w.Path))} {
			if err := os.RemoveAll(path); err != nil {
				g.t.Fatal(err)
			}
		}
		// Something else wrote into the folder while git was deleting it.
		if err := os.WriteFile(filepath.Join(w.Path, "late.lock"), []byte("x"), 0o644); err != nil {
			g.t.Fatal(err)
		}
		return []byte("error: failed to delete '" + w.Path + "': Directory not empty"), errors.New("exit status 255")
	}}
}

func TestGitRemoverFinishesARemovalGitAbandoned(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	r := g.remover(3 * time.Hour)
	r.applier = g.abandon(w)
	outcome, why := r.remove(w)
	if outcome != mergedRemoved || !strings.HasPrefix(why, "finished after git stopped partway; written during the removal: ") || !strings.Contains(why, "late.lock") {
		t.Fatalf("outcome %d (%s), want removed, with what was written meanwhile", outcome, why)
	}
	if exists(w.Path) || g.git(g.repo, "branch", "--list", "feature") != "" {
		t.Error("the leftover folder and the branch are gone")
	}
}

func TestGitRemoverLeavesAFailedRemovalThatGitStillHas(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	r := g.remover(3 * time.Hour)
	r.applier = wtstatus.Applier{Run: func([]string) ([]byte, error) {
		return []byte("fatal: contains modified or untracked files"), errors.New("exit status 128")
	}}
	outcome, why := r.remove(w)
	if outcome != mergedWaiting || !strings.Contains(why, "contains modified or untracked files") {
		t.Errorf("outcome %d (%s), want waiting with git's reason", outcome, why)
	}
	if !exists(filepath.Join(w.Path, "feature.txt")) || g.git(g.repo, "branch", "--list", "feature") == "" {
		t.Error("a worktree git refused to remove is not deleted behind its back")
	}
}

func TestGitRemoverRetriesAFolderItCouldNotDelete(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	locked := filepath.Join(w.Path, "locked")
	write(t, filepath.Join(locked, "file.txt"), "x")
	g.git(w.Path, "add", "locked")
	g.git(w.Path, "commit", "-q", "-m", "locked")
	g.git(w.Path, "push", "-q", "origin", "feature")
	w.Head = g.git(w.Path, "rev-parse", "HEAD")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	r := g.remover(3 * time.Hour)
	r.applier = g.abandon(w)
	outcome, why := r.remove(w)
	if outcome != mergedPartial || !strings.Contains(why, "could not be deleted") || !exists(locked) {
		t.Fatalf("outcome %d (%s), want partial with the folder still there", outcome, why)
	}
	if g.git(g.repo, "branch", "--list", "feature") == "" {
		t.Error("the branch stays until the folder is gone")
	}

	// Without the mark, the next sweep would not know this folder was a worktree.
	if outcome, _ := g.remover(3 * time.Hour).remove(w); outcome != mergedDropped || !exists(locked) {
		t.Errorf("an unmarked folder git does not know is left alone: %d", outcome)
	}
	os.Chmod(locked, 0o755)
	w.Partial = true
	if outcome, why := g.remover(3 * time.Hour).remove(w); outcome != mergedRemoved || exists(w.Path) || g.git(g.repo, "branch", "--list", "feature") != "" {
		t.Errorf("the marked leftover is deleted at the next try: %d (%s)", outcome, why)
	}
}

func TestGitRemoverLeavesAPartialFolderThatIsACheckoutAgain(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	g.abandon(w).Run([]string{"git", "worktree", "remove", w.Path})
	write(t, filepath.Join(w.Path, ".git"), "gitdir: elsewhere")
	w.Partial = true
	outcome, why := g.remover(3 * time.Hour).remove(w)
	if outcome != mergedDropped || why != "it is a checkout again" || !exists(filepath.Join(w.Path, "feature.txt")) {
		t.Errorf("outcome %d (%s), want dropped and untouched", outcome, why)
	}
}

func TestSweepKeepsAPartialRemovalMarkedForTheNextTry(t *testing.T) {
	e, _, r := mergedFixture(t)
	r.outcome, r.why = mergedPartial, "git stopped partway and the rest could not be deleted: permission denied"
	if err := e.NoteMerged([]MergedWorktree{merged(e, "alpha", 7)}); err != nil {
		t.Fatal(err)
	}
	first, second := sweep(t, e), sweep(t, e)
	list := e.loadMerged()
	if len(list) != 1 || !list[0].Partial || list[0].Waiting != r.why {
		t.Fatalf("it stays in line, marked: %+v", list)
	}
	if !strings.Contains(first, "CLEANUP could not finish removing alpha (PR #7), and will try again") || second != "" ||
		strings.Count(events(t, e), `"event": "cleanup-merged-partial"`) != 1 {
		t.Errorf("reported once:\n%q\n%q\n%s", first, second, events(t, e))
	}
	r.outcome, r.why = mergedRemoved, "finished after git stopped partway"
	if out := sweep(t, e); !strings.Contains(out, "CLEANUP removed alpha (PR #7 merged): finished after git stopped partway") || inLine(e.loadMerged()) != "" {
		t.Errorf("the next sweep finishes it and says how: %q", out)
	}
}

func TestGitRemoverSaysWhatATracedRemovalFound(t *testing.T) {
	g := newGitRepo(t)
	w := g.pushed("feature")
	r := g.remover(3 * time.Hour)
	r.applier = wtstatus.Applier{Trace: true}
	outcome, why := r.remove(w)
	if outcome != mergedRemoved || !strings.HasPrefix(why, wtstatus.TracedNote+"every listing ended with nothing left (") {
		t.Fatalf("outcome %d (%s), want removed, with what the traced removal found", outcome, why)
	}
	if exists(w.Path) || g.git(g.repo, "branch", "--list", "feature") != "" {
		t.Error("the folder and the branch are gone")
	}
}
