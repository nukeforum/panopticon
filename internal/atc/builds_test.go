package atc

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// look is one pass of the build watch.
func look(t *testing.T, e *Env) {
	t.Helper()
	if err := e.BuildWatch(); err != nil {
		t.Fatal(err)
	}
}

// finishedLines is the build-finished events logged so far.
func finishedLines(t *testing.T, e *Env) []string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(events(t, e), "\n") {
		if strings.Contains(line, `"event": "build-finished"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

// The fake machine's builds have always been running for a minute when first seen.
func TestBuildTimeIsLoggedOnceWhenTheBuildEnds(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	w.builds[alpha] = 4001
	for i := 0; i < 3; i++ { // seen at 0s, 10s and 20s
		look(t, e)
		w.now += 10
	}
	if got := finishedLines(t, e); len(got) != 0 {
		t.Fatalf("logged while still running: %v", got)
	}
	delete(w.builds, alpha)
	look(t, e)
	got := finishedLines(t, e)
	if len(got) != 1 {
		t.Fatalf("want one build-finished, got %v", got)
	}
	for _, want := range []string{`"dir": "` + alpha + `"`, `"seconds": 80`, `"with": 1.0`, `"tasks": "assembleDebug"`} {
		if !strings.Contains(got[0], want) {
			t.Errorf("event lacks %s: %s", want, got[0])
		}
	}
	look(t, e)
	if again := finishedLines(t, e); len(again) != 1 {
		t.Errorf("logged again on the next look: %v", again)
	}
}

func TestBuildTimeRecordsHowManyBuildsRanAlongside(t *testing.T) {
	e, w := fixture(t)
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	w.builds[alpha] = 4001
	look(t, e) // alone
	w.builds[beta] = 4002
	look(t, e) // two
	look(t, e) // two
	delete(w.builds, alpha)
	look(t, e)
	got := finishedLines(t, e)
	if len(got) != 1 || !strings.Contains(got[0], `"with": 1.7`) || !strings.Contains(got[0], alpha) {
		t.Fatalf("want alpha finished with 1.7 alongside, got %v", got)
	}
}

func TestBuildWatchSkipsALookTheMachineIsTooBusyFor(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	w.builds[alpha] = 4001
	look(t, e)
	w.slow = true
	w.now += 10
	look(t, e) // no process list: the build must not be taken for ended
	w.slow = false
	w.now += 10
	look(t, e)
	if got := finishedLines(t, e); len(got) != 0 {
		t.Fatalf("a build still running was logged as finished: %v", got)
	}
	delete(w.builds, alpha)
	look(t, e)
	if got := finishedLines(t, e); len(got) != 1 || !strings.Contains(got[0], `"seconds": 80`) {
		t.Fatalf("want one build of 80s, got %v", got)
	}
}

func TestBuildWatchTellsAReusedProcessIDFromTheBuildBefore(t *testing.T) {
	e, w := fixture(t)
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	w.builds[alpha] = 4001
	look(t, e)
	delete(w.builds, alpha)
	w.builds[beta] = 4001 // between two looks
	w.now += 10
	look(t, e)
	got := finishedLines(t, e)
	if len(got) != 1 || !strings.Contains(got[0], alpha) {
		t.Fatalf("want alpha's build finished, got %v", got)
	}
	delete(w.builds, beta)
	look(t, e)
	if got := finishedLines(t, e); len(got) != 2 || !strings.Contains(got[1], beta) {
		t.Fatalf("want beta's build finished next, got %v", got)
	}
}

func TestBuildWatchKeepsALongCommandLineShort(t *testing.T) {
	e, w := fixture(t)
	w.builds[worktree(e, "alpha")] = 4001
	look(t, e)
	if got := e.loadWatched()["4001"].Tasks; got != "assembleDebug" {
		t.Fatalf("tasks = %q", got)
	}
	if got := firstRunes(strings.Repeat("é", maxTasks+50), maxTasks); got != strings.Repeat("é", maxTasks) {
		t.Errorf("kept %d characters of a long command line", len([]rune(got)))
	}
	if got := firstRunes("", maxTasks); got != "" {
		t.Errorf("nothing became %q", got)
	}
}

// report is what `builds` prints for the last hours.
func report(t *testing.T, e *Env, hours float64) string {
	t.Helper()
	var out strings.Builder
	if err := e.BuildReport(&out, hours); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestBuildReportWithNothingRecorded(t *testing.T) {
	e, _ := fixture(t)
	got := report(t, e, 24)
	for _, want := range []string{"no build is recorded as finished in the last 24h", "the tuner has no samples"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
}

func TestBuildReportSumsUpTheWindow(t *testing.T) {
	e, w := fixture(t)
	finished := func(seconds int, with float64, dir string) {
		t.Helper()
		if err := e.logEvent("build-finished", F("dir", dir), F("seconds", seconds), F("with", round1(with)), F("tasks", "assemble")); err != nil {
			t.Fatal(err)
		}
	}
	finished(5000, 1, "/old") // three hours before the report: outside a two-hour window
	w.now += 3 * 3600
	finished(60, 1, "/a")
	finished(120, 1.4, "/b")
	finished(300, 2.6, "/c")
	finished(600, 3, "/d")
	tune := ""
	for _, sample := range []string{
		`"builds": 3, "limit": 3, "queued": 2, "idle": 0`,
		`"builds": 3, "limit": 3, "queued": 2, "idle": 10`,
		`"builds": 2, "limit": 3, "queued": 2, "idle": 40`,
		`"builds": 1, "limit": 3, "queued": 0, "idle": 80`,
	} {
		tune += `{"t": "` + e.stamp("15:04:05") + `", ` + sample + "}\n"
		w.now += 60
	}
	write(t, e.tunePath(), tune)

	got := report(t, e, 2)
	for _, want := range []string{
		"builds finished in the last 2h: 4 (2.0 an hour), 18m00s of building in all",
		"average 4m30s, median 2m00s, 9 in 10 under 10m00s",
		"longest 10m00s: /d assemble",
		"1 at once: 2 build(s), average 1m30s, median 1m00s",
		"3 at once: 2 build(s), average 7m30s, median 5m00s",
		"from the tuner's 4 samples",
		"builds were waiting in 3; a slot was not building in 1 of those (33%)",
		"CPU idle averaged 5% with every slot building (2 samples)",
		"CPU idle averaged 60% with fewer (2 samples)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/old") || strings.Contains(got, "2 at once") {
		t.Errorf("report counts a build outside the window or a group with no builds:\n%s", got)
	}
	if all := report(t, e, 4); !strings.Contains(all, "in the last 4h: 5 ") || !strings.Contains(all, "longest 1h23m: /old") {
		t.Errorf("a longer window should take in the older build:\n%s", all)
	}
}

// A build behind a function, a brace group or a branch is still a build: one such
// command ran its builds past the limit, unseen.
func TestBuildBehindAFunctionOrGroupIsHeldToTheLimit(t *testing.T) {
	headless := "gw() { JAVA_TOOL_OPTIONS=\"-Da=true -Db=true\" ./gradlew \"-Dorg.gradle.jvmargs=$(grep '^org.gradle.jvmargs=' gradle.properties | cut -d= -f2-) -Dc=true\" \"$@\"; }\n" +
		"gw :app:test --continue > /tmp/out.log 2>&1; echo \"exit=$?\""
	for name, command := range map[string]string{
		"function on one line":   "gw() { ./gradlew \"$@\"; }\ngw assembleDebug",
		"function with settings": headless,
		"brace group":            "{ ./gradlew assembleDebug; }",
		"then branch":            "if true; then ./gradlew assembleDebug; fi",
		"loop body":              "for i in 1 2; do ./gradlew assembleDebug; done",
		"negated":                "! ./gradlew assembleDebug",
		"script in a group":      "{ ./build.sh; }",
	} {
		t.Run(name, func(t *testing.T) {
			e, w := fixture(t)
			for i := 0; i < e.buildLimit(); i++ {
				w.builds[worktree(e, "busy"+string(rune('a'+i)))] = 4001 + i
			}
			if reason := bash(t, e, "sess-1", command, worktree(e, "alpha")); !strings.Contains(reason, "ticket t-") {
				t.Fatalf("let through with every slot taken: %q", reason)
			}
		})
	}
	// What only looks like one of those is still not a build.
	for name, command := range map[string]string{
		"a query in a group":  "{ ./gradlew --status; }",
		"a mention in a loop": "for f in gradlew settings.gradle; do echo $f; done",
		"then echo":           "if true; then echo ./gradlew assembleDebug; fi",
	} {
		t.Run(name, func(t *testing.T) {
			e, w := fixture(t)
			for i := 0; i < e.buildLimit(); i++ {
				w.builds[worktree(e, "busy"+string(rune('a'+i)))] = 4001 + i
			}
			if reason := bash(t, e, "sess-1", command, worktree(e, "alpha")); reason != "" {
				t.Fatalf("refused: %q", reason)
			}
		})
	}
}

func TestStatusListsLoopsLeftWaitingForATicketThatIsGone(t *testing.T) {
	known := map[string]bool{"t-aaaaaa": true}
	processes := strings.Join([]string{
		`101 19:02:11 /bin/zsh -c until ! pgrep -f "atc wait t-f284d4"; do sleep 30; done`,
		`102 00:05 panopticon atc wait t-aaaaaa`,
		`103 00:09 /bin/zsh -c until ! pgrep -f 'atc wait t-aaaaaa'; do sleep 30; done`,
		`104 01:00 vim notes-about-wait.txt`,
		`105 02:00 /usr/bin/java -jar /w/gradle/wrapper/gradle-wrapper.jar assembleDebug`,
		``,
	}, "\n")
	got := staleWaiters(processes, known)
	if len(got) != 1 || !strings.Contains(got[0], "pid 101, up 19:02:11, waits for ticket t-f284d4, which is in no line") {
		t.Fatalf("want only the loop on the ticket that is gone, got %q", got)
	}
	if none := staleWaiters("", known); len(none) != 0 {
		t.Errorf("no processes gave %q", none)
	}

	e, w := fixture(t)
	w.procs = []string{`/bin/zsh -c until ! pgrep -f "atc wait t-f284d4"; do sleep 30; done`}
	var out strings.Builder
	if err := e.Status(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stale waiter: pid 7000, up 02:00, waits for ticket t-f284d4") {
		t.Errorf("status does not list it:\n%s", out.String())
	}
}

func TestDenialsSayToRunTheWaitAlone(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	for i := 0; i < e.buildLimit(); i++ {
		w.builds[worktree(e, "busy"+string(rune('a'+i)))] = 4001 + i
	}
	held := edit(t, e, "sess-1", alpha)
	if held != "" {
		t.Fatal(held)
	}
	for name, reason := range map[string]string{
		"worktree":   edit(t, e, "sess-2", alpha),
		"build slot": bash(t, e, "sess-3", "./gradlew assembleDebug", worktree(e, "beta")),
	} {
		if !strings.Contains(reason, "ticket t-") || !strings.Contains(reason, "do not wrap it in a loop or watch for it with pgrep") {
			t.Errorf("%s denial does not say to run the wait alone: %s", name, reason)
		}
	}
}

// TestWaitOutlastsAMachineTooBusyToList: a poll the process list does not answer in time
// is not the end of the wait (exit 1 says the ticket left the line). The waiter says why
// it is still waiting and looks again, and is told when its turn comes.
func TestWaitOutlastsAMachineTooBusyToList(t *testing.T) {
	e, w := fixture(t)
	write(t, e.queuesPath(), fmt.Sprintf(`{"build-slot": [{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": %[1]f, "seen": %[1]f, "offered": %[1]f}]}`, w.now))
	w.slow = true
	sleeps := 0
	w.onSleep = func() {
		if sleeps++; sleeps == 2 {
			w.slow = false
		}
	}
	var out strings.Builder
	status, err := e.Wait(&out, "t-1")
	if err != nil || status != 0 {
		t.Fatalf("want the turn (0, nil), got %d, %v:\n%s", status, err, out.String())
	}
	if got := strings.Count(out.String(), "ps did not answer within 4s"); got != 1 {
		t.Errorf("want the slow look said once, got %d:\n%s", got, out.String())
	}
	if sleeps != 2 {
		t.Errorf("want two pauses before the look that answered, got %d", sleeps)
	}
}

// TestWaitEndsOnAnErrorThatIsNotSlowness: only running out of time is waited out.
func TestWaitEndsOnAnErrorThatIsNotSlowness(t *testing.T) {
	e, _ := fixture(t)
	file := filepath.Join(t.TempDir(), "a-file")
	write(t, file, "")
	e.Dir = filepath.Join(file, "atc") // cannot be made
	var out strings.Builder
	if _, err := e.Wait(&out, "t-1"); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("a state folder that cannot be made must end the wait with its error, got %v:\n%s", err, out.String())
	}
}

func TestSlotOfABuildOnlyTheServiceSawIsFreeAfterTheGap(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	e.Builds.GrantGapSeconds = 10
	alpha := worktree(e, "alpha")
	free := func() int {
		t.Helper()
		n := 0
		if err := e.locked(func() error { b := e.newBoard(); n = b.freeSlots(); b.save(); return nil }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	look := func() {
		t.Helper()
		if err := e.BuildWatch(); err != nil {
			t.Fatal(err)
		}
	}
	if reason := bash(t, e, "sess-1", "./gradlew installDist", alpha); reason != "" {
		t.Fatal(reason)
	}
	look() // its process has not shown up yet: that says nothing
	w.now += e.Builds.GrantGapSeconds + 1
	if free() != 0 {
		t.Fatal("a build still starting lost its slot to a look that did not find it")
	}
	w.builds[alpha] = 5001
	look() // no hook call is made while it runs
	delete(w.builds, alpha)
	w.now += e.Builds.GrantGapSeconds - 1
	if free() != 0 {
		t.Fatal("the slot is free inside the gap")
	}
	w.now++
	if w.now-num(e.loadGrants()[0], "t") >= e.Builds.GrantPendingSeconds {
		t.Fatal("the test proves nothing: the slot would be free by now anyway")
	}
	if free() != 1 {
		t.Fatal("a build the service saw come and go holds its slot as if it had yet to start")
	}
}

func TestLookBegunBeforeASlotWasGivenDoesNotMarkIt(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	began := w.now
	w.now++ // the process list was slow; meanwhile the last build ended and another was let through
	if reason := bash(t, e, "sess-1", "./gradlew assembleDebug", alpha); reason != "" {
		t.Fatal(reason)
	}
	if err := e.sawBuilding([]build{{dir: alpha}}, began); err != nil {
		t.Fatal(err)
	}
	if has(e.loadGrants()[0], "seen") {
		t.Fatal("a build still starting is taken for the one that ran there before it")
	}
	if err := e.sawBuilding([]build{{dir: alpha}}, w.now); err != nil {
		t.Fatal(err)
	}
	if !has(e.loadGrants()[0], "seen") {
		t.Fatal("a build seen running is not marked")
	}
}
