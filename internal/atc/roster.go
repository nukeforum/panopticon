package atc

import (
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// The roster: emulators the machine is meant to have running. Leases and queues only
// work on an emulator that is there, so when a roster emulator has been gone for a
// while the service starts it again with the command the settings give for it. ATC does
// not know what kind of emulator it is; the command is the machine's.

// RosterEntry is one emulator of the settings' devices.roster.
type RosterEntry struct {
	Serial string `json:"serial"`
	// Command starts it, and must bring it up on this serial's port. A leading ~/ in any
	// word is the home folder.
	Command []string `json:"command"`
}

// rosterSweepSeconds is how often the service looks at the roster.
const rosterSweepSeconds = 30

// The states of a roster emulator that is not simply up.
const (
	rosterUp         = "up"
	rosterDown       = "down"       // gone; started once it has been gone for the grace
	rosterStarting   = "starting"   // ATC started it and is waiting for it to boot
	rosterFailed     = "failed"     // a start did not bring it up; tried again later
	rosterElsewhere  = "elsewhere"  // its AVD is running on another serial
	rosterBooting    = "booting"    // attached, but adb does not say it is ready
	rosterRestarting = "restarting" // the recycler is restarting it
)

func checkRoster(roster []RosterEntry) error {
	seen := map[string]bool{}
	for i, entry := range roster {
		switch {
		case !isSerial(entry.Serial):
			return fmt.Errorf("devices.roster[%d]: %q is not an emulator serial", i, entry.Serial)
		case seen[entry.Serial]:
			return fmt.Errorf("devices.roster[%d]: %s is listed twice", i, entry.Serial)
		case len(entry.Command) == 0:
			return fmt.Errorf("devices.roster[%d] (%s): needs the command that starts it", i, entry.Serial)
		}
		seen[entry.Serial] = true
	}
	return nil
}

func (e *Env) rosterPath() string { return e.path("roster.json") }

// loadRoster is what the last sweep found, by serial.
func (e *Env) loadRoster() map[string]Dict {
	state := map[string]Dict{}
	if !readJSON(e.rosterPath(), &state) || state == nil {
		return map[string]Dict{}
	}
	return state
}

// listedDevices is every device adb lists, with the state adb gives it ("device" for
// one that is ready, "offline" for one still coming up).
func (e *Env) listedDevices() (map[string]string, error) {
	out, err := e.Run(4*time.Second, "adb", "devices")
	if err != nil {
		return nil, err
	}
	listed := map[string]string{}
	lines := strings.Split(out, "\n")
	for _, line := range lines[min(1, len(lines)):] {
		if fields := strings.Fields(line); len(fields) >= 2 {
			listed[fields[0]] = fields[1]
		}
	}
	return listed, nil
}

// avdOf is the AVD a start command names, or "".
func avdOf(command []string) string {
	for i, word := range command {
		if word == "-avd" && i+1 < len(command) {
			return command[i+1]
		}
		if i > 0 && strings.HasPrefix(word, "@") {
			return word[1:]
		}
	}
	return ""
}

// rosterRetry is how long after its n-th failed start in a row an emulator is tried again.
func (e *Env) rosterRetry(failures int) float64 {
	return math.Min(e.Recycle.RestartSeconds*math.Pow(2, float64(failures-1)), 3600)
}

// RosterSweep looks at each roster emulator and starts one that has been gone for the
// grace. One boot at a time: a boot is heavy. An emulator the recycler is restarting, or
// that somebody is booting themselves, is left alone.
func (e *Env) RosterSweep(out io.Writer) (err error) {
	defer catch(&err)
	if len(e.Devices.Roster) == 0 {
		return nil
	}
	listedAt := e.Now()
	listed, err := e.listedDevices()
	must(err)
	now, health, before := e.Now(), e.loadHealth(), e.loadRoster()
	after := map[string]Dict{}
	starting := false
	failed := func(serial string, was Dict, why string) Dict {
		failures := int(num(was, "failures")) + 1
		retry := now + e.rosterRetry(failures)
		must(e.logEvent("roster-failed", F("worktree", serial), F("failures", failures), F("why", why), F("retry_at", retry)))
		fmt.Fprintf(out, "ROSTER: %s did not come up (%s); try %d, next at %s.\n", serial, why, failures, clock(retry))
		return Dict{"state": rosterFailed, "since": num(was, "since"), "failures": failures, "retry_at": retry}
	}
	for _, entry := range e.Devices.Roster {
		serial, was := entry.Serial, before[entry.Serial]
		wasStarting := str(was, "state") == rosterStarting
		var is Dict
		switch {
		case wasStarting && listed[serial] == "device" && e.booted(serial):
			took := int(now - num(was, "started"))
			must(e.logEvent("roster-started", F("worktree", serial), F("boot_seconds", took)))
			fmt.Fprintf(out, "ROSTER: %s is up after %ds.\n", serial, took)
			is = Dict{"state": rosterUp}
		case wasStarting && now-num(was, "started") < e.Recycle.RestartSeconds:
			is, starting = was, true
		case wasStarting:
			is = failed(serial, was, fmt.Sprintf("not booted after %s", minutes(now-num(was, "started"))))
		case listed[serial] == "device":
			is = Dict{"state": rosterUp}
		case num(health[serial], "restarting_until") > now:
			is = Dict{"state": rosterRestarting}
		case listed[serial] != "":
			is = Dict{"state": rosterBooting}
		default:
			is = Dict{"state": rosterDown, "since": now}
			if state := str(was, "state"); state == rosterDown || state == rosterFailed || state == rosterElsewhere {
				is = Dict{"state": state, "since": num(was, "since"), "failures": num(was, "failures"), "retry_at": num(was, "retry_at")}
			}
		}
		after[serial] = is
	}
	var procs map[string]emulator
	present := len(e.emulatorsPresent(listed, health, after, now))
	pressed := e.pressureHold() != ""
	health = e.wakeIdled(out, listed, listedAt, after, health, pressed)
	for _, entry := range e.Devices.Roster {
		serial, is := entry.Serial, after[entry.Serial]
		if state := str(is, "state"); state != rosterDown && state != rosterFailed && state != rosterElsewhere {
			continue
		}
		// Shut down for going unused: it stays down until it is wanted (wakeIdled).
		if delete(is, "idle"); num(health[serial], "idled") > 0 {
			is["idle"], is["idle_after"], is["idle_why"] = true, health[serial]["idled_after"], health[serial]["idled_why"]
			continue
		}
		// Under pressure, and until it has been calm for a while, nothing is started.
		if delete(is, "pressure"); pressed {
			is["pressure"] = true
			continue
		}
		// At the limit, an emulator started outside the roster has this one's place.
		if delete(is, "full"); e.Devices.MaxEmulators > 0 && present >= e.Devices.MaxEmulators {
			is["full"] = true
			continue
		}
		if starting || now-num(is, "since") < e.Devices.RosterGraceSeconds || now < num(is, "retry_at") {
			continue
		}
		// Started on another port, its AVD is already running: a second start would only fail.
		if avd := avdOf(entry.Command); avd != "" {
			if procs == nil {
				procs = e.emulatorProcesses()
			}
			other := ""
			for running, proc := range procs {
				if proc.avd == avd && running != serial && (other == "" || running < other) {
					other = running
				}
			}
			if other != "" {
				is["state"], is["other"] = rosterElsewhere, other
				continue
			}
		}
		delete(is, "other")
		command := make([]string, len(entry.Command))
		for i, word := range entry.Command {
			command[i] = e.expandHome(word)
		}
		if err := e.Start(command, e.path("roster-"+serial+".log")); err != nil {
			after[serial] = failed(serial, is, err.Error())
			continue
		}
		must(e.logEvent("roster-starting", F("worktree", serial), F("missing_seconds", int(now-num(is, "since")))))
		fmt.Fprintf(out, "ROSTER: starting %s, gone for %s.\n", serial, minutes(now-num(is, "since")))
		after[serial] = Dict{"state": rosterStarting, "since": num(is, "since"), "started": now, "failures": num(is, "failures")}
		starting = true
	}
	for _, is := range after {
		is["at"] = now
	}
	must(writeFile(e.rosterPath(), encode(after, true)))
	return nil
}

// wakeIdled forgets that an emulator was shut down for going unused (devices.idle_seconds)
// once it is up again, and when no running emulator is free it forgets it for the first
// such roster emulator, which the sweep then starts: a session that wants an emulator
// should find one. A command that names one wakes it too (the hook). It returns the
// emulator health as it now stands.
//
// Up again means up in a listing made after it was shut down (listedAt): the idle sweep
// runs beside the roster's, and one it shut down after the roster listed it is not back.
//
// While nothing may be started for pressure (pressed) none is woken: whether one is
// wanted is judged when it can be started, and one may well be free by then.
func (e *Env) wakeIdled(out io.Writer, listed map[string]string, listedAt float64, roster, health map[string]Dict, pressed bool) map[string]Dict {
	idled := false
	for _, state := range health {
		idled = idled || num(state, "idled") > 0
	}
	if !idled {
		return health // the usual case, without the lock
	}
	must(e.locked(func() error {
		b := e.newBoard()
		health = e.loadHealth()
		free, coming := false, false
		for serial, state := range listed {
			if !isSerial(serial) {
				continue
			}
			if state != "device" {
				coming = true
				continue
			}
			if num(health[serial], "idled") >= listedAt {
				continue // shut down since it was listed
			}
			delete(health[serial], "idled")
			free = free || (b.held(serial) == nil && len(b.current(serial)) == 0)
		}
		for _, is := range roster {
			state := str(is, "state")
			coming = coming || state == rosterStarting || state == rosterRestarting
		}
		// One already woken is on its way too, though the roster only starts it after its
		// grace: without this every sweep in that time woke another, until all were back.
		// One that keeps failing to start is not on its way.
		for _, entry := range e.Devices.Roster {
			if _, up := listed[entry.Serial]; !up && num(health[entry.Serial], "idled") == 0 && num(roster[entry.Serial], "failures") == 0 {
				coming = true
			}
		}
		if !free && !coming && !pressed {
			for _, entry := range e.Devices.Roster {
				if num(health[entry.Serial], "idled") > 0 {
					delete(health[entry.Serial], "idled")
					must(e.logEvent("roster-woken", F("worktree", entry.Serial), F("why", "no running emulator is free")))
					fmt.Fprintf(out, "ROSTER: %s was shut down for going unused; no running emulator is free, so it is started again.\n", entry.Serial)
					break
				}
			}
		}
		return e.saveHealth(health)
	}))
	return health
}

// onRoster reports whether serial is one of the roster's emulators.
func (e *Env) onRoster(serial string) bool {
	for _, entry := range e.Devices.Roster {
		if entry.Serial == serial {
			return true
		}
	}
	return false
}

// booted reports that the emulator has finished booting.
func (e *Env) booted(serial string) bool {
	state, err := e.Run(10*time.Second, "adb", "-s", serial, "shell", "getprop", "sys.boot_completed")
	return err == nil && pyStrip(state) == "1"
}

// RosterView is one roster emulator that is not attached, for the board.
type RosterView struct {
	Serial string
	State  string // one of the roster states, or "" when the service has not looked yet
	Text   string // the state in words
}

// rosterViews lists the roster emulators that are not among the attached ones.
func (e *Env) rosterViews(attached map[string]bool, now float64) []RosterView {
	var views []RosterView
	var state map[string]Dict
	for _, entry := range e.Devices.Roster {
		if attached[entry.Serial] {
			continue
		}
		if state == nil {
			state = e.loadRoster()
		}
		is := state[entry.Serial]
		views = append(views, RosterView{Serial: entry.Serial, State: str(is, "state"), Text: e.rosterText(entry.Serial, is, now)})
	}
	return views
}

// rosterText says where a roster emulator that is not attached stands.
func (e *Env) rosterText(serial string, is Dict, now float64) string {
	if len(is) == 0 || now-num(is, "at") > 10*rosterSweepSeconds {
		return "DOWN; the ATC service is not watching it (is `" + e.Command + " serve` running?)"
	}
	switch str(is, "state") {
	case rosterStarting:
		return "DOWN; ATC started it " + minutes(now-num(is, "started")) + " ago and it is booting"
	case rosterFailed:
		return fmt.Sprintf("DOWN; %d failed starts, next try about %s (roster-%s.log has the output)",
			int(num(is, "failures")), clock(num(is, "retry_at")), serial)
	case rosterElsewhere:
		return "DOWN; its AVD is running as " + str(is, "other") + ", so ATC cannot start it here"
	case rosterRestarting:
		return "DOWN; being restarted to free host memory"
	case rosterBooting, rosterUp:
		return "coming up; adb does not list it as ready yet"
	}
	if truthy(is["idle"]) {
		why := str(is, "idle_why")
		if why != "" {
			why += " "
		}
		unused := "" // not noted before a version that does
		if after := num(is, "idle_after"); after > 0 {
			unused = " for " + minutes(after)
		}
		return "DOWN; shut down " + why + "after going unused" + unused +
			". ATC starts it again when a command names it or when no running emulator is free"
	}
	if truthy(is["pressure"]) {
		return "DOWN; the machine is or has just been under pressure, so ATC starts it once that has been over for " +
			minutes(e.Pressure.CalmSeconds)
	}
	if truthy(is["full"]) {
		return fmt.Sprintf("DOWN; %d emulators are running, the most this machine runs at once, so ATC starts it when one of them goes",
			e.Devices.MaxEmulators)
	}
	if wait := e.Devices.RosterGraceSeconds - (now - num(is, "since")); wait > 0 {
		return "DOWN for " + minutes(now-num(is, "since")) + "; ATC starts it in about " + minutes(wait)
	}
	return "DOWN for " + minutes(now-num(is, "since")) + "; ATC starts it after the one now booting"
}

// rosterNote tells a session that the emulator its command names is a roster emulator
// that is down, or "".
func (e *Env) rosterNote(serial string, now float64) string {
	for _, entry := range e.Devices.Roster {
		if entry.Serial != serial {
			continue
		}
		is := e.loadRoster()[serial]
		if state := str(is, "state"); state == "" || state == rosterUp || now-num(is, "at") > 10*rosterSweepSeconds {
			return ""
		}
		return "ATC: " + serial + " is " + e.rosterText(serial, is, now) + ". It is one of this machine's standing " +
			"emulators and ATC brings it back by itself: wait for it, or use another (`" + e.Command + " emulators`)."
	}
	return ""
}
