package atc

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// What a command touches: is it a build (Gradle here, Xcode in xcode.go), which worktree
// does it change (git worktrees), which device does it drive (Android emulators here,
// simulators in xcode.go). These are the adapters; the board and the hook know only
// their answers.

var (
	scriptRunsGradleRE = regexp.MustCompile(`(?m)(?:^|[\s;&|(/])gradlew?\s`)
	deviceTaskRE       = regexp.MustCompile(`^(?:install[A-Z]\w*|uninstall[A-Z]\w*|connected\w*AndroidTest|connectedCheck)$`)
	distTaskRE         = regexp.MustCompile(`^install\w*Dist$`)
	moduleTaskRE       = regexp.MustCompile(`^:[\w.-]+(?::[\w.-]+)+$`)
	shellShebangRE     = regexp.MustCompile(`^#![^\n]*\b(?:sh|bash|zsh|dash|ksh)\b`)
	bareTaskRE         = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	redirectionRE      = regexp.MustCompile(`^\d*[<>]`)
	wrapperJarRE       = regexp.MustCompile(`-jar (\S+)/gradle/wrapper/gradle-wrapper\.jar`)
	// git commands that change a worktree's checkout, or the branch it has checked out:
	// `push` publishes that branch, so a push by anyone but the holder collides with the
	// holder's rebase or commits; `worktree remove|move` takes the worktree away. The verb
	// must end there, at the end of the command, a space, an operator or a closing quote
	// or backtick (`bash -c 'git pull'`, x=`git stash`), so `merge-base`, `add-…` and the
	// like are reads (or not git's).
	gitWriteRE = regexp.MustCompile(`\bgit\s+(?:-C\s+\S+\s+|-c\s+\S+\s+|--[\w-]+(?:=\S+)?\s+)*` +
		`(commit|checkout|switch|rebase|merge|reset|stash|pull|push|cherry-pick|add|rm|mv|restore|clean|apply|am|revert` +
		`|worktree\s+(?:remove|move))(?:$|[\s;&|)<>'"` + "`" + `])`)
	serialRE     = regexp.MustCompile(`\b(emulator-\d{4})\b`)
	serialFullRE = regexp.MustCompile(`^emulator-\d{4}$`)
	adbRE        = regexp.MustCompile(`\badb\s+(?:-s\s+\S+\s+)?([^;&|\n]*)`)
	// adb invocations that change what is on the device or what it is doing. Anything else
	// (logcat, dumpsys, getprop, screencap, pull, pm list, emu avd name, ...) only observes
	// it. adbDrives adds the three forms that need a lookahead.
	adbDriveRE = regexp.MustCompile(`^(install|uninstall|push|reboot|root|unroot|remount|sideload` +
		`|shell\s+['"]?(input|am|monkey|svc|ime|rm|mv|cp|uiautomator|content|setprop|screenrecord|kill|killall` +
		`|pm\s+(install|uninstall|clear|grant|revoke|enable|disable|set-|reset-)` +
		`|settings\s+(put|delete)` +
		`|wm\s+\w+\s+[\w-]))`)
	adbEmuRE       = regexp.MustCompile(`^emu(\s+)`)
	adbEmuReadRE   = regexp.MustCompile(`^avd\s+(name|status|path)`)
	adbCmdRE       = regexp.MustCompile(`^shell\s+['"]?cmd(\s+)`)
	adbCmdReadRE   = regexp.MustCompile(`^package\s+(list|resolve)`)
	adbRunAsRE     = regexp.MustCompile(`^shell\s+['"]?run-as\s+\S+(\s+)`)
	adbRunAsReadRE = regexp.MustCompile(`^(cat\b|ls\b)`)
	recycleSelfRE  = regexp.MustCompile(`atc(?:\.py)? recycle`)
)

// optionsWithValue are Gradle options whose next word is their value, not a task.
var optionsWithValue = map[string]bool{
	"--tests": true, "-x": true, "--exclude-task": true, "-p": true, "--project-dir": true, "-I": true,
	"--init-script": true, "-c": true, "--settings-file": true, "-g": true, "--gradle-user-home": true,
	"--max-workers": true, "--console": true, "--warning-mode": true, "-b": true, "--build-file": true,
	"--project-cache-dir": true, "--priority": true, "--include-build": true,
}

// patterns are the expressions that depend on the settings.
type patterns struct {
	buildCommand *regexp.Regexp
	worktreePath *regexp.Regexp
	deviceTool   *regexp.Regexp
	enteredRun   *regexp.Regexp   // nil without a run directory
	plugins      []*regexp.Regexp // one per configured plugin
	// Xcode builds (xcode.go): invocations that build, those among them that do not, and
	// the processes a running build shows as. None: Xcode builds are not looked for.
	xcodeBuild   []*regexp.Regexp
	xcodeSkip    []*regexp.Regexp
	xcodeProcess *regexp.Regexp
	// Tools, other than the shell, whose call starts a build. nil: none.
	buildTool *regexp.Regexp
}

func compilePatterns(e *Env) (*patterns, error) {
	p := &patterns{}
	var err error
	// The original used match(), which anchors at the start whatever the pattern says.
	if p.buildCommand, err = regexp.Compile(`^(?:` + e.Builds.CommandPattern + `)`); err != nil {
		return nil, fmt.Errorf("builds.command_pattern: %w", err)
	}
	var roots []string
	home := strings.TrimRight(e.Home, "/")
	for _, root := range e.Workspaces.Roots {
		root = strings.TrimRight(e.expandHome(root), "/")
		pattern := regexp.QuoteMeta(root)
		// A command names a root under the home folder as often by `~/…` or `$HOME/…` as
		// by its absolute path: a sub-agent's shell stays where its session started, so it
		// works in a worktree through `cd ~/<root>/<worktree> && …`.
		if rest, under := strings.CutPrefix(root, home+"/"); under && home != "" {
			pattern = `(?:` + regexp.QuoteMeta(home) + `|` + homeFormsRE + `)/` + regexp.QuoteMeta(rest)
		}
		roots = append(roots, strings.ReplaceAll(pattern, `\*`, `[^/\s'"]+`))
	}
	alternatives := strings.Join(roots, "|")
	if alternatives == "" {
		alternatives = `[^\s\S]` // matches nothing
	}
	// <root>/<worktree>[/<folder>]
	p.worktreePath = regexp.MustCompile(`(` + alternatives + `)/([^/\s'";|&)]+)(?:/([^/\s'";|&)]+))?`)
	// Commands besides adb that drive a device: ATC's own `recycle`, and the configured
	// tools. Those patterns should match an invocation with its arguments; a bare mention
	// (a grep pattern, a folder with the tool's name in it) does not drive anything.
	tools := append([]string{`\batc(?:\.py)?["']?\s+recycle\s+emulator-\d{4}`}, e.Devices.ToolPatterns...)
	if p.deviceTool, err = regexp.Compile(strings.Join(tools, "|")); err != nil {
		return nil, fmt.Errorf("devices.tool_patterns: %w", err)
	}
	if run := e.Devices.RunDirectory; run != "" {
		p.enteredRun = regexp.MustCompile(`\bcd\s+\S*/` + regexp.QuoteMeta(run) + `/(emulator-\d{4})`)
	}
	if p.plugins, err = compilePlugins(e.Plugins); err != nil {
		return nil, err
	}
	// Matched against a whole invocation from its start, as the command pattern is.
	for _, list := range []struct {
		name     string
		patterns []string
		into     *[]*regexp.Regexp
	}{{"build_patterns", e.Builds.Xcode.BuildPatterns, &p.xcodeBuild}, {"skip_patterns", e.Builds.Xcode.SkipPatterns, &p.xcodeSkip}} {
		for _, pattern := range list.patterns {
			compiled, err := regexp.Compile(`^(?:` + pattern + `)`)
			if err != nil {
				return nil, fmt.Errorf("builds.xcode.%s: %w", list.name, err)
			}
			*list.into = append(*list.into, compiled)
		}
	}
	if pattern := e.Builds.Xcode.ProcessPattern; pattern != "" && len(p.xcodeBuild) > 0 {
		if p.xcodeProcess, err = regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("builds.xcode.process_pattern: %w", err)
		}
	}
	if tools := e.Builds.ToolPatterns; len(tools) > 0 {
		if p.buildTool, err = regexp.Compile(`^(?:` + strings.Join(tools, "|") + `)$`); err != nil {
			return nil, fmt.Errorf("builds.tool_patterns: %w", err)
		}
	}
	return p, nil
}

func (e *Env) isBuildCommand(base string) bool { return e.patterns.buildCommand.MatchString(base) }

func gradleQuery(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "--status", "--stop", "--version", "-v", "help":
		return true
	}
	return false
}

// shellScript is the contents of the shell script word names, and whether it names one:
// a name ending in .sh, or a path to a file that starts with a shell's #! line. A script
// kept without the extension hides a build as well as one with it.
func (e *Env) shellScript(word, command, cwd string) (text string, script bool) {
	named := strings.HasSuffix(pyBase(word), ".sh")
	if !named && !strings.Contains(word, "/") {
		return "", false // a command: no need to look for it on disk
	}
	text = e.scriptText(word, command, cwd)
	if !named && !shellShebangRE.MatchString(text) {
		return "", false
	}
	return text, true
}

// nestedScripts is the contents of the scripts that script text runs in turn, to depth
// levels. A launcher that only calls another script hides the build one level further down.
func (e *Env) nestedScripts(text, cwd string, depth int) string {
	found := ""
	if depth > 0 && text != "" {
		body := stripHeredocs(text)
		read := map[string]bool{} // each is looked up on disk once, however often it is run
		for _, c := range firstWords(body) {
			if read[c.word] || e.isBuildCommand(pyBase(c.word)) {
				continue
			}
			read[c.word] = true
			if inner, script := e.shellScript(c.word, body, cwd); script {
				if inner != "" && inner != text {
					found += "\n" + inner + e.nestedScripts(inner, cwd, depth-1)
				}
			}
		}
	}
	return found
}

// pyBase is Python's os.path.basename: everything after the last slash.
// scriptBuilds reports whether a script's text starts a Gradle build: an invocation that
// only asks Gradle something (--status and the like) is not one, as on a command line.
func scriptBuilds(text string) bool {
	for _, at := range scriptRunsGradleRE.FindAllStringIndex(text, -1) {
		first := ""
		if text[at[1]-1] != '\n' { // the arguments are on this line
			line, _, _ := strings.Cut(text[at[1]:], "\n")
			if words := strings.Fields(line); len(words) > 0 {
				first = strings.Trim(words[0], `"'`)
			}
		}
		if !gradleQuery([]string{first}) {
			return true
		}
	}
	return false
}

func pyBase(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

// runsGradle reports whether command starts a Gradle build, and the text of the wrapper
// script that does so, if any. A mention is not a build, nor is --status and the like. A
// script counts when it is one of the known build scripts or when its contents invoke Gradle.
func (e *Env) runsGradle(command, cwd string) (bool, string) {
	for _, c := range firstWords(command) {
		base := pyBase(c.word)
		if e.isBuildCommand(base) {
			if !gradleQuery(c.args) {
				if strings.HasSuffix(base, ".sh") {
					return true, e.scriptText(c.word, command, cwd)
				}
				return true, ""
			}
		} else if text, script := e.shellScript(c.word, command, cwd); script {
			text += e.nestedScripts(text, cwd, 3)
			if scriptBuilds(stripHeredocs(text)) {
				return true, text
			}
		}
	}
	return false, ""
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// onlyLightModuleTasks reports whether Gradle arguments name at least one `:module:task`,
// no project-wide task, and no heavy module.
func (e *Env) onlyLightModuleTasks(args []string) bool {
	found, skip := false, false
	for _, raw := range args {
		token := strings.Trim(raw, `"'`)
		switch {
		case skip:
			skip = false
		case redirectionRE.MatchString(token):
			if allDigits(strings.TrimRight(token, "<>")) || token == ">" || token == ">>" || token == "<" {
				skip = true // the redirection target follows
			}
		case strings.HasPrefix(token, "-"):
			skip = optionsWithValue[token]
		case moduleTaskRE.MatchString(token):
			parts := strings.Split(token, ":")
			for _, part := range parts[1 : len(parts)-1] {
				if e.heavy(part) {
					return false
				}
			}
			found = true
		case bareTaskRE.MatchString(token):
			return false // a task with no module runs in every project
		}
	}
	return found
}

// moduleBuild reports whether every Gradle invocation in command is confined to named
// modules outside the heavy ones.
func (e *Env) moduleBuild(command, cwd string) bool {
	found := false
	for _, c := range firstWords(command) {
		base := pyBase(c.word)
		if text, script := e.shellScript(c.word, command, cwd); script {
			text = stripHeredocs(text)
			if !e.isBuildCommand(base) && !scriptBuilds(text) {
				if scriptBuilds(stripHeredocs(e.nestedScripts(text, cwd, 3))) {
					return false // a build a level further down cannot be judged by these arguments
				}
				continue
			}
			// Only a script that passes its arguments straight to Gradle can be judged by them.
			if e.isBuildCommand(base) || !(strings.Contains(text, "$@") || strings.Contains(text, "$*")) {
				return false
			}
		} else if !e.isBuildCommand(base) {
			continue
		}
		if gradleQuery(c.args) {
			continue
		}
		if !e.onlyLightModuleTasks(c.args) {
			return false
		}
		found = true
	}
	return found
}

// build is one build now running: a Gradle client, or an Xcode build (xcode.go).
type build struct {
	dir     string
	pid     string
	elapsed string
	tasks   string // what follows the wrapper jar on its command line; an Xcode build's whole invocation
	tool    string // the program of an Xcode build; "" for Gradle
}

// runningBuilds lists the builds now running, one per worktree directory: the Gradle
// clients in process-list order, then the Xcode builds.
func (e *Env) runningBuilds(timeout time.Duration) ([]build, error) {
	out, err := e.Run(timeout, "ps", "-axo", "pid=,etime=,command=")
	if err != nil {
		return nil, err
	}
	var builds []build
	index := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		m := wrapperJarRE.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		fields := strings.Fields(line)
		b := build{dir: line[m[2]:m[3]], pid: fields[0], elapsed: fields[1], tasks: strings.TrimSpace(line[m[1]:])}
		if gradleQuery(strings.Fields(b.tasks)) {
			continue // it only asks, as on a command line; a shed command may, just when slots are short
		}
		if at, seen := index[b.dir]; seen {
			builds[at] = b
		} else {
			index[b.dir] = len(builds)
			builds = append(builds, b)
		}
	}
	return e.xcodeProcesses(out, builds, index), nil
}

// keyed is an insertion-ordered map from a resource key to its directory ("" for a
// resource that has none, such as an emulator).
type keyed struct {
	keys []string
	dirs map[string]string
}

func (k *keyed) set(key, dir string) {
	if k.dirs == nil {
		k.dirs = map[string]string{}
	}
	if _, seen := k.dirs[key]; !seen {
		k.keys = append(k.keys, key)
	}
	k.dirs[key] = dir
}

func (k *keyed) has(key string) bool {
	_, ok := k.dirs[key]
	return ok
}

func (k *keyed) empty() bool { return len(k.keys) == 0 }

// firstDir is the first directory among the values, or "".
func (k *keyed) firstDir() string {
	for _, key := range k.keys {
		if k.dirs[key] != "" {
			return k.dirs[key]
		}
	}
	return ""
}

// wrapperWorktree is the worktree a wrapper script changes into, and so builds in,
// wherever the script itself is kept: the first `cd` in its text that names one.
func (e *Env) wrapperWorktree(wrapper string) (key, dir string) {
	for _, m := range cdRE.FindAllStringSubmatch(stripHeredocs(wrapper), -1) {
		if found := e.worktreeKeys(m[1]); !found.empty() {
			return found.keys[0], found.dirs[found.keys[0]]
		}
	}
	return "", ""
}

// homeFormsRE is the ways a command names the home folder besides its absolute path,
// the variable alone in double quotes included (`"$HOME"/…`).
const homeFormsRE = `~|\$HOME|\$\{HOME\}|"\$HOME"|"\$\{HOME\}"`

var homeFormRE = regexp.MustCompile(`^(?:` + homeFormsRE + `)/`)

// fromHome is path with a leading home form (homeFormsRE) replaced by the home folder.
func (e *Env) fromHome(path string) string {
	if loc := homeFormRE.FindStringIndex(path); loc != nil {
		return strings.TrimRight(e.Home, "/") + path[loc[1]-1:]
	}
	return path
}

// worktreeKeys are the worktrees named in text by absolute paths, or by paths from the
// home folder (`~/…`, `$HOME/…`, `"$HOME"/…`).
func (e *Env) worktreeKeys(text string) keyed {
	var found keyed
	run := e.Devices.RunDirectory
	for _, m := range e.patterns.worktreePath.FindAllStringSubmatch(text, -1) {
		root, name, sub := e.fromHome(m[1]), m[2], m[3]
		inRuns := run != "" && name == run
		// The run directory holds one independent run directory per emulator.
		key := name
		if inRuns && sub != "" {
			key = name + "/" + sub
		}
		directory := pyJoin(root, key)
		if info, err := os.Stat(directory); err == nil && info.IsDir() {
			// An emulator's run directory and the emulator are one resource.
			if inRuns && serialFullRE.MatchString(sub) {
				key = sub
			}
			found.set(key, directory)
		}
	}
	return found
}

// adbDrives reports whether the words after `adb [-s serial]` change the device.
func adbDrives(rest string) bool {
	if adbDriveRE.MatchString(rest) {
		return true
	}
	// Each of these is  PREFIX\s+(?!READ)  in the original. With two or more spaces the
	// lookahead can be tried in front of a space, where it always passes.
	for _, form := range []struct{ prefix, read *regexp.Regexp }{
		{adbEmuRE, adbEmuReadRE}, {adbCmdRE, adbCmdReadRE}, {adbRunAsRE, adbRunAsReadRE},
	} {
		if m := form.prefix.FindStringSubmatchIndex(rest); m != nil {
			if m[3]-m[2] > 1 || !form.read.MatchString(rest[m[1]:]) {
				return true
			}
		}
	}
	return false
}

func uniqueSerials(text string) map[string]bool {
	set := map[string]bool{}
	for _, m := range serialRE.FindAllStringSubmatch(text, -1) {
		set[m[1]] = true
	}
	return set
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// gradleDeviceTask reports whether a Gradle invocation in command names a task that
// installs on, or tests on, the attached devices. A mention in quoted text is not an
// invocation, and installDist and its like install a program on this machine, not an app
// on a device.
func (e *Env) gradleDeviceTask(command string) bool {
	for _, c := range firstWords(command) {
		if !e.isBuildCommand(pyBase(c.word)) || gradleQuery(c.args) {
			continue
		}
		skip := false
		for _, raw := range c.args {
			token := strings.Trim(raw, `"'`)
			switch {
			case skip:
				skip = false
			case strings.HasPrefix(token, "-"):
				skip = optionsWithValue[token]
			default:
				task := token[strings.LastIndexByte(token, ':')+1:]
				if deviceTaskRE.MatchString(task) && !distTaskRE.MatchString(task) {
					return true
				}
			}
		}
	}
	return false
}

// deviceTargets returns the serials a command names, whether the command drives a
// device, and whether it is a Gradle install that names no device.
func (e *Env) deviceTargets(command, cwd string) (serials map[string]bool, driving, unscoped bool) {
	run := e.Devices.RunDirectory
	inRunDir := map[string]bool{}
	if run != "" && strings.Contains(cwd, "/"+run+"/") {
		inRunDir = uniqueSerials(cwd)
	}
	serials = uniqueSerials(command)
	if len(serials) == 0 {
		serials = inRunDir
	}
	gradleDevice := e.gradleDeviceTask(command)
	direct := gradleDevice || e.patterns.deviceTool.MatchString(command)
	for _, m := range adbRE.FindAllStringSubmatch(adbCommands(command), -1) {
		if adbDrives(pyStrip(m[1])) {
			direct = true
		}
	}
	driving = direct
	script := runsScript(command)
	var entered []string
	if e.patterns.enteredRun != nil {
		for _, m := range e.patterns.enteredRun.FindAllStringSubmatch(command, -1) {
			entered = append(entered, m[1])
		}
	}
	if script != "" && (len(inRunDir) > 0 || (run != "" && strings.Contains(script, "/"+run+"/emulator-")) || len(entered) > 0) {
		driving = true
		if !direct {
			// The script drives the emulator whose run directory it is in. Other serials in
			// the command (a sed pattern, a path being copied from) are mentions, not use.
			if named := uniqueSerials(script); len(named) > 0 {
				serials = named
			} else if len(entered) > 0 {
				serials = map[string]bool{entered[len(entered)-1]: true}
			} else if len(inRunDir) > 0 {
				serials = inRunDir
			}
		}
	}
	unscoped = gradleDevice && !strings.Contains(command, "ANDROID_SERIAL") && !serialRE.MatchString(command)
	return serials, driving, unscoped
}

// attachedDevices lists the serials `adb devices` reports as ready.
func (e *Env) attachedDevices() ([]string, error) {
	out, err := e.Run(4*time.Second, "adb", "devices")
	if err != nil {
		return nil, err
	}
	var devices []string
	lines := strings.Split(out, "\n")
	for _, line := range lines[min(1, len(lines)):] {
		if strings.HasSuffix(pyStrip(line), "device") {
			devices = append(devices, strings.Fields(line)[0])
		}
	}
	return devices, nil
}

// kind names what a key is, for messages.
func kind(key string) string {
	switch {
	case key == BuildSlot || key == LaneSlot:
		return "build slot"
	case serialFullRE.MatchString(key):
		return "emulator"
	case isSimulator(key):
		return "simulator"
	}
	return "worktree"
}

func isSerial(key string) bool { return serialFullRE.MatchString(key) }
