package atc

import (
	"fmt"
	"io"
	"sort"
	"time"
)

// The limit on emulators: devices.max_emulators is how many the machine runs at once,
// whoever started them. When more are attached, the service shuts down the free one that
// has been unused longest, one a sweep, until the machine is back at the limit. The
// roster does not start one of its own while the machine is at the limit, so an emulator
// somebody starts by hand takes the place of a roster emulator until it goes away.
//
// The idle time: devices.idle_seconds is how long an emulator may go unused before it is
// shut down, at the limit or under it.

// emulatorsPresent is the emulators that count against the limit: those adb lists, those
// the recycler is restarting and those the roster is booting.
func (e *Env) emulatorsPresent(listed map[string]string, health, roster map[string]Dict, now float64) map[string]bool {
	present := map[string]bool{}
	for serial := range listed {
		if isSerial(serial) {
			present[serial] = true
		}
	}
	for serial, state := range health {
		if num(state, "restarting_until") > now {
			present[serial] = true
		}
	}
	for serial, is := range roster {
		if str(is, "state") == rosterStarting {
			present[serial] = true
		}
	}
	return present
}

// spareEmulator is the emulator to shut down when one has to go, and how long it has been
// unused: the one nobody holds, waits for or has used for the longest. "" when every
// one is in use or came up too recently for anyone to have taken it.
func (b *Board) spareEmulator(listed map[string]string, health map[string]Dict, procs map[string]emulator) (spare string, idle float64) {
	serials := make([]string, 0, len(procs))
	for serial := range procs {
		serials = append(serials, serial)
	}
	sort.Strings(serials)
	for _, serial := range serials {
		// An emulator nobody has leased has been idle since it came up, at most, or since
		// its last holder released it.
		unused := min(b.emulatorIdle(serial), procs[serial].uptime, b.now-num(health[serial], "last_used"))
		if listed[serial] != "device" || !b.emulatorIsQuiet(health, serial) || unused < b.e.Recycle.QuietSeconds {
			continue
		}
		if spare == "" || unused > idle {
			spare, idle = serial, unused
		}
	}
	return spare, idle
}

// lastFree reports whether serial is the only running emulator a session could take, on
// a machine with a roster. The roster keeps one free (wakeIdled): shut down for going
// unused, the last one would only be replaced by another, booted in its place.
func (b *Board) lastFree(listed map[string]string, serial string) bool {
	if len(b.e.Devices.Roster) == 0 {
		return false
	}
	for other, state := range listed {
		if other != serial && isSerial(other) && state == "device" && b.held(other) == nil && len(b.current(other)) == 0 {
			return false
		}
	}
	return true
}

// RetireSweep shuts down one emulator when more are running than the limit allows: the
// one nobody holds, waits for or has used for the longest. One that is in use, or that
// came up too recently for anyone to have taken it, is never shut down, so with none to
// spare the machine stays over the limit until one falls free.
//
// With devices.idle_seconds set it also shuts down one that has gone unused for that
// long, limit or no limit: an emulator nobody uses holds memory that builds could have.
// The roster leaves such an emulator down until it is wanted (roster.go). With a roster,
// the last free one is left up (lastFree).
func (e *Env) RetireSweep(out io.Writer) (err error) {
	defer catch(&err)
	limit, idleFor := e.Devices.MaxEmulators, e.Devices.IdleSeconds
	if limit <= 0 && idleFor <= 0 {
		return nil
	}
	listed, err := e.listedDevices()
	must(err)
	if idleFor <= 0 && len(e.emulatorsPresent(listed, e.loadHealth(), e.loadRoster(), e.Now())) <= limit {
		return nil // the usual case, without the process list
	}
	procs := e.emulatorProcesses()
	retire, idle, running, over := "", 0.0, 0, false
	must(e.locked(func() error {
		b, health := e.newBoard(), e.loadHealth()
		running = len(e.emulatorsPresent(listed, health, e.loadRoster(), b.now))
		over = limit > 0 && running > limit
		spare, unused := b.spareEmulator(listed, health, procs)
		if over || (idleFor > 0 && unused >= idleFor && !b.lastFree(listed, spare)) {
			retire, idle = spare, unused
		}
		b.save()
		return nil
	}))
	if retire == "" {
		return nil
	}
	// Logged once the emulator has been told to go: one that could not be reached was not shut down.
	_, err = e.Check(15*time.Second, "adb", "-s", retire, "emu", "kill")
	must(err)
	if over {
		must(e.logEvent("retired", F("worktree", retire), F("avd", procs[retire].avd), F("idle_seconds", int(idle)),
			F("running", running), F("limit", limit)))
		fmt.Fprintf(out, "EMULATORS: shut down %s (%s), unused for %s: %d were running and the limit is %d.\n",
			retire, procs[retire].avd, minutes(idle), running, limit)
		return nil
	}
	// The roster would start it again after its grace: this tells it not to, until it is wanted.
	e.staysDown(retire, idle, "")
	must(e.logEvent("retired-idle", F("worktree", retire), F("avd", procs[retire].avd), F("idle_seconds", int(idle)),
		F("idle_limit_seconds", int(idleFor))))
	fmt.Fprintf(out, "EMULATORS: shut down %s (%s), unused for %s (emulators unused for %s are shut down).\n",
		retire, procs[retire].avd, minutes(idle), minutes(idleFor))
	return nil
}

// staysDown marks an emulator that was shut down because nobody was using it, so the
// roster leaves it down until it is wanted (roster.go, wakeIdled). How long it had gone
// unused, and what else it was shut down for, is what the views say of it.
func (e *Env) staysDown(serial string, unused float64, why string) {
	must(e.locked(func() error {
		health := e.loadHealth()
		if health[serial] == nil {
			health[serial] = Dict{}
		}
		health[serial]["idled"], health[serial]["idled_after"], health[serial]["idled_why"] = e.Now(), unused, why
		return e.saveHealth(health)
	}))
}
