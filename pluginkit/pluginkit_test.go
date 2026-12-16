package pluginkit

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestUnwrapResult: a claude -p envelope yields its .result; a bare status object, a
// non-object and an envelope whose result is not a string pass through unchanged.
func TestUnwrapResult(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"envelope", `{"type":"result","result":"{\"status\":\"done\"}"}`, `{"status":"done"}`},
		{"already a status", `{"status":"done","result":"x"}`, `{"status":"done","result":"x"}`},
		{"not json", `hello`, `hello`},
		{"empty", ``, ``},
		{"result not a string", `{"result":{"status":"done"}}`, `{"result":{"status":"done"}}`},
	} {
		if got := UnwrapResult(c.in); got != c.want {
			t.Errorf("%s: UnwrapResult = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestCleanStatusJSON: chatty text, fences and a dropped closer all come out as the one
// valid object; mismatched closers are left alone rather than "repaired" into
// something else.
func TestCleanStatusJSON(t *testing.T) {
	for _, c := range []struct {
		name, in string
		valid    bool
	}{
		{"chatty", "Sure! Here it is: {\"status\":\"done\"} hope that helps", true},
		{"fenced", "```json\n{\"status\":\"done\"}\n```", true},
		{"dropped brace", `{"status":"held","writes":[{"tool":"x"}]`, true},
		{"mismatched", `{"status":"x"]`, false},
		{"no object", "nothing here", false},
	} {
		got := CleanStatusJSON(c.in)
		if json.Valid([]byte(got)) != c.valid {
			t.Errorf("%s: CleanStatusJSON(%q) = %q, valid=%v want %v", c.name, c.in, got, !c.valid, c.valid)
		}
	}
}

// TestAtomicWrite: creates missing directories, replaces an existing file whole, and
// leaves no temp file behind.
func TestAtomicWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "f.json")
	if err := AtomicWrite(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(path, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "two" {
		t.Errorf("contents = %q, want two", b)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("want only f.json in the directory, got %d entries", len(entries))
	}
	// A directory where the file should be: the rename fails and no temp file is left.
	blocked := filepath.Join(t.TempDir(), "blocked")
	_ = os.MkdirAll(filepath.Join(blocked, "x"), 0o755)
	if err := AtomicWrite(blocked, []byte("x")); err == nil {
		t.Error("writing over a non-empty directory should fail")
	}
}

// TestShellQuote: sh reads the quoted word back as exactly the original string,
// including spaces, quotes and $.
func TestShellQuote(t *testing.T) {
	for _, s := range []string{"plain", "with space", "it's", `a"b$c`, ""} {
		out, err := exec.Command("sh", "-c", "printf %s "+ShellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("ShellQuote(%q): sh printed %q (%v)", s, out, err)
		}
	}
}

// TestWriteSessionError: the record names the session, says how it ended, and holds
// the status file (or <none>) and the raw stdout and stderr, untruncated.
func TestWriteSessionError(t *testing.T) {
	dir := t.TempDir()
	status := filepath.Join(dir, "status.json")
	out := RunSession(exec.Command("bash", "-c", "echo RAW OUTPUT; echo 'claude: not logged in' >&2; exit 3"))
	WriteSessionError(dir, "e.txt", "jira #7 auto", out, status)
	b, err := os.ReadFile(filepath.Join(dir, "e.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"jira #7 auto session-status parse failure", "session ended: exit status 3", "<none>",
		"stdout (untruncated) ---\nRAW OUTPUT", "stderr (untruncated) ---\nclaude: not logged in"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("record lacks %q:\n%s", want, b)
		}
	}
	_ = os.WriteFile(status, []byte(`{"status":`), 0o644)
	WriteSessionError(dir, "e.txt", "x", SessionOutput{}, status)
	if b, _ := os.ReadFile(filepath.Join(dir, "e.txt")); !strings.Contains(string(b), `{"status":`) || !strings.Contains(string(b), "exit status 0") {
		t.Errorf("record lacks the status file's contents:\n%s", b)
	}
}

// TestRunSession: stdout and stderr are kept apart, with how the session ended; Brief
// sums up a failing or complaining one and is empty for a quiet success.
func TestRunSession(t *testing.T) {
	out := RunSession(exec.Command("bash", "-c", "printf out; printf 'first line\\nsecond' >&2; exit 2"))
	if out.Stdout != "out" || out.Stderr != "first line\nsecond" || out.Err == nil {
		t.Fatalf("RunSession = %+v", out)
	}
	if got := out.Brief(); got != "exit status 2: first line" {
		t.Errorf("Brief = %q", got)
	}
	if ok := RunSession(exec.Command("bash", "-c", "echo fine")); ok.Err != nil || ok.Brief() != "" || ok.Exit() != "exit status 0" {
		t.Errorf("a quiet success: %+v, brief %q", ok, ok.Brief())
	}
	if missing := RunSession(exec.Command("/no/such/claude")); missing.Err == nil || !strings.Contains(missing.Brief(), "no such file") {
		t.Errorf("a session that can't start says why: %q", missing.Brief())
	}
	long := RunSession(exec.Command("bash", "-c", "printf '%0200d' 0 >&2"))
	if b := long.Brief(); len([]rune(b)) != 121 || !strings.HasSuffix(b, "…") {
		t.Errorf("a long stderr line is cut to 120 runes: %q", b)
	}
}

// fastRetries shortens RunSessionRetry's pause between tries for one test.
func fastRetries(t *testing.T) {
	t.Helper()
	was := startRetryEvery
	startRetryEvery = time.Millisecond
	t.Cleanup(func() { startRetryEvery = was })
}

// TestRunSessionRetryWaitsForAProgramThatComesBack: a program missing at first, then
// only partly written (no #! and not a binary: exec format error), is run once it is a
// whole executable, as when Claude Code reinstalls claude in place.
func TestRunSessionRetryWaitsForAProgramThatComesBack(t *testing.T) {
	fastRetries(t)
	prog := filepath.Join(t.TempDir(), "claude")
	tries := 0
	out := RunSessionRetry(context.Background(), time.Minute, func() *exec.Cmd {
		tries++
		switch tries {
		case 3:
			if err := os.WriteFile(prog, []byte("\x00\x01half"), 0o755); err != nil {
				t.Fatal(err)
			}
		case 5:
			if err := os.WriteFile(prog, []byte("#!/bin/sh\necho whole\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return exec.Command(prog)
	})
	if out.Err != nil || out.Stdout != "whole\n" || tries != 5 {
		t.Fatalf("after %d tries: %+v", tries, out)
	}
}

// TestRunSessionRetryRunsOnce: a session that ran is not run again whatever its exit, and
// neither is one whose working directory is missing.
func TestRunSessionRetryRunsOnce(t *testing.T) {
	fastRetries(t)
	cases := map[string]func() *exec.Cmd{
		"exit 0": func() *exec.Cmd { return exec.Command("bash", "-c", "echo fine") },
		"exit 127 from a session that ran": func() *exec.Cmd {
			return exec.Command("bash", "-c", "no-such-program-here")
		},
		"missing working directory": func() *exec.Cmd {
			c := exec.Command("bash", "-c", "echo fine")
			c.Dir = filepath.Join(t.TempDir(), "gone")
			return c
		},
	}
	for name, cmd := range cases {
		tries := 0
		RunSessionRetry(context.Background(), 200*time.Millisecond, func() *exec.Cmd { tries++; return cmd() })
		if tries != 1 {
			t.Errorf("%s: ran %d times, want 1", name, tries)
		}
	}
}

// TestRunSessionRetryGivesUp: a program that never comes back is given up on once wait
// has passed, and at once when ctx ends; either way the last try's error is kept.
func TestRunSessionRetryGivesUp(t *testing.T) {
	fastRetries(t)
	missing := filepath.Join(t.TempDir(), "claude")
	tries := 0
	start := time.Now()
	out := RunSessionRetry(context.Background(), 50*time.Millisecond, func() *exec.Cmd { tries++; return exec.Command(missing) })
	if !NotStarted(out.Err) || tries < 2 || time.Since(start) > 5*time.Second {
		t.Errorf("after the wait: %d tries in %v, err %v", tries, time.Since(start), out.Err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	tries = 0
	out = RunSessionRetry(ctx, time.Hour, func() *exec.Cmd {
		tries++
		if tries == 2 {
			cancel()
		}
		return exec.Command(missing)
	})
	if !NotStarted(out.Err) || tries != 2 {
		t.Errorf("after ctx ended: %d tries, err %v", tries, out.Err)
	}

	tries = 0
	RunSessionRetry(context.Background(), 0, func() *exec.Cmd { tries++; return exec.Command(missing) })
	if tries != 1 {
		t.Errorf("no wait: %d tries, want 1", tries)
	}
}

// TestNotStarted: a missing program (by name on PATH or by path) and a file that is not
// an executable could not start; a run, whatever its exit, and a missing working
// directory are not that.
func TestNotStarted(t *testing.T) {
	dir := t.TempDir()
	half := filepath.Join(dir, "half")
	if err := os.WriteFile(half, []byte("\x00\x01"), 0o755); err != nil {
		t.Fatal(err)
	}
	gone := exec.Command("bash", "-c", "true")
	gone.Dir = filepath.Join(dir, "gone")
	for _, c := range []struct {
		name string
		cmd  *exec.Cmd
		want bool
	}{
		{"not on PATH", exec.Command("no-such-program-panopticon-test"), true},
		{"missing path", exec.Command(filepath.Join(dir, "missing")), true},
		{"partly written", exec.Command(half), true},
		{"ran and failed", exec.Command("bash", "-c", "exit 127"), false},
		{"ran", exec.Command("true"), false},
		{"missing working directory", gone, false},
	} {
		if got := NotStarted(c.cmd.Run()); got != c.want {
			t.Errorf("%s: NotStarted = %v, want %v", c.name, got, c.want)
		}
	}
	if NotStarted(nil) {
		t.Error("NotStarted(nil) = true")
	}
}
