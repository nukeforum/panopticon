package atc

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// What ATC tells a session: where it stands in line, why a request was refused, and
// when its turn has come. The wording is the original's; sessions act on it.

var errNotInLine = errors.New("the session is not in the line it was just added to")

func names(entries []Dict) string {
	parts := make([]string, len(entries))
	for i, entry := range entries {
		parts[i] = str(entry, "name")
	}
	return strings.Join(parts, ", ")
}

func aheadOf(queue []Dict, position int) string {
	if ahead := names(queue[:position-1]); ahead != "" {
		return " (ahead of you: " + ahead + ")."
	}
	return "."
}

func baseNames(dirs []string) string {
	bases := make([]string, len(dirs))
	for i, dir := range dirs {
		bases[i] = pyBase(dir)
	}
	sort.Strings(bases)
	if len(bases) == 0 {
		return "none"
	}
	return strings.Join(bases, ", ")
}

// lineStatus is one sentence on where session stands in the queue for key.
func (b *Board) lineStatus(key, session string) string {
	queue := b.queue(key)
	position := 0
	for i, entry := range queue {
		if str(entry, "session") == session {
			position = i + 1
			break
		}
	}
	if position == 0 {
		// A session the sessions folder does not list is dropped from every line as soon as
		// it joins. The original failed here too, and the caller lets the tool call through.
		fail(errNotInLine)
	}
	if key == BuildSlot {
		var dirs []string
		for _, running := range b.running() {
			dirs = append(dirs, running.dir)
		}
		return fmt.Sprintf("%d builds are running on this machine and the limit is %d (running in: %s). "+
			"You are #%d of %d in line for a build slot%s",
			len(dirs), b.e.buildLimit(), baseNames(dirs), position, len(queue), aheadOf(queue, position))
	}
	if key == LaneSlot {
		return fmt.Sprintf("The build slot kept for single-module builds is in use (running in: %s), and no general "+
			"slot is free. You are #%d of %d in line for the module-build slot%s",
			baseNames(b.laneBuilds().dirs), position, len(queue), aheadOf(queue, position))
	}
	var state string
	if holder := b.held(key); holder != nil {
		state = fmt.Sprintf("held by '%s' (last activity %s ago)", str(holder, "name"), minutes(b.now-num(holder, "last_seen")))
	} else if head := queue[0]; has(head, "offered") {
		state = fmt.Sprintf("free but reserved until %s for '%s', who was waiting first",
			clock(num(head, "offered")+b.e.claimSeconds(key)), str(head, "name"))
	} else {
		state = "free, and nobody ahead in line is ready to use it"
	}
	return fmt.Sprintf("%s '%s' is %s. You are #%d of %d in line%s", kind(key), key, state, position, len(queue), aheadOf(queue, position))
}

func (b *Board) queuedDenial(key, session, what string) string {
	e := b.e
	entry := b.enqueue(key, session)
	ticket := str(entry, "ticket")
	other, rule := "", ""
	if isDevice(key) {
		other = "(`" + e.Command + " emulators` lists free ones) "
		rule = fmt.Sprintf(" A turn at %s is not a reservation: if you are still waiting for a build slot when it "+
			"comes up, or do not start using it within %s, you move down %d places and the next session gets it; after %d missed "+
			"turns you are out of the line. So have your app built and your steps ready before your turn.",
			map[bool]string{true: "a simulator", false: "an emulator"}[isSimulator(key)],
			minutes(e.Devices.ClaimSeconds), e.Devices.BumpPlaces, e.Devices.MaxMisses)
	}
	return fmt.Sprintf("ATC: %s Your request (%s) was not run; you now hold ticket %s. To be told when it is your turn, "+
		"run `%s wait %s` with run_in_background: true."+waitAlone+" It exits when the resource is reserved for you; then retry this command "+
		"within %s.%s Without that wait running, retry at least every %s to keep your place. Meanwhile do other work, or use a "+
		"different %s %sand give up your place with `%s leave %s`. Reads are not restricted. Do not release another session's "+
		"lease yourself without the user's say-so.",
		b.lineStatus(key, session), what, ticket, e.Command, ticket, minutes(e.claimSeconds(key)), rule,
		minutes(e.Queues.TTLSeconds), kind(key), other, e.Command, ticket)
}

func (b *Board) slotDenial(session string, emulators []string) string {
	e := b.e
	entry := b.enqueue(BuildSlot, session)
	named := make([]any, len(emulators))
	for i, serial := range emulators {
		named[i] = serial
	}
	entry["emulators"] = named
	ticket := str(entry, "ticket")
	kept := ""
	if len(emulators) > 0 {
		kept = " (" + strings.Join(emulators, ", ") + ")"
	}
	return fmt.Sprintf("ATC: build limit reached. %s Your build was not started, and nothing in this command ran: redo any edits it contained in their own command first. You now hold ticket %s. To be told when a "+
		"slot is yours, run `%s wait %s` with run_in_background: true."+waitAlone+" It exits when a slot is reserved for you; then run this "+
		"same build within %s. Any worktree this command needed is leased to you while you wait, and so is an emulator you hold "+
		"that this command named%s. Other emulators are different: while you are in this line, one you hold but have not used "+
		"for %s is open to other sessions, so do not count on keeping it for after the build; check `%s emulators` when the "+
		"build is done and take a free one. Do other work that "+
		"needs no build meanwhile. Do not retry in a loop, and do not start the build from a script or background process to get "+
		"around the limit. The line is not strictly first come, first served: a build whose emulator has sat unused for %s moves "+
		"ahead of builds that are not waiting on an emulator (each of those is overtaken at most %d times). If you no longer "+
		"need the build: `%s leave %s`.",
		b.lineStatus(BuildSlot, session), ticket, e.Command, ticket, minutes(e.Queues.OfferSeconds), kept,
		minutes(e.Devices.ParkedLeaseSeconds), e.Command, minutes(e.Devices.IdleBoostSeconds), e.Devices.BoostMaxOvertakes,
		e.Command, ticket)
}

func (b *Board) laneDenial(session string) string {
	e := b.e
	entry := b.enqueue(LaneSlot, session)
	ticket := str(entry, "ticket")
	return fmt.Sprintf("ATC: build limit reached. %s Your build was not started, and nothing in this command ran: redo any edits it contained in their own command first. You now hold ticket %s. This build qualifies "+
		"for the module-build line because every task names a module and none is in %s; that line is separate from the general "+
		"build line and is served by its own slot. To be told when the slot is yours, run `%s wait %s` with run_in_background: "+
		"true."+waitAlone+" It exits when the slot is reserved for you; then run this same build within %s. Do other work that needs no build "+
		"meanwhile. Do not retry in a loop, do not start the build from a script or background process to get around the limit, "+
		"and do not split a larger build into module tasks to use this line. If you no longer need the build: `%s leave %s`.",
		b.lineStatus(LaneSlot, session), ticket, strings.Join(e.Builds.HeavyModules, ", "), e.Command, ticket,
		minutes(e.Queues.OfferSeconds), e.Command, ticket)
}

// turnMessage tells who that key is now reserved for them.
func (e *Env) turnMessage(key string, entry Dict, who string) string {
	until := clock(num(entry, "offered") + e.claimSeconds(key))
	ticket := str(entry, "ticket")
	switch key {
	case BuildSlot:
		return fmt.Sprintf("ATC: your turn. A build slot is reserved for %s until %s (ticket %s). Run the queued build now.", who, until, ticket)
	case LaneSlot:
		return fmt.Sprintf("ATC: your turn. The module-build slot is reserved for %s until %s (ticket %s). Run the queued module build now.", who, until, ticket)
	}
	return fmt.Sprintf("ATC: your turn. %s '%s' is free and reserved for %s until %s (ticket %s). Run the queued command now.",
		kind(key), key, who, until, ticket)
}

// turnNotes tells a queued session, once, that a resource is now reserved for it.
func (b *Board) turnNotes(session string) []string {
	var notes []string
	for _, key := range b.queues.order() {
		for _, entry := range b.queue(key) {
			if str(entry, "session") == session && has(entry, "offered") && !truthy(entry["told"]) {
				entry["told"] = true
				notes = append(notes, b.e.turnMessage(key, entry, "this session")+
					fmt.Sprintf(" Or `%s leave %s` if you no longer need it.", b.e.Command, str(entry, "ticket")))
			}
		}
	}
	return notes
}

// undecided refuses a build ATC ran out of time to judge, and logs that it did.
func (e *Env) undecided(session string, slow slowError) string {
	_ = e.logEvent("deny-build", F("worktree", "atc"), F("session", e.sessionName(session)), F("why", "busy"), F("what", slow.what))
	return hookOutput("ATC: could not decide in time whether this build may start ("+slow.what+"). That happens when the "+
		"machine is overloaded. Your build was not started, and you hold no slot or place in line for it. Run the same "+
		"command again in a minute. Do not start the build another way, and do not retry in a loop.", nil)
}

// hookOutput is what the PreToolUse hook prints: a refusal with its reason, or notes for
// the model alongside an allowed call, or nothing.
func hookOutput(reason string, notes []string) string {
	output := Dict{"hookEventName": "PreToolUse"}
	switch {
	case reason != "":
		output["permissionDecision"] = "deny"
		output["permissionDecisionReason"] = strings.Join(append([]string{reason}, notes...), " ")
	case len(notes) > 0:
		output["additionalContext"] = strings.Join(notes, " ")
	default:
		return ""
	}
	return string(encode(Dict{"hookSpecificOutput": output}, false)) + "\n"
}

// waitAlone follows the instruction to run `wait` in the background. Agents that did not
// know the wait ends by itself wrapped it in loops that watched for it with pgrep, which
// matched the loop's own command line and never ended.
const waitAlone = " Make that the whole background command: it ends by itself (status 0 when it is your turn, 1 when " +
	"the ticket has left the line), so do not wrap it in a loop or watch for it with pgrep or ps."
