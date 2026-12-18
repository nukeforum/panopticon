package atc

import (
	"fmt"
	"strings"
	"testing"
)

// stable is a machine limited to two emulators with the given ones attached, each up for
// a day, and no roster.
func stable(t *testing.T, serials ...string) (*Env, *machine) {
	t.Helper()
	e, w := fixture(t)
	e.Devices.MaxEmulators = 2
	w.booting, w.avds, w.uptimes = map[string]bool{}, map[string]string{}, map[string]string{}
	for _, serial := range serials {
		attach(w, serial, "1-00:00:00")
	}
	return e, w
}

// attach brings an emulator up, its process having run for uptime.
func attach(w *machine, serial, uptime string) {
	w.devices = append(w.devices, serial)
	w.avds[serial] = "avd-" + serial[len(serial)-4:]
	w.uptimes[w.avds[serial]] = uptime
}

// retire runs one sweep and returns the emulators shut down so far.
func retire(t *testing.T, e *Env, w *machine) string {
	t.Helper()
	var out strings.Builder
	if err := e.RetireSweep(&out); err != nil {
		t.Fatal(err)
	}
	var killed []string
	for _, command := range w.ran {
		if strings.HasSuffix(command, " emu kill") {
			killed = append(killed, strings.Fields(command)[2])
		}
	}
	return strings.Join(killed, " ")
}

func use(t *testing.T, e *Env, session, serial string) {
	t.Helper()
	if reason := bash(t, e, session, "adb -s "+serial+" shell input tap 1 2", e.Home); reason != "" {
		t.Fatalf("%s could not use %s: %s", session, serial, reason)
	}
}

const (
	emuA, emuB, emuC, emuD = "emulator-5556", "emulator-5558", "emulator-5560", "emulator-5562"
)

func TestEmulatorsWithinTheLimitAreLeftAlone(t *testing.T) {
	e, w := stable(t, emuA, emuB)
	if killed := retire(t, e, w); killed != "" {
		t.Errorf("at the limit, shut down %s", killed)
	}
	e, w = stable(t, emuA, emuB, emuC)
	e.Devices.MaxEmulators = 0
	if killed := retire(t, e, w); killed != "" {
		t.Errorf("with no limit, shut down %s", killed)
	}
}

func TestOverTheLimitTheEmulatorUnusedLongestIsShutDown(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC, emuD)
	// Used in the order B, A, D; C never. Then all four left alone until the leases lapse.
	for _, serial := range []string{emuB, emuA, emuD} {
		use(t, e, "sess-1", serial)
		w.now += 60
	}
	w.now += e.Workspaces.LeaseSeconds
	if killed := retire(t, e, w); killed != emuC {
		t.Fatalf("shut down %q, want the one never used, %s", killed, emuC)
	}
	want := fmt.Sprintf(`"event": "retired", "worktree": "%s", "avd": "avd-5560", "idle_seconds": 86400, "running": 4, "limit": 2`, emuC)
	if log := events(t, e); !strings.Contains(log, want) {
		t.Errorf("the shutdown is not in the event log as %s:\n%s", want, log)
	}
	// One a sweep, the next longest unused, until the machine is at the limit.
	if killed := retire(t, e, w); killed != emuC+" "+emuB {
		t.Fatalf("shut down %q, want %s then %s", killed, emuC, emuB)
	}
	if killed := retire(t, e, w); killed != emuC+" "+emuB {
		t.Errorf("at the limit again, shut down %q", killed)
	}
}

func TestEmulatorInUseOrWantedIsNotShutDown(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	use(t, e, "sess-1", emuA)
	use(t, e, "sess-2", emuB)
	use(t, e, "sess-3", emuC)
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("all three are in use, yet shut down %s", killed)
	}
	// Held is held, however long since its holder last touched it.
	w.now += e.Workspaces.LeaseSeconds - 120
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("all three are still held, yet shut down %s", killed)
	}
	w.now -= e.Workspaces.LeaseSeconds - 120
	// A's lease lapses first, and another session takes it up before the sweep.
	w.now += e.Workspaces.LeaseSeconds - 60
	use(t, e, "sess-3", emuC)
	w.now += 30
	use(t, e, "sess-2", emuB)
	w.now += 90
	use(t, e, "sess-2", emuA)
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("the one emulator that lapsed was taken by another session, yet shut down %s", killed)
	}
	// Now all three lapse: C was last used before B, and B before A.
	w.now += e.Workspaces.LeaseSeconds
	if killed := retire(t, e, w); killed != emuC {
		t.Errorf("shut down %q, want the one unused longest, %s", killed, emuC)
	}
}

func TestEmulatorThatJustCameUpIsGivenTimeToBeTaken(t *testing.T) {
	e, w := stable(t, emuA, emuB)
	use(t, e, "sess-1", emuA)
	use(t, e, "sess-2", emuB)
	attach(w, emuC, "09:59") // a third, started by hand a moment under the quiet time ago
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("shut down %s before anyone could have taken it", killed)
	}
	w.uptimes[w.avds[emuC]] = "10:00"
	if killed := retire(t, e, w); killed != emuC {
		t.Errorf("shut down %q, want the one nobody took, %s", killed, emuC)
	}
}

func TestEmulatorBeingRestartedCountsAsRunning(t *testing.T) {
	e, w := stable(t, emuA, emuB)
	w.now += e.Workspaces.LeaseSeconds
	// A third is mid-restart: gone from adb, but coming back.
	if err := e.saveHealth(map[string]Dict{emuC: {"restarting_until": w.now + 300}}); err != nil {
		t.Fatal(err)
	}
	if killed := retire(t, e, w); killed != emuA {
		t.Errorf("shut down %q; with one restarting three count, so want %s", killed, emuA)
	}
}

// At the limit the roster starts nothing: an emulator started outside it has the place.
func TestRosterStartsNothingAtTheLimit(t *testing.T) {
	e, w := rosterFixture(t)
	e.Devices.MaxEmulators = 2
	w.devices = []string{rosterB, "emulator-5564"}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+60)
	if len(w.started) != 0 {
		t.Fatalf("started %q with two emulators already running", w.started)
	}
	if text := e.rosterText(rosterA, e.loadRoster()[rosterA], w.now); !strings.Contains(text, "2 emulators are running, the most this machine runs at once") {
		t.Errorf("the board does not say why it is down: %s", text)
	}
	w.devices = []string{rosterB}
	sweeps(t, e, w, rosterSweepSeconds)
	if got := startedSerials(w); got != "5556" {
		t.Fatalf("started %q once a place was free, want 5556", got)
	}
	if text := e.rosterText(rosterA, e.loadRoster()[rosterA], w.now); !strings.Contains(text, "booting") {
		t.Errorf("the board still says it is held back: %s", text)
	}
}

// Both roster emulators are down and one place is free: only one is started.
func TestRosterFillsOnlyTheFreePlaces(t *testing.T) {
	e, w := rosterFixture(t)
	e.Devices.MaxEmulators = 2
	w.devices = []string{"emulator-5564"}
	w.onStart = func(argv []string) { w.devices = append(w.devices, "emulator-"+argv[len(argv)-1]) }
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+300)
	if got := startedSerials(w); got != "5556" {
		t.Errorf("started %q, want 5556 alone", got)
	}
}

func TestReleasedEmulatorCountsFromItsReleaseNotFromWhenItCameUp(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	// A was last used an hour before B, and both were released: no lease is left to say when.
	use(t, e, "sess-1", emuA)
	release(t, e, emuA)
	w.now += 3600
	use(t, e, "sess-1", emuB)
	release(t, e, emuB)
	// C is held, so one of the two released ones has to go.
	use(t, e, "sess-2", emuC)
	w.now += e.Recycle.QuietSeconds - 1
	use(t, e, "sess-2", emuC)
	if killed := retire(t, e, w); killed != emuA {
		t.Fatalf("shut down %q, want %s: B was released under the quiet period ago", killed, emuA)
	}
	want := fmt.Sprintf(`"worktree": "%s", "avd": "avd-5556", "idle_seconds": %d`, emuA, int(3600+e.Recycle.QuietSeconds-1))
	if log := events(t, e); !strings.Contains(log, want) {
		t.Errorf("the idle time is not counted from the release (%s):\n%s", want, log)
	}
}

func TestOfTwoReleasedEmulatorsTheOneReleasedFirstGoes(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	e.Devices.MaxEmulators = 2
	for _, serial := range []string{emuC, emuA, emuB} {
		use(t, e, "sess-1", serial)
		release(t, e, serial)
		w.now += 3600
	}
	if killed := retire(t, e, w); killed != emuC {
		t.Fatalf("shut down %q, want the one released first, %s", killed, emuC)
	}
}

func TestEmulatorJustReleasedIsNotQuietYet(t *testing.T) {
	e, w := stable(t, emuA)
	use(t, e, "sess-1", emuA)
	release(t, e, emuA)
	quiet := func() (is bool) {
		if err := e.locked(func() error { is = e.newBoard().emulatorIsQuiet(e.loadHealth(), emuA); return nil }); err != nil {
			t.Fatal(err)
		}
		return is
	}
	w.now += e.Recycle.QuietSeconds - 1
	if quiet() {
		t.Fatal("an emulator released under the quiet period ago counts as quiet")
	}
	w.now += 1
	if !quiet() {
		t.Fatal("an emulator released the quiet period ago is still not quiet")
	}
}

func TestEmulatorThatCouldNotBeShutDownIsNotLoggedAsRetired(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	w.deaf = true
	var out strings.Builder
	if err := e.RetireSweep(&out); err == nil {
		t.Fatal("a shutdown that did not answer is not reported as an error")
	}
	if log := events(t, e); strings.Contains(log, `"event": "retired"`) || strings.Contains(out.String(), "shut down") {
		t.Fatalf("an emulator that was not shut down is logged as retired:\n%s\n%q", log, out.String())
	}
	// Once it answers, it is shut down and logged.
	w.deaf = false
	if killed := retire(t, e, w); killed == "" || !strings.Contains(events(t, e), `"event": "retired", "worktree": "`+killed+`"`) {
		t.Fatalf("shut down %q, and the log does not say so:\n%s", killed, events(t, e))
	}
}

func TestBuildLimitUnderOneIsRefused(t *testing.T) {
	e, _ := fixture(t)
	before := e.buildLimit()
	for _, limit := range []int{0, -1} {
		if err := e.setBuildLimit(limit); err == nil {
			t.Errorf("a build limit of %d was accepted", limit)
		}
	}
	if e.buildLimit() != before {
		t.Errorf("the limit in force changed to %d", e.buildLimit())
	}
	if err := e.setBuildLimit(1); err != nil || e.buildLimit() != 1 {
		t.Errorf("a build limit of 1 is refused: %v, limit %d", err, e.buildLimit())
	}
}

func TestEmulatorThatRefusedToShutDownIsNotLoggedAsRetired(t *testing.T) {
	e, w := stable(t, emuA, emuB, emuC)
	w.exits = map[string]int{"adb -s " + emuA + " emu kill": 1, "adb -s " + emuB + " emu kill": 1, "adb -s " + emuC + " emu kill": 1}
	var out strings.Builder
	err := e.RetireSweep(&out)
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("a refused shutdown is not reported: %v", err)
	}
	if log := events(t, e); strings.Contains(log, `"event": "retired"`) || strings.Contains(out.String(), "shut down") {
		t.Fatalf("an emulator that refused is logged as retired:\n%s\n%q", log, out.String())
	}
}

// idling is a machine whose two roster emulators are up and are shut down after two
// hours unused. A was used and released at the start; B is the other.
func idling(t *testing.T) (*Env, *machine) {
	t.Helper()
	e, w := rosterFixture(t)
	e.Devices.IdleSeconds = 2 * 3600
	w.uptimes = map[string]string{}
	attach(w, rosterA, "1-00:00:00")
	attach(w, rosterB, "1-00:00:00")
	use(t, e, "sess-1", rosterA)
	release(t, e, rosterA)
	return e, w
}

func TestEmulatorUnusedForTheIdleTimeIsShutDownAndNoneInUse(t *testing.T) {
	e, w := idling(t)
	w.now += e.Devices.IdleSeconds - 1
	use(t, e, "sess-2", rosterB)
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("shut down %q a second short of the idle time", killed)
	}
	w.now += 1
	use(t, e, "sess-2", rosterB)
	release(t, e, rosterB) // B is free, and only just used
	if killed := retire(t, e, w); killed != rosterA {
		t.Fatalf("shut down %q, want %s: unused for the idle time, and %s was only just used", killed, rosterA, rosterB)
	}
	want := fmt.Sprintf(`"event": "retired-idle", "worktree": "%s", "avd": "avd-5556", "idle_seconds": %d`, rosterA, int(e.Devices.IdleSeconds))
	if log := events(t, e); !strings.Contains(log, want) {
		t.Errorf("not logged (%s):\n%s", want, log)
	}
	// The one in use stays, however long.
	for range 5 {
		w.now += e.Recycle.QuietSeconds
		use(t, e, "sess-2", rosterB)
		retire(t, e, w)
	}
	if killed := shutDown(w); killed != rosterA {
		t.Errorf("shut down %q: the emulator in use went too", killed)
	}
}

func TestIdleEmulatorsAreLeftAloneUnlessTheSettingIsOn(t *testing.T) {
	e, w := idling(t)
	e.Devices.IdleSeconds = 0
	w.now += 30 * 24 * 3600
	if killed := retire(t, e, w); killed != "" {
		t.Fatalf("shut down %q with devices.idle_seconds off", killed)
	}
}

func TestEmulatorShutDownForIdlenessStaysDownUntilItIsWanted(t *testing.T) {
	e, w := idling(t)
	w.now += e.Devices.IdleSeconds
	use(t, e, "sess-2", rosterB)
	release(t, e, rosterB) // B is up and free
	if killed := retire(t, e, w); killed != rosterA {
		t.Fatalf("shut down %q, want %s", killed, rosterA)
	}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+300)
	if len(w.started) != 0 {
		t.Fatalf("the roster started %q again though nobody wants it and %s is free", startedSerials(w), rosterB)
	}
	if text := e.rosterText(rosterA, e.loadRoster()[rosterA], w.now); !strings.Contains(text, "shut down after going unused for 120m") {
		t.Errorf("the board does not say why it is down: %s", text)
	}

	// A command that names it brings it back.
	reason, note := call(t, e, "sess-3", "Bash", map[string]any{"command": "adb -s " + rosterA + " shell input tap 1 1"}, e.Home)
	if reason != "" || !strings.Contains(note, rosterA+" was shut down after going unused") || !strings.Contains(note, "ATC is starting it") {
		t.Fatalf("reason %q, note %q", reason, note)
	}
	sweeps(t, e, w, rosterSweepSeconds)
	if got := startedSerials(w); got != "5556" {
		t.Fatalf("started %q after a command named it, want 5556", got)
	}
	if log := events(t, e); !strings.Contains(log, `"event": "roster-woken", "worktree": "`+rosterA+`", "session": "s3", "why": "a command names it"`) {
		t.Errorf("the waking is not logged:\n%s", log)
	}
}

// TestEmulatorShutDownAsTheRosterLooksStaysDown: the roster and the idle sweep run side
// by side. One shut down after the roster listed it as up, but before the roster went on,
// was taken for one started again by hand: the roster forgot why it was down and started
// it after its grace, every two hours, for every roster emulator.
func TestEmulatorShutDownAsTheRosterLooksStaysDown(t *testing.T) {
	e, w := idling(t)
	w.now += e.Devices.IdleSeconds
	use(t, e, "sess-2", rosterB)
	release(t, e, rosterB) // B is up and free
	w.onList = func() {
		w.onList = nil
		if killed := retire(t, e, w); killed != rosterA {
			t.Fatalf("shut down %q, want %s", killed, rosterA)
		}
	}
	rosterSweep(t, e)
	if w.onList != nil {
		t.Fatal("the roster sweep did not list the devices")
	}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+300)
	if len(w.started) != 0 {
		t.Fatalf("the roster started %q again though nobody wants it and %s is free", startedSerials(w), rosterB)
	}
	// Seen up in a listing made after it was shut down, it was started again by hand.
	attach(w, rosterA, "00:10")
	sweeps(t, e, w, rosterSweepSeconds)
	if idled := num(e.loadHealth()[rosterA], "idled"); idled != 0 {
		t.Errorf("up again, it is still marked as shut down for going unused (%v)", idled)
	}
}

// TestEmulatorShutDownForIdlenessStaysDownThroughTheRecycler: the recycler measures the
// running emulators beside the other sweeps and forgets the ones that are gone. It forgot
// why this one was gone too, so the roster started every idle emulator again after its grace.
func TestEmulatorShutDownForIdlenessStaysDownThroughTheRecycler(t *testing.T) {
	e, w := idling(t)
	w.now += e.Devices.IdleSeconds
	use(t, e, "sess-2", rosterB)
	release(t, e, rosterB) // B is up and free
	recycle := func() {
		t.Helper()
		var out strings.Builder
		if err := e.RecycleSweep(&out, false); err != nil {
			t.Fatal(err)
		}
	}
	e.Recycle.UptimeSeconds = 30 * 24 * 3600 // neither is due a restart
	recycle()                                // both are measured while they run
	if _, measured := e.loadHealth()[rosterA]["footprint_mb"]; !measured {
		t.Fatalf("%s was not measured while it ran: %v", rosterA, e.loadHealth())
	}
	if killed := retire(t, e, w); killed != rosterA {
		t.Fatalf("shut down %q, want %s", killed, rosterA)
	}
	for end := w.now + e.Devices.RosterGraceSeconds + 300; w.now < end; w.now += rosterSweepSeconds {
		recycle()
		rosterSweep(t, e)
	}
	if len(w.started) != 0 {
		t.Fatalf("the roster started %q again though nobody wants it and %s is free", startedSerials(w), rosterB)
	}
	health := e.loadHealth()
	if num(health[rosterA], "idled") == 0 {
		t.Errorf("the recycler forgot why %s is down: %v", rosterA, health[rosterA])
	}
	if _, measured := health[rosterA]["footprint_mb"]; measured {
		t.Errorf("measurements of an emulator that is gone are kept: %v", health[rosterA])
	}
	if health[rosterB] == nil {
		t.Errorf("the running emulator was not measured: %v", health)
	}
}

// TestLastFreeEmulatorIsNotShutDownForIdleness: the roster keeps one emulator free. The
// idle sweep shut the last free one down all the same, and the roster booted another in
// its place seconds later, every idle time.
func TestLastFreeEmulatorIsNotShutDownForIdleness(t *testing.T) {
	for name, c := range map[string]struct {
		other  string // what the other emulator is doing: held, queued, gone, free
		roster bool
		want   string
	}{
		"the other is held":                   {other: "held", roster: true, want: ""},
		"the other has a line":                {other: "queued", roster: true, want: ""},
		"the other is gone":                   {other: "gone", roster: true, want: ""},
		"the other is free":                   {other: "free", roster: true, want: rosterA},
		"no roster to start one in its place": {other: "held", roster: false, want: rosterA},
	} {
		t.Run(name, func(t *testing.T) {
			e, w := idling(t)
			if !c.roster {
				e.Devices.Roster = nil
			}
			w.now += e.Devices.IdleSeconds
			switch c.other {
			case "held":
				use(t, e, "sess-2", rosterB)
			case "queued":
				use(t, e, "sess-2", rosterB)
				release(t, e, rosterB)
				must(e.locked(func() error {
					b := e.newBoard()
					b.queues.set(rosterB, []Dict{{"session": "sess-3", "seen": b.now, "ticket": "t-1"}})
					b.save()
					return nil
				}))
			case "gone":
				w.devices = []string{rosterA}
			case "free":
				use(t, e, "sess-2", rosterB)
				release(t, e, rosterB)
			}
			if killed := retire(t, e, w); killed != c.want {
				t.Fatalf("shut down %q, want %q", killed, c.want)
			}
			if c.want == "" {
				if started := rosterSweep(t, e); len(w.started) != 0 {
					t.Errorf("the roster started %q: %s", startedSerials(w), started)
				}
			}
		})
	}
}

func TestEmulatorShutDownForIdlenessComesBackWhenNoneIsFree(t *testing.T) {
	e, w := idling(t)
	w.now += e.Devices.IdleSeconds
	use(t, e, "sess-2", rosterB)
	release(t, e, rosterB) // B is free while A is shut down
	if killed := retire(t, e, w); killed != rosterA {
		t.Fatalf("shut down %q, want %s", killed, rosterA)
	}
	use(t, e, "sess-2", rosterB)
	// B is held, so a session that wants an emulator would find none.
	if out := rosterSweep(t, e); !strings.Contains(out, "no running emulator is free") {
		t.Fatalf("not woken with no emulator free: %q", out)
	}
	w.now += rosterSweepSeconds
	sweeps(t, e, w, e.Devices.RosterGraceSeconds)
	if got := startedSerials(w); got != "5556" {
		t.Fatalf("started %q, want 5556, with no emulator free", got)
	}
	if log := events(t, e); !strings.Contains(log, `"event": "roster-woken", "worktree": "`+rosterA+`", "why": "no running emulator is free"`) {
		t.Errorf("the waking is not logged:\n%s", log)
	}
}

// TestEmulatorAQueuedBuildIsForIsNotSpare: an emulator a build in the line names is
// waited for, even once its holder's lease has lapsed for waiting. The sweeps that shut
// down or restart an emulator once took it as spare while the line moved that very build
// up for it (#70).
func TestEmulatorAQueuedBuildIsForIsNotSpare(t *testing.T) {
	for name, c := range map[string]struct {
		session, names string
		released       bool
		want           string
	}{
		"named by a queued build":         {session: "sess-1", names: emuC, want: ""},
		"queued build names no emulator":  {session: "sess-1", want: emuC},
		"queued build names another":      {session: "sess-1", names: emuA, want: emuC},
		"named by a session that is gone": {session: "sess-9", names: emuC, released: true, want: emuC},
	} {
		t.Run(name, func(t *testing.T) {
			e, w := stable(t, emuA, emuB, emuC)
			use(t, e, "sess-1", emuC)
			if c.released {
				release(t, e, emuC)
			}
			w.now += e.Recycle.QuietSeconds + 60 // past the quiet and parked spells, inside the line's
			use(t, e, "sess-2", emuA)
			use(t, e, "sess-2", emuB)
			names := "[]"
			if c.names != "" {
				names = `["` + c.names + `"]`
			}
			write(t, e.queuesPath(), fmt.Sprintf(`{"build-slot": [{"session": %q, "name": "s", "ticket": "t-1", "since": %[2]f, "seen": %[2]f, "emulators": %[3]s}]}`,
				c.session, w.now, names))
			quiet := false
			if err := e.locked(func() error { quiet = e.newBoard().emulatorIsQuiet(e.loadHealth(), emuC); return nil }); err != nil {
				t.Fatal(err)
			}
			if quiet != (c.want == emuC) {
				t.Errorf("quiet = %v, want %v", quiet, c.want == emuC)
			}
			if killed := retire(t, e, w); killed != c.want {
				t.Errorf("shut down %q, want %q", killed, c.want)
			}
		})
	}
}

// TestEmulatorAWaitingBuildNamesStaysWithItsSession: a session that set an emulator up and
// then waits in the build line for a build naming it keeps it, through the wait and the
// reservation, however long those are. Any other emulator it holds is still given up (#69).
func TestEmulatorAWaitingBuildNamesStaysWithItsSession(t *testing.T) {
	const onA, onB, plain = "ANDROID_SERIAL=" + emuA + " ./gradlew installDebug", "ANDROID_SERIAL=" + emuB + " ./gradlew installDebug", "./gradlew assembleDebug"
	for name, c := range map[string]struct {
		build          string
		reserve, leave bool
		kept           bool
	}{
		"named by the waiting build":            {build: onA, kept: true},
		"named by a build with a slot reserved": {build: onA, reserve: true, kept: true},
		"the waiting build names no emulator":   {build: plain},
		"the waiting build names another":       {build: onB},
		"the build that named it left the line": {build: onA, leave: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, w := stable(t, emuA, emuB)
			if err := e.setBuildLimit(1); err != nil {
				t.Fatal(err)
			}
			alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
			use(t, e, "sess-1", emuA)
			if reason := bash(t, e, "sess-3", plain, alpha); reason != "" {
				t.Fatal(reason)
			}
			w.builds[alpha] = 5001
			w.now += e.Builds.GrantPendingSeconds
			reason := bash(t, e, "sess-1", c.build, beta)
			if !strings.Contains(reason, "build limit reached") {
				t.Fatalf("the build is over the limit: %q", reason)
			}
			if told := strings.Contains(reason, "this command named ("+emuA+")"); told != (c.build == onA) {
				t.Errorf("told it keeps %s = %v: %q", emuA, told, reason)
			}
			// sess-1 waits past a full lease, its `wait` keeping its place in the line.
			for waited := 0.0; waited <= e.Workspaces.LeaseSeconds; waited += e.Queues.TTLSeconds / 2 {
				w.now += e.Queues.TTLSeconds / 2
				if err := e.locked(func() error {
					b := e.newBoard()
					for _, entry := range b.queues.get(BuildSlot) {
						entry["seen"] = w.now
					}
					b.save()
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if c.reserve {
				delete(w.builds, alpha)
				w.now += e.Builds.GrantGapSeconds
				reserved := false
				if err := e.locked(func() error {
					b := e.newBoard()
					for _, entry := range b.queue(BuildSlot) {
						reserved = reserved || has(entry, "offered")
					}
					b.save()
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !reserved {
					t.Fatal("the freed slot is not reserved for the waiting build")
				}
			}
			if c.leave {
				if err := e.locked(func() error { b := e.newBoard(); b.dequeue(BuildSlot, "sess-1"); b.save(); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			w.now += e.Devices.ParkedLeaseSeconds + 1
			reason = bash(t, e, "sess-2", "adb -s "+emuA+" shell input tap 1 2", e.Home)
			if kept := strings.Contains(reason, "held by 's1'"); kept != c.kept {
				t.Errorf("kept for its session = %v, want %v: %q", kept, c.kept, reason)
			}
		})
	}
}
