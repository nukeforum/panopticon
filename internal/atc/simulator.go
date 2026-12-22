package atc

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// Shutting down an idle simulator when the machine is under pressure (pressure.simulators).
//
// A lease says less about a simulator than about an emulator: tests started by a script
// or by another tool's server take none. So a simulator also counts as used while a build
// that names it runs, which the build watch notes here, and as in use while any process
// outside it names it.

// anySimulator stands for all of them: an Xcode build that names none may be on any.
const anySimulator = "any"

// simulatorUseKept is how long a use is remembered; it matters for recycle.quiet_seconds.
const simulatorUseKept = 24 * 60 * 60

func (e *Env) simulatorsPath() string { return e.path("simulators.json") }

// simulatorUses is when each simulator was last seen used, other than through its lease.
func (e *Env) simulatorUses() map[string]float64 {
	uses := map[string]float64{}
	if !readJSON(e.simulatorsPath(), &uses) || uses == nil {
		return map[string]float64{}
	}
	return uses
}

// usedSimulators notes that the simulators were in use at a time. The caller holds the lock.
func (e *Env) usedSimulators(at float64, simulators ...string) error {
	uses := e.simulatorUses()
	for _, simulator := range simulators {
		uses[simulator] = max(at, uses[simulator])
	}
	for simulator, used := range uses {
		if at-used > simulatorUseKept {
			delete(uses, simulator)
		}
	}
	return writeFile(e.simulatorsPath(), encode(uses, true))
}

// buildSimulators is the simulators the running Xcode builds may be using.
func buildSimulators(builds []build) []string {
	var used []string
	for _, b := range builds {
		if b.tool == "" {
			continue // Gradle
		}
		if named := uniqueSimulators(b.tasks); len(named) > 0 {
			used = append(used, sortedKeys(named)...)
		} else {
			used = append(used, anySimulator)
		}
	}
	return used
}

// simulatorProcesses is how long each booted simulator has been up, without those a
// process outside them names: a test run, a log being followed, a window showing it.
func (e *Env) simulatorProcesses() (uptimes map[string]float64, err error) {
	defer catch(&err)
	listing, err := e.Run(10*time.Second, "ps", "-axo", "pid=,etime=,command=")
	must(err)
	uptimes, named := map[string]float64{}, map[string]bool{}
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// In capitals: in small letters it names the simulator to simctl all the same.
		for simulator := range uniqueSimulators(strings.ToUpper(line)) {
			switch {
			case pyBase(fields[2]) == "launchd_sim":
				uptime, err := parseElapsed(fields[1])
				must(err)
				uptimes[simulator] = uptime
			case strings.Contains(fields[2], "/Devices/"+simulator+"/"):
				// An app left open in it: that is the simulator, not somebody using it.
			default:
				named[simulator] = true
			}
		}
	}
	for simulator := range named {
		delete(uptimes, simulator)
	}
	return uptimes, nil
}

// spareSimulator is the booted simulator nobody holds, waits for or has used for the
// longest, and how long that is; "" when each is in use or was until lately.
func (b *Board) spareSimulator(booted []string, uptimes, uses map[string]float64) (spare string, idle float64) {
	for _, simulator := range booted {
		uptime, known := uptimes[simulator]
		if !known || b.held(simulator) != nil || len(b.queue(simulator)) > 0 || b.awaitedByBuild(simulator) {
			continue
		}
		unused := min(b.emulatorIdle(simulator), uptime, b.now-uses[simulator], b.now-uses[anySimulator])
		if unused >= b.e.Recycle.QuietSeconds && (spare == "" || unused > idle) {
			spare, idle = simulator, unused
		}
	}
	return spare, idle
}

// simctl is the command devices.simulator_list runs, up to its `list`; nil when it has none.
func (s *Settings) simctl() []string {
	for i, word := range s.Devices.SimulatorList {
		if word == "list" && i > 0 {
			return s.Devices.SimulatorList[:i:i]
		}
	}
	return nil
}

// shedSimulator shuts down the simulator that has been idle longest; "" when there is none.
func (e *Env) shedSimulator(out io.Writer) (simulator string, err error) {
	defer catch(&err)
	booted := e.bootedSimulators()
	if len(booted) == 0 {
		return "", nil
	}
	uptimes, err := e.simulatorProcesses()
	must(err)
	idle := 0.0
	must(e.locked(func() error {
		b := e.newBoard()
		simulator, idle = b.spareSimulator(booted, uptimes, e.simulatorUses())
		b.save()
		return nil
	}))
	if simulator == "" {
		return "", nil
	}
	if _, err = e.Check(time.Minute, append(e.simctl(), "shutdown", simulator)...); err != nil {
		return "", err
	}
	must(e.logEvent("pressure-shed", F("what", "simulator"), F("worktree", simulator), F("idle_seconds", int(idle))))
	fmt.Fprintf(out, "PRESSURE: shut down simulator %s, unused for %s.\n", simulator, minutes(idle))
	return simulator, nil
}
