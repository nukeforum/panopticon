package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNewAppStallTicketsPrecedence: stall tickets follow env > config.json > OFF, and
// round-trip config.json.
func TestNewAppStallTicketsPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_STALL_TICKETS", "")
	if a := NewApp(false, false); a.StallTickets {
		t.Errorf("stall tickets should default off")
	}
	on := true
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, StallTickets: &on})
	if a := NewApp(false, false); !a.StallTickets {
		t.Errorf("config on should win over the default")
	}
	if c := newTestApp(dir).ReadFullConfig(); c.StallTickets == nil || !*c.StallTickets {
		t.Errorf("config round-trip lost stallTickets: %+v", c)
	}
	t.Setenv("PANOPTICON_STALL_TICKETS", "0")
	if a := NewApp(false, false); a.StallTickets {
		t.Errorf("PANOPTICON_STALL_TICKETS=0 should turn it off over config")
	}
	off := false
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, StallTickets: &off})
	t.Setenv("PANOPTICON_STALL_TICKETS", "1")
	if a := NewApp(false, false); !a.StallTickets {
		t.Errorf("env should win over config")
	}
	if a := NewApp(false, false); a.StalledPath != filepath.Join(dir, "stalled.json") {
		t.Errorf("stalled path %q", a.StalledPath)
	}
}

// stallFacts is a gather with one stalled SELF PR (#7), one active (#8), one OTHERS PR
// and one SELF PR without stall input (#9).
func stallFacts(now time.Time) Facts {
	in := func(pr StallPR) *StallInput {
		return &StallInput{Author: pr.Author, DefaultBranch: pr.DefaultBranch, CommittedAt: pr.CommittedAt, Rollup: pr.Rollup,
			Checks: pr.Checks, ChecksComplete: pr.ChecksComplete, Reviews: pr.Reviews, Opinions: pr.Opinions, Threads: pr.Threads, Comments: pr.Comments}
	}
	fact := func(pr StallPR) PRFact {
		return PRFact{Number: pr.Number, AuthoredByMe: true, Title: pr.Title, URL: pr.URL, RD: pr.ReviewDecision, MS: pr.MergeState,
			Base: pr.Base, HeadOid: pr.HeadOID, Stall: in(pr)}
	}
	stalled, active := greenPR(7), greenPR(8)
	stalled.Title = "seven"
	active.Comments = []StallEvent{{Author: "bob", At: now.Add(-time.Minute)}}
	return Facts{GeneratedAt: "2026-12-15T14:00:00Z", PRs: []PRFact{fact(stalled), fact(active),
		{Number: 100, Title: "other"}, {Number: 9, AuthoredByMe: true, Title: "nine"}}}
}

func TestProcessStallsWritesVerdictsAndSkipsTicketsWhenOff(t *testing.T) {
	a := newTestApp(t.TempDir())
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	a.StallStore = store
	run := a.ProcessStalls(stallFacts(now), now, a.StallTickets)
	if run.WriteErr != nil || run.SyncErr != nil || run.Report != nil {
		t.Fatalf("run %+v", run)
	}
	if store.writes != 0 {
		t.Fatal("the setting is off, yet tickets were written")
	}
	if len(run.Entries) != 2 || !run.Entries[0].Verdict.Stalled || run.Entries[1].Verdict.Stalled {
		t.Fatalf("entries %+v", run.Entries)
	}
	f, err := a.ReadStalled()
	if err != nil {
		t.Fatal(err)
	}
	if f.GeneratedAt != "2026-12-15T14:00:00Z" || f.Threshold != "1h" || len(f.PRs) != 2 || len(f.Stalled()) != 1 || f.Stalled()[0].Number != 7 {
		t.Fatalf("stalled.json %+v", f)
	}
}

func TestProcessStallsKeepsTicketsWhenOn(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "life360/android"
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	a.StallTickets, a.StallStore = true, store
	run := a.ProcessStalls(stallFacts(now), now, a.StallTickets)
	if run.SyncErr != nil || run.Report == nil || stallKinds(*run.Report) != "file" || run.Report.Open != 3 {
		t.Fatalf("run %+v / %+v", run, run.Report)
	}
	if len(store.tickets) != 1 || store.tickets[0].Title != "Stalled PR android#7: seven" {
		t.Fatalf("tickets %+v", store.tickets)
	}
	// On, but no store: reported, nothing else.
	a.StallStore = nil
	if run := a.ProcessStalls(stallFacts(now), now, a.StallTickets); run.SyncErr == nil || run.Report != nil {
		t.Fatalf("no store: %+v", run)
	}
	// A failing store is reported; the verdicts are still written.
	store.failList = errors.New("agentbus: no such command")
	a.StallStore = store
	_ = os.Remove(a.StalledPath)
	if run := a.ProcessStalls(stallFacts(now), now, a.StallTickets); run.SyncErr == nil || !strings.Contains(run.SyncErr.Error(), "no such command") {
		t.Fatalf("failing store: %+v", run)
	}
	if _, err := a.ReadStalled(); err != nil {
		t.Fatalf("verdicts not written on a failed upkeep: %v", err)
	}
}

// The 2026-12-18 regression (android#45006): a check re-completing on an unchanged,
// green head between gathers must not close the stall ticket as "active 2m ago". The
// next gather reads the previous verdict from stalled.json and keeps the clock.
func TestProcessStallsKeepsTheClockWhenACheckReCompletesOnTheSameHead(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "life360/android"
	now := stallT0.Add(2 * time.Hour)
	store := &fakeStallStore{now: &now}
	a.StallTickets, a.StallStore = true, store
	if run := a.ProcessStalls(stallFacts(now), now, a.StallTickets); run.ReadErr != nil || run.SyncErr != nil || stallKinds(*run.Report) != "file" {
		t.Fatalf("first gather %+v / %+v", run, run.Report)
	}
	// Cycode re-scans #7's head; nothing else happens.
	now = now.Add(10 * time.Minute)
	facts := stallFacts(now)
	facts.PRs[0].Stall.Checks = append(facts.PRs[0].Stall.Checks,
		StallCheck{Name: "Cycode: Secrets", Status: "COMPLETED", Result: "SUCCESS", Done: now.Add(-2 * time.Minute)})
	run := a.ProcessStalls(facts, now, a.StallTickets)
	if run.ReadErr != nil || run.SyncErr != nil {
		t.Fatalf("second gather %+v", run)
	}
	v := run.Entries[0].Verdict
	if !v.Stalled || !v.CIDone.Equal(stallT0) || !v.Since.Equal(stallT0) {
		t.Fatalf("the re-completed check restarted the clock: %+v", v)
	}
	if k := stallKinds(*run.Report); k != "" || !store.tickets[0].Open {
		t.Fatalf("ticket upkeep %q, ticket %+v", k, store.tickets[0].StallTicket)
	}
}

// An unreadable stalled.json is reported, and the PRs are judged without it.
func TestProcessStallsReportsAnUnreadablePreviousFile(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := os.WriteFile(a.StalledPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := stallT0.Add(2 * time.Hour)
	run := a.ProcessStalls(stallFacts(now), now, false)
	if run.ReadErr == nil || run.WriteErr != nil || len(run.Entries) != 2 || !run.Entries[0].Verdict.Stalled {
		t.Fatalf("run %+v", run)
	}
	if run := a.ProcessStalls(stallFacts(now), now, false); run.ReadErr != nil {
		t.Fatalf("the rewritten file should read back: %v", run.ReadErr)
	}
}

func TestRunStalled(t *testing.T) {
	a := newTestApp(t.TempDir())
	out := a.Out.(*bytes.Buffer)
	errb := a.Err.(*bytes.Buffer)
	// No gather yet.
	if code := a.RunStalled(nil); code != 1 || !strings.Contains(errb.String(), "no stall verdicts yet") {
		t.Fatalf("no file: code %d, err %q", code, errb.String())
	}
	if code := a.RunStalled([]string{"--bogus"}); code != 1 || !strings.Contains(errb.String(), "unknown option '--bogus'") {
		t.Fatalf("bad flag: code %d, err %q", code, errb.String())
	}
	// None stalled.
	now := stallT0.Add(10 * time.Minute)
	a.ProcessStalls(stallFacts(now), now, a.StallTickets)
	out.Reset()
	if code := a.RunStalled(nil); code != 0 || !strings.HasPrefix(out.String(), "No stalled PRs (gather of 2026-12-15T14:00:00Z, threshold 1h).") {
		t.Fatalf("none stalled: %d %q", code, out.String())
	}
	out.Reset()
	if code := a.RunStalled([]string{"--json"}); code != 0 || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("none stalled, json: %d %q", code, out.String())
	}
	// One stalled.
	now = stallT0.Add(2 * time.Hour)
	a.ProcessStalls(stallFacts(now), now, a.StallTickets)
	out.Reset()
	if code := a.RunStalled(nil); code != 0 || !strings.Contains(out.String(), "1 stalled PR(s)") || !strings.Contains(out.String(), "#7 seven") ||
		!strings.Contains(out.String(), "quiet 2h since") || !strings.Contains(out.String(), "[quiet]") ||
		!strings.Contains(out.String(), "- green, approved and quiet") || strings.Contains(out.String(), "#8") ||
		!strings.Contains(out.String(), "  > reviewers — approve: 1 of 2 people approved (stale approvals count)\n") {
		t.Fatalf("one stalled: %d %q", code, out.String())
	}
	out.Reset()
	if code := a.RunStalled([]string{"--json"}); code != 0 {
		t.Fatalf("json code %d", code)
	}
	var recs []StalledRecord
	if err := json.Unmarshal(out.Bytes(), &recs); err != nil || len(recs) != 1 || recs[0].Number != 7 || recs[0].Verdict.Reasons[0].Code != StallQuiet {
		t.Fatalf("json %v %q", err, out.String())
	}
	// A corrupt file is an error, not "none stalled".
	_ = os.WriteFile(a.StalledPath, []byte("{"), 0o600)
	if code := a.RunStalled(nil); code != 1 {
		t.Fatalf("corrupt file: code %d", code)
	}
}

func TestPRStateViaFakeGh(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$3\" in 5) echo '{\"state\":\"MERGED\"}' ;; 6) echo 'not json' ;; 7) echo '{}' ;; *) echo 'no such PR' >&2; exit 1 ;; esac\n"
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	if s, err := a.PRState(5); err != nil || s != "MERGED" {
		t.Fatalf("state %q %v", s, err)
	}
	for _, n := range []int{6, 7, 8} {
		if s, err := a.PRState(n); err == nil {
			t.Errorf("#%d: want an error, got %q", n, s)
		}
	}
}

// poll judges the gather, writes stalled.json, keeps the tickets when the setting is on
// and says so; a failing store is reported without failing the poll.
func TestPollProcessesStalls(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_STALL_TICKETS", "1")
	// A PR green and approved long ago, BLOCKED: stalled at any real "now".
	facts := `{"generatedAt":"2026-08-13T00:00:00Z","prs":[{"number":7,"authoredByMe":true,"title":"seven","url":"https://gh/7","isDraft":false,` +
		`"rd":"APPROVED","ms":"BLOCKED","c":0,"r":1,"lastReview":null,"fails":[],"stale":false,"myLastActivityAt":null,"latestOthersActivityAt":null,"headOid":"h",` +
		`"stall":{"author":"me","committedAt":"2026-08-10T00:00:00Z","rollup":"SUCCESS","checksComplete":true,` +
		`"checks":[{"name":"ci","status":"COMPLETED","result":"SUCCESS","done":"2026-08-10T01:00:00Z"}],` +
		`"reviews":[{"author":"alice","state":"APPROVED","commit":"h","at":"2026-08-10T00:30:00Z"}]}}]}`
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+writeFile(t, t.TempDir(), "facts.json", facts))
	a := NewApp(false, false)
	_ = a.WriteConfig(600, "acme/widgets", "")
	now := time.Now()
	store := &fakeStallStore{now: &now}
	var out, errb bytes.Buffer
	a.Out, a.Err, a.StallStore = &out, &errb, store
	if code := a.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "Stalled: 1 PR(s)") || !strings.Contains(out.String(), "Stall tickets: 1 open, 1 stalled") ||
		len(store.tickets) != 1 || store.tickets[0].Title != "Stalled PR widgets#7: seven" {
		t.Fatalf("out %q, tickets %+v", out.String(), store.tickets)
	}
	if f, err := a.ReadStalled(); err != nil || len(f.Stalled()) != 1 {
		t.Fatalf("stalled.json %+v %v", f, err)
	}
	// Steady state: nothing more to say about tickets.
	out.Reset()
	if code := a.RunPoll(nil); code != 0 || strings.Contains(out.String(), "Stall tickets:") || len(store.tickets) != 1 {
		t.Fatalf("second poll %d %q", code, out.String())
	}
	store.failList = errors.New("agentbus: unknown command \"service\"")
	errb.Reset()
	if code := a.RunPoll(nil); code != 0 || !strings.Contains(errb.String(), "stall tickets: agentbus: unknown command") {
		t.Fatalf("failing store: %d %q", code, errb.String())
	}
}
