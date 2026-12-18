package tui

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"panopticon/internal/atc"
	"panopticon/internal/core"
)

// TestATCTabKeys: 3 and a open the ATC tab from the Tracker, tab/shift+tab cycle through
// all three tabs in both directions, and the other tabs' keys work from the ATC tab.
func TestATCTabKeys(t *testing.T) {
	m := NewModel(styleApp(t, true), 0, 600)
	m.width, m.height = 100, 40
	tab, back := tea.KeyPressMsg{Code: uv.KeyTab}, tea.KeyPressMsg{Code: uv.KeyTab, Mod: uv.ModShift}
	char := func(c rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: c, Text: string(c)} }
	for i, s := range []struct {
		key  tea.KeyPressMsg
		want int
	}{
		{char('3'), tabATC}, {char('1'), tabTracker}, {char('a'), tabATC}, {char('2'), tabJobs},
		{tab, tabATC}, {tab, tabTracker}, {tab, tabJobs}, // forward: Tracker → Jobs → ATC → Tracker
		{back, tabTracker}, {back, tabATC}, {back, tabJobs}, // and back the other way
	} {
		nm, _ := m.Update(s.key)
		if m = nm.(Model); m.activeTab != s.want {
			t.Errorf("step %d: after %q activeTab = %d, want %d", i, s.key.String(), m.activeTab, s.want)
		}
	}

	nm, _ := m.Update(char('3'))
	m = nm.(Model)
	out := m.render()
	bar := strings.Split(out, "\n")[1]
	if !strings.Contains(bar, "\x1b[1;7m[ ATC ]") || !strings.Contains(strippedOut(bar), "[ Tracker ]  [ Jobs ]  [ ATC ]") {
		t.Errorf("the ATC tab's bar lists all three tabs with ATC emphasized, got %q", bar)
	}
	// This model was not given an ATC (tests never read the real machine's board).
	if !strings.Contains(out, "ATC is not available") {
		t.Errorf("without an ATC the tab says so:\n%s", out)
	}
	if nm, cmd := m.Update(char('q')); cmd == nil || nm.(Model).activeTab != tabATC {
		t.Error("q quits from the ATC tab")
	}
}

func atcFixture() atc.Snapshot {
	held := atc.ResourceView{Key: "menkar", Holder: "android-c9", Session: "s-c9", Idle: 370, Held: true, State: "HELD",
		Queue: []atc.Waiter{{Name: "menkar-11", Ticket: "t-1", Waited: 95}}}
	return atc.Snapshot{
		Now: 1_800_000_000, Limit: 4, FreeSlots: 2, LaneSlots: 1,
		Builds: []atc.BuildView{{Dir: "/w/menkar", Name: "menkar", PID: "31596", Elapsed: "06:20"},
			{Dir: "/w/vela", Name: "vela", PID: "32334", Elapsed: "01:02", Lane: true}},
		BuildQueue: []atc.Waiter{{Name: "procyon-73", Ticket: "t-2", Reserved: true, Waited: 3700}},
		Worktrees: []atc.ResourceView{
			held,
			{Key: "old", Holder: "gone-01", Idle: 90000, State: "free (lapsed)"},
			{Key: "open", State: "RESERVED for dubhe-e0", Queue: []atc.Waiter{{Name: "dubhe-e0", Ticket: "t-3", Reserved: true, Waited: 20}}},
		},
		Emulators: []atc.EmulatorView{
			{ResourceView: atc.ResourceView{Key: "emulator-5556", Holder: "android-c9", Idle: 30, Held: true, State: "HELD"},
				AVD: "pixel_8", FootprintMB: 17408, Uptime: 90000, Due: true, Measured: true},
			{ResourceView: atc.ResourceView{Key: "emulator-5558", State: "free"}},
		},
		Roster: []atc.RosterView{{Serial: "emulator-5560", State: "down", Text: "DOWN for 1m; ATC starts it in about 1m"}},
		Disk:   atc.DiskView{FreeBytes: 30 << 30, TotalBytes: 926 << 30},
	}
}

// TestATCLines: the board lists running builds with their holders, the lines for a
// slot, only worktrees that are held or waited for, and each emulator's size and state.
func TestATCLines(t *testing.T) {
	header, body := atcLines(atcFixture(), atcShow{}, false)
	text := strings.Join(append(header, body...), "\n")
	if strings.Contains(text, "\x1b") {
		t.Error("no escape codes when color is off")
	}
	for _, want := range []string{
		"builds 2 of 4 (2 free)", "module-build slot 1 of 1", "disk 30.0 GB free of 926.0 GB",
		"menkar                             06:20     pid 31596   android-c9",
		"vela                               01:02     pid 32334   no lease  module-build slot",
		"waiting for a slot: procyon-73 (1h01m, its turn)",
		"WORKTREES IN USE (2)",
		"menkar                             HELD      android-c9, active 6m ago  ← waiting: menkar-11 (1m)",
		"RESERVED for dubhe-e0", "waiting: dubhe-e0 (20s, its turn)",
		"EMULATORS (2)", "emulator-5556  pixel_8            17.0 GB  up 1d01h  in use by android-c9, active 30s ago  restart due",
		"emulator-5558  not measured  free",
		"emulator-5560  DOWN for 1m; ATC starts it in about 1m",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "gone-01") || strings.Contains(text, "waiting for the module-build slot") {
		t.Errorf("a lapsed lease and an empty line are not shown:\n%s", text)
	}

	if strings.Contains(text, "BUILDS HELD") {
		t.Errorf("no hold is shown while the disk has room:\n%s", text)
	}
	low := atcFixture()
	low.Disk.Hold = "Disk space is critically low."
	if header, _ := atcLines(low, atcShow{}, false); !strings.Contains(strings.Join(header, "\n"), "BUILDS HELD — Disk space is critically low. (panopticon atc cleanup)") {
		t.Errorf("a disk hold is pinned in the header: %q", header)
	}

	low.Disk.Hold, low.Disk.Cleaning, low.Disk.Progress = "The disk clean-up is running.", true, "running for 12m, on old worktrees: [7/9] x"
	header, _ = atcLines(low, atcShow{}, false)
	if text := strings.Join(header, "\n"); !strings.Contains(text, "clean-up running for 12m, on old worktrees: [7/9] x") || strings.Contains(text, "(panopticon atc cleanup)") {
		t.Errorf("a running clean-up shows its progress and is not offered again: %q", header)
	}

	_, empty := atcLines(atc.Snapshot{Limit: 4, FreeSlots: 4, LaneSlots: 1}, atcShow{}, false)
	text = strings.Join(empty, "\n")
	for _, want := range []string{"none running", "WORKTREES IN USE (0)", "none attached"} {
		if !strings.Contains(text, want) {
			t.Errorf("an empty board says %q:\n%s", want, text)
		}
	}
}

func TestSpan(t *testing.T) {
	for seconds, want := range map[float64]string{-5: "0s", 0: "0s", 59: "59s", 60: "1m", 3599: "59m", 3600: "1h00m", 86399: "23h59m", 86400: "1d00h"} {
		if got := span(seconds); got != want {
			t.Errorf("span(%v) = %q, want %q", seconds, got, want)
		}
	}
}

// TestATCViewScrolls: a board taller than the window is windowed, and the scroll offset
// is clamped to the last page.
func TestATCViewScrolls(t *testing.T) {
	m := NewModel(styleApp(t, false), 0, 600)
	m.width, m.height, m.activeTab = 120, 12, tabATC
	m.atc, m.atcRead, m.atcSnap = &atc.Env{}, true, atcFixture()
	_, body := atcLines(m.atcSnap, atcShow{}, false)
	top := strings.Join(m.atcView(100, 0), "\n")
	if !strings.Contains(top, "BUILDS") || strings.Contains(top, "EMULATORS") || !strings.Contains(top, "rows 1–") {
		t.Errorf("the first page starts at the top and says there is more:\n%s", top)
	}
	m.atcScroll = 1 << 30
	bottom := m.atcView(100, 0)
	if len(bottom) > m.height || !strings.Contains(strings.Join(bottom, "\n"), body[len(body)-1]) {
		t.Errorf("scrolled past the end shows the last page within the window:\n%s", strings.Join(bottom, "\n"))
	}
	m.atcErr = "the lock is busy"
	if !strings.Contains(strings.Join(m.atcView(100, 0), "\n"), "could not read the board — the lock is busy") {
		t.Error("a failed read is reported above the last good board")
	}
}

// TestLeasedPRsFromATCBoard: with the ATC board in force, a PR's worktree is leased when
// another session holds it or a build runs in it, and not by the PR's own job session, a
// lapsed lease, or (the cases the process check got wrong) anything merely running there.
func TestLeasedPRsFromATCBoard(t *testing.T) {
	m := NewModel(styleApp(t, false), 0, 600)
	m.cached.Table1 = []core.Row{{Number: 1, Branch: "held"}, {Number: 2, Branch: "own"}, {Number: 3, Branch: "lapsed"},
		{Number: 4, Branch: "building"}, {Number: 5, Branch: "locked"}, {Number: 6, Branch: "no-worktree"}}
	m.worktrees = map[string]string{"held": "/w/held", "own": "/w/own", "lapsed": "/w/lapsed", "building": "/w/building", "locked": "/w/locked"}
	m.jobs.Put(core.Job{Number: 2, Kind: "ci", State: core.JobReadyReview, SessionID: "job-2"})
	m.atcSnap = atc.Snapshot{
		Worktrees: []atc.ResourceView{
			{Key: "held", Holder: "android-c9", Session: "s-c9", Held: true},
			{Key: "own", Holder: "own-22", Session: "job-2", Held: true},
			{Key: "lapsed", Holder: "old-01", Session: "s-old"},
		},
		Builds: []atc.BuildView{{Dir: "/w/building", Name: "building", PID: "77"}},
	}
	m.leases = map[string]string{"/w/locked": "locked with git worktree lock"}

	if leased, _ := m.leasedPRs(); len(leased) != 1 || !leased[5] {
		t.Errorf("without the ATC board only the recorded leases count, got %v", leased)
	}
	m.atcBoard = true
	leased, why := m.leasedPRs()
	want := map[int]string{1: "in use by session android-c9", 4: "a build is running in it (pid 77)", 5: "locked with git worktree lock"}
	if len(leased) != len(want) {
		t.Errorf("leased = %v, want exactly %v", leased, want)
	}
	for n, reason := range want {
		if !leased[n] || why[n] != reason {
			t.Errorf("#%d: leased=%v why=%q, want %q", n, leased[n], why[n], reason)
		}
	}
	// The same lease held by a session that is NOT the PR's job does block it.
	m.jobs.Put(core.Job{Number: 2, Kind: "ci", State: core.JobReadyReview, SessionID: "another"})
	if leased, _ := m.leasedPRs(); !leased[2] {
		t.Error("a worktree held by a session other than the PR's own job is leased")
	}
}

func TestMergedWorktrees(t *testing.T) {
	merged := []core.DispRec{
		{Number: 1, Branch: "done", Head: "abc"},
		{Number: 2, Branch: "no-worktree", Head: "def"},
		{Number: 3, Head: "123"}, // a stored record from before the branch was kept
	}
	worktrees := map[string]string{"done": "/w/done", "other": "/w/other"}
	got := mergedWorktrees("/clone", merged, worktrees)
	want := atc.MergedWorktree{PR: 1, Repo: "/clone", Path: "/w/done", Branch: "done", Head: "abc"}
	if len(got) != 1 || got[0] != want {
		t.Errorf("only a merged PR with a worktree is reported, got %+v", got)
	}
	if got := mergedWorktrees("", merged, worktrees); len(got) != 0 {
		t.Errorf("no clone, nothing to report: %+v", got)
	}
}

func TestNoteMergedCmd(t *testing.T) {
	t.Setenv("ATC_DIR", t.TempDir())
	t.Setenv("ATC_CONFIG", "")
	env, err := atc.Open()
	if err != nil {
		t.Fatal(err)
	}
	one := []atc.MergedWorktree{{PR: 1, Repo: "/clone", Path: "/w/done", Branch: "done", Head: "abc"}}
	if noteMergedCmd(nil, one) != nil || noteMergedCmd(env, nil) != nil {
		t.Error("no ATC, or nothing merged: no command")
	}
	if noteMergedCmd(env, one) != nil {
		t.Error("ATC that is not in use on this machine is not told")
	}
	if err := os.WriteFile(filepath.Join(env.Dir, "leases.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := noteMergedCmd(env, one)
	if cmd == nil {
		t.Fatal("ATC in use is told about the merge")
	}
	if msg := cmd(); msg != nil {
		t.Fatalf("recording the merge failed: %+v", msg)
	}
	line, err := os.ReadFile(filepath.Join(env.Dir, "merged.json"))
	if err != nil || !strings.Contains(string(line), `"path": "/w/done"`) {
		t.Errorf("the worktree is in ATC's line: %s, %v", line, err)
	}
}

func TestATCLinesMerged(t *testing.T) {
	s := atcFixture()
	if _, body := atcLines(s, atcShow{}, false); strings.Contains(strings.Join(body, "\n"), "MERGED") {
		t.Error("no section while nothing is in line")
	}
	s.Merged = []atc.MergedWorktree{
		{PR: 41, Path: "/w/rigel", Since: s.Now - 900, Waiting: "in use by session android-c9"},
		{PR: 42, Path: "/w/deneb", Since: s.Now - 30},
	}
	_, body := atcLines(s, atcShow{}, false)
	text := strings.Join(body, "\n")
	for _, want := range []string{"MERGED, TO BE REMOVED (2)",
		"rigel                              PR #41     merged 15m ago  in use by session android-c9",
		"deneb                              PR #42     merged 30s ago  not tried yet"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// TestCollectReportsMergedWorktreeToATC: the tick that sees a SELF PR merge puts its
// worktree in ATC's line.
func TestCollectReportsMergedWorktreeToATC(t *testing.T) {
	t.Setenv("ATC_DIR", t.TempDir())
	t.Setenv("ATC_CONFIG", "")
	env, err := atc.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.Dir, "leases.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(styleApp(t, false), 0, 600)
	m.app.ClonePath = "/clone"
	m.atc = env
	_, cmd := m.Update(collectDoneMsg{
		mergedSelf: []core.DispRec{{Number: 9, Title: "no ticket", Disposition: "merged", Branch: "done", Head: "abc"}},
		worktrees:  map[string]string{"done": "/w/done"},
	})
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		if batch, ok := c().(tea.BatchMsg); ok {
			for _, sub := range batch {
				run(sub)
			}
		}
	}
	run(cmd)
	line, err := os.ReadFile(filepath.Join(env.Dir, "merged.json"))
	if err != nil || !strings.Contains(string(line), `"path": "/w/done"`) || !strings.Contains(string(line), `"pr": 9`) {
		t.Errorf("the merged PR's worktree is in ATC's line: %s, %v", line, err)
	}
}

// TestATCLinesLapsedLeases: leases no longer in force are counted but hidden until asked for.
func TestATCLinesLapsedLeases(t *testing.T) {
	s := atcFixture()
	s.Worktrees = append(s.Worktrees, atc.ResourceView{Key: "emptied", State: "free"}) // a line everyone left: no lease at all
	_, body := atcLines(s, atcShow{}, false)
	text := strings.Join(body, "\n")
	if !strings.Contains(text, "WORKTREES IN USE (2)  1 lapsed or gone not shown (l)") || strings.Contains(text, "gone-01") || strings.Contains(text, "emptied") {
		t.Errorf("hidden, the lapsed lease is counted and the key to see it named:\n%s", text)
	}
	_, body = atcLines(s, atcShow{lapsed: true}, false)
	text = strings.Join(body, "\n")
	for _, want := range []string{"WORKTREES IN USE (2)\n", "no longer in force (1):",
		"   old                                free (lapsed), last held by gone-01, active 1d01h ago"} {
		if !strings.Contains(text, want) {
			t.Errorf("shown: missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "not shown") || strings.Contains(text, "emptied") {
		t.Errorf("shown, nothing is said to be hidden, and a line with no lease is still not a lease:\n%s", text)
	}

	s.Worktrees = s.Worktrees[:1]
	_, body = atcLines(s, atcShow{}, false)
	if text := strings.Join(body, "\n"); strings.Contains(text, "lapsed") {
		t.Errorf("nothing lapsed, nothing said about it:\n%s", text)
	}
	_, body = atcLines(s, atcShow{lapsed: true}, false)
	if text := strings.Join(body, "\n"); !strings.Contains(text, "no longer in force (0):") {
		t.Errorf("asked for, an empty list still says it is empty:\n%s", text)
	}
}

func atcEvent(now, ago float64, name, resource, session, detail string, routine bool) atc.Event {
	return atc.Event{Time: now - ago, Name: name, Resource: resource, Session: session, Detail: detail, Routine: routine,
		Line: name + " " + resource + " " + session + " " + detail}
}

func atcHistoryFixture() atc.History {
	now := float64(1_800_000_000)
	return atc.History{
		Now: now, Window: 86400, MaxLimit: 10, ThresholdMB: 16384, MemoryEvery: 120,
		Events: []atc.Event{
			atcEvent(now, 5, "acquire", "vela", "vela-22", "", true),
			atcEvent(now, 10, "deny", "menkar", "menkar-11", "holder=android-c9 · what=an edit", false),
			atcEvent(now, 20, "error", "", "", "error=no such file", false),
			atcEvent(now, 30, "queued", "menkar", "menkar-11", "position=1 · ticket=t-1", true),
			atcEvent(now, 90000, "release", "menkar", "", "previous=old-01", false),
			{Name: "limit", Detail: "value=5", Line: "limit value=5"}, // its stamp could not be read
		},
		Waits: []atc.WaitTotals{
			{Kind: "build", Granted: 12, Average: 200, Left: 1, Waiting: 2, WaitingAverage: 95},
			{Kind: "lane"},
			{Kind: "emu", Expired: 3, Dropped: 1},
			{Kind: "wt", Granted: 1, Average: 3700},
		},
		Limits: []atc.LimitDecision{
			{Time: now - 60, Since: now - 3660, Windows: 12, Action: "held", Limit: 4, Why: "at the limit with 2 waiting, CPU only 8% idle (it takes over 30%)"},
			{Time: now - 7200, Action: "raised", Limit: 4, Why: "idle 60% at cap with 2 queued"},
			{Time: now - 90000, Action: "set", Limit: 3, Why: "by hand"},
		},
		Tuning: "at the limit with 2 waiting for 1 of the 5 samples it takes to decide", TunedAt: now - 30,
		Emulators: []atc.EmulatorHistory{
			{Serial: "emulator-5556", AVD: "pixel_8", Restarts: 2,
				Restart: &atc.Restart{At: now - 3600, Outcome: "recycled", Why: "automatic sweep", BeforeMB: 17408, AfterMB: 8192, BootSeconds: 61},
				Memory:  []atc.MemoryPoint{{T: now - 240, MB: 8000}, {T: now - 120, MB: 8500}, {T: now, MB: 9024}}},
			{Serial: "emulator-5560", Restart: &atc.Restart{At: now - 500, Outcome: "failed", Why: "requested", BeforeMB: 9216}},
		},
		MemoryFrom: now - 240, MemoryTo: now,
	}
}

// TestATCHistoryLines: under the board, the waits per kind of resource, the tuner's
// decisions with their reasons, one line per emulator, and the events that are decisions.
func TestATCHistoryLines(t *testing.T) {
	h, s := atcHistoryFixture(), atcFixture()
	at := func(ago float64, layout string) string { return time.Unix(int64(h.Now-ago), 0).Format(layout) }
	lines, eventsAt := atcHistoryLines(h, s, atcShow{}, false)
	text := strings.Join(lines, "\n")
	if strings.Contains(text, "\x1b") {
		t.Error("no escape codes when color is off")
	}
	for _, want := range []string{
		"WAITS IN LINE, LAST 24H",
		"   build slot         12 granted after 3m on average · 1 gave up · 2 in line now for 1m on average",
		"   emulator           3 missed their turn · 1 lapsed unlogged",
		"   worktree           1 granted after 1h01m on average",
		"BUILD LIMIT (4 now, 10 at most)",
		"   now (" + at(30, "15:04") + "): at the limit with 2 waiting for 1 of the 5 samples it takes to decide",
		"   " + at(60, "15:04") + "        held at 4: at the limit with 2 waiting, CPU only 8% idle (it takes over 30%) (12 times since " + at(3660, "15:04") + ")",
		"   " + at(7200, "15:04") + "        raised to 4: idle 60% at cap with 2 queued",
		"   " + at(90000, "Jan 02 15:04") + " set to 3 by hand",
		"EMULATOR HISTORY",
		"   memory " + at(240, "15:04") + " to " + at(0, "15:04") + ", each on its own scale; a restart is due at 16.0 GB",
		"   emulator-5556  ▁▄█                      8.8 GB (7.8 to 8.8)        restarted " + at(3600, "15:04") + " (automatic sweep), was 17.0 GB, freed about 9.0 GB",
		"   emulator-5558  not measured                                        no restart in the log",
		"   emulator-5560  not measured                                        restart FAILED " + at(500, "15:04") + " (requested), was 9.0 GB",
		"RECENT EVENTS  4 of 4 decisions; / searches all of the last 6 lines",
		"   " + at(10, "15:04:05") + "        deny                   menkar                   menkar-11        holder=android-c9 · what=an edit",
		"   " + at(20, "15:04:05") + "        error                                                            error=no such file",
		"   " + at(90000, "Jan 02 15:04:05") + " release                menkar                                    previous=old-01",
		"   ?               limit                                                            value=5",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	for _, not := range []string{"module-build slot", "acquire", "position=1", "History:", "no memory history", "stops at", "is `panopticon atc serve` running"} {
		if strings.Contains(text, not) {
			t.Errorf("%q should not be shown in:\n%s", not, text)
		}
	}
	if !strings.Contains(lines[eventsAt], "RECENT EVENTS") {
		t.Errorf("the events begin at line %d, which is %q", eventsAt, lines[eventsAt])
	}
	if deny, failed := strings.Index(text, " deny "), strings.Index(text, " error "); deny < 0 || failed < deny {
		t.Error("events stay newest first")
	}

	colored, _ := atcHistoryLines(h, s, atcShow{}, true)
	text = strings.Join(colored, "\n")
	for _, want := range []string{"\x1b[31m   " + at(20, "15:04:05") + "        error", "\x1b[33m   " + at(10, "15:04:05") + "        deny", "\x1b[1;31mrestart FAILED"} {
		if !strings.Contains(text, want) {
			t.Errorf("with color, missing %q in:\n%q", want, text)
		}
	}
}

// TestATCHistoryLinesSayWhatIsMissing: no log, no chart: each section says plainly that
// it has nothing and, where it matters, what would have recorded it.
func TestATCHistoryLinesSayWhatIsMissing(t *testing.T) {
	empty := atc.History{Now: 1_800_000_000, Window: 86400, MaxLimit: 10, Waits: []atc.WaitTotals{{Kind: "build"}, {Kind: "wt"}}}
	lines, eventsAt := atcHistoryLines(empty, atc.Snapshot{Limit: 4}, atcShow{}, false)
	text := strings.Join(lines, "\n")
	for _, want := range []string{"   nobody waited in line",
		"   no tuner samples in the last 24h: `panopticon atc serve` takes them", "   no decision about the limit in the logs",
		"   no memory history: it is recorded only while the web dashboard runs (panopticon atc dashboard)",
		"   no emulators", " RECENT EVENTS\n   no events logged"} {
		if !strings.Contains(text, want) {
			t.Errorf("an empty history says %q:\n%s", want, text)
		}
	}
	if strings.ContainsAny(text, "▁▂▃▄▅▆▇█") || !strings.Contains(lines[eventsAt], "RECENT EVENTS") {
		t.Errorf("no chart is drawn from nothing:\n%s", text)
	}

	// Attached emulators with no memory history get their restart line and no chart.
	h := atcHistoryFixture()
	for i := range h.Emulators {
		h.Emulators[i].Memory = nil
	}
	h.MemoryFrom, h.MemoryTo = 0, 0
	h.Emulators[1].Restart.At = h.Now - h.Window - 1 // gone, and its restart is older than the history
	lines, _ = atcHistoryLines(h, atcFixture(), atcShow{}, false)
	text = strings.Join(lines, "\n")
	if !strings.Contains(text, "no memory history: it is recorded only while the web dashboard runs") ||
		!strings.Contains(text, "   emulator-5556  restarted ") || !strings.Contains(text, "   emulator-5558  no restart in the log") ||
		strings.Contains(text, "emulator-5560") || strings.Contains(text, "not measured") || strings.ContainsAny(text, "▁▂▃▄▅▆▇█") {
		t.Errorf("without measurements: attached emulators only, each with its restart, and the reason there is no chart:\n%s", text)
	}
	h.Emulators[1].Restart.At++
	lines, _ = atcHistoryLines(h, atcFixture(), atcShow{}, false)
	if text := strings.Join(lines, "\n"); !strings.Contains(text, "   emulator-5560  restart FAILED ") {
		t.Errorf("an emulator that is gone is still listed for a restart within the history:\n%s", text)
	}

	h = atcHistoryFixture()
	h.MemoryOld, h.MemoryTo = true, h.Now-7200
	h.TuneOld, h.TunedAt = true, h.Now-600
	h.Problems = []string{"waits: a line is not an object"}
	lines, _ = atcHistoryLines(h, atcFixture(), atcShow{}, false)
	text = strings.Join(lines, "\n")
	for _, want := range []string{"(2h00m ago): it is recorded only while the web dashboard runs", "memory history stops at ",
		"(10m ago): is `panopticon atc serve` running?", "   then: at the limit with 2 waiting",
		" History: could not work out waits: a line is not an object"} {
		if !strings.Contains(text, want) {
			t.Errorf("stale or broken history says %q:\n%s", want, text)
		}
	}
}

// TestATCEventsFilter: without a filter only decisions are listed, and only the latest;
// a filter searches every line of the tail, routine ones included.
func TestATCEventsFilter(t *testing.T) {
	h, s := atcHistoryFixture(), atcFixture()
	events := func(show atcShow) string {
		lines, at := atcHistoryLines(h, s, show, false)
		return strings.Join(lines[at:], "\n")
	}
	if text := events(atcShow{filter: "VELA"}); !strings.Contains(text, "filter: VELA  1 of the last 6 match") || !strings.Contains(text, "acquire") || strings.Contains(text, "deny") {
		t.Errorf("a filter finds a routine line, whatever its case, and nothing else:\n%s", text)
	}
	if text := events(atcShow{filter: "menkar", filtering: true}); !strings.Contains(text, "filter: menkar▏  3 of the last 6 match") || !strings.Contains(text, "queued") {
		t.Errorf("while it is typed the filter shows a cursor:\n%s", text)
	}
	if text := events(atcShow{filter: "nowhere"}); !strings.Contains(text, "0 of the last 6 match") || !strings.HasSuffix(text, "   nothing matches") {
		t.Errorf("a filter that matches nothing says so:\n%s", text)
	}
	if text := events(atcShow{filtering: true}); !strings.Contains(text, "filter: ▏  4 of the last 6 match") || strings.Contains(text, "acquire") {
		t.Errorf("an empty filter being typed still lists the decisions:\n%s", text)
	}

	h.Events = h.Events[:1] // only the routine acquire
	if text := events(atcShow{}); !strings.Contains(text, "0 of 0 decisions") || !strings.HasSuffix(text, "   nothing but routine lines; / searches them") {
		t.Errorf("only routine lines: none listed, and how to see them:\n%s", text)
	}

	h.Events = nil
	for i := 0; i <= atcEventRows; i++ {
		h.Events = append(h.Events, atcEvent(h.Now, float64(i), "deny", "w", "s", fmt.Sprintf("n=%d", i), false))
	}
	text := events(atcShow{})
	if !strings.Contains(text, "40 of 41 decisions") || !strings.Contains(text, "n=39") || strings.Contains(text, "n=40") {
		t.Errorf("unfiltered, the latest forty:\n%s", text)
	}
	if text := events(atcShow{filter: "deny"}); !strings.Contains(text, "41 of the last 41 match") || !strings.Contains(text, "n=40") {
		t.Errorf("a filter is not cut short:\n%s", text)
	}
}

func TestMemoryTrend(t *testing.T) {
	h := atc.History{MemoryFrom: 1000, MemoryTo: 1000 + 86400, MemoryEvery: 120}
	bars := func(points ...atc.MemoryPoint) string {
		row := []rune(memoryTrend(points, h))
		return string(row[:atcSparkWidth])
	}
	if got := bars(atc.MemoryPoint{T: 1000, MB: 4000}, atc.MemoryPoint{T: 1000 + 43200, MB: 8000}, atc.MemoryPoint{T: 1000 + 86400, MB: 12000}); got != "▁           ▅          █" {
		t.Errorf("each column is a share of the time, blank where nothing was measured: %q", got)
	}
	if got := bars(atc.MemoryPoint{T: 1000, MB: 8000}, atc.MemoryPoint{T: 1000 + 86400, MB: 8010}); got != "█                      █" {
		t.Errorf("ten megabytes is not a trend: %q", got)
	}
	if got := bars(atc.MemoryPoint{T: 1000, MB: 9024}, atc.MemoryPoint{T: 1000 + 100, MB: 8000}); got != "▁                       " {
		t.Errorf("the later of two measurements in one column is the one shown: %q", got)
	}
	if got := memoryTrend([]atc.MemoryPoint{{T: 1000 + 86400, MB: 8192}}, h); !strings.HasSuffix(strings.TrimRight(got, " "), "█ 8.0 GB (8.0 to 8.0)") {
		t.Errorf("one measurement: %q", got)
	}
	// A history of one measurement has one moment and one column.
	h.MemoryTo = h.MemoryFrom
	if got := bars(atc.MemoryPoint{T: 1000, MB: 8192}); got != "█                       " {
		t.Errorf("a single moment: %q", got)
	}
	if got, measured := memoryTrend(nil, h), memoryTrend([]atc.MemoryPoint{{T: 1000, MB: 8192}}, h); len([]rune(got)) != len([]rune(measured)) || strings.TrimRight(got, " ") != "not measured" {
		t.Errorf("an emulator with no measurement keeps the column's width: %q against %q", got, measured)
	}
}

func TestRestartText(t *testing.T) {
	now := float64(1_800_000_000)
	clock := time.Unix(int64(now-600), 0).Format("15:04")
	for want, r := range map[string]*atc.Restart{
		"no restart in the log": nil,
		"restarted " + clock + " (requested), was 12.0 GB, freed about 4.0 GB": {At: now - 600, Outcome: "recycled", Why: "requested", BeforeMB: 12288, AfterMB: 8192},
		"restarted " + clock + " (automatic sweep), was 12.0 GB":               {At: now - 600, Outcome: "recycled", Why: "automatic sweep", BeforeMB: 12288},
		"restarted " + clock + " (trigger not logged)":                         {At: now - 600, Outcome: "recycled"},
		"restarting since " + clock + " (requested), was 12.0 GB":              {At: now - 600, Outcome: "running", Why: "requested", BeforeMB: 12288},
		"restart FAILED " + clock + " (requested)":                             {At: now - 600, Outcome: "failed", Why: "requested"},
		"restart started " + clock + ", no result logged":                      {At: now - 600, Outcome: "unknown", Why: "requested", BeforeMB: 12288},
	} {
		if got := restartText(atc.EmulatorHistory{Restart: r}, now, false); got != want {
			t.Errorf("restartText(%+v) = %q, want %q", r, got, want)
		}
	}
}

func TestATCWhen(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 30, 0, time.Local)
	for _, c := range []struct {
		ago  time.Duration
		want string
	}{{0, "00:00"}, {30 * time.Second, "00:00"}, {31 * time.Second, "Dec 06 23:59"}, {365 * 24 * time.Hour, "Dec 07 00:00"}} {
		if got := atcWhen(float64(now.Add(-c.ago).Unix()), float64(now.Unix()), "15:04"); got != c.want {
			t.Errorf("%v before half past midnight is %q, want %q", c.ago, got, c.want)
		}
	}
	if got := atcWhen(0, float64(now.Unix()), "15:04"); got != "?" {
		t.Errorf("no time is %q, want ?", got)
	}
}

// TestATCFilterAndToggleKeys: / types a filter for the events, during which letters and
// digits are text, not tab switches; enter keeps it, esc clears it; l shows lapsed leases.
func TestATCFilterAndToggleKeys(t *testing.T) {
	m := NewModel(styleApp(t, false), 0, 600)
	m.width, m.height, m.activeTab = 160, 14, tabATC
	m.atc, m.atcRead, m.atcSnap = &atc.Env{}, true, atcFixture()
	m.atcHist, m.atcHistRead = atcHistoryFixture(), true
	char := func(c rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: c, Text: string(c)} }
	press := func(keys ...tea.KeyPressMsg) tea.Cmd {
		t.Helper()
		var cmd tea.Cmd
		for _, key := range keys {
			var next tea.Model
			next, cmd = m.Update(key)
			m = next.(Model)
		}
		return cmd
	}
	view := func() string { return strings.Join(m.atcView(150, 0), "\n") }

	if strings.Contains(view(), "RECENT EVENTS") {
		t.Fatal("the window is too short to show the events from the top")
	}
	press(char('/'))
	if !m.atcFiltering || !strings.Contains(view(), "RECENT EVENTS  filter: ▏") || !strings.Contains(view(), "esc clear filter") || !strings.Contains(view(), "enter keep filter") {
		t.Errorf("/ starts a filter and brings the events into view:\n%s", view())
	}
	if cmd := press(char('1'), char('a'), char('Q'), char(' '), char('q'), char('t'), char('r'), char('l'), char('/'), char('3')); cmd != nil ||
		m.activeTab != tabATC || m.atcFilter != "1aQ qtrl/3" || m.atcLapsed || m.helpOpen {
		t.Errorf("while a filter is typed every character is the filter's: tab %d, filter %q, cmd %v", m.activeTab, m.atcFilter, cmd)
	}
	press(tea.KeyPressMsg{Code: uv.KeyBackspace}, tea.KeyPressMsg{Code: uv.KeyBackspace})
	if m.atcFilter != "1aQ qtrl" {
		t.Errorf("backspace takes the last character: %q", m.atcFilter)
	}
	scroll := m.atcScroll
	press(tea.KeyPressMsg{Code: uv.KeyUp})
	if m.atcScroll != scroll-1 || !m.atcFiltering {
		t.Errorf("the arrows still scroll while a filter is typed: %d -> %d", scroll, m.atcScroll)
	}
	press(tea.KeyPressMsg{Code: uv.KeyEnter})
	if m.atcFiltering || m.atcFilter != "1aQ qtrl" || !strings.Contains(view(), "filter: 1aQ qtrl  0 of the last 6 match") || strings.Contains(view(), "keep filter") {
		t.Errorf("enter keeps the filter and ends the typing:\n%s", view())
	}
	press(char('l'))
	if !m.atcLapsed || m.atcFilter != "1aQ qtrl" {
		t.Error("with the typing over, l is the lapsed-leases key again")
	}
	if press(char('l')); m.atcLapsed {
		t.Error("l again hides them")
	}
	press(tea.KeyPressMsg{Code: uv.KeyEscape})
	if m.atcFilter != "" || m.activeTab != tabATC {
		t.Errorf("esc clears a kept filter: %q", m.atcFilter)
	}

	// esc while typing clears and ends in one step; an empty backspace is harmless.
	press(char('/'), tea.KeyPressMsg{Code: uv.KeyBackspace}, char('x'), tea.KeyPressMsg{Code: uv.KeyEscape})
	if m.atcFiltering || m.atcFilter != "" {
		t.Errorf("esc while typing: filtering=%v filter=%q", m.atcFiltering, m.atcFilter)
	}
	// Leaving the tab ends the typing, so the next tab's keys are its own, and keeps the filter.
	press(char('/'), char('x'), tea.KeyPressMsg{Code: uv.KeyTab})
	if m.activeTab == tabATC || m.atcFiltering || m.atcFilter != "x" {
		t.Errorf("tab leaves the tab mid-filter: tab %d filtering=%v filter=%q", m.activeTab, m.atcFiltering, m.atcFilter)
	}
	press(char('3'), char('/'))
	if cmd := press(tea.KeyPressMsg{Code: 'c', Mod: uv.ModCtrl}); cmd == nil {
		t.Error("ctrl+c quits even while a filter is typed")
	}
	press(tea.KeyPressMsg{Code: uv.KeyEscape})

	// Not filtering, every key the tab had before still does what it did.
	for _, s := range []struct {
		key  rune
		want int
	}{{'1', tabTracker}, {'a', tabATC}, {'t', tabJobs}, {'3', tabATC}, {'2', tabJobs}, {'3', tabATC}} {
		if press(char(s.key)); m.activeTab != s.want {
			t.Errorf("after %q activeTab = %d, want %d", s.key, m.activeTab, s.want)
		}
	}
	if press(char('h')); !m.helpOpen {
		t.Error("h opens help from the ATC tab")
	}
}

// TestATCViewWithHistory: the history scrolls with the board in a short window, says so
// while it has not been read, and the footer names the new keys.
func TestATCViewWithHistory(t *testing.T) {
	m := NewModel(styleApp(t, false), 0, 600)
	m.width, m.height, m.activeTab = 120, 12, tabATC
	m.atc, m.atcRead, m.atcSnap = &atc.Env{}, true, atcFixture()
	m.atcScroll = 1 << 30
	bottom := strings.Join(m.atcView(100, 0), "\n")
	if !strings.Contains(bottom, " HISTORY\n   reading the logs…") || strings.Contains(bottom, "WAITS") {
		t.Errorf("before the first read the history says it is being read:\n%s", bottom)
	}
	m.atcHist, m.atcHistRead = atcHistoryFixture(), true
	lines := m.atcView(100, 0)
	bottom = strings.Join(lines, "\n")
	_, body, eventsAt := m.atcBody()
	if len(lines) > m.height || !strings.Contains(bottom, body[len(body)-1]) || !strings.Contains(body[eventsAt], "RECENT EVENTS") {
		t.Errorf("scrolled to the end, the last event is shown within the window:\n%s", bottom)
	}
	if strings.Contains(bottom, "\x1b") {
		t.Error("no escape codes when color is off")
	}
	m.width = 400
	if hint := m.atcView(390, 0); !strings.Contains(hint[len(hint)-1], "↑/↓ scroll · r refresh · / filter events · l show lapsed · o dashboard · 1 Tracker · 2 Jobs · s settings · ? help · q quit") {
		t.Errorf("the footer names the keys: %q", hint[len(hint)-1])
	}
	for _, line := range strings.Split(m.render(), "\n") {
		if visibleWidth(line) > 400 {
			t.Errorf("a line is wider than the window: %q", line)
		}
	}
	m.width = 40
	for _, line := range strings.Split(m.render(), "\n") {
		if visibleWidth(line) > 40 {
			t.Errorf("in a narrow window a line is wider than it: %q", line)
		}
	}
}

// TestATCHistoryIsReadApartFromTheBoard: the history is asked for when the tab opens and
// every atcHistorySeconds while it is shown, not with each three-second board read, and
// not at all while another tab is shown.
func TestATCHistoryIsReadApartFromTheBoard(t *testing.T) {
	t.Setenv("ATC_DIR", t.TempDir())
	t.Setenv("ATC_CONFIG", "")
	env, err := atc.Open()
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(styleApp(t, false), 0, 100000)
	m.atc = env
	tick := func(n int) {
		for i := 0; i < n; i++ {
			nm, _ := m.Update(secondMsg{})
			m = nm.(Model)
		}
	}
	tick(atcHistorySeconds + 5)
	if m.atcHistLoading || m.atcLoading {
		t.Fatal("nothing is read while the Tracker is shown")
	}
	nm, cmd := m.Update(tea.KeyPressMsg{Code: '3', Text: "3"})
	m = nm.(Model)
	if cmd == nil || !m.atcHistLoading || !m.atcLoading {
		t.Fatalf("opening the tab reads the board and the history: cmd=%v board=%v history=%v", cmd != nil, m.atcLoading, m.atcHistLoading)
	}
	// The reads come back.
	if m.refreshATCHistory() != nil {
		t.Error("a second read is not started while one is under way")
	}
	m.atcHistLoading = false
	msg := m.refreshATCHistory()()
	nm, _ = m.Update(msg)
	m = nm.(Model)
	nm, _ = m.Update(atcSnapshotMsg{snap: atcFixture()})
	m = nm.(Model)
	if _, ok := msg.(atcHistoryMsg); !ok || !m.atcHistRead || m.atcHistLoading || m.atcHist.Window != 86400 {
		t.Fatalf("the history that was read is kept: %T read=%v loading=%v", msg, m.atcHistRead, m.atcHistLoading)
	}

	boards := 0
	for i := 1; i < atcHistorySeconds; i++ {
		tick(1)
		if m.atcLoading {
			boards++
			m.atcLoading = false
		}
		if m.atcHistLoading {
			t.Fatalf("the history is read again after %d seconds, not %d", i, atcHistorySeconds)
		}
	}
	if boards < (atcHistorySeconds-1)/atcRefreshSeconds {
		t.Errorf("meanwhile the board was read %d times", boards)
	}
	if tick(1); !m.atcHistLoading {
		t.Errorf("after %d seconds on the tab the history is read again", atcHistorySeconds)
	}

	// Coming back to the tab soon after does not read it again; later, or on r, it does.
	m.atcHistLoading = false
	nm, _ = m.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	m = nm.(Model)
	tick(atcHistorySeconds - 1)
	nm, _ = m.Update(tea.KeyPressMsg{Code: '3', Text: "3"})
	if m = nm.(Model); m.atcHistLoading {
		t.Error("a history read moments ago is not read again on return")
	}
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	if m = nm.(Model); !m.atcHistLoading {
		t.Error("r reads the history too")
	}
	m.atcHistLoading = false
	nm, _ = m.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	m = nm.(Model)
	tick(atcHistorySeconds)
	nm, _ = m.Update(tea.KeyPressMsg{Code: '3', Text: "3"})
	if m = nm.(Model); !m.atcHistLoading {
		t.Error("a history that has gone stale is read on return")
	}
}

func TestATCLinesDiskTrendAndLedger(t *testing.T) {
	s := atcFixture()
	s.Disk.FreeBytes, s.Disk.TotalBytes = 300<<30, 1000<<30
	header, body := atcLines(s, atcShow{}, false)
	if text := strings.Join(header, "\n") + strings.Join(body, "\n"); strings.Contains(text, "falling") || strings.Contains(text, "WHERE THE SPACE IS") {
		t.Errorf("nothing is said of a rate or a ledger that is not known:\n%s", text)
	}
	s.Disk.Trend = "falling 12.0 GB an hour over the last 90m; builds would be held in about 23 h"
	s.Disk.LedgerAt = s.Now - 7200
	s.Disk.Ledger = []atc.LedgerRow{{Path: "/w/worktrees", GB: 310.5, ChangeGB: 12.1, Compared: true}, {Path: "/w/.gradle", GB: 120}}
	header, body = atcLines(s, atcShow{}, false)
	if !strings.Contains(header[0], "disk 300.0 GB free of 1000.0 GB, falling 12.0 GB an hour over the last 90m; builds would be held in about 23 h") {
		t.Errorf("the summary carries the rate: %q", header[0])
	}
	text := strings.Join(body, "\n")
	for _, want := range []string{"WHERE THE SPACE IS (measured 2h00m ago)", "      310.5 GB    +12.1  /w/worktrees", "      120.0 GB           /w/.gradle"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// startsNothing is the machine, except that what would be started is only noted.
type startsNothing struct {
	atc.World
	started [][]string
}

func (w *startsNothing) Start(argv []string, _ string) error {
	w.started = append(w.started, argv)
	return nil
}

// TestATCDashboardKey: o on the ATC tab opens the running dashboard in the browser; when
// none runs it starts one and says so, and opens nothing until it is there.
func TestATCDashboardKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ATC_DIR", dir)
	t.Setenv("ATC_CONFIG", "")
	marker, opener := filepath.Join(dir, "url.txt"), filepath.Join(dir, "opener.sh")
	if err := os.WriteFile(opener, []byte("#!/bin/bash\nprintf '%s' \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_OPEN_CMD", opener)
	env, err := atc.Open()
	if err != nil {
		t.Fatal(err)
	}
	world := &startsNothing{World: env.World}
	env.World = world
	m := NewModel(styleApp(t, false), 0, 600)
	m.width, m.height, m.activeTab = 200, 14, tabATC
	m.atc, m.atcRead, m.atcSnap = env, true, atcFixture()
	o := tea.KeyPressMsg{Code: 'o', Text: "o"}
	press := func() tea.Cmd {
		next, cmd := m.Update(o)
		m = next.(Model)
		return cmd
	}

	if cmd := press(); cmd != nil {
		t.Error("no dashboard runs yet: nothing to open")
	}
	if len(world.started) != 1 || strings.Join(world.started[0][1:], " ") != "atc dashboard" {
		t.Fatalf("no dashboard runs: one is started: %q", world.started)
	}
	if view := m.atcView(190, 0); !strings.Contains(view[len(view)-1], "starting the ATC dashboard") {
		t.Errorf("the footer says it is being started: %q", view[len(view)-1])
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(filepath.Join(dir, "dashboard.json"), []byte(fmt.Sprintf(`{"pid": %d, "port": %d}`, os.Getpid(), port)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := press()
	if cmd == nil {
		t.Fatal("a dashboard runs: o opens it")
	}
	cmd()
	if got, _ := os.ReadFile(marker); string(got) != fmt.Sprintf("http://127.0.0.1:%d/", port) {
		t.Errorf("opened %q", got)
	}
	if len(world.started) != 1 {
		t.Errorf("a dashboard runs, yet another was started: %q", world.started)
	}

	m.atc = nil
	if cmd := press(); cmd != nil {
		t.Error("without ATC the key does nothing")
	}
}
