package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	uv "github.com/charmbracelet/ultraviolet"

	"panopticon/internal/core"
)

// fastRelaunch shortens the relaunch interval and wait for one test.
func fastRelaunch(t *testing.T, every, wait time.Duration) {
	t.Helper()
	oldEvery, oldWait := relaunchEvery, relaunchWait
	relaunchEvery, relaunchWait = every, wait
	t.Cleanup(func() { relaunchEvery, relaunchWait = oldEvery, oldWait })
}

// startWaitNow restarts job num's relaunch wait from now. The give-up tests use a short
// wait, and on a loaded machine dispatching the job (before the first exit) can take
// much of it, which left no time for a relaunch and made the tests flaky.
func startWaitNow(t *testing.T, m *Model, num int) {
	t.Helper()
	l, ok := m.launches[num]
	if !ok {
		t.Fatalf("job #%d has no launch record", num)
	}
	l.first, l.last = time.Now(), time.Now()
	m.launches[num] = l
}

// relaunchFrom runs cmd (a relaunch tick, or a batch holding one) and returns the
// relaunchMsg it yields. Other commands in a batch (an event reader) are left running;
// they end when the test's host or session is torn down.
func relaunchFrom(t *testing.T, cmd tea.Cmd) relaunchMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command, want a relaunch")
	}
	msgs := make(chan tea.Msg, 16)
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			msg := c()
			if b, ok := msg.(tea.BatchMsg); ok {
				for _, c := range b {
					run(c)
				}
				return
			}
			msgs <- msg
		}()
	}
	run(cmd)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg := <-msgs:
			if rm, ok := msg.(relaunchMsg); ok {
				return rm
			}
		case <-deadline:
			t.Fatal("timed out waiting for a relaunch")
		}
	}
}

// countingStub is a PANOPTICON_MUX_CMD that logs each launch (its session id and seed)
// to a file and exits 127, as a launch with no claude does, on its first fails launches;
// later launches stay up like a running claude. It returns the stub and the log path.
func countingStub(t *testing.T, fails int) (string, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "launches")
	stub := fmt.Sprintf(`printf '%%s %%s\n' "$PANOPTICON_SESSION_ID" "${PANOPTICON_SEED:+seeded}" >> %q
n=$(wc -l < %q)
if [ "$n" -le %d ]; then exit 127; fi
sleep 30`, log, log, fails)
	return stub, log
}

func launchLog(t *testing.T, path string) []string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// ptyExit waits for the only registry session to exit and delivers its muxExitedMsg.
func ptyExit(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()
	if len(m.muxSessions) != 1 {
		t.Fatalf("want one session, got %d", len(m.muxSessions))
	}
	s := m.muxSessions[0]
	select {
	case <-s.waited:
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not exit")
	}
	nm, cmd := m.Update(muxExitedMsg{id: s.id})
	return nm.(Model), cmd
}

func ptyModel(t *testing.T, stub string) (Model, string) {
	t.Helper()
	a, shim := seedMuxApp(t, stub)
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	return m, shim
}

// A PTY job session that exits 127 while claude is away is launched again, with the same
// session id and seed, until claude is back; meanwhile the job stays running, a dispatch
// adds no second job and a re-attach starts no second session.
func TestPTYRelaunchesSessionThatDidNotStart(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	stub, log := countingStub(t, 2)
	m, shim := ptyModel(t, stub)
	t.Cleanup(func() { m.host.shutdown(&m) })
	dispatchOne(t, &m, 37)
	want, _ := m.jobs.Get(37)

	for try := 1; try <= 2; try++ {
		var cmd tea.Cmd
		m, cmd = ptyExit(t, m)
		if j, _ := m.jobs.Get(37); j.State != core.JobRunning {
			t.Fatalf("try %d: job must stay running while claude is away, got %+v", try, j)
		}
		if !strings.Contains(m.transientMsg, "launching its session again") {
			t.Errorf("try %d: transient = %q", try, m.transientMsg)
		}
		if try == 1 {
			m.dispatchJobs()
			if len(m.muxSessions) != 0 || len(m.jobs.List()) != 1 {
				t.Fatalf("a dispatch during the wait must not start another session: %d sessions, jobs %+v", len(m.muxSessions), m.jobs.List())
			}
			selectJobRow(t, &m, 37)
			m = press(m, uv.KeyEnter) // re-attach
			if len(m.muxSessions) != 0 {
				t.Fatalf("a re-attach during the wait must not start a second session")
			}
		}
		rm := relaunchFrom(t, cmd)
		nm, _ := m.Update(rm)
		m = nm.(Model)
	}

	if len(m.muxSessions) != 1 || !m.muxSessions[0].live() {
		t.Fatalf("the third launch should be running, sessions %d", len(m.muxSessions))
	}
	waitUntil(t, "the third launch to log", func() bool { return len(launchLog(t, log)) == 3 })
	for i, l := range launchLog(t, log) {
		if l != want.SessionID+" seeded" {
			t.Errorf("launch %d = %q, want the same new session (%s, seeded)", i+1, l, want.SessionID)
		}
	}
	if j, _ := m.jobs.Get(37); j.State != core.JobRunning || j.SessionID != want.SessionID {
		t.Errorf("job = %+v, want still running with its session id", j)
	}
	if _, err := os.Stat(shim); err == nil {
		t.Errorf("a real claude process fired (shim marker present)")
	}
}

// Once relaunchWait has passed since the first launch, a PTY session that still exits 127
// ends as any ended session does.
func TestPTYRelaunchGivesUpAfterWait(t *testing.T) {
	fastRelaunch(t, 50*time.Millisecond, time.Second)
	stub, log := countingStub(t, 1000)
	m, _ := ptyModel(t, stub)
	t.Cleanup(func() { m.host.shutdown(&m) })
	dispatchOne(t, &m, 37)
	startWaitNow(t, &m, 37)

	tries := 0
	for {
		var cmd tea.Cmd
		m, cmd = ptyExit(t, m)
		tries++
		if cmd == nil {
			break
		}
		if tries > 50 {
			t.Fatal("still relaunching after 50 tries")
		}
		nm, _ := m.Update(relaunchFrom(t, cmd))
		m = nm.(Model)
	}
	if tries < 2 {
		t.Errorf("want relaunches before giving up, got %d launch(es)", tries)
	}
	if n := len(launchLog(t, log)); n != tries {
		t.Errorf("logged %d launches, want %d", n, tries)
	}
	if len(m.muxSessions) != 0 || m.relaunchPending(37) || !strings.Contains(m.transientMsg, "session ended") {
		t.Errorf("after the wait the session ends as usual: %d sessions, pending %v, transient %q",
			len(m.muxSessions), m.relaunchPending(37), m.transientMsg)
	}
}

// A PTY session that exits with any other code, or that reported a status before its
// 127, is not launched again.
func TestPTYNoRelaunchForOtherExits(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	for _, tc := range []struct{ name, stub string }{
		{"exit 1", "exit 1"},
		{"reported then 127", `printf '{"status":"needs_input","question":"which base?"}' > "$PANOPTICON_STATUS_FILE"; exit 127`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := ptyModel(t, tc.stub)
			t.Cleanup(func() { m.host.shutdown(&m) })
			dispatchOne(t, &m, 37)
			m, cmd := ptyExit(t, m)
			if cmd != nil || m.relaunchPending(37) {
				t.Errorf("must not relaunch (pending %v)", m.relaunchPending(37))
			}
			if !strings.Contains(m.transientMsg, "session ended") {
				t.Errorf("transient = %q, want the usual ended note", m.transientMsg)
			}
		})
	}
}

// rexExit delivers a block exit and returns the command handleRexMsg returned.
func rexExit(m Model, h *rexHost, block string, code int) (Model, tea.Cmd) {
	nm, cmd := m.handleRexMsg(h, rexExitMsg{core.RexExit{BlockID: block, ExitCode: code}})
	return nm.(Model), cmd
}

// A Rex job session whose block exits 127 or 126 at once is launched again in a new block
// with the same command; the job stays running, unfailed, and is not duplicated.
func TestRexRelaunchesSessionThatDidNotStart(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	dispatchOne(t, &m, 37)

	for i, code := range []int{127, 126} {
		j, _ := m.jobs.Get(37)
		var cmd tea.Cmd
		m, cmd = rexExit(m, h, j.RexBlockID, code)
		j, _ = m.jobs.Get(37)
		if j.State != core.JobRunning || j.RexBlockID != "" || j.Error != "" {
			t.Fatalf("exit %d: job = %+v, want running, unfailed, with no block while it waits", code, j)
		}
		if stored, _ := a.LoadJobs().Get(37); stored.State != core.JobRunning {
			t.Errorf("exit %d: persisted job = %+v, want running", code, stored)
		}
		// A dispatch or a `g` while waiting launches nothing.
		m.dispatchJobs()
		nm, _ := m.manualStartJob(37, false)
		m = nm.(Model)
		if n := len(f.callsTo("run")); n != i+1 {
			t.Fatalf("exit %d: nothing may launch while waiting, got %d runs", code, n)
		}
		nm, _ = m.Update(relaunchFrom(t, cmd))
		m = nm.(Model)
		if j, _ := m.jobs.Get(37); j.RexBlockID != fmt.Sprintf("block:%d", i+2) || j.State != core.JobRunning {
			t.Fatalf("exit %d: job = %+v, want relaunched on block:%d", code, j, i+2)
		}
	}
	runs := f.callsTo("run")
	if len(runs) != 3 || strings.Join(runs[1], " ") != strings.Join(runs[0], " ") || strings.Join(runs[2], " ") != strings.Join(runs[0], " ") {
		t.Errorf("each relaunch must run the first launch's command: %q", runs)
	}
	if len(m.jobs.List()) != 1 {
		t.Errorf("one job per PR, got %+v", m.jobs.List())
	}
}

// A resumed Rex session that exits 127 at once is resumed again, not started as new.
func TestRexRelaunchOfResumeResumes(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	m.jobs.Put(core.Job{Number: 2, Kind: "rebase", State: core.JobRunning, SessionID: core.NewSessionID()})
	selectJobRow(t, &m, 2)
	m = press(m, uv.KeyEnter) // resume
	j, _ := m.jobs.Get(2)

	m, cmd := rexExit(m, h, j.RexBlockID, 127)
	nm, _ := m.Update(relaunchFrom(t, cmd))
	m = nm.(Model)

	runs := f.callsTo("run")
	if len(runs) != 2 {
		t.Fatalf("want the resume and one relaunch, got %q", runs)
	}
	argv := strings.Join(runs[1], " ")
	if argv != strings.Join(runs[0], " ") || strings.Contains(argv, "PANOPTICON_SEED=") {
		t.Errorf("the relaunch must be the resume command again, got %s", argv)
	}
	if j, _ := m.jobs.Get(2); j.RexBlockID != "block:2" {
		t.Errorf("job = %+v, want resumed on block:2", j)
	}
}

// Once relaunchWait has passed since the first launch, a Rex session that still exits
// 127 fails the job with the usual message.
func TestRexRelaunchGivesUpAfterWait(t *testing.T) {
	fastRelaunch(t, 50*time.Millisecond, time.Second)
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	dispatchOne(t, &m, 37)
	startWaitNow(t, &m, 37)

	for tries := 1; ; tries++ {
		j, _ := m.jobs.Get(37)
		var cmd tea.Cmd
		m, cmd = rexExit(m, h, j.RexBlockID, 127)
		if !m.relaunchPending(37) {
			break
		}
		if tries > 50 {
			t.Fatal("still relaunching after 50 tries")
		}
		nm, _ := m.Update(relaunchFrom(t, cmd))
		m = nm.(Model)
	}
	if n := len(f.callsTo("run")); n < 2 {
		t.Errorf("want relaunches before giving up, got %d run(s)", n)
	}
	const why = "session exited (code 127) without reporting a status"
	if j, _ := a.LoadJobs().Get(37); j.State != core.JobFailed || j.Error != why || j.RexBlockID != "" {
		t.Errorf("persisted job = %+v, want failed with %q", j, why)
	}
}

// Not relaunched, and failed or kept as before: another exit code, a 127 that came later
// than a launch that could not start claude, and a 127 after the session reported.
func TestRexNoRelaunchForOtherExits(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	for _, tc := range []struct {
		name  string
		code  int
		setup func(m *Model)
		want  core.JobState
	}{
		{"exit 1", 1, nil, core.JobFailed},
		{"late 127", 127, func(m *Model) {
			l := m.launches[37]
			l.first = l.first.Add(-notStartedWithin - time.Second)
			l.last = l.first
			m.launches[37] = l
		}, core.JobFailed},
		{"reported then 127", 127, func(m *Model) {
			if err := os.WriteFile(m.app.StatusFilePath(37), []byte(`{"status":"resolved","summary":"rebased"}`), 0o644); err != nil {
				t.Fatal(err)
			}
		}, core.JobReadyReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := seedMuxApp(t, "sleep 30")
			m, f, h := rexModel(t, a)
			dispatchOne(t, &m, 37)
			if tc.setup != nil {
				tc.setup(&m)
			}
			m, _ = rexExit(m, h, "block:1", tc.code)
			if m.relaunchPending(37) {
				t.Errorf("must not relaunch")
			}
			j, _ := m.jobs.Get(37)
			if j.State != tc.want || j.RexBlockID != "" {
				t.Errorf("job = %+v, want %s with no block", j, tc.want)
			}
			if tc.want == core.JobFailed && j.Error != fmt.Sprintf("session exited (code %d) without reporting a status", tc.code) {
				t.Errorf("error = %q, want the usual message", j.Error)
			}
			if n := len(f.callsTo("run")); n != 1 {
				t.Errorf("want only the first launch, got %d runs", n)
			}
		})
	}
}

// A job cleared or cancelled while its session waits is not launched again.
func TestRelaunchSkipsJobThatLeftRunning(t *testing.T) {
	fastRelaunch(t, 10*time.Millisecond, time.Minute)
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, h := rexModel(t, a)
	dispatchOne(t, &m, 37)
	m, cmd := rexExit(m, h, "block:1", 127)
	j, _ := m.jobs.Get(37)
	m.jobs.Put(m.app.CancelJob(j))

	nm, _ := m.Update(relaunchFrom(t, cmd))
	m = nm.(Model)
	if n := len(f.callsTo("run")); n != 1 || m.relaunchPending(37) {
		t.Errorf("a cancelled job must not be relaunched: %d runs, pending %v", n, m.relaunchPending(37))
	}
	if j, _ := m.jobs.Get(37); j.State != core.JobCancelled {
		t.Errorf("job = %+v, want still cancelled", j)
	}
}
