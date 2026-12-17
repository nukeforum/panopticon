package atc

import (
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"
)

// The board as the page shows it. The queue views repeat what Board.queue() decides, on
// copies of the entries; the board they are worked out on belongs to a quiet Env and is
// never saved. Board.balance() is deliberately not repeated: it marks leases, and the
// order it leaves is saved in queues.json, so the stored order is shown as it is.

// number is value if it is a real number: the health file's fields are not all there
// after a restart.
func number(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	}
	return 0, false
}

// orNull is value if it is a real number, else JSON null.
func orNull(value any) any {
	if _, ok := number(value); ok {
		return value
	}
	return nil
}

// or is the field's value, or fallback when the field is missing.
func or(d Dict, key string, fallback any) any {
	if has(d, key) {
		return d[key]
	}
	return fallback
}

func copies(queue []Dict) []Dict {
	out := make([]Dict, len(queue))
	for i, entry := range queue {
		out[i] = make(Dict, len(entry))
		for key, value := range entry {
			out[i][key] = value
		}
	}
	return out
}

// etimeSeconds is ps etime as whole seconds, or null.
func etimeSeconds(etime string) any {
	seconds, err := parseElapsed(etime)
	if err != nil {
		return nil
	}
	return int(seconds)
}

func entryView(b *Board, key string, entry Dict, position int, held bool) Dict {
	var offered any
	if !held {
		offered = entry["offered"]
	}
	view := Dict{
		"position":       position,
		"name":           or(entry, "name", "?"),
		"ticket":         or(entry, "ticket", "?"),
		"since":          entry["since"],
		"waiting_s":      nil,
		"heartbeat_s":    b.now - numOr(entry, "seen", b.now),
		"misses":         or(entry, "misses", 0),
		"overtaken":      or(entry, "overtaken", 0), // times a boosted build has moved ahead of this one
		"emulators":      []any{},                   // emulators its build command named
		"reserved":       offered != nil,
		"reserved_until": nil,
	}
	if has(entry, "since") {
		view["waiting_s"] = b.now - num(entry, "since")
	}
	if named, ok := entry["emulators"].([]any); ok && len(named) > 0 {
		view["emulators"] = named
	}
	if offered != nil {
		view["reserved_until"] = num(entry, "offered") + b.e.claimSeconds(key)
	}
	return view
}

func entryViews(b *Board, key string, queue []Dict, held bool) []Dict {
	views := make([]Dict, len(queue))
	for i, entry := range queue {
		views[i] = entryView(b, key, entry, i+1, held)
	}
	return views
}

// slotLine is a build line (general or module lane) as slotQueue and laneQueue would
// leave it, on copies: the first free entries are offered a slot.
func (b *Board) slotLine(key string, free int) []Dict {
	queue := b.dropExpired(key, copies(b.current(key)), free)
	b.reserve(queue, free)
	return queue
}

// queueView is what Board.queue(key) would return for a worktree or emulator, on copies.
func (b *Board) queueView(key string, held bool) []Dict {
	queue := copies(b.current(key))
	switch {
	case held:
	case isSerial(key):
		queue = b.offerEmulator(key, queue)
	default:
		for len(queue) > 0 && b.now-numOr(queue[0], "offered", b.now) >= b.e.Queues.OfferSeconds {
			queue = queue[1:]
		}
		if len(queue) > 0 && !has(queue[0], "offered") {
			queue[0]["offered"] = b.now
		}
	}
	return entryViews(b, key, queue, held)
}

// resourceView is the state of one leased resource, following `status`.
func (b *Board) resourceView(key string) Dict {
	lease := b.leases[key]
	leased := len(lease) > 0
	held := b.held(key) != nil
	queue := b.queueView(key, held)
	state := "lapsed"
	alive := b.alive(str(lease, "session"))
	switch {
	case !leased:
		state = "free"
	case held:
		state = "held"
	case !alive:
		state = "gone"
	case b.parked(key, lease):
		state = "parked"
	}
	if len(queue) > 0 && !held && queue[0]["reserved"] == true {
		state = "reserved"
	}
	view := Dict{"key": key, "state": state, "holder": nil, "last_seen": nil, "idle_s": nil, "dir": nil,
		"boosted": nil, "build": nil, "queue": queue}
	if leased {
		view["holder"] = or(lease, "name", "?")
		view["last_seen"] = lease["last_seen"]
		view["idle_s"] = b.now - num(lease, "last_seen")
		view["dir"] = lease["dir"]
		// when this emulator's idleness last moved a build up the line (one boost per idle spell)
		view["boosted"] = lease["boosted"]
	}
	for _, running := range b.builds {
		if (leased && lease["dir"] == running.dir) || strings.HasSuffix(running.dir, "/"+key) {
			view["build"] = Dict{"pid": running.pid, "elapsed": running.elapsed,
				"elapsed_s": etimeSeconds(running.elapsed), "dir": running.dir}
			break
		}
	}
	return view
}

// memoryView is the memory and restart state of one emulator, from the fresher of
// ATC's sweep and this dashboard's probe.
func (b *Board) memoryView(serial string, view Dict, health map[string]any, own map[string]reading,
	restarts []Dict, dueSince map[string]float64) Dict {
	entry, _ := health[serial].(Dict)
	var mb, source any
	var measured, uptimeThen float64
	known, uptimeKnown := false, false
	if _, ok := number(entry["footprint_mb"]); ok {
		if at, ok := number(entry["measured"]); ok {
			mb, measured, source, known = entry["footprint_mb"], at, "sweep", true
			uptimeThen, uptimeKnown = number(entry["uptime"])
		}
	}
	if mine, ok := own[serial]; ok && (!known || mine.t > measured) {
		mb, measured, source, known = mine.mb, mine.t, "dashboard", true
		uptimeThen, uptimeKnown = mine.uptime, true
	}
	megabytes, _ := number(mb)
	uptime := uptimeThen + (b.now - measured)
	restartingUntil, _ := number(entry["restarting_until"])
	var last Dict
	for _, row := range restarts {
		if row["serial"] == serial {
			last = row
			break
		}
	}
	reasons := []string{}
	if known && megabytes >= b.e.Recycle.FootprintMB {
		reasons = append(reasons, "memory")
	}
	if uptimeKnown && uptime >= b.e.Recycle.UptimeSeconds {
		reasons = append(reasons, "uptime")
	}
	due := truthy(entry["due"])
	if known {
		due = len(reasons) > 0
	}
	// emulatorIsQuiet, without its Board.queue() call (which stores what it works out)
	idle, leased := number(view["idle_s"])
	quiet := view["state"] != "held" && len(view["queue"].([]Dict)) == 0 && !b.awaitedByBuild(serial) && restartingUntil < b.now &&
		(!leased || idle >= b.e.Recycle.QuietSeconds)
	lastFailed := false
	if last != nil && last["outcome"] == "failed" {
		end, _ := number(last["end"])
		lastFailed = view["attached"] == false || !known || measured < end
	}
	state := "unknown"
	var waiting any
	switch {
	case restartingUntil > b.now:
		state = "restarting"
	case lastFailed:
		state = "failed"
	case due:
		state = "due"
		switch {
		case view["state"] == "held":
			waiting = "in_use"
		case quiet:
			waiting = "sweep"
		default:
			waiting = "wanted"
		}
	case known:
		state = "ok"
	}
	memory := Dict{
		"state": state, "waiting": waiting, "reasons": reasons, "due_since": nil,
		"mb": mb, "measured": nil, "age_s": nil, "source": source,
		"uptime_s": nil, "avd": nil, "restarting_until": nil,
		"restarted": orNull(entry["restarted"]), "last_restart": nil,
	}
	if since, ok := dueSince[serial]; ok && state == "due" {
		memory["due_since"] = since
	}
	if known {
		memory["measured"], memory["age_s"] = measured, b.now-measured
	}
	if uptimeKnown {
		memory["uptime_s"] = uptime
	}
	if truthy(entry["avd"]) {
		memory["avd"] = entry["avd"]
	} else if mine, ok := own[serial]; ok {
		memory["avd"] = mine.avd
	}
	if restartingUntil > b.now {
		memory["restarting_until"] = restartingUntil
	}
	if last != nil {
		memory["last_restart"] = last
	}
	return memory
}

// compute builds the snapshot. It panics on a board it cannot read; refresh turns that
// into a stale page.
func (d *dashboard) compute() Dict {
	e := d.e
	started := e.Now()
	warnings := []string{}
	b := e.newBoard()

	var builds []build
	found, buildsKnown := d.probe(psProbe, func() (any, error) { return e.runningBuilds(4 * time.Second) }, &warnings)
	if buildsKnown {
		builds = found.([]build)
	}
	// So held() and freeSlots() reuse this one process listing.
	b.builds, b.buildAt, b.buildsKnown = builds, map[string]int{}, true
	for i, running := range builds {
		b.buildAt[running.dir] = i
	}
	limit := e.buildLimit()
	free := b.freeSlots()  // trims b.grants and b.lane in memory only
	lane := b.laneBuilds() // worktree dir -> grant time; may hold one just let through and not yet in ps
	// As `status` does: later held()/parked() checks see the slot offers. In memory only.
	b.queues.set(BuildSlot, b.slotLine(BuildSlot, free))
	b.queues.set(LaneSlot, b.slotLine(LaneSlot, b.laneFree()))
	slotQueue := entryViews(b, BuildSlot, b.queues.get(BuildSlot), false)
	laneQueue := entryViews(b, LaneSlot, b.queues.get(LaneSlot), false)

	allEvents := e.eventTail()
	boosts := map[string]Dict{} // session name -> its latest `boosted` event
	for _, event := range allEvents {
		if event.d["event"] != "boosted" {
			continue
		}
		session, named := event.d["session"].(string)
		t, timed := eventTime(event.d)
		if !named || !timed {
			continue
		}
		overtook := event.d["overtook"]
		if !truthy(overtook) {
			overtook = []any{}
		}
		boosts[session] = Dict{"t": t, "emulator": event.d["emulator"], "idle_minutes": event.d["idle_minutes"], "overtook": overtook}
	}
	for _, view := range slotQueue { // boosted while holding this place in line (event times are whole seconds)
		view["boost"] = nil
		name, _ := view["name"].(string)
		since, queued := number(view["since"])
		if boost, ok := boosts[name]; ok && queued && boost["t"].(float64) >= float64(int64(since)) {
			view["boost"] = boost
		}
	}

	serialKeys, others := map[string]bool{}, map[string]bool{}
	for _, keys := range [][]string{sortedLeases(b.leases), b.queues.order()} {
		for _, key := range keys {
			switch {
			case isSerial(key):
				serialKeys[key] = true
			case key != BuildSlot && key != LaneSlot:
				others[key] = true
			}
		}
	}
	var attached map[string]bool
	devices, attachedKnown := d.probe(adbProbe, func() (any, error) { return e.attachedDevices() }, &warnings)
	shown := map[string]bool{}
	for serial := range serialKeys {
		shown[serial] = true
	}
	if attachedKnown {
		attached = map[string]bool{}
		for _, serial := range devices.([]string) {
			attached[serial], shown[serial] = true, true
		}
	}
	// A roster emulator is shown while it is down: that it is missing is the thing to see.
	roster, rosterState := map[string]bool{}, e.loadRoster()
	for _, entry := range e.Devices.Roster {
		roster[entry.Serial], shown[entry.Serial] = true, true
	}
	samples := d.history.all()
	health := map[string]any{}
	if !readJSON(e.healthPath(), &health) || health == nil {
		health = map[string]any{}
	}
	for key := range health {
		if isSerial(key) {
			shown[key] = true
		}
	}
	ownMemory := d.memory.current()
	restarts, dueSince := []Dict{}, map[string]float64{}
	if !d.attempt("restart history", &warnings, func() { restarts, dueSince = restartHistory(e, allEvents, samples, b.now) }) {
		restarts, dueSince = []Dict{}, map[string]float64{}
	}
	emulators := []Dict{}
	for _, serial := range sortedKeys(shown) {
		view := b.resourceView(serial)
		view["attached"] = nil
		if attachedKnown {
			view["attached"] = attached[serial]
		}
		view["memory"] = nil
		midRestart := false
		// A malformed health entry must not hide the emulator.
		d.attempt("memory state of "+serial, &warnings, func() {
			memory := b.memoryView(serial, view, health, ownMemory, restarts, dueSince)
			view["memory"] = memory
			midRestart = memory["state"] == "restarting" || memory["state"] == "failed"
		})
		if view["attached"] == false && roster[serial] {
			view["roster"] = e.rosterText(serial, rosterState[serial], b.now)
		} else if view["attached"] == false && view["state"] != "held" && view["state"] != "reserved" && !midRestart {
			continue // an old lease on an emulator that is no longer there
		}
		emulators = append(emulators, view)
	}

	worktrees := []Dict{}
	for _, key := range sortedKeys(others) {
		view := b.resourceView(key)
		view["active"] = view["state"] == "held" || view["state"] == "reserved" ||
			len(view["queue"].([]Dict)) > 0 || view["build"] != nil
		worktrees = append(worktrees, view)
	}

	running := []Dict{}
	leaseKeys := sortedLeases(b.leases)
	for _, client := range builds {
		key := ""
		for _, candidate := range leaseKeys {
			if b.leases[candidate]["dir"] == client.dir || strings.HasSuffix(client.dir, "/"+candidate) {
				key = candidate
				break
			}
		}
		row := Dict{"dir": client.dir, "worktree": pyBase(client.dir), "pid": client.pid, "elapsed": client.elapsed,
			"elapsed_s": etimeSeconds(client.elapsed), "holder": nil, "holder_active": false, "lane": lane.has(client.dir)}
		if key != "" {
			row["worktree"] = key
			if lease := b.leases[key]; len(lease) > 0 {
				row["holder"] = or(lease, "name", "?")
			}
			row["holder_active"] = b.held(key) != nil
		}
		running = append(running, row)
	}
	sort.SliceStable(running, func(i, j int) bool {
		left, _ := number(running[i]["elapsed_s"])
		right, _ := number(running[j]["elapsed_s"])
		return left > right
	})
	for _, dir := range lane.dirs { // let through in the lane, Gradle not up yet
		if _, up := b.buildAt[dir]; !up {
			running = append(running, Dict{"dir": dir, "worktree": pyBase(dir), "pid": nil, "elapsed": nil,
				"elapsed_s": nil, "holder": nil, "holder_active": false, "lane": true, "starting_s": b.now - lane.at[dir]})
		}
	}

	tune := tuneHistory(e, dashTuneWindow)
	modified, stamped := 0.0, false
	if info, err := os.Stat(e.tunePath()); err == nil {
		modified, stamped = float64(info.ModTime().UnixNano())/1e9, true
	}
	if len(tune) > 0 { // tune.log counts every build; take the lane's share from the sampler's nearest sample
		var laneSamples []Dict
		for _, sample := range samples {
			if sample["lane"] != nil {
				laneSamples = append(laneSamples, sample)
			}
		}
		last := b.now
		if stamped {
			last = modified
		}
		away := func(i int, t float64) float64 {
			at, _ := number(laneSamples[i]["t"])
			return math.Abs(at - t)
		}
		cursor := 0
		for _, record := range tune {
			ago, _ := number(record.at["ago"])
			t := last - ago
			for cursor+1 < len(laneSamples) && away(cursor+1, t) <= away(cursor, t) {
				cursor++
			}
			built, _ := number(record.at["builds"])
			inLane := 0.0 // no sample: before the lane existed
			if len(laneSamples) > 0 && away(cursor, t) <= 60 {
				share, _ := number(laneSamples[cursor]["lane"])
				inLane = min(share, built)
			}
			record.set("lane", inLane)
			record.set("general", built-inLane)
		}
	}
	var latest any
	if len(tune) > 0 {
		record := tune[len(tune)-1].clone()
		record.set("age_s", nil)
		if stamped {
			record.set("age_s", e.Now()-modified)
		}
		latest = record
	}
	var tunerRunning any
	pids := []string{}
	if found, known := d.probe(tunerProbe, func() (any, error) { return e.tunerPIDs() }, &warnings); known {
		pids = found.([]string)
		tunerRunning = len(pids) > 0
	}

	events := []any{}
	for _, event := range newest(allEvents, dashEventCount) {
		events = append(events, event.raw)
	}

	// The charts are extra: a bad line in a log must not take the board down.
	var idle, waits, memory any
	d.attempt("idle history", &warnings, func() { idle = idleHistory(e, samples, b.now) })
	d.attempt("waits history", &warnings, func() { waits = waitHistory(b, allEvents) })
	d.attempt("memory history", &warnings, func() { memory = memoryHistory(e, samples) })

	header := Dict{
		"builds_running":  nil, // every Gradle client, both kinds
		"general_running": nil,
		"build_limit":     limit,
		"free_slots":      nil,
		"builds_starting": b.starting,
		"build_queue":     len(slotQueue),
		"lane_running":    nil, // includes one let through and still starting
		"lane_slots":      e.Builds.LaneSlots,
		"lane_free":       nil,
		"lane_queue":      len(laneQueue),
		"heavy_modules":   append([]string{}, e.Builds.HeavyModules...),
		"sessions_live":   len(b.live),
		"tuner_running":   tunerRunning,
		"tuner_pids":      pids,
		"tune_latest":     latest,
	}
	if buildsKnown {
		general := 0
		for _, client := range builds {
			if !lane.has(client.dir) {
				general++
			}
		}
		header["builds_running"], header["general_running"], header["free_slots"] = len(builds), general, free
		header["lane_running"], header["lane_free"] = len(lane.dirs), max(0, e.Builds.LaneSlots-len(lane.dirs))
	}
	if len(restarts) > dashRestartCount {
		restarts = restarts[:dashRestartCount]
	}
	disk := e.diskDetail()
	merged := []Dict{}
	for _, w := range e.loadMerged() {
		merged = append(merged, Dict{"name": w.Name(), "path": w.Path, "pr": w.PR, "since": w.Since,
			"waiting": w.Waiting, "partial": w.Partial})
	}
	generated := e.Now()
	return Dict{
		"generated_at": generated,
		"compute_ms":   int((generated - started) * 1000),
		"warnings":     warnings,
		"constants": Dict{
			"ttl_s": e.Workspaces.LeaseSeconds, "offer_s": e.Queues.OfferSeconds, "queue_ttl_s": e.Queues.TTLSeconds,
			"parked_emulator_ttl_s": e.Devices.ParkedLeaseSeconds,
			"emulator_claim_s":      e.Devices.ClaimSeconds, "cache_s": dashCacheSeconds,
			"boost_idle_s": e.Devices.IdleBoostSeconds, "boost_max_overtakes": e.Devices.BoostMaxOvertakes,
			"recycle_footprint_mb": e.Recycle.FootprintMB, "recycle_uptime_s": e.Recycle.UptimeSeconds,
			"recycle_quiet_s": e.Recycle.QuietSeconds, "recycle_s": e.Recycle.RestartSeconds, "memory_probe_s": dashMemorySeconds,
			"cpus": runtime.NumCPU(), // what a load average is read against
		},
		"header":      header,
		"builds":      running,
		"build_queue": slotQueue,
		"lane_queue":  laneQueue,
		"emulators":   emulators,
		"worktrees":   worktrees,
		"events":      events,
		"tune":        tune,
		"idle":        idle,
		"waits":       waits,
		"memory":      memory,
		"restarts":    restarts,
		"disk": Dict{"free_bytes": disk.FreeBytes, "total_bytes": disk.TotalBytes, "critical_bytes": disk.CriticalBytes,
			"critical": disk.Critical, "cleaning": disk.Cleaning, "progress": disk.Progress, "hold": disk.Hold,
			"trend": disk.Trend, "ledger": ledgerRows(disk.Ledger), "ledger_at": disk.LedgerAt},
		"merged":   merged,
		"pressure": e.pressureBoard(allEvents, generated),
		"probes":   Dict{"builds": d.fresh[psProbe], "adb": d.fresh[adbProbe]},
	}
}

func sortedLeases(leases map[string]Dict) []string {
	keys := make([]string, 0, len(leases))
	for key := range leases {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ledgerRows is the ledger for the page; change is null where there is nothing to compare with.
func ledgerRows(rows []LedgerRow) []Dict {
	out := []Dict{}
	for _, row := range rows {
		entry := Dict{"path": row.Path, "gb": row.GB, "change": nil}
		if row.Compared {
			entry["change"] = row.ChangeGB
		}
		out = append(out, entry)
	}
	return out
}
