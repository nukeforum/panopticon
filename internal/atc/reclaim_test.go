package atc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reclaimFixture is ATC on a machine whose clock is the real one, so that the age of a
// file on disk means what it says, with a real clone whose worktrees sit under ATC's root.
func reclaimFixture(t *testing.T) (*Env, *machine, *gitRepo) {
	t.Helper()
	e, w := fixture(t)
	w.now = float64(time.Now().Unix())
	g := newGitRepo(t)
	write(t, filepath.Join(g.repo, ".gitignore"), "/app/build/\n/kept/build/\n.gradle/\n")
	write(t, filepath.Join(g.repo, "gradle", "wrapper", "gradle-wrapper.properties"),
		"distributionUrl=https\\://services.gradle.org/distributions/gradle-9.2.0-bin.zip\n")
	g.git(g.repo, "add", ".gitignore", "gradle")
	g.git(g.repo, "commit", "-q", "-m", "ignore build output")
	g.git(g.repo, "push", "-q", "origin", "HEAD:develop")
	g.git(g.repo, "fetch", "-q")
	return e, w, g
}

// checkout is a worktree of the clone under ATC's root, last touched days ago.
func (g *gitRepo) checkout(e *Env, name string, days float64) string {
	path := worktree(e, name)
	os.Remove(path)
	g.git(g.repo, "worktree", "add", "-q", "-b", name, path)
	aged(g.t, days, filepath.Join(g.repo, ".git", "worktrees", name, "index"), filepath.Join(g.repo, ".git", "worktrees", name, "HEAD"),
		filepath.Join(g.repo, ".git", "worktrees", name, "logs", "HEAD"))
	return path
}

// aged sets files' modification time to days ago.
func aged(t *testing.T, days float64, paths ...string) {
	t.Helper()
	at := time.Now().Add(-time.Duration(days * 24 * float64(time.Hour)))
	for _, path := range paths {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func reclaim(t *testing.T, e *Env) string {
	t.Helper()
	var out strings.Builder
	if err := e.ReclaimSweep(&out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// built gives a checkout build output and a few things that only look like it.
func built(t *testing.T, g *gitRepo, path string, days float64) {
	t.Helper()
	write(t, filepath.Join(path, "app", "build", "out.bin"), "x")
	write(t, filepath.Join(path, ".gradle", "9.2.0", "cache.bin"), "x")
	write(t, filepath.Join(path, "notes", "build", "plan.txt"), "not ignored")
	write(t, filepath.Join(path, "kept", "build", "golden.txt"), "tracked")
	g.git(path, "add", "-f", "kept/build/golden.txt")
	aged(t, days, filepath.Join(path, ".gradle"), filepath.Join(path, ".gradle", "9.2.0"))
	name := filepath.Base(path)
	aged(t, days, filepath.Join(g.repo, ".git", "worktrees", name, "index"))
}

func TestReclaimIdleDaysTightensAsSpaceFalls(t *testing.T) {
	e, _ := fixture(t)
	for free, want := range map[uint64]float64{500: -1, 400: -1, 399: 7, 200: 7, 199: 3, 99: 1, 5: 1} {
		days, ok := e.reclaimIdleDays(free << 30)
		if !ok {
			days = -1
		}
		if days != want {
			t.Errorf("%d GB free: idle days %v, want %v", free, days, want)
		}
	}
}

func TestReclaimRemovesBuildOutputOfIdleCheckouts(t *testing.T) {
	e, w, g := reclaimFixture(t)
	w.free = 300 << 30
	idle := g.checkout(e, "idle", 10.5)
	built(t, g, idle, 10.5)

	out := reclaim(t, e)
	if exists(filepath.Join(idle, "app", "build")) || exists(filepath.Join(idle, ".gradle")) {
		t.Error("ignored build output of a checkout idle past the tier's days goes")
	}
	for _, kept := range []string{"notes/build/plan.txt", "kept/build/golden.txt", "gradle/wrapper/gradle-wrapper.properties"} {
		if !exists(filepath.Join(idle, kept)) {
			t.Errorf("%s is not build output git ignores and was deleted", kept)
		}
	}
	if !strings.Contains(out, "RECLAIM removed the build output of idle (idle 10 days, 2 folders)") ||
		!strings.Contains(events(t, e), `"event": "reclaim-build-output", "worktree": "idle", "folders": 2, "idle_days": 10`) {
		t.Errorf("said and logged:\n%s\n%s", out, events(t, e))
	}
	// It is not gone through again until something is built in it.
	write(t, filepath.Join(idle, "app", "build", "out.bin"), "x")
	if out := reclaim(t, e); out != "" || !exists(filepath.Join(idle, "app", "build", "out.bin")) {
		t.Errorf("a checkout already trimmed is left until it is used again: %q", out)
	}
}

func TestReclaimLeavesBuildOutputThatMayBeWanted(t *testing.T) {
	for name, setup := range map[string]func(e *Env, w *machine, path string){
		"plenty of space":           func(_ *Env, w *machine, _ string) { w.free = 500 << 30 },
		"a build is running in it":  func(_ *Env, w *machine, path string) { w.builds[path] = 77 },
		"a process is inside it":    func(_ *Env, w *machine, path string) { w.cwds = []string{path + "/app"} },
		"the reclaim is turned off": func(e *Env, _ *machine, _ string) { e.Disk.Reclaim.Seconds = 0 },
		"a full clean-up is running": func(e *Env, _ *machine, _ string) {
			writeFile(e.cleanupPath(), encode(Dict{"pid": os.Getpid(), "started": e.Now()}, false))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, w, g := reclaimFixture(t)
			w.free = 300 << 30
			path := g.checkout(e, "idle", 10)
			built(t, g, path, 10)
			setup(e, w, path)
			if out := reclaim(t, e); out != "" || !exists(filepath.Join(path, "app", "build", "out.bin")) {
				t.Errorf("the build output stays: %q", out)
			}
		})
	}
	t.Run("built in more recently than the tier allows", func(t *testing.T) {
		e, w, g := reclaimFixture(t)
		w.free = 300 << 30
		path := g.checkout(e, "recent", 10)
		built(t, g, path, 5) // the tier at 300 GB is seven days
		if out := reclaim(t, e); out != "" || !exists(filepath.Join(path, "app", "build", "out.bin")) {
			t.Errorf("the build output stays: %q", out)
		}
		w.free = 150 << 30 // three days
		if out := reclaim(t, e); !strings.Contains(out, "build output of recent") {
			t.Errorf("with less space the same checkout is due: %q", out)
		}
	})
	t.Run("a session holds it", func(t *testing.T) {
		e, w, g := reclaimFixture(t)
		w.free = 300 << 30
		path := g.checkout(e, "held", 10)
		built(t, g, path, 10)
		if reason := edit(t, e, "sess-1", path); reason != "" {
			t.Fatal(reason)
		}
		if out := reclaim(t, e); out != "" || !exists(filepath.Join(path, "app", "build", "out.bin")) {
			t.Errorf("the build output stays: %q", out)
		}
	})
	t.Run("a folder that is not a checkout", func(t *testing.T) {
		e, w, _ := reclaimFixture(t)
		w.free = 50 << 30
		// The folder sits in a repository that ignores build output, as it would
		// were the worktree root itself kept in git: git would call it ignored.
		outer := exec.Command("git", "init", "-q", e.Home)
		if out, err := outer.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		write(t, filepath.Join(e.Home, ".gitignore"), "build/\n")
		plain := worktree(e, "plain")
		write(t, filepath.Join(plain, "build", "out.bin"), "x")
		aged(t, 30, filepath.Join(plain, "build", "out.bin"), filepath.Join(plain, "build"), plain)
		if out := reclaim(t, e); out != "" || !exists(filepath.Join(plain, "build", "out.bin")) {
			t.Errorf("nothing is deleted where git cannot say what is ignored: %q", out)
		}
	})
}

func TestReclaimTrimsTheBuildCache(t *testing.T) {
	e, w := fixture(t)
	w.now = float64(time.Now().Unix())
	cache := filepath.Join(e.Home, ".gradle", "caches", "build-cache-1")
	for _, name := range []string{"old", "fresh", "build-cache-1.lock", "gc.properties"} {
		write(t, filepath.Join(cache, name), "entry")
	}
	aged(t, 5, filepath.Join(cache, "old"), filepath.Join(cache, "build-cache-1.lock"), filepath.Join(cache, "gc.properties"))
	aged(t, 1, filepath.Join(cache, "fresh"))

	w.free = 300 << 30 // seven days: nothing is that old
	if out := reclaim(t, e); out != "" || !exists(filepath.Join(cache, "old")) {
		t.Errorf("an entry used within the tier's days stays: %q", out)
	}
	w.free = 150 << 30 // three days
	out := reclaim(t, e)
	if exists(filepath.Join(cache, "old")) || !exists(filepath.Join(cache, "fresh")) ||
		!exists(filepath.Join(cache, "build-cache-1.lock")) || !exists(filepath.Join(cache, "gc.properties")) {
		t.Error("only the entry unused past the tier's days goes; Gradle's own files stay")
	}
	if !strings.Contains(out, "RECLAIM removed 1 build-cache entries unused for 3 days") ||
		!strings.Contains(events(t, e), `"event": "reclaim-build-cache", "entries": 1`) {
		t.Errorf("said and logged:\n%s\n%s", out, events(t, e))
	}
}

// finishers stands in for wtstatus and git: it records what it was asked about.
type finishers struct {
	asked   []string
	outcome mergedOutcome
}

func (f *finishers) install(e *Env) {
	e.finisher = func() func(string, string) (mergedOutcome, string) {
		return func(repo, path string) (mergedOutcome, string) {
			f.asked = append(f.asked, filepath.Base(repo)+":"+filepath.Base(path))
			return f.outcome, "wip: 1 uncommitted file(s)"
		}
	}
}

func TestReclaimRemovesFinishedSubagentWorktrees(t *testing.T) {
	e, w, g := reclaimFixture(t)
	f := &finishers{outcome: mergedRemoved}
	f.install(e)
	g.checkout(e, "agent-done", 1)
	g.checkout(e, "agent-busy", 1.0/24) // an hour ago: wtstatus would still call it in use
	g.checkout(e, "feature", 1)         // not a subagent's
	held := g.checkout(e, "agent-held", 1)
	if reason := edit(t, e, "sess-1", held); reason != "" {
		t.Fatal(reason)
	}
	w.builds[g.checkout(e, "agent-building", 1)] = 77 // idle by its files, but a build runs in it

	out := reclaim(t, e)
	if strings.Join(f.asked, " ") != "repo:agent-done" {
		t.Errorf("only an idle, unheld subagent worktree is examined, with its clone: %v", f.asked)
	}
	if !strings.Contains(out, "CLEANUP removed the finished subagent worktree agent-done") ||
		!strings.Contains(events(t, e), `"event": "cleanup-subagent", "worktree": "agent-done"`) {
		t.Errorf("said and logged:\n%s\n%s", out, events(t, e))
	}
}

func TestReclaimForgetsLeasesOfWorktreesThatAreGone(t *testing.T) {
	e, w := fixture(t)
	gone, standing, held, lined := worktree(e, "gone"), worktree(e, "standing"), worktree(e, "held"), worktree(e, "lined")
	for _, dir := range []string{gone, standing, lined} {
		if reason := edit(t, e, "sess-1", dir); reason != "" {
			t.Fatal(reason)
		}
	}
	if reason := bash(t, e, "sess-1", "adb -s emulator-5554 shell input tap 1 1", e.Home); reason != "" {
		t.Fatal(reason)
	}
	w.now += e.Workspaces.LeaseSeconds + 1 // those leases have lapsed
	if reason := edit(t, e, "sess-2", held); reason != "" {
		t.Fatal(reason)
	}
	if reason := edit(t, e, "sess-3", lined); reason != "" {
		t.Fatal(reason)
	}
	w.now += e.Workspaces.LeaseSeconds - 60 // sess-3's lease on lined has not lapsed; it goes below
	leases := e.loadLeases()
	leases["lined"]["last_seen"] = w.now - e.Workspaces.LeaseSeconds - 1
	leases["emulator-5554"]["dir"] = gone // as when a build in that worktree installed on it
	leases["no-folder-on-record"] = Dict{"session": "sess-1", "name": "s1", "last_seen": 1.0, "dir": nil}
	leases[simA] = Dict{"session": "sess-1", "name": "s1", "last_seen": 1.0, "dir": gone} // a simulator, the same way
	if err := e.saveLeases(leases); err != nil {
		t.Fatal(err)
	}
	queues := e.loadQueues()
	queues.lines["lined"] = []Dict{{"session": "sess-2", "name": "s2", "ticket": "t-1", "since": w.now, "seen": w.now}}
	if err := e.saveQueues(queues); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{gone, held, lined} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}

	out := reclaim(t, e)
	left := e.loadLeases()
	if _, still := left["gone"]; still || !strings.Contains(out, "CLEANUP forgot 1 lease(s) whose folder is gone: gone\n") ||
		!strings.Contains(events(t, e), `"event": "lease-forgotten", "worktree": "gone"`) {
		t.Errorf("a lapsed lease whose folder is gone is forgotten, said and logged:\n%s\n%v\n%s", out, left, events(t, e))
	}
	for _, key := range []string{"standing", "held", "lined", "emulator-5554", simA, "no-folder-on-record"} {
		if _, kept := left[key]; !kept {
			t.Errorf("%s is kept: its folder stands, it is held or has a line, it is an emulator or a simulator, or its folder is not on record", key)
		}
	}
	if again := reclaim(t, e); strings.Contains(again, "forgot") {
		t.Errorf("nothing more to forget: %s", again)
	}
}

func TestReclaimExaminesAKeptSubagentWorktreeOnlyOnceItChanges(t *testing.T) {
	e, w, g := reclaimFixture(t)
	f := &finishers{outcome: mergedWaiting}
	f.install(e)
	g.checkout(e, "agent-wip", 1)
	if out := reclaim(t, e) + reclaim(t, e); out != "" || len(f.asked) != 1 {
		t.Errorf("a worktree with work of its own is kept, silently, and not examined again: %q %v", out, f.asked)
	}
	// Work in it three hours from now, seen a day later.
	w.now += 3 * 3600
	at := time.Unix(int64(w.now), 0)
	os.Chtimes(filepath.Join(g.repo, ".git", "worktrees", "agent-wip", "index"), at, at)
	w.now += 24 * 3600
	if reclaim(t, e); len(f.asked) != 2 {
		t.Errorf("it is examined again once something in it has changed: %v", f.asked)
	}
	e.Disk.Reclaim.Subagents = ""
	w.now += 24 * 3600
	os.Remove(e.reclaimPath())
	if reclaim(t, e); len(f.asked) != 2 {
		t.Errorf("with no pattern, subagent worktrees are left alone: %v", f.asked)
	}
}

func TestGitRemoverRemovesOnlyAFinishedWorktreeWithNoPullRequest(t *testing.T) {
	g := newGitRepo(t)
	add := func(name string) string {
		path := filepath.Join(g.root, "wt", name)
		g.git(g.repo, "worktree", "add", "-q", "-b", name, path)
		return path
	}
	done, committed, dirty := add("done"), add("committed"), add("dirty")
	g.commit(committed, "work.txt")
	write(t, filepath.Join(dirty, "scratch.txt"), "x")
	r := g.remover(3 * time.Hour)
	if outcome, why := r.removeFinished(g.repo, done); outcome != mergedRemoved || exists(done) || g.git(g.repo, "branch", "--list", "done") != "" {
		t.Errorf("a clean worktree with nothing the base branch lacks goes, with its branch: %d (%s)", outcome, why)
	}
	for path, want := range map[string]string{committed: "wip: ", dirty: "wip: 1 uncommitted file(s)"} {
		if outcome, why := r.removeFinished(g.repo, path); outcome != mergedWaiting || !strings.HasPrefix(why, want) || !exists(path) {
			t.Errorf("%s: outcome %d (%s), want kept with %q", filepath.Base(path), outcome, why, want)
		}
	}
	// Cut from a session's own branch, which is not in the base branch and not pushed.
	parent := add("parent")
	g.commit(parent, "parent.txt")
	child := filepath.Join(g.root, "wt", "child")
	g.git(parent, "worktree", "add", "-q", "-b", "child", child)
	if outcome, why := r.removeFinished(g.repo, child); outcome != mergedRemoved || exists(child) || !exists(filepath.Join(parent, "parent.txt")) {
		t.Errorf("a worktree whose only commits are its parent branch's goes: %d (%s)", outcome, why)
	}
	if g.git(g.repo, "branch", "--list", "parent") == "" || g.git(g.repo, "branch", "--list", "child") != "" {
		t.Error("the parent's branch stays; only the subagent's own goes")
	}
	if outcome, why := g.remover(0).removeFinished(g.repo, add("fresh")); outcome != mergedWaiting || !strings.HasPrefix(why, "in-use: active ") {
		t.Errorf("one touched within two hours is in use: %d (%s)", outcome, why)
	}
}

func TestReclaimLooksAfterRunFiles(t *testing.T) {
	e, w := fixture(t)
	w.now = float64(time.Now().Unix())
	e.Devices.RunDirectory = "device-runs"
	run := filepath.Join(e.Home, ".claude", "worktrees", "android", "device-runs")
	file := func(rel, text string, days float64) string {
		path := filepath.Join(run, rel)
		write(t, path, text)
		aged(t, days, path)
		return path
	}
	old := file("emulator-5554/run-1/apk/develop.apk", "develop build", 3)
	inUse := file("emulator-5556/run-2/apk/develop.apk", "develop build", 3)
	log := file("emulator-5554/run-1/run.log", "a log, however old", 30)
	first := file("emulator-5554/run-3/apk/base.apk", "same bytes!", 1)
	second := file("emulator-5554/run-3/apk/pr.apk", "same bytes!", 0.5)
	other := file("emulator-5554/run-3/apk/p79.apk", "other bytes", 0.5)
	w.devices = []string{"emulator-5554", "emulator-5556"}
	if reason := bash(t, e, "sess-1", "adb -s emulator-5556 shell input tap 1 2", e.Home); reason != "" {
		t.Fatal(reason)
	}

	out := reclaim(t, e)
	if exists(old) || !exists(inUse) || !exists(log) {
		t.Error("a run file past its days goes, unless its device is in use; other files stay")
	}
	st := e.loadReclaim()
	if !st.Files[second].Shared || st.Files[first].Shared || st.Files[other].Shared {
		t.Errorf("the second identical copy shares the first's storage, and only it: %+v", st.Files)
	}
	if data, _ := os.ReadFile(second); string(data) != "same bytes!" {
		t.Errorf("the shared copy reads as before, got %q", data)
	}
	if got := time.Since(time.Unix(int64(mtime(second)), 0)); got < 11*time.Hour || got > 13*time.Hour {
		t.Errorf("the shared copy keeps its time, so it still ages out: %v", got)
	}
	for _, want := range []string{"RECLAIM removed 1 run files older than 2 days", "RECLAIM made 1 identical run files share their storage"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if out := reclaim(t, e); out != "" {
		t.Errorf("a second pass has nothing to do: %q", out)
	}
	e.Disk.Reclaim.RunFiles = ""
	aged(t, 9, first, second, other, inUse)
	if out := reclaim(t, e); out != "" || !exists(first) {
		t.Errorf("with no pattern, run files are left alone: %q", out)
	}
}

func TestReclaimRemovesCachesOfUnusedToolVersions(t *testing.T) {
	e, _, g := reclaimFixture(t)
	g.checkout(e, "feature", 1) // its wrapper asks for Gradle 9.2.0
	caches := filepath.Join(e.Home, ".gradle", "caches")
	old := func(path string, days float64) {
		write(t, filepath.Join(path, "data.bin"), "x")
		aged(t, days, filepath.Join(path, "data.bin"))
	}
	old(filepath.Join(caches, "9.1.0"), 60) // nothing asks for it, long unused
	old(filepath.Join(caches, "9.2.0"), 60) // a wrapper asks for it
	old(filepath.Join(caches, "9.3.0"), 60) // its daemon ran last week
	old(filepath.Join(e.Home, ".gradle", "daemon", "9.3.0"), 7)
	old(filepath.Join(caches, "9.4.0"), 10)     // used ten days ago
	old(filepath.Join(caches, "modules-2"), 60) // not a version's cache
	studio := filepath.Join(e.Home, "Library", "Caches", "Google")
	old(filepath.Join(studio, "AndroidStudio2026.9.1"), 60)  // an older version
	old(filepath.Join(studio, "AndroidStudio2026.10.1"), 60) // the newest by number, however idle

	out := reclaim(t, e)
	for path, stays := range map[string]bool{
		filepath.Join(caches, "9.1.0"): false, filepath.Join(caches, "9.2.0"): true, filepath.Join(caches, "9.3.0"): true,
		filepath.Join(caches, "9.4.0"): true, filepath.Join(caches, "modules-2"): true,
		filepath.Join(studio, "AndroidStudio2026.9.1"): false, filepath.Join(studio, "AndroidStudio2026.10.1"): true,
	} {
		if exists(path) != stays {
			t.Errorf("%s: still there %v, want %v", strings.TrimPrefix(path, e.Home), exists(path), stays)
		}
	}
	if strings.Count(out, "RECLAIM removed ") != 2 || strings.Count(events(t, e), `"event": "reclaim-cache"`) != 2 {
		t.Errorf("each removal is said and logged:\n%s\n%s", out, events(t, e))
	}
	// The check walks whole caches, so it is made once a day.
	old(filepath.Join(caches, "9.0.0"), 60)
	if out := reclaim(t, e); out != "" || !exists(filepath.Join(caches, "9.0.0")) {
		t.Errorf("the caches are not checked again within the day: %q", out)
	}
}

func samples(t *testing.T, e *Env, now float64, points ...[2]float64) {
	t.Helper()
	text := ""
	for _, p := range points { // minutes ago, GB free
		text += fmt.Sprintf(`{"t": %.1f, "free_gb": %.1f, "builds": 1}`+"\n", now-p[0]*60, p[1])
	}
	write(t, e.diskSamplesPath(), text)
}

func TestDiskTrendSaysHowFastSpaceIsFallingAndWhenBuildsStop(t *testing.T) {
	e, w := fixture(t)
	for name, c := range map[string]struct {
		free   uint64
		points [][2]float64
		want   string
	}{
		"falling":             {100, [][2]float64{{120, 130}, {60, 115}}, "falling 15.0 GB an hour over the last 120m; builds would be held in about 5 h"},
		"falling slowly":      {500, [][2]float64{{120, 504}}, "falling 2.0 GB an hour over the last 120m; builds would be held in about 10 days"},
		"steady":              {100, [][2]float64{{120, 100.4}}, "steady over the last 120m"},
		"rising":              {100, [][2]float64{{120, 96}}, "rising 2.0 GB an hour over the last 120m"},
		"after a clean-up":    {300, [][2]float64{{120, 50}, {90, 40}, {60, 330}}, "falling 30.0 GB an hour over the last 60m; builds would be held in about 9 h"},
		"only old samples":    {100, [][2]float64{{600, 300}}, ""},
		"too short to say":    {100, [][2]float64{{10, 110}}, ""},
		"nothing recorded":    {100, nil, ""},
		"under the threshold": {10, [][2]float64{{60, 20}}, "falling 10.0 GB an hour over the last 60m"},
	} {
		w.free = c.free << 30
		os.Remove(e.diskSamplesPath())
		if c.points != nil {
			samples(t, e, w.now, c.points...)
		}
		if got := e.diskDetail().Trend; got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestDiskMonitorSamplesFreeSpaceAtItsOwnPace(t *testing.T) {
	e, w := fixture(t)
	w.builds[worktree(e, "alpha")] = 5
	for i := 0; i < 11; i++ { // ten minutes of the monitor's minute
		if err := e.DiskCheck(os.Stderr); err != nil {
			t.Fatal(err)
		}
		w.now += 60
	}
	data, _ := os.ReadFile(e.diskSamplesPath())
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"free_gb": 500.0, "builds": 1`) {
		t.Errorf("one sample every five minutes, with the builds running:\n%s", data)
	}
	e.Disk.SampleSeconds = 0
	w.now += 3600
	if e.DiskCheck(os.Stderr); len(tailJSONLines(e.diskSamplesPath(), 1<<20)) != 3 {
		t.Error("turned off, nothing more is recorded")
	}
}

func TestLedgerMeasuresFoldersWhenNothingBuilds(t *testing.T) {
	e, w := fixture(t)
	roots := filepath.Join(e.Home, ".claude", "worktrees", "android")
	gradle := filepath.Join(e.Home, ".gradle")
	alpha := worktree(e, "alpha")
	os.MkdirAll(gradle, 0o755)
	w.sizes = map[string]float64{roots: 310.5, gradle: 120}
	step := func() string {
		var out strings.Builder
		if err := e.LedgerStep(&out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	w.builds[alpha] = 5
	if out := step(); out != "" || exists(e.ledgerPath()) {
		t.Errorf("nothing is measured while a build runs: %q", out)
	}
	delete(w.builds, alpha)
	if out := step(); out != "LEDGER measured 2 folders\n" {
		t.Errorf("the worktree root and the listed folders that exist are measured: %q", out)
	}
	w.now += 3600
	if out := step(); out != "" {
		t.Errorf("not again within the day: %q", out)
	}
	w.now += 24 * 3600
	w.sizes[roots] = 322.6
	step()
	rows, at := e.ledger()
	if len(rows) != 2 || rows[0] != (LedgerRow{Path: roots, GB: 322.6, ChangeGB: rows[0].ChangeGB, Compared: true}) ||
		rows[0].ChangeGB < 12.09 || rows[0].ChangeGB > 12.11 || rows[1].Path != gradle || rows[1].ChangeGB != 0 || at != w.now {
		t.Errorf("the latest measurement, largest first, with its change: %+v at %v", rows, at)
	}
	// A machine that always has a build running: the measurement waits past due for a
	// quiet moment, but not for ever.
	w.builds[alpha] = 5
	w.now += 24 * 3600
	if out := step(); out != "" {
		t.Errorf("just due, it waits for the build to end: %q", out)
	}
	w.now += 24*3600*ledgerGrace - 1
	if out := step(); out != "" {
		t.Errorf("it still waits within the grace: %q", out)
	}
	w.now++
	w.sizes[roots] = 330
	if out := step(); out != "LEDGER measured 2 folders\n" {
		t.Errorf("past the grace it is measured with a build running: %q", out)
	}
	if out := step(); out != "" {
		t.Errorf("and then not again within the day: %q", out)
	}
	delete(w.builds, alpha)
	w.sizes[roots] = 322.6
	w.now += 24 * 3600
	step()
	rows, at = e.ledger()
	if len(rows) != 2 || rows[0].GB != 322.6 || rows[0].ChangeGB > -7.39 || rows[0].ChangeGB < -7.41 || at != w.now {
		t.Errorf("the measurement taken during a build is the one compared against: %+v at %v", rows, at)
	}
	var report strings.Builder
	e.DiskReport(&report)
	if !strings.Contains(report.String(), "   322.6 GB  -7.4  "+roots) || !strings.Contains(report.String(), "   120.0 GB  +0.0  "+gradle) {
		t.Errorf("the report lists it:\n%s", report.String())
	}
}

func TestXcodeBuildOutputIsMeasuredAndCleaned(t *testing.T) {
	e, w, _ := reclaimFixture(t)
	derived := filepath.Join(e.Home, "Library", "Developer", "Xcode", "DerivedData")
	old := func(path string, days float64) {
		write(t, path, "x")
		aged(t, days, path)
	}
	old(filepath.Join(derived, "Old-abc", "Build", "Products", "app.o"), 30)   // a project nobody has built in a month
	old(filepath.Join(derived, "App-def", "Build", "Products", "app.o"), 30)   // one file of it written yesterday
	old(filepath.Join(derived, "App-def", "Logs", "build.log"), 1)             //
	old(filepath.Join(derived, "ModuleCache.noindex", "a", "module.pcm"), 6.5) // shared by every build, used this week
	old(filepath.Join(derived, "Stale.noindex", "b", "x.bin"), 8)              // a shared cache nothing has used
	old(filepath.Join(derived, "notes.txt"), 30)                               // not a folder: not ours to judge

	out := reclaim(t, e)
	for name, stays := range map[string]bool{"Old-abc": false, "App-def": true, "ModuleCache.noindex": true, "Stale.noindex": false, "notes.txt": true} {
		if exists(filepath.Join(derived, name)) != stays {
			t.Errorf("%s: still there %v, want %v", name, !stays, stays)
		}
	}
	if !exists(derived) {
		t.Errorf("the folder itself stays")
	}
	for _, name := range []string{"Old-abc", "Stale.noindex"} {
		if want := "RECLAIM removed " + filepath.Join(derived, name) + " (Xcode build output, unused for 7 days)"; !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// And what is left is in the ledger.
	w.sizes = map[string]float64{derived: 41.5}
	var said strings.Builder
	if err := e.LedgerStep(&said); err != nil {
		t.Fatal(err)
	}
	rows, _ := e.ledger()
	found := false
	for _, row := range rows {
		found = found || (row.Path == derived && row.GB == 41.5)
	}
	if !found {
		t.Errorf("Xcode's build output is measured with the other folders: %q %+v", said.String(), rows)
	}
}
