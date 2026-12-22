package atc

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The commands the settings name in these tests. The fake machine answers a command by
// its program name from its plugins table ("!" for one that cannot be run or runs out
// of time) and records the last argument of each run in asked.
const (
	memProbe  = "mem-level"   // prints the memory level: 1 normal, 2 warning, 4 critical
	swapProbe = "swap-used"   // prints swap in use
	stopIdle  = "stop-idle"   // a shed command: prints a line for each daemon it stopped
	tellAll   = "tell-others" // the announce command
)

func over(value float64) *float64 { return &value }

// watched is a machine with the given emulators attached, each up for a day, no limit
// on them, and one probe: memory, a warning at 2 and critical at 4, reading normal.
func watched(t *testing.T, serials ...string) (*Env, *machine) {
	t.Helper()
	e, w := stable(t, serials...)
	e.Devices.MaxEmulators = 0
	e.Pressure.Probes = []PressureProbe{{Name: "memory", Command: []string{memProbe}, Warning: over(2), Critical: over(4)}}
	e.Announce = []string{tellAll}
	w.plugins = map[string]string{memProbe: "1\n", tellAll: ""}
	return e, w
}

// pressure runs one sweep and returns what it printed.
func pressure(t *testing.T, e *Env) string {
	t.Helper()
	var out strings.Builder
	if err := e.PressureSweep(&out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// shutDown is the emulators shut down so far, in order.
func shutDown(w *machine) string {
	var killed []string
	for _, command := range w.ran {
		if strings.HasSuffix(command, " emu kill") {
			killed = append(killed, strings.Fields(command)[2])
		}
	}
	return strings.Join(killed, " ")
}

// told is how many announcements starting with prefix have been made; runs is how often
// the command named was run.
func told(w *machine, prefix string) (n int) {
	for _, said := range w.asked {
		if strings.HasPrefix(said, prefix) {
			n++
		}
	}
	return n
}

func runs(w *machine, command string) (n int) {
	for _, said := range w.asked {
		if said == command {
			n++
		}
	}
	return n
}

func notified(w *machine) (n int) {
	for _, command := range w.ran {
		if strings.HasPrefix(command, "osascript ") {
			n++
		}
	}
	return n
}

func TestPressureIsNotWatchedUnlessProbesAreSet(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	e.Devices.MaxEmulators = 0
	if len(e.Pressure.Probes) != 0 || len(e.Pressure.Shed) != 0 || len(e.Announce) != 0 {
		t.Fatalf("the defaults name probes or commands: %+v %q", e.Pressure, e.Announce)
	}
	// A state file left by an earlier run that had probes holds nothing back either.
	write(t, e.pressurePath(), `{"level": "warning", "why": "memory is 2", "since": 1}`)
	before, _ := os.ReadFile(e.pressurePath())
	if out := pressure(t, e); out != "" || shutDown(w) != "" || events(t, e) != "" || len(w.ran) != 0 {
		t.Errorf("with no probes the sweep does nothing: %q %q %q %q", out, shutDown(w), events(t, e), w.ran)
	}
	if after, _ := os.ReadFile(e.pressurePath()); string(after) != string(before) {
		t.Errorf("with no probes the sweep wrote its state: %s", after)
	}
	if hold := e.pressureHold(); hold != "" {
		t.Errorf("with no probes nothing is held back: %s", hold)
	}
}

func TestNormalReadingsStopNothing(t *testing.T) {
	e, w := watched(t, emuA, emuB)
	for i := 0; i < 3; i++ {
		if out := pressure(t, e); out != "" {
			t.Errorf("a normal reading is not news: %q", out)
		}
		w.now += e.Pressure.Seconds
	}
	if shutDown(w) != "" || events(t, e) != "" || len(w.ran) != 0 || told(w, "ATC") != 0 || e.buildLimit() != e.Builds.Limit {
		t.Errorf("with every probe normal nothing is stopped, logged or said: %q %q %q %q", shutDown(w), events(t, e), w.ran, w.asked)
	}
	if hold := e.pressureHold(); hold != "" {
		t.Errorf("nothing is held back: %s", hold)
	}
}

func TestWarningShutsDownOneIdleEmulatorASweepAndNeverOneInUse(t *testing.T) {
	e, w := watched(t, emuA, emuB, emuC)
	e.Pressure.LimitDrop = 0
	use(t, e, "sess-1", emuB)
	w.now += e.Workspaces.LeaseSeconds // B's lease lapses; C was never used
	use(t, e, "sess-1", emuA)          // A is in use
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	if shutDown(w) != "" {
		t.Fatalf("idle emulators are left alone while readings are normal: %s", shutDown(w))
	}

	w.plugins[memProbe] = "2\n"
	out := pressure(t, e)
	if shutDown(w) != emuC {
		t.Fatalf("shut down %q, want only the one unused longest, %s", shutDown(w), emuC)
	}
	log := events(t, e)
	for _, want := range []string{
		`"event": "pressure", "level": "warning", "probe": "memory", "value": 2, "why": "memory is 2 (warning at 2)"`,
		`"event": "pressure-shed", "what": "emulator", "worktree": "` + emuC + `", "avd": "avd-5560", "idle_seconds": 86400`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the event log lacks %s:\n%s", want, log)
		}
	}
	if !strings.Contains(out, "PRESSURE warning: memory is 2 (warning at 2)") || !strings.Contains(out, "PRESSURE: shut down "+emuC) {
		t.Errorf("the trigger and the action are printed: %q", out)
	}
	if told(w, "ATC: pressure warning: memory is 2") != 1 || notified(w) != 1 {
		t.Errorf("the sessions and the user are told once at the start: %q %q", w.asked, w.ran)
	}

	w.now += e.Pressure.Seconds
	pressure(t, e)
	if shutDown(w) != emuC+" "+emuB {
		t.Fatalf("shut down %q, want %s then %s, one a sweep", shutDown(w), emuC, emuB)
	}
	for i := 0; i < 3; i++ {
		w.now += e.Pressure.Seconds
		out += pressure(t, e)
	}
	if shutDown(w) != emuC+" "+emuB {
		t.Fatalf("the emulator in use was shut down: %q", shutDown(w))
	}
	if strings.Count(events(t, e), `"event": "pressure-nothing-idle", "level": "warning", "actions": 2`) != 1 ||
		strings.Count(out, "nothing idle is left") != 1 || notified(w) != 2 {
		t.Errorf("that nothing idle is left is logged, printed and notified once:\n%s\n%s\n%q", events(t, e), out, w.ran)
	}
	if strings.Count(events(t, e), `"event": "pressure"`) != 1 || told(w, "ATC") != 1 {
		t.Errorf("a level that stays is news once:\n%s\n%q", events(t, e), w.asked)
	}
}

func TestCriticalIsSaidAgainAndStillStopsOnlyWhatIsIdle(t *testing.T) {
	e, w := watched(t, emuA, emuB)
	e.Pressure.LimitDrop = 0
	use(t, e, "sess-1", emuA)
	use(t, e, "sess-2", emuB)
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	w.now += e.Pressure.Seconds
	w.plugins[memProbe] = "4\n"
	out := pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure", "level": "critical", "probe": "memory", "value": 4, "why": "memory is 4 (critical at 4)"`) ||
		!strings.Contains(out, "PRESSURE critical: memory is 4") {
		t.Errorf("going critical is logged and printed:\n%s\n%q", events(t, e), out)
	}
	if told(w, "ATC: pressure warning") != 1 || told(w, "ATC: pressure critical") != 1 {
		t.Errorf("each step up is announced: %q", w.asked)
	}
	// Held is held, however long since its holder last touched it.
	w.now += e.Recycle.QuietSeconds + 60
	pressure(t, e)
	if shutDown(w) != "" || e.buildLimit() != e.Builds.Limit {
		t.Errorf("at critical, emulators in use were shut down (%q) or the limit moved (%d)", shutDown(w), e.buildLimit())
	}
	// Back down to a warning: logged, not announced as a new alarm.
	w.now += e.Pressure.Seconds
	w.plugins[memProbe] = "3\n"
	pressure(t, e)
	if strings.Count(events(t, e), `"event": "pressure", "level": "warning"`) != 2 || told(w, "ATC: pressure") != 2 {
		t.Errorf("a step down is logged and not announced:\n%s\n%q", events(t, e), w.asked)
	}
	if state := e.loadPressure(); state.Level != "warning" || state.Since != w.now-3*e.Pressure.Seconds-e.Recycle.QuietSeconds {
		t.Errorf("the pressure dates from when it began: %+v", state)
	}
}

func TestRecoveryIsLoggedAndAnnouncedAndStopsTheShedding(t *testing.T) {
	e, w := watched(t, emuA, emuB)
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	if shutDown(w) != emuA {
		t.Fatalf("shut down %q, want %s", shutDown(w), emuA)
	}
	w.now += 5 * 60
	w.plugins[memProbe] = "1\n"
	out := pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure-ok", "after_seconds": 300, "actions": 1`) ||
		!strings.Contains(out, "PRESSURE ok: every probe is back to normal after 5m") {
		t.Errorf("the recovery is logged and printed:\n%s\n%q", events(t, e), out)
	}
	if told(w, "ATC: all clear. The pressure is over after 5m") != 1 {
		t.Errorf("the all-clear is announced: %q", w.asked)
	}
	w.now += e.Pressure.Seconds
	if out := pressure(t, e); out != "" || shutDown(w) != emuA {
		t.Errorf("once normal, the other idle emulator stays up: %q %q", out, shutDown(w))
	}
	if strings.Count(events(t, e), `"event": "pressure-ok"`) != 1 || told(w, "ATC: all clear") != 1 {
		t.Errorf("the recovery is news once:\n%s", events(t, e))
	}
}

func TestStepsAreTakenInOrderOneASweep(t *testing.T) {
	e, w := watched(t, emuA)
	e.Pressure.Shed = []ShedStep{{Name: "idle build daemons", Command: []string{"~/bin/" + stopIdle, "--idle"}}}
	stop := e.Home + "/bin/" + stopIdle
	w.plugins[stop] = "stopped daemon 4711 (12 GB)\nstopped daemon 4712 (9 GB)\n"
	w.plugins[memProbe] = "2\n"

	out := pressure(t, e)
	if shutDown(w) != "" || runs(w, "--idle") != 1 || e.buildLimit() != 4 {
		t.Fatalf("first the shed command alone: shut down %q, shed command run %d time(s), limit %d", shutDown(w), runs(w, "--idle"), e.buildLimit())
	}
	if !strings.Contains(events(t, e), `"event": "pressure-shed", "what": "idle build daemons", "stopped": 2, "first": "stopped daemon 4711 (12 GB)"`) ||
		!strings.Contains(out, "PRESSURE: idle build daemons: stopped daemon 4712 (9 GB)") {
		t.Errorf("what the shed command stopped is logged and printed:\n%s\n%q", events(t, e), out)
	}
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if shutDown(w) != emuA || runs(w, "--idle") != 1 || e.buildLimit() != 4 {
		t.Fatalf("then the idle emulator alone: shut down %q, shed command run %d time(s), limit %d", shutDown(w), runs(w, "--idle"), e.buildLimit())
	}
	w.now += e.Pressure.Seconds
	out = pressure(t, e)
	if runs(w, "--idle") != 1 {
		t.Errorf("the shed command was run again %s after its last run", minutes(e.Pressure.Seconds))
	}
	if e.buildLimit() != 3 || !strings.Contains(out, "LIMIT lowered 4 -> 3") ||
		!strings.Contains(events(t, e), `"event": "limit", "value": 3, "why": "pressure: memory is 2 (warning at 2)"`) {
		t.Fatalf("then the build limit, by one: %d %q\n%s", e.buildLimit(), out, events(t, e))
	}
	w.now += e.Pressure.Seconds
	out = pressure(t, e)
	if e.buildLimit() != 3 || !strings.Contains(out, "nothing idle is left") {
		t.Errorf("then nothing more, and it says so: limit %d %q", e.buildLimit(), out)
	}
	if got := e.loadPressure().Actions; got != 3 {
		t.Errorf("counted %d actions, want 3", got)
	}
	// Once its interval is over the shed command is tried again.
	w.now += 600
	pressure(t, e)
	if runs(w, "--idle") != 2 {
		t.Errorf("the shed command was run %d time(s) in all, want 2", runs(w, "--idle"))
	}
}

func TestShedCommandWithNothingToStopOrThatFailsGivesWayToTheNextStep(t *testing.T) {
	e, w := watched(t)
	e.Pressure.Shed = []ShedStep{{Name: "first", Command: []string{stopIdle}}, {Name: "second", Command: []string{"stop-more"}}}
	w.plugins[stopIdle], w.plugins["stop-more"] = "  \n", "stopped one\n"
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	if runs(w, stopIdle) != 1 || runs(w, "stop-more") != 1 || e.buildLimit() != 4 {
		t.Fatalf("a step with nothing to stop passes to the next, which is the sweep's one action: %q, limit %d", w.asked, e.buildLimit())
	}
	if log := events(t, e); strings.Contains(log, `"what": "first"`) || !strings.Contains(log, `"what": "second", "stopped": 1`) {
		t.Errorf("only the step that stopped something is logged:\n%s", log)
	}

	e, w = watched(t)
	e.Pressure.Shed = []ShedStep{{Name: "first", Command: []string{stopIdle}}}
	w.plugins[stopIdle], w.plugins[memProbe] = "!", "2\n"
	out := pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure-shed-error", "what": "first", "error": "stop-idle did not answer within 10s"`) ||
		!strings.Contains(out, "PRESSURE: first failed") {
		t.Errorf("a shed command that fails is logged and printed:\n%s\n%q", events(t, e), out)
	}
	if e.buildLimit() != 3 {
		t.Errorf("after a failed step the next is taken: limit %d, want 3", e.buildLimit())
	}
}

func TestEmulatorStepThatFailsGivesWayToTheNextStep(t *testing.T) {
	e, w := watched(t, emuA)
	w.plugins[memProbe] = "2\n"
	w.slow = true // the process list does not answer
	out := pressure(t, e)
	if shutDown(w) != "" || !strings.Contains(events(t, e), `"event": "pressure-shed-error", "what": "emulator"`) ||
		!strings.Contains(out, "could not shut down an emulator") {
		t.Errorf("an emulator that cannot be judged is not shut down, and that is logged: %q\n%s\n%q", shutDown(w), events(t, e), out)
	}
	if e.buildLimit() != 3 {
		t.Errorf("after a failed step the next is taken: limit %d, want 3", e.buildLimit())
	}

	// Turned off, the emulators are not looked at at all.
	e, w = watched(t, emuA)
	e.Pressure.Emulators = false
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	if shutDown(w) != "" || e.buildLimit() != 3 {
		t.Errorf("with pressure.emulators off: shut down %q, limit %d, want none and 3", shutDown(w), e.buildLimit())
	}
}

func TestProbeThatDoesNotAnswerIsNotActedOn(t *testing.T) {
	for name, answer := range map[string]string{"cannot be run or runs out of time": "!", "prints no number": "n/a\n", "prints nothing": ""} {
		t.Run(name, func(t *testing.T) {
			e, w := watched(t, emuA)
			w.plugins[memProbe] = answer
			out := pressure(t, e)
			w.now += e.Pressure.Seconds
			out += pressure(t, e)
			if shutDown(w) != "" || e.buildLimit() != 4 || told(w, "ATC") != 0 {
				t.Errorf("acted on a probe with no reading: shut down %q, limit %d, said %q", shutDown(w), e.buildLimit(), w.asked)
			}
			if strings.Count(events(t, e), `"event": "pressure-probe-error", "probe": "memory"`) != 1 || strings.Count(out, "PRESSURE: cannot read memory") != 1 {
				t.Errorf("the silent probe is logged and printed once:\n%s\n%q", events(t, e), out)
			}
			if strings.Contains(events(t, e), `"event": "pressure"`+",") {
				t.Errorf("no level was read, yet one is logged:\n%s", events(t, e))
			}
			// It answers again and then fails again: that is a new failure.
			w.plugins[memProbe] = "1\n"
			pressure(t, e)
			w.plugins[memProbe] = answer
			pressure(t, e)
			if strings.Count(events(t, e), `"event": "pressure-probe-error"`) != 2 {
				t.Errorf("a probe that fails again after answering is logged again:\n%s", events(t, e))
			}
		})
	}
}

func TestSilentProbeNeitherEndsThePressureNorHidesAnother(t *testing.T) {
	e, w := watched(t, emuA, emuB)
	e.Pressure.LimitDrop = 0
	e.Pressure.Probes = append(e.Pressure.Probes, PressureProbe{Name: "swap", Command: []string{swapProbe}, Warning: over(100)})
	w.plugins[memProbe], w.plugins[swapProbe] = "!", "150\n"
	pressure(t, e)
	if shutDown(w) != emuA || !strings.Contains(events(t, e), `"event": "pressure", "level": "warning", "probe": "swap"`) {
		t.Fatalf("the probe that answered over its level is acted on: %q\n%s", shutDown(w), events(t, e))
	}
	// Swap is back to normal but memory still does not answer: not over, and nothing more stopped.
	w.now += e.Pressure.Seconds
	w.plugins[swapProbe] = "50\n"
	pressure(t, e)
	if strings.Contains(events(t, e), "pressure-ok") || e.loadPressure().Level != "warning" || e.pressureHold() == "" {
		t.Errorf("the pressure was called over with a probe silent:\n%s", events(t, e))
	}
	if shutDown(w) != emuA {
		t.Errorf("with nothing known to be over, more was shut down: %q", shutDown(w))
	}
	w.now += e.Pressure.Seconds
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	if !strings.Contains(events(t, e), "pressure-ok") {
		t.Errorf("with every probe answering normal it is over:\n%s", events(t, e))
	}
	// Calm is not counted while a probe is silent either.
	w.plugins[memProbe] = "!"
	w.now += e.Pressure.CalmSeconds
	pressure(t, e)
	if e.pressureHold() == "" {
		t.Error("the calm period ended on a sweep with a probe silent")
	}
}

func TestLoweredLimitIsPutBackAfterTheCalmPeriod(t *testing.T) {
	e, w := watched(t)
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	if e.buildLimit() != 3 {
		t.Fatalf("limit %d, want it lowered to 3", e.buildLimit())
	}
	w.now += e.Pressure.Seconds
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	w.now += e.Pressure.CalmSeconds - 1
	out := pressure(t, e)
	if e.buildLimit() != 3 || out != "" || !strings.Contains(e.pressureHold(), "waits for 30m of calm") {
		t.Fatalf("before the calm period is over the limit stays lowered and held: %d %q %q", e.buildLimit(), out, e.pressureHold())
	}
	w.now += 1
	out = pressure(t, e)
	if e.buildLimit() != 4 || !strings.Contains(out, "LIMIT restored 3 -> 4: calm for 30m after pressure") ||
		!strings.Contains(events(t, e), `"event": "limit", "value": 4, "why": "calm for 30m after pressure"`) {
		t.Fatalf("after the calm period the limit is put back: %d %q\n%s", e.buildLimit(), out, events(t, e))
	}
	if hold := e.pressureHold(); hold != "" {
		t.Errorf("after the calm period nothing is held back: %s", hold)
	}
	w.now += e.Pressure.Seconds
	if out := pressure(t, e); out != "" || strings.Count(events(t, e), `"event": "limit"`) != 2 {
		t.Errorf("the limit is put back once: %q\n%s", out, events(t, e))
	}
}

func TestPressureThatReturnsRestartsTheCalmPeriodAndKeepsTheOriginalLimit(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 2
	level := func(value string, after float64) {
		t.Helper()
		w.now += after
		w.plugins[memProbe] = value
		pressure(t, e)
	}
	level("2\n", 0)  // 4 -> 3
	level("1\n", 60) // over
	if e.buildLimit() != 3 {
		t.Fatalf("limit %d, want it still lowered within the calm period", e.buildLimit())
	}
	level("2\n", e.Pressure.CalmSeconds-60) // back just before the calm period ended: 3 -> 2
	if e.buildLimit() != 2 {
		t.Fatalf("limit %d: pressure that returns takes the next step, want 2", e.buildLimit())
	}
	if told(w, "ATC: pressure warning") != 2 {
		t.Errorf("pressure that returns is announced again: %q", w.asked)
	}
	level("2\n", 120) // still on when the first calm period would have ended
	if e.buildLimit() != 2 {
		t.Fatalf("limit %d: put back under pressure, a calm period after the pressure first ended", e.buildLimit())
	}
	level("1\n", 60)
	level("1\n", e.Pressure.CalmSeconds-60)
	if e.buildLimit() != 2 {
		t.Fatalf("limit %d: put back before a full calm period since the pressure returned", e.buildLimit())
	}
	level("1\n", 60)
	if e.buildLimit() != 4 {
		t.Errorf("limit %d, want it back at 4, where it was before the first step", e.buildLimit())
	}
}

func TestLimitIsLoweredSlowlyAndOnlySoFar(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 2
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	w.now += e.Pressure.LimitSeconds - 1
	pressure(t, e)
	if e.buildLimit() != 3 {
		t.Fatalf("limit %d, want one step in %s", e.buildLimit(), minutes(e.Pressure.LimitSeconds))
	}
	w.now += 1
	pressure(t, e)
	if e.buildLimit() != 2 {
		t.Fatalf("limit %d, want the second step once the interval is over", e.buildLimit())
	}
	w.now += e.Pressure.LimitSeconds
	pressure(t, e)
	if e.buildLimit() != 2 {
		t.Errorf("limit %d: lowered more than limit_drop (2) under where it was", e.buildLimit())
	}

	e, w = watched(t)
	e.Pressure.LimitDrop = 0
	w.plugins[memProbe] = "4\n"
	if pressure(t, e); e.buildLimit() != 4 || strings.Contains(events(t, e), `"event": "limit"`) {
		t.Errorf("with limit_drop 0 the limit is never lowered: %d", e.buildLimit())
	}

	e, w = watched(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	w.plugins[memProbe] = "4\n"
	pressure(t, e)
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	w.now += e.Pressure.CalmSeconds
	if out := pressure(t, e); e.buildLimit() != 1 || strings.Contains(events(t, e), `"event": "limit"`) || out != "" {
		t.Errorf("a limit of 1 is not lowered, and so not put back: %d %q\n%s", e.buildLimit(), out, events(t, e))
	}
}

func TestLimitSetByHandWhileLoweredIsLeftAlone(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 3
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	if err := e.setBuildLimit(6); err != nil {
		t.Fatal(err)
	}
	w.now += e.Pressure.LimitSeconds
	pressure(t, e)
	if e.buildLimit() != 6 {
		t.Fatalf("limit %d: a limit set by hand under pressure was lowered", e.buildLimit())
	}
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	w.now += e.Pressure.CalmSeconds
	pressure(t, e)
	if e.buildLimit() != 6 || strings.Count(events(t, e), `"event": "limit"`) != 1 {
		t.Errorf("limit %d: a limit set by hand was replaced when the pressure ended\n%s", e.buildLimit(), events(t, e))
	}

	// Set by hand after the pressure ended, within the calm period: left too, and said.
	e, w = watched(t)
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	if err := e.setBuildLimit(2); err != nil {
		t.Fatal(err)
	}
	w.now += e.Pressure.CalmSeconds
	if out := pressure(t, e); e.buildLimit() != 2 || !strings.Contains(out, "LIMIT left at 2") {
		t.Errorf("limit %d: a limit set by hand in the calm period was replaced: %q", e.buildLimit(), out)
	}
}

func TestRiseWithinItsWindowIsAWarning(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 0
	e.Pressure.Probes = []PressureProbe{{Name: "swap", Command: []string{swapProbe}, Rise: 4, RiseSeconds: 600}}
	read := func(value string, after float64) string {
		t.Helper()
		w.now += after
		w.plugins[swapProbe] = value
		pressure(t, e)
		return e.loadPressure().Level
	}
	if level := read("10\n", 0); level != "normal" {
		t.Fatalf("a first reading has nothing to have risen from: %s", level)
	}
	if level := read("14\n", 300); level != "normal" {
		t.Fatalf("a rise of exactly the amount is not over it: %s", level)
	}
	if level := read("14.5\n", 300); level != "warning" {
		t.Fatalf("4.5 in ten minutes is over 4: %s", level)
	}
	if !strings.Contains(events(t, e), `"why": "swap rose 4.5 in 10m (warning over 4 in 10m)"`) {
		t.Errorf("the rise is not in the event log:\n%s", events(t, e))
	}
	// The same value later: the low reading is outside the window, and it is over.
	if level := read("14.5\n", 1); level != "normal" {
		t.Errorf("a rise older than the window still counts: %s", level)
	}
	if got := len(e.loadPressure().Samples["swap"]); got != 3 {
		t.Errorf("%d readings kept, want the 3 within the window", got)
	}
}

func TestProbeReadsItsNumberThroughAPattern(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 0
	e.Pressure.Probes = []PressureProbe{{Name: "swap", Command: []string{swapProbe}, Pattern: `used = ([0-9.]+)M`, Warning: over(7000)}}
	w.plugins[swapProbe] = "total = 9216.00M  used = 7930.25M  free = 1285.75M  (encrypted)\n"
	pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure", "level": "warning", "probe": "swap", "value": 7930.25`) {
		t.Errorf("the number the pattern picks out is the reading:\n%s", events(t, e))
	}
	w.plugins[swapProbe] = "swap is off\n"
	pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure-probe-error", "probe": "swap", "error": "printed \"swap is off\", which pattern`) {
		t.Errorf("output the pattern does not match is a failed probe:\n%s", events(t, e))
	}
}

func TestRosterStartsNothingUnderPressureOrBeforeTheCalmPeriodIsOver(t *testing.T) {
	e, w := rosterFixture(t)
	e.Pressure.Probes = []PressureProbe{{Name: "memory", Command: []string{memProbe}, Warning: over(2)}}
	w.plugins = map[string]string{memProbe: "2\n"}
	pressure(t, e)
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+60)
	if len(w.started) != 0 {
		t.Fatalf("started %q under pressure", w.started)
	}
	if text := e.rosterText(rosterA, e.loadRoster()[rosterA], w.now); !strings.Contains(text, "under pressure, so ATC starts it once that has been over for 30m") {
		t.Errorf("the board does not say why it is down: %s", text)
	}
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	sweeps(t, e, w, e.Pressure.CalmSeconds-60)
	pressure(t, e)
	if len(w.started) != 0 {
		t.Fatalf("started %q before the calm period was over", w.started)
	}
	w.now += 60
	pressure(t, e)
	sweeps(t, e, w, 0)
	if got := startedSerials(w); got != "5556" {
		t.Errorf("started %q once the calm period was over, want 5556", got)
	}
}

func TestTunerDoesNotRaiseTheLimitUnderPressure(t *testing.T) {
	e, w := watched(t)
	e.Pressure.LimitDrop = 0
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	const build = "./gradlew assembleDebug"
	bash(t, e, "sess-1", build, alpha)
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	if reason := bash(t, e, "sess-2", build, beta); reason == "" {
		t.Fatal("the second build should be queued")
	}
	w.idle = 90
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	tuner := &Tuner{e: e}
	var out strings.Builder
	window := func() {
		t.Helper()
		for i := 0; i < e.Tuner.Window; i++ {
			if err := tuner.Step(&out); err != nil {
				t.Fatal(err)
			}
		}
	}
	window()
	window()
	if e.buildLimit() != 1 || strings.Count(out.String(), "LIMIT holding at 1: the machine is under pressure (memory is 2 (warning at 2))") != 1 {
		t.Fatalf("under pressure the limit is not raised, and that is said once: %d %q", e.buildLimit(), out.String())
	}
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	window()
	if e.buildLimit() != 1 {
		t.Fatalf("the limit was raised within the calm period: %d", e.buildLimit())
	}
	w.now += e.Pressure.CalmSeconds
	pressure(t, e)
	window()
	if e.buildLimit() != 2 {
		t.Errorf("once it has been calm the tuner carries on: limit %d, want 2", e.buildLimit())
	}
}

func TestPressureReportMeasuresAndStopsNothing(t *testing.T) {
	e, w := watched(t, emuA)
	e.Pressure.Probes = append(e.Pressure.Probes, PressureProbe{Name: "swap", Command: []string{swapProbe}, Warning: over(100)})
	w.plugins[memProbe], w.plugins[swapProbe] = "4\n", "!"
	var out strings.Builder
	if err := e.PressureReport(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"critical  memory is 4 (critical at 4)", "swap: no reading (swap-used did not answer within 10s)", "The ATC service is not watching"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
	if _, err := os.Stat(e.pressurePath()); err == nil || shutDown(w) != "" || events(t, e) != "" {
		t.Errorf("the report stopped or recorded something: %q %q", shutDown(w), events(t, e))
	}
	pressure(t, e)
	out.Reset()
	if err := e.PressureReport(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Under pressure (critical) for 0m: 1 thing(s) stopped or lowered so far.") {
		t.Errorf("the report does not say where the monitor stands:\n%s", out.String())
	}
}

func TestPressureSettingsAreReadAndChecked(t *testing.T) {
	load := func(settings string) (*Env, error) {
		home := t.TempDir()
		path := filepath.Join(home, "atc.json")
		write(t, path, settings)
		t.Setenv("ATC_DIR", home)
		t.Setenv("ATC_CONFIG", path)
		return NewEnv(&machine{home: home})
	}
	e, err := load(`{"pressure": {"seconds": 30, "emulators": false, "limit_drop": 2, "limit_seconds": 300, "calm_seconds": 900,
		"probes": [{"name": "memory", "command": ["sysctl", "-n", "kern.memorystatus_vm_pressure_level"], "warning": 2, "critical": 4, "timeout_seconds": 5},
		           {"name": "swap", "command": ["sysctl", "-n", "vm.swapusage"], "pattern": "used = ([0-9.]+)M", "rise": 4096, "rise_seconds": 600}],
		"shed": [{"name": "idle build daemons", "command": ["~/bin/stop-idle"], "timeout_seconds": 90, "again_seconds": 300}]},
		"announce": ["bus", "send", "all"], "disk": {"warn_gb": 100, "fall_gb": 30, "fall_seconds": 1800}}`)
	if err != nil {
		t.Fatal(err)
	}
	p := e.Pressure
	if p.Seconds != 30 || p.Emulators || p.LimitDrop != 2 || p.LimitSeconds != 300 || p.CalmSeconds != 900 || len(p.Probes) != 2 ||
		*p.Probes[0].Warning != 2 || *p.Probes[0].Critical != 4 || p.Probes[0].TimeoutSeconds != 5 || p.Probes[1].Warning != nil ||
		p.Probes[1].Rise != 4096 || p.Probes[1].RiseSeconds != 600 || p.Probes[1].Pattern == "" ||
		len(p.Shed) != 1 || p.Shed[0].TimeoutSeconds != 90 || p.Shed[0].AgainSeconds != 300 || strings.Join(e.Announce, " ") != "bus send all" ||
		e.Disk.WarnGB != 100 || e.Disk.FallGB != 30 || e.Disk.FallSeconds != 1800 {
		t.Errorf("the settings were not read as written: %+v %+v", p, e.Disk)
	}
	if e, err = load(`{}`); err != nil || e.Pressure.Seconds != 60 || !e.Pressure.Emulators || e.Pressure.LimitDrop != 1 ||
		e.Pressure.LimitSeconds != 600 || e.Pressure.CalmSeconds != 1800 || e.Disk.WarnGB != 0 || e.Disk.FallGB != 0 || e.Disk.FallSeconds != 3600 {
		t.Errorf("the defaults are not the documented ones: %+v %v", e.Pressure, err)
	}
	for why, settings := range map[string]string{
		"a probe needs a name and a command":      `{"pressure": {"probes": [{"name": "memory", "warning": 2}]}}`,
		"is listed twice":                         `{"pressure": {"probes": [{"name": "m", "command": ["a"], "warning": 2}, {"name": "m", "command": ["b"], "warning": 2}]}}`,
		"needs a warning, a critical or a rise":   `{"pressure": {"probes": [{"name": "m", "command": ["a"]}]}}`,
		"critical is under warning":               `{"pressure": {"probes": [{"name": "m", "command": ["a"], "warning": 4, "critical": 2}]}}`,
		"a rise needs rise_seconds":               `{"pressure": {"probes": [{"name": "m", "command": ["a"], "rise": 4}]}}`,
		"pattern needs a group around the number": `{"pressure": {"probes": [{"name": "m", "command": ["a"], "warning": 2, "pattern": "used = [0-9]+"}]}}`,
		"pattern: error parsing regexp":           `{"pressure": {"probes": [{"name": "m", "command": ["a"], "warning": 2, "pattern": "used = ([0-9]+"}]}}`,
		"a step needs a name and a command":       `{"pressure": {"shed": [{"name": "daemons"}]}}`,
		"pressure.seconds":                        `{"pressure": {"seconds": 0, "probes": [{"name": "m", "command": ["a"], "warning": 2}]}}`,
		"unknown field":                           `{"pressure": {"probes": [{"name": "m", "command": ["a"], "warn": 2}]}}`,
	} {
		if _, err := load(settings); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: want an error saying %q, got %v", settings, why, err)
		}
	}
}

func TestDiskWarningsComeBeforeTheHoldAndAreSaidOnce(t *testing.T) {
	e, w := fixture(t)
	e.Announce = []string{tellAll}
	w.plugins = map[string]string{tellAll: ""}
	var out strings.Builder
	check := func(freeGB uint64, after float64) {
		t.Helper()
		w.now += after
		w.free = freeGB << 30
		if err := e.DiskCheck(&out); err != nil {
			t.Fatal(err)
		}
	}
	// Off by default: 90 GB free and a fall of 410 GB in ten minutes are not news.
	check(500, 0)
	check(90, 600)
	if out.Len() != 0 || events(t, e) != "" || len(w.ran) != 0 || len(w.asked) != 0 {
		t.Fatalf("with no warning set, a disk over the hold is not news: %q %q", out.String(), events(t, e))
	}

	e, w = fixture(t)
	e.Announce = []string{tellAll}
	w.plugins = map[string]string{tellAll: ""}
	e.Disk.WarnGB = 100
	out.Reset()
	check(100, 0) // exactly the amount is still enough
	w.noDisk = true
	check(100, 60) // and a disk that cannot be read is not a low one
	w.noDisk = false
	if out.Len() != 0 || events(t, e) != "" {
		t.Fatalf("at the warning amount, or with the disk unread, there is no warning yet: %q", out.String())
	}
	check(99, 60)
	check(98, 60)
	if strings.Count(events(t, e), `"event": "disk-low", "free_gb": 99.0, "warn_gb": 100`) != 1 || strings.Count(out.String(), "DISK low") != 1 ||
		notified(w) != 1 || told(w, "ATC: 99.0 GB of disk is free") != 1 {
		t.Errorf("going low is logged, printed, notified and announced once:\n%s\n%s\n%q %q", events(t, e), out.String(), w.ran, w.asked)
	}
	if reason := bash(t, e, "sess-1", "./gradlew assembleDebug", worktree(e, "alpha")); reason != "" {
		t.Errorf("a warning holds no build: %s", reason)
	}
	// A disk that cannot be read is neither low again nor low no longer.
	w.noDisk = true
	check(150, 60)
	if strings.Contains(events(t, e), "disk-low-ok") || strings.Count(events(t, e), `"event": "disk-low"`) != 1 {
		t.Fatalf("a disk that could not be read changed what was said:\n%s", events(t, e))
	}
	w.noDisk = false
	check(98, 60)
	if strings.Count(events(t, e), `"event": "disk-low"`) != 1 {
		t.Fatalf("after a failed reading, the same low disk was news again:\n%s", events(t, e))
	}
	check(150, 60)
	check(150, 60)
	if strings.Count(events(t, e), `"event": "disk-low-ok", "free_gb": 150.0`) != 1 || strings.Count(out.String(), "DISK no longer low") != 1 {
		t.Errorf("recovering is logged and printed once:\n%s\n%s", events(t, e), out.String())
	}
	check(99, 60)
	if strings.Count(events(t, e), `"event": "disk-low"`+",") != 2 {
		t.Errorf("going low again is news again:\n%s", events(t, e))
	}
}

func TestDiskFallingFastIsSaidOnce(t *testing.T) {
	e, w := fixture(t)
	e.Disk.FallGB = 30
	var out strings.Builder
	check := func(freeGB uint64, after float64) {
		t.Helper()
		w.now += after
		w.free = freeGB << 30
		if err := e.DiskCheck(&out); err != nil {
			t.Fatal(err)
		}
	}
	check(500, 0)
	check(480, 1800)
	check(470, 900) // 30 down in 45 minutes: exactly the amount is not over it
	if out.Len() != 0 || events(t, e) != "" {
		t.Fatalf("a fall of no more than the amount is not news: %q", out.String())
	}
	check(465, 600) // 35 down in 55 minutes
	check(464, 60)
	if strings.Count(events(t, e), `"event": "disk-falling", "free_gb": 465.0, "fell_gb": 35.0, "seconds": 3600`) != 1 ||
		strings.Count(out.String(), "DISK falling: Free disk space has fallen 35.0 GB in the last 60m, to 465.0 GB.") != 1 || notified(w) != 1 {
		t.Errorf("a fast fall is logged, printed and notified once:\n%s\n%s\n%q", events(t, e), out.String(), w.ran)
	}
	// An hour on with no further fall the alarm is set again, and a new fall is new.
	check(464, 3700)
	check(430, 300)
	if strings.Count(events(t, e), `"event": "disk-falling"`) != 2 {
		t.Errorf("a second fast fall after the first was over is news again:\n%s", events(t, e))
	}
}

func TestEmulatorThatCouldNotBeShutDownIsNotLoggedAsShed(t *testing.T) {
	e, w := watched(t, emuA)
	w.plugins[memProbe] = "2\n"
	w.deaf = true
	out := pressure(t, e)
	log := events(t, e)
	if strings.Contains(log, `"event": "pressure-shed"`) || strings.Contains(out, "PRESSURE: shut down") {
		t.Fatalf("an emulator that was not shut down is logged as shed:\n%s\n%q", log, out)
	}
	if !strings.Contains(log, `"event": "pressure-shed-error", "what": "emulator"`) || e.buildLimit() != 3 {
		t.Errorf("the failure is logged and the next step taken: limit %d, want 3\n%s", e.buildLimit(), log)
	}
	// Once it answers, it is shut down and logged.
	w.deaf = false
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if shutDown(w) != emuA || !strings.Contains(events(t, e), `"event": "pressure-shed", "what": "emulator", "worktree": "`+emuA+`"`) {
		t.Errorf("shut down %q, want %s, and logged:\n%s", shutDown(w), emuA, events(t, e))
	}
}

func TestShedOrAnnounceCommandThatExitsNonZeroIsLoggedAsFailed(t *testing.T) {
	e, w := watched(t)
	e.Pressure.Shed = []ShedStep{{Name: "first", Command: []string{stopIdle}}}
	w.plugins[stopIdle], w.plugins[memProbe] = "stopped one\n", "2\n"
	w.exits = map[string]int{stopIdle: 2, tellAll: 1}
	out := pressure(t, e)
	log := events(t, e)
	if strings.Contains(log, `"event": "pressure-shed",`) || !strings.Contains(log, `"event": "pressure-shed-error", "what": "first"`) {
		t.Errorf("a shed command that failed counts as having stopped something:\n%s\n%q", log, out)
	}
	if e.buildLimit() != 3 {
		t.Errorf("after a failed shed command the next step is taken: limit %d, want 3", e.buildLimit())
	}
	if !strings.Contains(log, `"event": "announce-error"`) {
		t.Errorf("an announce command that failed is not logged:\n%s", log)
	}
}

// Shut down for pressure, every roster emulator used to be started again once it had
// been calm, wanted or not, and their coming back together brought the pressure back.
func TestEmulatorsShutDownForPressureComeBackOnlyAsWanted(t *testing.T) {
	e, w := idling(t)
	e.Devices.IdleSeconds = 0
	e.Pressure.Probes = []PressureProbe{{Name: "memory", Command: []string{memProbe}, Warning: over(2)}}
	e.Pressure.Emulators = true
	w.plugins = map[string]string{memProbe: "2\n"}
	w.now += 2 * e.Recycle.QuietSeconds
	pressure(t, e)
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if got := shutDown(w); got != rosterA+" "+rosterB && got != rosterB+" "+rosterA {
		t.Fatalf("shut down %q, want both roster emulators", got)
	}
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	w.now += e.Pressure.CalmSeconds + 60
	pressure(t, e)
	// Long enough for the roster to have started both, one after the other.
	for i := 0; i < 40; i++ {
		rosterSweep(t, e)
		for _, argv := range w.started { // what was started comes up
			if serial := "emulator-" + argv[len(argv)-1]; !contains(w.devices, serial) {
				attach(w, serial, "00:30")
			}
		}
		w.now += rosterSweepSeconds
	}
	if len(w.started) != 1 {
		t.Fatalf("started %q once it was calm, want one emulator for whoever comes next and the other left down", startedSerials(w))
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// Whether an emulator is wanted is judged once one may be started, not under pressure:
// woken then it was only held back, and started later though another had come free.
func TestNoEmulatorIsWokenUnderPressureOrBeforeTheCalmPeriodIsOver(t *testing.T) {
	e, w := idling(t)
	e.Devices.IdleSeconds = 0
	e.Pressure.Probes = []PressureProbe{{Name: "memory", Command: []string{memProbe}, Warning: over(2)}}
	e.Pressure.Emulators = true
	w.plugins = map[string]string{memProbe: "2\n"}
	w.now += 2 * e.Recycle.QuietSeconds
	pressure(t, e)
	w.now += e.Pressure.Seconds
	pressure(t, e)
	const woken = `"event": "roster-woken"`
	rosterSweep(t, e)
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	rosterSweep(t, e)
	if log := events(t, e); strings.Contains(log, woken) {
		t.Fatalf("an emulator is woken while none may be started:\n%s", log)
	}
	// One comes free before the calm period is over: no other is wanted.
	attach(w, rosterA, "00:30")
	w.now += e.Pressure.CalmSeconds + 60
	pressure(t, e)
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+120)
	if log := events(t, e); strings.Contains(log, woken) || len(w.started) != 0 {
		t.Fatalf("an emulator is started though one is free: %q\n%s", startedSerials(w), log)
	}
}

// The emulator woken for whoever comes next may not start; then another is woken.
func TestAnotherEmulatorIsWokenWhenTheFirstDoesNotStart(t *testing.T) {
	e, w := idling(t)
	e.staysDown(rosterA, 7200, "")
	e.staysDown(rosterB, 7200, "")
	w.devices = nil
	w.startErr = errors.New("no such avd")
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+600)
	log := events(t, e)
	for _, serial := range []string{rosterA, rosterB} {
		if !strings.Contains(log, `"event": "roster-woken", "worktree": "`+serial+`"`) {
			t.Errorf("%s was not woken though nothing had started:\n%s", serial, log)
		}
	}
}

// Shut down for memory after 25 minutes unused, it was said to have gone unused for the
// two hours that devices.idle_seconds allows.
func TestTheBoardSaysWhyAnEmulatorShutDownForPressureIsDown(t *testing.T) {
	e, w := idling(t)
	e.Pressure.Probes = []PressureProbe{{Name: "memory", Command: []string{memProbe}, Warning: over(2)}}
	w.plugins = map[string]string{memProbe: "2\n"}
	use(t, e, "sess-2", rosterB)
	use(t, e, "sess-1", rosterA)
	release(t, e, rosterA)
	w.now += 25 * 60
	pressure(t, e)
	if shutDown(w) != rosterA {
		t.Fatalf("shut down %q, want %s", shutDown(w), rosterA)
	}
	want := "DOWN; shut down to free memory after going unused for 25m."
	for _, step := range []string{"at once", "after a recycler pass"} {
		sweeps(t, e, w, 60)
		if text := e.rosterText(rosterA, e.loadRoster()[rosterA], w.now); !strings.HasPrefix(text, want) {
			t.Errorf("%s: %q, want %q", step, text, want)
		}
		if err := e.RecycleSweep(io.Discard, false); err != nil {
			t.Fatal(err)
		}
	}
}
