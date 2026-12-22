package atc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Usage is printed for an unknown subcommand.
const Usage = `Air traffic control for concurrent Claude Code sessions on one machine.

usage: panopticon atc [status]                      the board: builds, leases and queues
       panopticon atc emulators                     which emulators and simulators are free, and which roster ones are down
       panopticon atc wait <ticket>                 block until the ticket's turn comes (exit 0) or the ticket has left the line (exit 1); run it alone in the background, never polled with pgrep
       panopticon atc leave <ticket>                give up a place in line
       panopticon atc release <key>                 give up a worktree, emulator or simulator
       panopticon atc seed <key> <session-name>     record a lease for a live session
       panopticon atc limit [N]                     show or set the build limit (1 or more)
       panopticon atc builds [HOURS]                how long builds have taken, and how often a slot stood empty (default: the last 24 hours)
       panopticon atc emulator-memory               each emulator's host memory and uptime
       panopticon atc recycle <serial> [--auto]     restart an emulator to free its memory
       panopticon atc recycle-sweep                 measure emulators; restart one that is due and free
       panopticon atc disk                          free disk space, and whether builds are held back
       panopticon atc pressure                      what each pressure probe reads now, and what has been stopped for it
       panopticon atc cleanup [--apply]             show what the disk clean-up would remove; --apply removes it
       panopticon atc merged                        merged pull requests' worktrees waiting to be removed
       panopticon atc merged-sweep                  remove those that nothing uses any more
       panopticon atc reclaim                       one pass of the continuous clean-up: idle build output, finished subagent worktrees, old run files, unused caches
       panopticon atc ledger                        measure the ledger's folders now, if a measurement is due
       panopticon atc serve                         run the tuner, recycler, disk and pressure monitors, merged clean-up and reclaim (for launchd)
       panopticon atc service [install|uninstall]   the launchd job that keeps 'serve' running; bare: its status
       panopticon atc dashboard [--port N]          serve the read-only web dashboard on 127.0.0.1
       panopticon atc hook | stop-hook              called by Claude Code, with the tool call on stdin
`

var lastActivityRE = regexp.MustCompile(`last activity \d+m ago`)

// processStart is as near as this package gets to when the process was started.
var processStart = time.Now()

// Main runs one `panopticon atc` subcommand and returns the exit status.
func Main(args []string, in io.Reader, out, errOut io.Writer) int {
	defer func() { leaving() }() // looked up on the way out: a simulated world sets it
	command := "status"
	if len(args) > 0 {
		command = args[0]
	}
	env, err := NewEnv(NewWorld())
	if err != nil {
		// A hook must never block a session on ATC's own trouble.
		fmt.Fprintln(errOut, "panopticon atc:", err)
		if command == "hook" || command == "stop-hook" {
			return 0
		}
		return 1
	}
	arg := func(n int) string {
		if len(args) > n {
			return args[n]
		}
		return ""
	}
	report := func(err error) int {
		if err != nil {
			fmt.Fprintln(errOut, "panopticon atc:", err)
			return 1
		}
		return 0
	}
	switch command {
	case "hook", "stop-hook":
		env.began = processStart
		run := env.PreToolUse
		if command == "stop-hook" {
			run = env.Stop
		}
		output, err := run(in)
		if err != nil { // fail open: never block a session on an ATC bug
			_ = env.logEvent("error", F("error", err.Error()))
			return 0
		}
		fmt.Fprint(out, output)
		return 0
	case "limit":
		if value := arg(1); value != "" {
			limit, err := strconv.Atoi(value)
			if err != nil {
				return report(fmt.Errorf("limit: %q is not a number", value))
			}
			if err := env.setBuildLimit(limit); err != nil {
				return report(err)
			}
			if err := env.logEvent("limit", F("value", limit)); err != nil {
				return report(err)
			}
		}
		fmt.Fprintf(out, "build limit: %d\n", env.buildLimit())
		return 0
	case "builds":
		hours := 24.0
		if value := arg(1); value != "" {
			given, err := strconv.ParseFloat(value, 64)
			if err != nil || given <= 0 {
				return report(fmt.Errorf("builds: %q is not a number of hours", value))
			}
			hours = given
		}
		return report(env.BuildReport(out, hours))
	case "emulator-memory":
		return report(env.RecycleSweep(out, true))
	case "recycle-sweep":
		return report(env.RecycleSweep(out, false))
	case "recycle":
		if arg(1) == "" {
			return report(fmt.Errorf("recycle: which emulator?"))
		}
		auto := false
		for _, a := range args {
			auto = auto || a == "--auto"
		}
		status, err := env.RecycleEmulator(out, arg(1), auto)
		if err != nil {
			return report(err)
		}
		return status
	case "disk":
		return report(env.DiskReport(out))
	case "pressure":
		return report(env.PressureReport(out))
	case "cleanup":
		status, err := env.Cleanup(out, arg(1) == "--apply")
		if err != nil {
			return report(err)
		}
		return status
	case "merged":
		return report(env.MergedReport(out))
	case "merged-sweep":
		return report(env.MergedSweep(out))
	case "reclaim":
		return report(env.ReclaimSweep(out))
	case "ledger":
		return report(env.LedgerStep(out))
	case "serve":
		return report(env.Serve(out))
	case "dashboard":
		port := 0
		for i, a := range args {
			if a == "--port" && i+1 < len(args) {
				n, err := strconv.Atoi(args[i+1])
				if err != nil {
					return report(fmt.Errorf("dashboard: %q is not a port", args[i+1]))
				}
				port = n
			}
		}
		return report(env.ServeDashboard(out, port))
	case "service":
		status, err := env.Service(out, arg(1))
		if err != nil {
			return report(err)
		}
		return status
	case "help", "-h", "--help":
		fmt.Fprint(out, Usage)
		return 0
	case "status":
		return report(env.Status(out))
	case "emulators":
		return report(env.Emulators(out))
	case "wait":
		if arg(1) == "" {
			return report(fmt.Errorf("wait: which ticket?"))
		}
		status, err := env.Wait(out, arg(1))
		if err != nil {
			return report(err)
		}
		return status
	case "release", "leave":
		if arg(1) == "" {
			return report(fmt.Errorf("%s: missing argument", command))
		}
		return report(env.change(out, command, arg(1), ""))
	case "seed":
		if arg(2) == "" {
			return report(fmt.Errorf("seed: needs a key and a session name"))
		}
		return report(env.change(out, command, arg(1), arg(2)))
	}
	if extra, ok := extraCommands[command]; ok {
		return report(extra(env, in, out))
	}
	fmt.Fprint(errOut, Usage)
	return 1
}

// extraCommands are added by test-only builds (see classify_sim.go).
var extraCommands = map[string]func(e *Env, in io.Reader, out io.Writer) error{}

// change applies release, leave or seed under the lock.
func (e *Env) change(out io.Writer, command, target, name string) (err error) {
	defer catch(&err)
	return e.locked(func() error {
		b := e.newBoard()
		switch command {
		case "release":
			var previous any
			if lease, ok := b.leases[target]; ok {
				if len(lease) > 0 {
					previous = str(lease, "name")
				}
				delete(b.leases, target)
				// The lease is where an emulator's last use is kept: without this a released
				// emulator would look unused since it came up.
				if isSerial(target) {
					health := e.loadHealth()
					if health[target] == nil {
						health[target] = Dict{}
					}
					health[target]["last_used"] = b.now
					if err := e.saveHealth(health); err != nil {
						return err
					}
				}
				if isSimulator(target) {
					if err := e.usedSimulators(b.now, target); err != nil {
						return err
					}
				}
			}
			b.log("release", F("worktree", target), F("previous", previous))
			if waiting := b.queue(target); len(waiting) > 0 {
				fmt.Fprintf(out, "released; now reserved for %s\n", str(waiting[0], "name"))
			}
		case "leave":
			key, entry := b.findTicket(target)
			if entry == nil {
				return fmt.Errorf("ticket %s is not in a queue", target)
			}
			b.dequeue(key, str(entry, "session"))
			b.log("left-queue", F("worktree", key), F("session", str(entry, "name")))
			fmt.Fprintf(out, "left the queue for %s\n", key)
		case "seed":
			var matches []string
			for id, live := range b.live {
				if live.name == name {
					matches = append(matches, id)
				}
			}
			if len(matches) != 1 {
				return fmt.Errorf("no single live session named '%s'", name)
			}
			b.leases[target] = Dict{"session": matches[0], "name": name, "last_seen": b.now, "dir": nil}
			b.log("seed", F("worktree", target), F("session", name))
		}
		b.save()
		return nil
	})
}

func queueSummary(queue []Dict, reservations bool) string {
	if len(queue) == 0 {
		return ""
	}
	parts := make([]string, len(queue))
	for i, entry := range queue {
		reserved := ""
		if reservations && has(entry, "offered") {
			reserved = ", reserved"
		}
		parts[i] = fmt.Sprintf("%s (%s%s)", str(entry, "name"), str(entry, "ticket"), reserved)
	}
	return "  | queue: " + strings.Join(parts, ", ")
}

// Status prints the board.
func (e *Env) Status(out io.Writer) (err error) {
	defer catch(&err)
	return e.locked(func() error {
		b := e.newBoard()
		builds := b.running()
		slotQueue := b.queue(BuildSlot)
		fmt.Fprintf(out, "builds: %d running, limit %d, %d slot(s) free%s\n",
			len(builds), e.buildLimit(), b.freeSlots(), queueSummary(slotQueue, true))
		laneQueue := b.queue(LaneSlot)
		laneDirs := ""
		for _, dir := range b.laneBuilds().dirs {
			laneDirs += " (" + pyBase(dir) + ")"
		}
		fmt.Fprintf(out, "module-build slot: %d running of %d%s%s\n",
			len(b.laneBuilds().dirs), e.Builds.LaneSlots, laneDirs, queueSummary(laneQueue, true))

		keys := map[string]bool{}
		for key := range b.leases {
			keys[key] = true
		}
		for key := range b.queues.lines {
			keys[key] = true
		}
		delete(keys, BuildSlot)
		delete(keys, LaneSlot)
		for _, key := range sortedKeys(keys) {
			lease, queue := b.leases[key], b.queue(key)
			var running *build
			for i := range builds {
				if strings.HasSuffix(builds[i].dir, "/"+key) {
					running = &builds[i]
					break
				}
			}
			holder, idle, state := "-", "", "free"
			if len(lease) > 0 {
				holder, idle = str(lease, "name"), minutes(b.now-num(lease, "last_seen"))+" ago"
				alive := b.alive(str(lease, "session"))
				switch {
				case b.held(key) != nil:
					state = "HELD"
				case !alive:
					state = "free (holder gone)"
				case b.parked(key, lease):
					state = "free (holder is waiting for a build slot)"
				default:
					state = "free (lapsed)"
				}
			}
			if len(queue) > 0 && b.held(key) == nil && has(queue[0], "offered") {
				state = fmt.Sprintf("RESERVED for %s until %s", str(queue[0], "name"), clock(num(queue[0], "offered")+e.claimSeconds(key)))
			}
			buildText := ""
			if running != nil {
				buildText = fmt.Sprintf("build pid %s %s", running.pid, running.elapsed)
			}
			fmt.Fprintf(out, "%-32s %-30s %-10s %-26s %s%s\n", key, holder, idle, buildText, state, queueSummary(queue, false))
		}
		known := map[string]bool{}
		for _, key := range b.queues.order() {
			for _, entry := range b.queue(key) {
				known[str(entry, "ticket")] = true
			}
		}
		processes, _ := e.Run(4*time.Second, "ps", "-axo", "pid=,etime=,command=") // without it there is nothing to list
		for _, stale := range staleWaiters(processes, known) {
			fmt.Fprintln(out, stale)
		}
		for _, running := range builds {
			leased := false
			for key := range b.leases {
				if strings.HasSuffix(running.dir, "/"+key) {
					leased = true
				}
			}
			if !leased {
				fmt.Fprintf(out, "%s: build pid %s %s, no lease\n", running.dir, running.pid, running.elapsed)
			}
		}
		b.save()
		return nil
	})
}

// Emulators prints which attached emulators and booted simulators are free, and the
// roster emulators that are down.
func (e *Env) Emulators(out io.Writer) (err error) {
	defer catch(&err)
	return e.locked(func() error {
		b := e.newBoard()
		devices, err := e.attachedDevices()
		must(err)
		emulators := devices
		devices = append(devices[:len(devices):len(devices)], e.bootedSimulators()...)
		for _, serial := range devices {
			holder, queue := b.held(serial), b.queue(serial)
			state := "free"
			if holder != nil {
				state = fmt.Sprintf("IN USE by %s (last activity %s ago)", str(holder, "name"), minutes(b.now-num(holder, "last_seen")))
			} else if len(queue) > 0 && has(queue[0], "offered") {
				state = "reserved for " + str(queue[0], "name")
			}
			waiting := ""
			if len(queue) > 0 {
				waiting = fmt.Sprintf(", %d waiting", len(queue))
			}
			fmt.Fprintf(out, "%s  %s%s\n", serial, state, waiting)
		}
		attached := map[string]bool{}
		for _, serial := range emulators {
			attached[serial] = true
		}
		for _, down := range e.rosterViews(attached, b.now) {
			fmt.Fprintf(out, "%s  %s\n", down.Serial, down.Text)
		}
		b.save()
		return nil
	})
}

// Wait blocks until the ticket's resource is reserved for its session, printing each
// change of status, and returns the exit status: 0 when the turn has come.
func (e *Env) Wait(out io.Writer, ticket string) (status int, err error) {
	defer catch(&err)
	last, first := "", true
	binary, loaded := programStamp()
	for {
		// A waiter runs for a long time and rewrites the queues on every poll. When the
		// program is updated it must pick up the new rules, or it would keep applying the old ones.
		if _, now := programStamp(); binary != "" && now != loaded {
			if f, ok := out.(*os.File); ok {
				_ = f.Sync()
			}
			_ = syscall.Exec(binary, os.Args, os.Environ())
		}
		var message string
		mine, gone := false, false
		err := e.poll(func() error {
			b := e.newBoard()
			key, entry := b.findTicket(ticket)
			if entry == nil {
				b.save()
				gone = true
				return nil
			}
			entry["seen"] = b.now
			b.queue(key)
			if mine = has(entry, "offered"); mine {
				entry["told"] = true
				message = e.turnMessage(key, entry, "you")
			} else {
				message = "ATC: waiting. " + strings.ReplaceAll(b.lineStatus(key, str(entry, "session")), "You are", "This session is")
			}
			b.save()
			return nil
		})
		// Out of time (ps or the state lock, under load) is not the end of the wait: the
		// ticket keeps its place, and exit 1 must keep meaning that it left the line.
		var slow slowError
		if errors.As(err, &slow) {
			if note := "ATC: still waiting; this look went unanswered (" + slow.Error() + "), looking again."; note != last {
				fmt.Fprintln(out, note)
				last = note
			}
			e.Sleep(10)
			continue
		}
		must(err)
		if gone {
			fmt.Fprintf(out, "ATC: ticket %s is no longer in a queue: it was granted, left, or expired. "+
				"`%s status` shows the board; retry your command to re-check or rejoin.\n", ticket, e.Command)
			return 1, nil
		}
		if mine {
			fmt.Fprintln(out, message)
			return 0, nil
		}
		if shown := lastActivityRE.ReplaceAllString(message, ""); first || shown != last {
			fmt.Fprintln(out, message)
			last, first = shown, false
		}
		e.Sleep(10) // each poll costs a process listing; keep the queue itself cheap
	}
}

// poll is one look under the state lock, for Wait: a failure fn raises is returned
// rather than ending the wait, so Wait can tell running out of time from the rest.
func (e *Env) poll(fn func() error) (err error) {
	defer catch(&err)
	return e.locked(fn)
}

// programStamp identifies the running program's file and its version on disk.
func programStamp() (path string, stamp int64) {
	path, err := os.Executable()
	if err != nil {
		return "", 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", 0
	}
	return path, info.ModTime().UnixNano()
}

var waitsForRE = regexp.MustCompile(`wait["']?\s+(t-[0-9a-f]{6})\b`)

// staleWaiters is a line for each process whose command line waits for a ticket that is
// in no line: a loop left watching for a `wait` that ended long ago. The `wait` itself
// is never one, since it ends within seconds of its ticket leaving the line.
func staleWaiters(processes string, known map[string]bool) []string {
	var stale []string
	for _, line := range strings.Split(processes, "\n") {
		fields := strings.Fields(line)
		m := waitsForRE.FindStringSubmatch(line)
		if m == nil || len(fields) < 3 || known[m[1]] {
			continue
		}
		stale = append(stale, fmt.Sprintf("stale waiter: pid %s, up %s, waits for ticket %s, which is in no line: %s",
			fields[0], fields[1], m[1], clip(strings.Join(fields[2:], " "))))
	}
	return stale
}
