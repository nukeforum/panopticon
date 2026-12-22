package atc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The Claude Code hooks. PreToolUse grants, refuses or queues a tool call; Stop keeps a
// queued session from ending its turn with nothing set to wake it. Both fail open: an
// error here is logged and the session carries on.

type hookCall struct {
	Session   string `json:"session_id"`
	Agent     string `json:"agent_id"`        // set when a sub-agent made the call
	Event     string `json:"hook_event_name"` // Stop or SubagentStop, for the stop hook
	Tool      string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		Command      string `json:"command"`
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	} `json:"tool_input"`
	// Text is every piece of text in the tool's input, one a line: where a tool that is
	// not the shell names the folder it works in.
	Text string
}

// inputText is the strings in a tool's input, in the order of their keys.
func inputText(value any, into *[]string) {
	switch v := value.(type) {
	case string:
		*into = append(*into, v)
	case []any:
		for _, item := range v {
			inputText(item, into)
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			inputText(v[key], into)
		}
	}
}

func readCall(in io.Reader) hookCall {
	var call hookCall
	data, err := io.ReadAll(in)
	must(err)
	// A field of an unexpected type is treated as absent, as the original's loose reads did.
	var loose Dict
	must(json.Unmarshal(data, &loose))
	call.Session, call.Tool, call.Cwd = str(loose, "session_id"), str(loose, "tool_name"), str(loose, "cwd")
	call.Agent, call.Event = str(loose, "agent_id"), str(loose, "hook_event_name")
	if input, ok := loose["tool_input"].(map[string]any); ok {
		call.ToolInput.Command = str(input, "command")
		call.ToolInput.FilePath = str(input, "file_path")
		call.ToolInput.NotebookPath = str(input, "notebook_path")
		var text []string
		inputText(input, &text)
		call.Text = strings.Join(text, "\n")
	}
	return call
}

func (e *Env) queuedAnywhere(session string) bool {
	for _, line := range e.loadQueues().lines {
		for _, entry := range line {
			if str(entry, "session") == session {
				return true
			}
		}
	}
	return false
}

// sessionName is the name an owner goes by in the event log, read outside the board.
func (e *Env) sessionName(owner string) string {
	session := sessionOf(owner)
	if live, ok := e.liveSessions()[session]; ok {
		return ownerName(live.name, owner)
	}
	return ownerName(session[:min(8, len(session))], owner)
}

// PreToolUse decides one tool call and returns what to print for Claude Code.
func (e *Env) PreToolUse(in io.Reader) (output string, err error) {
	began := e.began
	if began.IsZero() {
		began = time.Now()
	}
	isBuild := false
	var session string
	defer func() {
		// Out of time is not a reason to let a build through: Claude Code would run it.
		e.lockBy = time.Time{}
		var slow slowError
		if isBuild && errors.As(err, &slow) {
			output, err = e.undecided(session, slow), nil
		}
	}()
	defer catch(&err)
	call := readCall(in)
	// From here on "session" is the owner: the session, or the sub-agent that made the call.
	session = e.owner(call)
	if session == "" {
		return "", nil
	}

	watching := false
	var targets keyed
	serials := map[string]bool{}
	var what, command, cwd string
	var buildsIn string // the worktree a wrapper script changes into before it builds
	var plugged pluginVerdict
	scripts := map[string]string{} // the script that drives each device
	switch call.Tool {
	case "Edit", "Write", "NotebookEdit":
		path := call.ToolInput.FilePath
		if path == "" {
			path = call.ToolInput.NotebookPath
		}
		targets = e.worktreeKeys(path)
		what = call.Tool
	case "Bash":
		command = stripHeredocs(call.ToolInput.Command)
		cwd = call.Cwd + "/"
		var wrapper string
		isBuild, wrapper = e.runsGradle(command, cwd)
		xcode := !isBuild && e.runsXcode(command, cwd)
		isBuild = isBuild || xcode
		gitWrite := gitWriteRE.MatchString(command)
		// A wrapper script usually names its worktree itself (`cd <worktree>`), not on the command line.
		if isBuild || gitWrite {
			if targets = e.worktreeKeys(command); targets.empty() {
				if targets = e.worktreeKeys(wrapper); targets.empty() {
					targets = e.worktreeKeys(cwd)
				}
			}
		}
		if isBuild && e.Builds.HookDeadlineSeconds > 0 {
			e.lockBy = began.Add(time.Duration(e.Builds.HookDeadlineSeconds * float64(time.Second)))
		}
		// A command can name the folder its wrapper is kept in. The build runs, and holds
		// its slot, in the worktree the wrapper changes into.
		if isBuild {
			var key string
			if key, buildsIn = e.wrapperWorktree(wrapper); buildsIn != "" && !targets.has(key) {
				targets.set(key, buildsIn)
			}
		}
		var driving, unscoped bool
		serials, driving, unscoped = e.deviceTargets(command, cwd)
		watching = adbRE.MatchString(command)
		if unscoped {
			devices, err := e.attachedDevices()
			must(err)
			if len(devices) > 1 {
				must(e.logEvent("deny", F("worktree", "all-devices"), F("session", e.sessionName(session)), F("holder", "-"), F("what", "an unscoped Gradle install")))
				return hookOutput(fmt.Sprintf("ATC: this Gradle install/connected-test task names no device, and %d are "+
					"attached (%s), so it would run on all of them, including ones other sessions are using. Prefix the "+
					"command with ANDROID_SERIAL=<serial> for one emulator. `%s emulators` shows which are free.",
					len(devices), strings.Join(devices, ", "), e.Command), nil), nil
			}
		}
		if driving {
			for _, serial := range sortedKeys(serials) {
				if !targets.has(serial) {
					targets.set(serial, "")
				}
			}
		}
		for _, d := range e.drivers(command, call.ToolInput.Command, cwd) {
			for _, serial := range sortedKeys(d.serials) {
				if !targets.has(serial) {
					targets.set(serial, "")
				}
				serials[serial], scripts[serial] = true, d.script
			}
		}
		// Simulators, the same way: the ones the command names are leased when it drives
		// them, and one that drives without naming any lands on whatever is booted.
		simulators, simDriving, simWatching, simUnscoped := e.simulatorTargets(command)
		if len(simulators) > 0 && e.patterns.deviceTool.MatchString(command) {
			simDriving = true
		}
		if simUnscoped {
			booted := e.bootedSimulators()
			if len(booted) > 1 {
				must(e.logEvent("deny", F("worktree", "all-simulators"), F("session", e.sessionName(session)), F("holder", "-"), F("what", "driving a simulator it does not name")))
				return hookOutput(e.unscopedSimulator(booted), nil), nil
			}
			for _, simulator := range booted {
				simulators[simulator] = true
			}
		}
		for _, simulator := range sortedKeys(simulators) {
			if simDriving && !targets.has(simulator) {
				targets.set(simulator, "")
			}
			serials[simulator] = true
		}
		watching = watching || simWatching
		plugged = e.consult(call.Session, command, cwd)
		if plugged.deny != "" {
			must(e.logEvent("deny", F("worktree", "plugin:"+plugged.denier), F("session", e.sessionName(session)),
				F("holder", "-"), F("what", "a command the "+plugged.denier+" plugin refused")))
			return hookOutput("ATC: "+plugged.deny, nil), nil
		}
		for _, key := range plugged.targets.keys {
			if !targets.has(key) {
				targets.set(key, plugged.targets.dirs[key])
			}
			if isDevice(key) {
				serials[key] = true
			}
		}
		switch {
		case xcode:
			what = "an Xcode build"
		case isBuild:
			what = "a Gradle build"
		case gitWrite:
			what = "a git state change"
		case !driving && !simDriving && plugged.what != "":
			what = plugged.what
		case simDriving && !driving:
			what = "driving the simulator"
		default:
			what = "driving the emulator"
		}
	default:
		// A tool that is not the shell and starts a build: it takes a slot as a build
		// command does, in the worktree its input names, or the one the session is in.
		if e.patterns.buildTool == nil || !e.patterns.buildTool.MatchString(call.Tool) {
			return "", nil
		}
		isBuild = true
		cwd = call.Cwd + "/"
		if targets = e.worktreeKeys(call.Text); targets.empty() {
			targets = e.worktreeKeys(cwd)
		}
		if e.Builds.HookDeadlineSeconds > 0 {
			e.lockBy = began.Add(time.Duration(e.Builds.HookDeadlineSeconds * float64(time.Second)))
		}
		what = "a build started with " + call.Tool
	}

	if targets.empty() && !(len(serials) > 0 && watching) && !e.queuedAnywhere(session) && !isBuild {
		return hookOutput("", plugged.notes), nil
	}

	err = e.locked(func() error {
		b := e.newBoard()
		if !e.lockBy.IsZero() {
			b.running() // the slow read, before anything is decided or saved
			if time.Now().After(e.lockBy) {
				fail(slowError{fmt.Sprintf("it took longer than %.0fs", e.Builds.HookDeadlineSeconds)})
			}
		}
		me := b.name(session)
		var denials []string
		notes := append([]string(nil), plugged.notes...)

		health := e.loadHealth()
		for _, key := range targets.keys {
			directory := targets.dirs[key]
			if num(health[key], "idled") > 0 && e.onRoster(key) {
				// Shut down for going unused, and now wanted: the roster starts it again.
				delete(health[key], "idled")
				must(e.saveHealth(health))
				b.log("roster-woken", F("worktree", key), F("session", me), F("why", "a command names it"))
				notes = append(notes, "ATC: "+key+" was shut down after going unused, and your command has asked for it back: "+
					"ATC is starting it, which takes a few minutes. Wait for it, or use another (`"+e.Command+" emulators`).")
			} else if note := e.rosterNote(key, b.now); note != "" {
				notes = append(notes, note)
			}
			if restarting := num(health[key], "restarting_until"); restarting > b.now {
				b.log("deny", F("worktree", key), F("session", me), F("holder", "restarting"), F("what", what))
				denials = append(denials, fmt.Sprintf("ATC: %s is being restarted to free host memory and should be back by "+
					"about %s. Its apps and sign-in are kept; anything that was running in it is not. Retry then, or use "+
					"another emulator (`%s emulators` lists free ones).", key, clock(restarting), e.Command))
				continue
			}
			holder := b.held(key)
			queue := b.queue(key)
			switch {
			case holder != nil && !b.yields(holder, session):
				b.log("deny", F("worktree", key), F("session", me), F("holder", str(holder, "name")), F("what", what))
				denials = append(denials, b.queuedDenial(key, session, what))
			case holder == nil && len(queue) > 0 && has(queue[0], "offered") && !kin(str(queue[0], "session"), session):
				b.log("deny", F("worktree", key), F("session", me), F("holder", "reserved:"+str(queue[0], "name")), F("what", what))
				denials = append(denials, b.queuedDenial(key, session, what))
			case isBuild && b.building(directory):
				running := b.running()[b.buildAt[directory]]
				holderName := "unknown session"
				if holder != nil {
					holderName = str(holder, "name")
				}
				b.log("deny-build", F("worktree", key), F("session", me), F("holder", holderName), F("pid", running.pid))
				denials = append(denials, fmt.Sprintf("ATC: a build is already running in worktree '%s' (pid %s, "+
					"running %s). Two builds in one worktree corrupt each other. Wait for it to finish, then retry; do not "+
					"kill it unless it is your own.", key, running.pid, running.elapsed))
			}
		}

		if len(denials) == 0 {
			for _, key := range targets.keys {
				directory := targets.dirs[key]
				previous, hadPrevious := b.leases[key]
				hadPrevious = hadPrevious && len(previous) > 0
				if !hadPrevious {
					b.log("acquire", F("worktree", key), F("session", me))
				} else if str(previous, "session") != session {
					event := "takeover"
					if b.held(key) != nil {
						// Still held, so within one session: a sub-agent working in what its session holds, the
						// session taking it back, or a sub-agent taking over from one that left it idle.
						event = "passed"
					}
					b.log(event, F("worktree", key), F("session", me), F("previous", str(previous, "name")))
				}
				if b.claim(key, session) {
					b.log("granted-from-queue", F("worktree", key), F("session", me))
				}
				// An emulator taken by a Gradle install/connected test stays held while that build runs.
				dir := directory
				if dir == "" && isBuild {
					dir = targets.firstDir()
				}
				lease := Dict{"session": session, "name": me, "last_seen": b.now, "dir": nil}
				if dir != "" {
					lease["dir"] = dir
				}
				if script := scripts[key]; script != "" {
					lease["script"], lease["script_seen"] = script, b.now
				} else if hadPrevious && str(previous, "session") == session && b.scriptRuns(previous) {
					lease["script"], lease["script_seen"] = previous["script"], previous["script_seen"]
				}
				waiting := b.queue(key)
				var noted any = 0
				if hadPrevious && str(previous, "session") == session && has(previous, "noted") {
					noted = previous["noted"]
				}
				if len(waiting) > 0 && b.now-num(Dict{"noted": noted}, "noted") >= e.Queues.HolderNoteSeconds {
					noted = b.now
					notes = append(notes, fmt.Sprintf("ATC: %d session(s) are waiting in line for %s '%s' (%s). Carry on, but "+
						"when you are done with it run `%s release %s` so the next one can start instead of waiting out the %s lapse.",
						len(waiting), kind(key), key, names(waiting), e.Command, key, minutes(e.Workspaces.LeaseSeconds)))
				}
				lease["noted"] = noted
				b.leases[key] = lease
			}
			if watching {
				for serial := range serials {
					// Watching your own emulator (logcat, dumpsys, screenshots) keeps its lease alive.
					if lease := b.leases[serial]; !targets.has(serial) && str(lease, "session") == session {
						lease["last_seen"] = b.now
					}
				}
			}

			noted := false
			for _, serial := range sortedKeys(serials) {
				state, lease := health[serial], b.leases[serial]
				if truthy(state["due"]) && len(lease) > 0 && str(lease, "session") == session &&
					b.now-num(state, "noted") >= e.Recycle.NoteSeconds && !recycleSelfRE.MatchString(command) {
					state["noted"] = b.now
					noted = true
					notes = append(notes, fmt.Sprintf("ATC: %s is using %.0f GB of host memory after %.0f h up and is due a "+
						"restart; emulator memory only comes back when its process restarts. At your next safe point (no test "+
						"or install running on it) run `%s recycle %s`. It takes a few minutes and keeps installed apps and "+
						"sign-in, but not what is running; re-launch the app and any simulation afterwards. Do not leave this "+
						"for long: the machine is short of memory.",
						serial, num(state, "footprint_mb")/1024, num(state, "uptime")/3600, e.Command, serial))
				}
			}
			if noted {
				must(e.saveHealth(health))
			}

			if hold := e.disk().Hold; isBuild && hold != "" {
				b.log("deny-build", F("worktree", "disk"), F("session", me), F("why", "disk"), F("what", what))
				advice := "tell the user, who decides what is removed (`" + e.Command + " cleanup` shows what the clean-up would remove)."
				if e.cleaning() != 0 {
					// Pointing at the preview here starts a second scan beside the clean-up.
					advice = "wait for the clean-up to finish (`" + e.Command + " disk` says whether it has); do not start or preview another."
				}
				denials = append(denials, "ATC: "+hold+" Your build was not started. Do not delete anything yourself to make "+
					"room, and do not retry in a loop: "+advice+" Work that needs no build can go on.")
			} else if isBuild {
				buildDir := buildsIn
				if buildDir == "" {
					buildDir = targets.firstDir()
				}
				if buildDir == "" {
					buildDir = strings.TrimRight(cwd, "/")
				}
				b.between(session, buildDir)
				waiting := b.queue(BuildSlot)
				mine := reservedFor(waiting, session)
				small := e.moduleBuild(command, cwd)
				laneLine := b.queue(LaneSlot)
				laneMine := reservedFor(laneLine, session)
				switch {
				case small && ((laneMine != nil && has(laneMine, "offered")) || (laneMine == nil && b.laneFree() > len(laneLine))):
					// The module lane's own slot. A general ticket this session holds is for another build.
					if laneMine != nil {
						b.log("granted-from-queue", F("worktree", LaneSlot), F("session", me))
					} else {
						b.log("lane-build", F("worktree", LaneSlot), F("session", me), F("dir", pyBase(buildDir)))
					}
					b.dequeue(LaneSlot, placeOwner(laneMine, session))
					b.laneBuilds().set(buildDir, b.now)
				case (mine != nil && has(mine, "offered")) || (mine == nil && b.freeSlots()+b.ownSlot(session, buildDir) > len(waiting)):
					if mine != nil {
						b.log("granted-from-queue", F("worktree", BuildSlot), F("session", me))
					}
					b.dequeue(BuildSlot, placeOwner(mine, session))
					if small && laneMine != nil {
						b.log("granted-from-queue", F("worktree", LaneSlot), F("session", me))
						b.dequeue(LaneSlot, str(laneMine, "session"))
					}
					b.laneBuilds().remove(buildDir)
					b.grantSlot(session, buildDir)
				case small:
					b.log("deny", F("worktree", LaneSlot), F("session", me),
						F("holder", fmt.Sprintf("%d module builds", len(b.laneBuilds().dirs))), F("what", what))
					denials = append(denials, b.laneDenial(session))
				default:
					b.log("deny", F("worktree", BuildSlot), F("session", me),
						F("holder", fmt.Sprintf("%d builds", len(b.running()))), F("what", what))
					denials = append(denials, b.slotDenial(session, sortedKeys(serials)))
				}
			}
		}

		granted := isBuild && len(denials) == 0
		for _, note := range b.turnNotes(session) {
			aboutTarget := false
			for _, key := range targets.keys {
				if strings.Contains(note, "'"+key+"'") {
					aboutTarget = true
				}
			}
			if !aboutTarget && !(granted && strings.Contains(note, "build slot")) {
				notes = append(notes, note)
			}
		}
		b.save()
		output = hookOutput(strings.Join(denials, " "), notes)
		return nil
	})
	return output, err
}

// placeOwner is whose place in line entry is; owner's own when there is none.
func placeOwner(entry Dict, owner string) string {
	if entry == nil {
		return owner
	}
	return str(entry, "session")
}

// reservedFor is owner's place in a build line, or failing that a place reserved for its
// kin: a session's sub-agent runs the build the session waited for, and the other way round.
func reservedFor(queue []Dict, owner string) Dict {
	for _, entry := range queue {
		if str(entry, "session") == owner {
			return entry
		}
	}
	for _, entry := range queue {
		if has(entry, "offered") && kin(str(entry, "session"), owner) {
			return entry
		}
	}
	return nil
}

// Stop keeps a queued session from ending its turn with nothing set to wake it, and
// returns what to print for Claude Code.
func (e *Env) Stop(in io.Reader) (output string, err error) {
	defer catch(&err)
	call := readCall(in)
	// A sub-agent that finishes is held for its own places in line, and its session is not.
	finishing := call.Event == "SubagentStop"
	if finishing && (call.Agent == "" || !e.Agents.Separate) {
		return "", nil
	}
	session := e.owner(call)
	if session == "" {
		return "", nil
	}
	if !e.queuedAnywhere(session) {
		if finishing {
			err = e.locked(func() error {
				b := e.newBoard()
				b.handBack(session)
				b.save()
				return nil
			})
		}
		return "", err
	}
	var reasons []string
	var name string
	waited := false // a place with a `wait` running: the sub-agent has paused, not finished
	err = e.locked(func() error {
		b := e.newBoard()
		processes, err := e.Run(4*time.Second, "ps", "-axo", "command=")
		must(err)
		for _, key := range b.queues.order() {
			for _, entry := range b.queue(key) {
				if str(entry, "session") != session {
					continue
				}
				ticket := str(entry, "ticket")
				if has(entry, "offered") {
					reasons = append(reasons, e.turnMessage(key, entry, "this session")+" Do that before stopping. "+
						"Only if the queued work is no longer needed at all, give the place up with `"+e.Command+" leave "+ticket+
						"`; leaving and asking again later puts you at the back of the line.")
				} else if waiterRunning(processes, ticket) {
					waited = true
				} else {
					what := kind(key) + " '" + key + "'"
					if key == BuildSlot || key == LaneSlot {
						what = "a build slot"
					}
					// Told apart, a sub-agent's place is its own and holds only that sub-agent.
					whose := "; it may have been queued by one of your subagents"
					if e.Agents.Separate {
						whose = ""
					}
					reasons = append(reasons, fmt.Sprintf("ATC: this session is still in line for %s (ticket %s%s) and nothing "+
						"is set to wake it. Before stopping, either run "+
						"`%s wait %s` with run_in_background: true and nothing around it (it ends by itself), so you are woken when it is your turn and can finish the "+
						"queued work (with that wait running you may end your turn and keep your place), or, only if the "+
						"queued work is no longer needed at all, give the place up with `%s leave %s`. Do not leave just to "+
						"end your turn: asking again later puts you at the back of the line.",
						what, ticket, whose, e.Command, ticket, e.Command, ticket))
				}
			}
		}
		if finishing && len(reasons) == 0 && !waited {
			b.handBack(session)
		}
		b.save()
		name = b.name(session)
		return nil
	})
	if err != nil || len(reasons) == 0 {
		return "", err
	}
	must(e.logEvent("stop-blocked", F("session", name), F("tickets", len(reasons))))
	return string(encode(Dict{"decision": "block", "reason": strings.Join(reasons, " ")}, false)) + "\n", nil
}

// waiterRunning reports whether a `wait <ticket>` is running, from this program or the
// Python one it replaces.
func waiterRunning(processes, ticket string) bool {
	return regexp.MustCompile(`atc(?:\.py)? wait ` + regexp.QuoteMeta(ticket)).MatchString(processes)
}
