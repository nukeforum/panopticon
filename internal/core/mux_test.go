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
	if c.Args[len(c.Args)-1] != sid {
		t.Errorf("last arg should be the resumed session id, got %v", c.Args)
	}
}

// TestSeedForPushClause: the seed (repurposed promptFor) reflects the interactive
// watched-session push clause — confirm = prepare-and-stop, auto = authorized push.
func TestSeedForPushClause(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	j := Job{Number: 7, Kind: "rebase", Branch: "feature", Base: "main"}

	a.AutoFix = "confirm"
	if s := a.SeedFor(j); !strings.Contains(s, "Do NOT push") || !strings.Contains(s, "STOP before pushing") {
		t.Errorf("confirm seed should prepare-and-stop: %q", s)
	}
	a.AutoFix = "auto"
	if s := a.SeedFor(j); !strings.Contains(s, "--force-with-lease") || strings.Contains(s, "Do NOT push") {
		t.Errorf("auto seed should authorize the push, not forbid it: %q", s)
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
