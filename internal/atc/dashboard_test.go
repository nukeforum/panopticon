package atc

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// dashWorld is the test machine with the commands only the dashboard runs: the tuner's
// process listing, emulator processes and their memory. Its Run may be called from
// several goroutines.
type dashWorld struct {
	*machine
	mu        sync.Mutex
	processes string            // lines of `ps -axo pid=,command=`
	emulators string            // extra lines of `ps -axo pid=,etime=,command=`
	avds      map[string]string // serial -> AVD name
	top       string            // what `top` prints
	failing   map[string]bool   // first word of a command -> it cannot be run
	tick      float64           // seconds the clock moves each time it is read
}

func (w *dashWorld) Now() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.machine.now += w.tick
	return w.machine.now
}

// Sleep moves the clock, and lets other goroutines in.
func (w *dashWorld) Sleep(seconds float64) {
	w.mu.Lock()
	w.machine.now += seconds
	w.mu.Unlock()
	time.Sleep(time.Millisecond)
}

func (w *dashWorld) Run(timeout time.Duration, argv ...string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing[argv[0]] {
		return "", errors.New(argv[0] + " timed out")
	}
	command := strings.Join(argv, " ")
	switch {
	case command == "ps -axo pid=,command=":
		return w.processes, nil
	case command == "ps -axo pid=,etime=,command=":
		out, err := w.machine.Run(timeout, argv...)
		return out + w.emulators, err
	case argv[0] == "top":
		return w.top, nil
	case len(argv) == 6 && argv[0] == "adb" && argv[3] == "emu":
		return w.avds[argv[2]], nil
	}
	return w.machine.Run(timeout, argv...)
}

// dash is a dashboard over the fixture machine, with what it logged.
func dash(t *testing.T) (*dashboard, *dashWorld, *[]string) {
	t.Helper()
	e, m := fixture(t)
	t.Setenv("ATC_DASHBOARD_SAMPLES", "")
	w := &dashWorld{machine: m, avds: map[string]string{}, failing: map[string]bool{}}
	e.World = w
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	said := &[]string{}
	return e.newDashboard(func(line string) { *said = append(*said, line) }), w, said
}

func stampAt(t float64) string { return localTime(t).Format("2006-01-02T15:04:05") }

// logged writes the event log: each event is its time, name and further JSON fields.
func logged(t *testing.T, e *Env, events ...[3]any) {
	t.Helper()
	text := ""
	for _, event := range events {
		text += fmt.Sprintf(`{"t": %q, "event": %q%s}`+"\n", stampAt(event[0].(float64)), event[1], strings.TrimSuffix(event[2].(string), "}"))
	}
	write(t, e.eventsPath(), text)
}

// state is /api/state as the page would parse it.
func state(t *testing.T, d *dashboard) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(d.state(), &parsed); err != nil {
		t.Fatalf("the state is not JSON: %v", err)
	}
	return parsed
}

// at walks into parsed JSON: object keys and list indexes.
func at(t *testing.T, value any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch step := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				t.Fatalf("%v: no object to look up %q in (%v)", path, step, value)
			}
			if _, present := object[step]; !present {
				t.Fatalf("%v: key %q is absent", path, step)
			}
			value = object[step]
		case int:
			list, ok := value.([]any)
			if !ok || step >= len(list) {
				t.Fatalf("%v: no element %d in %v", path, step, value)
			}
			value = list[step]
		}
	}
	return value
}

func want(t *testing.T, what string, got, expected any) {
	t.Helper()
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("%s: got %#v, want %#v", what, got, expected)
	}
}

func lineNames(views []Dict) []string {
	out := []string{}
	for _, view := range views {
		mark := ""
		if view["reserved"] == true {
			mark = "*"
		}
		out = append(out, fmt.Sprint(view["name"], mark))
	}
	return out
}

func TestTailJSONLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	if got := tailJSONLines(path, 1<<20); len(got) != 0 {
		t.Errorf("a missing file yields nothing: %v", got)
	}
	write(t, path, "")
	if got := tailJSONLines(path, 1<<20); len(got) != 0 {
		t.Errorf("an empty file yields nothing: %v", got)
	}
	write(t, path, `{"n": 1}`+"\n[1, 2]\n\n\"text\"\nnull\n"+`{"n": 2, "z": 0, "a": 1}`+"\n"+`{"n": 3, "torn`)
	got := tailJSONLines(path, 1<<20)
	if len(got) != 2 || got[0].d["n"] != 1.0 || got[1].d["n"] != 2.0 {
		t.Fatalf("only whole lines holding an object count: %v", got)
	}
	want(t, "the fields keep their order", orderedFrom(got[1]).keys, []string{"n", "z", "a"})
	// Reading only the tail cuts a line in two: what is left of it is not a record, even
	// when it happens to parse.
	write(t, path, `{"n": 1, "inner": `+"\n"+`{"n": 2}`+"\n"+`{"n": 3}`+"\n")
	got = tailJSONLines(path, int64(len(`{"n": 2}`+"\n"+`{"n": 3}`+"\n")))
	if len(got) != 1 || got[0].d["n"] != 3.0 {
		t.Errorf("the first line of a cut file is dropped: %v", got)
	}
}

func TestBuildLineOffersFreeSlotsOnCopies(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	if err := e.setBuildLimit(2); err != nil {
		t.Fatal(err)
	}
	queues := fmt.Sprintf(`{"build-slot": [
		{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": %[1]f, "seen": %[1]f, "offered": %[2]f},
		{"session": "sess-2", "name": "s2", "ticket": "t-2", "since": %[1]f, "seen": %[1]f, "emulators": ["emulator-5554"]},
		{"session": "sess-3", "name": "s3", "ticket": "t-3", "since": %[1]f, "seen": %[1]f, "offered": %[1]f},
		{"session": "sess-1", "name": "s1b", "ticket": "t-4", "since": %[1]f, "seen": %[1]f, "offered": %[1]f},
		{"session": "sess-9", "name": "dead", "ticket": "t-9", "since": %[1]f, "seen": %[1]f},
		{"session": "sess-1", "name": "stale", "ticket": "t-0", "since": %[1]f, "seen": %[3]f}]}`,
		now-10, now-e.Queues.OfferSeconds, now-e.Queues.TTLSeconds)
	write(t, e.queuesPath(), queues)
	logged(t, e,
		[3]any{now - 5, "boosted", `, "session": "s3", "emulator": "emulator-5554", "idle_minutes": 12, "overtook": ["s9"]`},
		[3]any{now - 11, "boosted", `, "session": "s2", "emulator": null}`})
	events, _ := os.ReadFile(e.eventsPath())

	got := state(t, d)
	// s1's offer ran out and it is dropped. The two free slots go to the next two: s2 is
	// offered one now, s3 keeps the offer it had. s1b loses its offer: it is not among the first.
	line := at(t, got, "build_queue").([]any)
	if len(line) != 3 {
		t.Fatalf("the expired, dead and lapsed entries are left out: %v", line)
	}
	want(t, "first in line", at(t, line, 0, "name"), "s2")
	want(t, "the first is offered a slot", at(t, line, 0, "reserved"), true)
	want(t, "until", at(t, line, 0, "reserved_until"), now+e.Queues.OfferSeconds)
	want(t, "its emulators", at(t, line, 0, "emulators"), []any{"emulator-5554"})
	want(t, "a boost from before it joined is not its own", at(t, line, 0, "boost"), nil)
	want(t, "second in line", at(t, line, 1, "name"), "s3")
	want(t, "an offer already made runs from when it was", at(t, line, 1, "reserved_until"), now-10+e.Queues.OfferSeconds)
	want(t, "its boost", at(t, line, 1, "boost", "overtook"), []any{"s9"})
	want(t, "the boost's time", at(t, line, 1, "boost", "t"), now-5)
	want(t, "third in line", at(t, line, 2, "name"), "s1b")
	want(t, "beyond the free slots nothing is offered", at(t, line, 2, "reserved"), false)
	want(t, "nor due", at(t, line, 2, "reserved_until"), nil)
	want(t, "no emulators is a list", at(t, line, 2, "emulators"), []any{})
	want(t, "position", at(t, line, 2, "position"), 3.0)
	want(t, "waited", at(t, line, 2, "waiting_s"), 10.0)
	want(t, "queued", at(t, got, "header", "build_queue"), 3.0)

	// None of that is ATC's to know: its files are as they were.
	after, _ := os.ReadFile(e.queuesPath())
	want(t, "queues.json", string(after), queues)
	logAfter, _ := os.ReadFile(e.eventsPath())
	want(t, "events.jsonl", string(logAfter), string(events))
}

func TestEmulatorLineBumpsOnCopies(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	entry := func(n int, more string) string {
		return fmt.Sprintf(`{"session": "sess-%[1]d", "name": "s%[1]d", "ticket": "t-%[1]d", "since": %[2]f, "seen": %[2]f%[3]s}`, n, now-30, more)
	}
	line := func(build string, entries ...string) []Dict {
		t.Helper()
		write(t, e.queuesPath(), `{"build-slot": [`+build+`], "emulator-5554": [`+strings.Join(entries, ",")+`]}`)
		return e.newBoard().queueView("emulator-5554", false)
	}
	claim := e.Devices.ClaimSeconds

	views := line("", entry(1, fmt.Sprintf(`, "offered": %f`, now-claim+1)), entry(2, ""))
	want(t, "an offer still open stands", lineNames(views), []string{"s1*", "s2"})
	want(t, "until its claim time is up", views[0]["reserved_until"], now+1)

	views = line("", entry(1, fmt.Sprintf(`, "offered": %f`, now-claim)), entry(2, ""), entry(3, ""), entry(1, ""))
	want(t, "an unclaimed turn moves down two places and the next is offered", lineNames(views), []string{"s2*", "s3", "s1", "s1"})
	want(t, "and counts as a miss", views[2]["misses"], 1.0)

	views = line("", entry(1, fmt.Sprintf(`, "offered": %f`, now-claim)), entry(2, ""))
	want(t, "in a short line it moves to the end", lineNames(views), []string{"s2*", "s1"})

	views = line("", entry(1, fmt.Sprintf(`, "offered": %f, "misses": %d`, now-claim, e.Devices.MaxMisses-1)), entry(2, ""))
	want(t, "the last miss allowed drops it", lineNames(views), []string{"s2*"})

	views = line(entry(1, ""), entry(1, ""), entry(2, ""))
	want(t, "a session still waiting for a build slot is passed over", lineNames(views), []string{"s2*", "s1"})
	want(t, "which is not a miss", views[1]["misses"], 0)

	views = line(entry(1, fmt.Sprintf(`, "offered": %f`, now)), entry(1, ""), entry(2, ""))
	want(t, "one with a slot offered can use the emulator", lineNames(views), []string{"s1*", "s2"})

	views = line("", entry(1, fmt.Sprintf(`, "passed": %f`, now-claim+1)), entry(2, ""))
	want(t, "just bumped and still first: nobody is offered it", lineNames(views), []string{"s1", "s2"})

	views = line("")
	if views == nil || len(views) != 0 {
		t.Errorf("an empty line is an empty list, not null: %#v", views)
	}

	// While the emulator is held nothing is offered, whatever the stored entry says.
	write(t, e.leasesPath(), fmt.Sprintf(`{"emulator-5554": {"session": "sess-3", "name": "s3", "last_seen": %f}}`, now-1))
	write(t, e.queuesPath(), `{"emulator-5554": [`+entry(1, fmt.Sprintf(`, "offered": %f`, now))+`]}`)
	view := e.newBoard().resourceView("emulator-5554")
	want(t, "held", view["state"], "held")
	want(t, "no offer while held", lineNames(view["queue"].([]Dict)), []string{"s1"})
	if _, err := os.Stat(e.eventsPath()); err == nil {
		t.Error("working out a line logged an event")
	}
}

func TestResourceStates(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	w.dead[1003] = true
	w.devices = []string{"emulator-5554", "emulator-5556", "R58N12ABCDE"}
	dir := worktree(e, "building")
	w.builds[dir] = 4242
	w.builds["/elsewhere/by-name"] = 4343
	lapsed := now - e.Workspaces.LeaseSeconds
	write(t, e.leasesPath(), fmt.Sprintf(`{
		"held": {"session": "sess-1", "name": "s1", "last_seen": %[1]f, "dir": "/w/held"},
		"lapsed": {"session": "sess-1", "name": "s1", "last_seen": %[2]f},
		"building": {"session": "sess-2", "last_seen": %[2]f, "dir": %[4]q},
		"gone": {"session": "sess-3", "name": "s3", "last_seen": %[1]f},
		"wanted": {"session": "sess-1", "name": "s1", "last_seen": %[2]f},
		"empty": {},
		"emulator-5554": {"session": "sess-2", "name": "s2", "last_seen": %[3]f, "boosted": 5},
		"emulator-5558": {"session": "sess-1", "name": "s1", "last_seen": %[2]f},
		"emulator-5560": {"session": "sess-1", "name": "s1", "last_seen": %[1]f}}`,
		now-1, lapsed, now-e.Devices.ParkedLeaseSeconds, dir))
	write(t, e.queuesPath(), fmt.Sprintf(`{
		"build-slot": [{"session": "sess-2", "name": "s2", "ticket": "t-b", "since": %[1]f, "seen": %[1]f}],
		"wanted": [{"session": "sess-2", "ticket": "t-w", "seen": %[1]f}],
		"by-name": [],
		"offered": [{"session": "sess-1", "name": "s1", "ticket": "t-o1", "since": %[1]f, "seen": %[1]f, "offered": %[2]f},
			{"session": "sess-2", "name": "s2", "ticket": "t-o2", "since": %[1]f, "seen": %[1]f, "offered": %[3]f},
			{"session": "sess-1", "name": "s1", "ticket": "t-o3", "since": %[1]f, "seen": %[1]f}],
		"emulator-5562": [{"session": "sess-1", "name": "s1", "ticket": "t-e", "since": %[1]f, "seen": %[1]f}]}`,
		now-1, now-e.Queues.OfferSeconds, now-e.Queues.OfferSeconds+1))
	if err := e.setBuildLimit(2); err != nil { // both slots are taken: s2 waits unreserved, which parks its emulator
		t.Fatal(err)
	}
	got := state(t, d)

	states := map[string]any{}
	for _, view := range at(t, got, "worktrees").([]any) {
		states[at(t, view, "key").(string)] = fmt.Sprint(at(t, view, "state"), " active=", at(t, view, "active"))
	}
	want(t, "worktrees", states, map[string]any{
		"held": "held active=true", "lapsed": "lapsed active=false", "building": "held active=true",
		"gone": "gone active=false", "wanted": "reserved active=true", "empty": "free active=false",
		"by-name": "free active=true", "offered": "reserved active=true",
	})
	// An offer not taken in time goes to the next in line; one still open stands.
	offered := at(t, got, "worktrees", 6)
	want(t, "the line for a free worktree", []any{at(t, offered, "queue", 0, "ticket"), at(t, offered, "queue", 0, "reserved_until"), len(at(t, offered, "queue").([]any))},
		[]any{"t-o2", now + 1, 2})
	building := at(t, got, "worktrees", 0)
	want(t, "sorted by key", at(t, building, "key"), "building")
	want(t, "a lease with no name", at(t, building, "holder"), "?")
	want(t, "its build", at(t, building, "build"), map[string]any{"pid": "4242", "elapsed": "01:00", "elapsed_s": 60.0, "dir": dir})
	want(t, "a free worktree has no holder", at(t, got, "worktrees", 2, "holder"), nil)
	want(t, "nor idle time", at(t, got, "worktrees", 2, "idle_s"), nil)
	want(t, "a build is matched to a worktree by folder name too", at(t, got, "worktrees", 1, "build", "pid"), "4343")
	want(t, "an entry with no name or start", at(t, got, "worktrees", 7, "queue", 0), map[string]any{
		"position": 1.0, "name": "?", "ticket": "t-w", "since": nil, "waiting_s": nil, "heartbeat_s": 1.0, "misses": 0.0,
		"overtaken": 0.0, "emulators": []any{}, "reserved": true, "reserved_until": now + e.Queues.OfferSeconds,
	})

	emulators := map[string]any{}
	for _, view := range at(t, got, "emulators").([]any) {
		emulators[at(t, view, "key").(string)] = fmt.Sprint(at(t, view, "state"), " attached=", at(t, view, "attached"))
	}
	want(t, "emulators", emulators, map[string]any{
		"emulator-5554": "parked attached=true", // its holder waits for a build slot, so the short lease applies
		"emulator-5556": "free attached=true",
		"R58N12ABCDE":   "free attached=true",
		// 5558: a lapsed lease on an emulator that is gone is left out
		"emulator-5560": "held attached=false",
		"emulator-5562": "reserved attached=false",
	})
	want(t, "boosted", at(t, got, "emulators", 1, "boosted"), 5.0)

	builds := at(t, got, "builds").([]any)
	want(t, "builds", len(builds), 2)
	for _, running := range builds {
		if at(t, running, "worktree") == "building" {
			want(t, "holder", at(t, running, "holder"), "?")
			want(t, "holder active", at(t, running, "holder_active"), true)
		} else {
			want(t, "a build nobody leased is named by its folder", at(t, running, "worktree"), "by-name")
			want(t, "holder", at(t, running, "holder"), nil)
		}
		if _, starting := running.(map[string]any)["starting_s"]; starting {
			t.Error("only a build not yet up is starting")
		}
	}
	want(t, "free slots", at(t, got, "header", "free_slots"), 0.0)
	want(t, "sessions", at(t, got, "header", "sessions_live"), 2.0)

	// With adb not answering, nothing is known to be detached, so nothing is hidden.
	w.failing["adb"] = true
	w.machine.now += dashCacheSeconds
	got = state(t, d)
	want(t, "the last answer is shown", at(t, got, "emulators", 1, "attached"), true)
	want(t, "but marked", at(t, got, "probes", "adb"), false)
}

func TestLaneBuilds(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	w.builds["/w/light"], w.builds["/w/full"] = 1, 2
	write(t, e.lanePath(), fmt.Sprintf(`{"/w/light": %f, "/w/starting": %f, "/w/ended": %f}`, now-500, now-10, now-e.Builds.GrantPendingSeconds))
	write(t, e.grantsPath(), fmt.Sprintf(`[{"t": %f, "dir": "/w/coming"}, {"t": %f, "dir": "/w/full"}]`, now-1, now-1))
	got := state(t, d)
	header := at(t, got, "header").(map[string]any)
	want(t, "all builds", header["builds_running"], 2.0)
	want(t, "general builds", header["general_running"], 1.0)
	want(t, "lane builds, with the one starting", header["lane_running"], 2.0)
	want(t, "lane free", header["lane_free"], 0.0)
	want(t, "starting", header["builds_starting"], 1.0)
	want(t, "free: the limit less one running and one starting", header["free_slots"], 2.0)
	builds := at(t, got, "builds").([]any)
	want(t, "rows", len(builds), 3)
	want(t, "the one not up yet comes last", at(t, builds, 2), map[string]any{"dir": "/w/starting", "worktree": "starting", "pid": nil,
		"elapsed": nil, "elapsed_s": nil, "holder": nil, "holder_active": false, "lane": true, "starting_s": 10.0})
	lanes := map[any]any{}
	for _, running := range builds[:2] {
		lanes[at(t, running, "dir")] = at(t, running, "lane")
	}
	want(t, "which build is in the lane", lanes, map[any]any{"/w/light": true, "/w/full": false})
	after, _ := os.ReadFile(e.lanePath())
	if !strings.Contains(string(after), "/w/ended") {
		t.Error("the lane file was rewritten")
	}
}

func TestRestartHistoryPairsEvents(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	t0 := now - 400
	logged(t, e,
		[3]any{t0, "recycle-due", `, "worktree": "emulator-5554", "avd": "a"}`},
		[3]any{t0 + 10, "recycling", `, "worktree": "emulator-5554", "avd": "a", "footprint_mb": 17000, "uptime_hours": 25.5, "why": "automatic sweep"}`},
		[3]any{t0 + 50, "recycle-failed", `, "worktree": "emulator-5558", "avd": "c", "freed_mb": 9000, "boot_seconds": 540}`},
		[3]any{t0 + 100, "recycled", `, "worktree": "emulator-5554", "avd": "a", "freed_mb": 1, "boot_seconds": 90}`},
		[3]any{t0 + 200, "recycling", `, "worktree": "emulator-5556", "avd": "b", "footprint_mb": "big", "uptime_hours": true}`},
		[3]any{t0 + 300, "recycling", `, "worktree": "emulator-5556", "avd": "b", "footprint_mb": 8000}`},
		[3]any{t0 + 350, "recycle-due", `, "worktree": "emulator-5558"}`},
		[3]any{t0 + 360, "recycled", `, "avd": "no serial"}`},
		[3]any{t0 + 370, "acquire", `, "worktree": "emulator-5554"}`})
	text, _ := os.ReadFile(e.eventsPath())
	write(t, e.eventsPath(), string(text)+`{"t": "not a time", "event": "recycled", "worktree": "emulator-5554"}`+"\n"+
		`{"t": "`+stampAt(now)+`.5", "event": "recycled", "worktree": "emulator-5554"}`+"\n"+`{"t": "`+stampAt(now)+`", "event": "recycled", "wor`)
	samples := []Dict{
		{"t": t0 + 90, "mem": Dict{"emulator-5554": 1.0}},     // before it came back
		{"t": t0 + 100, "mem": Dict{"emulator-5554": 2.0}},    // the moment it did
		{"t": t0 + 120, "mem": Dict{"emulator-5556": 3.0}},    // another emulator
		{"t": t0 + 150, "mem": Dict{"emulator-5554": nil}},    // no reading
		{"t": t0 + 155, "mem": "none"},                        // not a measurement
		{"t": t0 + 160, "mem": Dict{"emulator-5554": 4000.0}}, // the first after
		{"t": t0 + 170, "mem": Dict{"emulator-5554": 5000.0}},
	}
	rows, due := restartHistory(e, tailJSONLines(e.eventsPath(), 1<<20), samples, now)
	want(t, "due: a result clears the flag, a later flag stands", due, map[string]float64{"emulator-5558": t0 + 350})
	want(t, "newest first", rows, []Dict{
		{"serial": "emulator-5556", "avd": "b", "start": t0 + 300, "end": nil, "before_mb": 8000.0, "uptime_hours": nil,
			"why": nil, "boot_seconds": nil, "outcome": "running", "after_mb": nil},
		{"serial": "emulator-5556", "avd": "b", "start": t0 + 200, "end": nil, "before_mb": nil, "uptime_hours": nil,
			"why": nil, "boot_seconds": nil, "outcome": "unknown", "after_mb": nil},
		{"serial": "emulator-5554", "avd": "a", "start": t0 + 10, "end": t0 + 100, "before_mb": 17000.0, "uptime_hours": 25.5,
			"why": "automatic sweep", "boot_seconds": 90.0, "outcome": "recycled", "after_mb": 4000.0},
		{"serial": "emulator-5558", "avd": "c", "start": nil, "end": t0 + 50, "before_mb": 9000.0, "uptime_hours": nil,
			"why": nil, "boot_seconds": 540.0, "outcome": "failed", "after_mb": nil},
	})

	rows, _ = restartHistory(e, tailJSONLines(e.eventsPath(), 1<<20), nil, t0+300+e.Recycle.RestartSeconds)
	want(t, "a restart with no result after its time is up", rows[0]["outcome"], "unknown")
	rows, _ = restartHistory(e, tailJSONLines(e.eventsPath(), 1<<20), []Dict{{"t": t0 + 100 + 1801, "mem": Dict{"emulator-5554": 7.0}}}, now)
	want(t, "a measurement long after says nothing about the restart", rows[2]["after_mb"], nil)
	rows, due = restartHistory(e, nil, nil, now)
	if rows == nil || len(rows) != 0 || len(due) != 0 {
		t.Errorf("no events, no restarts: %#v %v", rows, due)
	}
}

func TestMemoryView(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	b := e.newBoard()
	free := func() Dict { return Dict{"state": "free", "queue": []Dict{}, "idle_s": nil, "attached": true} }
	big := e.Recycle.FootprintMB
	health := map[string]any{
		"emulator-5554": Dict{"avd": "a", "due": false, "footprint_mb": big, "measured": now - 10, "uptime": 100.0, "restarted": now - 99},
		"emulator-5556": Dict{"footprint_mb": big - 1, "measured": now - 500, "uptime": e.Recycle.UptimeSeconds - 500},
		"emulator-5558": Dict{"due": true, "restarting_until": 0.0},
		"emulator-5560": Dict{"footprint_mb": 100.0, "measured": now - 10, "restarting_until": now + 5, "uptime": "?"},
		"emulator-5562": "not an object",
	}
	since := map[string]float64{"emulator-5554": now - 77, "emulator-5560": now - 5}

	got := b.memoryView("emulator-5554", free(), health, nil, nil, since)
	want(t, "over the footprint, free and untouched: the sweep will restart it", got, Dict{
		"state": "due", "waiting": "sweep", "reasons": []string{"memory"}, "due_since": now - 77, "mb": big, "measured": now - 10,
		"age_s": 10.0, "source": "sweep", "uptime_s": 110.0, "avd": "a", "restarting_until": nil, "restarted": now - 99, "last_restart": nil,
	})
	held := free()
	held["state"] = "held"
	want(t, "held", b.memoryView("emulator-5554", held, health, nil, nil, since)["waiting"], "in_use")
	recent := free()
	recent["idle_s"] = e.Recycle.QuietSeconds - 1
	want(t, "used a moment ago", b.memoryView("emulator-5554", recent, health, nil, nil, since)["waiting"], "wanted")
	recent["idle_s"] = e.Recycle.QuietSeconds
	want(t, "quiet long enough", b.memoryView("emulator-5554", recent, health, nil, nil, since)["waiting"], "sweep")
	queued := free()
	queued["queue"] = []Dict{{"name": "s1"}}
	want(t, "someone is in line for it", b.memoryView("emulator-5554", queued, health, nil, nil, since)["waiting"], "wanted")
	write(t, e.queuesPath(), fmt.Sprintf(`{"build-slot": [{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": %[1]f, "seen": %[1]f, "emulators": ["emulator-5554"]}]}`, now))
	want(t, "a build in line is for it", e.newBoard().memoryView("emulator-5554", recent, health, nil, nil, since)["waiting"], "wanted")

	got = b.memoryView("emulator-5556", free(), health, nil, nil, since)
	want(t, "up a day by now, though not when measured", got["reasons"], []string{"uptime"})
	want(t, "uptime now", got["uptime_s"], e.Recycle.UptimeSeconds)
	want(t, "no AVD known", got["avd"], nil)
	want(t, "never restarted", got["restarted"], nil)

	// The fresher of the sweep's reading and the dashboard's own wins; a tie goes to the sweep.
	own := map[string]reading{"emulator-5556": {mb: 5, t: now - 499, uptime: 7, avd: "mine"}}
	got = b.memoryView("emulator-5556", free(), health, own, nil, since)
	want(t, "own, newer", []any{got["source"], got["mb"], got["state"], got["uptime_s"], got["avd"]}, []any{"dashboard", 5, "ok", 506.0, "mine"})
	own["emulator-5556"] = reading{mb: 5, t: now - 500}
	want(t, "own, same age", b.memoryView("emulator-5556", free(), health, own, nil, since)["source"], "sweep")

	got = b.memoryView("emulator-5558", free(), health, nil, nil, since)
	want(t, "not measured since its restart: the sweep's flag is all there is",
		[]any{got["state"], got["reasons"], got["mb"], got["measured"], got["age_s"], got["source"], got["uptime_s"]},
		[]any{"due", []string{}, nil, nil, nil, nil, nil})
	got = b.memoryView("emulator-5562", free(), health, nil, nil, since)
	want(t, "nothing known", []any{got["state"], got["waiting"]}, []any{"unknown", nil})

	got = b.memoryView("emulator-5560", free(), health, nil, nil, since)
	want(t, "restarting", []any{got["state"], got["restarting_until"], got["due_since"], got["uptime_s"]}, []any{"restarting", now + 5, nil, nil})

	failed := []Dict{{"serial": "emulator-5556", "outcome": "recycled", "end": now}, {"serial": "emulator-5554", "outcome": "failed", "end": now - 10},
		{"serial": "emulator-5554", "outcome": "recycled", "end": now - 5000}}
	got = b.memoryView("emulator-5554", free(), health, nil, failed, since)
	want(t, "measured since the failed restart: it is back", got["state"], "due")
	want(t, "its latest restart", got["last_restart"], failed[1])
	failed[1]["end"] = now - 9
	want(t, "not measured since", b.memoryView("emulator-5554", free(), health, nil, failed, since)["state"], "failed")
	failed[1]["end"] = now - 10
	detached := free()
	detached["attached"] = false
	want(t, "not attached since", b.memoryView("emulator-5554", detached, health, nil, failed, since)["state"], "failed")
	unknown := free()
	unknown["attached"] = nil
	want(t, "adb did not say", b.memoryView("emulator-5554", unknown, health, nil, failed, since)["state"], "due")
}

func TestBucketEdges(t *testing.T) {
	size, edges := bucketEdges(0, 48*300)
	want(t, "48 five-minute buckets fit", size, 300)
	want(t, "from the first to the one holding the end", []int{len(edges), edges[0], edges[48]}, []int{49, 0, 14400})
	size, _ = bucketEdges(0, 48*300+1)
	want(t, "one second more needs the next size", size, 600)
	size, _ = bucketEdges(0, 48*1800+1)
	want(t, "the largest", size, 3600)
	size, edges = bucketEdges(0, 100*3600)
	want(t, "past the largest, more buckets", []int{size, len(edges)}, []int{3600, 101})
	_, edges = bucketEdges(599.9, 900)
	want(t, "the first bucket starts at or before the start", edges, []int{300, 600, 900})
	_, edges = bucketEdges(600, 600.9)
	want(t, "a start on an edge", edges, []int{600})
	_, edges = bucketEdges(1_800_000_000-0.0000002, 1_800_000_000) // the nearest time before an edge
	want(t, "just short of an edge", edges, []int{1_800_000_000 - 300, 1_800_000_000})
}

func TestIdleStretches(t *testing.T) {
	seen := func(pairs ...float64) []observation {
		var out []observation
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, observation{t: pairs[i], idle: pairs[i+1] == 1})
		}
		return out
	}
	if got := idleStretches(nil, 100); len(got) != 0 {
		t.Errorf("nothing seen: %v", got)
	}
	if got := idleStretches(seen(0, 0, 30, 0), 60); len(got) != 0 {
		t.Errorf("never idle: %v", got)
	}
	record := seen(0, 1, 30, 1, 60, 0, 90, 1, 90+dashGapSeconds+1, 1, 300, 1)
	want(t, "ended by use, cut at a gap, and still open", idleStretches(record, 300+dashGapSeconds),
		[]stretch{{0, 60, false}, {90, 90, false}, {271, 300 + dashGapSeconds, true}})
	want(t, "not seen lately: it ends where it was last seen", idleStretches(record, 300+dashGapSeconds+1)[2], stretch{271, 300, false})
	want(t, "a gap of exactly the limit joins", idleStretches(seen(0, 1, dashGapSeconds, 0), 1000), []stretch{{0, dashGapSeconds, false}})
}

func TestIdleHistory(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now // a multiple of every bucket size
	empty := idleHistory(e, nil, now)
	want(t, "no samples", empty, Dict{"interval_s": dashSampleSeconds, "now": now, "samples": 0, "history_since": nil,
		"build_since": nil, "build_own_since": nil, "emu_since": nil, "emulators": []string{}, "bucket_s": nil, "buckets": []Dict{}})

	samples := []Dict{
		{"t": now - 400, "free": 1.0, "queued": 0.0, "emu": Dict{"emulator-5556": "held", "emulator-5554": "free"}},
		{"t": now - 370, "free": 2.0, "queued": 1.0, "emu": Dict{"emulator-5556": "parked", "emulator-5554": "free"}},
		{"t": now - 340, "free": 0.0, "queued": 3.0},           // adb did not answer
		{"t": now - 310, "emu": Dict{"emulator-5554": "held"}}, // ps did not answer
		{"t": now - 280, "free": 1.0, "queued": 1.0, "emu": Dict{"emulator-5554": "lapsed"}},
		{"t": now - 20, "free": 1.0, "queued": 1.0, "emu": Dict{}},
	}
	got := idleHistory(e, samples, now)
	want(t, "since", []any{got["samples"], got["history_since"], got["build_since"], got["build_own_since"], got["emu_since"], got["bucket_s"]},
		[]any{6, now - 400, now - 400, now - 400, now - 400, 300})
	want(t, "emulators", got["emulators"], []string{"emulator-5554", "emulator-5556"})
	want(t, "buckets", got["buckets"], []Dict{
		{"t": int(now) - 600, "end": now - 300, "build": Dict{"avg_s": 60.0, "n": 1, "free_while_queued_s": 30.0},
			// 5554 was idle from -400 until used at -310; 5556 from -370, last seen then
			"emu": Dict{"avg_s": 45.0, "n": 2, "units": 2}},
		// Build slots: idle at -280, then nothing for longer than a gap, and idle again
		// from -20 to now. The minute before -280 counts as free while queued; the time
		// before -20 does not, across a gap.
		{"t": int(now) - 300, "end": now, "build": Dict{"avg_s": 10.0, "n": 2, "free_while_queued_s": 60.0},
			"emu": Dict{"avg_s": 0.0, "n": 1, "units": 1}},
		{"t": int(now), "end": now, "build": nil, "emu": nil},
	})

	// The tuner's log fills in the time before the dashboard was watching.
	clock := func(ago float64) string { return localTime(now - ago).Format("15:04:05") }
	write(t, e.tunePath(), fmt.Sprintf(`{"t": %q, "builds": 4, "limit": 4, "queued": 2}
{"t": %q, "builds": 3, "limit": 4, "queued": 2}
{"t": %q, "builds": 3, "limit": 4, "queued": 2}
{"t": %q, "builds": 3, "limit": 4, "queued": 0}
{"t": %q, "builds": 4, "limit": 4, "queued": 0}
{"t": %q, "builds": 1, "limit": 4, "queued": 0}
`, clock(700), clock(640), clock(520), clock(402), clock(401), clock(60)))
	got = idleHistory(e, samples, now)
	want(t, "builds are known from the tuner's first line", got["build_since"], now-700)
	want(t, "the dashboard's own record starts later", got["build_own_since"], now-400)
	// Only lines more than a second older than the first sample are used: the busy line
	// at -401 is not, so the idle stretch from -640 runs on into the dashboard's own record.
	buckets := got["buckets"].([]Dict)
	want(t, "before the dashboard watched", buckets[0], Dict{"t": int(now) - 900, "end": now - 600,
		"build": Dict{"avg_s": 40.0, "n": 1, "free_while_queued_s": 60.0}, "emu": nil})
	want(t, "the two records joined", buckets[1]["build"], Dict{"avg_s": 300.0, "n": 1, "free_while_queued_s": 150.0})
	want(t, "later lines are left to the dashboard's own samples", buckets[2]["build"], Dict{"avg_s": 10.0, "n": 2, "free_while_queued_s": 60.0})
	write(t, e.tunePath(), fmt.Sprintf(`{"t": %q, "builds": 4, "queued": 2}`+"\n"+`{"t": %q, "builds": 3, "limit": 4, "queued": 2}`+"\n", clock(700), clock(640)))
	want(t, "a line that cannot be read drops the backfill", idleHistory(e, samples, now)["build_since"], now-400)
}

func TestWaitHistory(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	write(t, e.queuesPath(), fmt.Sprintf(`{"emulator-5554": [{"session": "sess-3", "name": "s3", "ticket": "t-live", "since": %[1]f, "seen": %[1]f}],
		"beta": [{"session": "sess-9", "name": "s9", "ticket": "t-dead", "since": %[1]f, "seen": %[1]f}]}`, now-300))
	logged(t, e,
		[3]any{now - 90000, "queued", `, "worktree": "old", "session": "s1", "ticket": "t-old"}`},
		[3]any{now - 89000, "queue-expired", `, "worktree": "old", "session": "s1"}`},
		[3]any{now - 1000, "queued", `, "worktree": "build-slot", "session": "s1", "ticket": "t-a"}`},
		[3]any{now - 950, "left-queue", `, "worktree": "build-slot", "session": "s2"}`}, // someone not in line
		[3]any{now - 900, "granted-from-queue", `, "worktree": "build-slot", "session": "s1"}`},
		[3]any{now - 800, "queued", `, "worktree": "alpha", "session": "s2", "ticket": "t-b"}`},
		[3]any{now - 700, "queued", `, "worktree": "alpha", "session": "s2", "ticket": "t-c"}`},
		[3]any{now - 650, "left-queue", `, "worktree": "alpha", "session": "s2"}`},
		[3]any{now - 600, "queued", `, "worktree": "build-slot-module", "session": "s2", "ticket": "t-l"}`},
		[3]any{now - 590, "queue-expired", `, "worktree": "build-slot-module", "session": "s2"}`},
		[3]any{now - 300, "queued", `, "worktree": "emulator-5554", "session": "s3", "ticket": "t-live"}`},
		[3]any{now - 250, "bumped", `, "worktree": "emulator-5554", "session": "s3"}`},
		[3]any{now - 200, "queued", `, "worktree": "beta", "session": "s9", "ticket": "t-dead"}`},
		[3]any{now - 100, "queued", `, "worktree": "beta"}`})
	got := waitHistory(e.newBoard(), tailJSONLines(e.eventsPath(), 1<<20))

	none := Dict{"granted": 0, "avg_s": nil, "left": 0, "expired": 0, "dropped": 0, "waiting": 0, "waiting_avg_s": nil}
	with := func(changes Dict) Dict {
		summary := Dict{}
		for key, value := range none {
			summary[key] = value
		}
		for key, value := range changes {
			summary[key] = value
		}
		return summary
	}
	want(t, "summary", got["summary"], Dict{
		"build": with(Dict{"granted": 1, "avg_s": 100.0}),
		"lane":  with(Dict{"expired": 1}),
		"emu":   with(Dict{"waiting": 1, "waiting_avg_s": 300.0}),
		// t-b went without a word when its session queued again; t-dead's session is gone
		"wt": with(Dict{"left": 1, "dropped": 2}),
	})
	row := func(kind, key, session, ticket string, queued float64, end any, outcome string, seconds any) Dict {
		return Dict{"kind": kind, "key": key, "session": session, "ticket": ticket, "queued": queued, "end": end, "outcome": outcome, "wait_s": seconds}
	}
	want(t, "still waiting first, then the latest to end; a wait a day old is left out", got["waits"], []Dict{
		row("emu", "emulator-5554", "s3", "t-live", now-300, nil, "waiting", 300.0),
		row("wt", "beta", "s9", "t-dead", now-200, nil, "dropped", nil),
		row("lane", "build-slot-module", "s2", "t-l", now-600, now-590, "expired", 10.0),
		row("wt", "alpha", "s2", "t-c", now-700, now-650, "left", 50.0),
		row("wt", "alpha", "s2", "t-b", now-800, nil, "dropped", nil),
		row("build", "build-slot", "s1", "t-a", now-1000, now-900, "granted", 100.0),
	})
	want(t, "bucket size", got["bucket_s"], 300)
	buckets := got["buckets"].([]Dict)
	want(t, "buckets", len(buckets), 5)
	want(t, "before the grant", buckets[0], Dict{"t": int(now) - 1200, "end": now - 900, "build": nil, "lane": nil, "emu": nil, "wt": nil})
	want(t, "the grant, at the bucket's first second", buckets[1], Dict{"t": int(now) - 900, "end": now - 600,
		"build": Dict{"avg_s": 100.0, "n": 1}, "lane": nil, "emu": nil, "wt": nil})
	want(t, "the bucket that has only begun", buckets[4]["end"], now)

	write(t, e.eventsPath(), "")
	got = waitHistory(e.newBoard(), nil)
	want(t, "no events", []any{got["waits"], got["buckets"], got["bucket_s"]}, []any{[]Dict{}, []Dict{}, nil})
}

func TestTuneHistory(t *testing.T) {
	d, _, _ := dash(t)
	e := d.e
	if got := tuneHistory(e, dashTuneWindow); got == nil || len(got) != 0 {
		t.Errorf("no log: %#v", got)
	}
	clocks := func(samples []*ordered) []any {
		out := []any{}
		for _, sample := range samples {
			out = append(out, sample.at["t"], sample.at["ago"])
		}
		return out
	}
	write(t, e.tunePath(), `{"t": "00:05:00", "builds": 9}
{"t": "23:58:00", "builds": 1}
{"t": "noon", "builds": 2}
{"t": 2359, "builds": 3}
{"t": "23:59:00", "idle": 12.5, "builds": 4}
{"t": "00:00:30", "builds": 5}
{"t": "00:01:00", "builds": 6}
{"t": "00:01:30", "bui`)
	got := tuneHistory(e, dashTuneWindow)
	want(t, "across midnight, oldest first, up to the line that is from another day", clocks(got),
		[]any{"23:58:00", 180, "23:59:00", 120, "00:00:30", 30, "00:01:00", 0})
	line, _ := json.Marshal(got[1])
	want(t, "a line keeps its fields in order, with ago after them", string(line), `{"t":"23:59:00","idle":12.5,"builds":4,"ago":120}`)
	want(t, "a shorter window", clocks(tuneHistory(e, 120)), []any{"23:59:00", 120, "00:00:30", 30, "00:01:00", 0})
	want(t, "a window ends before the line just outside it", clocks(tuneHistory(e, 119)), []any{"00:00:30", 30, "00:01:00", 0})

	write(t, e.tunePath(), `{"t": "10:00:00"}`+"\n"+`{"t": "09:00:00"}`+"\n"+`{"t": "10:30:00"}`+"\n"+`{"t": "10:31:00"}`+"\n")
	want(t, "it stops where the clock stops running backwards", clocks(tuneHistory(e, dashTuneWindow)),
		[]any{"09:00:00", 5460, "10:30:00", 60, "10:31:00", 0})
	write(t, e.tunePath(), `{"t": "10:00:00"}`+"\n"+`{"t": "10:01"}`+"\n")
	if got := tuneHistory(e, dashTuneWindow); len(got) != 0 {
		t.Errorf("a last line with no clock gives nothing to count back from: %v", clocks(got))
	}
}

func TestTuneLaneShareAndLatest(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	clock := func(ago float64) string { return localTime(now - ago).Format("15:04:05") }
	write(t, e.tunePath(), fmt.Sprintf(`{"t": %q, "builds": 3, "limit": 4, "queued": 0, "idle": 50.0, "load1": 7.5}
{"t": %q, "builds": 1, "limit": 4, "queued": 0, "idle": 50.0, "load1": 7.5}
{"t": %q, "limit": 5}
`, clock(240), clock(120), clock(0)))
	modified := time.Unix(int64(now)-30, 0)
	if err := os.Chtimes(e.tunePath(), modified, modified); err != nil {
		t.Fatal(err)
	}
	// The log's last line was written 30s ago, so its lines are from -270, -150 and -30.
	write(t, d.history.path, fmt.Sprintf(`{"t": %.1f, "lane": 2}`+"\n"+`{"t": %.1f, "free": 1}`+"\n"+`{"t": %.1f, "lane": 2}`+"\n"+`{"t": %.1f, "lane": 1}`+"\n",
		now-275, now-200, now-155, now-91))
	if err := d.history.load(); err != nil {
		t.Fatal(err)
	}
	got := state(t, d)
	tune := at(t, got, "tune").([]any)
	want(t, "lines", len(tune), 3)
	want(t, "the lane's share comes from the nearest sample", []any{at(t, tune, 0, "lane"), at(t, tune, 0, "general")}, []any{2.0, 1.0})
	want(t, "and is never more than the builds counted", []any{at(t, tune, 1, "lane"), at(t, tune, 1, "general")}, []any{1.0, 0.0})
	want(t, "no sample within a minute: none in the lane", []any{at(t, tune, 2, "lane"), at(t, tune, 2, "general")}, []any{0.0, 0.0})
	want(t, "latest", at(t, got, "header", "tune_latest"), map[string]any{"t": clock(0), "limit": 5.0, "ago": 0.0, "lane": 0.0, "general": 0.0, "age_s": 30.0})
	if _, aged := tune[2].(map[string]any)["age_s"]; aged {
		t.Error("only the header's copy of the latest line carries its age")
	}
}

func TestSampleHistoryFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samples.jsonl")
	now := 1_800_000_000.0
	h := &sampleHistory{path: path, now: func() float64 { return now }}
	if err := h.load(); err != nil || len(h.all()) != 0 {
		t.Fatalf("no file, no samples: %v %v", err, h.all())
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("loading created the file")
	}
	kept := fmt.Sprintf(`{"t": %.1f, "free": 1, "emu": {"emulator-5554": "held"}}`, now-dashHistorySeconds)
	write(t, path, fmt.Sprintf(`{"t": %.1f, "free": 0}`, now-dashHistorySeconds-0.1)+"\n"+`{"free": 3}`+"\n"+`{"t": "noon"}`+"\n"+kept+"\n"+`{"t": 17`)
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	want(t, "the sample a day old to the second is kept, the older and the unreadable are not", h.all(),
		[]Dict{{"t": now - dashHistorySeconds, "free": 1.0, "emu": Dict{"emulator-5554": "held"}}})
	text, _ := os.ReadFile(path)
	want(t, "the file is trimmed to match, its lines as they were", string(text), kept+"\n")

	sample := []field{F("t", round1(now)), F("limit", 4), F("emu", []field{F("emulator-5556", "free"), F("emulator-5554", "held")}), F("mem", []field{})}
	if err := h.add(sample); err != nil {
		t.Fatal(err)
	}
	text, _ = os.ReadFile(path)
	added := `{"t": 1800000000.0, "limit": 4, "emu": {"emulator-5556": "free", "emulator-5554": "held"}, "mem": {}}`
	want(t, "a sample is appended as the original wrote it", string(text), kept+"\n"+added+"\n")
	want(t, "and is in memory as it would be read back", h.all()[1]["limit"], 4.0)

	// About hourly the file is trimmed again.
	now += 1
	h.appended = dashTrimEvery - 1
	if err := h.add([]field{F("t", round1(now))}); err != nil {
		t.Fatal(err)
	}
	text, _ = os.ReadFile(path)
	want(t, "trimmed on the 120th sample", string(text), added+"\n"+`{"t": 1800000001.0}`+"\n")
	want(t, "in memory too", len(h.all()), 2)
}

func TestEmptyBoardShape(t *testing.T) {
	d, w, said := dash(t)
	e, now := d.e, w.machine.now
	got := state(t, d)
	for _, list := range []string{"warnings", "builds", "build_queue", "lane_queue", "emulators", "worktrees", "events", "tune", "restarts"} {
		if value, ok := at(t, got, list).([]any); !ok || len(value) != 0 {
			t.Errorf("%s is an empty list on an empty board, not %#v", list, at(t, got, list))
		}
	}
	want(t, "header", at(t, got, "header"), map[string]any{
		"builds_running": 0.0, "general_running": 0.0, "build_limit": 4.0, "free_slots": 4.0, "builds_starting": 0.0, "build_queue": 0.0,
		"lane_running": 0.0, "lane_slots": 1.0, "lane_free": 1.0, "lane_queue": 0.0, "heavy_modules": []any{}, "sessions_live": 3.0,
		"tuner_running": false, "tuner_pids": []any{}, "tune_latest": nil,
	})
	want(t, "constants", at(t, got, "constants"), map[string]any{
		"ttl_s": 1800.0, "offer_s": 600.0, "queue_ttl_s": 1200.0, "parked_emulator_ttl_s": 300.0, "emulator_claim_s": 120.0, "cache_s": 5.0,
		"boost_idle_s": 600.0, "boost_max_overtakes": 2.0, "recycle_footprint_mb": 16384.0, "recycle_uptime_s": 86400.0,
		"recycle_quiet_s": 600.0, "recycle_s": 600.0, "memory_probe_s": 120.0, "cpus": float64(runtime.NumCPU()),
	})
	want(t, "memory", at(t, got, "memory"), map[string]any{"t": []any{}, "series": map[string]any{}, "since": nil, "interval_s": 120.0, "threshold_mb": 16384.0})
	want(t, "idle buckets", at(t, got, "idle", "buckets"), []any{})
	want(t, "idle bucket size", at(t, got, "idle", "bucket_s"), nil)
	want(t, "waits", at(t, got, "waits", "waits"), []any{})
	want(t, "probes", at(t, got, "probes"), map[string]any{"builds": true, "adb": true})
	want(t, "generated", at(t, got, "generated_at"), now)
	want(t, "compute time", at(t, got, "compute_ms"), 0.0)
	if _, failed := got["error"]; failed {
		t.Errorf("a good board carries no error: %v", got["error"])
	}
	if len(*said) != 0 {
		t.Errorf("nothing to report: %v", *said)
	}
	left, _ := os.ReadDir(e.Dir)
	if len(left) != 0 {
		t.Errorf("looking at an empty board left files behind: %v", left)
	}
}

// TestDiskAndMergedWorktrees: the page is told how much disk is free, why builds are
// held when they are, how far a clean-up has got, and which merged worktrees wait.
func TestDiskAndMergedWorktrees(t *testing.T) {
	d, w, _ := dash(t)
	e := d.e
	next := func() map[string]any { // past the cache
		w.Sleep(dashCacheSeconds)
		return state(t, d)
	}
	got := state(t, d)
	want(t, "room on the disk", at(t, got, "disk"), map[string]any{"free_bytes": float64(500 << 30), "total_bytes": float64(1000 << 30),
		"critical_bytes": float64(20 << 30), "critical": false, "cleaning": false, "progress": "", "hold": "",
		"trend": "", "ledger": []any{}, "ledger_at": float64(0)})
	want(t, "nothing merged is a list, not null", at(t, got, "merged"), []any{})

	w.free = 20 << 30
	want(t, "exactly at the threshold is not under it", at(t, next(), "disk", "hold"), "")
	w.free--
	got = next()
	want(t, "under the threshold", []any{at(t, got, "disk", "critical"), at(t, got, "disk", "cleaning")}, []any{true, false})
	if hold := at(t, got, "disk", "hold").(string); !strings.Contains(hold, "critically low: 20.0 GB free") {
		t.Errorf("builds are held, and why: %q", hold)
	}

	// A clean-up that is running holds builds even once there is room again.
	w.free = 500 << 30
	write(t, e.cleanupPath(), fmt.Sprintf(`{"pid": 4242, "started": %f, "step": "old worktrees", "last": "[7/9] x"}`, w.machine.now-120))
	got = next()
	want(t, "a clean-up under way", []any{at(t, got, "disk", "critical"), at(t, got, "disk", "cleaning"), at(t, got, "disk", "progress")},
		[]any{false, true, "running for 2m, on old worktrees: [7/9] x"})
	if hold := at(t, got, "disk", "hold").(string); !strings.Contains(hold, "clean-up is running") {
		t.Errorf("builds are held while it runs: %q", hold)
	}
	w.dead[4242] = true
	got = next()
	want(t, "a clean-up that has ended", []any{at(t, got, "disk", "cleaning"), at(t, got, "disk", "progress"), at(t, got, "disk", "hold")}, []any{false, "", ""})

	e.Disk.CriticalGB, w.free = 0, 1
	got = next()
	want(t, "the check turned off holds nothing", []any{at(t, got, "disk", "critical_bytes"), at(t, got, "disk", "hold")}, []any{0.0, ""})

	write(t, e.mergedPath(), `[{"pr": 41, "repo": "/clone", "path": "/w/rigel/", "branch": "b1", "head": "abc", "since": 1799999100, "waiting": "in use by session s1"},
		{"pr": 42, "repo": "/clone", "path": "/w/deneb", "branch": "b2", "head": "def", "since": 1799999970, "partial": true}]`)
	want(t, "the worktrees in line, in order", at(t, next(), "merged"), []any{
		map[string]any{"name": "rigel", "path": "/w/rigel/", "pr": 41.0, "since": 1799999100.0, "waiting": "in use by session s1", "partial": false},
		map[string]any{"name": "deneb", "path": "/w/deneb", "pr": 42.0, "since": 1799999970.0, "waiting": "", "partial": true}})
}

// TestPageShowsDiskAndMergedWorktrees: the page reads the keys the state carries. (The
// page's script is not run here; this catches a key renamed on one side only.)
func TestPageShowsDiskAndMergedWorktrees(t *testing.T) {
	page := string(dashboardPage)
	for _, piece := range []string{`id="hold"`, `id="merged-title"`, `id="merged"`, `id="merged-def"`, "renderMerged(d);", "concat(sumMerged(d))",
		"renderHold(d);", "diskTile(d),",
		"k.free_bytes", "k.total_bytes", "k.critical_bytes", "k.hold", "k.cleaning", "k.progress",
		"w.name", "w.pr", "w.since", "w.waiting", "w.partial", "w.path",
		`id="sec-space"`, `id="tog-space"`, `id="chev-space"`, `id="body-space"`, `id="sum-space"`, `id="space-def"`,
		`{id: "space", render: renderSpace, summary: sumSpace}`, "k.trend", "k.ledger", "k.ledger_at", "r.path", "r.gb", "r.change"} {
		if !strings.Contains(page, piece) {
			t.Errorf("the page lacks %q", piece)
		}
	}
}

// TestPageOpensAnEmulatorToItsRestartsAndMemory: an emulator's restarts and memory
// history are under its row, not in sections of their own, and read the keys the state
// carries. (The page's script is not run here.)
func TestPageOpensAnEmulatorToItsRestartsAndMemory(t *testing.T) {
	page := string(dashboardPage)
	for _, piece := range []string{`row.addEventListener("click", () => toggleEmulator(r.key))`, `"aria-expanded": String(open)`,
		`emulatorDetail(d, r, W)`, `(d.restarts || []).filter(x => x.serial === serial)`, `m.series[serial]`, "m.threshold_mb", "m.interval_s",
		`restartsTable(gone, true)`, `out.concat(sumRestarts(d), sumMemory(d))`, `"atc-board-open-emulators"`} {
		if !strings.Contains(page, piece) {
			t.Errorf("the page lacks %q", piece)
		}
	}
	for _, gone := range []string{`id="sec-restarts"`, `id="sec-memory"`, `{id: "restarts"`, `{id: "memory"`, `$("mem-svg")`} {
		if strings.Contains(page, gone) {
			t.Errorf("the page still has %q", gone)
		}
	}
}

// TestPageKeepsTheLaneWithBuildsAndMergedWithWorktrees: the module-build lane is drawn in
// the builds section and the merged worktrees in the worktrees section; neither has a
// section of its own, which the page's start-up would look for and fail on.
func TestPageKeepsTheLaneWithBuildsAndMergedWithWorktrees(t *testing.T) {
	page := string(dashboardPage)
	for _, piece := range []string{`id="lane-title"`, `id="lane-note"`, `id="lane"`, "renderLane(d, lane);", "concat(sumLane(d))", "d.lane_queue"} {
		if !strings.Contains(page, piece) {
			t.Errorf("the page lacks %q", piece)
		}
	}
	for _, gone := range []string{`id="sec-lane"`, `id="sec-merged"`, `{id: "lane"`, `{id: "merged"`} {
		if strings.Contains(page, gone) {
			t.Errorf("the page still has %q", gone)
		}
	}
	builds := page[strings.Index(page, `<section id="sec-builds">`):strings.Index(page, `<section id="sec-emulators">`)]
	worktrees := page[strings.Index(page, `<section id="sec-worktrees">`):strings.Index(page, `<section id="sec-space">`)]
	if !strings.Contains(builds, `id="lane"`) || !strings.Contains(worktrees, `id="merged"`) {
		t.Errorf("the lane is not in the builds section, or the merged worktrees not in the worktrees section")
	}
}

// TestPageSummariesAndLoad: the space summary reads the disk's size, the events summary
// counts warnings and errors, and load is explained against the core count the state carries.
func TestPageSummariesAndLoad(t *testing.T) {
	page := string(dashboardPage)
	for _, piece := range []string{`sizeText(k.total_bytes - k.free_bytes) + " / " + sizeText(k.total_bytes) + " used"`,
		`WARNING_EVENTS.includes(e.event)`, `ERROR_EVENTS.includes(e.event)`, `d.constants.cpus`, `id="tune-def"`, `$("tune-def").textContent`,
		`title: loadText(d)`} {
		if !strings.Contains(page, piece) {
			t.Errorf("the page lacks %q", piece)
		}
	}
	if strings.Contains(page, `" stop-blocks in the last hour"`) {
		t.Error("the events summary still counts denials and stop-blocks")
	}
}

func TestEventsNewestFirstAsLogged(t *testing.T) {
	d, _, _ := dash(t)
	text := ""
	for i := 0; i < dashEventCount+5; i++ {
		text += fmt.Sprintf(`{"t": "2026-12-07T10:00:00", "event": "deny", "what": "<b> & %d", "n": 1.50, "session": "s"}`+"\n", i)
	}
	write(t, d.e.eventsPath(), text+`{"t": "2026-12-07T10:00:01", "event": "to`)
	body := string(d.state())
	if !strings.Contains(body, `"events":[{"t":"2026-12-07T10:00:00","event":"deny","what":"<b> & 104","n":1.50,"session":"s"},{`) {
		t.Errorf("the latest whole event comes first, its fields in the order and form logged: %.300s", body[strings.Index(body, `"events"`):])
	}
	want(t, "the last hundred", len(at(t, state(t, d), "events").([]any)), dashEventCount)
	want(t, "the oldest shown", at(t, state(t, d), "events", dashEventCount-1, "what"), "<b> & 5")
}

func TestProbesKeepTheLastAnswer(t *testing.T) {
	d, w, _ := dash(t)
	w.failing["ps"] = true
	got := state(t, d)
	want(t, "builds unknown", []any{at(t, got, "header", "builds_running"), at(t, got, "header", "general_running"), at(t, got, "header", "free_slots"),
		at(t, got, "header", "lane_running"), at(t, got, "header", "lane_free"), at(t, got, "header", "tuner_running")},
		[]any{nil, nil, nil, nil, nil, nil})
	want(t, "the tuner's pids stay a list", at(t, got, "header", "tuner_pids"), []any{})
	want(t, "the rest of the header is there", at(t, got, "header", "build_limit"), 4.0)
	want(t, "probes", at(t, got, "probes"), map[string]any{"builds": false, "adb": true})
	want(t, "warnings", at(t, got, "warnings"), []any{
		"ps (running builds) failed (ps timed out); no earlier result to show",
		"ps (tuner) failed (ps timed out); no earlier result to show"})
	if _, err := d.sampleOnce(0); err != nil {
		t.Fatal(err)
	}
	line, _ := os.ReadFile(d.history.path)
	want(t, "a sample leaves out what was not seen", string(line), `{"t": 1800000000.0, "emu": {}}`+"\n")

	w.failing["ps"] = false
	w.builds["/w/one"] = 7
	w.machine.now += dashCacheSeconds
	want(t, "seen", at(t, state(t, d), "header", "builds_running"), 1.0)

	w.failing["ps"] = true
	delete(w.builds, "/w/one")
	w.machine.now += 7
	got = state(t, d)
	want(t, "the last answer stands in", at(t, got, "header", "builds_running"), 1.0)
	want(t, "marked as not fresh", at(t, got, "probes", "builds"), false)
	want(t, "and its age given", at(t, got, "warnings", 0), "ps (running builds) failed (ps timed out); showing the result from 7s ago")
}

func TestTunerIsEitherImplementation(t *testing.T) {
	d, w, _ := dash(t)
	for listing, pids := range map[string][]any{
		"": {},
		"  501 /usr/bin/Python -I tune.py\n  502 vim tune.py\n":                                        {"501"},
		"  7 /Users/x/panopticon atc serve\n  8 panopticon atc served\n  9 panopticon atc dashboard\n": {"7"},
		" 11 python3 /x/tune.py\n 12 /bin/panopticon atc serve\n":                                      {"11", "12"},
	} {
		w.processes = listing
		w.machine.now += dashCacheSeconds
		got := state(t, d)
		want(t, "pids for "+listing, at(t, got, "header", "tuner_pids"), pids)
		want(t, "running for "+listing, at(t, got, "header", "tuner_running"), len(pids) > 0)
	}
}

func TestSnapshotIsCachedAndGoesStaleOnFailure(t *testing.T) {
	d, w, said := dash(t)
	first := d.state()
	w.builds["/w/one"] = 7
	w.machine.now += dashCacheSeconds - 0.5
	if second := d.state(); string(second) != string(first) {
		t.Error("within the cache window the same snapshot is served")
	}
	w.machine.now += 0.5
	got := state(t, d)
	want(t, "rebuilt once the window is over", at(t, got, "header", "builds_running"), 1.0)
	generated := at(t, got, "generated_at")

	// A board that cannot be worked out: the last good one is served, marked with the error.
	w.machine.now += dashCacheSeconds
	working := d.e.World
	d.e.World = panicking{working, func() { panic("the process table is gone") }}
	got = state(t, d)
	want(t, "the board is the last good one", at(t, got, "generated_at"), generated)
	want(t, "with the error", at(t, got, "error"), "the process table is gone")
	if _, snapshot := d.refresh(); snapshot != nil {
		t.Error("a stale snapshot is not one to sample")
	}
	if last, err := d.sampleOnce(0); err != nil || last != 0 {
		t.Errorf("nothing is sampled from a stale snapshot: %v %v", last, err)
	}
	if len(*said) != 1 || !strings.Contains((*said)[0], "snapshot failed") {
		t.Errorf("the failure is logged once, not on every poll: %v", *said)
	}
	d.e.World = working
	w.machine.now += dashCacheSeconds
	got = state(t, d)
	if _, failed := got["error"]; failed || at(t, got, "generated_at") == generated {
		t.Errorf("the next good board replaces it: %v", got["error"])
	}
}

// panicking is a machine whose commands blow up.
type panicking struct {
	World
	run func()
}

func (p panicking) Run(time.Duration, ...string) (string, error) {
	p.run()
	return "", nil
}

func TestFirstSnapshotFailing(t *testing.T) {
	d, _, _ := dash(t)
	d.e.World = panicking{d.e.World, func() { panic(errors.New("no ps")) }}
	want(t, "no board yet", state(t, d), map[string]any{"generated_at": nil, "error": "no ps"})
}

func TestSamplesCarryBoardAndMemory(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	w.devices = []string{"emulator-5554", "emulator-5556"}
	w.builds["/w/one"] = 7
	write(t, e.leasesPath(), fmt.Sprintf(`{"emulator-5556": {"session": "sess-1", "name": "s1", "last_seen": %f}}`, now))
	write(t, e.healthPath(), fmt.Sprintf(`{"emulator-5554": {"avd": "pix", "due": false, "footprint_mb": 900, "measured": %f, "uptime": 50}}`, now-60))
	if taken := d.memory.take(); taken != nil {
		t.Fatalf("nothing measured yet: %v", taken)
	}
	last, err := d.sampleOnce(0)
	if err != nil || last != now {
		t.Fatalf("the first sample: %v %v", last, err)
	}
	board := `"limit": 4, "builds": 1, "free": 3, "queued": 0, "lane": 0, "lane_free": 1, "lane_q": 0, "emu": {"emulator-5554": "free", "emulator-5556": "held"}`
	text, _ := os.ReadFile(d.history.path)
	want(t, "the sample", string(text), `{"t": 1800000000.0, `+board+"}\n")
	if again, _ := d.sampleOnce(last); again != last {
		t.Error("a snapshot is sampled once")
	}
	w.machine.now += dashCacheSeconds - 1
	if again, _ := d.sampleOnce(last); again != last {
		t.Error("the cached snapshot is not sampled again")
	}

	// Two emulator processes; only the one whose AVD adb names can be matched is measured.
	w.emulators = "777 01:00:00 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd pix -port 5554\n" +
		"778 02:00 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd other -port 5556\n"
	w.avds["emulator-5554"] = "pix\nOK\n"
	w.top = "MEM\n2G+\n"
	w.machine.now += 1
	if err := d.memory.measure(e); err != nil {
		t.Fatal(err)
	}
	measured := w.machine.now
	w.machine.now += 4.25
	if last, err = d.sampleOnce(last); err != nil || last != w.machine.now {
		t.Fatalf("the second sample: %v %v", last, err)
	}
	text, _ = os.ReadFile(d.history.path)
	want(t, "the next sample carries the measurement", strings.Split(string(text), "\n")[1], `{"t": 1800000009.2, `+board+`, "mem": {"emulator-5554": 2048}}`)
	if taken := d.memory.take(); taken != nil {
		t.Errorf("a measurement is written once: %v", taken)
	}
	w.machine.now += dashCacheSeconds
	got := state(t, d)
	memory := at(t, got, "emulators", 0, "memory").(map[string]any)
	want(t, "the dashboard's reading is the fresher", []any{memory["source"], memory["mb"], memory["measured"], memory["uptime_s"], memory["state"]},
		[]any{"dashboard", 2048.0, measured, 3600 + 4.25 + dashCacheSeconds, "ok"})
	want(t, "the other emulator was not measured", at(t, got, "emulators", 1, "memory", "state"), "unknown")
	want(t, "the chart", at(t, got, "memory"), map[string]any{"t": []any{1800000009.2}, "series": map[string]any{"emulator-5554": []any{2048.0}},
		"since": 1800000009.2, "interval_s": 120.0, "threshold_mb": 16384.0})

	// A pass that fails keeps the last readings.
	w.failing["ps"] = true
	if err := d.memory.measure(e); err == nil {
		t.Error("a failed pass is reported")
	}
	want(t, "the readings stand", d.memory.current()["emulator-5554"].mb, 2048)

	// A restarted dashboard reads its record back.
	again := e.newDashboard(func(string) {})
	want(t, "read back", len(again.history.all()), 2)
}

func TestDashboardLeavesATCStateAlone(t *testing.T) {
	d, w, _ := dash(t)
	e, now := d.e, w.machine.now
	w.devices = []string{"emulator-5554"}
	// A board with work pending that ATC itself would save and log: an expired offer, an
	// emulator turn not taken, grants and lane builds that have ended, a boost to give.
	write(t, e.leasesPath(), fmt.Sprintf(`{"emulator-5556": {"session": "sess-9", "name": "gone", "last_seen": %f}}`, now-5000))
	write(t, e.queuesPath(), fmt.Sprintf(`{
		"build-slot": [{"session": "sess-1", "name": "s1", "ticket": "t-1", "since": 1, "seen": %[1]f, "offered": 1},
			{"session": "sess-2", "name": "s2", "ticket": "t-2", "since": 1, "seen": %[1]f},
			{"session": "sess-3", "name": "s3", "ticket": "t-3", "since": 1, "seen": %[1]f, "emulators": ["emulator-5556"]}],
		"emulator-5554": [{"session": "sess-1", "name": "s1", "ticket": "t-4", "since": 1, "seen": %[1]f, "offered": 1},
			{"session": "sess-2", "name": "s2", "ticket": "t-5", "since": 1, "seen": %[1]f}],
		"alpha": [{"session": "sess-1", "name": "s1", "ticket": "t-6", "since": 1, "seen": %[1]f, "offered": 1}]}`, now))
	write(t, e.grantsPath(), `[{"t": 1, "dir": "/w/old"}]`)
	write(t, e.lanePath(), `{"/w/old": 1}`)
	write(t, e.healthPath(), `{"emulator-5554": {"due": true}}`)
	write(t, e.tunePath(), `{"t": "10:00:00", "builds": 1, "limit": 4, "queued": 0}`+"\n")
	write(t, e.eventsPath(), `{"t": "2026-12-07T10:00:00", "event": "acquire"}`+"\n")
	if err := e.setBuildLimit(2); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]string {
		files := map[string]string{}
		entries, _ := os.ReadDir(e.Dir)
		for _, entry := range entries {
			text, _ := os.ReadFile(filepath.Join(e.Dir, entry.Name()))
			files[entry.Name()] = string(text)
		}
		return files
	}
	before := read()
	got := state(t, d)
	want(t, "the board was worked out", at(t, got, "emulators", 0, "queue", 0, "name"), "s2")
	if _, err := d.sampleOnce(0); err != nil {
		t.Fatal(err)
	}
	if err := d.memory.measure(e); err != nil {
		t.Fatal(err)
	}
	after := read()
	if _, sampled := after["dashboard-samples.jsonl"]; !sampled {
		t.Fatalf("the dashboard keeps its own samples beside the state: %v", after)
	}
	delete(after, "dashboard-samples.jsonl")
	want(t, "ATC's files", after, before)

	// The samples file goes where the environment says.
	elsewhere := filepath.Join(t.TempDir(), "mine.jsonl")
	t.Setenv("ATC_DASHBOARD_SAMPLES", elsewhere)
	other := e.newDashboard(func(string) {})
	if _, err := other.sampleOnce(0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Errorf("ATC_DASHBOARD_SAMPLES is honoured: %v", err)
	}
}

func TestDashboardHTTP(t *testing.T) {
	d, _, said := dash(t)
	get := func(method, target, host string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, nil)
		request.Host = host
		response := httptest.NewRecorder()
		d.ServeHTTP(response, request)
		return response
	}
	page := get("GET", "/", "127.0.0.1:8765")
	want(t, "the page", []any{page.Code, page.Header().Get("Content-Type"), page.Header().Get("Cache-Control")},
		[]any{200, "text/html; charset=utf-8", "no-store"})
	if body := page.Body.String(); len(body) < 10_000 || !strings.Contains(body, "api/state") || body != string(dashboardPage) {
		t.Errorf("the page is the embedded index.html (%d bytes)", len(body))
	}
	want(t, "by name, with a query", get("GET", "/index.html?x=1", "localhost:9000").Body.Len(), len(dashboardPage))
	want(t, "no port in the host", get("GET", "/", "localhost").Code, 200)

	logo := get("GET", "/favicon.svg", "127.0.0.1:8765")
	want(t, "the logo", []any{logo.Code, logo.Header().Get("Content-Type"), logo.Body.String()},
		[]any{200, "image/svg+xml", string(dashboardLogo)})
	if !strings.HasPrefix(logo.Body.String(), "<svg ") {
		t.Errorf("the logo is an SVG image: %.40q", logo.Body.String())
	}
	if !strings.Contains(string(dashboardPage), `<link rel="icon" type="image/svg+xml" href="/favicon.svg">`) {
		t.Error("the page names the logo as its tab icon")
	}

	api := get("GET", "/api/state?nocache=1", "127.0.0.1:8765")
	want(t, "the state", []any{api.Code, api.Header().Get("Content-Type"), api.Header().Get("Content-Length")},
		[]any{200, "application/json", fmt.Sprint(api.Body.Len())})
	var parsed map[string]any
	if err := json.Unmarshal(api.Body.Bytes(), &parsed); err != nil || parsed["header"] == nil {
		t.Errorf("the state is the snapshot: %v", err)
	}
	if len(*said) != 0 {
		t.Errorf("good requests are not logged: %v", *said)
	}

	for _, host := range []string{"evil.example", "evil.example:8765", "127.0.0.1.evil.example:80", ""} {
		refused := get("GET", "/api/state", host)
		want(t, "another origin: "+host, []any{refused.Code, refused.Body.String()}, []any{403, "forbidden"})
	}
	want(t, "unknown path", []any{get("GET", "/favicon.ico", "localhost:1").Code, get("GET", "/api/state/", "localhost:1").Code, get("GET", "/api", "localhost:1").Code},
		[]any{404, 404, 404})
	want(t, "only GET", []any{get("POST", "/api/state", "localhost:1").Code, get("HEAD", "/", "localhost:1").Code}, []any{501, 501})
	if len(*said) != 9 || !strings.HasSuffix((*said)[4], `192.0.2.1 "GET /favicon.ico HTTP/1.1" -> 404`) {
		t.Errorf("each refusal is logged: %q", *said)
	}
}

func TestDashboardTakesTheNextFreePort(t *testing.T) {
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	first := taken.Addr().(*net.TCPAddr).Port
	if !portInUse(first) {
		t.Errorf("port %d has a listener", first)
	}
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unused := free.Addr().(*net.TCPAddr).Port
	free.Close()
	if portInUse(unused) {
		t.Errorf("nothing listens on port %d", unused)
	}
	listener, port, err := listenDashboard(first)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if port <= first || port >= first+dashPortsTried {
		t.Errorf("port %d is taken; got %d", first, port)
	}
	want(t, "local only", listener.Addr().(*net.TCPAddr).IP.String(), "127.0.0.1")
	second, again, err := listenDashboard(first)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if again == port || again <= first {
		t.Errorf("a second dashboard moves on past %d and %d; got %d", first, port, again)
	}
}

func TestServingWhileSamplingAndProbing(t *testing.T) {
	d, w, said := dash(t)
	w.tick = 0.001
	w.devices = []string{"emulator-5554"}
	w.emulators = "777 01:00:00 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd pix -port 5554\n"
	w.avds["emulator-5554"] = "pix\n"
	w.top = "MEM\n512M\n"
	var mu sync.Mutex
	d.say = func(line string) {
		mu.Lock()
		defer mu.Unlock()
		*said = append(*said, line)
	}
	listener, port, err := listenDashboard(18765)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	served := make(chan error)
	go func() { served <- d.serve(listener, done) }()
	address := fmt.Sprintf("http://127.0.0.1:%d/api/state", port)
	var clients sync.WaitGroup
	for range 4 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			for range 25 {
				response, err := http.Get(address)
				if err != nil {
					t.Error(err)
					return
				}
				var parsed map[string]any
				if err := json.NewDecoder(response.Body).Decode(&parsed); err != nil || parsed["header"] == nil || parsed["error"] != nil {
					t.Errorf("a poll got no board: %v %v", err, parsed["error"])
				}
				response.Body.Close()
			}
		}()
	}
	clients.Wait()
	close(done)
	listener.Close()
	if err := <-served; err == nil {
		t.Error("serving ends only when the listener does")
	}
	d.loops.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(*said) != 0 {
		t.Errorf("nothing failed: %v", *said)
	}
	samples := d.history.all()
	if len(samples) < 2 {
		t.Fatalf("the sampler ran beside the polls: %d samples", len(samples))
	}
	measured := false
	for _, sample := range samples {
		if sizes, ok := sample["mem"].(Dict); ok {
			measured = measured || sizes["emulator-5554"] == 512.0
		}
	}
	if !measured {
		t.Error("the memory probe ran and a sample carried its reading")
	}
}

func TestPySum(t *testing.T) {
	want(t, "nothing", pySum(nil), 0.0)
	want(t, "small terms lost to a large one are kept", pySum([]float64{1e16, 1, 1, -1e16}), 2.0)
	want(t, "tenths", pySum([]float64{0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1}), 1.0)
}

// pressureDash is a dashboard over a machine whose memory probe the service sweeps.
func pressureDash(t *testing.T) (*Env, *dashboard, *machine, func() map[string]any) {
	t.Helper()
	e, m := watched(t)
	t.Setenv("ATC_DASHBOARD_SAMPLES", "")
	e.World = &dashWorld{machine: m, avds: map[string]string{}, failing: map[string]bool{}}
	d := e.newDashboard(func(string) {})
	return e, d, m, func() map[string]any { // past the cache
		m.Sleep(dashCacheSeconds)
		return state(t, d)
	}
}

// TestDashboardTellsThePressure: the page is told the level and why, what each probe read
// at the service's last sweep against its thresholds, what was stopped or lowered, and
// when nobody is watching. The dashboard runs no probe itself.
func TestDashboardTellsThePressure(t *testing.T) {
	e, d, m, next := pressureDash(t)
	got := next()
	want(t, "before any sweep nobody is watching", []any{at(t, got, "pressure", "configured"), at(t, got, "pressure", "watched"), at(t, got, "pressure", "level")},
		[]any{true, false, "normal"})
	want(t, "a probe not read yet", at(t, got, "pressure", "probes"), []any{
		map[string]any{"name": "memory", "value": nil, "level": nil, "error": nil, "warning": 2.0, "critical": 4.0}})
	want(t, "nothing stopped yet is a list", at(t, got, "pressure", "recent"), []any{})
	if n := runs(m, memProbe); n != 0 {
		t.Errorf("the dashboard ran the probe %d time(s) itself", n)
	}

	pressure(t, e)
	got = next()
	want(t, "calm, and watched", []any{at(t, got, "pressure", "watched"), at(t, got, "pressure", "level"), at(t, got, "pressure", "why"),
		at(t, got, "pressure", "probes", 0, "value"), at(t, got, "pressure", "probes", 0, "level")}, []any{true, "normal", "", 1.0, "normal"})

	m.plugins[memProbe] = "3\n"
	began := m.now
	pressure(t, e)
	swept := runs(m, memProbe)
	got = next()
	want(t, "under pressure", []any{at(t, got, "pressure", "level"), at(t, got, "pressure", "why"), at(t, got, "pressure", "since"),
		at(t, got, "pressure", "probes", 0, "value"), at(t, got, "pressure", "probes", 0, "level")},
		[]any{"warning", "memory is 3 (warning at 2)", began, 3.0, "warning"})
	want(t, "what was done for it, the latest first (nothing was idle, so the limit went down)",
		[]any{at(t, got, "pressure", "recent", 0, "event"), at(t, got, "pressure", "recent", 1, "event"), at(t, got, "pressure", "actions"),
			at(t, got, "pressure", "lowered_from"), at(t, got, "pressure", "lowered_to")}, []any{"limit", "pressure", 1.0, 4.0, 3.0})
	if n := runs(m, memProbe); n != swept {
		t.Errorf("reading the board ran the probe again (%d, was %d)", n, swept)
	}

	m.plugins[memProbe] = "not a number\n"
	pressure(t, e)
	got = next()
	want(t, "a probe that gave no reading", []any{at(t, got, "pressure", "probes", 0, "value"), at(t, got, "pressure", "probes", 0, "level")}, []any{nil, nil})
	if text, _ := at(t, got, "pressure", "probes", 0, "error").(string); !strings.Contains(text, "not a number") {
		t.Errorf("why there is no reading: %q", text)
	}

	m.Sleep(10*e.Pressure.Seconds + 1)
	want(t, "sweeps that stopped coming", at(t, next(), "pressure", "watched"), false)

	d.e.Pressure.Probes = nil
	want(t, "no probes configured", []any{at(t, next(), "pressure", "configured"), at(t, next(), "pressure", "probes")}, []any{false, []any{}})
}

// TestPageShowsThePressure: the page has the tile, the alert above the board and the
// section, and reads the keys the state carries. (The page's script is not run here.)
func TestPageShowsThePressure(t *testing.T) {
	page := string(dashboardPage)
	for _, piece := range []string{`id="pressure" role="alert"`, "pressureTile(d),", "renderPressureAlert(d);",
		`{id: "pressure", render: renderPressure, summary: sumPressure}`,
		`id="sec-pressure"`, `id="tog-pressure"`, `id="chev-pressure"`, `id="body-pressure"`, `id="sum-pressure"`,
		`id="pressure-probes"`, `id="pressure-recent"`, `id="pressure-def"`,
		"p.configured", "p.watched", "p.level", "p.why", "p.since", "p.calm_since", "p.calm_s", "p.lowered_from", "p.lowered_to",
		"p.actions", "p.exhausted", "p.at", "p.probes", "p.recent", "r.warning", "r.critical", "r.error", "r.value",
		`case "pressure-shed"`, `case "pressure-ok"`, `case "limit"`, "e.idle_seconds", "e.after_seconds"} {
		if !strings.Contains(page, piece) {
			t.Errorf("the page lacks %q", piece)
		}
	}
}

// TestDashboardIsStartedOnlyWhenNoneRuns: the dashboard on record counts as running while
// its process is alive and its port has a listener; otherwise one is started, detached.
func TestDashboardIsStartedOnlyWhenNoneRuns(t *testing.T) {
	e, m := fixture(t)
	start := func() bool {
		t.Helper()
		started, err := e.StartDashboard()
		if err != nil {
			t.Fatal(err)
		}
		return started
	}
	if url := e.DashboardURL(); url != "" {
		t.Errorf("nothing on record, yet a dashboard at %q", url)
	}
	if !start() || len(m.started) != 1 {
		t.Fatalf("no dashboard on record: one is started, once: %q", m.started)
	}
	if argv := m.started[0]; len(argv) != 3 || argv[1] != "atc" || argv[2] != "dashboard" {
		t.Errorf("what was started: %q", argv)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	write(t, e.dashboardPath(), fmt.Sprintf(`{"pid": 4242, "port": %d}`, port))
	if url := e.DashboardURL(); url != fmt.Sprintf("http://127.0.0.1:%d/", port) {
		t.Errorf("the dashboard on record is at %q", url)
	}
	if start() || len(m.started) != 1 {
		t.Errorf("one is running, yet another was started: %q", m.started)
	}

	m.dead[4242] = true
	if url := e.DashboardURL(); url != "" {
		t.Errorf("its process is gone, yet a dashboard at %q", url)
	}
	if !start() || len(m.started) != 2 {
		t.Errorf("its process is gone: another is started: %q", m.started)
	}
	delete(m.dead, 4242)
	listener.Close()
	if url := e.DashboardURL(); url != "" {
		t.Errorf("nothing listens on its port (the pid is another process's now), yet a dashboard at %q", url)
	}

	write(t, e.dashboardPath(), `{"pid": 0, "port": 0}`)
	if url := e.DashboardURL(); url != "" {
		t.Errorf("an empty record names no dashboard: %q", url)
	}
	m.startErr = errors.New("no such file")
	if _, err := e.StartDashboard(); err == nil {
		t.Error("a dashboard that cannot be started is an error")
	}
}

// A dashboard that is restarted must come back on its own port: the page people have
// open is at that address. The connections its predecessor closed linger on the port
// for a while, and that is no reason to move to the next one.
func TestDashboardTakesItsPortBackAfterARestart(t *testing.T) {
	first, port, err := listenDashboard(18790)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := first.Accept()
		accepted <- c
	}()
	client, err := net.Dial("tcp4", net.JoinHostPort(dashHost, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	// The server closes first, as a dashboard being stopped does: its side lingers.
	server := <-accepted
	server.Close()
	buf := make([]byte, 1)
	client.Read(buf)
	client.Close()
	first.Close()
	second, again, err := listenDashboard(port)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if again != port {
		t.Errorf("the restarted dashboard is on %d, want its own port %d", again, port)
	}
}
