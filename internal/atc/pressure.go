package atc

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Pressure: the machine running short of something a probe can measure (memory, swap).
// The settings name the probes, each a command that prints a number, and the levels at
// which that number is a warning or critical. While a probe is over, the service stops
// what is idle, one thing a sweep, measuring again in between: whatever the settings'
// shed commands stop (idle build daemons), then an emulator nobody holds or waits for,
// then such a simulator, then one off the build limit. It never stops anything in use; when nothing idle is
// left it says so and leaves the rest to the user. Once every probe is back to normal
// and has stayed there for the calm period, the build limit is put back and the roster
// starts its emulators again.
//
// What a probe runs, and what a shed command stops, is the settings' business: nothing
// here knows an operating system's counters or a build tool's daemons.

// PressureProbe is one measurement: a command that prints a number.
type PressureProbe struct {
	Name string `json:"name"`
	// Command is the program and its arguments. A leading ~/ is the home folder.
	Command []string `json:"command"`
	// Pattern, if set, is a regular expression whose first group is the number in what
	// the command prints. Without it the output must be the number and nothing else.
	Pattern string `json:"pattern"`
	// Warning and Critical: the number at or over which the probe is at that level.
	Warning  *float64 `json:"warning"`
	Critical *float64 `json:"critical"`
	// Rise: a warning when the number has grown by more than this within RiseSeconds.
	Rise        float64 `json:"rise"`
	RiseSeconds float64 `json:"rise_seconds"`
	// TimeoutSeconds: how long the command may take. 0 means 10.
	TimeoutSeconds float64 `json:"timeout_seconds"`
}

// ShedStep is a command that stops idle things of some kind and prints one line for
// each thing it stopped; printing nothing means there was nothing idle to stop.
type ShedStep struct {
	Name    string   `json:"name"`
	Command []string `json:"command"`
	// TimeoutSeconds: how long the command may take. 0 means 60.
	TimeoutSeconds float64 `json:"timeout_seconds"`
	// AgainSeconds: the least time between two runs of it. 0 means 600.
	AgainSeconds float64 `json:"again_seconds"`
}

// The levels, in order.
const (
	levelNormal = iota
	levelWarning
	levelCritical
)

var levelNames = []string{"normal", "warning", "critical"}

func levelOf(name string) int {
	for level, known := range levelNames {
		if name == known {
			return level
		}
	}
	return levelNormal
}

// checkPressure refuses settings the sweep could not act on.
func checkPressure(s *Settings) error {
	p := s.Pressure
	seen := map[string]bool{}
	for i, probe := range p.Probes {
		at := fmt.Sprintf("pressure.probes[%d]", i)
		switch {
		case probe.Name == "" || len(probe.Command) == 0:
			return fmt.Errorf("%s: a probe needs a name and a command", at)
		case seen[probe.Name]:
			return fmt.Errorf("%s: %s is listed twice", at, probe.Name)
		case probe.Warning == nil && probe.Critical == nil && probe.Rise <= 0:
			return fmt.Errorf("%s (%s): needs a warning, a critical or a rise", at, probe.Name)
		case probe.Warning != nil && probe.Critical != nil && *probe.Critical < *probe.Warning:
			return fmt.Errorf("%s (%s): critical is under warning", at, probe.Name)
		case probe.Rise > 0 && probe.RiseSeconds <= 0:
			return fmt.Errorf("%s (%s): a rise needs rise_seconds", at, probe.Name)
		}
		if probe.Pattern != "" {
			pattern, err := regexp.Compile(probe.Pattern)
			if err != nil {
				return fmt.Errorf("%s (%s): pattern: %v", at, probe.Name, err)
			}
			if pattern.NumSubexp() < 1 {
				return fmt.Errorf("%s (%s): pattern needs a group around the number", at, probe.Name)
			}
		}
		seen[probe.Name] = true
	}
	for i, step := range p.Shed {
		if step.Name == "" || len(step.Command) == 0 {
			return fmt.Errorf("pressure.shed[%d]: a step needs a name and a command", i)
		}
	}
	if len(p.Probes) > 0 && p.Seconds <= 0 {
		return fmt.Errorf("pressure.seconds: must be more than 0")
	}
	if p.AnnounceSeconds < 0 {
		return fmt.Errorf("pressure.announce_seconds: must not be under 0")
	}
	if p.Simulators && s.simctl() == nil {
		return fmt.Errorf("pressure.simulators: needs a devices.simulator_list of the form <simctl> list …")
	}
	return nil
}

func (e *Env) pressurePath() string { return e.path("pressure.json") }

// pressureState is what the sweep remembers between passes (pressure.json).
// pressureEventCount is how many of the latest pressure events the dashboard lists.
const pressureEventCount = 40

type pressureState struct {
	Level string  `json:"level"`
	Why   string  `json:"why,omitempty"`   // the reading that set the level
	Since float64 `json:"since,omitempty"` // when the level left normal
	// Told: the level the other sessions were last told of; "" when they were told of none.
	Told string `json:"told,omitempty"`
	// CalmSince: when every probe came back to normal; what was changed is put back once
	// that has lasted the calm period.
	CalmSince float64 `json:"calm_since,omitempty"`
	// LoweredFrom and LoweredTo: the build limit before the first step down, and after the last.
	LoweredFrom int     `json:"lowered_from,omitempty"`
	LoweredTo   int     `json:"lowered_to,omitempty"`
	LimitAt     float64 `json:"limit_at,omitempty"` // when the limit was last lowered
	// LimitByHand: the limit was set by someone while lowered, and is left alone from then on.
	LimitByHand bool `json:"limit_by_hand,omitempty"`
	// Ran: when each shed command last ran.
	Ran       map[string]float64 `json:"ran,omitempty"`
	Actions   int                `json:"actions,omitempty"`   // things stopped or lowered since the level left normal
	Exhausted bool               `json:"exhausted,omitempty"` // the user has been told nothing idle is left
	// Samples: each rising probe's recent readings, [time, value], oldest first.
	Samples map[string][][2]float64 `json:"samples,omitempty"`
	// Failing: the probes that did not answer at the last sweep, with why.
	Failing map[string]string `json:"failing,omitempty"`
	// Readings: what each probe said at the last sweep, for the views.
	Readings []pressureReading `json:"readings,omitempty"`
	At       float64           `json:"at"`
}

// pressureReading is what one probe said at a sweep. Level is "" when it did not answer.
type pressureReading struct {
	Probe string  `json:"probe"`
	Value float64 `json:"value"`
	Level string  `json:"level,omitempty"`
	Error string  `json:"error,omitempty"`
}

func (e *Env) loadPressure() pressureState {
	var state pressureState
	if !readJSON(e.pressurePath(), &state) {
		state = pressureState{}
	}
	if state.Level == "" {
		state.Level = levelNames[levelNormal]
	}
	return state
}

// pressureHold says why nothing that adds load should be started now (the roster's
// emulators, a higher build limit): the machine is under pressure, or was until less
// than the calm period ago. "" when there is no reason.
func (e *Env) pressureHold() string {
	if len(e.Pressure.Probes) == 0 {
		return ""
	}
	state := e.loadPressure()
	switch {
	case levelOf(state.Level) > levelNormal:
		return "the machine is under pressure (" + state.Why + ")"
	case state.CalmSince > 0:
		return fmt.Sprintf("the machine was under pressure until %s ago, and ATC waits for %s of calm",
			minutes(e.Now()-state.CalmSince), minutes(e.Pressure.CalmSeconds))
	}
	return ""
}

// probeReading is what one probe said.
type probeReading struct {
	probe string
	value float64
	level int
	why   string // the reading in words
	err   error  // the probe did not answer, or not with a number
}

// measure runs one probe.
func (e *Env) measure(probe PressureProbe) (float64, error) {
	argv := make([]string, len(probe.Command))
	for i, word := range probe.Command {
		argv[i] = e.expandHome(word)
	}
	seconds := probe.TimeoutSeconds
	if seconds <= 0 {
		seconds = 10
	}
	out, err := e.Run(time.Duration(seconds*float64(time.Second)), argv...)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(out)
	if probe.Pattern != "" {
		pattern, err := regexp.Compile(probe.Pattern)
		if err != nil {
			return 0, err
		}
		found := pattern.FindStringSubmatch(out)
		if len(found) < 2 {
			return 0, fmt.Errorf("printed %q, which pattern %s does not match", clip(text), probe.Pattern)
		}
		text = found[1]
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("printed %q, which is not a number", clip(text))
	}
	return value, nil
}

// clip shortens what a command printed for a message.
func clip(text string) string {
	if len(text) > 80 {
		return text[:80] + "…"
	}
	return text
}

// judge is the level a probe's value puts it at, given its earlier readings.
func (probe PressureProbe) judge(value float64, earlier [][2]float64, now float64) (level int, why string) {
	switch {
	case probe.Critical != nil && value >= *probe.Critical:
		return levelCritical, fmt.Sprintf("%s is %g (critical at %g)", probe.Name, value, *probe.Critical)
	case probe.Warning != nil && value >= *probe.Warning:
		return levelWarning, fmt.Sprintf("%s is %g (warning at %g)", probe.Name, value, *probe.Warning)
	}
	if probe.Rise > 0 {
		for _, sample := range earlier {
			if now-sample[0] <= probe.RiseSeconds && value-sample[1] > probe.Rise {
				return levelWarning, fmt.Sprintf("%s rose %g in %s (warning over %g in %s)", probe.Name,
					value-sample[1], minutes(now-sample[0]), probe.Rise, minutes(probe.RiseSeconds))
			}
		}
	}
	return levelNormal, fmt.Sprintf("%s is %g", probe.Name, value)
}

// readProbes runs every probe and judges it, keeping the readings a rising probe needs.
func (e *Env) readProbes(state *pressureState, now float64) []probeReading {
	readings := make([]probeReading, 0, len(e.Pressure.Probes))
	for _, probe := range e.Pressure.Probes {
		value, err := e.measure(probe)
		if err != nil {
			readings = append(readings, probeReading{probe: probe.Name, err: err})
			continue
		}
		level, why := probe.judge(value, state.Samples[probe.Name], now)
		readings = append(readings, probeReading{probe: probe.Name, value: value, level: level, why: why})
		if probe.Rise <= 0 {
			continue
		}
		kept := [][2]float64{}
		for _, sample := range state.Samples[probe.Name] {
			if now-sample[0] <= probe.RiseSeconds {
				kept = append(kept, sample)
			}
		}
		if state.Samples == nil {
			state.Samples = map[string][][2]float64{}
		}
		state.Samples[probe.Name] = append(kept, [2]float64{now, value})
	}
	return readings
}

// PressureSweep measures the probes and takes at most one step: under pressure, the
// next thing that can be stopped without touching anything in use; after it, the
// putting back. A probe that does not answer is not acted on, and while one is silent
// the pressure is not called over either.
func (e *Env) PressureSweep(out io.Writer) (err error) {
	defer catch(&err)
	if len(e.Pressure.Probes) == 0 {
		return nil
	}
	now, state := e.Now(), e.loadPressure()
	worst, silent := probeReading{}, 0
	failing := map[string]string{}
	state.Readings = nil
	for _, r := range e.readProbes(&state, now) {
		if r.err != nil {
			state.Readings = append(state.Readings, pressureReading{Probe: r.probe, Error: r.err.Error()})
			silent++
			if failing[r.probe] = r.err.Error(); state.Failing[r.probe] != r.err.Error() {
				must(e.logEvent("pressure-probe-error", F("probe", r.probe), F("error", r.err.Error())))
				fmt.Fprintf(out, "PRESSURE: cannot read %s (%v); nothing is done on its account.\n", r.probe, r.err)
			}
			continue
		}
		state.Readings = append(state.Readings, pressureReading{Probe: r.probe, Value: r.value, Level: levelNames[r.level]})
		if r.level > worst.level {
			worst = r
		}
	}
	state.Failing = failing
	was := levelOf(state.Level)
	switch {
	case worst.level > levelNormal:
		if worst.level != was {
			must(e.logEvent("pressure", F("level", levelNames[worst.level]), F("probe", worst.probe), F("value", worst.value), F("why", worst.why)))
			fmt.Fprintf(out, "PRESSURE %s: %s\n", levelNames[worst.level], worst.why)
		}
		if worst.level > was {
			e.notify("The machine is under pressure: "+levelNames[worst.level], pressureText(worst.why))
		}
		if was == levelNormal {
			state.Since, state.Actions, state.Exhausted, state.Told = now, 0, false, ""
		}
		e.tell(&state, worst, pressureText(worst.why), now)
		state.Level, state.Why, state.CalmSince = levelNames[worst.level], worst.why, 0
		e.shed(&state, out, now)
	case silent > 0:
		// Nothing that answered is over, but not everything answered: no step either way.
	case was > levelNormal:
		lasted := minutes(now - state.Since)
		must(e.logEvent("pressure-ok", F("after_seconds", int(now-state.Since)), F("actions", state.Actions)))
		fmt.Fprintf(out, "PRESSURE ok: every probe is back to normal after %s.\n", lasted)
		if state.Told != "" {
			e.announce(fmt.Sprintf("ATC: all clear. The pressure is over after %s; what ATC held back returns once it has been calm for %s.",
				lasted, minutes(e.Pressure.CalmSeconds)))
		}
		state.Level, state.Why, state.CalmSince, state.Told = levelNames[levelNormal], "", now, ""
	}
	if state.CalmSince > 0 && silent == 0 && now-state.CalmSince >= e.Pressure.CalmSeconds {
		e.restoreLimit(state, out)
		state = pressureState{Level: levelNames[levelNormal], Samples: state.Samples, Readings: state.Readings}
	}
	state.At = now
	must(writeFile(e.pressurePath(), encode(state, true)))
	return nil
}

func pressureText(why string) string {
	return why + ". ATC is stopping what is idle, one thing at a time, and touches nothing in use. Start nothing heavy until the all-clear."
}

// tell announces the level to the other sessions once: critical at once, a warning when
// the pressure has lasted pressure.announce_seconds. A message every session reads costs
// more than a warning that is over in a minute or two.
func (e *Env) tell(state *pressureState, worst probeReading, text string, now float64) {
	told := levelOf(state.Told)
	switch {
	case worst.level < told:
		state.Told = levelNames[worst.level]
	case worst.level > told && (worst.level == levelCritical || now-state.Since >= e.Pressure.AnnounceSeconds):
		state.Told = levelNames[worst.level]
		e.announce("ATC: pressure " + state.Told + ": " + text)
	}
}

// shed takes the first step that has something to do: each shed command, then an idle
// emulator, then an idle simulator, then the build limit. The shed commands come first because what they stop
// (idle daemons) costs nothing to lose, and an emulator takes minutes to bring back. A step that fails is reported and the next one tried.
func (e *Env) shed(state *pressureState, out io.Writer, now float64) {
	acted := func() { state.Actions++ }
	for _, step := range e.Pressure.Shed {
		again := step.AgainSeconds
		if again <= 0 {
			again = 600
		}
		if last, ran := state.Ran[step.Name]; ran && now-last < again {
			continue
		}
		if state.Ran == nil {
			state.Ran = map[string]float64{}
		}
		state.Ran[step.Name] = now
		stopped, err := e.runShed(step)
		if err != nil {
			must(e.logEvent("pressure-shed-error", F("what", step.Name), F("error", err.Error())))
			fmt.Fprintf(out, "PRESSURE: %s failed: %v\n", step.Name, err)
			continue
		}
		if len(stopped) == 0 {
			continue
		}
		must(e.logEvent("pressure-shed", F("what", step.Name), F("stopped", len(stopped)), F("first", clip(stopped[0]))))
		for _, line := range stopped {
			fmt.Fprintf(out, "PRESSURE: %s: %s\n", step.Name, line)
		}
		acted()
		return
	}
	if e.Pressure.Emulators {
		serial, err := e.shedEmulator(out)
		if err != nil {
			must(e.logEvent("pressure-shed-error", F("what", "emulator"), F("error", err.Error())))
			fmt.Fprintf(out, "PRESSURE: could not shut down an emulator: %v\n", err)
		} else if serial != "" {
			acted()
			return
		}
	}
	if e.Pressure.Simulators {
		simulator, err := e.shedSimulator(out)
		if err != nil {
			must(e.logEvent("pressure-shed-error", F("what", "simulator"), F("error", err.Error())))
			fmt.Fprintf(out, "PRESSURE: could not shut down a simulator: %v\n", err)
		} else if simulator != "" {
			acted()
			return
		}
	}
	if e.lowerLimit(state, out, now) {
		acted()
		return
	}
	if !state.Exhausted {
		state.Exhausted = true
		must(e.logEvent("pressure-nothing-idle", F("level", state.Level), F("actions", state.Actions)))
		fmt.Fprintf(out, "PRESSURE: nothing idle is left for ATC to stop; what is running is the user's to decide.\n")
		e.notify("Still under pressure", "ATC has nothing idle left to stop. Stopping a running build or an emulator in use is your decision.")
	}
}

// shedEmulator shuts down the emulator nobody holds, waits for or has used for the
// longest, by the rule the limit on emulators uses (retire.go); "" when there is none.
func (e *Env) shedEmulator(out io.Writer) (serial string, err error) {
	defer catch(&err)
	listed, err := e.listedDevices()
	must(err)
	ready := false
	for name, state := range listed {
		ready = ready || (isSerial(name) && state == "device")
	}
	if !ready {
		return "", nil // the usual case under pressure a second time, without the process list
	}
	procs := e.emulatorProcesses()
	idle := 0.0
	must(e.locked(func() error {
		b := e.newBoard()
		serial, idle = b.spareEmulator(listed, e.loadHealth(), procs)
		b.save()
		return nil
	}))
	if serial == "" {
		return "", nil
	}
	// Logged once the emulator has been told to go, as the limit on emulators does.
	if _, err = e.Check(15*time.Second, "adb", "-s", serial, "emu", "kill"); err != nil {
		return "", err
	}
	// Left to the roster, it would be started again once the pressure had been calm, wanted
	// or not, and four of them coming back at once is what brought the pressure back.
	e.staysDown(serial, idle, "to free memory")
	must(e.logEvent("pressure-shed", F("what", "emulator"), F("worktree", serial), F("avd", procs[serial].avd), F("idle_seconds", int(idle))))
	fmt.Fprintf(out, "PRESSURE: shut down %s (%s), unused for %s.\n", serial, procs[serial].avd, minutes(idle))
	return serial, nil
}

// runShed runs one shed command and returns the lines it printed, one per thing stopped.
func (e *Env) runShed(step ShedStep) ([]string, error) {
	argv := make([]string, len(step.Command))
	for i, word := range step.Command {
		argv[i] = e.expandHome(word)
	}
	seconds := step.TimeoutSeconds
	if seconds <= 0 {
		seconds = 60
	}
	out, err := e.Check(time.Duration(seconds*float64(time.Second)), argv...)
	if err != nil {
		return nil, err
	}
	var stopped []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			stopped = append(stopped, line)
		}
	}
	return stopped, nil
}

// lowerLimit takes one off the build limit: at most pressure.limit_drop under the limit
// there was before the pressure, one step every pressure.limit_seconds, never under 1,
// and not at all once someone has set the limit by hand.
// Builds already running are not affected; fewer start.
func (e *Env) lowerLimit(state *pressureState, out io.Writer, now float64) bool {
	limit := e.buildLimit()
	if state.LoweredFrom != 0 && limit != state.LoweredTo {
		// Someone set the limit while it was lowered: theirs stands, and is not put back.
		state.LoweredFrom, state.LimitByHand = 0, true
	}
	from := state.LoweredFrom
	if from == 0 {
		from = limit
	}
	if state.LimitByHand || limit <= 1 || from-limit >= e.Pressure.LimitDrop ||
		(state.LimitAt > 0 && now-state.LimitAt < e.Pressure.LimitSeconds) {
		return false
	}
	must(e.setBuildLimit(limit - 1))
	must(e.logEvent("limit", F("value", limit-1), F("why", "pressure: "+state.Why)))
	fmt.Fprintf(out, "LIMIT lowered %d -> %d: still under pressure (%s) with nothing idle left to stop\n", limit, limit-1, state.Why)
	state.LoweredFrom, state.LoweredTo, state.LimitAt = from, limit-1, now
	return true
}

// restoreLimit puts the build limit back where it was before the pressure, unless
// someone has set it since.
func (e *Env) restoreLimit(state pressureState, out io.Writer) {
	if state.LoweredFrom == 0 {
		return
	}
	limit, calm := e.buildLimit(), minutes(e.Pressure.CalmSeconds)
	if limit != state.LoweredTo {
		fmt.Fprintf(out, "LIMIT left at %d: it was set by hand while lowered for pressure\n", limit)
		return
	}
	must(e.setBuildLimit(state.LoweredFrom))
	must(e.logEvent("limit", F("value", state.LoweredFrom), F("why", "calm for "+calm+" after pressure")))
	fmt.Fprintf(out, "LIMIT restored %d -> %d: calm for %s after pressure\n", limit, state.LoweredFrom, calm)
}

// announce tells the other sessions something, with the settings' command; best effort,
// but a command that cannot be run, or that fails, is logged.
func (e *Env) announce(text string) {
	if len(e.Announce) == 0 {
		return
	}
	argv := make([]string, 0, len(e.Announce)+1)
	for _, word := range e.Announce {
		argv = append(argv, e.expandHome(word))
	}
	if _, err := e.Check(30*time.Second, append(argv, text)...); err != nil {
		_ = e.logEvent("announce-error", F("error", err.Error()))
	}
}

// pressureWatched reports whether the service has swept the probes lately.
func (e *Env) pressureWatched(state pressureState, now float64) bool {
	return state.At > 0 && now-state.At <= 10*e.Pressure.Seconds
}

// threshold is a probe's threshold for a view: null when it has none.
func threshold(at *float64) any {
	if at == nil {
		return nil
	}
	return *at
}

// pressureBoard is the pressure as the dashboard shows it: the level and why, what each
// probe said at the service's last sweep against its thresholds, and what was stopped or
// lowered for it lately (newest first). It measures nothing itself.
func (e *Env) pressureBoard(events []record, now float64) Dict {
	state := e.loadPressure()
	said := map[string]pressureReading{}
	for _, r := range state.Readings {
		said[r.Probe] = r
	}
	probes := []Dict{}
	for _, probe := range e.Pressure.Probes {
		view := Dict{"name": probe.Name, "value": nil, "level": nil, "error": nil,
			"warning": threshold(probe.Warning), "critical": threshold(probe.Critical)}
		if r, read := said[probe.Name]; read && r.Error != "" {
			view["error"] = r.Error
		} else if read {
			view["value"], view["level"] = r.Value, r.Level
		}
		probes = append(probes, view)
	}
	recent := []any{}
	for i := len(events) - 1; i >= 0 && len(recent) < pressureEventCount; i-- {
		name, _ := events[i].d["event"].(string)
		if name == "limit" || strings.HasPrefix(name, "pressure") {
			recent = append(recent, events[i].raw)
		}
	}
	return Dict{
		"configured": len(e.Pressure.Probes) > 0,
		"watched":    e.pressureWatched(state, now),
		"level":      state.Level, "why": state.Why,
		"since": state.Since, "calm_since": state.CalmSince, "calm_s": e.Pressure.CalmSeconds,
		"lowered_from": state.LoweredFrom, "lowered_to": state.LoweredTo,
		"actions": state.Actions, "exhausted": state.Exhausted,
		"at": state.At, "probes": probes, "recent": recent,
	}
}

// PressureReport measures the probes now and prints what each says and where the
// monitor stands. It stops nothing and records nothing.
func (e *Env) PressureReport(out io.Writer) error {
	if len(e.Pressure.Probes) == 0 {
		fmt.Fprintln(out, "No probes are configured (pressure.probes in the settings), so pressure is not watched.")
		return nil
	}
	now, state := e.Now(), e.loadPressure()
	for _, r := range e.readProbes(&state, now) {
		if r.err != nil {
			fmt.Fprintf(out, "%-9s %s: no reading (%v)\n", "?", r.probe, r.err)
			continue
		}
		fmt.Fprintf(out, "%-9s %s\n", levelNames[r.level], r.why)
	}
	switch {
	case !e.pressureWatched(state, now):
		fmt.Fprintf(out, "The ATC service is not watching (is `%s serve` running?).\n", e.Command)
	case levelOf(state.Level) > levelNormal:
		fmt.Fprintf(out, "Under pressure (%s) for %s: %d thing(s) stopped or lowered so far.\n", state.Level, minutes(now-state.Since), state.Actions)
	case state.CalmSince > 0:
		fmt.Fprintf(out, "Calm for %s; what was held back returns after %s.\n", minutes(now-state.CalmSince), minutes(e.Pressure.CalmSeconds))
	}
	if state.LoweredFrom > 0 {
		fmt.Fprintf(out, "The build limit was lowered from %d to %d.\n", state.LoweredFrom, state.LoweredTo)
	}
	return nil
}
