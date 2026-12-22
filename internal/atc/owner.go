package atc

import (
	"sort"
	"strings"
)

// An owner is who holds a lease or a place in line: a session, or one sub-agent of it
// when agents.separate is on. Leases and queue entries store it in their "session" field,
// as the session id or "<session id>/<agent id>", so a board written before sub-agents
// were told apart reads the same.
//
// Sub-agents of one session exclude each other as two sessions do. A session and its own
// sub-agents do not: a sub-agent works in what its session holds, and the session can
// take back what it handed out.

const agentMark = "/"

// owner is the identity a hook call acts under.
func (e *Env) owner(call hookCall) string {
	if call.Session == "" || call.Agent == "" || !e.Agents.Separate {
		return call.Session
	}
	return call.Session + agentMark + call.Agent
}

func sessionOf(owner string) string {
	session, _, _ := strings.Cut(owner, agentMark)
	return session
}

func agentOf(owner string) string {
	_, agent, _ := strings.Cut(owner, agentMark)
	return agent
}

// kin reports whether a may use what b holds: they are the same owner, or a session and
// one of its sub-agents. Two sub-agents of one session are not kin.
func kin(a, b string) bool {
	if a == b {
		return true
	}
	return sessionOf(a) == sessionOf(b) && (agentOf(a) == "" || agentOf(b) == "")
}

// yields reports whether owner may use what holder's lease covers: they are kin, or
// holder is a sub-agent of the same session that has left it idle (see IdleSeconds).
func (b *Board) yields(holder Dict, owner string) bool {
	by := str(holder, "session")
	if kin(by, owner) {
		return true
	}
	return sessionOf(by) == sessionOf(owner) && b.now-num(holder, "last_seen") >= b.e.Agents.IdleSeconds &&
		!b.building(str(holder, "dir"))
}

// ownerName is the name an owner goes by, given its session's name.
func ownerName(sessionName, owner string) string {
	agent := agentOf(owner)
	if agent == "" {
		return sessionName
	}
	return sessionName + " (sub-agent " + agent[:min(7, len(agent))] + ")"
}

// alive reports whether the owner's session is still running.
func (b *Board) alive(owner string) bool {
	_, ok := b.live[sessionOf(owner)]
	return ok
}

// claim takes owner's place in the line for key, and a place reserved for its kin, out
// of the line. It reports whether there was one.
func (b *Board) claim(key, owner string) bool {
	var kept []Dict
	claimed := false
	for i, entry := range b.queue(key) {
		holder := str(entry, "session")
		if holder == owner || (i == 0 && has(entry, "offered") && kin(holder, owner)) {
			claimed = true
			continue
		}
		kept = append(kept, entry)
	}
	b.queues.set(key, kept)
	return claimed
}

// handBack gives what a finished sub-agent holds to its session, so that the session, or
// the next sub-agent it starts, carries on where this one stopped. A device its script is
// still driving stays its own: the script outlives the turn that started it, and would
// share the device with whichever sub-agent came next.
func (b *Board) handBack(owner string) {
	session := sessionOf(owner)
	var keys []string
	for key, lease := range b.leases {
		if str(lease, "session") == owner {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		lease := b.leases[key]
		if b.scriptRuns(lease) {
			continue
		}
		lease["session"], lease["name"] = session, b.name(session)
		b.log("handed-back", F("worktree", key), F("session", b.name(session)), F("previous", b.name(owner)))
	}
}
