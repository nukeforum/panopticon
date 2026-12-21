package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// stallTick delivers a gather whose SELF table is #7 and #8, with run as its stall work.
func stallTick(t *testing.T, m Model, run core.StallRun) Model {
	t.Helper()
	rm := core.RenderModel{GeneratedAt: "t", Table1: []core.Row{{Number: 7, Title: "seven", Review: "✅", Merge: "⛔"},
		{Number: 8, Title: "eight", Review: "✅", Merge: "⛔"}}}
	nm, _ := m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State), stall: run})
	return nm.(Model)
}

func stalledRun() core.StallRun {
	return core.StallRun{Entries: []core.StallEntry{
		{PR: core.StallPR{Number: 7}, Verdict: core.StallVerdict{Stalled: true, Idle: 2*time.Hour + 5*time.Minute,
			Reasons: []core.StallReason{{Code: core.StallNeedsReview, Text: "no approving review on the head commit"},
				{Code: core.StallBehind, Text: "behind develop, which requires branches to be up to date: update the branch"}}}},
		{PR: core.StallPR{Number: 8}, Verdict: core.StallVerdict{Skip: "active 5m ago (< 1h)"}},
	}}
}

// A stalled SELF PR shows the indicator and a reasons line; one that isn't shows
// neither, and a later gather that finds it no longer stalled clears both.
func TestSelfRowShowsStallIndicatorAndReasons(t *testing.T) {
	m := queueModel(t)
	m.width = 200
	m = stallTick(t, m, stalledRun())
	out := m.render()
	if strings.Count(out, "⌛ stalled 2h5m") != 1 {
		t.Fatalf("want one stall indicator:\n%s", out)
	}
	if strings.Count(out, "stalled: ") != 1 || !strings.Contains(out, "stalled: no approving review on the head commit; behind develop") {
		t.Fatalf("reasons line missing:\n%s", out)
	}
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.Contains(l, "eight") && (strings.Contains(l, "⌛") || strings.Contains(lines[min(i+2, len(lines)-1)], "stalled:")) {
			t.Fatalf("#8 is not stalled, yet shows it:\n%s", out)
		}
	}
	// The next gather: nothing stalled.
	m = stallTick(t, m, core.StallRun{Entries: []core.StallEntry{{PR: core.StallPR{Number: 7}, Verdict: core.StallVerdict{Skip: "CI not green (FAILURE)"}}}})
	if out := m.render(); strings.Contains(out, "⌛") || strings.Contains(out, "stalled:") {
		t.Fatalf("no longer stalled, still shown:\n%s", out)
	}
}

// A stalled PR with blockers shows them as "who - what" (ASCII), grouped, after whether
// an agent can act.
func TestSelfRowShowsStallBlockers(t *testing.T) {
	m := queueModel(t)
	m.width = 220
	run := stalledRun()
	run.Entries[0].Verdict.Blockers = []core.StallBlocker{
		{Class: core.StallBlockCodeowners, Who: "aadams_life360", What: "answer your CODEOWNERS ask (ownership change)", Thread: "A"},
		{Class: core.StallBlockNeedsFix, Who: core.StallUser, What: "fix or answer coderabbitai's finding on B.kt", Actionable: true},
		{Class: core.StallBlockCodeowners, Who: "aadams_life360", What: "answer your CODEOWNERS ask (ownership change)", Thread: "B"},
	}
	m = stallTick(t, m, run)
	out := m.render()
	want := "stalled [agent can act]: aadams_life360 - answer your CODEOWNERS ask (ownership change) (x2); user - fix or answer coderabbitai's finding on B.kt"
	if strings.Count(out, "stalled [") != 1 || !strings.Contains(out, want) {
		t.Fatalf("blockers line missing (want %q):\n%s", want, out)
	}
	run.Entries[0].Verdict.Blockers = run.Entries[0].Verdict.Blockers[:1]
	m = stallTick(t, m, run)
	if out := m.render(); !strings.Contains(out, "stalled [waiting on people]: aadams_life360 - answer your CODEOWNERS ask") {
		t.Fatalf("waiting line missing:\n%s", out)
	}
}

// A failed gather keeps the last verdicts (like the rest of the table).
func TestStallVerdictsSurviveAFailedGather(t *testing.T) {
	m := queueModel(t)
	m.width = 200
	m = stallTick(t, m, stalledRun())
	nm, _ := m.Update(collectDoneMsg{err: errors.New("gh down"), reason: "gh down"})
	m = nm.(Model)
	if !strings.Contains(m.render(), "⌛ stalled 2h5m") {
		t.Fatal("a failed gather dropped the stall indicator")
	}
}

func TestStallTransient(t *testing.T) {
	rep := core.StallSyncReport{Open: 2, Stalled: 1, Actions: []core.StallAction{{Kind: "file", PR: 7, Ticket: 3}}}
	quiet := core.StallSyncReport{Open: 2, Actions: []core.StallAction{{Kind: "closed-episode", PR: 7}}}
	for _, c := range []struct {
		run  core.StallRun
		want string
	}{
		{core.StallRun{}, ""},
		{core.StallRun{Report: &quiet}, ""},
		{core.StallRun{Report: &rep}, "stall tickets: 2 open, 1 stalled (0 held only by scripts or bots): filed 1"},
		{core.StallRun{SyncErr: errors.New("agentbus service tickets: exit 1: unknown command")}, "stall tickets: agentbus service tickets: exit 1: unknown command"},
		{core.StallRun{WriteErr: errors.New("disk full")}, "stalled.json: disk full"},
		{core.StallRun{ReadErr: errors.New("unexpected end of JSON input")}, "stalled.json: unexpected end of JSON input"},
		{core.StallRun{BlockersErr: errors.New("gh: rate limited")}, "stall blockers: gh: rate limited"},
	} {
		if got := stallTransient(c.run); !strings.HasPrefix(got, c.want) || (c.want == "" && got != "") {
			t.Errorf("stallTransient(%+v) = %q, want prefix %q", c.run, got, c.want)
		}
	}
	// Through Update: an upkeep failure reaches the status line.
	m := queueModel(t)
	m = stallTick(t, m, core.StallRun{SyncErr: errors.New("no such command")})
	if !strings.Contains(m.transientMsg, "stall tickets: no such command") {
		t.Fatalf("transient %q", m.transientMsg)
	}
}

// The settings row starts off, toggles and persists config.json's stallTickets.
func TestSettingsStallTicketsTogglesAndPersists(t *testing.T) {
	t.Setenv("PANOPTICON_STALL_TICKETS", "")
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setStallTickets)
	if m.app.StallTickets || !strings.Contains(m.render(), "Keeps one agentbus ticket per stalled PR") {
		t.Fatalf("precondition: stall tickets should start off with its description shown")
	}
	for _, want := range []bool{true, false} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.StallTickets != want {
			t.Fatalf("right: want %v, got %v", want, m.app.StallTickets)
		}
		if got := m.app.ReadFullConfig().StallTickets; got == nil || *got != want {
			t.Errorf("stall tickets %v not persisted, config has %v", want, got)
		}
	}
}

func TestHelpOverlayHasStallLegend(t *testing.T) {
	m := queueModel(t)
	if got := strings.Join(m.helpPanel(200), "\n"); !strings.Contains(got, "⌛ stalled <idle>") {
		t.Fatalf("help lacks the stall legend:\n%s", got)
	}
}

// countingStore is a stall ticket store that only counts reads (and fails them, so
// the upkeep writes nothing).
type countingStore struct{ reads int }

func (c *countingStore) Service() string { return "prstall" }
func (c *countingStore) Tickets() ([]core.StallTicket, error) {
	c.reads++
	return nil, errors.New("fake store: no tickets here")
}
func (c *countingStore) File(core.NewStallTicket) (int64, error) { return 0, errors.New("unused") }
func (c *countingStore) Label(int64, []string) error             { return errors.New("unused") }
func (c *countingStore) Comment(int64, string) error             { return errors.New("unused") }
func (c *countingStore) Close(int64, string) error               { return errors.New("unused") }
func (c *countingStore) Announce(string, string) error           { return errors.New("unused") }

// The gather judges stalls and writes stalled.json; it reaches the ticket store only
// when the setting is on.
func TestCollectCmdProcessesStallsPerSetting(t *testing.T) {
	m := queueModel(t)
	facts := `{"generatedAt":"g","prs":[{"number":7,"authoredByMe":true,"title":"seven","rd":"APPROVED","ms":"BLOCKED","headOid":"h",` +
		`"stall":{"author":"me","committedAt":"2026-08-10T00:00:00Z","rollup":"SUCCESS","checksComplete":true,` +
		`"checks":[{"name":"ci","status":"COMPLETED","result":"SUCCESS","done":"2026-08-10T01:00:00Z"}],` +
		`"reviews":[{"author":"alice","state":"APPROVED","commit":"h","at":"2026-08-10T00:30:00Z"}]}}]}`
	f := filepath.Join(t.TempDir(), "facts.json")
	if err := os.WriteFile(f, []byte(facts), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+f)
	store := &countingStore{}
	m.app.StallStore = store
	for _, on := range []bool{false, true} {
		m.app.StallTickets = on
		done, ok := m.collectCmd()().(collectDoneMsg)
		if !ok || done.err != nil {
			t.Fatalf("collect: %+v", done)
		}
		if len(done.stall.Entries) != 1 || !done.stall.Entries[0].Verdict.Stalled {
			t.Fatalf("on=%v: entries %+v", on, done.stall.Entries)
		}
		if wantReads := map[bool]int{false: 0, true: 1}[on]; store.reads != wantReads || (on && done.stall.SyncErr == nil) {
			t.Fatalf("on=%v: %d store reads, sync err %v", on, store.reads, done.stall.SyncErr)
		}
	}
	if sf, err := m.app.ReadStalled(); err != nil || len(sf.Stalled()) != 1 {
		t.Fatalf("stalled.json %+v %v", sf, err)
	}
}
