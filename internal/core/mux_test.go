package core

import (
	"os"
	"strings"
	"testing"
)

// TestMuxCommandNewStubSeam: with PANOPTICON_MUX_CMD set, MuxCommandNew runs the stub via
// bash -c (no real claude), sets the generated SessionID + the seed in the env
// (PANOPTICON_SESSION_ID / PANOPTICON_SEED), exports PANOPTICON_STATUS_FILE, and cwd = the
// job workspace.
func TestMuxCommandNewStubSeam(t *testing.T) {
	shim := installClaudeShim(t)
	t.Setenv("PANOPTICON_MUX_CMD", "printf hi")

	ws := t.TempDir()
	a := newTestApp(t.TempDir())
	a.Repo, a.ClonePath = "acme/widgets", ""
	j := Job{Number: 42, Kind: "rebase", SessionID: NewSessionID(), Workspace: ws, Base: "main", Branch: "feature"}
	c := a.MuxCommandNew(j, "SEEDTEXT")

	if len(c.Args) < 3 || c.Args[0] != "bash" || c.Args[1] != "-c" || c.Args[2] != "printf hi" {
		t.Fatalf("stub seam should run bash -c <stub>, got %v", c.Args)
	}
	if c.Dir != ws {
		t.Errorf("cwd should be the job workspace, got %q", c.Dir)
	}
	var sawStatus, sawSid, sawSeed bool
	for _, e := range c.Env {
		switch {
		case strings.HasPrefix(e, "PANOPTICON_STATUS_FILE="):
			sawStatus = true
		case e == "PANOPTICON_SESSION_ID="+j.SessionID:
			sawSid = true
		case e == "PANOPTICON_SEED=SEEDTEXT":
			sawSeed = true
		}
	}
	if !sawStatus || !sawSid || !sawSeed {
		t.Errorf("env missing STATUS_FILE/SESSION_ID/SEED: status=%v sid=%v seed=%v", sawStatus, sawSid, sawSeed)
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxCommandNewRealShape: with no stub, MuxCommandNew builds an INTERACTIVE
// `claude --session-id <uuid> "<seed>"` (no -p/--print), with the fixed session id and the
// seed as the positional prompt. Args are inspected only — never run.
func TestMuxCommandNewRealShape(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	sid := NewSessionID()
	j := Job{Number: 1, Kind: "rebase", SessionID: sid, Workspace: "/tmp/wt"}
	c := a.MuxCommandNew(j, "the seed prompt")
	joined := strings.Join(c.Args, " ")
	if !strings.Contains(joined, "--session-id "+sid) {
		t.Errorf("mux-new cmd should fix the generated session id: %v", c.Args)
	}
	for _, arg := range c.Args {
		if arg == "-p" || arg == "--print" {
			t.Errorf("mux-new must be INTERACTIVE (no -p/--print): %v", c.Args)
		}
	}
	if c.Args[len(c.Args)-1] != "the seed prompt" {
		t.Errorf("seed should be the positional prompt (last arg), got %v", c.Args)
	}
	if !strings.Contains(joined, "--append-system-prompt "+a.SystemPromptFor(j)+" the seed prompt") {
		t.Errorf("the panopticon contract must ride on --append-system-prompt, before the seed: %v", c.Args)
	}
}

// TestMuxCommandResumeStubSeam: with PANOPTICON_MUX_CMD set, MuxCommandResume runs the
// stub via bash -c (no real claude), exports PANOPTICON_STATUS_FILE + the session id, cwd =
// the job workspace, and — being a resume, not a seed — sets NO PANOPTICON_SEED.
func TestMuxCommandResumeStubSeam(t *testing.T) {
	shim := installClaudeShim(t)
	t.Setenv("PANOPTICON_MUX_CMD", "printf hi")

	ws := t.TempDir()
	a := newTestApp(t.TempDir())
	a.Repo, a.ClonePath = "acme/widgets", ""
	j := Job{Number: 42, Kind: "rebase", SessionID: NewSessionID(), Workspace: ws, Base: "main", Branch: "feature"}
	c := a.MuxCommandResume(j)

	if len(c.Args) < 3 || c.Args[0] != "bash" || c.Args[1] != "-c" || c.Args[2] != "printf hi" {
		t.Fatalf("stub seam should run bash -c <stub>, got %v", c.Args)
	}
	if c.Dir != ws {
		t.Errorf("cwd should be the job workspace, got %q", c.Dir)
	}
	var sawStatus, sawSid, sawSeed bool
	for _, e := range c.Env {
		switch {
		case strings.HasPrefix(e, "PANOPTICON_STATUS_FILE="):
			sawStatus = true
		case e == "PANOPTICON_SESSION_ID="+j.SessionID:
			sawSid = true
		case strings.HasPrefix(e, "PANOPTICON_SEED="):
			sawSeed = true
		}
	}
	if !sawStatus || !sawSid {
		t.Errorf("env missing STATUS_FILE/SESSION_ID: status=%v sid=%v", sawStatus, sawSid)
	}
	if sawSeed {
		t.Errorf("resume must NOT set PANOPTICON_SEED (it is not a fresh seeded session)")
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// TestMuxCommandResumeRealShape: with no stub, MuxCommandResume builds an INTERACTIVE
// `claude --resume <sessionId>` (no -p/--print, no positional seed). Args are inspected
// only — never run.
func TestMuxCommandResumeRealShape(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	sid := NewSessionID()
	j := Job{Number: 1, Kind: "rebase", SessionID: sid, Workspace: "/tmp/wt"}
	c := a.MuxCommandResume(j)
	joined := strings.Join(c.Args, " ")
	if !strings.Contains(joined, "--resume "+sid) {
		t.Errorf("mux-resume cmd should be `claude --resume <id>`: %v", c.Args)
	}
	for _, arg := range c.Args {
		if arg == "-p" || arg == "--print" {
			t.Errorf("mux-resume must be INTERACTIVE (no -p/--print): %v", c.Args)
		}
	}
	if strings.Contains(joined, "--append-system-prompt") {
		t.Errorf("a resume keeps the system prompt the session started with; passing one is ignored: %v", c.Args)
	}
	if c.Args[len(c.Args)-1] != sid {
		t.Errorf("last arg should be the resumed session id, got %v", c.Args)
	}
}

// TestSystemPromptPushPolicy: confirm/off sessions wait for the user before pushing; auto
// sessions may push.
func TestSystemPromptPushPolicy(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	j := Job{Number: 7, Kind: "rebase", Branch: "feature", Base: "main"}
	for _, mode := range []string{"confirm", "off"} {
		a.AutoFix = mode
		if s := a.SystemPromptFor(j); !strings.Contains(s, "Do not push until the user tells you to") || strings.Contains(s, "You may push") {
			t.Errorf("%s: the session must wait for the user to push: %q", mode, s)
		}
	}
	a.AutoFix = "auto"
	if s := a.SystemPromptFor(j); !strings.Contains(s, "You may push") || strings.Contains(s, "Do not push") {
		t.Errorf("auto: the session may push: %q", s)
	}
}

// TestSystemPromptStatusContract: every kind is told where and how to report, CI also
// gets retried/related, and the seed stays free of the contract.
func TestSystemPromptStatusContract(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	for _, kind := range []string{"rebase", "ci", "feedback"} {
		j := Job{Number: 9, Kind: kind, Branch: "b", Base: "main", BuildURLs: []string{"https://bk/1"}}
		sys := a.SystemPromptFor(j)
		for _, want := range []string{"$PANOPTICON_STATUS_FILE", `"prepared"`, `"pushed"`, `"needs_input"`, `"question"`} {
			if !strings.Contains(sys, want) {
				t.Errorf("%s system prompt missing %s:\n%s", kind, want, sys)
			}
		}
		if gotCI := strings.Contains(sys, `"retried"`) && strings.Contains(sys, `"related"`); gotCI != (kind == "ci") {
			t.Errorf("%s: retried/related belong to CI jobs only:\n%s", kind, sys)
		}
		if seed := a.SeedFor(j); strings.Contains(seed, "PANOPTICON_STATUS_FILE") || strings.Contains(seed, "{") {
			t.Errorf("%s seed must not carry the status contract: %q", kind, seed)
		}
	}
	if s := a.SeedFor(Job{Number: 9, Kind: "ci", BuildURLs: []string{"https://bk/1", "https://bk/2"}}); !strings.Contains(s, "https://bk/1, https://bk/2") {
		t.Errorf("the CI seed names the failing builds: %q", s)
	}
	if s := a.SeedFor(Job{Number: 9, Kind: "ci"}); !strings.Contains(s, "none recorded") {
		t.Errorf("a CI seed with no build URLs says so: %q", s)
	}
	// The session may have no tool that can retry a build (#99): the seed must not promise
	// one, and with none it asks the user to retry, naming what to retry.
	if s := a.SeedFor(Job{Number: 9, Kind: "ci"}); strings.Contains(s, "retry it with the") || !strings.Contains(s, "otherwise push an empty commit") {
		t.Errorf("the CI seed promises a retry tool, or has the session wait on the user to retry: %q", s)
	}
}

// TestSystemPromptRetryAndNeedsInput: a CI job may retry a build on its own with an empty
// commit even where it may not otherwise push, and no other kind may; every kind is told
// that needs_input means the user has to act (jobs had reported needs_input while waiting
// for a build slot, or with nothing to do).
func TestSystemPromptRetryAndNeedsInput(t *testing.T) {
	for _, mode := range []string{"", "auto"} {
		a := &App{Repo: "acme/widgets", AutoFix: mode}
		for _, kind := range []string{"rebase", "ci", "feedback", "review"} {
			sys := a.SystemPromptFor(Job{Number: 9, Kind: kind, Branch: "b", Base: "main"})
			if !strings.Contains(sys, `Report "needs_input" only when the user has to decide or do something`) ||
				!strings.Contains(sys, "Never use it to wait for something that happens without the user") {
				t.Errorf("%s/%q: system prompt lacks the needs_input rule:\n%s", kind, mode, sys)
			}
			if got := strings.Contains(sys, "git commit --allow-empty"); got != (kind == "ci") {
				t.Errorf("%s/%q: empty-commit retry allowed = %v, want %v:\n%s", kind, mode, got, kind == "ci", sys)
			}
			if kind == "ci" && !strings.Contains(sys, `"retried" once you have retried the failing build`) {
				t.Errorf("%s/%q: CI prompt does not say when to report retried:\n%s", kind, mode, sys)
			}
		}
	}
}

// TestSystemPromptKnownFailures: a CI job, and no other kind, is pointed at the playbook's
// known-failures section before it builds or retries, and at that section alone; the
// shipped playbook has the section under that heading.
func TestSystemPromptKnownFailures(t *testing.T) {
	a := newTestApp(t.TempDir())
	for _, kind := range []string{"rebase", "ci", "feedback", "stalled", "review"} {
		sys := a.SystemPromptFor(Job{Number: 9, Kind: kind, Branch: "b", Base: "main"})
		if got := strings.Contains(sys, knownFailuresSection); got != (kind == "ci") {
			t.Errorf("%s: names the known-failures section = %v:\n%s", kind, got, sys)
		}
		if kind != "ci" {
			continue
		}
		for _, want := range []string{a.StalledPlaybookPath(), "Before you retry a build, run one or change code", "only that section",
			"this contract wins", "If the file or the section is missing, go on without it"} {
			if !strings.Contains(sys, want) {
				t.Errorf("ci prompt lacks %q:\n%s", want, sys)
			}
		}
	}
	if n := strings.Count(string(defaultStalledPlaybook), "\n## "+knownFailuresSection); n != 1 {
		t.Errorf("the shipped playbook has %d sections headed %q, want 1", n, knownFailuresSection)
	}
}

// TestNewSessionIDShape: NewSessionID returns a v4-shaped UUID string (8-4-4-4-12).
func TestNewSessionIDShape(t *testing.T) {
	id := NewSessionID()
	if len(id) != 36 {
		t.Fatalf("session id should be a 36-char UUID, got %q", id)
	}
	seg := strings.Split(id, "-")
	if len(seg) != 5 || len(seg[0]) != 8 || len(seg[1]) != 4 || len(seg[2]) != 4 || len(seg[3]) != 4 || len(seg[4]) != 12 {
		t.Errorf("session id not UUID-shaped: %q", id)
	}
	if seg[2][0] != '4' {
		t.Errorf("expected UUID version 4, got %q", id)
	}
	if NewSessionID() == id {
		t.Errorf("session ids must be unique")
	}
}
