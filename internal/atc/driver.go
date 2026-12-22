package atc

import (
	"regexp"
	"strings"
	"time"
)

// Scripts that drive a device. A command that runs one names adb nowhere, and often not
// the device either (`python3 drive.py`), so the script is read: the devices it drives
// are leased as if the command had driven them itself. A script also goes on for longer
// than a lease lasts without being used, so the lease remembers it (`script`), and the
// service keeps the lease fresh for as long as it runs (ScriptWatch).

// scriptLostSeconds is how long after it was last seen a script counts as still running:
// a few looks, and the time it takes to start.
const scriptLostSeconds = 60

var (
	pythonRE         = regexp.MustCompile(`^[Pp]ython[\d.]*$`)
	callMarksRE      = regexp.MustCompile(`[\s"'(),\[\]]+`)
	defaultSerialRE  = regexp.MustCompile(`:[-=]\s*["']?emulator-\d{4}`)
	serialGivenRE    = regexp.MustCompile(`(?:\w\s*=\s*["']?|:[-=]["']?|-s["',\s]+)(emulator-\d{4})\b`)
	commentRE        = regexp.MustCompile(`(?m)(?:^|\s)#.*$`)
	heredocToFileRE  = regexp.MustCompile(`>\s*(\S+)\s*<<-?\s*["']?(\w+)["']?[^\n]*\n|<<-?\s*["']?(\w+)["']?\s*>\s*(\S+)[^\n]*\n`)
	sourcesRE        = regexp.MustCompile(`(?m)(?:^|[;&|])[ \t]*(?:\.|source)[ \t]+([^\s;&|]+)`)
	interpreterFlags = map[string]bool{"-c": true, "-m": true}
)

// driver is a script a command runs that drives devices.
type driver struct {
	script  string // its file name
	serials map[string]bool
}

// drivers is the device-driving scripts command runs. written is the same command with
// the texts it writes to files, one of which may be the script.
func (e *Env) drivers(command, written, cwd string) []driver {
	var found []driver
	for _, c := range firstWords(command) {
		word, args, python := c.word, c.args, false
		if pythonRE.MatchString(pyBase(word)) {
			for len(args) > 0 && strings.HasPrefix(args[0], "-") && !interpreterFlags[args[0]] {
				args = args[1:]
			}
			if len(args) == 0 || !strings.HasSuffix(strings.Trim(args[0], `"'`), ".py") {
				continue
			}
			word, args, python = strings.Trim(args[0], `"'`), args[1:], true
		}
		text := writtenHere(written, word)
		if python {
			if text == "" {
				text = e.scriptText(word, command, cwd)
			}
		} else {
			if text == "" {
				text, _ = e.shellScript(word, command, cwd)
			}
			text = stripHeredocs(text + e.nestedScripts(text, cwd, 3))
			for _, m := range sourcesRE.FindAllStringSubmatch(text, -1) {
				text += "\n" + e.scriptText(m[1], text, cwd)
			}
		}
		if !e.drivesDevice(text, python) {
			continue
		}
		// The device it is given comes before the one it falls back on.
		given := strings.Join(args, " ")
		for _, a := range assignments(command) {
			given = strings.NewReplacer("${"+a.name+"}", a.value, "$"+a.name, a.value).Replace(given)
		}
		serials := uniqueSerials(given)
		for _, from := range []string{defaultSerialRE.ReplaceAllString(text, ""), command, text} {
			if len(serials) == 0 {
				serials = serialGiven(from)
			}
		}
		if len(serials) > 0 {
			found = append(found, driver{pyBase(word), serials})
		}
	}
	return found
}

// serialGiven is the one device text sets a variable to or hands adb. Any other mention (a
// comment, an example) is no device it drives, and with several nothing says which it is.
func serialGiven(text string) map[string]bool {
	found := map[string]bool{}
	for _, m := range serialGivenRE.FindAllStringSubmatch(commentRE.ReplaceAllString(text, ""), -1) {
		found[m[1]] = true
	}
	if len(found) != 1 {
		return nil
	}
	return found
}

// drivesDevice reports whether a script's text changes a device, through adb or one of
// the configured tools.
func (e *Env) drivesDevice(text string, python bool) bool {
	if python {
		// ["adb", "-s", serial, "shell", "input"] and adb("shell", "input") read as the
		// command they run, a line at a time.
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			lines[i] = callMarksRE.ReplaceAllString(line, " ")
		}
		text = strings.Join(lines, "\n")
	} else {
		text = adbCommands(text)
	}
	for _, m := range adbRE.FindAllStringSubmatch(text, -1) {
		if adbDrives(pyStrip(m[1])) {
			return true
		}
	}
	return e.patterns.deviceTool.MatchString(text)
}

// writtenHere is the text command writes to the file word names, with a heredoc: the
// script is not on disk yet when the hook sees a command that writes it and runs it.
func writtenHere(command, word string) string {
	for _, m := range heredocToFileRE.FindAllStringSubmatchIndex(command, -1) {
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return command[m[2*i]:m[2*i+1]]
		}
		file, tag := group(1)+group(4), group(2)+group(3)
		if strings.Trim(file, `"'`) != word {
			continue
		}
		var body []string
		for _, line := range strings.Split(command[m[1]:], "\n") {
			if strings.TrimSpace(line) == tag {
				break
			}
			body = append(body, line)
		}
		return strings.Join(body, "\n")
	}
	return ""
}

// runsNamed reports whether a process, as ps lists its command, is the script named, for
// all it says on the device key: it may be running for another one.
func runsNamed(command []string, script, key string) bool {
	at := 0
	if program := pyBase(command[0]); shells[strings.TrimPrefix(program, "-")] || pythonRE.MatchString(program) {
		for at++; at < len(command) && strings.HasPrefix(command[at], "-"); at++ {
		}
	}
	if at >= len(command) || pyBase(command[at]) != script {
		return false
	}
	named := uniqueSerials(strings.Join(command[at:], " "))
	return len(named) == 0 || named[key]
}

// scriptRuns reports whether the script a lease was taken for was running a moment ago.
func (b *Board) scriptRuns(lease Dict) bool {
	return str(lease, "script") != "" && b.now-num(lease, "script_seen") < scriptLostSeconds
}

// ScriptWatch keeps the lease on a device fresh while the script it was taken for runs.
func (e *Env) ScriptWatch() (err error) {
	defer catch(&err)
	any := false
	for _, lease := range e.loadLeases() {
		any = any || str(lease, "script") != ""
	}
	if !any {
		return nil // the usual case, without the process list or the lock
	}
	listing, err := e.Run(4*time.Second, "ps", "-axo", "command=")
	if err != nil {
		return nil // too busy to list its processes: the next look catches up
	}
	return e.locked(func() error {
		leases, now := e.loadLeases(), e.Now()
		for key, lease := range leases {
			script := str(lease, "script")
			if script == "" {
				continue
			}
			running := false
			for _, line := range strings.Split(listing, "\n") {
				if words := strings.Fields(line); len(words) > 0 && runsNamed(words, script, key) {
					running = true
					break
				}
			}
			switch {
			case running:
				lease["last_seen"], lease["script_seen"] = now, now
			case now-num(lease, "script_seen") >= scriptLostSeconds:
				delete(lease, "script")
				delete(lease, "script_seen")
			}
		}
		return e.saveLeases(leases)
	})
}
