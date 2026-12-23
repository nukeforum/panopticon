package atc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	simA = "0A1B2C3D-1111-4222-8333-444455556666"
	simB = "7E8F9A0B-AAAA-4BBB-8CCC-DDDDEEEEFFFF"
)

func TestXcodeBuildCommands(t *testing.T) {
	e, _ := fixture(t)
	scripts := filepath.Join(e.Home, "scripts")
	write(t, filepath.Join(scripts, "ios.sh"), "#!/bin/bash\nset -e\nxcodebuild -scheme App test\n")
	write(t, filepath.Join(scripts, "versions.sh"), "#!/bin/bash\nxcodebuild -version\nswift --version\n")
	write(t, filepath.Join(scripts, "outer.sh"), "#!/bin/bash\n"+scripts+"/ios.sh\n")
	for command, builds := range map[string]bool{
		"xcodebuild -scheme App build":                             true,
		"xcodebuild -workspace App.xcworkspace -scheme App":        true, // no action: it builds
		"xcodebuild clean build -scheme App":                       true,
		"xcrun xcodebuild test -scheme App":                        true,
		"xcrun --sdk iphonesimulator xcodebuild build":             true,
		"DEVELOPER_DIR=/Applications/X.app xcodebuild archive":     true,
		"arch -arm64 xcodebuild build-for-testing":                 true,
		"timeout 600 xcodebuild test-without-building":             true,
		"cd ios && /usr/bin/xcodebuild -scheme App analyze | tail": true,
		"tuist build App":                    true,
		"tuist test":                         true,
		"tuist cache":                        true,
		"tuist xcodebuild build -scheme App": true,
		"mise exec -- tuist build":           true,
		"swift build -c release":             true,
		"swift test":                         true,
		"fastlane scan":                      true,
		"bundle exec fastlane ios beta":      true,
		"bash " + scripts + "/ios.sh":        true,
		scripts + "/outer.sh":                true,

		"xcodebuild -version":                                  false,
		"xcodebuild -sdk macosx -find swiftc":                  false, // what xcrun runs to find a tool
		"xcodebuild -find-executable clang":                    false,
		"xcodebuild -list -project App.xcodeproj":              false,
		"xcodebuild -showBuildSettings -scheme App":            false,
		"xcodebuild -scheme App -showdestinations":             false,
		"xcodebuild -resolvePackageDependencies":               false,
		"xcodebuild clean -scheme App":                         false,
		"xcrun xcodebuild -version":                            false,
		"xcrun --find xcodebuild":                              false,
		"tuist xcodebuild -list":                               false,
		"tuist generate":                                       false,
		"tuist install":                                        false,
		"swift package resolve":                                false,
		"swift --version":                                      false,
		"swift format .":                                       false,
		"fastlane match development":                           false,
		"bundle exec fastlane lanes":                           false,
		"bundle install":                                       false,
		"fastlane":                                             false,
		"which xcodebuild":                                     false,
		"grep -rn 'xcodebuild test' scripts":                   false,
		`echo "then run xcodebuild build"`:                     false,
		"cat fastlane/Fastfile":                                false,
		scripts + "/versions.sh":                               false,
		"git commit -m 'fastlane beta and xcodebuild archive'": false,
	} {
		if got := e.runsXcode(command, e.Home+"/"); got != builds {
			t.Errorf("%q: an Xcode build is %v, want %v", command, got, builds)
		}
		if gradle, _ := e.runsGradle(command, e.Home+"/"); gradle {
			t.Errorf("%q is no Gradle build", command)
		}
	}
	e.Builds.Xcode.BuildPatterns = nil
	p, err := compilePatterns(e)
	if err != nil {
		t.Fatal(err)
	}
	if e.patterns = p; e.runsXcode("xcodebuild build", e.Home+"/") || p.xcodeProcess != nil {
		t.Error("with no build patterns Xcode builds are not looked for")
	}
	e.Builds.Xcode.BuildPatterns = []string{"("}
	if _, err := compilePatterns(e); err == nil || !strings.Contains(err.Error(), "builds.xcode.build_patterns") {
		t.Errorf("a pattern that cannot be read is named: %v", err)
	}
}

func TestXcodeBuildTakesABuildSlotAndItsWorktree(t *testing.T) {
	e, w := fixture(t)
	e.Builds.Limit = 1
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "xcodebuild -scheme App build"
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Fatalf("the first build is let through: %s", reason)
	}
	if lease := e.loadLeases()["alpha"]; str(lease, "session") != "sess-1" || str(lease, "dir") != alpha {
		t.Errorf("the build leases the worktree it runs in: %v", lease)
	}
	// Its process shows up: xcodebuild, working in a folder of the worktree.
	w.procs = []string{"/Applications/X.app/Contents/Developer/usr/bin/xcodebuild -scheme App build"}
	w.folders = map[int]string{0: alpha + "/ios"}
	w.now += 120
	reason := bash(t, e, "sess-2", build, beta)
	if !strings.Contains(reason, "build limit reached") || !strings.Contains(reason, "1 builds are running") || !strings.Contains(reason, "alpha") {
		t.Errorf("a second Xcode build waits for the slot: %s", reason)
	}
	if !strings.Contains(events(t, e), `"what": "an Xcode build"`) {
		t.Errorf("the event says what was refused:\n%s", events(t, e))
	}
	if reason := bash(t, e, "sess-3", "./gradlew assembleDebug", worktree(e, "gamma")); !strings.Contains(reason, "build limit reached") {
		t.Errorf("a Gradle build shares the slots with it: %s", reason)
	}
	if reason := bash(t, e, "sess-2", "git -C "+alpha+" commit -m x", e.Home); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("the worktree stays its builder's while the build runs, past the lease: %s", reason)
	}
	w.now += 3 * 3600
	if reason := edit(t, e, "sess-2", alpha); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("hours on, the running build still holds it: %s", reason)
	}
	if reason := bash(t, e, "sess-1", "./gradlew assembleDebug", alpha); !strings.Contains(reason, "a build is already running in worktree 'alpha'") {
		t.Errorf("no second build in the worktree, whatever builds: %s", reason)
	}
	// It ends, and the slot goes to the one that waited.
	w.procs, w.folders = nil, nil
	w.now += e.Builds.GrantGapSeconds + 1 // the command that built may start another
	if reason := bash(t, e, "sess-2", build, beta); reason != "" {
		t.Errorf("with the build over the next one starts: %s", reason)
	}
	for _, question := range []string{"xcodebuild -version", "xcodebuild -list", "xcodebuild clean"} {
		if reason := bash(t, e, "sess-3", question, alpha); reason != "" {
			t.Errorf("%q needs no slot and no lease: %s", question, reason)
		}
	}
}

func TestRunningXcodeBuilds(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	elsewhere := filepath.Join(e.Home, "projects", "app")
	xcodebuild := "/Applications/X.app/Contents/Developer/usr/bin/xcodebuild"
	w.builds[worktree(e, "beta")] = 4001
	w.procs = []string{
		xcodebuild + " -scheme App test",                   // 7000, in alpha
		xcodebuild + " -scheme App test -only X",           // 7001, in alpha too: one build
		xcodebuild + " -sdk /sdks/MacOSX.sdk -find swiftc", // 7002: a question, which xcrun asks in swarms
		"/usr/bin/swift-build -c release",                  // 7003, outside any worktree
		xcodebuild + " clean",                              // 7004: deletes, compiles nothing
		"/bin/zsh -c tail -f xcodebuild.log",               // 7005: a mention
		xcodebuild + " -scheme Other build",                // 7006: its folder cannot be read
		"/usr/bin/java -jar /opt/tool.jar xcodebuild",      // 7007: not the program
	}
	w.folders = map[int]string{0: alpha + "/ios/App", 1: alpha, 3: elsewhere, 4: alpha}
	builds, err := e.runningBuilds(0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range builds {
		got = append(got, b.tool+"@"+b.dir+"#"+b.pid)
	}
	want := []string{"@" + filepath.Join(e.Home, ".claude", "worktrees", "android", "beta") + "#4001",
		"xcodebuild@" + alpha + "#7000", "swift-build@" + elsewhere + "#7003", "xcodebuild@pid 7006#7006"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("running builds:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if builds[1].tasks != "xcodebuild -scheme App test" || builds[1].elapsed != "02:00" {
		t.Errorf("an Xcode build carries its invocation and its time: %+v", builds[1])
	}
	// The folders cannot be read at all: each still counts as a build.
	w.folders = nil
	os.Remove(e.foldersPath())
	if builds, _ := e.runningBuilds(0); len(builds) != 5 {
		t.Errorf("without lsof every build still counts, apart: %+v", builds)
	}
	// Turned off, they are not looked for.
	e.Builds.Xcode.ProcessPattern = ""
	p, err := compilePatterns(e)
	if err != nil {
		t.Fatal(err)
	}
	if e.patterns = p; len(mustBuilds(t, e)) != 1 {
		t.Error("with no process pattern only Gradle's builds are listed")
	}
}

func TestAnXcodeBuildsFolderIsAskedForOnce(t *testing.T) {
	e, w := fixture(t)
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	in := func(want ...string) {
		t.Helper()
		var got []string
		for _, b := range mustBuilds(t, e) {
			got = append(got, b.dir)
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("builds run in %v, want %v", got, want)
		}
	}
	w.procs = []string{"xcodebuild -scheme App test"}
	in("pid 7000") // it could not be read this time, which is not remembered
	w.folders = map[int]string{0: alpha}
	in(alpha)
	asked := w.lookups
	for range 5 {
		in(alpha)
	}
	if w.lookups != asked {
		t.Fatalf("a running build's folder is asked for again, %d times", w.lookups-asked)
	}
	// Another build starts: only that one is new.
	w.procs = append(w.procs, "swift-build -c release")
	w.folders = map[int]string{1: beta}
	in(alpha, beta)
	// An hour on, another process has the first one's id.
	w.now += 3600
	w.folders = map[int]string{0: beta, 1: beta}
	in(beta)
}

func mustBuilds(t *testing.T, e *Env) []build {
	t.Helper()
	builds, err := e.runningBuilds(0)
	if err != nil {
		t.Fatal(err)
	}
	return builds
}

func TestBuildTimesSayWhatBuilt(t *testing.T) {
	e, w := fixture(t)
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	w.builds[beta] = 4001
	w.procs = []string{"/usr/bin/xcodebuild -scheme App build"}
	w.folders = map[int]string{0: alpha}
	look(t, e)
	w.now += 300
	look(t, e)
	w.procs, w.builds = nil, map[string]int{}
	look(t, e)
	lines := finishedLines(t, e)
	if len(lines) != 2 {
		t.Fatalf("both builds are logged as finished: %v", lines)
	}
	var xcode, gradle string
	for _, line := range lines {
		if strings.Contains(line, alpha) {
			xcode = line
		} else {
			gradle = line
		}
	}
	if !strings.Contains(xcode, `"tool": "xcodebuild"`) || !strings.Contains(xcode, `"tasks": "xcodebuild -scheme App build"`) {
		t.Errorf("the Xcode build names its tool: %s", xcode)
	}
	if strings.Contains(gradle, `"tool"`) {
		t.Errorf("a Gradle build is logged as it was: %s", gradle)
	}
	got := report(t, e, 24)
	if !strings.Contains(got, "by what built:") || !strings.Contains(got, "    gradle: 1 build(s)") || !strings.Contains(got, "    xcodebuild: 1 build(s)") {
		t.Errorf("the report splits the times by what built:\n%s", got)
	}
}

func TestBuildReportIsUnchangedWithOnlyGradle(t *testing.T) {
	e, w := fixture(t)
	w.builds[worktree(e, "alpha")] = 4001
	look(t, e)
	w.builds = map[string]int{}
	look(t, e)
	if got := report(t, e, 24); strings.Contains(got, "by what built") {
		t.Errorf("with one kind of build there is nothing to split:\n%s", got)
	}
}

func TestSimulatorGoesToOneSessionAtATime(t *testing.T) {
	e, _ := fixture(t)
	if reason := bash(t, e, "sess-1", "xcrun simctl boot "+simA, e.Home); reason != "" {
		t.Fatalf("the first session to drive a simulator gets it: %s", reason)
	}
	if lease := e.loadLeases()[simA]; str(lease, "session") != "sess-1" {
		t.Fatalf("it is leased by its identifier: %v", e.loadLeases())
	}
	for _, drives := range []string{
		"xcrun simctl install " + simA + " build/App.app",
		"xcrun simctl launch " + simA + " com.example.app",
		"xcrun simctl openurl " + simA + " https://example.com",
		"xcrun simctl shutdown " + simA,
		"xcrun simctl erase " + simA,
		"/Applications/X.app/Contents/Developer/usr/bin/simctl terminate " + simA + " com.example.app",
		"xcrun simctl io " + simA + " recordVideo out.mov",
		"xcrun simctl spawn " + simA + " defaults write com.example.app k v",
	} {
		reason := bash(t, e, "sess-2", drives, e.Home)
		if !strings.Contains(reason, "simulator '"+simA+"' is held by 's1'") || !strings.Contains(reason, "driving the simulator") {
			t.Errorf("%q changes a simulator another session holds: %s", drives, reason)
		}
		if !strings.Contains(reason, "A turn at a simulator is not a reservation") {
			t.Errorf("the refusal gives the rule for a simulator: %s", reason)
		}
	}
	for _, reads := range []string{
		"xcrun simctl list devices",
		"xcrun simctl get_app_container " + simA + " com.example.app",
		"xcrun simctl io " + simA + " screenshot shot.png",
		"xcrun simctl listapps " + simA,
		"xcrun simctl bootstatus " + simA,
		"ls ~/Library/Developer/CoreSimulator/Devices/" + simA,
		"xcodebuild -scheme App build -destination 'platform=iOS Simulator,id=" + simA + "'",
		"echo simctl erase " + simB,
	} {
		if reason := bash(t, e, "sess-2", reads, e.Home); reason != "" && !strings.Contains(reason, "build limit") {
			t.Errorf("%q only looks at the simulator, or builds for it: %s", reads, reason)
		}
	}
	if _, leased := e.loadLeases()[simB]; leased {
		t.Error("a simulator that was only mentioned is not leased")
	}
	// An identifier of the same shape in small letters is a session's or a run's, not a simulator's.
	if reason := bash(t, e, "sess-2", "xcrun simctl install "+strings.ToLower(simA)+" App.app", e.Home); reason != "" {
		t.Errorf("small letters name no simulator: %s", reason)
	}
	if leases := e.loadLeases(); len(leases) != 1 {
		t.Errorf("and nothing is leased under that name: %v", leases)
	}
	// Tests run through xcodebuild drive the simulator they name.
	test := "xcodebuild test -scheme App -destination 'platform=iOS Simulator,id=" + simA + "'"
	if reason := bash(t, e, "sess-2", test, worktree(e, "beta")); !strings.Contains(reason, "simulator '"+simA+"' is held by 's1'") {
		t.Errorf("a test run on a held simulator waits for it: %s", reason)
	}
	if reason := bash(t, e, "sess-1", test, worktree(e, "alpha")); reason != "" {
		t.Errorf("its holder runs tests on it: %s", reason)
	}
	if lease := e.loadLeases()[simA]; str(lease, "dir") == "" {
		t.Errorf("the simulator stays held while that build runs: %v", lease)
	}
}

func TestWatchingASimulatorKeepsItsLease(t *testing.T) {
	e, w := fixture(t)
	bash(t, e, "sess-1", "xcrun simctl boot "+simA, e.Home)
	w.now += e.Workspaces.LeaseSeconds - 60
	bash(t, e, "sess-1", "xcrun simctl io "+simA+" screenshot shot.png", e.Home)
	w.now += 120
	if reason := bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("watching its own simulator kept the lease: %s", reason)
	}
	w.now += e.Workspaces.LeaseSeconds
	if reason := bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home); reason != "" {
		t.Errorf("left alone for the lease's length it is free: %s", reason)
	}
	// Someone else's watching refreshes nothing.
	w.now += e.Workspaces.LeaseSeconds - 60
	bash(t, e, "sess-1", "xcrun simctl listapps "+simA, e.Home)
	w.now += 120
	if reason := bash(t, e, "sess-3", "xcrun simctl launch "+simA+" com.example.app", e.Home); reason != "" {
		t.Errorf("another session's look does not keep it for its holder: %s", reason)
	}
}

func TestDrivingASimulatorWithoutNamingIt(t *testing.T) {
	e, w := fixture(t)
	unnamed := []string{
		"xcrun simctl launch booted com.example.app",
		"xcrun simctl shutdown all",
		`xcrun simctl boot "iPhone 18 Pro"`,
		"xcodebuild test -scheme App",
		"xcodebuild test-without-building -scheme App -destination 'platform=iOS Simulator,name=iPhone 18 Pro'",
	}
	// None booted: nothing another session could be using.
	for _, command := range unnamed {
		if reason := bash(t, e, "sess-1", command, e.Home); reason != "" && !strings.Contains(reason, "build limit") {
			t.Errorf("%q with nothing booted: %s", command, reason)
		}
	}
	if len(e.loadLeases()) != 0 {
		t.Errorf("nothing is leased: %v", e.loadLeases())
	}
	// One booted: that is the one it lands on.
	w.sims = []string{simA}
	if reason := bash(t, e, "sess-1", unnamed[0], e.Home); reason != "" {
		t.Errorf("the one booted simulator is taken: %s", reason)
	}
	if lease := e.loadLeases()[simA]; str(lease, "session") != "sess-1" {
		t.Errorf("the booted simulator is leased: %v", e.loadLeases())
	}
	for _, command := range unnamed {
		if reason := bash(t, e, "sess-2", command, e.Home); !strings.Contains(reason, "simulator '"+simA+"' is held by 's1'") {
			t.Errorf("%q lands on a held simulator: %s", command, reason)
		}
	}
	// Several booted: it has to say which.
	w.sims = []string{simA, simB}
	for _, command := range unnamed {
		reason := bash(t, e, "sess-3", command, e.Home)
		if !strings.Contains(reason, "without naming one, and 2 are booted ("+simA+", "+simB+")") {
			t.Errorf("%q with two booted: %s", command, reason)
		}
	}
	if !strings.Contains(events(t, e), `"worktree": "all-simulators"`) {
		t.Errorf("the refusal is logged:\n%s", events(t, e))
	}
	if reason := bash(t, e, "sess-3", "xcrun simctl launch "+simB+" com.example.app", e.Home); reason != "" {
		t.Errorf("named, the free one is taken: %s", reason)
	}
	// A look names none and needs none.
	if reason := bash(t, e, "sess-3", "xcrun simctl list devices booted", e.Home); reason != "" {
		t.Errorf("listing is not driving: %s", reason)
	}
	// No simctl on the machine, or the listing turned off: nothing to land on.
	w.noSims = true
	if reason := bash(t, e, "sess-3", unnamed[0], e.Home); reason != "" {
		t.Errorf("with no simctl there is no simulator to protect: %s", reason)
	}
	w.noSims, e.Devices.SimulatorList = false, nil
	if reason := bash(t, e, "sess-3", unnamed[0], e.Home); reason != "" {
		t.Errorf("with the listing turned off nothing is asked: %s", reason)
	}
}

func TestSimulatorsAreListedWithTheEmulators(t *testing.T) {
	e, w := fixture(t)
	w.devices, w.sims = []string{"emulator-5554"}, []string{simA, simB}
	bash(t, e, "sess-1", "xcrun simctl boot "+simA, e.Home)
	var out strings.Builder
	if err := e.Emulators(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"emulator-5554  free\n", simA + "  IN USE by s1", simB + "  free\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("`emulators` lists %q:\n%s", want, out.String())
		}
	}
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, view := range snap.Emulators {
		listed = append(listed, view.Key)
	}
	if strings.Join(listed, " ") != simA+" "+simB+" emulator-5554" || len(snap.Worktrees) != 0 {
		t.Errorf("the board lists simulators with the emulators, not as worktrees: %v %v", listed, snap.Worktrees)
	}
	// One that is leased but no longer booted is not shown, as an emulator that is gone is not.
	w.sims = nil
	if snap, _ := e.Snapshot(); len(snap.Emulators) != 1 || len(snap.Worktrees) != 0 {
		t.Errorf("a simulator that is shut down drops off the board: %+v", snap.Emulators)
	}
}

func TestSimulatorIsReleasedAndQueuedForLikeAnEmulator(t *testing.T) {
	e, w := fixture(t)
	bash(t, e, "sess-1", "xcrun simctl boot "+simA, e.Home)
	reason := bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home)
	if !strings.Contains(reason, "ticket t-") || !strings.Contains(reason, "use a different simulator") {
		t.Fatalf("the second session is queued: %s", reason)
	}
	if got := e.claimSeconds(simA); got != e.Devices.ClaimSeconds {
		t.Errorf("a turn at a simulator is claimed as fast as one at an emulator: %v", got)
	}
	var out strings.Builder
	if err := e.change(&out, "release", simA, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reserved for s2") {
		t.Errorf("released, it is reserved for the next in line: %s", out.String())
	}
	if reason := bash(t, e, "sess-3", "xcrun simctl launch "+simA+" com.example.app", e.Home); !strings.Contains(reason, "reserved until") {
		t.Errorf("nobody jumps the line: %s", reason)
	}
	w.now += 30
	if reason := bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home); reason != "" {
		t.Errorf("the one it was reserved for takes it: %s", reason)
	}
}

// A simulator its holder set up for a build that is waiting in the line stays with that
// session, as an emulator does; one the waiting build does not name is given up early.
func TestSimulatorAWaitingBuildNamesStaysWithItsSession(t *testing.T) {
	const onA, plain = "xcodebuild test -scheme App -destination 'platform=iOS Simulator,id=" + simA + "'", "xcodebuild -scheme App build"
	for name, c := range map[string]struct {
		build string
		wait  bool // past a whole lease, its place in the line kept
		kept  bool
	}{
		"named by the waiting build, past a whole lease": {build: onA, wait: true, kept: true},
		"the waiting build names no simulator":           {build: plain},
	} {
		t.Run(name, func(t *testing.T) {
			e, w := fixture(t)
			if err := e.setBuildLimit(1); err != nil {
				t.Fatal(err)
			}
			alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
			if reason := bash(t, e, "sess-1", "xcrun simctl boot "+simA, e.Home); reason != "" {
				t.Fatal(reason)
			}
			if reason := bash(t, e, "sess-3", "./gradlew assembleDebug", alpha); reason != "" {
				t.Fatal(reason)
			}
			w.builds[alpha] = 5001
			w.now += e.Builds.GrantPendingSeconds
			reason := bash(t, e, "sess-1", c.build, beta)
			if !strings.Contains(reason, "build limit reached") {
				t.Fatalf("the build is over the limit: %q", reason)
			}
			if told := strings.Contains(reason, "this command named ("+simA+")"); told != (c.build == onA) {
				t.Errorf("told it keeps the simulator = %v: %q", told, reason)
			}
			for waited := 0.0; c.wait && waited <= e.Workspaces.LeaseSeconds; waited += e.Queues.TTLSeconds / 2 {
				w.now += e.Queues.TTLSeconds / 2
				if err := e.locked(func() error {
					b := e.newBoard()
					for _, entry := range b.queues.get(BuildSlot) {
						entry["seen"] = w.now
					}
					b.save()
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			w.now += e.Devices.ParkedLeaseSeconds + 1
			reason = bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			if kept := strings.Contains(reason, "held by 's1'"); kept != c.kept {
				t.Errorf("kept for its session = %v, want %v: %q", kept, c.kept, reason)
			}
		})
	}
}

// The line for a simulator is the emulator's: a turn goes to the first session that can
// use it now, not to one still waiting for a build slot.
func TestSimulatorLinePassesOverASessionWaitingForABuild(t *testing.T) {
	e, w := fixture(t)
	entry := func(n int) string {
		return fmt.Sprintf(`{"session": "sess-%[1]d", "name": "s%[1]d", "ticket": "t-%[1]d", "since": %[2]f, "seen": %[2]f}`, n, w.now-30)
	}
	write(t, e.queuesPath(), `{"build-slot": [`+entry(1)+`], "`+simA+`": [`+entry(1)+","+entry(2)+`]}`)
	var line []Dict
	if err := e.locked(func() error { line = e.newBoard().queue(simA); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(line) != 2 || str(line[0], "name") != "s2" || !has(line[0], "offered") || has(line[1], "offered") {
		t.Errorf("the turn goes to the session that can use the simulator now: %v", line)
	}
}

func TestPluginLeasesTheSimulatorItNames(t *testing.T) {
	e, _, _ := simFixture(t, `{"resources": ["`+simA+`"]}`)
	if reason := bash(t, e, "sess-1", "simtool setup --config a.yaml", e.Home); reason != "" {
		t.Fatal(reason)
	}
	if lease := e.loadLeases()[simA]; str(lease, "session") != "sess-1" {
		t.Errorf("a simulator a plugin names is leased: %v", e.loadLeases())
	}
	if strings.Contains(events(t, e), "plugin-error") {
		t.Errorf("and is not taken for a path:\n%s", events(t, e))
	}
	if reason := bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("another session waits for it: %s", reason)
	}
}

func TestConfiguredToolDrivesTheSimulatorItNames(t *testing.T) {
	e, _ := fixture(t)
	e.Devices.ToolPatterns = []string{`\bsimdrive\s+\w`}
	p, err := compilePatterns(e)
	if err != nil {
		t.Fatal(err)
	}
	e.patterns = p
	if reason := bash(t, e, "sess-1", "simdrive tap --udid "+simA+" 10 20", e.Home); reason != "" {
		t.Fatal(reason)
	}
	if reason := bash(t, e, "sess-2", "simdrive tap --udid "+simA+" 10 20", e.Home); !strings.Contains(reason, "simulator '"+simA+"' is held by 's1'") {
		t.Errorf("a configured tool drives the simulator it names: %s", reason)
	}
	if reason := bash(t, e, "sess-2", "grep "+simA+" notes.txt", e.Home); reason != "" {
		t.Errorf("a command that is no tool only mentions it: %s", reason)
	}
}

// A build whose session is in line for a simulator is a build for that simulator, which
// is what moves it up the build line once the simulator has sat unused.
func TestBuildOfASessionInLineForASimulatorIsForIt(t *testing.T) {
	e, w := fixture(t)
	entry := fmt.Sprintf(`{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": %[1]f, "seen": %[1]f}`, w.now)
	write(t, e.queuesPath(), `{"build-slot": [`+entry+`], "`+simA+`": [`+entry+`], "alpha": [`+entry+`]}`)
	var found map[string]bool
	if err := e.locked(func() error {
		b := e.newBoard()
		found = b.buildEmulators(b.queues.get(BuildSlot)[0])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || !found[simA] {
		t.Errorf("the build is for the simulator its session waits for, and for no worktree: %v", found)
	}
}

func TestBuildStartedWithAToolTakesABuildSlot(t *testing.T) {
	e, w := fixture(t)
	e.Builds.Limit = 1
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const tool = "mcp__builder__run_tests"
	input := func(dir string) map[string]any {
		return map[string]any{"scheme": "App", "options": map[string]any{"paths": []any{dir + "/ios"}}}
	}
	// Not named in the settings: the tool is no business of the hook's.
	if reason, _ := call(t, e, "sess-1", tool, input(alpha), e.Home); reason != "" || len(e.loadLeases()) != 0 {
		t.Fatalf("a tool the settings do not name is let through untouched: %s %v", reason, e.loadLeases())
	}
	e.Builds.ToolPatterns = []string{`mcp__builder__(?:run_tests|build)`}
	var err error
	if e.patterns, err = compilePatterns(e); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"mcp__builder__list_schemes", "mcp__builder__run_tests_report", "x_mcp__builder__build"} {
		if reason, _ := call(t, e, "sess-1", other, input(alpha), e.Home); reason != "" || len(e.loadLeases()) != 0 {
			t.Errorf("%s is not a build: the whole name has to match: %s %v", other, reason, e.loadLeases())
		}
	}
	if reason, _ := call(t, e, "sess-1", tool, input(alpha), e.Home); reason != "" {
		t.Fatalf("the first build is let through: %s", reason)
	}
	if lease := e.loadLeases()["alpha"]; str(lease, "session") != "sess-1" || str(lease, "dir") != alpha {
		t.Errorf("the build leases the worktree its input names: %v", lease)
	}
	// Before its process shows up the grant already counts against the limit.
	reason, _ := call(t, e, "sess-2", tool, map[string]any{"scheme": "App"}, beta)
	if !strings.Contains(reason, "build limit reached") {
		t.Errorf("a second tool build waits for the slot: %s", reason)
	}
	if !strings.Contains(events(t, e), `"what": "a build started with `+tool+`"`) {
		t.Errorf("the event says what was refused:\n%s", events(t, e))
	}
	if reason := bash(t, e, "sess-3", "./gradlew assembleDebug", worktree(e, "gamma")); !strings.Contains(reason, "build limit reached") {
		t.Errorf("a Gradle build shares the slots with it: %s", reason)
	}
	w.procs = []string{"/Applications/X.app/Contents/Developer/usr/bin/xcodebuild -scheme App test"}
	w.folders = map[int]string{0: alpha + "/ios"}
	w.now += 120
	if reason, _ := call(t, e, "sess-1", "mcp__builder__build", input(alpha), e.Home); !strings.Contains(reason, "a build is already running in worktree 'alpha'") {
		t.Errorf("no second build in the worktree, whatever starts it: %s", reason)
	}
	// It ends; the one that waited names no folder, so it builds where its session is.
	w.procs, w.folders = nil, nil
	w.now += e.Builds.GrantGapSeconds + 1
	if reason, _ := call(t, e, "sess-2", tool, map[string]any{"scheme": "App"}, beta); reason != "" {
		t.Errorf("with the build over the next one starts: %s", reason)
	}
	if lease := e.loadLeases()["beta"]; str(lease, "session") != "sess-2" {
		t.Errorf("with no folder in its input the build is in the session's worktree: %v", lease)
	}
	// Outside any worktree it still needs a slot, and leases nothing.
	if reason, _ := call(t, e, "sess-3", tool, map[string]any{"scheme": "App"}, e.Home); !strings.Contains(reason, "build limit reached") {
		t.Errorf("a build outside the worktrees is counted too: %s", reason)
	}
	e.Builds.ToolPatterns = []string{`mcp__(`}
	if _, err := compilePatterns(e); err == nil || !strings.Contains(err.Error(), "builds.tool_patterns") {
		t.Errorf("a pattern that does not compile is named: %v", err)
	}
}

func TestASlotIsKeptWhileItsCommandPreparesTheBuild(t *testing.T) {
	const python = "/opt/python/Python.app/Contents/MacOS/Python"
	for _, c := range []struct {
		name, process string
		folder        string // under the worktrees; "" when it cannot be read
		kept          bool
	}{
		{"works in the worktree", "/opt/bin/tuist test App", "alpha/ios", true},
		{"names the worktree", python + ` client.py call run_tests {"path":"ALPHA"}`, "", true},
		{"a launcher in front", "mise exec -- tuist build App", "alpha", true},
		{"works in another worktree", "/opt/bin/tuist test App", "beta", false},
		{"names another worktree", python + ` client.py call run_tests {"path":"BETA"}`, "alpha", false},
		{"not a build", "/opt/bin/tuist generate", "alpha", false},
		{"a mention", "/bin/zsh -c tuist test App", "alpha", false},
		{"over", "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, w := fixture(t)
			e.Builds.Limit = 1
			e.Builds.Xcode.BuildPatterns = append(e.Builds.Xcode.BuildPatterns, `python[\d.]*\s+\S+\.py\s+call\s+run_tests\b`)
			var err error
			if e.patterns, err = compilePatterns(e); err != nil {
				t.Fatal(err)
			}
			alpha, beta, gamma := worktree(e, "alpha"), worktree(e, "beta"), worktree(e, "gamma")
			if reason := bash(t, e, "sess-1", "tuist test App", alpha); reason != "" {
				t.Fatalf("the first build is let through: %s", reason)
			}
			if c.process != "" {
				w.procs = []string{strings.NewReplacer("ALPHA", alpha, "BETA", beta).Replace(c.process)}
			}
			if c.folder != "" {
				w.folders = map[int]string{0: filepath.Join(filepath.Dir(alpha), c.folder)}
			}
			for range 3 { // looked at again and again, minutes past the pending time
				w.now += e.Builds.GrantPendingSeconds + 1
				reason := bash(t, e, "sess-2", "./gradlew assembleDebug", gamma)
				if kept := strings.Contains(reason, "build limit reached"); kept != c.kept {
					t.Fatalf("slot kept: %v, want %v: %s", kept, c.kept, reason)
				}
				if !c.kept {
					return
				}
			}
			// The command ends without having built anything: the slot is free at once.
			w.procs, w.folders = nil, nil
			if reason := bash(t, e, "sess-2", "./gradlew assembleDebug", gamma); reason != "" {
				t.Errorf("with the command over the slot is free: %s", reason)
			}
		})
	}
}
