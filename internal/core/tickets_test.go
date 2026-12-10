package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"panopticon/ticketing"
)

// recorderProvider is a compiled-in provider for these tests. It is registered for the
// whole test binary, so with no options it does nothing (a poll in another test is
// unaffected); with {"record":true} it appends each Record to records.json in its state
// dir, and with {"fail":true} Record fails.
type recorderProvider struct {
	env  ticketing.Env
	opts struct{ Record, Fail bool }
}

func (r *recorderProvider) Name() string  { return "recorder" }
func (r *recorderProvider) Title() string { return "Recorder" }
func (r *recorderProvider) Open(env ticketing.Env) error {
	r.env = env
	if len(env.Options) > 0 {
		return json.Unmarshal(env.Options, &r.opts)
	}
	return nil
}
func (r *recorderProvider) Close() error { return nil }
func (r *recorderProvider) Record(prs []ticketing.MergedPR) (ticketing.Outcome, error) {
	if r.opts.Fail {
		return ticketing.Outcome{}, os.ErrPermission
	}
	if !r.opts.Record {
		return ticketing.Outcome{}, nil
	}
	path := filepath.Join(r.env.StateDir, "records.json")
	var all [][]ticketing.MergedPR
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &all)
	}
	all = append(all, prs)
	b, _ := json.Marshal(all)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return ticketing.Outcome{}, err
	}
	return ticketing.Outcome{Message: "recorded " + itoa(len(prs)), Work: []string{"ignored by poll"}}, nil
}
func (r *recorderProvider) Resume() (ticketing.Outcome, error) { return ticketing.Outcome{}, nil }
func (r *recorderProvider) Work(context.Context, string) (ticketing.Outcome, error) {
	panic("poll must never run ticket work")
}
func (r *recorderProvider) Act(string, string) (ticketing.Outcome, error) {
	return ticketing.Outcome{}, nil
}
func (r *recorderProvider) Items() ([]ticketing.Item, error)       { return nil, nil }
func (r *recorderProvider) Settings() ([]ticketing.Setting, error) { return nil, nil }
func (r *recorderProvider) Set(string, string) (ticketing.Outcome, error) {
	return ticketing.Outcome{}, nil
}

func init() { ticketing.Register(func() ticketing.Provider { return &recorderProvider{} }) }

func readRecords(t *testing.T, dir string) [][]ticketing.MergedPR {
	t.Helper()
	var all [][]ticketing.MergedPR
	if b, err := os.ReadFile(filepath.Join(dir, "records.json")); err == nil {
		if err := json.Unmarshal(b, &all); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

func TestMergedSelfFromDerivedState(t *testing.T) {
	facts := Facts{PRs: []PRFact{
		{Number: 1, AuthoredByMe: true, Title: "[ABC-1] mine"},
		{Number: 2, AuthoredByMe: false, Title: "[ABC-2] theirs"},
		{Number: 3, AuthoredByMe: true, Title: "[ABC-3] mine, closed"},
	}}
	stored := StateToPrior(Derive(facts, PriorState{}, nil).State)
	mc := []DispRec{
		{Number: 1, Disposition: "merged"},
		{Number: 2, Disposition: "merged"},
		{Number: 3, Disposition: "closed"},
		{Number: 4, Disposition: "merged"}, // never stored
	}
	got := MergedSelf(mc, stored)
	if len(got) != 1 || got[0].Number != 1 {
		t.Fatalf("MergedSelf = %+v, want only #1", got)
	}
	if MergedSelf(nil, stored) != nil {
		t.Errorf("no dispositions should yield nothing")
	}
}

// TestDispositionCarriesBase: the gh disposition lookup asks for baseRefName and records
// it, so a ticketing provider knows which branch the PR merged into.
func TestDispositionCarriesBase(t *testing.T) {
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
	dir := t.TempDir()
	fake := filepath.Join(dir, "fakegh")
	script := "#!/bin/bash\ncase \"$*\" in *baseRefName*) " +
		`echo '{"state":"MERGED","mergedAt":"2026-12-03T00:00:00Z","title":"[ABC-7] t","url":"u","baseRefName":"develop"}';; ` +
		"*) exit 1;; esac\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	a := newTestApp(dir)
	a.Repo = "acme/widgets"
	got := a.ComputeMergedClosed(nil, PriorState{"7": {}})
	if len(got) != 1 || got[0].Base != "develop" || got[0].Disposition != "merged" || got[0].Number != 7 {
		t.Fatalf("disposition = %+v, want #7 merged into develop", got)
	}
}

func TestTicketPRs(t *testing.T) {
	got := TicketPRs([]DispRec{{Number: 3, Title: "t", URL: "u", Base: "develop", Disposition: "merged"}})
	want := []ticketing.MergedPR{{Number: 3, Title: "t", URL: "u", Base: "develop"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TicketPRs = %+v", got)
	}
	if got := TicketPRs(nil); got == nil || len(got) != 0 {
		t.Errorf("no merges should be an empty list, got %#v", got)
	}
}

// TestTicketingEnv: the provider is told the state dir, the clone (only when it exists),
// the repo, the base branch and debug.
func TestTicketingEnv(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	a.Repo, a.Debug, a.ClonePath = "acme/widgets", true, filepath.Join(dir, "missing")
	want := ticketing.Env{StateDir: dir, Repo: "acme/widgets", BaseBranch: "develop", Debug: true}
	if got := a.TicketingEnv(); !reflect.DeepEqual(got, want) {
		t.Errorf("missing clone: %+v", got)
	}
	a.ClonePath = dir
	if got := a.TicketingEnv(); got.CloneDir != dir {
		t.Errorf("existing clone not passed: %+v", got)
	}
}

// TestSaveTicketing: the ticketing object persists to config.json, options included,
// without disturbing the rest of the file.
func TestSaveTicketing(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	_ = a.WriteFullConfig(Config{IntervalSeconds: 900, Repo: "acme/widgets", BaseBranch: "develop"})
	a.Ticketing = ticketing.Spec{Provider: "recorder"}
	a.SetTicketingOptions("recorder", json.RawMessage(`{"record":true}`))
	if err := a.SaveTicketing(); err != nil {
		t.Fatal(err)
	}
	c := a.ReadFullConfig()
	if c.IntervalSeconds != 900 || c.Repo != "acme/widgets" || c.BaseBranch != "develop" {
		t.Errorf("rest of config.json lost: %+v", c)
	}
	if c.Ticketing == nil || c.Ticketing.Provider != "recorder" || string(c.Ticketing.Options["recorder"]) != `{"record":true}` {
		t.Errorf("ticketing not saved: %+v", c.Ticketing)
	}
}

// pollMergeSetup starts panopticon on a repo with SELF #1 and OTHERS #2 open, then makes
// both merge on the next poll, with spec as config.json's ticketing object.
func pollMergeSetup(t *testing.T, spec *ticketing.Spec) *App {
	t.Helper()
	dir, fixtures := t.TempDir(), t.TempDir()
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "tester", "" }
	t.Cleanup(func() { ghLogin = oldLogin })
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")

	open := `{"generatedAt":"t0","prs":[` +
		`{"number":1,"authoredByMe":true,"title":"[ABC-1] mine","url":"https://gh/1","rd":"REVIEW_REQUIRED","ms":"CLEAN","fails":[]},` +
		`{"number":2,"authoredByMe":false,"title":"[ABC-2] theirs","url":"https://gh/2"}]}`
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+writeFile(t, fixtures, "open.json", open))
	a := NewApp(false, false)
	a.Out, a.Err = &bytes.Buffer{}, &bytes.Buffer{}
	if code := a.RunStart([]string{"--repo", "acme/widgets"}); code != 0 {
		t.Fatalf("start exit %d: %s", code, a.Err)
	}
	c := a.ReadFullConfig()
	c.Ticketing = spec
	if err := a.WriteFullConfig(c); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+writeFile(t, fixtures, "gone.json", `{"generatedAt":"t1","prs":[]}`))
	t.Setenv("PANOPTICON_DISPOSITION_CMD",
		`echo '{"number":'$PANOPTICON_PR_NUMBER',"title":"[ABC-'$PANOPTICON_PR_NUMBER'] x","url":"u","disposition":"merged","base":"develop"}'`)
	a = NewApp(false, false)
	a.Out, a.Err = &bytes.Buffer{}, &bytes.Buffer{}
	return a
}

func recorderSpec(options string) *ticketing.Spec {
	return &ticketing.Spec{Provider: "recorder", Options: map[string]json.RawMessage{"recorder": json.RawMessage(options)}}
}

// TestPollRecordsNothingWhenOff: with ticketing off, a merge reaches no provider.
func TestPollRecordsNothingWhenOff(t *testing.T) {
	a := pollMergeSetup(t, &ticketing.Spec{Provider: ticketing.Off, Options: map[string]json.RawMessage{"recorder": json.RawMessage(`{"record":true}`)}})
	if code := a.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d: %s", code, a.Err)
	}
	if n := len(readRecords(t, a.Dir)); n != 0 {
		t.Errorf("off: %d records, want none", n)
	}
	if strings.Contains(a.Out.(*bytes.Buffer).String(), "Tickets:") {
		t.Errorf("off: poll should not log tickets: %s", a.Out)
	}
}

// TestPollRecordsMergedForWatch: a merge that cron's poll detects (and then prunes from
// state.json) is recorded with the provider, SELF only and with its base branch, and
// poll runs no work (the provider's Work panics).
func TestPollRecordsMergedForWatch(t *testing.T) {
	a := pollMergeSetup(t, recorderSpec(`{"record":true}`))
	if code := a.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d: %s", code, a.Err)
	}
	want := [][]ticketing.MergedPR{{{Number: 1, Title: "[ABC-1] x", URL: "u", Base: "develop"}}}
	if got := readRecords(t, a.Dir); !reflect.DeepEqual(got, want) {
		t.Errorf("records = %+v, want SELF #1 only", got)
	}
	if !strings.Contains(a.Out.(*bytes.Buffer).String(), "Tickets: recorded 1") {
		t.Errorf("poll should log the provider's message: %s", a.Out)
	}
	if _, kept := a.ReadStored()["1"]; kept {
		t.Errorf("the merged PR should be pruned from state.json once recorded")
	}
}

// withSpec is a fresh App (as the next cron poll would be) on a's state, with spec as
// config.json's ticketing.
func withSpec(t *testing.T, a *App, spec *ticketing.Spec) *App {
	t.Helper()
	c := a.ReadFullConfig()
	c.Ticketing = spec
	if err := a.WriteFullConfig(c); err != nil {
		t.Fatal(err)
	}
	b := NewApp(false, false)
	b.Out, b.Err = &bytes.Buffer{}, &bytes.Buffer{}
	return b
}

// TestPollQueuesWhenRecordFails: if the provider can't take a merge, poll keeps it in
// tickets-pending.json and saves state.json as usual, so the merge is not detected (and
// notified) again; once the provider works, the next poll records it, even a quiet one.
func TestPollQueuesWhenRecordFails(t *testing.T) {
	for _, c := range []struct {
		name string
		spec *ticketing.Spec
		want string
	}{
		{"record fails", recorderSpec(`{"fail":true}`), "Recorder: permission denied"},
		{"provider missing", &ticketing.Spec{Provider: "nope"}, `no provider "nope"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := pollMergeSetup(t, c.spec)
			if code := a.RunPoll(nil); code != 1 {
				t.Fatalf("poll should fail while the merge waits in the queue, got %d", code)
			}
			if errs := a.Err.(*bytes.Buffer).String(); !strings.Contains(errs, c.want) || !strings.Contains(errs, "1 merged PR(s) kept in") {
				t.Errorf("stderr should explain: %s", errs)
			}
			if _, kept := a.ReadStored()["1"]; kept {
				t.Errorf("state.json must be saved, the merge pruned")
			}
			if q := a.LoadTicketQueue().PRs; len(q) != 1 || q[0].Number != 1 || q[0].Base != "develop" {
				t.Fatalf("the merge must wait in the queue, got %+v", q)
			}

			again := withSpec(t, a, c.spec)
			if code := again.RunPoll(nil); code != 1 {
				t.Errorf("the queued merge is retried and still fails: exit %d", code)
			}
			if out := again.Out.(*bytes.Buffer).String(); !strings.Contains(out, "no notifications fired") {
				t.Errorf("the merge must not be detected and notified again:\n%s", out)
			}

			fixed := withSpec(t, a, recorderSpec(`{"record":true}`))
			if code := fixed.RunPoll(nil); code != 0 {
				t.Fatalf("once the provider works the poll succeeds: exit %d %s", code, fixed.Err)
			}
			want := [][]ticketing.MergedPR{{{Number: 1, Title: "[ABC-1] x", URL: "u", Base: "develop"}}}
			if got := readRecords(t, fixed.Dir); !reflect.DeepEqual(got, want) {
				t.Errorf("records = %+v, want the queued #1", got)
			}
			if _, err := os.Stat(fixed.TicketQueuePath); !os.IsNotExist(err) {
				t.Errorf("a recorded queue is removed: %v", err)
			}
		})
	}
}

// TestPollKeepsStateWhenQueueFails: if the merge can be neither recorded nor queued,
// state.json is left as it was so the next poll detects it again instead of losing it.
func TestPollKeepsStateWhenQueueFails(t *testing.T) {
	a := pollMergeSetup(t, recorderSpec(`{"fail":true}`))
	ro := t.TempDir() // the queue can't be written: its folder is read-only
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	a.TicketQueuePath = filepath.Join(ro, "tickets-pending.json")
	if code := a.RunPoll(nil); code != 1 {
		t.Fatalf("poll should fail, got %d", code)
	}
	if errs := a.Err.(*bytes.Buffer).String(); !strings.Contains(errs, "state not saved") || !strings.Contains(errs, "queuing them") {
		t.Errorf("stderr should explain: %s", errs)
	}
	if _, kept := a.ReadStored()["1"]; !kept {
		t.Errorf("state.json must keep #1 so the merge is detected again")
	}
}

// TestRecordTicketsQueue: queued merges go first and are not repeated; ticketing off
// leaves the queue alone; a record that works empties it.
func TestRecordTicketsQueue(t *testing.T) {
	a := newTestApp(t.TempDir())
	pr := func(n int) ticketing.MergedPR { return ticketing.MergedPR{Number: n, Title: fmt.Sprint(n)} }
	res, err := a.RecordTickets(nil, errors.New("down"), []ticketing.MergedPR{pr(1), pr(2)})
	if err != nil || res.Queued != 2 || res.Why == nil || res.Why.Error() != "down" {
		t.Fatalf("a provider that did not start queues: %+v, %v", res, err)
	}
	if res, err := a.RecordTickets(nil, nil, []ticketing.MergedPR{pr(3)}); err != nil || res.Queued != 0 || len(a.LoadTicketQueue().PRs) != 2 {
		t.Errorf("off records and queues nothing, keeping the queue: %+v, %v, %+v", res, err, a.LoadTicketQueue())
	}
	r := &recorderProvider{env: ticketing.Env{StateDir: a.Dir}}
	r.opts.Record = true
	if _, err := a.RecordTickets(r, nil, []ticketing.MergedPR{pr(2), pr(3)}); err != nil {
		t.Fatal(err)
	}
	want := [][]ticketing.MergedPR{{pr(1), pr(2), pr(3)}}
	if got := readRecords(t, a.Dir); !reflect.DeepEqual(got, want) {
		t.Errorf("records = %+v, want the queue then the new, once each", got)
	}
	if len(a.LoadTicketQueue().PRs) != 0 {
		t.Errorf("the queue must be empty after a record")
	}
}

// TestRecordMergedTicketsStartsNothingWithoutMerges: with nothing to record, new or
// queued, the provider is not even started, so a misconfigured one doesn't fail a quiet
// poll.
func TestRecordMergedTicketsStartsNothingWithoutMerges(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Ticketing = ticketing.Spec{Provider: "nope"}
	if res, err := a.RecordMergedTickets(nil); res.Queued != 0 || res.Why != nil || err != nil {
		t.Errorf("no merges: %+v, %v", res, err)
	}
}
