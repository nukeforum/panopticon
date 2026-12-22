package atc

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// machine is a World for tests: a clock that only moves when told, a process table and
// an adb that hold what the test put there.
type machine struct {
	home    string
	now     float64
	builds  map[string]int // worktree dir -> pid
	devices []string
	dead    map[int]bool
	tickets int
	free    uint64             // bytes free on the disk
	noDisk  bool               // the disk cannot be read
	idle    float64            // CPU idle %, as iostat reports it
	ran     []string           // commands other than ps and adb, as run
	onLine  func()             // called after each line a streamed command prints
	cwds    []string           // working directories of running processes, as lsof lists them
	sizes   map[string]float64 // folder -> GB, as du measures it
	// plugins: what a plugin program prints, by program; "!" for one that cannot be run.
	plugins map[string]string
	asked   []string // each request a plugin was run with
	// Emulators beyond the ready ones in devices.
	offline  []string          // listed by adb, not ready
	booting  map[string]bool   // ready for adb, not yet booted
	avds     map[string]string // serial -> the AVD its process runs
	uptimes  map[string]string // AVD -> how long its process has run, as ps prints it; one minute if absent
	started  [][]string        // each command Start was given
	startErr error
	slow     bool // the process list does not answer in time
	deaf     bool // an emulator told to shut down does not answer in time
	// exits: the status a command exits with when it is not 0, by its first word or its
	// whole text; what it prints is unchanged.
	exits   map[string]int
	procs   []string // other command lines running, as `ps -axo command=` lists them
	onStart func(argv []string)
	onSleep func() // called after each Sleep
	onList  func() // called once `adb devices` has its answer, before it is returned
	// Xcode: the folder each process in procs works in, by its place there; nil when the
	// folders cannot be read. sims: the booted simulators; noSims: simctl does not answer.
	folders map[int]string
	lookups int // how often the folders were asked for
	sims    []string
	noSims  bool
	simUps  map[string]string // how long a booted simulator has been up, as ps prints it; a day if absent
}

func (w *machine) DiskSpace(string) (free, total uint64) {
	if w.noDisk {
		return 0, 0
	}
	return w.free, 1000 << 30
}

func (w *machine) HomeDir() string { return w.home }
func (w *machine) Now() float64    { return w.now }
func (w *machine) Sleep(seconds float64) {
	w.now += seconds
	if w.onSleep != nil {
		w.onSleep()
	}
}
func (w *machine) Alive(pid int) bool { return !w.dead[pid] }
func (w *machine) Signal(pid, _ int)  { w.dead[pid] = true }
func (w *machine) Start(argv []string, _ string) error {
	if w.startErr != nil {
		return w.startErr
	}
	w.started = append(w.started, argv)
	if w.onStart != nil {
		w.onStart(argv)
	}
	return nil
}
func (w *machine) Random(n int) []byte {
	w.tickets++
	b := make([]byte, n)
	b[n-1] = byte(w.tickets)
	return b
}
func (w *machine) Stream(timeout time.Duration, line func(string), argv ...string) error {
	out, err := w.Run(timeout, argv...)
	for _, text := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		line(text)
		if w.onLine != nil {
			w.onLine()
		}
	}
	return err
}

func (w *machine) Run(timeout time.Duration, argv ...string) (string, error) {
	out, err := w.run(timeout, argv...)
	for _, key := range []string{argv[0], strings.Join(argv, " ")} {
		if status := w.exits[key]; status != 0 && err == nil {
			return out, exitError{strings.Join(argv, " "), status, ""}
		}
	}
	return out, err
}

func (w *machine) run(_ time.Duration, argv ...string) (string, error) {
	switch strings.Join(argv, " ") {
	case "ps -axo pid=,etime=,command=", "ps -axo command=":
		if w.slow {
			return "", slowError{"ps did not answer within 4s"}
		}
		out := ""
		for dir, pid := range w.builds {
			line := "/usr/bin/java -Xmx64m -jar " + dir + "/gradle/wrapper/gradle-wrapper.jar assembleDebug\n"
			if argv[2] != "command=" {
				line = fmt.Sprintf("%d 01:00 %s", pid, line)
			}
			out += line
		}
		if argv[2] == "command=" {
			for _, line := range w.procs {
				out += line + "\n"
			}
		}
		if argv[2] != "command=" {
			for i, line := range w.procs {
				out += fmt.Sprintf("%d 02:00 %s\n", 7000+i, line)
			}
			for i, simulator := range w.sims {
				uptime := w.simUps[simulator]
				if uptime == "" {
					uptime = "1-00:00:00"
				}
				out += fmt.Sprintf("%d %s launchd_sim /home/CoreSimulator/Devices/%s/data/var/run/launchd_bootstrap.plist\n", 8000+i, uptime, simulator)
			}
			pid := 5000
			for _, avd := range w.avds {
				pid++
				uptime := w.uptimes[avd]
				if uptime == "" {
					uptime = "01:00"
				}
				out += fmt.Sprintf("%d %s /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd %s\n", pid, uptime, avd)
			}
		}
		return out, nil
	case "adb devices":
		out := "List of devices attached\n"
		for _, serial := range w.devices {
			out += serial + "\tdevice\n"
		}
		for _, serial := range w.offline {
			out += serial + "\toffline\n"
		}
		if w.onList != nil {
			w.onList()
		}
		return out, nil
	}
	if len(argv) > 3 && argv[0] == "adb" && argv[1] == "-s" {
		switch strings.Join(argv[3:], " ") {
		case "shell getprop sys.boot_completed":
			if w.booting[argv[2]] {
				return "\n", nil
			}
			return "1\n", nil
		case "emu avd name":
			return w.avds[argv[2]] + "\nOK\n", nil
		case "emu kill":
			if w.deaf {
				return "", slowError{"adb -s " + argv[2] + " emu kill did not answer within 15s"}
			}
			var left []string
			for _, serial := range w.devices {
				if serial != argv[2] {
					left = append(left, serial)
				}
			}
			w.devices = left
			delete(w.avds, argv[2])
			w.ran = append(w.ran, strings.Join(argv, " "))
			return "OK\n", nil
		}
	}
	switch argv[0] {
	case "iostat":
		return fmt.Sprintf("    cpu\n us sy id\n  1  2 97\n 10 20 %v\n", w.idle), nil
	case "sysctl":
		return "{ 3.50 2.00 1.00 }\n", nil
	}
	if strings.Join(argv, " ") == "xcrun simctl list devices booted" {
		if w.noSims {
			return "", fmt.Errorf("xcrun: error: unable to find utility \"simctl\"")
		}
		out := "== Devices ==\n-- iOS 27.3 --\n"
		for _, simulator := range w.sims {
			out += "    iPhone (" + simulator + ") (Booted) \n"
		}
		return out, nil
	}
	if len(argv) == 4 && strings.Join(argv[:3], " ") == "xcrun simctl shutdown" {
		if w.exits[strings.Join(argv, " ")] == 0 {
			var left []string
			for _, simulator := range w.sims {
				if simulator != argv[3] {
					left = append(left, simulator)
				}
			}
			w.sims = left
		}
		w.ran = append(w.ran, strings.Join(argv, " "))
		return "", nil
	}
	if argv[0] == "lsof" && len(argv) > 2 && argv[len(argv)-2] == "-p" {
		w.lookups++
		if w.folders == nil {
			return "", fmt.Errorf("lsof: no such process")
		}
		out := ""
		for _, pid := range strings.Split(argv[len(argv)-1], ",") {
			var at int
			fmt.Sscan(pid, &at)
			if folder, ok := w.folders[at-7000]; ok {
				out += "p" + pid + "\nfcwd\nn" + folder + "\n"
			}
		}
		return out, nil
	}
	switch argv[0] {
	case "lsof":
		out := ""
		for _, dir := range w.cwds {
			out += "p1\nn" + dir + "\n"
		}
		return out, nil
	case "taskpolicy":
		return "", fmt.Errorf("no taskpolicy on this machine") // du is then run plainly
	case "du":
		path := argv[len(argv)-1]
		return fmt.Sprintf("%d\t%s\n", int64(w.sizes[path]*(1<<20)), path), nil
	case "cp": // cp -c src dst
		data, err := os.ReadFile(argv[2])
		if err != nil {
			return "", err
		}
		return "", os.WriteFile(argv[3], data, 0o644)
	}
	if answer, ok := w.plugins[argv[0]]; ok {
		w.asked = append(w.asked, argv[len(argv)-1])
		if answer == "!" {
			return "", fmt.Errorf("%s did not answer within 10s", argv[0])
		}
		return answer, nil
	}
	w.ran = append(w.ran, strings.Join(argv, " "))
	if argv[0] == "remove" { // a clean-up step in a test: prints a line for each thing it removes
		var n int
		fmt.Sscan(argv[1], &n)
		out := ""
		for i := 1; i <= n; i++ {
			out += fmt.Sprintf("[%d/%d] git worktree remove /w/%d\n", i, n, i)
		}
		return out, nil
	}
	if argv[0] == "free-space" { // a clean-up step in a test: frees what it is told to
		var gb uint64
		fmt.Sscan(argv[1], &gb)
		w.free += gb << 30
		return "freed " + argv[1] + " GB\n", nil
	}
	return "", nil
}

// fixture is ATC on an empty machine with sessions s1..s3 alive and worktrees under the
// default root.
func fixture(t *testing.T) (*Env, *machine) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("ATC_DIR", "")
	t.Setenv("ATC_CONFIG", "")
	w := &machine{home: home, now: 1_800_000_000, builds: map[string]int{}, dead: map[int]bool{}, free: 500 << 30}
	for i := 1; i <= 3; i++ {
		record := fmt.Sprintf(`{"pid": %d, "sessionId": "sess-%d", "name": "s%d"}`, 1000+i, i, i)
		write(t, filepath.Join(home, ".claude", "sessions", fmt.Sprintf("%d.json", 1000+i)), record)
	}
	e, err := NewEnv(w)
	if err != nil {
		t.Fatal(err)
	}
	return e, w
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// worktree is a worktree folder under the default root; ATC only knows ones that exist.
func worktree(e *Env, name string) string {
	dir := filepath.Join(e.Home, ".claude", "worktrees", "android", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	return dir
}

// call runs the PreToolUse hook and returns the refusal reason ("" when allowed) and any
// note passed to the session.
func call(t *testing.T, e *Env, session, tool string, input map[string]any, cwd string) (reason, note string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"session_id": session, "tool_name": tool, "tool_input": input, "cwd": cwd})
	out, err := e.PreToolUse(strings.NewReader(string(payload)))
	if err != nil {
		t.Fatalf("hook failed: %v", err)
	}
	if out == "" {
		return "", ""
	}
	var parsed struct {
		Out struct {
			Decision string `json:"permissionDecision"`
			Reason   string `json:"permissionDecisionReason"`
			Note     string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("hook printed %q: %v", out, err)
	}
	if (parsed.Out.Decision == "deny") != (parsed.Out.Reason != "") {
		t.Fatalf("a refusal carries a reason and nothing else does: %q", out)
	}
	return parsed.Out.Reason, parsed.Out.Note
}

func edit(t *testing.T, e *Env, session, dir string) string {
	reason, _ := call(t, e, session, "Edit", map[string]any{"file_path": dir + "/a.kt"}, e.Home)
	return reason
}

func bash(t *testing.T, e *Env, session, command, cwd string) string {
	reason, _ := call(t, e, session, "Bash", map[string]any{"command": command}, cwd)
	return reason
}

func TestWorktreeGoesToOneSessionAtATime(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	if reason := edit(t, e, "sess-1", alpha); reason != "" {
		t.Fatalf("the first session into a free worktree is let in: %s", reason)
	}
	reason := edit(t, e, "sess-2", alpha)
	if !strings.Contains(reason, "held by 's1'") || !strings.Contains(reason, "ticket t-") {
		t.Fatalf("a second session is refused, told who holds it and given a ticket: %q", reason)
	}
	if reason, _ := call(t, e, "sess-2", "Read", map[string]any{"file_path": alpha + "/a.kt"}, e.Home); reason != "" {
		t.Errorf("reads are never restricted: %s", reason)
	}
	if reason := edit(t, e, "sess-2", worktree(e, "beta")); reason != "" {
		t.Errorf("another worktree is unaffected: %s", reason)
	}
	// Just short of the lease's end the holder still has it; at the end it is free.
	w.now += e.Workspaces.LeaseSeconds - 1
	if reason := edit(t, e, "sess-2", alpha); reason == "" {
		t.Error("the lease holds for its full length")
	}
	w.now += 1
	if reason := edit(t, e, "sess-2", alpha); reason != "" {
		t.Errorf("the first in line gets a lapsed worktree: %s", reason)
	}
	if reason := edit(t, e, "sess-1", alpha); !strings.Contains(reason, "held by 's2'") {
		t.Errorf("the previous holder now waits like anyone else: %q", reason)
	}
}

func TestHolderThatExitedHoldsNothing(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	edit(t, e, "sess-1", alpha)
	w.dead[1001] = true
	if reason := edit(t, e, "sess-2", alpha); reason != "" {
		t.Errorf("a worktree whose holder has exited is free: %s", reason)
	}
}

func TestBuildLimit(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "./gradlew assembleDebug"
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Fatalf("a build under the limit starts: %s", reason)
	}
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	reason := bash(t, e, "sess-2", build, beta)
	if !strings.Contains(reason, "build limit reached") || !strings.Contains(reason, "#1 of 1") {
		t.Fatalf("a build over the limit is refused and queued: %q", reason)
	}
	for _, harmless := range []string{"./gradlew --status", "echo ./gradlew assembleDebug", "cat > notes <<'EOF'\n./gradlew assembleDebug\nEOF"} {
		if reason := bash(t, e, "sess-3", harmless, worktree(e, "gamma")); reason != "" {
			t.Errorf("%q is not a build and is not limited: %s", harmless, reason)
		}
	}
	delete(w.builds, alpha)
	w.now += e.Builds.GrantGapSeconds
	if reason := bash(t, e, "sess-3", build, worktree(e, "gamma")); !strings.Contains(reason, "build limit reached") {
		t.Errorf("a freed slot is kept for the session first in line, not a newcomer: %q", reason)
	}
	if reason := bash(t, e, "sess-2", build, beta); reason != "" {
		t.Errorf("the session first in line gets the freed slot: %s", reason)
	}
}

func TestScriptThatRunsABuildIsABuild(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha := worktree(e, "alpha")
	w.builds[alpha] = 5001
	scripts := filepath.Join(e.Home, "scripts")
	write(t, filepath.Join(scripts, "inner.sh"), "cd "+worktree(e, "beta")+"\n./gradlew :app:test\n")
	write(t, filepath.Join(scripts, "outer.sh"), "zsh "+scripts+"/inner.sh\n")
	write(t, filepath.Join(scripts, "plain.sh"), "echo hello\n")
	if reason := bash(t, e, "sess-2", "zsh "+scripts+"/outer.sh", e.Home); !strings.Contains(reason, "build limit reached") {
		t.Errorf("a script that runs a script that runs Gradle counts against the limit: %q", reason)
	}
	if reason := bash(t, e, "sess-3", "zsh "+scripts+"/plain.sh", e.Home); reason != "" {
		t.Errorf("a script that runs no build is not limited: %s", reason)
	}
}

// A shell script kept without the .sh extension hides a build as well as one with it.
func TestScriptWithoutAnExtensionThatRunsABuildIsABuild(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	w.builds[worktree(e, "alpha")] = 5001
	beta := worktree(e, "beta")
	tool := "#!/usr/bin/env bash\n(cd \"${DIR}\" && ./gradlew installDist --quiet)\nexec \"${CLI}\" \"$@\"\n"
	write(t, filepath.Join(beta, "scripts", "tool"), tool)
	write(t, filepath.Join(beta, "scripts", "launcher"), "#!/bin/sh\n./scripts/tool \"$@\"\n")
	write(t, filepath.Join(beta, "scripts", "plain"), "#!/bin/zsh\necho hello\n")
	write(t, filepath.Join(beta, "scripts", "notes"), "run ./gradlew build first\n")
	write(t, filepath.Join(beta, "scripts", "report"), "#!/usr/bin/env python3\n# run ./gradlew build first\n")
	write(t, filepath.Join(beta, "tool"), tool)
	write(t, filepath.Join(beta, "scripts", "daemons"), "#!/bin/sh\n./gradlew --status 2>/dev/null | grep IDLE\n../other/gradlew --stop\n")
	write(t, filepath.Join(beta, "scripts", "both"), "#!/bin/sh\n./gradlew --status\n./gradlew assembleDebug\n")
	for _, command := range []string{
		"./scripts/tool --help 2>&1 | head -30", "bash scripts/tool list", beta + "/scripts/tool list", "./scripts/launcher list",
		"./scripts/both", // asks Gradle a question, then builds
	} {
		if reason := bash(t, e, "sess-2", command, beta); !strings.Contains(reason, "build limit reached") {
			t.Errorf("%s runs Gradle and counts against the limit: %q", command, reason)
		}
	}
	for _, command := range []string{
		"./scripts/plain",        // a shell script that runs no build
		"./scripts/notes",        // not a script: no #! line
		"./scripts/report",       // a script, but not a shell's
		"./scripts/missing list", // no such file
		"cat scripts/tool",       // named, not run
		"./scripts/daemons",      // only asks Gradle about its daemons, as `./gradlew --status` does
		"sh -n scripts/tool",     // checked for syntax, not run
		"bash -n ./scripts/tool", // the same
		"tool list",              // a bare word is looked up on the PATH, not in this folder
	} {
		if reason := bash(t, e, "sess-3", command, beta); reason != "" {
			t.Errorf("%s runs no build and is not limited: %s", command, reason)
		}
	}
}

// A wrapper kept in one folder that changes into another worktree builds in that
// worktree. Its place in the module lane is held while that build runs, wherever the
// script is kept.
func TestLaneSlotIsHeldWhereAWrapperScriptBuilds(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	w.builds[worktree(e, "alpha")] = 5000 // the general line's one slot is taken
	scratch, beta, gamma := worktree(e, "scratch"), worktree(e, "beta"), worktree(e, "gamma")
	wrapper := func(name, into string) string {
		path := filepath.Join(scratch, name)
		write(t, path, "cd "+into+"\n./gradlew \"$@\" > "+scratch+"/out.log 2>&1\n")
		return path
	}
	first, second := wrapper("first.sh", beta), wrapper("second.sh", gamma)
	if reason := bash(t, e, "sess-1", first+" :feature:test", scratch); reason != "" {
		t.Fatalf("the first module build takes the lane: %s", reason)
	}
	w.builds[beta] = 5001
	w.now += e.Builds.GrantPendingSeconds + 1
	if reason := bash(t, e, "sess-1", second+" :feature:test", scratch); !strings.Contains(reason, "module") {
		t.Errorf("the lane is taken while the first wrapper's build runs in the worktree it changed into: %q", reason)
	}
	delete(w.builds, beta)
	if reason := bash(t, e, "sess-1", second+" :feature:test", scratch); reason != "" {
		t.Errorf("the lane is free once that build has ended: %s", reason)
	}
	if lease := e.loadLeases()["gamma"]; str(lease, "session") != "sess-1" {
		t.Errorf("the worktree the wrapper builds in is leased to the session: %v", lease)
	}
}

// Claude Code runs a command whose hook does not answer in time. A build ATC cannot judge
// in time is refused, so that the limit holds on an overloaded machine.
func TestBuildIsRefusedWhenATCCannotDecideInTime(t *testing.T) {
	const build = "./gradlew assembleDebug"
	untouched := func(t *testing.T, e *Env) {
		t.Helper()
		if len(e.loadLeases()) != 0 || len(e.loadGrants()) != 0 || len(e.loadQueues().lines) != 0 {
			t.Errorf("a build refused for want of time takes no lease, slot or place in line")
		}
		if !strings.Contains(events(t, e), `"event": "deny-build", "worktree": "atc"`) {
			t.Errorf("the refusal is logged: %s", events(t, e))
		}
	}
	t.Run("the process list does not answer", func(t *testing.T) {
		e, w := fixture(t)
		alpha := worktree(e, "alpha")
		w.slow = true
		if reason := bash(t, e, "sess-1", build, alpha); !strings.Contains(reason, "could not decide in time") {
			t.Errorf("a build is refused: %q", reason)
		}
		untouched(t, e)
		if reason := edit(t, e, "sess-1", alpha); reason != "" {
			t.Errorf("an edit needs no process list and goes on: %s", reason)
		}
		w.slow = false
		if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
			t.Errorf("the build starts once ATC answers again: %s", reason)
		}
	})
	t.Run("the hook started too long ago", func(t *testing.T) {
		e, _ := fixture(t)
		alpha := worktree(e, "alpha")
		e.began = time.Now().Add(-time.Duration(e.Builds.HookDeadlineSeconds+1) * time.Second)
		if reason := bash(t, e, "sess-1", build, alpha); !strings.Contains(reason, "could not decide in time") {
			t.Errorf("a build is refused: %q", reason)
		}
		untouched(t, e)
		if reason := edit(t, e, "sess-1", alpha); reason != "" {
			t.Errorf("only builds are refused for being late: %s", reason)
		}
		e.Builds.HookDeadlineSeconds = 0
		if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
			t.Errorf("no deadline, no refusal: %s", reason)
		}
	})
	t.Run("the state lock is not free", func(t *testing.T) {
		e, _ := fixture(t)
		alpha := worktree(e, "alpha")
		e.Builds.HookDeadlineSeconds = 0.2
		held := make(chan struct{})
		released := make(chan error)
		go func() {
			released <- e.locked(func() error { held <- struct{}{}; <-held; return nil })
		}()
		<-held
		asked := time.Now()
		reason := bash(t, e, "sess-1", build, alpha)
		if !strings.Contains(reason, "could not decide in time") {
			t.Errorf("a build is refused when the lock stays taken: %q", reason)
		}
		if waited := time.Since(asked); waited > 5*time.Second {
			t.Errorf("the hook gave up at its deadline, not after %s", waited)
		}
		held <- struct{}{}
		if err := <-released; err != nil {
			t.Fatal(err)
		}
		untouched(t, e)
		if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
			t.Errorf("the build starts once the lock is free: %s", reason)
		}
	})
}

func TestEmulatorGoesToOneSessionAtATime(t *testing.T) {
	e, w := fixture(t)
	w.devices = []string{"emulator-5554", "emulator-5556"}
	if reason := bash(t, e, "sess-1", "adb -s emulator-5554 shell input tap 1 2", e.Home); reason != "" {
		t.Fatalf("driving a free emulator is allowed: %s", reason)
	}
	if reason := bash(t, e, "sess-2", "adb -s emulator-5554 install app.apk", e.Home); !strings.Contains(reason, "emulator-5554") {
		t.Errorf("a second session may not drive an emulator in use: %q", reason)
	}
	if reason := bash(t, e, "sess-2", "adb -s emulator-5554 logcat -d", e.Home); reason != "" {
		t.Errorf("reading from an emulator in use is allowed: %s", reason)
	}
	if reason := bash(t, e, "sess-2", "adb -s emulator-5556 shell input tap 1 2", e.Home); reason != "" {
		t.Errorf("the other emulator is free: %s", reason)
	}
}

func TestSnapshotChangesNothing(t *testing.T) {
	e, w := fixture(t)
	e.Queues.OfferSeconds = 60
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	edit(t, e, "sess-1", alpha)
	edit(t, e, "sess-2", alpha) // queued behind s1
	edit(t, e, "sess-3", beta)
	w.builds[beta] = 5002
	w.devices = []string{"emulator-5554"}
	// Let alpha's lease lapse while s2 keeps its place in line by asking again.
	w.now += e.Workspaces.LeaseSeconds / 2
	edit(t, e, "sess-2", alpha)
	w.now += e.Workspaces.LeaseSeconds / 2
	before := stateFiles(t, e)

	// A writer would now record that alpha is reserved for s2. A snapshot works that
	// out, shows it, and leaves the files alone.
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after := stateFiles(t, e); after != before {
		t.Errorf("a snapshot must not write state:\nbefore %s\nafter  %s", before, after)
	}

	// Once the reservation is on record and has run out, a writer would log that s2's
	// place expired. A snapshot must not.
	if err := e.Status(io.Discard); err != nil {
		t.Fatal(err)
	}
	w.now += e.Queues.OfferSeconds
	before = stateFiles(t, e)
	later, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after := stateFiles(t, e); after != before {
		t.Errorf("a snapshot must not log events:\nbefore %s\nafter  %s", before, after)
	}
	for _, v := range later.Worktrees {
		if v.Key == "alpha" && (len(v.Queue) != 0 || v.State != "free (lapsed)") {
			t.Errorf("s2's turn ran out, so nobody waits for alpha: %+v", v)
		}
	}
	if err := e.Status(io.Discard); err != nil {
		t.Fatal(err)
	}
	if after := stateFiles(t, e); !strings.Contains(after, `"event": "queue-expired", "worktree": "alpha", "session": "s2"`) {
		t.Errorf("the same moment, seen by a writer, is logged (so the check above can fail):\n%s", after)
	}

	if len(snap.Builds) != 1 || snap.Builds[0].Name != "beta" || snap.Builds[0].PID != "5002" {
		t.Errorf("builds: %+v", snap.Builds)
	}
	views := map[string]ResourceView{}
	for _, v := range snap.Worktrees {
		views[v.Key] = v
	}
	if a := views["alpha"]; a.Held || a.State != "RESERVED for s2" || len(a.Queue) != 1 || !a.Queue[0].Reserved {
		t.Errorf("alpha lapsed and is reserved for the session in line: %+v", a)
	}
	if b := views["beta"]; !b.Held || b.Holder != "s3" {
		t.Errorf("beta is held past its lease because its holder's build is running: %+v", b)
	}
	if len(snap.Emulators) != 1 || snap.Emulators[0].Key != "emulator-5554" || snap.Emulators[0].Held {
		t.Errorf("emulators: %+v", snap.Emulators)
	}
	if snap.Disk.TotalBytes == 0 || snap.Disk.FreeBytes > snap.Disk.TotalBytes {
		t.Errorf("disk: %+v", snap.Disk)
	}

	// HolderOf: a lease in force, a session's own lease, a bare build, and a free worktree.
	if got := snap.HolderOf(beta+"/", nil); got != "in use by session s3" {
		t.Errorf("held worktree: %q", got)
	}
	if got := snap.HolderOf(beta, map[string]bool{"sess-3": true}); !strings.Contains(got, "a build is running") {
		t.Errorf("its own lease does not count, the running build still does: %q", got)
	}
	if got := snap.HolderOf(alpha, nil); got != "" {
		t.Errorf("a lapsed lease holds nothing: %q", got)
	}
	if got := snap.HolderOf(worktree(e, "gamma"), nil); got != "" {
		t.Errorf("an unknown worktree is free: %q", got)
	}
}

func stateFiles(t *testing.T, e *Env) string {
	t.Helper()
	entries, err := os.ReadDir(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, entry := range entries {
		if entry.Name() == "lock" {
			continue
		}
		data, _ := os.ReadFile(filepath.Join(e.Dir, entry.Name()))
		fmt.Fprintf(&all, "%s:%s\n", entry.Name(), data)
	}
	return all.String()
}

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	if s, err := LoadSettings(filepath.Join(dir, "missing.json")); err != nil || s.Builds.Limit != 4 {
		t.Errorf("no settings file means the defaults: %+v, %v", s.Builds, err)
	}
	path := filepath.Join(dir, "atc.json")
	write(t, path, `{"builds": {"heavy_modules": ["big"]}}`)
	s, err := LoadSettings(path)
	if err != nil || len(s.Builds.HeavyModules) != 1 || s.Builds.Limit != 4 || s.Workspaces.LeaseSeconds != 1800 {
		t.Errorf("a file overrides only what it names: %+v, %v", s, err)
	}
	write(t, path, `{"builds": {"heavy_module": ["big"]}}`)
	if _, err := LoadSettings(path); err == nil {
		t.Error("a misspelt setting is an error, not a silently ignored one")
	}
}

func TestInstalled(t *testing.T) {
	e, _ := fixture(t)
	if e.Installed() {
		t.Error("ATC with no lease on record is not in use")
	}
	edit(t, e, "sess-1", worktree(e, "alpha"))
	if !e.Installed() {
		t.Error("ATC that has recorded a lease is in use")
	}
}

func events(t *testing.T, e *Env) string {
	t.Helper()
	data, _ := os.ReadFile(e.eventsPath())
	return string(data)
}

func TestLowDiskHoldsBuildsUntilCleanedUp(t *testing.T) {
	e, w := fixture(t)
	e.Disk.Cleanup = []CleanupStep{{Name: "old things", Preview: []string{"show-plan"}, Apply: []string{"free-space", "30"}}}
	alpha := worktree(e, "alpha")
	const build = "./gradlew assembleDebug"
	critical := uint64(e.Disk.CriticalGB * gigabyte)

	w.free = critical // exactly at the threshold is still enough
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Fatalf("a build starts with the threshold's worth of space free: %s", reason)
	}
	w.free = critical - 1
	reason := bash(t, e, "sess-1", build, alpha)
	if !strings.Contains(reason, "critically low") || !strings.Contains(reason, "panopticon atc cleanup") || strings.Contains(reason, "ticket") {
		t.Fatalf("under the threshold a build is refused, pointed at the clean-up, and not queued: %q", reason)
	}
	if !strings.Contains(events(t, e), `"event": "deny-build", "worktree": "disk"`) {
		t.Errorf("the refusal is logged:\n%s", events(t, e))
	}
	if reason := edit(t, e, "sess-1", alpha); reason != "" {
		t.Errorf("only builds are held back: %s", reason)
	}

	// The preview removes nothing and runs only the preview commands.
	var out strings.Builder
	if status, err := e.Cleanup(&out, false); status != 0 || err != nil || w.free != critical-1 {
		t.Errorf("preview: status %d, err %v, free %d\n%s", status, err, w.free, out.String())
	}
	if len(w.ran) != 1 || w.ran[0] != "show-plan" || !strings.Contains(out.String(), "nothing has been removed") {
		t.Errorf("the preview ran %q and printed:\n%s", w.ran, out.String())
	}
	if reason := bash(t, e, "sess-1", build, alpha); reason == "" {
		t.Error("a preview does not lift the hold")
	}

	// The clean-up frees space, and builds start again.
	out.Reset()
	if status, err := e.Cleanup(&out, true); status != 0 || err != nil {
		t.Fatalf("clean-up: status %d, err %v\n%s", status, err, out.String())
	}
	if !strings.Contains(out.String(), "30.0 GB freed") {
		t.Errorf("the clean-up reports what it freed:\n%s", out.String())
	}
	log := events(t, e)
	if !strings.Contains(log, `"event": "cleanup-started"`) || !strings.Contains(log, `"freed_gb": 30.0, "still_critical": false`) {
		t.Errorf("the clean-up is logged:\n%s", log)
	}
	if _, err := os.Stat(e.cleanupPath()); err == nil {
		t.Error("the clean-up's marker is removed when it ends")
	}
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Errorf("builds start again after the clean-up: %s", reason)
	}

	// A clean-up that does not free enough leaves builds held, and says so.
	w.free = 1 << 30
	e.Disk.Cleanup[0].Apply = []string{"free-space", "2"}
	out.Reset()
	if status, _ := e.Cleanup(&out, true); status != 1 || !strings.Contains(out.String(), "builds stay held") {
		t.Errorf("an insufficient clean-up: status %d\n%s", status, out.String())
	}
	if reason := bash(t, e, "sess-1", build, alpha); reason == "" {
		t.Error("builds stay held while space is still short")
	}
}

func TestBuildsWaitForARunningCleanup(t *testing.T) {
	e, w := fixture(t)
	alpha := worktree(e, "alpha")
	write(t, e.cleanupPath(), `{"pid": 4242, "started": 1}`)
	reason := bash(t, e, "sess-1", "./gradlew assembleDebug", alpha)
	if !strings.Contains(reason, "clean-up is running") {
		t.Errorf("with plenty of space, a build still waits for a running clean-up: %q", reason)
	}
	if strings.Contains(reason, "atc cleanup") || !strings.Contains(reason, "wait for the clean-up to finish") {
		t.Errorf("a session is told to wait, not pointed at the preview: %q", reason)
	}
	var out strings.Builder
	if status, _ := e.Cleanup(&out, false); status != 1 || !strings.Contains(out.String(), "already running (pid 4242)") || len(w.ran) != 0 {
		t.Errorf("a preview beside a running clean-up scans nothing: %d %s %q", status, out.String(), w.ran)
	}
	out.Reset()
	if status, _ := e.Cleanup(&out, true); status != 1 || !strings.Contains(out.String(), "already running (pid 4242)") {
		t.Errorf("a second clean-up does not start: %d %s", status, out.String())
	}
	w.dead[4242] = true // a clean-up that died leaves its marker behind; that is not a hold
	if reason := bash(t, e, "sess-1", "./gradlew assembleDebug", alpha); reason != "" {
		t.Errorf("a dead clean-up holds nothing: %s", reason)
	}
}

func TestDiskCheckOff(t *testing.T) {
	e, w := fixture(t)
	e.Disk.CriticalGB, w.free = 0, 1
	if reason := bash(t, e, "sess-1", "./gradlew assembleDebug", worktree(e, "alpha")); reason != "" {
		t.Errorf("a threshold of 0 turns the check off: %s", reason)
	}
}

func TestDiskMonitorReportsEachChangeOnce(t *testing.T) {
	e, w := fixture(t)
	var out strings.Builder
	check := func() {
		t.Helper()
		if err := e.DiskCheck(&out); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if out.Len() != 0 || events(t, e) != "" || len(w.ran) != 0 {
		t.Errorf("a disk with room is not news: %q %q %q", out.String(), events(t, e), w.ran)
	}
	w.free = 5 << 30
	check()
	check()
	if strings.Count(events(t, e), `"event": "disk-critical", "free_gb": 5.0, "critical_gb": 20`) != 1 ||
		strings.Count(out.String(), "DISK critical") != 1 || len(w.ran) != 1 || !strings.HasPrefix(w.ran[0], "osascript -e display notification") {
		t.Errorf("going critical is logged, printed and notified once:\n%s\n%s\n%q", events(t, e), out.String(), w.ran)
	}
	w.free = 100 << 30
	check()
	check()
	if strings.Count(events(t, e), `"event": "disk-ok"`) != 1 || strings.Count(out.String(), "DISK ok") != 1 || len(w.ran) != 1 {
		t.Errorf("recovering is logged and printed once, with no notification:\n%s\n%s", events(t, e), out.String())
	}
}

func TestTunerRaisesTheLimitOnlyWhenBuildsWaitAndCPUIsIdle(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "./gradlew assembleDebug"
	bash(t, e, "sess-1", build, alpha)
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	tuner := &Tuner{e: e}
	var out strings.Builder
	steps := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if err := tuner.Step(&out); err != nil {
				t.Fatal(err)
			}
		}
	}

	w.idle = 90
	steps(2 * e.Tuner.Window)
	if e.buildLimit() != 1 || out.Len() != 0 {
		t.Errorf("at the cap with nobody waiting, the limit stays: %d %q", e.buildLimit(), out.String())
	}
	if reason := bash(t, e, "sess-2", build, beta); reason == "" {
		t.Fatal("the second build should be queued")
	}
	steps(e.Tuner.Window - 1)
	if e.buildLimit() != 1 {
		t.Error("the limit is not raised before a full window has agreed")
	}
	steps(1)
	if e.buildLimit() != 2 || !strings.Contains(out.String(), "LIMIT raised 1 -> 2") || !strings.Contains(events(t, e), `"event": "limit", "value": 2`) {
		t.Errorf("a full window at the cap with a build waiting and CPU idle raises the limit by one: %d %q", e.buildLimit(), out.String())
	}

	// Busy CPU: the limit holds, and says so once, not every window.
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	w.idle = e.Tuner.IdleToRaise // not more than the threshold
	steps(2 * e.Tuner.Window)
	if e.buildLimit() != 1 || strings.Count(out.String(), "LIMIT holding at 1") != 1 {
		t.Errorf("without CPU to spare the limit holds: %d %q", e.buildLimit(), out.String())
	}

	// Idle CPU but already at the cap on the limit itself.
	w.idle, e.Tuner.MaxLimit = 90, 1
	steps(e.Tuner.Window)
	if e.buildLimit() != 1 {
		t.Errorf("the limit never goes past its maximum: %d", e.buildLimit())
	}
	if data, _ := os.ReadFile(e.tunePath()); !strings.Contains(string(data), `"builds": 1, "limit": 1, "queued": 1, "idle": 90, "load1": 3.5}`) {
		t.Errorf("each sample is recorded:\n%s", data)
	}
}

func TestServicePlist(t *testing.T) {
	e, w := fixture(t)
	t.Setenv("PATH", "/opt/sdk/platform-tools:/usr/bin")
	t.Setenv("ATC_CONFIG", "/tmp/a&b.json")
	plist := e.servicePlist("/Users/me/tools/panopticon")
	for _, want := range []string{
		"<string>com.panopticon.atc</string>",
		"<string>/Users/me/tools/panopticon</string>\n\t\t<string>atc</string>\n\t\t<string>serve</string>",
		"<key>PATH</key>\n\t\t<string>/opt/sdk/platform-tools:/usr/bin</string>",
		"<key>ATC_CONFIG</key>\n\t\t<string>/tmp/a&amp;b.json</string>", // escaped, or the plist does not parse
		"<key>KeepAlive</key>\n\t<true/>",
		// An emulator the recycler restarts inherits both of these from the job.
		"<key>ProcessType</key>\n\t<string>Interactive</string>",
		"<key>AbandonProcessGroup</key>\n\t<true/>",
		"<string>" + e.path("serve.log") + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("the launchd job lacks %q:\n%s", want, plist)
		}
	}
	if strings.Contains(plist, "ATC_DIR") {
		t.Errorf("a variable that is not set is not passed on:\n%s", plist)
	}

	var out strings.Builder
	if status, err := e.Service(&out, "status"); status != 1 || err != nil || !strings.Contains(out.String(), "not installed") {
		t.Errorf("status before installing: %d %v %q", status, err, out.String())
	}
	if _, err := e.Service(&out, "restart"); err == nil {
		t.Error("an unknown action is an error")
	}
	if status, err := e.Service(&out, "uninstall"); status != 0 || err != nil {
		t.Errorf("uninstalling what is not installed is not an error: %d %v", status, err)
	}
	if len(w.ran) != 1 || !strings.HasPrefix(w.ran[0], "launchctl bootout gui/") {
		t.Errorf("uninstall stops the job: %q", w.ran)
	}
}

func TestCleanupReportsProgressWhileItRuns(t *testing.T) {
	e, w := fixture(t)
	e.Disk.Cleanup = []CleanupStep{{Name: "old worktrees", Apply: []string{"remove", "3"}}}
	var out strings.Builder
	var seen, shown []string
	w.onLine = func() {
		w.now += 60 // each removal takes a minute
		seen = append(seen, e.disk().Progress)
		shown = append(shown, out.String())
	}
	if status, err := e.Cleanup(&out, true); status != 0 || err != nil {
		t.Fatalf("clean-up: %d %v\n%s", status, err, out.String())
	}
	want := []string{
		"running for 1m, on old worktrees: [1/3] git worktree remove /w/1",
		"running for 2m, on old worktrees: [2/3] git worktree remove /w/2",
		"running for 3m, on old worktrees: [3/3] git worktree remove /w/3",
	}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("progress as the step ran:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(shown[0], "[1/3]") || strings.Contains(shown[0], "[2/3]") {
		t.Errorf("each line is printed as it comes, not at the end: %q", shown[0])
	}
	if e.disk().Progress != "" || e.disk().Cleaning {
		t.Errorf("a finished clean-up reports nothing: %+v", e.disk())
	}
}

func TestCleanupProgressIsNotWrittenForEveryLine(t *testing.T) {
	e, w := fixture(t)
	e.Disk.Cleanup = []CleanupStep{{Name: "old worktrees", Apply: []string{"remove", "3"}}}
	var seen []string
	w.onLine = func() { seen = append(seen, e.disk().Progress) } // no time passes between lines
	var out strings.Builder
	if _, err := e.Cleanup(&out, true); err != nil {
		t.Fatal(err)
	}
	for _, progress := range seen {
		if progress != "running for 0m, on old worktrees: [1/3] git worktree remove /w/1" {
			t.Errorf("a step's first line is recorded, and those within %vs of it are not: %q", progressSeconds, progress)
		}
	}
	if !strings.Contains(out.String(), "[3/3]") {
		t.Errorf("every line is still printed: %q", out.String())
	}
}

func TestDiskReportShowsCleanupProgress(t *testing.T) {
	e, w := fixture(t)
	write(t, e.cleanupPath(), fmt.Sprintf(`{"pid": 4242, "started": %v, "step": "old worktrees", "last": "[7/9] git worktree remove /w/7"}`, w.now-600))
	var out strings.Builder
	e.DiskReport(&out)
	if !strings.Contains(out.String(), "Clean-up: running for 10m, on old worktrees: [7/9] git worktree remove /w/7") ||
		strings.Contains(out.String(), "cleanup --apply") {
		t.Errorf("the report says how far the clean-up is, and does not offer to start one: %q", out.String())
	}
}

func TestStreamPassesLinesAsTheyArePrinted(t *testing.T) {
	var lines []string
	err := realWorld{}.Stream(10*time.Second, func(line string) { lines = append(lines, line) },
		"sh", "-c", "echo one; echo two >&2; exit 3")
	if err != nil || strings.Join(lines, ",") != "one,two" {
		t.Errorf("stdout and stderr lines, and a non-zero exit is not an error: %q, %v", lines, err)
	}
	if err := (realWorld{}).Stream(10*time.Second, func(string) {}, "/no/such/command"); err == nil {
		t.Error("a command that cannot be started is an error")
	}
	err = realWorld{}.Stream(200*time.Millisecond, func(string) {}, "sleep", "5")
	if err == nil || !strings.Contains(err.Error(), "sleep 5 did not finish within") {
		t.Errorf("a command that outlives its time is stopped and named: %v", err)
	}
}

// A Gradle task that installs or tests on devices runs on every attached one unless the
// command names a device, so with more than one attached it is refused.
func TestGradleInstallThatNamesNoDeviceIsRefused(t *testing.T) {
	e, w := fixture(t)
	w.devices = []string{"emulator-5554", "emulator-5556"}
	alpha := worktree(e, "alpha")
	const refusal = "names no device"
	for _, command := range []string{
		"./gradlew installDebug",
		"./gradlew :app:installSafetyDebug -q 2>&1 | tail -3",
		"cd " + alpha + " && ./gradlew --tests 'a.B' :app:connectedDebugAndroidTest",
		"./gradlew connectedCheck",
		"./gradlew :app:uninstallAll",
		"./gradlew assembleDebug installDebug",
		`sh -c "./gradlew installDebug"`,
		"./gradlew installDist installDebug", // the device install still counts beside the other
	} {
		if reason := bash(t, e, "sess-1", command, alpha); !strings.Contains(reason, refusal) {
			t.Errorf("%s would install on every device: %q", command, reason)
		}
	}
	for _, command := range []string{
		"ANDROID_SERIAL=emulator-5554 ./gradlew installDebug", // names its device
		"./gradlew installDist --quiet",                       // installs a program on this machine
		"./gradlew :tool:installShadowDist",
		"./gradlew assembleDebug",
		"./gradlew -x installDebug assembleDebug",               // the excluded task does not run
		`echo "then run ./gradlew installDebug"`,                // a mention
		`notify peer "it runs './gradlew installDebug' itself"`, // a mention inside a message
		"grep -rn 'gradlew installDebug' docs",
		"./gradlew --status installDebug", // a query starts no build
		"./gradlew tasks --all | grep installDebug",
	} {
		if reason := bash(t, e, "sess-1", command, alpha); strings.Contains(reason, refusal) {
			t.Errorf("%s installs on no device: %s", command, reason)
		}
	}

	w.devices = []string{"emulator-5554"}
	if reason := bash(t, e, "sess-1", "./gradlew installDebug", alpha); strings.Contains(reason, refusal) {
		t.Errorf("with one device attached there is nothing to choose between: %s", reason)
	}
}

func TestPlaceInLineThatIsDroppedIsLoggedWithWhy(t *testing.T) {
	dropped := func(log string) int { return strings.Count(log, `"event": "queue-dropped"`) }
	t.Run("its session is gone", func(t *testing.T) {
		e, w := fixture(t)
		alpha := worktree(e, "alpha")
		edit(t, e, "sess-1", alpha)
		edit(t, e, "sess-2", alpha) // sess-2 waits
		if dropped(events(t, e)) != 0 {
			t.Fatalf("a place still held is logged as dropped:\n%s", events(t, e))
		}
		w.dead[1002] = true
		edit(t, e, "sess-1", alpha)
		log := events(t, e)
		if dropped(log) != 1 || !strings.Contains(log, `"session": "s2"`) || !strings.Contains(log, `"why": "its session is not running"`) {
			t.Fatalf("the dropped place is logged once, with who and why:\n%s", log)
		}
		// Gone from the line, it is not logged again.
		edit(t, e, "sess-1", alpha)
		if dropped(events(t, e)) != 1 {
			t.Errorf("a place already dropped is logged again:\n%s", events(t, e))
		}
	})
	t.Run("it lapsed", func(t *testing.T) {
		e, w := fixture(t)
		alpha := worktree(e, "alpha")
		edit(t, e, "sess-1", alpha)
		edit(t, e, "sess-2", alpha)
		w.now += e.Queues.TTLSeconds - 1
		edit(t, e, "sess-1", alpha)
		if dropped(events(t, e)) != 0 {
			t.Fatalf("a place just short of lapsing is dropped:\n%s", events(t, e))
		}
		w.now += 1
		edit(t, e, "sess-1", alpha)
		log := events(t, e)
		want := fmt.Sprintf(`"why": "it was not retried or waited on", "unseen_seconds": %d`, int(e.Queues.TTLSeconds))
		if dropped(log) != 1 || !strings.Contains(log, want) {
			t.Fatalf("the lapsed place is logged with why and for how long (%s):\n%s", want, log)
		}
	})
	t.Run("looking at the board logs nothing", func(t *testing.T) {
		e, w := fixture(t)
		alpha := worktree(e, "alpha")
		edit(t, e, "sess-1", alpha)
		edit(t, e, "sess-2", alpha)
		w.dead[1002] = true
		if err := e.locked(func() error { e.newBoard().current("alpha"); return nil }); err != nil {
			t.Fatal(err)
		}
		if dropped(events(t, e)) != 0 {
			t.Errorf("a board that was only read logged a drop:\n%s", events(t, e))
		}
	})
	t.Run("a save that leaves the place in the line logs nothing", func(t *testing.T) {
		e, w := fixture(t)
		alpha := worktree(e, "alpha")
		edit(t, e, "sess-1", alpha)
		edit(t, e, "sess-2", alpha)
		w.dead[1002] = true
		for range 2 {
			if err := e.locked(func() error {
				b := e.newBoard()
				if len(b.queues.get("alpha")) != 1 || len(b.current("alpha")) != 0 {
					t.Fatalf("the line holds one place, of a session that is gone: %v", b.queues.get("alpha"))
				}
				b.save()
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if dropped(events(t, e)) != 0 {
			t.Fatalf("a place the saved line still holds is logged as dropped:\n%s", events(t, e))
		}
		edit(t, e, "sess-1", alpha)
		if dropped(events(t, e)) != 1 {
			t.Errorf("the place is logged once, when the line is written without it:\n%s", events(t, e))
		}
	})
}

func TestSettingsThatCannotBeUsedAreLoggedOnce(t *testing.T) {
	e, w := fixture(t)
	count := func() int { return strings.Count(events(t, e), `"event": "settings-error"`) }
	settings := filepath.Join(e.Dir, "atc.json")
	load := func() error { _, err := NewEnv(w); return err }

	if err := load(); err != nil || count() != 0 {
		t.Fatalf("good settings are an error or logged: %v\n%s", err, events(t, e))
	}
	write(t, settings, `{"builds": {"limit": 3}, "no_such_key": 1}`)
	for range 3 {
		if load() == nil {
			t.Fatal("settings with an unknown key are accepted")
		}
	}
	if log := events(t, e); count() != 1 || !strings.Contains(log, "no_such_key") {
		t.Fatalf("the trouble is logged once, naming it:\n%s", log)
	}
	// Different trouble is news.
	write(t, settings, `{"builds": `)
	load()
	load()
	if count() != 2 {
		t.Fatalf("a different error is logged once more, got %d:\n%s", count(), events(t, e))
	}
	// Put right and broken the same way again, it is said again.
	write(t, settings, `{"builds": {"limit": 3}}`)
	if err := load(); err != nil || count() != 2 {
		t.Fatalf("mended settings: %v, %d events", err, count())
	}
	write(t, settings, `{"builds": `)
	load()
	if count() != 3 {
		t.Errorf("the same trouble after a mend is not logged again: %d events", count())
	}
}

func TestCommandThatExitsNonZeroIsAnErrorOnlyWhereItHasToSucceed(t *testing.T) {
	e, w := fixture(t)
	w.exits = map[string]int{"some-tool": 3}
	if out, err := e.Run(time.Second, "some-tool", "x"); err != nil || out != "" {
		t.Errorf("Run: a non-zero exit is an error: %q, %v", out, err)
	}
	_, err := e.Check(time.Second, "some-tool", "x")
	if err == nil || !strings.Contains(err.Error(), "some-tool x exited with status 3") {
		t.Errorf("Check: a non-zero exit is not the error it should be: %v", err)
	}
	if _, err := e.Check(time.Second, "another-tool"); err != nil {
		t.Errorf("Check: a command that exits 0 is an error: %v", err)
	}
}

func TestSlotIsNotOfferedBetweenTheBuildsOfOneCommand(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "./gradlew assembleDebug"
	offered := func(session string) bool {
		t.Helper()
		var is bool
		if err := e.locked(func() error {
			b := e.newBoard()
			for _, entry := range b.queue(BuildSlot) {
				is = is || (str(entry, "session") == session && has(entry, "offered"))
			}
			b.save()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return is
	}
	// sess-1's command builds a tool, then the app: two builds, with none for a moment between.
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Fatal(reason)
	}
	w.builds[alpha] = 5001
	w.now += 5
	if reason := bash(t, e, "sess-2", build, beta); !strings.Contains(reason, "build limit reached") {
		t.Fatalf("a second build is over the limit: %q", reason)
	}
	delete(w.builds, alpha) // the first build has ended
	w.now += e.Builds.GrantGapSeconds - 1
	if offered("sess-2") {
		t.Fatal("the slot is offered to the next in line while its command may start another build")
	}
	w.builds[alpha] = 5002 // and it does
	w.now += 600
	if offered("sess-2") {
		t.Fatal("the slot is offered while the command's second build runs")
	}
	// When that build has been gone for the gap, the slot is free.
	delete(w.builds, alpha)
	w.now += e.Builds.GrantGapSeconds - 1
	if offered("sess-2") {
		t.Fatal("the slot is offered just short of the gap")
	}
	w.now += 1
	if !offered("sess-2") {
		t.Fatal("the slot is not offered once the build has been gone for the gap")
	}
}

func TestSessionStartsItsNextBuildWithoutWaitingOutTheGap(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "./gradlew assembleDebug"
	bash(t, e, "sess-1", build, alpha)
	w.builds[alpha] = 5001
	w.now += 5
	// The board sees the build running.
	if err := e.locked(func() error { b := e.newBoard(); b.freeSlots(); b.save(); return nil }); err != nil {
		t.Fatal(err)
	}
	delete(w.builds, alpha)
	w.now += 2
	// Another session's build in another worktree waits out the gap; the same session's next build does not.
	if reason := bash(t, e, "sess-2", build, beta); !strings.Contains(reason, "build limit reached") {
		t.Fatalf("another session takes the slot inside the gap: %q", reason)
	}
	if err := e.locked(func() error { b := e.newBoard(); b.dequeue(BuildSlot, "sess-2"); b.save(); return nil }); err != nil {
		t.Fatal(err)
	}
	if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
		t.Fatalf("a session's next build waits for the gap its own last build left: %s", reason)
	}
}

func TestRepeatedShortBuildsInOneFolderHoldOneSlot(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(2); err != nil {
		t.Fatal(err)
	}
	alpha, beta, gamma := worktree(e, "alpha"), worktree(e, "beta"), worktree(e, "gamma")
	const build = "./gradlew assembleDebug"
	// A tool that builds itself for a second each time it is run: no look at the process
	// list ever finds its build.
	for range 2 {
		if reason := bash(t, e, "sess-1", build, alpha); reason != "" {
			t.Fatal(reason)
		}
		w.now += 5
	}
	if reason := bash(t, e, "sess-2", build, beta); reason != "" {
		t.Fatalf("two builds let through in one folder hold two slots: %s", reason)
	}
	// The slot is held, though: with beta's that is the limit for anyone else.
	if reason := bash(t, e, "sess-3", build, gamma); !strings.Contains(reason, "build limit reached") {
		t.Fatalf("the slot of a build still starting is given away: %q", reason)
	}
	// Now that sess-3 waits, sess-1's next build goes behind it, and does not give up the
	// slot its last one holds: that build may still be starting.
	if reason := bash(t, e, "sess-1", build, alpha); !strings.Contains(reason, "You are #2 of 2") {
		t.Fatalf("a build passes the line in the slot its session's last one left: %q", reason)
	}
	if err := e.locked(func() error {
		b := e.newBoard()
		if free := b.freeSlots(); free != 0 {
			t.Errorf("a refused build gave up its session's slot: %d free", free)
		}
		b.save()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBuildIsNotRefusedForTheSlotOfItsSessionsLastOne(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, elsewhere := worktree(e, "alpha"), t.TempDir()
	const build = "./gradlew assembleDebug"
	for _, dir := range []string{alpha, elsewhere} {
		// The build dies within seconds, before anything has seen it run, and is started again.
		if reason := bash(t, e, "sess-1", build, dir); reason != "" {
			t.Fatal(reason)
		}
		w.now += 8
		if reason := bash(t, e, "sess-1", build, dir); reason != "" {
			t.Fatalf("a build in %s is refused for the slot its session's last one there holds: %s", dir, reason)
		}
		// Another session's build in that folder is another build.
		if reason := bash(t, e, "sess-2", build, dir); reason == "" {
			t.Fatalf("another session builds in %s in a slot that is not its own", dir)
		}
		if err := e.locked(func() error { b := e.newBoard(); b.dequeue(BuildSlot, "sess-2"); b.save(); return nil }); err != nil {
			t.Fatal(err)
		}
		w.now += e.Builds.GrantPendingSeconds
	}
}

func TestAdbBehindAFunctionOrVariableDrivesTheEmulator(t *testing.T) {
	e, _ := fixture(t)
	const def = `a() { adb -s emulator-5554 "$@"; }; `
	drives := []string{
		def + "a install -r app.apk 2>&1 | tail -2",
		def + "ls x | head -3; a shell input tap 1 2",
		def + "for i in 1 2; do a shell am start -n x; done",
		def + "if a shell input tap 1 2; then echo ok; fi",
		def + `echo "$(a shell pm clear x)"`,
		"a(){ adb -s emulator-5554 $*; }\na install app.apk",
		`A="adb -s emulator-5554"; $A install app.apk`,
		`A='adb -s emulator-5554' && ${A} shell input tap 1 2`,
		`ADB=/sdk/platform-tools/adb; "$ADB" -s emulator-5554 install app.apk`,
		`e() { adb -s emulator-5554 shell input "$@"; }; e tap 1 2`,
		`bash -c "adb -s emulator-5554 install app.apk"`,
		`eval 'adb -s emulator-5554 install app.apk'`,
		`x="$(adb -s emulator-5554 shell am start -n y)"`,
		`adb -s emulator-5554 shell "input tap 1 2"`,
		"# don't stop\nadb -s emulator-5554 install app.apk\necho 'done'",
	}
	for _, command := range drives {
		if _, driving, _ := e.deviceTargets(command, e.Home); !driving {
			t.Errorf("%q drives the emulator", command)
		}
	}
	looks := []string{
		def + "a logcat -d | tail -5",
		def + "a exec-out screencap -p > s.png",
		def + "echo a install",
		`A="adb -s emulator-5554"; $A logcat -d`,
		`agentbus send peer "your adb -s emulator-5554 install app.apk was let through"`,
		`grep -rn 'adb -s emulator-5554 install' docs`,
		`git commit -m "adb shell input tap on emulator-5554 is gated"`,
	}
	for _, command := range looks {
		if _, driving, _ := e.deviceTargets(command, e.Home); driving {
			t.Errorf("%q only looks at the emulator, or mentions it", command)
		}
	}
}

func TestARefusedBuildSaysNothingInItsCommandRan(t *testing.T) {
	e, _ := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	bash(t, e, "sess-1", "./gradlew assembleDebug", worktree(e, "alpha"))
	const told = "nothing in this command ran: redo any edits it contained in their own command first"
	if reason := bash(t, e, "sess-2", "sed -i s/a/b/ x.kt && ./gradlew assembleDebug", worktree(e, "beta")); !strings.Contains(reason, told) {
		t.Errorf("a refused build is not told that its edits were lost: %q", reason)
	}
	if err := e.locked(func() error {
		b := e.newBoard()
		if reason := b.laneDenial("sess-3"); !strings.Contains(reason, told) {
			t.Errorf("a refused module build is not told that its edits were lost: %q", reason)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestARunningGradleQueryIsNotABuild(t *testing.T) {
	e, w := fixture(t)
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	client := func(dir, args string) string {
		return "/usr/bin/java -Xmx64m -jar " + dir + "/gradle/wrapper/gradle-wrapper.jar " + args
	}
	w.procs = []string{client(alpha, "--status"), client(beta, "--stop")}
	if builds := mustBuilds(t, e); len(builds) != 0 {
		t.Errorf("a question put to Gradle counts as a build: %+v", builds)
	}
	// Beside a real build in the same folder it does not hide that one either.
	w.procs = []string{client(alpha, "assembleDebug"), client(alpha, "--status")}
	if builds := mustBuilds(t, e); len(builds) != 1 || builds[0].tasks != "assembleDebug" {
		t.Errorf("running builds %+v, want the one that builds", builds)
	}
}

func TestWhichGitCommandsChangeAWorktree(t *testing.T) {
	writes := []string{
		"git commit -m x", "git -C /w/alpha push origin HEAD", "git push", "git push --force-with-lease",
		"cd /w/alpha && git push -q origin HEAD 2>&1 | tail -2", "git -c core.editor=true rebase --continue",
		"git --no-pager -C /w/alpha merge origin/develop", "git worktree remove /w/alpha", "git worktree move /w/alpha /w/b",
		"git stash", "git add -A\ngit commit -q -F msg", "(git pull)", "git push>out",
		`bash -c 'git pull'`, `sh -c "git push"`, "x=`git stash`", `git commit"`,
	}
	for _, command := range writes {
		if !gitWriteRE.MatchString(command) {
			t.Errorf("%q changes the worktree or its branch", command)
		}
	}
	reads := []string{
		"git status", "git log --oneline -3", "git diff origin/develop...HEAD", "git show --stat HEAD", "git fetch -q origin x",
		"git merge-base --is-ancestor fa72714 FETCH_HEAD", "git -C /w/alpha log -1", "git worktree list --porcelain",
		"git ls-remote origin refs/heads/x", "git --no-pager log", "git rev-parse HEAD", "git add-on", "git pushy",
		`bash -c 'git merge-base a b'`, `sh -c "git add-on"`, "x=`git merge-base a b`",
	}
	for _, command := range reads {
		if gitWriteRE.MatchString(command) {
			t.Errorf("%q changes nothing", command)
		}
	}
}

func TestWorktreeNamedFromTheHomeFolder(t *testing.T) {
	e, _ := fixture(t)
	alpha := worktree(e, "alpha")
	rest := strings.TrimPrefix(alpha, e.Home)
	for _, text := range []string{
		"cd " + alpha + " && git commit", "cd ~" + rest + " && git commit", `cd "$HOME` + rest + `" && git commit`,
		"git -C ${HOME}" + rest + "/app push", "cd ~" + rest + "/app/src",
		`cd "$HOME"` + rest + " && git commit", `git -C "${HOME}"` + rest + "/app push",
	} {
		found := e.worktreeKeys(text)
		if len(found.keys) != 1 || found.keys[0] != "alpha" || found.dirs["alpha"] != alpha {
			t.Errorf("%q names worktree alpha at %s: %v %v", text, alpha, found.keys, found.dirs)
		}
	}
	for _, text := range []string{"cd ~/elsewhere" + rest, "cd $HOMEX" + rest, "cd ~other" + rest,
		`cd "$HOME/elsewhere"` + rest, `cd "$HOMEX"` + rest, `cd '$HOME'` + rest,
	} {
		if found := e.worktreeKeys(text); !found.empty() {
			t.Errorf("%q names no worktree: %v", text, found.keys)
		}
	}
}

func TestPushInAWorktreeSomeoneElseHoldsIsRefused(t *testing.T) {
	e, _ := fixture(t)
	alpha := worktree(e, "alpha")
	if reason := bash(t, e, "sess-1", "git rebase origin/develop", alpha); reason != "" {
		t.Fatalf("setup: %s", reason)
	}
	pushes := map[string]string{ // command: the folder it is run in
		"git push origin HEAD":                                   alpha,
		"git -C " + alpha + " push origin HEAD":                  e.Home,
		"git -C ~" + strings.TrimPrefix(alpha, e.Home) + " push": e.Home,
	}
	for push, cwd := range pushes {
		if reason := bash(t, e, "sess-2", push, cwd); !strings.Contains(reason, "held by 's1'") {
			t.Errorf("%q in a worktree another session holds is refused: %q", push, reason)
		}
	}
	if reason := bash(t, e, "sess-2", "git merge-base --is-ancestor a b && git log -1", alpha); reason != "" {
		t.Errorf("reads are never restricted: %s", reason)
	}
}
