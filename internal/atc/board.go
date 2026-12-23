package atc

import (
	"encoding/hex"
	"math"
	"sort"
	"time"
)

// failure carries an error up through the board's logic the way an exception did in the
// original: the hooks catch it and let the tool call through, the CLI reports it.
type failure struct{ err error }

func fail(err error) { panic(failure{err}) }

// catch turns a failure raised below it into an ordinary error.
func catch(err *error) {
	if r := recover(); r != nil {
		f, ok := r.(failure)
		if !ok {
			panic(r)
		}
		*err = f.err
	}
}

func must(err error) {
	if err != nil {
		fail(err)
	}
}

// Board is the leases and queues, loaded under the lock.
type Board struct {
	e      *Env
	leases map[string]Dict
	queues *queues
	live   map[string]session
	now    float64
	grants []Dict
	lane   *lane

	builds      []build
	buildAt     map[string]int
	buildsKnown bool
	// starting is the grants that hold a slot with no build running: one still starting,
	// or one whose build has only just ended. Set by freeSlots.
	starting int

	// launchers is the folders launching found a build command running in; nil: not looked.
	launchers map[string]bool
	// dropped is the places in line current left out, by ticket: logged when the board
	// is saved without them, which is when they are gone for good.
	dropped map[string]drop
}

func (e *Env) newBoard() *Board {
	b := &Board{e: e, leases: e.loadLeases(), queues: e.loadQueues()}
	b.live, b.now = e.liveSessions(), e.Now()
	b.grants, b.lane = e.loadGrants(), e.loadLane()
	return b
}

func (b *Board) log(event string, fields ...field) { must(b.e.logEvent(event, fields...)) }

// running lists the builds now running; the process list is read once per board.
func (b *Board) running() []build {
	if !b.buildsKnown {
		builds, err := b.e.runningBuilds(4 * time.Second)
		must(err)
		b.setRunning(builds)
	}
	return b.builds
}

// setRunning gives the board a process list that was read before the lock was taken.
func (b *Board) setRunning(builds []build) {
	b.builds, b.buildAt, b.buildsKnown = builds, map[string]int{}, true
	for i, running := range builds {
		b.buildAt[running.dir] = i
	}
}

func (b *Board) building(dir string) bool {
	if dir == "" {
		return false
	}
	b.running()
	_, ok := b.buildAt[dir]
	return ok
}

// launching reports whether a command that starts an Xcode build is running in dir. The
// processes are listed once per board, and only when a slot is about to lapse.
func (b *Board) launching(dir string) bool {
	if b.launchers == nil {
		found, err := b.e.xcodeLaunchers(4 * time.Second)
		must(err)
		b.launchers = found
	}
	return b.launchers[dir]
}

// laneBuilds is the builds running, or just let through, in the module lane.
func (b *Board) laneBuilds() *lane {
	kept := &lane{at: map[string]float64{}}
	for _, dir := range b.lane.dirs {
		granted := b.lane.at[dir]
		if b.building(dir) || b.now-granted < b.e.Builds.GrantPendingSeconds {
			kept.set(dir, granted)
		}
	}
	b.lane = kept
	return b.lane
}

func (b *Board) laneFree() int {
	return max(0, b.e.Builds.LaneSlots-len(b.laneBuilds().dirs))
}

// freeSlots is the general build slots not taken by a running build, by one just let
// through and still starting, or by one whose command may be about to start another.
func (b *Board) freeSlots() int {
	var grants []Dict
	b.starting = 0
	for _, grant := range b.grants {
		switch {
		case b.building(str(grant, "dir")):
			// Counted as a running build. The grant is kept: a command that runs one build
			// after another (a script that builds a tool, then the app) has no build for a
			// moment in between, and its slot is not free then.
			grant["seen"] = b.now
		case has(grant, "seen") && b.now-num(grant, "seen") < b.e.Builds.GrantGapSeconds,
			!has(grant, "seen") && b.now-num(grant, "t") < b.e.Builds.GrantPendingSeconds:
			b.starting++
		case !has(grant, "seen") && b.launching(str(grant, "dir")):
			// Past that time, but the command it was given for still runs: it prepares the
			// build (generates a project, fetches packages), which can take minutes.
			b.starting++
		default:
			continue
		}
		grants = append(grants, grant)
	}
	b.grants = grants
	lane := b.laneBuilds()
	general := 0
	for _, running := range b.running() {
		if !lane.has(running.dir) {
			general++
		}
	}
	return max(0, b.e.buildLimit()-general-b.starting)
}

// between drops the slots held for owner's commands, or for a build in dir, whose build
// has ended: the next build is being asked for here, so no other is coming from them.
func (b *Board) between(owner, dir string) {
	var grants []Dict
	for _, grant := range b.grants {
		if has(grant, "seen") && !b.building(str(grant, "dir")) && (str(grant, "session") == owner || str(grant, "dir") == dir) {
			continue
		}
		grants = append(grants, grant)
	}
	b.grants = grants
}

// ownSlot is 1 when owner's last build in dir still holds a slot with no build running (it
// ended before anything saw it run, say), which owner's next build there takes over
// (grantSlot), so it needs no other. Call it after freeSlots, which drops the lapsed ones.
func (b *Board) ownSlot(owner, dir string) int {
	for _, grant := range b.grants {
		if str(grant, "dir") == dir && !b.building(dir) && kin(str(grant, "session"), owner) {
			return 1
		}
	}
	return 0
}

// grantSlot holds a slot for owner's build in dir, which is let through. It takes the place
// of an earlier one there: a folder's builds are counted as one (runningBuilds), and a
// tool that builds itself for a second at each run would otherwise hold a slot per run.
func (b *Board) grantSlot(owner, dir string) {
	var grants []Dict
	for _, grant := range b.grants {
		if str(grant, "dir") != dir {
			grants = append(grants, grant)
		}
	}
	b.grants = append(grants, Dict{"session": owner, "t": b.now, "dir": dir})
}

// current is the entries of a stored line whose session is alive and whose heartbeat has not lapsed.
func (b *Board) current(key string) []Dict {
	var queue []Dict
	for _, entry := range b.queues.get(key) {
		unseen := b.now - num(entry, "seen")
		why := ""
		switch {
		case !b.alive(str(entry, "session")):
			why = "its session is not running"
		case unseen >= b.e.Queues.TTLSeconds:
			why = "it was not retried or waited on"
		default:
			queue = append(queue, entry)
			continue
		}
		if b.dropped == nil {
			b.dropped = map[string]drop{}
		}
		b.dropped[key+" "+str(entry, "ticket")] = drop{key, str(entry, "ticket"), []field{F("worktree", key), F("session", str(entry, "name")),
			F("ticket", str(entry, "ticket")), F("why", why), F("unseen_seconds", int(unseen))}}
	}
	return queue
}

func without(queue []Dict, entry Dict) []Dict {
	for i, other := range queue {
		if str(other, "ticket") == str(entry, "ticket") {
			return append(queue[:i:i], queue[i+1:]...)
		}
	}
	return queue
}

// reserve gives the first free entries of a build line a reservation and takes it from the rest.
func (b *Board) reserve(queue []Dict, free int) {
	for index, entry := range queue {
		if index < free {
			if !has(entry, "offered") {
				entry["offered"] = b.now
			}
		} else {
			delete(entry, "offered")
		}
	}
}

// dropExpired removes, from the first free entries, those whose reservation ran out.
func (b *Board) dropExpired(key string, queue []Dict, free int) []Dict {
	for _, entry := range append([]Dict(nil), queue[:min(free, len(queue))]...) {
		if b.now-numOr(entry, "offered", b.now) >= b.e.Queues.OfferSeconds {
			b.log("queue-expired", F("worktree", key), F("session", str(entry, "name")))
			queue = without(queue, entry)
		}
	}
	return queue
}

// laneQueue is the module-lane queue: the first laneFree() entries hold a reservation.
func (b *Board) laneQueue() []Dict {
	queue := b.current(LaneSlot)
	free := b.laneFree()
	queue = b.dropExpired(LaneSlot, queue, free)
	b.reserve(queue, free)
	b.queues.set(LaneSlot, queue)
	return queue
}

// slotQueue is the build-slot queue: the first freeSlots() entries hold a reservation.
func (b *Board) slotQueue() []Dict {
	queue := b.current(BuildSlot)
	free := b.freeSlots()
	queue = b.dropExpired(BuildSlot, queue, free)
	queue = b.balance(queue)
	b.reserve(queue, free)
	b.queues.set(BuildSlot, queue)
	return queue
}

// emulatorIdle is the seconds since serial was last used by anyone; 0 while a build is
// running on it. Its lease does not tell all of it: a release removes the lease, and a
// test on a simulator may take none. What was noted of those counts too.
func (b *Board) emulatorIdle(serial string) float64 {
	last := math.Inf(-1)
	if lease := b.leases[serial]; len(lease) > 0 {
		if b.building(str(lease, "dir")) {
			return 0
		}
		last = num(lease, "last_seen")
	}
	if state := b.e.loadHealth()[serial]; has(state, "last_used") {
		last = max(last, num(state, "last_used"))
	}
	if used, noted := b.e.simulatorUses()[serial]; noted {
		last = max(last, used)
	}
	return b.now - last
}

// namedEmulators is the emulators a queued build's command named.
func namedEmulators(entry Dict) map[string]bool {
	found := map[string]bool{}
	if named, ok := entry["emulators"].([]any); ok {
		for _, serial := range named {
			if s, ok := serial.(string); ok {
				found[s] = true
			}
		}
	}
	return found
}

// buildEmulators is the emulators a queued build is for: named by its command, or queued
// for by its session.
//
// Merely holding an emulator does not count: a session with several cannot be assumed to
// want this build for the one that happens to be idle (tried; four boosts in five did nothing).
func (b *Board) buildEmulators(entry Dict) map[string]bool {
	found := namedEmulators(entry)
	for key, line := range b.queues.lines {
		if !isDevice(key) {
			continue
		}
		for _, other := range line {
			if str(other, "session") == str(entry, "session") {
				found[key] = true
			}
		}
	}
	return found
}

// awaitedByBuild reports that a build waiting in the line is for serial (buildEmulators),
// so the emulator is not spare however long its holder's lease has lapsed for waiting.
func (b *Board) awaitedByBuild(serial string) bool {
	for _, entry := range b.current(BuildSlot) {
		if b.buildEmulators(entry)[serial] {
			return true
		}
	}
	return false
}

// balance moves builds waiting on an excessively idle emulator ahead of the unreserved
// builds that are not.
func (b *Board) balance(queue []Dict) []Dict {
	var reserved, ahead, behind []Dict
	for _, entry := range queue {
		if has(entry, "offered") {
			reserved = append(reserved, entry)
			continue
		}
		// One boost per idle spell: an emulator that already earned one and is still unused
		// did not need that build, so it earns no more until someone uses it.
		idle, which, found := 0.0, "", false
		for serial := range b.buildEmulators(entry) {
			lease := b.leases[serial]
			if !(numOr(lease, "boosted", 0) < numOr(lease, "last_seen", 1)) {
				continue
			}
			candidate := b.emulatorIdle(serial)
			if !found || candidate > idle || (candidate == idle && serial > which) {
				idle, which, found = candidate, serial, true
			}
		}
		overtakenEnough := false
		for _, other := range behind {
			if num(other, "overtaken") >= float64(b.e.Devices.BoostMaxOvertakes) {
				overtakenEnough = true
			}
		}
		if idle < b.e.Devices.IdleBoostSeconds || overtakenEnough {
			behind = append(behind, entry)
			continue
		}
		if len(behind) > 0 {
			if lease, ok := b.leases[which]; ok && found {
				lease["boosted"] = b.now
			}
			overtook := []string{}
			for _, other := range behind {
				other["overtaken"] = num(other, "overtaken") + 1
				overtook = append(overtook, str(other, "name"))
			}
			var idleMinutes, emulator any
			if !math.IsInf(idle, 1) {
				idleMinutes = int(math.Floor(idle / 60))
			}
			if found {
				emulator = which
			}
			b.log("boosted", F("worktree", BuildSlot), F("session", str(entry, "name")), F("emulator", emulator),
				F("idle_minutes", idleMinutes), F("overtook", overtook))
		}
		ahead = append(ahead, entry)
	}
	return append(append(reserved, ahead...), behind...)
}

// name is the name an owner goes by.
func (b *Board) name(owner string) string {
	session := sessionOf(owner)
	if s, ok := b.live[session]; ok {
		return ownerName(s.name, owner)
	}
	return ownerName(session[:min(8, len(session))], owner)
}

// held is the lease on key if its holder is alive and still active there, else nil.
func (b *Board) held(key string) Dict {
	lease, ok := b.leases[key]
	if !ok || len(lease) == 0 {
		return nil
	}
	if !b.alive(str(lease, "session")) {
		return nil
	}
	if b.keptForBuild(key, lease) {
		return lease
	}
	ttl := b.e.Workspaces.LeaseSeconds
	if b.parked(key, lease) {
		ttl = b.e.Devices.ParkedLeaseSeconds
	}
	if b.now-num(lease, "last_seen") < ttl {
		return lease
	}
	if b.building(str(lease, "dir")) {
		return lease
	}
	return nil
}

// waitingForBuild reports whether session is in a build line with no slot reserved yet.
func (b *Board) waitingForBuild(session string) bool {
	for _, line := range BuildQueues {
		for _, entry := range b.queues.get(line) {
			if str(entry, "session") == session && !has(entry, "offered") && b.now-num(entry, "seen") < b.e.Queues.TTLSeconds {
				return true
			}
		}
	}
	return false
}

// keptForBuild reports whether key is an emulator its holder has a build in a line for:
// one the build's command named. The holder left it set up for that build, so it stays
// theirs for as long as the build waits or has a slot reserved, however long that is (#69).
func (b *Board) keptForBuild(key string, lease Dict) bool {
	if !isDevice(key) {
		return false
	}
	for _, line := range BuildQueues {
		for _, entry := range b.queues.get(line) {
			if str(entry, "session") == str(lease, "session") && b.now-num(entry, "seen") < b.e.Queues.TTLSeconds &&
				namedEmulators(entry)[key] {
				return true
			}
		}
	}
	return false
}

// parked reports whether key is an emulator whose holder is waiting, unreserved, in a build line.
// held looks at keptForBuild first, so an emulator kept for the waiting build is never parked.
func (b *Board) parked(key string, lease Dict) bool {
	return isDevice(key) && b.waitingForBuild(str(lease, "session"))
}

// queue is the live line for key, with the head's reservation started or expired as due.
func (b *Board) queue(key string) []Dict {
	if key == BuildSlot {
		return b.slotQueue()
	}
	if key == LaneSlot {
		return b.laneQueue()
	}
	queue := b.current(key)
	switch {
	case b.held(key) != nil:
		for _, entry := range queue {
			delete(entry, "offered")
		}
	case isDevice(key):
		queue = b.offerEmulator(key, queue)
	default:
		for len(queue) > 0 && b.now-numOr(queue[0], "offered", b.now) >= b.e.Queues.OfferSeconds {
			b.log("queue-expired", F("worktree", key), F("session", str(queue[0], "name")))
			queue = queue[1:]
		}
		if len(queue) > 0 && !has(queue[0], "offered") {
			queue[0]["offered"] = b.now
		}
	}
	b.queues.set(key, queue)
	return queue
}

// offerEmulator offers a free emulator to the first session in line that can use it now,
// and bumps those that cannot.
func (b *Board) offerEmulator(key string, queue []Dict) []Dict {
	claim := b.e.Devices.ClaimSeconds
	bump := func(entry Dict, why string) {
		queue = without(queue, entry)
		delete(entry, "offered")
		delete(entry, "told")
		entry["passed"] = b.now
		at := min(b.e.Devices.BumpPlaces, len(queue))
		queue = append(queue[:at:at], append([]Dict{entry}, queue[at:]...)...)
		b.log("bumped", F("worktree", key), F("session", str(entry, "name")), F("why", why), F("position", at+1))
	}
	for range len(queue) + 1 {
		if len(queue) == 0 {
			return queue
		}
		head := queue[0]
		if has(head, "offered") {
			if b.now-num(head, "offered") < claim {
				return queue // a live offer stands
			}
			head["misses"] = num(head, "misses") + 1
			if num(head, "misses") >= float64(b.e.Devices.MaxMisses) {
				b.log("queue-expired", F("worktree", key), F("session", str(head, "name")))
				queue = without(queue, head)
			} else {
				bump(head, "did not take its turn")
			}
			continue
		}
		if b.now-numOr(head, "passed", 0) < claim {
			return queue // just bumped and still first: nobody is offered it, so anyone ready may take it
		}
		if b.waitingForBuild(str(head, "session")) {
			bump(head, "still waiting for a build slot")
			continue
		}
		head["offered"] = b.now
		return queue
	}
	return queue
}

// enqueue puts session in line for key, or refreshes its place, and returns its entry.
func (b *Board) enqueue(key, session string) Dict {
	queue := b.queue(key)
	for _, entry := range queue {
		if str(entry, "session") == session {
			entry["seen"] = b.now
			return entry
		}
	}
	entry := Dict{
		"session": session, "name": b.name(session), "since": b.now, "seen": b.now,
		"ticket": "t-" + hex.EncodeToString(b.e.Random(3)),
	}
	queue = append(queue, entry)
	b.queues.set(key, queue)
	b.log("queued", F("worktree", key), F("session", str(entry, "name")), F("position", len(queue)), F("ticket", str(entry, "ticket")))
	return entry
}

func (b *Board) dequeue(key, session string) {
	var kept []Dict
	for _, entry := range b.queue(key) {
		if str(entry, "session") != session {
			kept = append(kept, entry)
		}
	}
	b.queues.set(key, kept)
}

func (b *Board) inLine(key, session string) Dict {
	for _, entry := range b.queue(key) {
		if str(entry, "session") == session {
			return entry
		}
	}
	return nil
}

func (b *Board) findTicket(ticket string) (string, Dict) {
	for _, key := range b.queues.order() {
		for _, entry := range b.queue(key) {
			if str(entry, "ticket") == ticket {
				return key, entry
			}
		}
	}
	return "", nil
}

// drop is a place in line that current left out, and what to log of it.
type drop struct {
	key, ticket string
	fields      []field
}

// stored reports that the line for key, as it will be written, still holds ticket.
func (b *Board) stored(key, ticket string) bool {
	for _, entry := range b.queues.get(key) {
		if str(entry, "ticket") == ticket {
			return true
		}
	}
	return false
}

func (b *Board) save() {
	// A place in line that lapsed is gone once the line is written without it: say so,
	// or a session finds its ticket unknown with nothing to show why.
	places := make([]string, 0, len(b.dropped))
	for place := range b.dropped {
		places = append(places, place)
	}
	sort.Strings(places)
	for _, place := range places {
		// A line that was only read still holds the place: it is logged by the save
		// that writes the line without it, not by every save until then.
		if d := b.dropped[place]; !b.stored(d.key, d.ticket) {
			b.log("queue-dropped", d.fields...)
		}
	}
	b.dropped = nil
	must(b.e.saveLeases(b.leases))
	must(b.e.saveQueues(b.queues))
	must(b.e.saveGrants(b.grants))
	must(b.e.saveLane(b.lane))
}

// claimSeconds is how long a session has to take its turn at key once it is offered.
func (e *Env) claimSeconds(key string) float64 {
	if isDevice(key) {
		return e.Devices.ClaimSeconds
	}
	return e.Queues.OfferSeconds
}
