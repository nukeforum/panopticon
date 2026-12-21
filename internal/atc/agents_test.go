package atc

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"testing"
)

// as runs the PreToolUse hook for a call made by a sub-agent of session ("" for the
// session itself) and returns the refusal reason, "" when allowed.
func as(t *testing.T, e *Env, session, agent, command, cwd string) string {
	t.Helper()
	payload := map[string]any{"session_id": session, "tool_name": "Bash", "tool_input": map[string]any{"command": command}, "cwd": cwd}
	if agent != "" {
		payload["agent_id"], payload["agent_type"] = agent, "general-purpose"
	}
	data, _ := json.Marshal(payload)
	out, err := e.PreToolUse(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("hook failed: %v", err)
	}
	var parsed struct {
		Out struct {
			Reason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if out != "" {
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("hook printed %q: %v", out, err)
		}
	}
	return parsed.Out.Reason
}

// stops runs the stop hook as Claude Code does when a session ("" agent) or one of its
// sub-agents finishes, and returns the reason it was held, "" when it may stop.
func stops(t *testing.T, e *Env, session, agent string) string {
	t.Helper()
	payload := map[string]any{"session_id": session, "hook_event_name": "Stop"}
	if agent != "" {
		payload["hook_event_name"], payload["agent_id"] = "SubagentStop", agent
	}
	data, _ := json.Marshal(payload)
	out, err := e.Stop(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("stop hook failed: %v", err)
	}
	var parsed struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if out != "" {
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("stop hook printed %q: %v", out, err)
		}
		if parsed.Decision != "block" || parsed.Reason == "" {
			t.Fatalf("the stop hook either says nothing or blocks with a reason: %q", out)
		}
	}
	return parsed.Reason
}

// release frees a lease as `release <key>` does, reserving it for the first in line.
func release(t *testing.T, e *Env, key string) {
	t.Helper()
	if err := e.change(io.Discard, "release", key, ""); err != nil {
		t.Fatal(err)
	}
}

var ticketRE = regexp.MustCompile(`ticket (t-[0-9a-f]+)`)

const (
	tap     = "adb -s emulator-5554 shell input tap 1 2"
	commit  = "git commit -m x"
	gradlew = "./gradlew assembleDebug"
)

func separate(t *testing.T) (*Env, *machine) {
	e, w := fixture(t)
	e.Agents.Separate = true
	w.devices = []string{"emulator-5554", "emulator-5556"}
	return e, w
}

func TestSubAgentsOfOneSessionExcludeEachOther(t *testing.T) {
	e, _ := separate(t)
	alpha := worktree(e, "alpha")
	if reason := as(t, e, "sess-1", "a1", tap, e.Home); reason != "" {
		t.Fatalf("the first sub-agent takes a free emulator: %s", reason)
	}
	reason := as(t, e, "sess-1", "a2", tap, e.Home)
	if !strings.Contains(reason, "held by 's1 (sub-agent a1)'") || !strings.Contains(reason, "ticket t-") {
		t.Fatalf("a sibling is refused, told which sub-agent holds it and given a ticket: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a1", tap, e.Home); reason != "" {
		t.Errorf("the holder carries on: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a2", "adb -s emulator-5556 shell input tap 1 2", e.Home); reason != "" {
		t.Errorf("a sibling takes another emulator: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a1", commit, alpha); reason != "" {
		t.Fatalf("a worktree goes to the first sub-agent: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a2", commit, alpha); !strings.Contains(reason, "held by 's1 (sub-agent a1)'") {
		t.Errorf("worktrees are kept apart the same way: %q", reason)
	}
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.HolderOf(alpha, nil); got != "in use by session s1 (sub-agent a1)" {
		t.Errorf("a sub-agent's lease counts as in use: %q", got)
	}
	if got := snap.HolderOf(alpha, map[string]bool{"sess-1": true}); got != "" {
		t.Errorf("but not against its own session: %q", got)
	}
	if reason := as(t, e, "sess-2", "a1", tap, e.Home); !strings.Contains(reason, "held by 's1 (sub-agent a1)'") {
		t.Errorf("an agent id means nothing outside its session: %q", reason)
	}
}

func TestIdleSubAgentGivesWayToASibling(t *testing.T) {
	e, w := separate(t)
	alpha := worktree(e, "alpha")
	as(t, e, "sess-1", "a1", tap, e.Home)
	as(t, e, "sess-1", "a1", gradlew, alpha)
	w.builds[alpha] = 5001
	w.now += e.Agents.IdleSeconds - 1
	if reason := as(t, e, "sess-1", "a2", tap, e.Home); reason == "" {
		t.Fatal("a sub-agent keeps its emulator against a sibling until it has left it idle for the full time")
	}
	w.now += 1
	if reason := as(t, e, "sess-1", "a2", tap, e.Home); reason != "" {
		t.Errorf("a sibling takes an emulator its holder has left idle: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a2", commit, alpha); !strings.Contains(reason, "sub-agent a1") {
		t.Errorf("but not a worktree the holder still has a build running in: %q", reason)
	}
	delete(w.builds, alpha)
	if reason := as(t, e, "sess-2", "", commit, alpha); !strings.Contains(reason, "sub-agent a1") {
		t.Errorf("to another session an idle sub-agent's lease stands for its usual length: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a2", commit, alpha); reason != "" {
		t.Errorf("once the build has ended the sibling takes the worktree too: %s", reason)
	}
}

func TestSubAgentsShareAsBeforeUnlessSeparated(t *testing.T) {
	e, w := fixture(t)
	w.devices = []string{"emulator-5554"}
	if e.Agents.Separate {
		t.Fatal("telling sub-agents apart is off until the SubagentStop hook is registered")
	}
	as(t, e, "sess-1", "a1", tap, e.Home)
	if reason := as(t, e, "sess-1", "a2", tap, e.Home); reason != "" {
		t.Errorf("with the setting off a session's sub-agents are one holder: %s", reason)
	}
	if !strings.Contains(stateFiles(t, e), `"session": "sess-1"`) || strings.Contains(stateFiles(t, e), "a1") {
		t.Errorf("and the lease is the session's:\n%s", stateFiles(t, e))
	}
}

func TestSessionAndItsSubAgentsShare(t *testing.T) {
	e, w := separate(t)
	alpha := worktree(e, "alpha")
	as(t, e, "sess-1", "", commit, alpha)
	if reason := as(t, e, "sess-1", "a1", commit, alpha); reason != "" {
		t.Fatalf("a sub-agent works in the worktree its session holds: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a2", commit, alpha); !strings.Contains(reason, "sub-agent a1") {
		t.Errorf("which then is that sub-agent's, not its sibling's: %q", reason)
	}
	if reason := as(t, e, "sess-1", "", commit, alpha); reason != "" {
		t.Errorf("the session takes back what its sub-agent holds: %s", reason)
	}
	if reason := as(t, e, "sess-2", "", commit, alpha); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("to another session it was held throughout: %q", reason)
	}
	log := events(t, e)
	if strings.Count(log, `"event": "passed"`) != 2 || strings.Contains(log, `"event": "takeover"`) {
		t.Errorf("passing between kin is logged as that, not as a takeover:\n%s", log)
	}
	// The session of a sub-agent that held something is gone: so is the lease.
	as(t, e, "sess-1", "a1", commit, alpha)
	w.dead[1001] = true
	if reason := as(t, e, "sess-2", "", commit, alpha); reason != "" {
		t.Errorf("a sub-agent's lease ends with its session: %s", reason)
	}
}

func TestFinishedSubAgentHandsBackToItsSession(t *testing.T) {
	e, _ := separate(t)
	alpha := worktree(e, "alpha")
	as(t, e, "sess-1", "a1", commit, alpha)
	as(t, e, "sess-1", "a1", tap, e.Home)
	if reason := stops(t, e, "sess-1", "a1"); reason != "" {
		t.Fatalf("a sub-agent with nothing queued may finish: %s", reason)
	}
	if reason := as(t, e, "sess-2", "", commit, alpha); !strings.Contains(reason, "held by 's1'") || strings.Contains(reason, "sub-agent") {
		t.Errorf("what it held is now its session's: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a2", commit, alpha); reason != "" {
		t.Errorf("so the next sub-agent carries on in the same worktree: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a3", tap, e.Home); reason != "" {
		t.Errorf("and another takes the emulator: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a1", commit, alpha); !strings.Contains(reason, "sub-agent a2") {
		t.Errorf("a resumed sub-agent waits for what a sibling took meanwhile: %q", reason)
	}
}

func TestEachSubAgentHasItsOwnPlaceInTheBuildLine(t *testing.T) {
	e, w := separate(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta, gamma := worktree(e, "alpha"), worktree(e, "beta"), worktree(e, "gamma")
	as(t, e, "sess-2", "", gradlew, alpha)
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	first := as(t, e, "sess-1", "a1", gradlew, beta)
	second := as(t, e, "sess-1", "a2", gradlew, gamma)
	if !strings.Contains(first, "#1 of 1") || !strings.Contains(second, "#2 of 2") {
		t.Fatalf("each sub-agent queues for itself:\n%q\n%q", first, second)
	}
	if ticketRE.FindString(first) == ticketRE.FindString(second) {
		t.Fatalf("and holds its own ticket: %q", ticketRE.FindString(first))
	}
	delete(w.builds, alpha)
	w.now += e.Builds.GrantGapSeconds
	if reason := as(t, e, "sess-1", "a2", gradlew, gamma); !strings.Contains(reason, "#2 of 2") {
		t.Errorf("a freed slot is kept for the sub-agent that waited first, not its sibling: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a1", gradlew, beta); reason != "" {
		t.Errorf("which gets it: %s", reason)
	}
}

func TestReservedPlacePassesBetweenKin(t *testing.T) {
	e, w := separate(t)
	if err := e.setBuildLimit(1); err != nil {
		t.Fatal(err)
	}
	alpha, beta := worktree(e, "alpha"), worktree(e, "beta")
	as(t, e, "sess-2", "", gradlew, alpha)
	w.builds[alpha] = 5001
	w.now += e.Builds.GrantPendingSeconds
	// The session waited; the sub-agent it starts when its turn comes runs the build.
	as(t, e, "sess-1", "", gradlew, beta)
	as(t, e, "sess-3", "", gradlew, worktree(e, "gamma"))
	delete(w.builds, alpha)
	w.now += e.Builds.GrantGapSeconds
	if reason := as(t, e, "sess-1", "a1", gradlew, beta); reason != "" {
		t.Fatalf("a sub-agent uses the slot reserved for its session: %s", reason)
	}
	if reason := as(t, e, "sess-3", "", gradlew, worktree(e, "gamma")); !strings.Contains(reason, "#1 of 1") {
		t.Errorf("and the session's place is used up, leaving the other session first: %q", reason)
	}
	// The same for a worktree: reserved for the session, taken by its sub-agent, not by a stranger's.
	w.builds[beta] = 5002
	delta := worktree(e, "delta")
	as(t, e, "sess-2", "", commit, delta)
	as(t, e, "sess-1", "", commit, delta)
	release(t, e, "delta")
	if reason := as(t, e, "sess-3", "a9", commit, delta); !strings.Contains(reason, "reserved") {
		t.Errorf("a reservation is not open to another session's sub-agent: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a1", commit, delta); reason != "" {
		t.Errorf("the session's sub-agent takes the worktree reserved for the session: %s", reason)
	}
	if reason := as(t, e, "sess-3", "a9", commit, delta); !strings.Contains(reason, "held by 's1 (sub-agent a1)'") || !strings.Contains(reason, "#1 of 1") {
		t.Errorf("and holds it, with the session's place in line used up: %q", reason)
	}
}

func TestStopHookHoldsOnlyTheAgentThatQueued(t *testing.T) {
	e, w := separate(t)
	alpha := worktree(e, "alpha")
	as(t, e, "sess-2", "", commit, alpha)
	as(t, e, "sess-1", "a1", tap, e.Home)
	ticket := ticketRE.FindStringSubmatch(as(t, e, "sess-1", "a1", commit, alpha))[1]
	if reason := stops(t, e, "sess-1", ""); reason != "" {
		t.Errorf("a session is not held for a place its sub-agent queued: %s", reason)
	}
	if reason := stops(t, e, "sess-1", "a2"); reason != "" {
		t.Errorf("nor is a sibling: %s", reason)
	}
	if reason := stops(t, e, "sess-1", "a1"); !strings.Contains(reason, ticket) || !strings.Contains(reason, "wait "+ticket) {
		t.Fatalf("the sub-agent that queued is held and told how to wait: %q", reason)
	}
	if reason := as(t, e, "sess-1", "a2", tap, e.Home); reason == "" {
		t.Error("a sub-agent held from finishing keeps what it holds")
	}
	// With a wait running it has paused, not finished: it may stop and keeps its emulator.
	w.procs = []string{"/Users/x/tools/panopticon atc wait " + ticket}
	if reason := stops(t, e, "sess-1", "a1"); reason != "" {
		t.Fatalf("a sub-agent with a wait running may stop: %s", reason)
	}
	if reason := as(t, e, "sess-1", "a2", tap, e.Home); !strings.Contains(reason, "sub-agent a1") {
		t.Errorf("and still holds its emulator while it waits: %q", reason)
	}
	// Its turn comes: it is held until it takes it.
	w.procs = nil
	release(t, e, "alpha")
	if reason := stops(t, e, "sess-1", "a1"); !strings.Contains(reason, "your turn") {
		t.Errorf("a sub-agent whose turn has come is told to take it before finishing: %q", reason)
	}
	// A session's own places still hold the session.
	as(t, e, "sess-1", "a1", commit, alpha)
	as(t, e, "sess-3", "", commit, alpha)
	if reason := stops(t, e, "sess-3", ""); !strings.Contains(reason, "still in line") {
		t.Errorf("a session is held for its own place: %q", reason)
	}
}

func TestSubagentStopIsIgnoredUnlessSeparated(t *testing.T) {
	e, w := fixture(t)
	w.devices = []string{"emulator-5554"}
	alpha := worktree(e, "alpha")
	as(t, e, "sess-2", "", commit, alpha)
	as(t, e, "sess-1", "a1", commit, alpha)
	before := stateFiles(t, e)
	if reason := stops(t, e, "sess-1", "a1"); reason != "" {
		t.Errorf("with the setting off a finishing sub-agent is never held: %s", reason)
	}
	if stateFiles(t, e) != before {
		t.Errorf("and nothing changes:\n%s", stateFiles(t, e))
	}
	if reason := stops(t, e, "sess-1", ""); !strings.Contains(reason, "still in line") {
		t.Errorf("the session is held for the place, as before: %q", reason)
	}
}

// The procyon collision (2026-12-21): a sub-agent whose shell stayed outside the worktree
// worked in it through `cd ~/<root>/<worktree> && …`. Its build and its commit refreshed
// nothing, so the lease, kept only by the running build, lapsed the moment the build ended,
// and another session took the worktree from the session it had just been handed back to.
func TestLeaseHandedBackAfterWorkThroughAHomeRelativePathStaysHeld(t *testing.T) {
	e, w := separate(t)
	procyon := worktree(e, "procyon")
	home := "~" + strings.TrimPrefix(procyon, e.Home)
	if reason := as(t, e, "sess-1", "a1", "cd "+procyon+" && "+commit, e.Home); reason != "" {
		t.Fatalf("the sub-agent takes the worktree: %s", reason)
	}
	w.now += 20 * 60
	if reason := as(t, e, "sess-1", "a1", "cd "+home+" && "+gradlew, e.Home); reason != "" {
		t.Fatalf("the sub-agent's build starts: %s", reason)
	}
	w.builds[procyon] = 5001
	w.now += 22 * 60
	delete(w.builds, procyon)
	if reason := as(t, e, "sess-1", "a1", "cd "+home+" && git add -A && git commit -q -F msg.txt", e.Home); reason != "" {
		t.Fatalf("the sub-agent commits its work: %s", reason)
	}
	w.now += 21
	if reason := stops(t, e, "sess-1", "a1"); reason != "" {
		t.Fatalf("the sub-agent finishes: %s", reason)
	}
	w.now += 26
	if reason := as(t, e, "sess-2", "", "git rebase origin/develop", procyon); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("a worktree just handed back to its live session stays that session's: %q", reason)
	}
	if reason := as(t, e, "sess-1", "", "git push origin HEAD", procyon); reason != "" {
		t.Errorf("which carries on there: %s", reason)
	}
	if log := events(t, e); strings.Contains(log, `"event": "takeover"`) {
		t.Errorf("nobody took it over:\n%s", log)
	}
}
