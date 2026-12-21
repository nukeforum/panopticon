package agentbus

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"panopticon/internal/core"
)

// call is one recorded agentbus invocation.
type call struct {
	stdin string
	args  []string
}

// fakeRunner answers each call with the next canned reply and records it. It never
// runs a process, so no test touches a real bus.
type fakeRunner struct {
	calls   []call
	replies []reply
}

type reply struct {
	out  string
	err  string
	code int
	fail error
}

func (f *fakeRunner) run(stdin string, args ...string) ([]byte, string, int, error) {
	f.calls = append(f.calls, call{stdin, args})
	if len(f.replies) == 0 {
		return nil, "", 0, nil
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	if r.fail != nil {
		return nil, "", -1, r.fail
	}
	return []byte(r.out), r.err, r.code, nil
}

func newFake(replies ...reply) (*Store, *fakeRunner) {
	f := &fakeRunner{replies: replies}
	return &Store{Run: f.run}, f
}

func TestTicketsParsesAgentbusJSON(t *testing.T) {
	s, f := newFake(reply{out: `[
 {"id":1,"title":"Stalled PR android#7: x","body":"Stalled PR android#7: x\nBlockers key: 0123456789ab","status":"open","labels":["quiet"],"history":[{"by":"prstall","action":"filed"}],"from":"user","extra":"ignored"},
 {"id":2,"title":"Stalled PR android#8: y","status":"resolved","closed":"2026-12-15T12:00:00Z","closed_by":"prstall","resolution":"no longer stalled: draft",
  "history":[{"by":"prstall","action":"filed"},{"by":"prstall","action":"close","note":"resolved: no longer stalled: draft"}]},
 {"id":3,"title":"t","status":"wontfix","closed":"2026-12-15T13:00:00Z","closed_by":"agentbus-support"},
 {"id":4,"title":"t","status":"in-progress"}]`})
	ts, err := s.Tickets()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--json", "service", "tickets", "prstall", "--component", "pr-stalled"}; !reflect.DeepEqual(f.calls[0].args, want) {
		t.Fatalf("args %q", f.calls[0].args)
	}
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if len(ts) != 4 || !ts[0].Open || ts[0].Body != "Stalled PR android#7: x\nBlockers key: 0123456789ab" || ts[1].Body != "" || ts[0].Labels[0] != "quiet" || len(ts[0].History) != 1 || ts[0].History[0].By != "prstall" ||
		ts[1].Open || !ts[1].Closed.Equal(at) || ts[1].ClosedBy != "prstall" || ts[1].Resolution != "no longer stalled: draft" ||
		ts[1].History[1].Note != "resolved: no longer stalled: draft" || ts[2].Open || ts[2].ClosedBy != "agentbus-support" || !ts[3].Open {
		t.Fatalf("tickets %+v", ts)
	}
	// Empty list.
	s, _ = newFake(reply{out: `[]`})
	if ts, err := s.Tickets(); err != nil || len(ts) != 0 {
		t.Fatalf("empty: %+v %v", ts, err)
	}
}

func TestTicketsErrors(t *testing.T) {
	for name, r := range map[string]reply{
		"unknown command": {err: "agentbus: unknown command \"service\"\n", code: 1},
		"bad JSON":        {out: "not json"},
		"no binary":       {fail: errors.New("exec: \"agentbus\": executable file not found in $PATH")},
	} {
		s, _ := newFake(r)
		if _, err := s.Tickets(); err == nil {
			t.Errorf("%s: no error", name)
		} else if name == "unknown command" && !strings.Contains(err.Error(), "exit 1: agentbus: unknown command") {
			t.Errorf("%s: error lost stderr: %v", name, err)
		}
	}
}

func TestFileSendsBodyOnStdinWithLabels(t *testing.T) {
	s, f := newFake(reply{out: `{"id":42,"title":"Stalled PR android#7: x"}`})
	id, err := s.File(core.NewStallTicket{Kind: "review", Component: "pr-stalled", Body: "Stalled PR android#7: x\nbody", Labels: []string{"quiet", "stacked"}})
	if err != nil || id != 42 {
		t.Fatalf("id %d err %v", id, err)
	}
	want := []string{"--json", "service", "file", "prstall", "--kind", "review", "--component", "pr-stalled", "--label", "quiet", "--label", "stacked", "-"}
	if !reflect.DeepEqual(f.calls[0].args, want) || f.calls[0].stdin != "Stalled PR android#7: x\nbody" {
		t.Fatalf("call %+v", f.calls[0])
	}
	// No labels: no --label flags.
	s, f = newFake(reply{out: `{"id":1}`})
	if _, err := s.File(core.NewStallTicket{Kind: "review", Component: "pr-stalled", Body: "b"}); err != nil || strings.Contains(strings.Join(f.calls[0].args, " "), "--label") {
		t.Fatalf("no labels: %v %q", err, f.calls[0].args)
	}
}

func TestFileFullAndErrors(t *testing.T) {
	for name, r := range map[string]reply{
		"exit 4":      {err: "agentbus: backlog is full of active tickets: try again after some are closed", code: ExitFull},
		"stderr only": {err: "agentbus: backlog is full of active tickets: try again after some are closed", code: 1},
	} {
		s, _ := newFake(r)
		if _, err := s.File(core.NewStallTicket{Body: "b"}); !errors.Is(err, core.ErrStallStoreFull) {
			t.Errorf("%s: %v, want ErrStallStoreFull", name, err)
		}
	}
	for name, r := range map[string]reply{
		"other error": {err: "agentbus: invalid label", code: 1},
		"no id":       {out: `{}`},
		"not json":    {out: `filed #3`},
	} {
		s, _ := newFake(r)
		if _, err := s.File(core.NewStallTicket{Body: "b"}); err == nil || errors.Is(err, core.ErrStallStoreFull) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWritesUseServiceCommands(t *testing.T) {
	s, f := newFake()
	if err := s.Label(5, []string{"behind-base", "stacked"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Label(5, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Comment(5, "stalled again: quiet for 2h; quiet"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(5, "no longer stalled: draft"); err != nil {
		t.Fatal(err)
	}
	if err := s.Announce("#pr-stalled", "stalled PR android#7 (ticket #5)"); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{"", []string{"service", "label", "prstall", "5", "behind-base", "stacked"}},
		{"", []string{"service", "label", "prstall", "5"}},
		{"stalled again: quiet for 2h; quiet", []string{"service", "comment", "prstall", "5", "-"}},
		{"no longer stalled: draft", []string{"service", "close", "prstall", "5", "-"}},
		{"stalled PR android#7 (ticket #5)", []string{"service", "announce", "#pr-stalled", "-"}},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls\n%+v\nwant\n%+v", f.calls, want)
	}
	s, _ = newFake(reply{err: "agentbus: a service may only change tickets it filed: #5", code: 1})
	if err := s.Close(5, "x"); err == nil || !strings.Contains(err.Error(), "only change tickets it filed") {
		t.Fatalf("close error %v", err)
	}
}

// The upkeep through this store, against a fake agentbus: it files under prstall with
// prstall's format and announces on #pr-stalled.
func TestUpkeepThroughTheStore(t *testing.T) {
	s, f := newFake(reply{out: `[]`}, reply{out: `{"id":9}`}, reply{})
	pr := core.StallPR{Number: 7, Title: "seven", URL: "u", ReviewDecision: "APPROVED", MergeState: "BLOCKED"}
	v := core.StallVerdict{Stalled: true, Idle: 2 * time.Hour, Reasons: []core.StallReason{{Code: core.StallQuiet, Text: "quiet"}}}
	rep, err := core.SyncStallTickets(s, []core.StallEntry{{PR: pr, Verdict: v}}, map[int]bool{7: true},
		core.StallSyncOptions{Repo: "life360/android", Stall: time.Hour})
	if err != nil || len(rep.Actions) != 1 || rep.Actions[0].Ticket != 9 {
		t.Fatalf("report %+v %v", rep, err)
	}
	if len(f.calls) != 3 || f.calls[1].args[2] != "file" || !strings.HasPrefix(f.calls[1].stdin, "Stalled PR android#7: seven\nu\n") ||
		!reflect.DeepEqual(f.calls[2].args, []string{"service", "announce", "#pr-stalled", "-"}) ||
		f.calls[2].stdin != "stalled PR android#7 (ticket #9), quiet 2h [quiet]: seven" {
		t.Fatalf("calls %+v", f.calls)
	}
}

// Exec runs a real process: a stand-in script in a temp dir, never the real agentbus.
func TestExecRunsTheBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "agentbus")
	script := "#!/bin/sh\necho \"$@\" > " + filepath.Join(dir, "args") + "\ncat > " + filepath.Join(dir, "stdin") +
		"\ncase \"$2\" in fail) echo 'boom' >&2; exit 3 ;; esac\necho '{\"id\":5}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, se, code, err := Exec(bin)("the body", "--json", "ok")
	if err != nil || code != 0 || strings.TrimSpace(string(out)) != `{"id":5}` || se != "" {
		t.Fatalf("ok: %q %q %d %v", out, se, code, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(b) != "the body" {
		t.Fatalf("stdin %q", b)
	}
	_, se, code, err = Exec(bin)("", "--json", "fail")
	if err != nil || code != 3 || strings.TrimSpace(se) != "boom" {
		t.Fatalf("fail: %q %d %v", se, code, err)
	}
	if _, _, code, err := Exec(filepath.Join(dir, "missing"))(""); err == nil || code != -1 {
		t.Fatalf("missing binary: %d %v", code, err)
	}
}

func TestBin(t *testing.T) {
	t.Setenv("PANOPTICON_AGENTBUS", "")
	if Bin() != "agentbus" {
		t.Fatalf("default %q", Bin())
	}
	t.Setenv("PANOPTICON_AGENTBUS", "/x/agentbus")
	if Bin() != "/x/agentbus" {
		t.Fatalf("env %q", Bin())
	}
}

// TestTicketsReadAssignee: a claimed ticket's assignee reaches the stall ticket, so a
// stalled job can leave a PR another agent claimed alone.
func TestTicketsReadAssignee(t *testing.T) {
	s, _ := newFake(reply{out: `[{"id":1,"title":"Stalled PR android#7: x","status":"in-progress","assignee":"ticket-worker"},
 {"id":2,"title":"Stalled PR android#8: y","status":"open"}]`})
	ts, err := s.Tickets()
	if err != nil {
		t.Fatal(err)
	}
	if ts[0].Assignee != "ticket-worker" || ts[1].Assignee != "" {
		t.Fatalf("assignees %q %q", ts[0].Assignee, ts[1].Assignee)
	}
}
