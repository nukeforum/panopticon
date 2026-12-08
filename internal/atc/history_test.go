package atc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dirFiles is every file under dir with its text, to show that a read left it alone.
func dirFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		text, _ := os.ReadFile(filepath.Join(dir, entry.Name()))
		files[entry.Name()] = string(text)
	}
	return files
}

func totals(h History, kind string) WaitTotals {
	for _, w := range h.Waits {
		if w.Kind == kind {
			return w
		}
	}
	return WaitTotals{Kind: "absent"}
}

func TestHistoryOfAMachineWithNoLogs(t *testing.T) {
	e, w := fixture(t)
	h := e.History()
	if len(h.Events) != 0 || len(h.Limits) != 0 || len(h.Emulators) != 0 || len(h.Problems) != 0 {
		t.Errorf("nothing logged, nothing to show: %+v", h)
	}
	want(t, "no tuner samples", []any{h.Tuning, h.TunedAt, h.TuneOld}, []any{"", 0.0, false})
	want(t, "no memory measurements", []any{h.MemoryFrom, h.MemoryTo, h.MemoryOld}, []any{0.0, 0.0, false})
	want(t, "the moment and the window", []any{h.Now, h.Window, h.MemoryEvery}, []any{w.now, 86400.0, 120.0})
	want(t, "the settings a reader needs", []any{h.MaxLimit, h.ThresholdMB}, []any{10, 16384.0})
	var kinds []string
	for _, total := range h.Waits {
		kinds = append(kinds, total.Kind)
		if total != (WaitTotals{Kind: total.Kind}) {
			t.Errorf("nobody waited for %s: %+v", total.Kind, total)
		}
	}
	want(t, "every kind of resource is there", kinds, []string{"build", "lane", "emu", "wt"})
	if left, _ := os.ReadDir(e.Dir); len(left) != 0 {
		t.Errorf("reading the history of an empty machine left files behind: %v", left)
	}
}

func TestHistoryEventsNewestFirstWithTheNoiseMarked(t *testing.T) {
	e, w := fixture(t)
	now := w.now
	logged(t, e,
		[3]any{now - 90, "acquire", `, "worktree": "alpha", "session": "s1"}`},
		[3]any{now - 80, "deny", `, "worktree": "alpha", "session": "s2", "holder": "s1", "what": "an edit"}`},
		[3]any{now - 70, "queued", `, "worktree": "alpha", "session": "s2", "position": 1, "ticket": "t-0001"}`},
		[3]any{now - 60, "lane-build", `, "worktree": "lane-slot", "session": "s3", "dir": "beta"}`},
		[3]any{now - 50, "deny-build", `, "worktree": "disk", "session": "s3", "why": "disk", "what": "a build"}`},
		[3]any{now - 40, "deny-build", `, "worktree": "alpha", "session": "s2", "holder": "s1", "pid": "77"}`},
		[3]any{now - 30, "limit", `, "value": 5}`},
		[3]any{now - 20, "release", `, "worktree": "alpha", "previous": "s1"}`},
		[3]any{now - 10, "something-new", `, "overtook": ["s1", "s2"], "n": 1.5}`})
	h := e.History()
	var names, routine []string
	for _, ev := range h.Events {
		names = append(names, ev.Name)
		if ev.Routine {
			routine = append(routine, ev.Name+" "+ev.Resource)
		}
	}
	want(t, "newest first", names, []string{"something-new", "release", "limit", "deny-build", "deny-build", "lane-build", "queued", "deny", "acquire"})
	want(t, "the routine lines, and only those", routine, []string{"deny-build disk", "lane-build lane-slot", "queued alpha", "acquire alpha"})
	deny := h.Events[7]
	want(t, "an event's fields", []any{deny.Time, deny.Resource, deny.Session, deny.Detail}, []any{now - 80, "alpha", "s2", "holder=s1 · what=an edit"})
	want(t, "values that are not text are shown as logged, in the order logged", h.Events[0].Detail, `overtook=["s1","s2"] · n=1.5`)
	want(t, "an event with nothing more to say", h.Events[2].Detail, "value=5")

	for needle, matches := range map[string]int{"": 9, "  ": 9, "ALPHA": 5, "t-0001": 1, "acquire": 1, `"pid": "77"`: 1, "nowhere": 0, stampAt(now - 20): 1} {
		found := 0
		for _, ev := range h.Events {
			if ev.Matches(needle) {
				found++
			}
		}
		if found != matches {
			t.Errorf("filter %q matches %d events, want %d", needle, found, matches)
		}
	}
}

func TestHistoryKeepsTheLastThousandWholeEvents(t *testing.T) {
	e, _ := fixture(t)
	text := ""
	for i := 0; i < historyEventCount+5; i++ {
		text += fmt.Sprintf(`{"t": "2026-12-07T10:00:00", "event": "deny", "n": %d}`+"\n", i)
	}
	write(t, e.eventsPath(), text+`{"t": "yesterday", "event": "error"}`+"\n"+`{"t": "2026-12-07T10:00:01", "event": "to`)
	h := e.History()
	want(t, "the last thousand", len(h.Events), 1000)
	want(t, "a torn last line is left out; a stamp that cannot be read is no time", []any{h.Events[0].Name, h.Events[0].Time}, []any{"error", 0.0})
	want(t, "the oldest kept", h.Events[len(h.Events)-1].Detail, "n=6")
}

// The waits are the dashboard's own, so the two views cannot disagree.
func TestHistoryWaitsAreTheDashboards(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	write(t, e.queuesPath(), fmt.Sprintf(`{"alpha": [{"session": "sess-2", "name": "s2", "ticket": "t-8", "since": %f, "seen": %f}]}`, now-100, now))
	logged(t, e,
		[3]any{now - dashHistorySeconds - 500, "queued", `, "worktree": "build-slot", "session": "s1", "ticket": "t-0"}`},
		[3]any{now - dashHistorySeconds - 1, "granted-from-queue", `, "worktree": "build-slot", "session": "s1"}`}, // just outside the window
		[3]any{now - 5000, "queued", `, "worktree": "build-slot", "session": "s1", "ticket": "t-1"}`},
		[3]any{now - 4700, "granted-from-queue", `, "worktree": "build-slot", "session": "s1"}`},
		[3]any{now - 4000, "queued", `, "worktree": "build-slot", "session": "s2", "ticket": "t-2"}`},
		[3]any{now - 3900, "granted-from-queue", `, "worktree": "build-slot", "session": "s2"}`},
		[3]any{now - 3000, "queued", `, "worktree": "emulator-5554", "session": "s3", "ticket": "t-3"}`},
		[3]any{now - 2900, "queue-expired", `, "worktree": "emulator-5554", "session": "s3"}`},
		[3]any{now - 2000, "queued", `, "worktree": "beta", "session": "s1", "ticket": "t-4"}`},
		[3]any{now - 1990, "left-queue", `, "worktree": "beta", "session": "s1"}`},
		[3]any{now - 1000, "queued", `, "worktree": "beta", "session": "s3", "ticket": "t-5"}`}, // its place lapsed unlogged
		[3]any{now - 100, "queued", `, "worktree": "alpha", "session": "s2", "ticket": "t-8"}`})
	h := e.History()
	want(t, "build slots", totals(h, "build"), WaitTotals{Kind: "build", Granted: 2, Average: 200})
	want(t, "emulators", totals(h, "emu"), WaitTotals{Kind: "emu", Expired: 1})
	want(t, "worktrees", totals(h, "wt"), WaitTotals{Kind: "wt", Left: 1, Dropped: 1, Waiting: 1, WaitingAverage: 100})
	want(t, "the module-build slot", totals(h, "lane"), WaitTotals{Kind: "lane"})

	page := state(t, d)
	for _, total := range h.Waits {
		summary := at(t, page, "waits", "summary", total.Kind).(map[string]any)
		var average, soFar any
		if total.Granted > 0 {
			average = total.Average
		}
		if total.Waiting > 0 {
			soFar = total.WaitingAverage
		}
		want(t, "the page's "+total.Kind, summary, map[string]any{"granted": float64(total.Granted), "avg_s": average,
			"left": float64(total.Left), "expired": float64(total.Expired), "dropped": float64(total.Dropped),
			"waiting": float64(total.Waiting), "waiting_avg_s": soFar})
	}
}

// tuneLog writes the tuner's samples, one a minute ending now: each is builds, limit,
// queued and CPU idle.
func tuneLog(t *testing.T, e *Env, now float64, samples ...[4]int) {
	t.Helper()
	text := ""
	for i, s := range samples {
		at := now - float64(len(samples)-1-i)*60
		text += fmt.Sprintf(`{"t": %q, "builds": %d, "limit": %d, "queued": %d, "idle": %d, "load1": 3.5}`+"\n",
			localTime(at).Format("15:04:05"), s[0], s[1], s[2], s[3])
	}
	write(t, e.tunePath(), text)
}

func TestHistoryLimitSaysWhyItStandsWhereItDoes(t *testing.T) {
	e, w := fixture(t)
	now := w.now
	pressed, busy := [4]int{4, 4, 2, 90}, [4]int{4, 4, 2, 10}
	for _, c := range []struct {
		what    string
		samples [][4]int
		tuning  string
		held    int
	}{
		{"nobody waiting", [][4]int{{4, 4, 0, 90}}, "nobody is waiting for a build slot (4 of 4 running)", 0},
		{"under the limit", [][4]int{{3, 4, 2, 90}}, "2 waiting, but 3 builds running is not exactly the limit of 4", 0},
		{"one short of a window", [][4]int{pressed, pressed, pressed, pressed}, "at the limit with 2 waiting for 4 of the 5 samples it takes to decide", 0},
		{"a full window with CPU to spare", [][4]int{pressed, pressed, pressed, pressed, pressed}, "at the limit with 2 waiting and CPU 90% idle: raising it", 0},
		{"a full window on a busy machine", [][4]int{busy, busy, busy, busy, busy}, "at the limit with 2 waiting, CPU only 10% idle (it takes over 30%)", 1},
		{"idle exactly at the threshold is not enough", [][4]int{{4, 4, 1, 30}, {4, 4, 1, 30}, {4, 4, 1, 30}, {4, 4, 1, 30}, {4, 4, 1, 30}}, "at the limit with 1 waiting, CPU only 30% idle (it takes over 30%)", 1},
		{"at the most the limit may be", [][4]int{{10, 10, 1, 90}, {10, 10, 1, 90}, {10, 10, 1, 90}, {10, 10, 1, 90}, {10, 10, 1, 90}}, "at the limit with 1 waiting and CPU 90% idle, but 10 is the most it may be", 1},
		{"a sample off the limit starts the window again", [][4]int{busy, busy, busy, busy, {3, 4, 2, 10}, busy}, "at the limit with 2 waiting for 1 of the 5 samples it takes to decide", 0},
	} {
		tuneLog(t, e, now, c.samples...)
		h := e.History()
		want(t, c.what, h.Tuning, c.tuning)
		want(t, c.what+": when", []any{h.TunedAt, h.TuneOld}, []any{now, false})
		held := 0
		for _, d := range h.Limits {
			if d.Action == "held" {
				held++
				want(t, c.what+": the hold", d, LimitDecision{Time: now, Since: now, Windows: 1, Action: "held", Limit: c.samples[0][1], Why: c.tuning})
			}
		}
		want(t, c.what+": holds", held, c.held)
	}

	// A sample the tuner did not write in full is no evidence either way.
	write(t, e.tunePath(), strings.Repeat(`{"t": "10:00:00", "builds": 4, "limit": 4, "queued": 2, "idle": 10}`+"\n", 4)+
		`{"t": "10:00:00", "builds": 4, "limit": 4, "queued": 2}`+"\n"+`{"t": "10:00:00", "builds": 4, "limit": 4, "queued": 2, "idle": 10}`+"\n")
	if h := e.History(); len(h.Limits) != 0 || !strings.Contains(h.Tuning, "for 1 of the 5 samples") {
		t.Errorf("a sample with no idle reading starts the window again: %q %+v", h.Tuning, h.Limits)
	}
}

func TestHistoryLimitDecisions(t *testing.T) {
	e, w := fixture(t)
	now := w.now
	busy := [4]int{4, 4, 2, 10}
	// Three windows held at 4, a raise to 5 by the tuner, then two windows held at 5.
	samples := [][4]int{}
	for i := 0; i < 15; i++ {
		samples = append(samples, busy)
	}
	for i := 0; i < 10; i++ {
		samples = append(samples, [4]int{5, 5, 1, 20})
	}
	tuneLog(t, e, now, samples...)
	logged(t, e,
		[3]any{now - 7200, "limit", `, "value": 3}`},
		[3]any{now - 3600, "limit", `, "value": "many"}`}, // not a limit: left out
		[3]any{now - 570, "limit", `, "value": 5, "why": "idle 60% at cap with 2 queued"}`})
	h := e.History()
	want(t, "decisions, newest first", h.Limits, []LimitDecision{
		{Time: now, Since: now - 300, Windows: 2, Action: "held", Limit: 5, Why: "at the limit with 1 waiting, CPU only 20% idle (it takes over 30%)"},
		{Time: now - 570, Action: "raised", Limit: 5, Why: "idle 60% at cap with 2 queued"},
		{Time: now - 600, Since: now - 1200, Windows: 3, Action: "held", Limit: 4, Why: "at the limit with 2 waiting, CPU only 10% idle (it takes over 30%)"},
		{Time: now - 7200, Action: "set", Limit: 3, Why: "by hand"},
	})

	// With no tuner log there are still the changes the event log has.
	if err := os.Remove(e.tunePath()); err != nil {
		t.Fatal(err)
	}
	h = e.History()
	want(t, "from the event log alone", []any{len(h.Limits), h.Limits[0].Action, h.Tuning}, []any{2, "raised", ""})

	// Only the latest few are kept.
	events := [][3]any{}
	for i := 0; i < historyLimitCount+3; i++ {
		events = append(events, [3]any{now - 5000 + float64(i), "limit", fmt.Sprintf(`, "value": %d}`, i)})
	}
	logged(t, e, events...)
	h = e.History()
	want(t, "the latest ten", []any{len(h.Limits), h.Limits[0].Limit, h.Limits[historyLimitCount-1].Limit}, []any{historyLimitCount, historyLimitCount + 2, 3})
}

func TestHistorySaysWhenTheTunerHasStopped(t *testing.T) {
	e, w := fixture(t)
	tuneLog(t, e, w.now, [4]int{1, 4, 0, 90})
	w.now += tuneStaleSeconds
	if h := e.History(); h.TuneOld || h.TunedAt != w.now-tuneStaleSeconds {
		t.Errorf("three minutes after its last sample the tuner may still be running: %+v", h)
	}
	w.now++
	if h := e.History(); !h.TuneOld {
		t.Error("a sample older than that is called old")
	}
}

// The holds in the history are the ones the tuner itself arrives at.
func TestHistoryReplaysTheTunersOwnRule(t *testing.T) {
	e, w := fixture(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	bash(t, e, "sess-1", "./gradlew assembleDebug", alpha)
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	if reason := bash(t, e, "sess-2", "./gradlew assembleDebug", beta); reason == "" {
		t.Fatal("the second build should be queued")
	}
	tuner, out := &Tuner{e: e}, &strings.Builder{}
	w.idle = 5
	for i := 0; i < e.Tuner.Window; i++ {
		if i > 0 {
			w.now += 60
		}
		if h := e.History(); len(h.Limits) != 0 {
			t.Fatalf("no hold before the tuner's window is full (sample %d): %+v", i, h.Limits)
		}
		if err := tuner.Step(out); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out.String(), "LIMIT holding at 1") {
		t.Fatalf("the tuner holds: %q", out.String())
	}
	h := e.History()
	if len(h.Limits) != 1 || h.Limits[0].Action != "held" || h.Limits[0].Limit != 1 || h.Limits[0].Time != w.now {
		t.Errorf("the history has the tuner's hold: %+v", h.Limits)
	}
	w.idle = 90
	for i := 0; i < e.Tuner.Window; i++ {
		w.now += 60
		if err := tuner.Step(out); err != nil {
			t.Fatal(err)
		}
	}
	h = e.History()
	if len(h.Limits) != 2 || h.Limits[0].Action != "raised" || h.Limits[0].Limit != 2 || h.Limits[1].Action != "held" {
		t.Errorf("the raise comes from the event log, once: %+v", h.Limits)
	}
}

func TestHistoryEmulators(t *testing.T) {
	e, w := fixture(t)
	now := w.now
	logged(t, e,
		[3]any{now - 9000, "recycling", `, "worktree": "emulator-5554", "avd": "old", "footprint_mb": 12000, "uptime_hours": 30.0, "why": "requested"}`},
		[3]any{now - 8900, "recycled", `, "worktree": "emulator-5554", "avd": "old", "freed_mb": 12000, "boot_seconds": 80}`},
		[3]any{now - 5000, "recycling", `, "worktree": "emulator-5554", "avd": "pixel_8", "footprint_mb": 17100, "uptime_hours": 3.5, "why": "automatic sweep"}`},
		[3]any{now - 4900, "recycled", `, "worktree": "emulator-5554", "avd": "pixel_8", "freed_mb": 17100, "boot_seconds": 61}`},
		[3]any{now - 3000, "recycling", `, "worktree": "emulator-5556", "avd": "pixel_9", "footprint_mb": 9000, "uptime_hours": 25.0, "why": "requested"}`},
		[3]any{now - 2700, "recycle-failed", `, "worktree": "emulator-5556", "avd": "pixel_9", "boot_seconds": 300}`})
	sample := func(ago float64, sizes string) string {
		return fmt.Sprintf(`{"t": %.1f, "free": 1, "queued": 0, "emu": {}%s}`, now-ago, sizes)
	}
	write(t, e.samplesPath(), strings.Join([]string{
		sample(dashHistorySeconds+1, `, "mem": {"emulator-5554": 1}`), // older than the history
		sample(dashHistorySeconds, `, "mem": {"emulator-5554": 15000}`),
		sample(6000, `, "mem": {"emulator-5554": 17000, "emulator-5558": 8000}`),
		sample(4930, ""), // a sample with no measurement
		sample(4800, `, "mem": {"emulator-5554": 7000}`),
		sample(memoryStaleSeconds, `, "mem": {"emulator-5554": 7500, "emulator-5558": 8100}`),
	}, "\n")+"\n")
	h := e.History()
	if len(h.Problems) != 0 {
		t.Fatalf("problems: %v", h.Problems)
	}
	var serials []string
	for _, emulator := range h.Emulators {
		serials = append(serials, emulator.Serial)
	}
	want(t, "every emulator restarted or measured, by serial", serials, []string{"emulator-5554", "emulator-5556", "emulator-5558"})
	first, failed, quiet := h.Emulators[0], h.Emulators[1], h.Emulators[2]
	want(t, "the latest of its restarts", *first.Restart, Restart{At: now - 4900, Outcome: "recycled", Why: "automatic sweep", BeforeMB: 17100, AfterMB: 7000, BootSeconds: 61})
	want(t, "how many, and what it is", []any{first.Restarts, first.AVD}, []any{2, "pixel_8"})
	want(t, "its memory, oldest first, within the history", first.Memory,
		[]MemoryPoint{{now - dashHistorySeconds, 15000}, {now - 6000, 17000}, {now - 4800, 7000}, {now - memoryStaleSeconds, 7500}})
	want(t, "a restart that failed", *failed.Restart, Restart{At: now - 2700, Outcome: "failed", Why: "requested", BeforeMB: 9000, BootSeconds: 300})
	want(t, "never measured", len(failed.Memory), 0)
	if quiet.Restart != nil || quiet.Restarts != 0 || len(quiet.Memory) != 2 {
		t.Errorf("an emulator ATC never restarted has only its memory: %+v", quiet)
	}
	want(t, "what the measurements cover", []any{h.MemoryFrom, h.MemoryTo, h.MemoryOld}, []any{now - dashHistorySeconds, now - memoryStaleSeconds, false})

	w.now++
	if h := e.History(); !h.MemoryOld || len(h.Emulators[0].Memory) != 3 {
		t.Errorf("a second later the last measurement is old and the first has left the history: %+v", h)
	}

	// Without the dashboard's file there are the restarts, and no memory to show.
	if err := os.Remove(e.samplesPath()); err != nil {
		t.Fatal(err)
	}
	h = e.History()
	want(t, "no measurements", []any{h.MemoryFrom, h.MemoryTo, h.MemoryOld, len(h.Emulators), len(h.Emulators[0].Memory)}, []any{0.0, 0.0, false, 2, 0})
	want(t, "the restart, with nothing measured after it", h.Emulators[0].Restart.AfterMB, 0.0)
}

func TestHistoryHonoursTheSamplesFileTheDashboardWasGiven(t *testing.T) {
	e, w := fixture(t)
	elsewhere := filepath.Join(t.TempDir(), "mine.jsonl")
	t.Setenv("ATC_DASHBOARD_SAMPLES", elsewhere)
	write(t, elsewhere, fmt.Sprintf(`{"t": %.1f, "mem": {"emulator-5554": 8000}}`+"\n", w.now-60))
	if h := e.History(); h.MemoryTo != w.now-60 {
		t.Errorf("the history reads the file the dashboard writes: %+v", h)
	}
}

// TestHistoryLeavesATCStateAlone: reading the history writes no file, logs no event and
// does not so much as take the lock, on a board with work pending that ATC itself would
// save and log.
func TestHistoryLeavesATCStateAlone(t *testing.T) {
	e, w := fixture(t)
	now := w.now
	write(t, e.leasesPath(), fmt.Sprintf(`{"emulator-5556": {"session": "sess-9", "name": "gone", "last_seen": %f}}`, now-5000))
	write(t, e.queuesPath(), fmt.Sprintf(`{
		"build-slot": [{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": 1, "seen": %[1]f, "offered": 1},
			{"session": "sess-2", "name": "s2", "ticket": "t-2", "since": 1, "seen": %[1]f}],
		"emulator-5554": [{"session": "sess-1", "name": "s1", "ticket": "t-4", "since": 1, "seen": %[1]f, "offered": 1}],
		"alpha": [{"session": "sess-9", "name": "gone", "ticket": "t-6", "since": 1, "seen": 1}]}`, now))
	write(t, e.grantsPath(), `[{"t": 1, "dir": "/w/old"}]`)
	write(t, e.lanePath(), `{"/w/old": 1}`)
	write(t, e.healthPath(), `{"emulator-5554": {"due": true}}`)
	write(t, e.mergedPath(), `[{"pr": 1, "path": "/w/done", "since": 1}]`)
	tuneLog(t, e, now, [4]int{4, 4, 2, 10})
	logged(t, e, [3]any{now - 10, "queued", `, "worktree": "build-slot", "session": "s1", "ticket": "t-1"}`})
	// Samples older than the history: the dashboard would trim them from the file.
	write(t, e.samplesPath(), fmt.Sprintf(`{"t": %.1f, "mem": {"emulator-5554": 9000}}`+"\n"+`{"t": %.1f, "mem": {"emulator-5554": 9100}}`+"\n", now-2*dashHistorySeconds, now-60))
	before := dirFiles(t, e.Dir)
	h := e.History()
	if len(h.Events) != 1 || totals(h, "build").Waiting != 1 || h.MemoryFrom != now-60 {
		t.Fatalf("the history was worked out: %+v", h)
	}
	want(t, "ATC's files", dirFiles(t, e.Dir), before)
	if e.Quiet {
		t.Error("the caller's Env is not made quiet by a read")
	}
}

func TestOnePartOfTheHistoryFailingLeavesTheRest(t *testing.T) {
	var problems []string
	ran := false
	attemptPart(&problems, "waits", func() { panic(errors.New("a line is not an object")) })
	attemptPart(&problems, "events", func() { ran = true })
	attemptPart(&problems, "emulators", func() { fail(errors.New("no such file")) })
	want(t, "each failure is named with its reason", problems, []string{"waits: a line is not an object", "emulators: no such file"})
	if !ran {
		t.Error("the part after a failed one still runs")
	}
}
