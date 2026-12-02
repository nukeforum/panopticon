package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubRex writes a fake `rex` that appends its argv (one word per line, "--" between
// invocations) to a log and prints the given stdout. Returns the binary and the log path.
func stubRex(t *testing.T, stdout string, exit int) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "rex"), filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + log + "'; done\n" +
		"echo '--' >> '" + log + "'\ncat <<'EOF'\n" + stdout + "\nEOF\n"
	if exit != 0 {
		script += "echo boom >&2\nexit " + string(rune('0'+exit)) + "\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func readLines(t *testing.T, p string) []string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestResolveMuxBackend(t *testing.T) {
	for _, tc := range []struct {
		env, want string
		err       bool
	}{{"", BackendAuto, false}, {"auto", BackendAuto, false}, {"pty", BackendPTY, false}, {" REX ", BackendRex, false}, {"tmux", "", true}} {
		t.Setenv("PANOPTICON_MUX_BACKEND", tc.env)
		got, err := ResolveMuxBackend()
		if got != tc.want || (err != nil) != tc.err {
			t.Errorf("env %q: got (%q, %v), want (%q, err=%v)", tc.env, got, err, tc.want, tc.err)
		}
	}
}

func TestRunArgsShape(t *testing.T) {
	t.Setenv("PANOPTICON_TEST_AMBIENT", "x")
	c := exec.Command("claude", "--session-id", "abc", "seed with spaces; $(rm -rf /)")
	c.Dir = "/clone"
	c.Env = append(os.Environ(), "PANOPTICON_STATUS_FILE=/s/1.json", "PANOPTICON_PR_NUMBER=7")
	r := &RexMux{Bin: "rex", Session: "work"}
	got := r.RunArgs("#7 rebase", c)

	want := []string{"run", "--json", "--focus=false", "--shell=none", "--label", "#7 rebase",
		"-s", "work", "-c", "/clone", "--", "env",
		"PANOPTICON_STATUS_FILE=/s/1.json", "PANOPTICON_PR_NUMBER=7",
		"claude", "--session-id", "abc", "seed with spaces; $(rm -rf /)"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("RunArgs:\n got %q\nwant %q", got, want)
	}
	for _, a := range got {
		if strings.HasPrefix(a, "PANOPTICON_TEST_AMBIENT=") {
			t.Errorf("ambient env must not be re-injected: %q", a)
		}
	}
}

func TestRunArgsMinimal(t *testing.T) {
	c := exec.Command("claude")
	got := (&RexMux{Bin: "rex"}).RunArgs("l", c)
	for _, a := range got {
		if a == "-s" || a == "-c" {
			t.Errorf("empty Session/Dir must omit %s: %q", a, got)
		}
	}
}

func TestLaunchParsesBlockID(t *testing.T) {
	bin, log := stubRex(t, `{"session_id":"s","block_ids":["block:aaa","block:bbb"]}`, 0)
	id, err := (&RexMux{Bin: bin}).Launch("lbl", exec.Command("claude", "hi"))
	if err != nil || id != "block:aaa" {
		t.Fatalf("Launch = (%q, %v), want block:aaa", id, err)
	}
	if l := readLines(t, log); l[0] != "run" || l[len(l)-2] != "hi" {
		t.Errorf("unexpected rex argv: %q", l)
	}
}

func TestLaunchErrorStates(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		exit int
	}{
		"empty block_ids": {`{"block_ids":[]}`, 0},
		"not json":        {`oops`, 0},
		"rex fails":       {`{}`, 1},
	} {
		bin, _ := stubRex(t, tc.out, tc.exit)
		if id, err := (&RexMux{Bin: bin}).Launch("l", exec.Command("claude")); err == nil || id != "" {
			t.Errorf("%s: want error and empty id, got (%q, %v)", name, id, err)
		}
	}
}

func TestAlive(t *testing.T) {
	bin, _ := stubRex(t, `{"blocks":[{"block_id":"block:aaa"},{"block_id":"block:bbb"}]}`, 0)
	r := &RexMux{Bin: bin}
	if ok, err := r.Alive("block:bbb"); !ok || err != nil {
		t.Errorf("listed block: got (%v, %v)", ok, err)
	}
	if ok, err := r.Alive("block:zzz"); ok || err != nil {
		t.Errorf("absent block: got (%v, %v)", ok, err)
	}
	bad, _ := stubRex(t, `nope`, 0)
	if _, err := (&RexMux{Bin: bad}).Alive("block:aaa"); err == nil {
		t.Errorf("unparseable listing must error, not report 'gone'")
	}
}

func TestClose(t *testing.T) {
	bin, log := stubRex(t, ``, 0)
	if err := (&RexMux{Bin: bin, Session: "work"}).Close("block:aaa"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(readLines(t, log), " "); !strings.HasPrefix(got, "block close block:aaa -s work") {
		t.Errorf("close argv = %q", got)
	}
	fail, _ := stubRex(t, ``, 1)
	if err := (&RexMux{Bin: fail}).Close("block:aaa"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failure must surface rex stderr, got %v", err)
	}
}

func TestNewRexMuxMissingBinary(t *testing.T) {
	t.Setenv("PANOPTICON_REX_BIN", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := NewRexMux(); err == nil {
		t.Error("no rex on PATH must be an error")
	}
	t.Setenv("PANOPTICON_REX_BIN", "/x/rex")
	t.Setenv("PANOPTICON_REX_SESSION", "s")
	if r, err := NewRexMux(); err != nil || r.Bin != "/x/rex" || r.Session != "s" {
		t.Errorf("override: got (%+v, %v)", r, err)
	}
}

func TestParseRexExit(t *testing.T) {
	line := func(typ, name, extra string) []byte {
		return []byte(`{"type":"session_event","payload":{"session_id":"s","event":{"type":"` + typ +
			`","payload":{"block_id":"block:aaa","creator_name":"com.superlogical.terminal","name":"` + name +
			`","payload":` + extra + `}}}}`)
	}
	if x, ok := ParseRexExit(line("block_event", "child_exited", `{"exit_code":7,"error":"exit status 7"}`)); !ok || x != (RexExit{"block:aaa", 7}) {
		t.Errorf("exit 7: got (%+v, %v)", x, ok)
	}
	if x, ok := ParseRexExit(line("block_event", "child_exited", `{"exit_code":0}`)); !ok || x.ExitCode != 0 {
		t.Errorf("clean exit: got (%+v, %v)", x, ok)
	}
	if x, ok := ParseRexExit(line("block_event", "child_exited", `{"exit_code":-1,"error":"signal: killed"}`)); !ok || x.ExitCode != -1 {
		t.Errorf("killed: got (%+v, %v)", x, ok)
	}
	for name, l := range map[string][]byte{
		"process_changed": line("block_event", "process_changed", `{}`),
		"block_closed":    line("block_closed", "", `{}`),
		"garbage":         []byte("not json"),
		"empty":           nil,
	} {
		if x, ok := ParseRexExit(l); ok {
			t.Errorf("%s must not parse as an exit, got %+v", name, x)
		}
	}
}

func TestWatchExits(t *testing.T) {
	ev := `{"type":"session_event","payload":{"event":{"type":"block_event","payload":{"block_id":"block:aaa","name":"child_exited","payload":{"exit_code":3}}}}}`
	bin, log := stubRex(t, ev+"\n"+`{"type":"client_connected"}`, 0)
	var got []RexExit
	err := (&RexMux{Bin: bin, Session: "work"}).WatchExits(context.Background(), func(x RexExit) { got = append(got, x) })
	if err == nil {
		t.Error("a stream that ends must be reported, not treated as success")
	}
	if len(got) != 1 || got[0] != (RexExit{"block:aaa", 3}) {
		t.Errorf("exits = %+v", got)
	}
	if a := strings.Join(readLines(t, log), " "); !strings.HasPrefix(a, "events -s work --json") {
		t.Errorf("argv = %q", a)
	}
	if err := (&RexMux{Bin: bin}).WatchExits(context.Background(), nil); err == nil {
		t.Error("missing session must be an error")
	}
}

func TestPushTypesThenSubmits(t *testing.T) {
	bin, log := stubRex(t, ``, 0)
	if err := (&RexMux{Bin: bin, Session: "work"}).Push("block:aaa", "push it\nnow\r\n--force"); err != nil {
		t.Fatal(err)
	}
	// The stub logs one argv word per line, calls separated by "--" lines; the text must be
	// ONE word (newlines folded), and Enter must come after it as its own send-key call.
	// The text must be the LAST word, right after "--", with every flag before it: rex
	// reads anything after "--" as TEXT and accepts only one.
	want := []string{"send", "-b", "block:aaa", "-s", "work", "--", "push it now --force", "--",
		"send-key", "-b", "block:aaa", "enter", "-s", "work", "--"}
	if got := readLines(t, log); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv:\n got %q\nwant %q", got, want)
	}
	if err := (&RexMux{Bin: mustFail(t)}).Push("b", "x"); err == nil {
		t.Error("send failure must surface")
	}
}

func mustFail(t *testing.T) string { b, _ := stubRex(t, ``, 1); return b }

func TestEnsureSessionFindsExisting(t *testing.T) {
	bin, log := stubRex(t, `{"sessions":[{"session_id":"session:a","label":"other"},{"session_id":"session:b","label":"panopticon-jobs"}]}`, 0)
	r := &RexMux{Bin: bin}
	id, err := r.EnsureSession("panopticon-jobs")
	if err != nil || id != "session:b" || r.Session != "session:b" {
		t.Fatalf("got (%q, %v), Session=%q", id, err, r.Session)
	}
	if l := readLines(t, log); strings.Join(l, " ") != "ls --json --" {
		t.Errorf("an existing session must not be re-created: %q", l)
	}
}

// stubRexSeq is a fake rex that prints outputs[i] on its i-th call.
func stubRexSeq(t *testing.T, outputs ...string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "rex"), filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + log + "'; done\necho '--' >> '" + log + "'\n" +
		"n=$(cat '" + dir + "/n' 2>/dev/null || echo 0); echo $((n+1)) > '" + dir + "/n'\ncase $n in\n"
	for i, o := range outputs {
		script += "  " + string(rune('0'+i)) + ") cat <<'EOF'\n" + o + "\nEOF\n;;\n"
	}
	script += "esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestEnsureSessionCreatesMissing(t *testing.T) {
	bin, log := stubRexSeq(t, `{"sessions":[{"session_id":"session:a","label":"other"}]}`, `{"session_id":"session:new"}`)
	r := &RexMux{Bin: bin}
	if id, err := r.EnsureSession("panopticon-jobs"); err != nil || id != "session:new" || r.Session != id {
		t.Fatalf("got (%q, %v), Session=%q", id, err, r.Session)
	}
	if got := strings.Join(readLines(t, log), " "); got != "ls --json -- new panopticon-jobs --json --" {
		t.Errorf("argv = %q", got)
	}
}

func TestEnsureSessionErrors(t *testing.T) {
	for name, outs := range map[string][]string{
		"ls garbage":         {`nope`},
		"new has no id":      {`{"sessions":[]}`, `{}`},
		"new garbage output": {`{"sessions":[]}`, `nope`},
	} {
		bin, _ := stubRexSeq(t, outs...)
		r := &RexMux{Bin: bin}
		if _, err := r.EnsureSession("x"); err == nil || r.Session != "" {
			t.Errorf("%s: want error and no session, got err=%v Session=%q", name, err, r.Session)
		}
	}
}

func TestAliveAndFocusAreSessionScoped(t *testing.T) {
	bin, log := stubRex(t, `{"blocks":[]}`, 0)
	r := &RexMux{Bin: bin, Session: "session:b"}
	_, _ = r.Alive("block:a")
	_ = r.Focus("block:a")
	want := "block ls --json -s session:b -- focus block:a -s session:b --"
	if got := strings.Join(readLines(t, log), " "); got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestWhoami(t *testing.T) {
	bin, _ := stubRex(t, `{"session_id":"session:me","window_id":"w","block_id":"block:me"}`, 0)
	s, b, err := (&RexMux{Bin: bin}).Whoami()
	if err != nil || s != "session:me" || b != "block:me" {
		t.Errorf("got (%q, %q, %v)", s, b, err)
	}
	bad, _ := stubRex(t, `nope`, 0)
	if _, _, err := (&RexMux{Bin: bad}).Whoami(); err == nil {
		t.Error("unparseable whoami must error")
	}
}

func TestBlockAlive(t *testing.T) {
	ls := `{"sessions":[{"session_id":"session:a","label":"work"}]}`
	blocks := `{"blocks":[{"block_id":"block:x"}]}`

	bin, log := stubRexSeq(t, ls, blocks)
	if ok, err := (&RexMux{Bin: bin}).BlockAlive("session:a", "block:x"); !ok || err != nil {
		t.Errorf("listed block in its session: got (%v, %v)", ok, err)
	}
	if got := strings.Join(readLines(t, log), " "); got != "ls --json -- block ls --json -s session:a --" {
		t.Errorf("the block must be looked up in ITS session: %q", got)
	}

	bin, _ = stubRexSeq(t, ls, blocks)
	if ok, err := (&RexMux{Bin: bin}).BlockAlive("work", "block:x"); !ok || err != nil {
		t.Errorf("a session given by label counts too: got (%v, %v)", ok, err)
	}

	bin, log = stubRexSeq(t, ls)
	if ok, err := (&RexMux{Bin: bin}).BlockAlive("session:gone", "block:x"); ok || err != nil {
		t.Errorf("a session that no longer exists holds no blocks: got (%v, %v)", ok, err)
	}
	if got := strings.Join(readLines(t, log), " "); strings.Contains(got, "block ls") {
		t.Errorf("no block lookup in a session that is gone: %q", got)
	}

	bin, _ = stubRexSeq(t, `nope`)
	if _, err := (&RexMux{Bin: bin}).BlockAlive("session:a", "block:x"); err == nil {
		t.Errorf("an unreadable session list is an error, not 'gone'")
	}
}

func TestIn(t *testing.T) {
	r := &RexMux{Bin: "rex", Session: "mine"}
	if r.In("") != r {
		t.Errorf("an empty session keeps r")
	}
	if c := r.In("other"); c.Session != "other" || r.Session != "mine" || c.Bin != "rex" {
		t.Errorf("In must scope a copy: copy=%+v original=%+v", c, r)
	}
}
