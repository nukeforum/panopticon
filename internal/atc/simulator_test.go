package atc

import (
	"strings"
	"testing"
)

// simulators is a machine under pressure with the given simulators booted for a day, no
// emulators, and the shutting down of idle simulators turned on.
func simulators(t *testing.T, booted ...string) (*Env, *machine) {
	t.Helper()
	e, w := watched(t)
	e.Pressure.Simulators, e.Pressure.LimitDrop = true, 0
	w.sims = booted
	w.plugins[memProbe] = "2\n"
	return e, w
}

// simsDown is the simulators shut down so far, in order.
func simsDown(w *machine) string {
	var down []string
	for _, command := range w.ran {
		if strings.HasPrefix(command, "xcrun simctl shutdown ") {
			down = append(down, strings.Fields(command)[3])
		}
	}
	return strings.Join(down, " ")
}

func TestPressureShutsDownAnIdleSimulator(t *testing.T) {
	e, w := simulators(t, simA, simB)
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	if simsDown(w) != "" {
		t.Fatalf("shut down %s with every reading normal", simsDown(w))
	}
	w.plugins[memProbe] = "2\n"
	out := pressure(t, e)
	if simsDown(w) != simA {
		t.Fatalf("shut down %q, want one a sweep, %s first", simsDown(w), simA)
	}
	if want := `"event": "pressure-shed", "what": "simulator", "worktree": "` + simA + `", "idle_seconds": 86400`; !strings.Contains(events(t, e), want) {
		t.Errorf("the event log lacks %s:\n%s", want, events(t, e))
	}
	if !strings.Contains(out, "PRESSURE: shut down simulator "+simA) || strings.Contains(out, "nothing idle") {
		t.Errorf("printed %q", out)
	}
	w.now += e.Pressure.Seconds
	pressure(t, e)
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if simsDown(w) != simA+" "+simB {
		t.Errorf("shut down %q, want each once", simsDown(w))
	}
}

func TestSimulatorsAreLeftAloneUnlessTheSettingIsOn(t *testing.T) {
	e, w := simulators(t, simA)
	e.Pressure.Simulators = false
	pressure(t, e)
	if simsDown(w) != "" {
		t.Errorf("shut down %s with pressure.simulators off", simsDown(w))
	}
}

func TestAnIdleEmulatorGoesBeforeASimulatorAndTheBuildLimitAfter(t *testing.T) {
	e, w := simulators(t, simA)
	e.Pressure.LimitDrop = 1
	attach(w, emuA, "1-00:00:00")
	limit := e.buildLimit()
	pressure(t, e)
	if shutDown(w) != emuA || simsDown(w) != "" {
		t.Fatalf("first step: emulators %q, simulators %q", shutDown(w), simsDown(w))
	}
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if simsDown(w) != simA || e.buildLimit() != limit {
		t.Fatalf("second step: simulators %q, limit %d", simsDown(w), e.buildLimit())
	}
	w.now += e.Pressure.Seconds
	pressure(t, e)
	if e.buildLimit() != limit-1 {
		t.Errorf("third step: the limit is %d, want %d", e.buildLimit(), limit-1)
	}
}

// Each of these is a simulator somebody uses, or may be using: it is never shut down.
func TestASimulatorInUseIsNeverShutDown(t *testing.T) {
	test := "xcodebuild test -scheme App -destination id=" + simA
	cases := map[string]func(t *testing.T, e *Env, w *machine){
		"held by a session": func(t *testing.T, e *Env, w *machine) {
			bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
		},
		"held by a session that has been quiet for a while": func(t *testing.T, e *Env, w *machine) {
			e.Workspaces.LeaseSeconds = 2 * e.Recycle.QuietSeconds
			bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			w.now += e.Recycle.QuietSeconds + 60
		},
		"held, its lease lapsed a moment ago": func(t *testing.T, e *Env, w *machine) {
			e.Workspaces.LeaseSeconds = 60
			bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			w.now += 120
		},
		"released a moment ago": func(t *testing.T, e *Env, w *machine) {
			bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			var out strings.Builder
			if err := e.change(&out, "release", simA, ""); err != nil {
				t.Fatal(err)
			}
			w.now += 60
		},
		"waited for": func(t *testing.T, e *Env, w *machine) {
			bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			bash(t, e, "sess-2", "xcrun simctl launch "+simA+" com.example.app", e.Home)
			w.dead[e.liveSessions()["sess-1"].pid] = true // its holder is gone
			leases := e.loadLeases()
			leases[simA]["last_seen"] = w.now - 86400
			if err := e.saveLeases(leases); err != nil {
				t.Fatal(err)
			}
		},
		"booted a moment ago": func(t *testing.T, e *Env, w *machine) {
			w.simUps = map[string]string{simA: "05:00"}
		},
		"tested by a script that took no lease": func(t *testing.T, e *Env, w *machine) {
			w.procs = []string{test}
		},
		"named by some other process": func(t *testing.T, e *Env, w *machine) {
			w.procs = []string{"/usr/bin/simctl spawn " + simA + " log stream"}
		},
		"named in small letters": func(t *testing.T, e *Env, w *machine) {
			w.procs = []string{"/usr/bin/simctl spawn " + strings.ToLower(simA) + " log stream"}
		},
		"tested a few minutes ago": func(t *testing.T, e *Env, w *machine) {
			w.procs, w.folders = []string{test}, map[int]string{0: e.Home}
			look(t, e)
			w.procs = nil
			w.now += 300
		},
		"a build that names none ended a few minutes ago": func(t *testing.T, e *Env, w *machine) {
			w.procs, w.folders = []string{"xcodebuild test -scheme App"}, map[int]string{0: e.Home}
			look(t, e)
			w.procs = nil
			w.now += 300
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			e, w := simulators(t, simA)
			prepare(t, e, w)
			pressure(t, e)
			if simsDown(w) != "" {
				t.Errorf("a simulator %s was shut down", name)
			}
		})
	}
}

func TestASimulatorIsIdleAgainOnceItsLastTestIsLongOver(t *testing.T) {
	e, w := simulators(t, simA)
	// An app left open in the simulator is not somebody using it.
	app := "/home/CoreSimulator/Devices/" + simA + "/data/Containers/Bundle/Application/1/App.app/App"
	w.procs, w.folders = []string{"xcodebuild test -destination id=" + simA, app}, map[int]string{0: e.Home}
	look(t, e)
	w.procs = []string{app}
	w.now += e.Recycle.QuietSeconds + 1
	pressure(t, e)
	if simsDown(w) != simA {
		t.Errorf("shut down %q, want %s: nobody has used it for %v s", simsDown(w), simA, e.Recycle.QuietSeconds)
	}
}

func TestASimulatorThatWillNotShutDownIsReportedAndTheNextStepTaken(t *testing.T) {
	e, w := simulators(t, simA)
	e.Pressure.LimitDrop = 1
	w.exits = map[string]int{"xcrun simctl shutdown " + simA: 1}
	limit := e.buildLimit()
	out := pressure(t, e)
	if !strings.Contains(events(t, e), `"event": "pressure-shed-error", "what": "simulator"`) || !strings.Contains(out, "could not shut down a simulator") {
		t.Errorf("not reported: %q\n%s", out, events(t, e))
	}
	if strings.Contains(events(t, e), `"event": "pressure-shed", "what": "simulator"`) || e.buildLimit() != limit-1 {
		t.Errorf("logged as shut down, or the next step was not taken (limit %d):\n%s", e.buildLimit(), events(t, e))
	}
}

func TestShuttingDownSimulatorsNeedsAListingToFindThem(t *testing.T) {
	e, _ := simulators(t)
	if err := checkPressure(&e.Settings); err != nil {
		t.Errorf("the default listing is refused: %v", err)
	}
	for _, listing := range [][]string{nil, {"list"}, {"xcrun", "simctl"}} {
		e.Devices.SimulatorList = listing
		if err := checkPressure(&e.Settings); err == nil {
			t.Errorf("accepted with simulator_list %q", listing)
		}
	}
	e.Pressure.Simulators = false
	if err := checkPressure(&e.Settings); err != nil {
		t.Errorf("with the setting off the listing does not matter: %v", err)
	}
}

func TestAWarningIsAnnouncedOnlyOnceItHasLasted(t *testing.T) {
	e, w := watched(t)
	e.Pressure.AnnounceSeconds = 120
	w.plugins[memProbe] = "2\n"
	sweep := func() { pressure(t, e); w.now += e.Pressure.Seconds }
	sweep()
	sweep()
	if told(w, "ATC") != 0 || notified(w) == 0 || strings.Count(events(t, e), `"event": "pressure", "level": "warning"`) != 1 {
		t.Fatalf("within two minutes only the user and the log are told: %q %q", w.asked, w.ran)
	}
	for i := 0; i < 4; i++ {
		sweep()
	}
	if told(w, "ATC: pressure warning: memory is 2") != 1 {
		t.Fatalf("a warning that lasts is announced once: %q", w.asked)
	}
	w.plugins[memProbe] = "1\n"
	sweep()
	sweep()
	if told(w, "ATC: all clear") != 1 || told(w, "ATC") != 2 {
		t.Errorf("its end is announced once: %q", w.asked)
	}
}

func TestAShortWarningIsNotAnnouncedNorItsEndButStillActedOn(t *testing.T) {
	e, w := watched(t, emuA)
	e.Pressure.AnnounceSeconds = 120
	for i := 0; i < 3; i++ { // each spell is timed from its own start
		w.plugins[memProbe] = "2\n"
		pressure(t, e)
		w.now += e.Pressure.Seconds
		w.plugins[memProbe] = "1\n"
		pressure(t, e)
		w.now += e.Pressure.Seconds
	}
	if told(w, "ATC") != 0 {
		t.Errorf("announced: %q", w.asked)
	}
	if shutDown(w) != emuA {
		t.Errorf("the idle emulator was not shut down at the first reading: %q", shutDown(w))
	}
}

func TestCriticalIsAnnouncedAtOnce(t *testing.T) {
	e, w := watched(t)
	e.Pressure.AnnounceSeconds = 120
	w.plugins[memProbe] = "4\n"
	pressure(t, e)
	if told(w, "ATC: pressure critical") != 1 {
		t.Fatalf("critical waits for nothing: %q", w.asked)
	}
	w.now += e.Pressure.Seconds
	w.plugins[memProbe] = "2\n"
	pressure(t, e)
	w.now += 600
	pressure(t, e)
	if told(w, "ATC") != 1 {
		t.Errorf("a step down is not an alarm: %q", w.asked)
	}
	w.plugins[memProbe] = "4\n"
	pressure(t, e)
	if told(w, "ATC: pressure critical") != 2 {
		t.Errorf("critical again is said again: %q", w.asked)
	}
	w.plugins[memProbe] = "1\n"
	pressure(t, e)
	if told(w, "ATC: all clear") != 1 {
		t.Errorf("the end is announced: %q", w.asked)
	}
}
