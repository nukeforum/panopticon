package atc

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Restarting emulators. An emulator process's host memory grows the longer it runs and
// only comes back when the process restarts. The sweep measures each one; an emulator
// over the footprint or uptime threshold is due. A free one is restarted on the spot;
// the holder of a busy one is told, and restarts it at a safe point.

var sizeRE = regexp.MustCompile(`^([\d.]+)([BKMGT])[+-]?$`)

// parseElapsed is seconds from ps etime: [[dd-]hh:]mm:ss.
func parseElapsed(text string) (float64, error) {
	days, rest := "", text
	if at := strings.LastIndexByte(text, '-'); at >= 0 {
		days, rest = text[:at], text[at+1:]
	}
	var parts []int
	for _, part := range strings.Split(rest, ":") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return 0, err
		}
		parts = append(parts, n)
	}
	for len(parts) < 3 {
		parts = append([]int{0}, parts...)
	}
	d := 0
	if days != "" {
		var err error
		if d, err = strconv.Atoi(strings.TrimSpace(days)); err != nil {
			return 0, err
		}
	}
	return float64(d*86400 + parts[0]*3600 + parts[1]*60 + parts[2]), nil
}

// parseSizeMB is megabytes from top's memory column: 9607M, 148G, 512K, 1024B, with an
// optional +/- suffix.
func parseSizeMB(text string) (float64, bool) {
	m := sizeRE.FindStringSubmatch(pyStrip(text))
	if m == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	scale := map[string]float64{"B": 1.0 / 1048576, "K": 1.0 / 1024, "M": 1, "G": 1024, "T": 1048576}[m[2]]
	return value * scale, true
}

// footprintMB is the host memory footprint of a process, as Activity Monitor counts it.
// Resident size understates an emulator.
func (e *Env) footprintMB(pid int) float64 {
	if out, err := e.Run(30*time.Second, "top", "-l", "1", "-pid", strconv.Itoa(pid), "-stats", "mem"); err == nil {
		if lines := strings.Split(pyStrip(out), "\n"); len(lines) > 0 {
			if size, ok := parseSizeMB(lines[len(lines)-1]); ok {
				return size
			}
		}
	}
	out, err := e.Run(5*time.Second, "ps", "-o", "rss=", "-p", strconv.Itoa(pid))
	must(err)
	kb, _ := strconv.Atoi(pyStrip(out))
	return float64(kb) / 1024
}

// emulator is the process behind one attached serial.
type emulator struct {
	pid    int
	avd    string
	argv   []string
	uptime float64
}

// emulatorProcesses maps each attached emulator's serial to its process, where one can be found.
func (e *Env) emulatorProcesses() map[string]emulator {
	listing, err := e.Run(10*time.Second, "ps", "-axo", "pid=,etime=,command=")
	must(err)
	var running []emulator
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) <= 3 || !strings.Contains(fields[2], "/qemu-system-") {
			continue
		}
		at := -1
		for i, f := range fields {
			if f == "-avd" {
				at = i
				break
			}
		}
		if at < 0 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		must(err)
		uptime, err := parseElapsed(fields[1])
		must(err)
		if at+1 >= len(fields) {
			fail(fmt.Errorf("emulator process %d has -avd with no name", pid))
		}
		running = append(running, emulator{pid: pid, uptime: uptime, argv: fields[2:], avd: fields[at+1]})
	}
	found := map[string]emulator{}
	devices, err := e.attachedDevices()
	must(err)
	for _, serial := range devices {
		if !isSerial(serial) {
			continue
		}
		out, err := e.Run(10*time.Second, "adb", "-s", serial, "emu", "avd", "name")
		lines := strings.Split(pyStrip(out), "\n")
		if err != nil || pyStrip(out) == "" {
			continue
		}
		name := pyStrip(lines[0])
		var matches []emulator
		for _, proc := range running {
			if proc.avd == name {
				matches = append(matches, proc)
			}
		}
		if len(matches) == 1 {
			found[serial] = matches[0]
		}
	}
	return found
}

// relaunchCommand starts this emulator again on the same port, with the options it had.
func relaunchCommand(serial string, argv []string) []string {
	binary := strings.Split(argv[0], "/emulator/qemu/")[0] + "/emulator/emulator"
	command := []string{binary}
	skip := false
	for _, option := range argv[1:] {
		switch {
		case skip:
			skip = false
		case option == "-port" || option == "-ports":
			skip = true
		default:
			command = append(command, option)
		}
	}
	return append(command, "-port", strings.SplitN(serial, "-", 3)[1])
}

// emulatorIsQuiet reports that nobody holds, is queued for, has a build waiting for, or
// recently used serial, and it is not already restarting.
func (b *Board) emulatorIsQuiet(health map[string]Dict, serial string) bool {
	lease := b.leases[serial]
	return b.held(serial) == nil && len(b.queue(serial)) == 0 && !b.awaitedByBuild(serial) &&
		(len(lease) == 0 || b.now-num(lease, "last_seen") >= b.e.Recycle.QuietSeconds) &&
		b.now-num(health[serial], "last_used") >= b.e.Recycle.QuietSeconds &&
		num(health[serial], "restarting_until") < b.now
}

// RecycleEmulator restarts the emulator process behind serial and returns the exit status. Its
// data partition (apps, sign-in) is kept; running state is not. With auto, it does
// nothing unless the emulator is quiet.
func (e *Env) RecycleEmulator(out io.Writer, serial string, auto bool) (status int, err error) {
	defer catch(&err)
	proc, ok := e.emulatorProcesses()[serial]
	if !ok {
		fmt.Fprintf(out, "ATC: no running emulator process found for %s.\n", serial)
		return 1, nil
	}
	before := e.footprintMB(proc.pid)
	busy := false
	must(e.locked(func() error {
		b, health := e.newBoard(), e.loadHealth()
		if auto && !b.emulatorIsQuiet(health, serial) {
			b.save()
			busy = true
			return nil
		}
		if health[serial] == nil {
			health[serial] = Dict{}
		}
		health[serial]["restarting_until"] = b.now + e.Recycle.RestartSeconds
		must(e.saveHealth(health))
		b.save()
		return nil
	}))
	if busy {
		fmt.Fprintf(out, "ATC: %s is in use or wanted; not restarting it.\n", serial)
		return 1, nil
	}
	why := "requested"
	if auto {
		why = "automatic sweep"
	}
	must(e.logEvent("recycling", F("worktree", serial), F("avd", proc.avd), F("footprint_mb", int(before)),
		F("uptime_hours", round1(proc.uptime/3600)), F("why", why)))
	fmt.Fprintf(out, "ATC: restarting %s (%s): %.1f GB after %.1f h up.\n", serial, proc.avd, before/1024, proc.uptime/3600)

	_, _ = e.Run(15*time.Second, "adb", "-s", serial, "emu", "kill")
	for _, signal := range []int{0, 15, 9} {
		if signal != 0 && e.Alive(proc.pid) {
			e.Signal(proc.pid, signal)
		}
		patience := 15.0
		if signal == 0 {
			patience = 40
		}
		for deadline := e.Now() + patience; e.Alive(proc.pid) && e.Now() < deadline; {
			e.Sleep(1)
		}
		if !e.Alive(proc.pid) {
			break
		}
	}
	command := relaunchCommand(serial, proc.argv)
	started := e.Now()
	must(e.Start(command, e.path("recycle-"+serial+".log")))
	booted := false
	for e.Now()-started < e.Recycle.RestartSeconds-60 {
		e.Sleep(5)
		state, err := e.Run(10*time.Second, "adb", "-s", serial, "shell", "getprop", "sys.boot_completed")
		if err != nil {
			continue
		}
		if pyStrip(state) == "1" {
			booted = true
			break
		}
	}
	must(e.locked(func() error {
		health := e.loadHealth()
		health[serial] = Dict{"due": false, "restarted": e.Now(), "restarting_until": 0}
		return e.saveHealth(health)
	}))
	took := int(e.Now() - started)
	event := "recycle-failed"
	if booted {
		event = "recycled"
	}
	// freed_mb is the size before the restart; the name is the original's and tools read it.
	must(e.logEvent(event, F("worktree", serial), F("avd", proc.avd), F("freed_mb", int(before)), F("boot_seconds", took)))
	if booted {
		fmt.Fprintf(out, "ATC: %s is back after %ds. Apps and sign-in are kept; anything that was running in it is not.\n", serial, took)
		return 0, nil
	}
	fmt.Fprintf(out, "ATC: %s did not finish booting within %ds. Start it by hand: %s\n", serial, took, strings.Join(command, " "))
	return 1, nil
}

// RecycleSweep measures every emulator, restarts one that is due and free, and flags
// the due ones that are busy. With report, it only prints what it found.
func (e *Env) RecycleSweep(out io.Writer, report bool) (err error) {
	defer catch(&err)
	procs := e.emulatorProcesses()
	serials := make([]string, 0, len(procs))
	for serial := range procs {
		serials = append(serials, serial)
	}
	sort.Strings(serials)
	sizes := map[string]float64{}
	for _, serial := range serials {
		sizes[serial] = e.footprintMB(procs[serial].pid)
	}
	var todo []string
	must(e.locked(func() error {
		b, health := e.newBoard(), e.loadHealth()
		for _, serial := range serials {
			proc := procs[serial]
			if health[serial] == nil {
				health[serial] = Dict{}
			}
			state := health[serial]
			due := sizes[serial] >= e.Recycle.FootprintMB || proc.uptime >= e.Recycle.UptimeSeconds
			quiet := b.emulatorIsQuiet(health, serial)
			if due && !truthy(state["due"]) {
				b.log("recycle-due", F("worktree", serial), F("avd", proc.avd), F("footprint_mb", int(sizes[serial])),
					F("uptime_hours", round1(proc.uptime/3600)))
			}
			state["due"], state["footprint_mb"], state["uptime"] = due, int(sizes[serial]), proc.uptime
			state["measured"], state["avd"] = b.now, proc.avd
			if due && quiet {
				todo = append(todo, serial)
			}
			if report {
				verdict := "ok"
				if due {
					verdict = "RESTART DUE"
					if holder := b.held(serial); quiet {
						verdict += "; free, will be restarted by the sweep"
					} else if holder != nil {
						verdict += "; in use by " + str(holder, "name")
					} else {
						verdict += "; recently used or wanted"
					}
				}
				fmt.Fprintf(out, "%s  %-20s %7.1f GB  up %6.1f h  %s\n", serial, proc.avd, sizes[serial]/1024, proc.uptime/3600, verdict)
			}
		}
		// What was measured of an emulator that is gone is dropped. Why it is gone is kept:
		// the roster leaves one shut down for going unused down until it is wanted (roster.go).
		for serial := range health {
			if _, running := procs[serial]; running {
				continue
			}
			if idled := num(health[serial], "idled"); idled > 0 {
				health[serial] = Dict{"idled": idled, "idled_after": health[serial]["idled_after"], "idled_why": health[serial]["idled_why"]}
			} else {
				delete(health, serial)
			}
		}
		must(e.saveHealth(health))
		b.save()
		return nil
	}))
	if !report && len(todo) > 0 {
		// One at a time: a boot is heavy.
		_, err := e.RecycleEmulator(out, todo[0], true)
		must(err)
	}
	return nil
}
