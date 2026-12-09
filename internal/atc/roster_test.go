package atc

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	rosterA = "emulator-5556"
	rosterB = "emulator-5558"
)

// rosterFixture is a machine whose roster is two emulators, neither running.
func rosterFixture(t *testing.T) (*Env, *machine) {
	t.Helper()
	e, w := fixture(t)
	e.Devices.Roster = []RosterEntry{
		{Serial: rosterA, Command: []string{"~/sdk/emulator", "-avd", "one", "-port", "5556"}},
		{Serial: rosterB, Command: []string{"~/sdk/emulator", "-avd", "two", "-port", "5558"}},
	}
	w.booting, w.avds = map[string]bool{}, map[string]string{}
	return e, w
}

// rosterSweep runs one roster sweep and returns what it printed.
func rosterSweep(t *testing.T, e *Env) string {
	t.Helper()
	var out strings.Builder
	if err := e.RosterSweep(&out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// sweeps sweeps now and every thirty seconds until the clock has moved on by seconds.
func sweeps(t *testing.T, e *Env, w *machine, seconds float64) {
	t.Helper()
	for end := w.now + seconds; ; w.now += rosterSweepSeconds {
		rosterSweep(t, e)
		if w.now >= end {
			return
		}
	}
}

func startedSerials(w *machine) string {
	var ports []string
	for _, argv := range w.started {
		ports = append(ports, argv[len(argv)-1])
	}
	return strings.Join(ports, " ")
}

func TestRosterEmulatorIsStartedOnceItHasBeenGoneForTheGrace(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds-rosterSweepSeconds)
	if len(w.started) != 0 {
		t.Fatalf("started before the grace was over: %q", w.started)
	}
	sweeps(t, e, w, rosterSweepSeconds)
	want := e.Home + "/sdk/emulator -avd one -port 5556"
	if len(w.started) != 1 || strings.Join(w.started[0], " ") != want {
		t.Fatalf("started %q, want one start of %q", w.started, want)
	}
	if log := events(t, e); !strings.Contains(log, `"event": "roster-starting", "worktree": "emulator-5556"`) {
		t.Errorf("the start is not in the event log:\n%s", log)
	}
	// It is not started a second time while it boots.
	sweeps(t, e, w, 120)
	if len(w.started) != 1 {
		t.Errorf("started again while booting: %q", w.started)
	}
}

func TestRosterEmulatorThatIsUpIsLeftAlone(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterA, rosterB}
	sweeps(t, e, w, 3600)
	if len(w.started) != 0 {
		t.Errorf("started an emulator that was up: %q", w.started)
	}
}

func TestRosterGraceStartsAgainWhenTheEmulatorComesBack(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	sweeps(t, e, w, 90)
	w.devices = []string{rosterA, rosterB} // someone restarted it by hand
	sweeps(t, e, w, 30)
	w.devices = []string{rosterB}
	sweeps(t, e, w, 90)
	if len(w.started) != 0 {
		t.Errorf("two short absences are not one long one: %q", w.started)
	}
}

func TestRosterBootsOneEmulatorAtATime(t *testing.T) {
	e, w := rosterFixture(t)
	w.onStart = func(argv []string) { // adb sees it at once; it takes a while to boot
		serial := "emulator-" + argv[len(argv)-1]
		w.devices, w.booting[serial] = append(w.devices, serial), true
	}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds+90)
	if got := startedSerials(w); got != "5556" {
		t.Fatalf("started %q while the first was still booting, want only 5556", got)
	}
	if log := events(t, e); strings.Contains(log, "roster-started") {
		t.Errorf("an emulator that has not finished booting is not up:\n%s", log)
	}
	w.booting[rosterA] = false
	out := ""
	for i := 0; i < 2; i++ {
		w.now += rosterSweepSeconds
		out += rosterSweep(t, e)
	}
	if got := startedSerials(w); got != "5556 5558" {
		t.Errorf("started %q, want the second once the first was up", got)
	}
	if !strings.Contains(out, "ROSTER: emulator-5556 is up") || !strings.Contains(events(t, e), `"event": "roster-started", "worktree": "emulator-5556"`) {
		t.Errorf("the first coming up is not reported: %q", out)
	}
}

func TestRosterStartThatDoesNotBootIsRetriedLaterAndLater(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	sweeps(t, e, w, e.Devices.RosterGraceSeconds)
	began := w.now
	sweeps(t, e, w, e.Recycle.RestartSeconds)
	if log := events(t, e); !strings.Contains(log, `"event": "roster-failed", "worktree": "emulator-5556", "failures": 1`) {
		t.Fatalf("a start that never boots is a failure:\n%s", log)
	}
	failed := w.now
	sweeps(t, e, w, e.Recycle.RestartSeconds-rosterSweepSeconds)
	if len(w.started) != 1 {
		t.Fatalf("retried %.0fs after the failure, before the back-off was over", w.now-failed)
	}
	sweeps(t, e, w, rosterSweepSeconds)
	if len(w.started) != 2 {
		t.Fatalf("not retried once the back-off was over (first start at %.0f, now %.0f)", began, w.now)
	}
	// The second failure waits twice as long.
	sweeps(t, e, w, e.Recycle.RestartSeconds)
	sweeps(t, e, w, 2*e.Recycle.RestartSeconds-rosterSweepSeconds)
	if len(w.started) != 2 {
		t.Fatalf("the second back-off is no longer than the first")
	}
	sweeps(t, e, w, rosterSweepSeconds)
	if len(w.started) != 3 {
		t.Errorf("not retried after the second back-off")
	}
	// Once it comes up, the count starts over.
	w.devices = []string{rosterA, rosterB}
	sweeps(t, e, w, rosterSweepSeconds)
	if got := e.loadRoster()[rosterA]; str(got, "state") != rosterUp || num(got, "failures") != 0 {
		t.Errorf("after coming up: %v", got)
	}
}

func TestRosterStartThatCannotRunIsAFailure(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices, w.startErr = []string{rosterB}, errors.New("no such file")
	sweeps(t, e, w, e.Devices.RosterGraceSeconds)
	if log := events(t, e); !strings.Contains(log, `"event": "roster-failed"`) || !strings.Contains(log, "no such file") {
		t.Errorf("the failure and its reason are not in the event log:\n%s", log)
	}
	if got := e.loadRoster()[rosterA]; str(got, "state") != rosterFailed {
		t.Errorf("state %v, want failed", got)
	}
}

func TestRosterLeavesAnEmulatorTheRecyclerIsRestarting(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	if err := e.saveHealth(map[string]Dict{rosterA: {"restarting_until": w.now + 600}}); err != nil {
		t.Fatal(err)
	}
	sweeps(t, e, w, 600)
	if len(w.started) != 0 {
		t.Fatalf("started an emulator that was mid-restart: %q", w.started)
	}
	// The restart did not bring it back: the grace runs from the end of the restart.
	sweeps(t, e, w, e.Devices.RosterGraceSeconds-rosterSweepSeconds)
	if len(w.started) != 0 {
		t.Fatalf("the time spent restarting counted towards the grace")
	}
	sweeps(t, e, w, rosterSweepSeconds)
	if len(w.started) != 1 {
		t.Errorf("not started after a restart that did not bring it back")
	}
}

func TestRosterLeavesAnEmulatorSomeoneIsBooting(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices, w.offline = []string{rosterB}, []string{rosterA}
	sweeps(t, e, w, 3600)
	if len(w.started) != 0 {
		t.Errorf("started an emulator adb already lists: %q", w.started)
	}
}

func TestRosterDoesNotStartAnAVDThatIsRunningOnAnotherPort(t *testing.T) {
	e, w := rosterFixture(t)
	const stray = "emulator-5570"
	w.devices, w.avds[stray] = []string{rosterB, stray}, "one"
	sweeps(t, e, w, 3600)
	if len(w.started) != 0 {
		t.Fatalf("started an AVD that is already running: %q", w.started)
	}
	if got := e.loadRoster()[rosterA]; str(got, "state") != rosterElsewhere || str(got, "other") != stray {
		t.Errorf("state %v, want elsewhere on %s", got, stray)
	}
	var out strings.Builder
	if err := e.Emulators(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), rosterA+"  DOWN; its AVD is running as "+stray) {
		t.Errorf("the board does not say why it is down:\n%s", out.String())
	}
	// The stray one goes: the roster emulator is started at once, its grace long over.
	w.devices, w.avds = []string{rosterB}, map[string]string{}
	sweeps(t, e, w, rosterSweepSeconds)
	if got := startedSerials(w); got != "5556" {
		t.Errorf("started %q once the AVD was free, want 5556", got)
	}
}

func TestRosterEmulatorsThatAreDownAreOnTheBoard(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	board := func() string {
		var out strings.Builder
		if err := e.Emulators(&out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := board(); !strings.Contains(got, rosterA+"  DOWN; the ATC service is not watching it") || !strings.Contains(got, rosterB+"  free") {
		t.Errorf("before any sweep:\n%s", got)
	}
	sweeps(t, e, w, 60)
	if got := board(); !strings.Contains(got, rosterA+"  DOWN for 1m; ATC starts it in about 1m") {
		t.Errorf("during the grace:\n%s", got)
	}
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Roster) != 1 || snap.Roster[0].Serial != rosterA || snap.Roster[0].State != rosterDown {
		t.Errorf("snapshot roster %v, want %s down", snap.Roster, rosterA)
	}
	if len(snap.Emulators) != 1 || snap.Emulators[0].Key != rosterB {
		t.Errorf("snapshot emulators %v, want only the attached one", snap.Emulators)
	}
	sweeps(t, e, w, 90)
	if got := board(); !strings.Contains(got, rosterA+"  DOWN; ATC started it 0m ago and it is booting") {
		t.Errorf("while it boots:\n%s", got)
	}
	// A state nobody has refreshed says nothing about now.
	w.now += 3600
	if got := board(); !strings.Contains(got, rosterA+"  DOWN; the ATC service is not watching it") {
		t.Errorf("an hour after the last sweep:\n%s", got)
	}
}

func TestSessionIsToldItsEmulatorIsARosterEmulatorThatIsDown(t *testing.T) {
	e, w := rosterFixture(t)
	w.devices = []string{rosterB}
	sweeps(t, e, w, 60)
	reason, note := call(t, e, "sess-1", "Bash", map[string]any{"command": "adb -s " + rosterA + " shell input tap 1 1"}, e.Home)
	if reason != "" || !strings.Contains(note, rosterA+" is DOWN for 1m") || !strings.Contains(note, "ATC brings it back") {
		t.Errorf("reason %q, note %q", reason, note)
	}
	_, note = call(t, e, "sess-2", "Bash", map[string]any{"command": "adb -s " + rosterB + " shell input tap 1 1"}, e.Home)
	if strings.Contains(note, "standing emulators") {
		t.Errorf("a note about an emulator that is up: %q", note)
	}
}

func TestRosterSettingsAreChecked(t *testing.T) {
	command := []string{"emulator"}
	for name, roster := range map[string][]RosterEntry{
		"not a serial": {{Serial: "phone", Command: command}},
		"listed twice": {{Serial: rosterA, Command: command}, {Serial: rosterA, Command: command}},
		"no command":   {{Serial: rosterA}},
	} {
		if err := checkRoster(roster); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := checkRoster([]RosterEntry{{Serial: rosterA, Command: command}, {Serial: rosterB, Command: command}}); err != nil {
		t.Errorf("a good roster: %v", err)
	}
	if err := checkRoster(nil); err != nil {
		t.Errorf("no roster: %v", err)
	}
}

func TestDashboardShowsARosterEmulatorThatIsDown(t *testing.T) {
	d, w, _ := dash(t)
	d.e.Devices.Roster = []RosterEntry{{Serial: rosterA, Command: []string{"emulator"}}, {Serial: rosterB, Command: []string{"emulator"}}}
	w.devices = []string{rosterB}
	rosterSweep(t, d.e)
	var page struct {
		Emulators []struct {
			Key      string
			Attached bool
			Roster   string
		}
	}
	if err := json.Unmarshal(d.state(), &page); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, emulator := range page.Emulators {
		got[emulator.Key] = fmt.Sprintf("%v %s", emulator.Attached, emulator.Roster)
	}
	if len(got) != 2 || !strings.HasPrefix(got[rosterA], "false DOWN for 0m; ATC starts it") || got[rosterB] != "true " {
		t.Errorf("the page's emulators: %q", got)
	}
}
