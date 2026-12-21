package tui

import (
	"io"
	"os"
	"strings"
	"testing"

	"panopticon/internal/core"
)

// (the `key` rune-KeyMsg helper lives in settings_test.go, same package.)

// holdModel builds a watch model with a couple of SELF PRs and SELF row-focused.
func holdModel(t *testing.T) Model {
	t.Helper()
	a := begApp(t) // scratch PANOPTICON_DIR; io.Discard streams
	m := NewModel(a, 0, 600)
	m.width = 120
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 30, Title: "Feature A", URL: "https://gh/30", Review: "👀", Merge: "🟢"},
		{Number: 20, Title: "Feature B", URL: "https://gh/20", Review: "👀", Merge: "🟢"},
	}}
	return m
}

// TestHoldToggleContextSensitive asserts `h` toggles the hold on the focused SELF PR
// ONLY when the SELF panel is row-focused, persists it, and that `h` otherwise opens
// help — while `?` ALWAYS opens help (even while SELF is row-focused).
func TestHoldToggleContextSensitive(t *testing.T) {
	m := holdModel(t)

	// Not row-focused (SECTION focus): `h` opens help, no hold written.
	m.expanded = -1
	mi, _ := m.handleKey(key('h'))
	m = mi.(Model)
	if !m.helpOpen {
		t.Fatalf("h in SECTION focus should open help")
	}
	if len(m.holds.HeldSet()) != 0 {
		t.Fatalf("h in SECTION focus must not hold anything: %+v", m.holds.HeldSet())
	}
	m.helpOpen = false

	// SELF row-focused on row 0 (#30): `h` holds #30 and persists.
	m.expanded = secSelf
	m.rowCursor = 0
	mi, _ = m.handleKey(key('h'))
	m = mi.(Model)
	if m.helpOpen {
		t.Fatalf("h in SELF row-focus should NOT open help")
	}
	if !m.holds.IsHeld(30) {
		t.Fatalf("h should have held #30")
	}
	// Persisted: a fresh load from the same scratch dir sees the hold.
	if !m.app.LoadHolds().IsHeld(30) {
		t.Fatalf("hold #30 was not persisted to holds.json")
	}

	// `h` again unholds #30 (and persists the removal).
	mi, _ = m.handleKey(key('h'))
	m = mi.(Model)
	if m.holds.IsHeld(30) {
		t.Fatalf("second h should have UNheld #30")
	}
	if m.app.LoadHolds().IsHeld(30) {
		t.Fatalf("unhold #30 was not persisted")
	}

	// `?` opens help even while SELF is row-focused (help stays reachable).
	mi, _ = m.handleKey(key('?'))
	m = mi.(Model)
	if !m.helpOpen {
		t.Fatalf("? must ALWAYS open help, even in SELF row-focus")
	}
	if len(m.holds.HeldSet()) != 0 {
		t.Fatalf("? must not toggle a hold: %+v", m.holds.HeldSet())
	}
}

// TestHeldMarkerRendered asserts the ✋ marker shows for an explicitly-held PR AND for
// a draft PR, is absent from a normal PR, and that no SELF row overflows the budget.
func TestHeldMarkerRendered(t *testing.T) {
	m := holdModel(t)
	m.expanded = secSelf
	// #30 explicitly held; #20 is a draft (auto-held); add a third normal PR.
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 30, Title: "Held one", URL: "https://gh/30", Review: "👀", Merge: "🟢"},
		{Number: 20, Title: "Draft one", URL: "https://gh/20", Review: "👀", Merge: "🟢", Draft: true},
		{Number: 10, Title: "Normal one", URL: "https://gh/10", Review: "👀", Merge: "🟢"},
	}}
	holdOnDisk(t, &m, 30)

	_, body, _ := m.buildFrame()
	rowFor := func(title string) string {
		for _, ln := range body {
			if strings.Contains(escRe.ReplaceAllString(ln, ""), title) {
				return ln
			}
		}
		t.Fatalf("row for %q not found", title)
		return ""
	}
	if !strings.Contains(rowFor("Held one"), "✋") {
		t.Errorf("explicitly-held row should carry the ✋ marker")
	}
	if !strings.Contains(rowFor("Draft one"), "✋") {
		t.Errorf("draft row should carry the ✋ marker (auto-held)")
	}
	if strings.Contains(rowFor("Normal one"), "✋") {
		t.Errorf("normal row must NOT carry the ✋ marker")
	}
	// No SELF row overflows the content budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range body {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("SELF body line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}

// The job→SELF association band was retired in Phase 2 (association now lives in the PR
// status line above the emulator on the Jobs tab), so its highlight test is gone.

// holdOnDisk holds PRs the way the watch's own h does (core.SetHolds), and folds the
// result into the model, for tests that need a PR held before they act.
func holdOnDisk(t *testing.T, m *Model, nums ...int) {
	t.Helper()
	if _, _, err := m.app.SetHolds(nums, true); err != nil {
		t.Fatal(err)
	}
	m.reloadHolds()
}

// cliHold runs `panopticon hold` (held) or `unhold` as another process would: its own
// App on the same PANOPTICON_DIR (the test's scratch dir, from the env), nothing shared
// with the running model.
func cliHold(t *testing.T, held bool, nums ...string) {
	t.Helper()
	a := core.NewApp(false, false)
	a.Out, a.Err = io.Discard, io.Discard
	run := a.RunUnhold
	if held {
		run = a.RunHold
	}
	if code := run(nums); code != 0 {
		t.Fatalf("hold %v (held=%v) exited %d", nums, held, code)
	}
}

// TestExternalHoldStopsDispatchUntilUnheld: a hold written by `panopticon hold` while the
// watch runs (no second tick in between, so only the collect's own re-read can see it)
// keeps the next collect from dispatching a job; `unhold` lets the collect after that
// dispatch it.
func TestExternalHoldStopsDispatchUntilUnheld(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	t.Cleanup(func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	})
	rm := core.RenderModel{GeneratedAt: "t", DirtySelf: []int{37}, Table1: []core.Row{{Number: 37}}}

	cliHold(t, true, "37")
	m, _ = tick(t, m, rm)
	if len(m.muxSessions) != 0 {
		t.Fatalf("a PR held from the CLI must get no job on the next collect, got %d session(s)", len(m.muxSessions))
	}
	if _, ok := m.jobs.Get(37); ok {
		t.Fatalf("a PR held from the CLI must get no job record")
	}

	cliHold(t, false, "37")
	m, _ = tick(t, m, rm)
	if len(m.muxSessions) != 1 {
		t.Fatalf("after unhold the next collect should dispatch #37, got %d session(s)", len(m.muxSessions))
	}
}

// TestExternalHoldStopsEnqueueUntilUnheld: the same for the merge queue — a PR held
// from the CLI is not sent on the next collect, and is once unheld.
func TestExternalHoldStopsEnqueueUntilUnheld(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	rm := queueRM(core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch})

	cliHold(t, true, "#42")
	m, cmd := tick(t, m, rm)
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 0 {
		t.Fatalf("a PR held from the CLI must not be queued on the next collect, gh saw %v", got)
	}

	cliHold(t, false, "42")
	m, cmd = tick(t, m, rm)
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 || got[0] != "PR_42" {
		t.Errorf("after unhold the next collect should queue #42, gh saw %v", got)
	}
}

// TestHoldKeyKeepsExternalHolds: h on PR A writes only A's entry, so a hold another
// process set on PR B after the watch last read holds.json survives — on disk and in
// the model.
func TestHoldKeyKeepsExternalHolds(t *testing.T) {
	m := holdModel(t) // SELF rows #30 and #20; holds.json read at startup (empty)
	cliHold(t, true, "20")

	m.expanded, m.rowCursor = secSelf, 0 // #30
	mi, _ := m.handleKey(key('h'))
	m = mi.(Model)
	disk := m.app.LoadHolds()
	if !disk.IsHeld(30) || !disk.IsHeld(20) {
		t.Fatalf("h on #30 must keep the external hold on #20: holds.json has %v", disk.Numbers())
	}
	if !m.holds.IsHeld(20) || !m.holds.IsHeld(30) {
		t.Errorf("the model should now see both holds, has %v", m.holds.Numbers())
	}

	// And h again (unhold #30) still leaves #20 held.
	mi, _ = m.handleKey(key('h'))
	m = mi.(Model)
	if got := m.app.LoadHolds().Numbers(); len(got) != 1 || got[0] != 20 {
		t.Errorf("unholding #30 must leave only #20, holds.json has %v", got)
	}
}

// TestSecondTickPicksUpExternalHolds: the 1s tick re-reads holds.json, so the ✋ marker
// and g's refusal follow `panopticon hold` / `unhold` between collects.
func TestSecondTickPicksUpExternalHolds(t *testing.T) {
	m := holdModel(t)
	m.collecting = true // keep the tick from starting a collect
	cliHold(t, true, "30")
	nm, _ := m.Update(secondMsg{})
	m = nm.(Model)
	if !m.holds.IsHeld(30) {
		t.Fatalf("the 1s tick should pick up the external hold on #30")
	}
	cliHold(t, false, "30")
	nm, _ = m.Update(secondMsg{})
	m = nm.(Model)
	if m.holds.IsHeld(30) {
		t.Errorf("the 1s tick should pick up the external unhold of #30")
	}
}

// TestCorruptHoldsKeepLastGood: a holds.json that turns unreadable mid-run does not
// drop the holds in force (that would start jobs on held PRs); the model says so, and
// h refuses rather than overwrite the file.
func TestCorruptHoldsKeepLastGood(t *testing.T) {
	m := holdModel(t)
	holdOnDisk(t, &m, 30)
	if err := os.WriteFile(m.app.HoldsPath, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.reloadHolds()
	if !m.holds.IsHeld(30) {
		t.Fatalf("an unreadable holds.json must keep the last good holds")
	}
	if !strings.Contains(m.transientMsg, "holds.json") {
		t.Errorf("the model should say holds.json is unreadable, got %q", m.transientMsg)
	}
	m.expanded, m.rowCursor = secSelf, 1 // #20
	mi, _ := m.handleKey(key('h'))
	m = mi.(Model)
	if m.holds.IsHeld(20) || !strings.Contains(m.transientMsg, "hold not changed") {
		t.Errorf("h over a corrupt holds.json must refuse, got held=%v msg %q", m.holds.IsHeld(20), m.transientMsg)
	}
}
