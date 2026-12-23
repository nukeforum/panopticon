package atc

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

// The second family of builds and devices: Xcode builds and its simulators. A build
// started through xcodebuild (by hand, or by a tool that runs it) shares the build slots
// with Gradle's; a simulator is leased like an emulator, by its identifier. Which
// commands build is a setting (builds.xcode); with the tools absent nothing here runs.

var (
	// A simulator's identifier, as simctl prints it: in capitals, which is what tells it
	// from the other identifiers of that shape a command carries (a session's, a run's).
	udidRE     = regexp.MustCompile(`\b([0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12})\b`)
	udidFullRE = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	// simctl verbs that change a simulator or what it is doing. The rest (list, bootstatus,
	// get_app_container, listapps, appinfo, getenv, diagnose, io … screenshot, pbpaste)
	// only observe it.
	simctlDriveRE = regexp.MustCompile(`^(boot|shutdown|erase|install|install_app_data|uninstall|launch|terminate|openurl` +
		`|addmedia|push|privacy|location|status_bar|ui|keychain|spawn|pbcopy|pbsync|delete|rename|clone|upgrade|pair|unpair` +
		`|pair_activate|icloud_sync|logverbose|io\s+\S+\s+recordVideo)(?:\s|$)`)
	// xcodebuild actions that run on a simulator, and the ones that only build for one.
	xcodeTestRE = regexp.MustCompile(`^(?:test|test-without-building)$`)
)

// xcodeActions are xcodebuild's actions; with none named it builds.
var xcodeActions = map[string]bool{
	"build": true, "build-for-testing": true, "analyze": true, "archive": true, "test": true,
	"test-without-building": true, "docbuild": true, "installsrc": true, "install": true, "clean": true,
}

// launcherAsks are the options with which xcrun finds or describes a tool and runs nothing.
var launcherAsks = map[string]bool{
	"-f": true, "--find": true, "--show-sdk-path": true, "--show-sdk-version": true, "--show-sdk-build-version": true,
	"--show-sdk-platform-path": true, "--show-sdk-platform-version": true, "--show-toolchain-path": true,
	"--version": true, "-h": true, "--help": true,
}

// launcherValueOptions are the options of a launcher whose next word is their value.
var launcherValueOptions = map[string]bool{
	"--sdk": true, "-sdk": true, "--toolchain": true, "-toolchain": true, "-e": true, "-d": true,
}

// launched is the command a launcher runs in c's place: `xcrun [options] tool …`,
// `arch -arm64 tool …`, `bundle exec tool …`, `mise exec … -- tool …`, and a tool's own
// pass-through to xcodebuild (`tuist xcodebuild …`).
func launched(c simpleCommand) simpleCommand {
	for range 4 {
		base, args := pyBase(c.word), c.args
		switch {
		case base == "xcrun" || base == "arch":
			at := 0
			for at < len(args) && strings.HasPrefix(args[at], "-") {
				if launcherAsks[args[at]] {
					return c
				}
				if launcherValueOptions[args[at]] {
					at++
				}
				at++
			}
			if at >= len(args) {
				return c
			}
			c = simpleCommand{strings.Trim(args[at], `"'`), args[at+1:]}
		case (base == "bundle" || base == "mise") && len(args) > 1 && (args[0] == "exec" || args[0] == "x"):
			rest := args[1:]
			for i, word := range rest {
				if word == "--" {
					rest = rest[i+1:]
					break
				}
			}
			if len(rest) == 0 {
				return c
			}
			c = simpleCommand{strings.Trim(rest[0], `"'`), rest[1:]}
		case base == "tuist" && len(args) > 0 && args[0] == "xcodebuild":
			c = simpleCommand{"xcodebuild", args[1:]}
		default:
			return c
		}
	}
	return c
}

// invocation is a simple command as one line: the command's base name and its arguments,
// unquoted, for the build and skip patterns to be matched against.
func invocation(c simpleCommand) string {
	words := []string{pyBase(c.word)}
	for _, arg := range c.args {
		words = append(words, strings.Trim(arg, `"'`))
	}
	return strings.Join(words, " ")
}

// xcodeActionsOf is the xcodebuild actions among args.
func xcodeActionsOf(args []string) []string {
	var found []string
	for _, arg := range args {
		if word := strings.Trim(arg, `"'`); xcodeActions[word] {
			found = append(found, word)
		}
	}
	return found
}

// onlyCleans reports whether an xcodebuild invocation names `clean` and no other action:
// it deletes build output and compiles nothing.
func onlyCleans(c simpleCommand) bool {
	actions := xcodeActionsOf(c.args)
	return pyBase(c.word) == "xcodebuild" && len(actions) == 1 && actions[0] == "clean"
}

// xcodeBuilds reports whether one simple command starts an Xcode build: it matches a
// build pattern and no skip pattern, and is not an xcodebuild that only cleans.
func (e *Env) xcodeBuilds(c simpleCommand) bool {
	if len(e.patterns.xcodeBuild) == 0 {
		return false
	}
	c = launched(c)
	text := invocation(c)
	matches := func(patterns []*regexp.Regexp) bool {
		for _, pattern := range patterns {
			if pattern.MatchString(text) {
				return true
			}
		}
		return false
	}
	return matches(e.patterns.xcodeBuild) && !matches(e.patterns.xcodeSkip) && !onlyCleans(c)
}

// runsXcode reports whether command starts an Xcode build, itself or in a shell script
// it runs. A mention is not a build, nor is a question (-version, -list and the like).
func (e *Env) runsXcode(command, cwd string) bool {
	if len(e.patterns.xcodeBuild) == 0 {
		return false
	}
	inText := func(text string) bool {
		for _, c := range firstWords(text) {
			if e.xcodeBuilds(c) {
				return true
			}
		}
		return false
	}
	if inText(command) {
		return true
	}
	for _, c := range firstWords(command) {
		if text, script := e.shellScript(c.word, command, cwd); script {
			if inText(stripHeredocs(text + e.nestedScripts(text, cwd, 3))) {
				return true
			}
		}
	}
	return false
}

// xcodeTests reports whether command runs tests through xcodebuild, which boots and
// drives a simulator, as a plain build for one does not.
func (e *Env) xcodeTests(command string) bool {
	for _, c := range firstWords(command) {
		if !e.xcodeBuilds(c) {
			continue
		}
		if c = launched(c); pyBase(c.word) != "xcodebuild" {
			continue
		}
		for _, action := range xcodeActionsOf(c.args) {
			if xcodeTestRE.MatchString(action) {
				return true
			}
		}
	}
	return false
}

// xcodeProcesses adds the Xcode builds among the processes ps listed to builds: one per
// folder, which is the worktree the process is working in when that is one. A process
// whose folder cannot be read still counts, under its process id.
func (e *Env) xcodeProcesses(ps string, builds []build, index map[string]int) []build {
	pattern := e.patterns.xcodeProcess
	if pattern == nil {
		return builds
	}
	var found []build
	for _, line := range strings.Split(ps, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !pattern.MatchString(pyBase(fields[2])) {
			continue
		}
		c := simpleCommand{fields[2], fields[3:]}
		if e.skipsXcode(c) {
			continue
		}
		found = append(found, build{pid: fields[0], elapsed: fields[1], tasks: invocation(c), tool: pyBase(fields[2])})
	}
	if len(found) == 0 {
		return builds
	}
	folders := e.foldersOf(found, e.foldersPath())
	for _, b := range found {
		b.dir = "pid " + b.pid
		if folder := folders[b.pid]; folder != "" {
			b.dir = e.buildDir(folder)
		}
		// A test run has several such processes at once in the one folder, and Gradle may
		// be building there too: that is one build, the first listed.
		if _, seen := index[b.dir]; seen {
			continue
		}
		index[b.dir] = len(builds)
		builds = append(builds, b)
	}
	return builds
}

// skipsXcode reports whether a running process is one of the questions the skip patterns
// name, or an xcodebuild that only cleans.
func (e *Env) skipsXcode(c simpleCommand) bool {
	text := invocation(c)
	for _, pattern := range e.patterns.xcodeSkip {
		if pattern.MatchString(text) {
			return true
		}
	}
	return onlyCleans(c)
}

// xcodeLaunchers is the folders in which a command that starts an Xcode build is running,
// whether or not the build itself has shown up: the worktrees its arguments name, or else
// the one it works in.
func (e *Env) xcodeLaunchers(timeout time.Duration) (map[string]bool, error) {
	dirs := map[string]bool{}
	if len(e.patterns.xcodeBuild) == 0 {
		return dirs, nil
	}
	out, err := e.Run(timeout, "ps", "-axo", "pid=,etime=,command=")
	if err != nil {
		return nil, err
	}
	var unplaced []build
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// The program's own name can differ in case from the command's: `python3` runs one
		// called `Python` on a Mac.
		if !e.xcodeBuilds(simpleCommand{strings.ToLower(pyBase(fields[2])), fields[3:]}) {
			continue
		}
		named := e.worktreeKeys(strings.Join(fields[3:], " "))
		for _, dir := range named.dirs {
			dirs[dir] = true
		}
		if named.empty() {
			unplaced = append(unplaced, build{pid: fields[0], elapsed: fields[1]})
		}
	}
	if len(unplaced) > 0 {
		for _, folder := range e.foldersOf(unplaced, e.path("xcode-launcher-folders.json")) {
			dirs[e.buildDir(folder)] = true
		}
	}
	return dirs, nil
}

// buildDir is where a build working in folder is counted: its worktree, or the folder
// itself outside them.
func (e *Env) buildDir(folder string) string {
	if in := e.worktreeKeys(folder + "/"); !in.empty() {
		return in.firstDir()
	}
	return folder
}

func (e *Env) foldersPath() string { return e.path("xcode-folders.json") }

// buildFolder is the folder a running build works in, as once read, and when the build
// started: a process id comes round again.
type buildFolder struct {
	Dir     string  `json:"dir"`
	Started float64 `json:"started"`
}

// foldersOf is the folder each build works in, by process id. It is asked of the
// machine once per build and remembered in the file at path: lsof takes seconds on a busy machine, and most
// callers hold the lock that every session's hook waits on.
func (e *Env) foldersOf(builds []build, path string) map[string]string {
	known, kept := map[string]buildFolder{}, map[string]buildFolder{}
	readJSON(path, &known)
	folders, started := map[string]string{}, map[string]float64{}
	var unread []string
	for _, b := range builds {
		elapsed, err := parseElapsed(b.elapsed)
		started[b.pid] = e.Now() - elapsed
		if was, ok := known[b.pid]; ok && err == nil && math.Abs(was.Started-started[b.pid]) < 5 {
			folders[b.pid], kept[b.pid] = was.Dir, was
		} else {
			unread = append(unread, b.pid)
		}
	}
	if len(unread) == 0 {
		return folders
	}
	for pid, dir := range e.workingFolders(unread) {
		folders[pid], kept[pid] = dir, buildFolder{dir, started[pid]}
	}
	// Two writers may each lose what the other read; it is then read once more. Not being
	// able to keep it costs time, not correctness.
	_ = writeFile(path, encode(kept, true))
	return folders
}

// workingFolders is the folder each of the processes is working in, by process id. The
// options keep lsof from looking up names of hosts and ports, and from calls that block.
func (e *Env) workingFolders(pids []string) map[string]string {
	folders := map[string]string{}
	out, err := e.Run(4*time.Second, "lsof", "-n", "-P", "-w", "-b", "-a", "-d", "cwd", "-Fpn", "-p", strings.Join(pids, ","))
	if err != nil {
		return folders
	}
	pid := ""
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid = line[1:]
		case strings.HasPrefix(line, "n") && pid != "":
			folders[pid] = strings.TrimRight(line[1:], "/")
		}
	}
	return folders
}

// isSimulator reports whether key is a simulator's identifier.
func isSimulator(key string) bool { return udidFullRE.MatchString(key) }

// isDevice reports whether key is something an app runs on (an emulator or a simulator),
// leased by its name and not by a folder.
func isDevice(key string) bool { return isSerial(key) || isSimulator(key) }

// uniqueSimulators is the simulator identifiers text names, as simctl writes them.
func uniqueSimulators(text string) map[string]bool {
	set := map[string]bool{}
	for _, m := range udidRE.FindAllStringSubmatch(text, -1) {
		set[m[1]] = true
	}
	return set
}

// simulatorTargets is what a command does with simulators: the ones it names, whether it
// drives one (simctl, or tests run through xcodebuild), whether it only watches, and
// whether it drives without naming one (`booted`, `all`, a test with no `id=`), which
// lands on whatever is booted.
func (e *Env) simulatorTargets(command string) (named map[string]bool, driving, watching, unscoped bool) {
	named = uniqueSimulators(command)
	for _, c := range firstWords(command) {
		// However simctl is reached: `xcrun simctl`, a path to it. A mention runs nothing.
		if c = launched(c); pyBase(c.word) != "simctl" {
			continue
		}
		rest := strings.TrimPrefix(invocation(c), "simctl ")
		if !simctlDriveRE.MatchString(rest) {
			watching = true
			continue
		}
		driving = true
		if len(uniqueSimulators(rest)) == 0 {
			// By `booted` or `all`, or by a name: none of them says which simulator.
			unscoped = true
		}
	}
	if e.xcodeTests(command) {
		driving = true
		if len(named) == 0 {
			unscoped = true
		}
	}
	return named, driving, watching, unscoped
}

// bootedSimulators lists the identifiers of the simulators now booted. With no command
// set for it, or none that answers (no Xcode on this machine), there are none.
func (e *Env) bootedSimulators() []string {
	argv := e.Devices.SimulatorList
	if len(argv) == 0 {
		return nil
	}
	out, err := e.Run(4*time.Second, argv...)
	if err != nil {
		return nil
	}
	var booted []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "(Booted)") {
			continue
		}
		if m := udidRE.FindStringSubmatch(line); m != nil {
			booted = append(booted, m[1])
		}
	}
	return booted
}

// unscopedSimulator is the refusal for a command that drives a simulator without naming
// one while several are booted.
func (e *Env) unscopedSimulator(booted []string) string {
	return fmt.Sprintf("ATC: this command drives a simulator without naming one, and %d are booted (%s), so it would "+
		"land on one another session may be using. Name the simulator by its identifier (`simctl <verb> <identifier>`, "+
		"`-destination 'platform=iOS Simulator,id=<identifier>'`). `%s emulators` shows which are free.",
		len(booted), strings.Join(booted, ", "), e.Command)
}
