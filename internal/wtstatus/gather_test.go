package wtstatus

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fixture is a clone of a bare origin, with develop pushed and one tracked file.
type fixture struct {
	t        *testing.T
	root     string // symlinks resolved: /var -> /private/var, as git and lsof report it
	repo     string
	projects string // stand-in for ~/.claude/projects
}

func newFixture(t *testing.T) *fixture {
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
	fx := &fixture{t: t, root: root, repo: filepath.Join(root, "repo"), projects: filepath.Join(root, "projects")}
	bare := filepath.Join(root, "origin.git")
	fx.run(root, "git", "init", "-q", "--bare", "-b", "develop", bare)
	fx.run(root, "git", "clone", "-q", bare, fx.repo)
	fx.write(filepath.Join(fx.repo, "tracked.txt"), "t")
	fx.run(fx.repo, "git", "add", "tracked.txt")
	fx.run(fx.repo, "git", "commit", "-q", "-m", "base")
	fx.run(fx.repo, "git", "push", "-q", "origin", "HEAD:develop")
	fx.run(fx.repo, "git", "fetch", "-q")
	return fx
}

func (fx *fixture) run(dir string, args ...string) string {
	fx.t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		fx.t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (fx *fixture) write(p, s string) {
	fx.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		fx.t.Fatal(err)
	}
}

// add creates a worktree under root/wt: on a new branch, or detached at HEAD
// when branch is "".
func (fx *fixture) add(name, branch string) string {
	p := filepath.Join(fx.root, "wt", name)
	if branch == "" {
		fx.run(fx.repo, "git", "worktree", "add", "-q", "--detach", p, "HEAD")
	} else {
		fx.run(fx.repo, "git", "worktree", "add", "-q", "-b", branch, p)
	}
	return p
}

func (fx *fixture) admin(name string) string {
	return filepath.Join(fx.repo, ".git", "worktrees", name)
}

// age sets the mtime of a worktree's admin files, the git-activity signal.
func (fx *fixture) age(name string, at time.Time) {
	for _, n := range []string{"index", "HEAD", "logs/HEAD"} {
		if err := os.Chtimes(filepath.Join(fx.admin(name), n), at, at); err != nil {
			fx.t.Fatal(err)
		}
	}
}

func (fx *fixture) scanner(procs ...Proc) *Scanner {
	return &Scanner{ClaudeProjects: fx.projects, Procs: procs,
		ReadProcs: func() []Proc { return procs }, Parallel: 4}
}

func byName(fs []Facts) map[string]Facts {
	m := map[string]Facts{}
	for _, f := range fs {
		m[filepath.Base(f.Path)] = f
	}
	return m
}

func TestRepoGathersFacts(t *testing.T) {
	fx := newFixture(t)
	fx.add("detached", "")
	dirty := fx.add("dirty", "dirty")
	fx.write(filepath.Join(dirty, "new.txt"), "x")
	local := fx.add("local", "local")
	fx.run(local, "git", "commit", "-q", "--allow-empty", "-m", "mine")
	gone := fx.add("gone", "gone")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	fs, err := fx.scanner().Repo(fx.repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := byName(fs)
	if _, ok := got["repo"]; ok {
		t.Error("the primary worktree must never be listed")
	}
	if len(got) != 4 {
		t.Fatalf("got %d worktrees, want 4: %v", len(got), got)
	}
	if f := got["detached"]; !f.InBase || f.Branch != "" || f.Dirty != 0 || f.Unpushed != 0 {
		t.Errorf("detached: %+v", f)
	}
	if f := got["dirty"]; f.Dirty != 1 || f.Branch != "dirty" {
		t.Errorf("dirty: %+v", f)
	}
	if f := got["local"]; f.Unpushed != 1 || f.InBase {
		t.Errorf("local: %+v", f)
	}
	if f := got["gone"]; !f.Missing && !f.Prunable {
		t.Errorf("gone: %+v", f)
	}
	if got["local"].LastActivity.IsZero() {
		t.Error("local: no activity time read from its admin dir")
	}
	for _, f := range fs {
		if f.Repo != fx.repo {
			t.Errorf("%s: Repo = %q, want the primary worktree %q", f.Path, f.Repo, fx.repo)
		}
	}
}

func TestRepoOnlyFilter(t *testing.T) {
	fx := newFixture(t)
	a := fx.add("a", "a")
	fx.add("b", "b")
	fs, err := fx.scanner().Repo(fx.repo, map[string]bool{a: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].Path != a {
		t.Errorf("got %+v, want only %s", fs, a)
	}
}

func TestRepoNotAGitRepo(t *testing.T) {
	if _, err := (&Scanner{}).Repo(t.TempDir(), nil); err == nil {
		t.Error("want an error outside a git repo")
	}
}

// The scan's own `git status` must not refresh the index: that would reset
// the activity clock it reads.
func TestScanDoesNotBumpActivity(t *testing.T) {
	fx := newFixture(t)
	wt := fx.add("quiet", "quiet")
	later := time.Now().Add(24 * time.Hour)
	// A tracked file whose stat no longer matches the index: plain `git status`
	// would rewrite the index to refresh it.
	if err := os.Chtimes(filepath.Join(wt, "tracked.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	fx.age("quiet", old)
	if _, err := fx.scanner().Repo(fx.repo, nil); err != nil {
		t.Fatal(err)
	}
	if got := adminActivity(fx.admin("quiet")); !got.Equal(old) {
		t.Errorf("activity moved from %v to %v", old, got)
	}
}

func TestHoldersMatchPathNotPrefix(t *testing.T) {
	fx := newFixture(t)
	held := fx.add("held", "held")
	fx.add("held-not", "held-not")
	sc := fx.scanner(Proc{"42", "java", filepath.Join(held, "sub")}, Proc{"43", "zsh", held + "-not-x"},
		Proc{"44", "zsh", held})
	fs, err := sc.Repo(fx.repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := byName(fs)
	if h := got["held"].Holders; len(h) != 2 || h[0] != "42:java" || h[1] != "44:zsh" {
		t.Errorf("held holders = %v", h)
	}
	if h := got["held-not"].Holders; len(h) != 0 {
		t.Errorf("held-not holders = %v, want none (a shared prefix is not containment)", h)
	}
}

func TestTranscriptsCountAsActivity(t *testing.T) {
	fx := newFixture(t)
	agent := fx.add("agent-abc123", "")
	session := fx.add("session", "session")
	old := time.Now().Add(-10 * day).Truncate(time.Second)
	fx.age("agent-abc123", old)
	fx.age("session", old)

	sub := filepath.Join(fx.projects, "-x", "sess-1", "subagents", "agent-abc123.jsonl")
	fx.write(sub, "{}")
	main := filepath.Join(fx.projects, strings.NewReplacer("/", "-", ".", "-").Replace(session), "s.jsonl")
	fx.write(main, "{}")
	subAt, mainAt := old.Add(5*day), old.Add(6*day)
	if err := os.Chtimes(sub, subAt, subAt); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(main, mainAt, mainAt); err != nil {
		t.Fatal(err)
	}

	fs, err := fx.scanner().Repo(fx.repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := byName(fs)
	if a := got[filepath.Base(agent)].LastActivity; !a.Equal(subAt) {
		t.Errorf("agent activity = %v, want the subagent transcript's %v", a, subAt)
	}
	if a := got["session"].LastActivity; !a.Equal(mainAt) {
		t.Errorf("session activity = %v, want the session transcript's %v", a, mainAt)
	}
}

func TestPRFacts(t *testing.T) {
	fx := newFixture(t)
	merged := fx.add("merged", "feature")
	fx.run(merged, "git", "commit", "-q", "--allow-empty", "-m", "work")
	head := strings.TrimSpace(fx.run(merged, "git", "rev-parse", "HEAD"))
	after := fx.add("after", "after")
	fx.run(after, "git", "commit", "-q", "--allow-empty", "-m", "work")
	afterPRHead := strings.TrimSpace(fx.run(after, "git", "rev-parse", "HEAD"))
	fx.run(after, "git", "commit", "-q", "--allow-empty", "-m", "more after the merge")

	sc := fx.scanner()
	var asked []string
	sc.PRs = func(repo string, branches []string) map[string]PR {
		asked = branches
		return map[string]PR{
			"feature": {HeadRefName: "feature", HeadRefOid: head, State: PRMerged, Number: 5},
			"after":   {HeadRefName: "after", HeadRefOid: afterPRHead, State: PRMerged, Number: 6},
		}
	}
	fs, err := sc.Repo(fx.repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := byName(fs)
	if f := got["merged"]; f.PRState != PRMerged || f.PRNumber != 5 || !f.PRHeadContainsHead {
		t.Errorf("merged: %+v", f)
	}
	if f := got["after"]; f.PRNumber != 6 || f.PRHeadContainsHead {
		t.Errorf("after: %+v, want HEAD past the PR head", f)
	}
	if len(asked) != 2 {
		t.Errorf("PRs asked for %v, want both branches", asked)
	}
}

func TestOrphans(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"known", "stray", ".hidden"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := Orphans(root, map[string]bool{filepath.Join(root, "known"): true})
	var names []string
	for _, f := range got {
		if !f.Orphan || f.LastActivity.IsZero() {
			t.Errorf("%+v", f)
		}
		names = append(names, filepath.Base(f.Path))
	}
	if strings.Join(names, ",") != ".hidden,stray" {
		t.Errorf("orphans = %v, want .hidden,stray", names)
	}
	if len(Orphans(filepath.Join(root, "nope"), nil)) != 0 {
		t.Error("a missing root has no orphans")
	}
}

func TestDiscoverRepos(t *testing.T) {
	fx := newFixture(t)
	fx.add("w", "w")
	broken := filepath.Join(fx.root, "wt", "broken")
	fx.write(filepath.Join(broken, ".git"), "gitdir: /nowhere/.git/worktrees/broken\n")
	got := DiscoverRepos(t.TempDir(), filepath.Join(fx.root, "wt"))
	if len(got) != 1 || got[0] != fx.repo {
		t.Errorf("from outside any repo: %v, want [%s]", got, fx.repo)
	}
	if got := DiscoverRepos(fx.repo, t.TempDir()); len(got) != 1 || got[0] != fx.repo {
		t.Errorf("from inside the repo: %v, want [%s]", got, fx.repo)
	}
}

// --- gc --------------------------------------------------------------------

func TestPlan(t *testing.T) {
	row := func(st State, path, branch string, mod func(*Row)) Row {
		r := Row{Facts: Facts{Repo: "/r", Path: path, Branch: branch}, Verdict: Verdict{State: st}}
		if mod != nil {
			mod(&r)
		}
		return r
	}
	rows := []Row{
		row(Merged, "/wt/m", "m", nil),
		row(Dead, "/wt/d", "", nil),
		row(InUse, "/wt/u", "u", nil),
		row(WIP, "/wt/w", "w", nil),
		row(Parked, "/wt/p", "p", nil),
		row(Dangling, "/wt/gone", "g", nil),
		row(Dangling, "/wt/gone2", "", nil),
		row(Dangling, "/wt/orphan", "", func(r *Row) { r.Orphan, r.Repo = true, "" }),
	}
	var got []string
	for _, st := range Plan(rows, append(Removable, InUse, WIP, Parked)) {
		for _, c := range st.Cmds() {
			got = append(got, strings.Join(c, " "))
		}
	}
	want := []string{
		"git -C /r worktree remove /wt/m",
		"git -C /r branch -D m",
		"git -C /r worktree remove /wt/d",
		"git -C /r worktree prune",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("plan:\n%s\nwant (in-use/wip/parked never planned, orphans never deleted, one prune):\n%s",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if st := Plan(rows, []State{Dead}); len(st) != 1 || st[0].Path != "/wt/d" {
		t.Errorf("dead only: %+v", st)
	}
	if st := Plan(nil, Removable); len(st) != 0 {
		t.Errorf("no rows: %+v", st)
	}
}

func TestApply(t *testing.T) {
	fx := newFixture(t)
	done := fx.add("done", "done")
	skip := fx.add("skip", "skip")
	dirty := fx.add("dirty", "dirty")
	fx.write(filepath.Join(dirty, "unsaved.txt"), "x") // appeared after the scan
	steps := []Step{
		{Repo: fx.repo, Path: done, Branch: "done", State: Merged},
		{Repo: fx.repo, Path: skip, Branch: "skip", State: Merged},
		{Repo: fx.repo, Path: dirty, Branch: "dirty", State: Dead},
	}
	var log bytes.Buffer
	skipped, failed := Apply(steps, func(s Step) string {
		if s.Path == skip {
			return "became active"
		}
		return ""
	}, &log)
	if skipped != 1 || failed != 1 {
		t.Errorf("skipped=%d failed=%d, want 1 and 1\n%s", skipped, failed, log.String())
	}
	branches := fx.run(fx.repo, "git", "branch", "--format=%(refname:short)")
	if _, err := os.Stat(done); !os.IsNotExist(err) {
		t.Error("done: worktree still on disk")
	}
	if strings.Contains(branches, "done") {
		t.Error("done: branch not deleted")
	}
	if _, err := os.Stat(filepath.Join(skip, "tracked.txt")); err != nil || !strings.Contains(branches, "skip") {
		t.Error("skip: a rechecked step must be left alone")
	}
	if _, err := os.Stat(filepath.Join(dirty, "unsaved.txt")); err != nil {
		t.Error("dirty: unsaved file lost")
	}
	if !strings.Contains(branches, "dirty") {
		t.Error("dirty: branch deleted although its worktree removal failed")
	}
	if strings.Contains(log.String(), "branch -D dirty") {
		t.Errorf("dirty: branch deletion attempted after a failed remove:\n%s", log.String())
	}
}

// abandoning is git failing partway through `worktree remove`: the worktree is dropped,
// its .git is gone, and the rest of its folder is still there.
func (fx *fixture) abandoning() Applier {
	return Applier{Run: func(c []string) ([]byte, error) {
		if c[len(c)-2] != "remove" {
			return exec.Command(c[0], c[1:]...).CombinedOutput()
		}
		path := c[len(c)-1]
		for _, p := range []string{filepath.Join(path, ".git"), fx.admin(filepath.Base(path))} {
			if err := os.RemoveAll(p); err != nil {
				fx.t.Fatal(err)
			}
		}
		return []byte("error: failed to delete '" + path + "': Directory not empty"), errors.New("exit status 255")
	}}
}

func TestApplyFinishesARemovalGitAbandoned(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	fx.write(filepath.Join(left, "build", "out.bin"), "x")
	var log bytes.Buffer
	skipped, failed := fx.abandoning().Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	if skipped != 0 || failed != 0 || !strings.Contains(log.String(), FinishedNote+" (exit status 255: error: failed to delete") {
		t.Errorf("skipped=%d failed=%d, want a finished removal\n%s", skipped, failed, log.String())
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Error("the leftover folder is still on disk")
	}
	if strings.Contains(fx.run(fx.repo, "git", "branch", "--format=%(refname:short)"), "left") {
		t.Error("the branch goes once the folder is gone")
	}
}

// aged makes a file look written an hour ago, so that only what a test writes during
// the removal is new.
func aged(t *testing.T, path string) {
	t.Helper()
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
}

func TestApplySaysWhatWasWrittenWhileGitWasDeleting(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	fx.write(filepath.Join(left, "build", "out.bin"), "x")
	aged(t, filepath.Join(left, "build", "out.bin"))
	aged(t, filepath.Join(left, "tracked.txt"))
	abandoning := fx.abandoning()
	// Seven files land while git is deleting: more than the log names.
	writing := Applier{Run: func(c []string) ([]byte, error) {
		if c[len(c)-2] == "remove" {
			for i := 0; i < 7; i++ {
				fx.write(filepath.Join(c[len(c)-1], "build", fmt.Sprintf("late-%d.lock", i)), "x")
			}
		}
		return abandoning.Run(c)
	}}
	var log bytes.Buffer
	if _, failed := writing.Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log); failed != 0 {
		t.Fatalf("failed=%d, want a finished removal\n%s", failed, log.String())
	}
	want := "Directory not empty; " + WrittenNote + "build/late-0.lock, build/late-1.lock, build/late-2.lock, build/late-3.lock, build/late-4.lock and 2 more; " + StoppedNote + "build, which holds late-0.lock (-rw-r--r--, new), "
	if !strings.Contains(log.String(), want) || strings.Contains(log.String(), "out.bin") || strings.Contains(log.String(), "tracked.txt") {
		t.Errorf("want only the late files named:\n%s", log.String())
	}
}

func TestApplySaysWhenNothingWasWrittenWhileGitWasDeleting(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	fx.write(filepath.Join(left, "build", "out.bin"), "x")
	aged(t, filepath.Join(left, "build", "out.bin"))
	aged(t, filepath.Join(left, "tracked.txt"))
	var log bytes.Buffer
	fx.abandoning().Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	if !strings.Contains(log.String(), "Directory not empty; "+NothingWrittenNote+"; ") {
		t.Errorf("want the log to say nothing was written:\n%s", log.String())
	}
}

func TestApplySaysWhenGitStoppedInTheTopFolder(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	fx.write(filepath.Join(left, "build", "out.bin"), "x")
	for _, old := range []string{filepath.Join("build", "out.bin"), "build", "tracked.txt"} {
		aged(t, filepath.Join(left, old))
	}
	var log bytes.Buffer
	fx.abandoning().Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	want := regexp.MustCompile(regexp.QuoteMeta(NothingWrittenNote+"; "+StoppedNote+TopNote) + ` after \d+s, with 1 folder\(s\) and 1 file\(s\) left, listing (build|tracked\.txt) first, which holds build \(drwxr-xr-x\), tracked\.txt \(-rw-r--r--\)\)`)
	if !want.MatchString(log.String()) {
		t.Errorf("want %s in:\n%s", want, log.String())
	}
}

func TestApplySaysWhereGitStoppedAndWhatWasStillThere(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	deep := filepath.Join(left, "build", "deep")
	for _, name := range []string{"gone.bin", "kept.bin"} {
		fx.write(filepath.Join(deep, name), "x")
		aged(t, filepath.Join(deep, name))
	}
	fx.write(filepath.Join(left, "build", "first.bin"), "x")
	fx.write(filepath.Join(left, "other", "untouched.bin"), "x")
	for _, dir := range []string{deep, filepath.Join(left, "build"), filepath.Join(left, "other")} {
		aged(t, dir)
	}
	aged(t, filepath.Join(left, "other", "untouched.bin"))
	aged(t, filepath.Join(left, "tracked.txt"))
	abandoning := fx.abandoning()
	// Git deleted a file in build, then one of the two in build/deep, which it could
	// not remove: both directories are changed, and the deeper is where it stopped.
	stopping := Applier{Run: func(c []string) ([]byte, error) {
		if c[len(c)-2] == "remove" {
			for _, gone := range []string{filepath.Join(left, "build", "first.bin"), filepath.Join(deep, "gone.bin")} {
				if err := os.Remove(gone); err != nil {
					t.Fatal(err)
				}
			}
		}
		return abandoning.Run(c)
	}}
	var log bytes.Buffer
	stopping.Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	want := NothingWrittenNote + "; " + StoppedNote + "build/deep, which holds kept.bin (-rw-r--r--))"
	if !strings.Contains(log.String(), want) {
		t.Errorf("want %q in:\n%s", want, log.String())
	}
}

func TestApplyDoesNotLookForWritesWhenGitNeverStartedDeleting(t *testing.T) {
	fx := newFixture(t)
	kept := fx.add("kept", "kept")
	refusing := Applier{Run: func(c []string) ([]byte, error) {
		return []byte("fatal: refused"), errors.New("exit status 128")
	}}
	var log bytes.Buffer
	refusing.Apply([]Step{{Repo: fx.repo, Path: kept, Branch: "kept", State: Merged}}, nil, &log)
	if strings.Contains(log.String(), WrittenNote) || strings.Contains(log.String(), NothingWrittenNote) {
		t.Errorf("a removal git refused outright has nothing to explain:\n%s", log.String())
	}
}

func TestApplyReportsALeftoverItCannotDelete(t *testing.T) {
	fx := newFixture(t)
	left := fx.add("left", "left")
	locked := filepath.Join(left, "locked")
	fx.write(filepath.Join(locked, "file.txt"), "x")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	var log bytes.Buffer
	_, failed := fx.abandoning().Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	if failed != 1 || !strings.Contains(log.String(), "Directory not empty; ") || !strings.Contains(log.String(), "; the rest could not be deleted: ") {
		t.Errorf("failed=%d, want 1 with both reasons\n%s", failed, log.String())
	}
	if !strings.Contains(fx.run(fx.repo, "git", "branch", "--format=%(refname:short)"), "left") {
		t.Error("the branch stays while its folder is still there")
	}
}

func TestApplyNeverDeletesAFolderGitDidNotStartOn(t *testing.T) {
	fx := newFixture(t)
	// Not a checkout when its step runs: an unrelated folder at a path the scan saw.
	plain := filepath.Join(fx.root, "wt", "plain")
	fx.write(filepath.Join(plain, "notes.txt"), "x")
	// Git refuses and still has the worktree: its .git is gone, its registration is not.
	kept := fx.add("kept", "kept")
	refusing := Applier{Run: func(c []string) ([]byte, error) {
		if c[len(c)-1] == kept {
			os.Remove(filepath.Join(kept, ".git"))
		}
		return []byte("fatal: refused"), errors.New("exit status 128")
	}}
	var log bytes.Buffer
	_, failed := refusing.Apply([]Step{
		{Repo: fx.repo, Path: plain, Branch: "plain", State: Merged},
		{Repo: fx.repo, Path: kept, Branch: "kept", State: Merged},
	}, nil, &log)
	if failed != 2 || strings.Contains(log.String(), FinishedNote) {
		t.Errorf("failed=%d, want both left as failures\n%s", failed, log.String())
	}
	for _, p := range []string{filepath.Join(plain, "notes.txt"), filepath.Join(kept, "tracked.txt")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was deleted", p)
		}
	}
}

func TestRemoveLeftoverRefusesACheckout(t *testing.T) {
	fx := newFixture(t)
	live := fx.add("live", "live")
	if err := RemoveLeftover(fx.repo, live); !errors.Is(err, ErrCheckout) {
		t.Errorf("a live worktree: %v, want ErrCheckout", err)
	}
	if _, err := os.Stat(filepath.Join(live, "tracked.txt")); err != nil {
		t.Error("the live worktree was deleted")
	}
	// Its .git gone but git still has it: git never got as far as dropping it.
	if err := os.Remove(filepath.Join(live, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLeftover(fx.repo, live); !errors.Is(err, ErrCheckout) {
		t.Errorf("a worktree git still lists: %v, want ErrCheckout", err)
	}
	if err := RemoveLeftover(filepath.Join(fx.root, "nowhere"), live); err == nil || errors.Is(err, ErrCheckout) {
		t.Errorf("a repo git cannot read: %v, want git's error", err)
	}
	if _, err := os.Stat(filepath.Join(live, "tracked.txt")); err != nil {
		t.Error("the folder was deleted without git's word that it is no worktree")
	}
}

func TestLiveRecheck(t *testing.T) {
	fx := newFixture(t)
	busy := fx.add("busy", "busy")
	fresh := fx.add("fresh", "fresh")
	idle := fx.add("idle", "idle")
	clock := time.Now()
	fx.age("busy", clock.Add(-10*day))
	fx.age("fresh", clock.Add(-10*time.Minute))
	fx.age("idle", clock.Add(-10*day))

	procs := []Proc{}
	reads := 0
	sc := fx.scanner()
	sc.ReadProcs = func() []Proc { reads++; return procs }
	re := sc.LiveRecheck(DefaultThresholds, time.Minute, func() time.Time { return clock })

	if why := re(Step{Repo: fx.repo, Path: idle}); why != "" {
		t.Errorf("idle: %q, want removable", why)
	}
	if why := re(Step{Repo: fx.repo, Path: fresh}); !strings.Contains(why, "active") {
		t.Errorf("fresh: %q, want became active", why)
	}
	if why := re(Step{Repo: fx.repo}); why != "" {
		t.Errorf("prune step: %q, want no objection", why)
	}
	procs = []Proc{{"7", "claude", busy}}
	if why := re(Step{Repo: fx.repo, Path: busy}); why != "" {
		t.Errorf("busy within the refresh window: %q, want the cached (empty) process table", why)
	}
	clock = clock.Add(2 * time.Minute)
	if why := re(Step{Repo: fx.repo, Path: busy}); !strings.Contains(why, "7:claude") {
		t.Errorf("busy after refresh: %q, want the new process", why)
	}
	if reads != 2 {
		t.Errorf("process table read %d times, want 2 (once per refresh window)", reads)
	}
}

func TestRepoReportsProgress(t *testing.T) {
	fx := newFixture(t)
	fx.add("one", "one")
	fx.add("two", "two")
	fx.add("three", "three")
	sc := fx.scanner()
	var got []string
	sc.Progress = func(repo string, done, total int) {
		got = append(got, fmt.Sprintf("%s %d/%d", filepath.Base(repo), done, total))
	}
	if _, err := sc.Repo(fx.repo, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "repo 1/3,repo 2/3,repo 3/3" {
		t.Errorf("one call per worktree, counting up: %v", got)
	}
}

// ignoring makes build output ignored in every worktree of the fixture's repository,
// as it is in a real one, so that a worktree holding some is still clean.
func (fx *fixture) ignoring() {
	fx.write(filepath.Join(fx.repo, ".git", "info", "exclude"), "build/\n")
}

func TestApplyTracedRemovalDeletesTheFolderThenGitDropsTheWorktree(t *testing.T) {
	fx := newFixture(t)
	fx.ignoring()
	left := fx.add("left", "left")
	for _, name := range []string{"a.bin", filepath.Join("deep", "b.bin"), filepath.Join("deep", "er", "c.bin")} {
		fx.write(filepath.Join(left, "build", name), "x")
	}
	var log bytes.Buffer
	skipped, failed := Applier{Trace: true}.Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
	if skipped+failed != 0 {
		t.Fatalf("skipped %d, failed %d:\n%s", skipped, failed, log.String())
	}
	// The top folder, build, build/deep and build/deep/er; .git, tracked.txt, build and the five under it.
	if want := TracedNote + "every listing ended with nothing left (4 folders, 8 entries, "; !strings.Contains(log.String(), want) {
		t.Errorf("want %q in:\n%s", want, log.String())
	}
	if _, err := os.Lstat(left); err == nil {
		t.Error("the folder is still there")
	}
	if list := fx.run(fx.repo, "git", "worktree", "list"); strings.Contains(list, left) {
		t.Errorf("git still has the worktree:\n%s", list)
	}
	if fx.run(fx.repo, "git", "branch", "--list", "left") != "" {
		t.Error("the branch is still there")
	}
}

func TestApplyDoesNotTraceAWorktreeGitWouldRefuse(t *testing.T) {
	for name, c := range map[string]struct {
		spoil func(fx *fixture, path string)
		why   string
	}{
		"uncommitted work": {func(fx *fixture, path string) { fx.write(filepath.Join(path, "new.txt"), "mine") }, "it has changes that are not committed"},
		"locked":           {func(fx *fixture, path string) { fx.run(fx.repo, "git", "worktree", "lock", path) }, "it is locked"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			left := fx.add("left", "left")
			c.spoil(fx, left)
			var log bytes.Buffer
			_, failed := Applier{Trace: true}.Apply([]Step{{Repo: fx.repo, Path: left, Branch: "left", State: Merged}}, nil, &log)
			if failed != 1 || !strings.Contains(log.String(), "not traced: "+c.why) {
				t.Errorf("failed %d, want 1 and %q in:\n%s", failed, c.why, log.String())
			}
			if _, err := os.Lstat(filepath.Join(left, "tracked.txt")); err != nil {
				t.Errorf("the worktree was deleted all the same: %v", err)
			}
			if fx.run(fx.repo, "git", "branch", "--list", "left") == "" {
				t.Error("its branch was deleted")
			}
		})
	}
}

func TestTracerReportsListingsThatEndedEarly(t *testing.T) {
	tr := tracer{dirs: 9, entries: 40, early: []earlyEnd{
		{".", 187, 55, "petcarecoordination"}, {"a/build", 3, 2, "x"}, {"b", 1, 1, "y"}, {"c", 1, 1, "z"}, {"d", 1, 1, "w"}, {"e", 1, 1, "v"},
	}}
	want := "the listing of the top folder ended after 187 entries with 55 left, petcarecoordination first; " +
		"the listing of a/build ended after 3 entries with 2 left, x first; " +
		"the listing of b ended after 1 entries with 1 left, y first; " +
		"the listing of c ended after 1 entries with 1 left, z first; " +
		"2 more listings ended early (9 folders, 40 entries, 61s)"
	if got := tr.report(61 * time.Second); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
