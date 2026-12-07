package tui

import (
	"strings"
	"testing"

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
		Disk: atc.DiskView{FreeBytes: 30 << 30, TotalBytes: 926 << 30},
	}
}

// TestATCLines: the board lists running builds with their holders, the lines for a
// slot, only worktrees that are held or waited for, and each emulator's size and state.
func TestATCLines(t *testing.T) {
	header, body := atcLines(atcFixture(), false)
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
	if header, _ := atcLines(low, false); !strings.Contains(strings.Join(header, "\n"), "BUILDS HELD — Disk space is critically low. (panopticon atc cleanup)") {
		t.Errorf("a disk hold is pinned in the header: %q", header)
	}

	_, empty := atcLines(atc.Snapshot{Limit: 4, FreeSlots: 4, LaneSlots: 1}, false)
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
	_, body := atcLines(m.atcSnap, false)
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
