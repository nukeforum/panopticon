package atc

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What the dashboard reads back over time: the event log, the tuner's log and its own
// sample file, and the charts worked out from them.

// record is one line of a JSON-lines file: the object, and the line it came from, which
// keeps the order of its fields.
type record struct {
	raw json.RawMessage
	d   Dict
}

// tailJSONLines is the JSON objects on the last lines of path; a missing file or a torn
// line yields nothing.
func tailJSONLines(path string, maxBytes int64) []record {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil
	}
	if _, err := f.Seek(max(0, size-maxBytes), io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	lines := bytes.Split(data, []byte("\n"))
	if size > maxBytes {
		lines = lines[1:] // the first line is probably cut
	}
	var records []record
	for _, line := range lines {
		var object Dict
		if json.Unmarshal(line, &object) == nil && object != nil {
			records = append(records, record{raw: line, d: object})
		}
	}
	return records
}

// ordered is a JSON object that keeps its fields in the order they were set, as the
// original's records did: the page lists an event's fields in that order.
type ordered struct {
	keys []string
	at   Dict
}

func orderedFrom(r record) *ordered {
	o := &ordered{at: Dict{}}
	for _, key := range objectKeys(r.raw) {
		o.set(key, r.d[key])
	}
	return o
}

func (o *ordered) set(key string, value any) {
	if !has(o.at, key) {
		o.keys = append(o.keys, key)
	}
	o.at[key] = value
}

func (o *ordered) clone() *ordered {
	c := &ordered{at: Dict{}}
	for _, key := range o.keys {
		c.set(key, o.at[key])
	}
	return c
}

func (o *ordered) MarshalJSON() ([]byte, error) {
	fields := make([]field, len(o.keys))
	for i, key := range o.keys {
		fields[i] = F(key, o.at[key])
	}
	return pyObject(fields), nil
}

// pyLine is pyObject for a record whose values may themselves be ordered objects.
func pyLine(fields []field) []byte {
	var line bytes.Buffer
	line.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			line.WriteString(", ")
		}
		line.Write(encode(f.name, false))
		line.WriteString(": ")
		if nested, ok := f.value.([]field); ok {
			line.Write(pyLine(nested))
		} else {
			line.Write(encode(f.value, false))
		}
	}
	line.WriteByte('}')
	return line.Bytes()
}

// pySum adds the way the original's sum() does (compensated), so an average comes out
// to the same last digit.
func pySum(values []float64) float64 {
	total, lost := 0.0, 0.0
	for _, x := range values {
		t := total + x
		if math.Abs(total) >= math.Abs(x) {
			lost += (total - t) + x
		} else {
			lost += (x - t) + total
		}
		total = t
	}
	if lost != 0 && !math.IsInf(lost, 0) && !math.IsNaN(lost) {
		total += lost
	}
	return total
}

// eventTime is the moment an event-log record was written; its stamp is local time to
// the second.
func eventTime(event Dict) (float64, bool) {
	stamp, ok := event["t"].(string)
	if !ok || len(stamp) != len("2006-01-02T15:04:05") { // Go would let a fraction of a second through
		return 0, false
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", stamp, time.Local)
	if err != nil {
		return 0, false
	}
	return float64(t.Unix()), true
}

// clockSeconds is a time of day (hh:mm:ss) as seconds.
func clockSeconds(text string) (int, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0, false
	}
	seconds := 0
	for _, part := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return 0, false
		}
		seconds = seconds*60 + n
	}
	return seconds, true
}

// tuneHistory is the tuner's samples from the last window seconds, oldest first, each
// with `ago` seconds before the latest.
func tuneHistory(e *Env, window int) []*ordered {
	var records []record
	for _, r := range tailJSONLines(e.tunePath(), 256*1024) {
		if _, ok := r.d["t"].(string); ok {
			records = append(records, r)
		}
	}
	samples := []*ordered{}
	if len(records) == 0 {
		return samples
	}
	latest, ok := clockSeconds(records[len(records)-1].d["t"].(string))
	if !ok {
		return samples
	}
	previous := 0
	for i := len(records) - 1; i >= 0; i-- { // t is a clock time with no date: walk back until it stops making sense
		at, ok := clockSeconds(records[i].d["t"].(string))
		if !ok {
			continue
		}
		ago := ((latest-at)%86400 + 86400) % 86400
		if ago < previous || ago > window {
			break
		}
		previous = ago
		sample := orderedFrom(records[i])
		sample.set("ago", ago)
		samples = append(samples, sample)
	}
	for i, j := 0, len(samples)-1; i < j; i, j = i+1, j-1 {
		samples[i], samples[j] = samples[j], samples[i]
	}
	return samples
}

// sampleHistory is the sampler's own record: kept in memory, appended to disk, trimmed
// to dashHistorySeconds.
type sampleHistory struct {
	mu       sync.Mutex
	path     string
	now      func() float64
	samples  []record
	appended int
}

func (h *sampleHistory) load() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.samples = nil
	for _, r := range tailJSONLines(h.path, 8<<20) {
		if _, ok := number(r.d["t"]); ok {
			h.samples = append(h.samples, r)
		}
	}
	return h.trim()
}

// trim drops the samples older than the history, from memory and, when any went, from the file.
func (h *sampleHistory) trim() error {
	cutoff := h.now() - dashHistorySeconds
	var kept []record
	for _, sample := range h.samples {
		if t, _ := number(sample.d["t"]); t >= cutoff {
			kept = append(kept, sample)
		}
	}
	changed := len(kept) != len(h.samples)
	h.samples = kept
	if !changed {
		return nil
	}
	var file bytes.Buffer
	for _, sample := range kept {
		file.Write(bytes.TrimSpace(sample.raw))
		file.WriteByte('\n')
	}
	return writeFile(h.path, file.Bytes())
}

func (h *sampleHistory) add(sample []field) error {
	line := pyLine(sample)
	var parsed Dict // as it would be read back, so every sample in memory has the same types
	if err := json.Unmarshal(line, &parsed); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := appendLine(h.path, line); err != nil {
		return err
	}
	h.samples = append(h.samples, record{raw: line, d: parsed})
	if h.appended++; h.appended%dashTrimEvery == 0 {
		return h.trim()
	}
	return nil
}

func (h *sampleHistory) all() []Dict {
	h.mu.Lock()
	defer h.mu.Unlock()
	samples := make([]Dict, len(h.samples))
	for i, sample := range h.samples {
		samples[i] = sample.d
	}
	return samples
}

// restartHistory is the restarts, newest first, and the time each serial was last
// flagged due, from the recycle events.
func restartHistory(e *Env, events []record, samples []Dict, now float64) ([]Dict, map[string]float64) {
	running, order := map[string]Dict{}, []string{}
	rows, dueSince := []Dict{}, map[string]float64{}
	finish := func(serial string) Dict {
		row := running[serial]
		delete(running, serial)
		for i, other := range order {
			if other == serial {
				order = append(order[:i:i], order[i+1:]...)
				break
			}
		}
		return row
	}
	for _, r := range events {
		event := r.d
		name, _ := event["event"].(string)
		if name != "recycle-due" && name != "recycling" && name != "recycled" && name != "recycle-failed" {
			continue
		}
		t, timed := eventTime(event)
		serial, named := event["worktree"].(string)
		if !timed || !named {
			continue
		}
		switch name {
		case "recycle-due":
			dueSince[serial] = t
		case "recycling":
			if _, unfinished := running[serial]; unfinished {
				row := finish(serial)
				row["outcome"] = "unknown" // no result was logged for it
				rows = append(rows, row)
			}
			running[serial] = Dict{"serial": serial, "avd": event["avd"], "start": t, "end": nil,
				"before_mb": orNull(event["footprint_mb"]), "uptime_hours": orNull(event["uptime_hours"]),
				"why": event["why"], "boot_seconds": nil}
			order = append(order, serial)
		default:
			row := Dict{"serial": serial, "avd": event["avd"], "start": nil, "before_mb": nil, "uptime_hours": nil, "why": nil}
			if _, started := running[serial]; started {
				row = finish(serial)
			}
			if row["before_mb"] == nil { // `freed_mb` in the event is the size before the restart
				row["before_mb"] = orNull(event["freed_mb"])
			}
			row["end"], row["boot_seconds"], row["outcome"] = t, orNull(event["boot_seconds"]), "failed"
			if name == "recycled" {
				row["outcome"] = "recycled"
			}
			rows = append(rows, row)
			delete(dueSince, serial)
		}
	}
	for _, serial := range order {
		row := running[serial]
		row["outcome"] = "unknown"
		if now-row["start"].(float64) < e.Recycle.RestartSeconds {
			row["outcome"] = "running"
		}
		rows = append(rows, row)
	}
	for _, row := range rows {
		row["after_mb"] = nil
		if row["outcome"] != "recycled" { // this dashboard's first measurement after it came back
			continue
		}
		end := row["end"].(float64)
		for _, sample := range samples {
			sizes, ok := sample["mem"].(Dict)
			if !ok {
				continue
			}
			t, _ := number(sample["t"])
			if _, measured := number(sizes[row["serial"].(string)]); measured && end < t && t <= end+1800 {
				row["after_mb"] = sizes[row["serial"].(string)]
				break
			}
		}
	}
	latest := func(row Dict) float64 {
		if end, ok := number(row["end"]); ok && end != 0 {
			return end
		}
		start, _ := number(row["start"])
		return start
	}
	sort.SliceStable(rows, func(i, j int) bool { return latest(rows[i]) > latest(rows[j]) })
	return rows, dueSince
}

// memoryHistory is this dashboard's memory measurements, one column per emulator, for the chart.
func memoryHistory(e *Env, samples []Dict) Dict {
	var points []Dict
	seen := map[string]bool{}
	for _, sample := range samples {
		if sizes, ok := sample["mem"].(Dict); ok {
			points = append(points, sample)
			for serial := range sizes {
				seen[serial] = true
			}
		}
	}
	times, series := []any{}, map[string][]any{}
	for serial := range seen {
		series[serial] = []any{}
	}
	for _, sample := range points {
		times = append(times, sample["t"])
		for serial := range seen {
			series[serial] = append(series[serial], orNull(sample["mem"].(Dict)[serial]))
		}
	}
	history := Dict{"t": times, "series": series, "since": nil, "interval_s": dashMemorySeconds,
		"threshold_mb": e.Recycle.FootprintMB}
	if len(points) > 0 {
		history["since"] = points[0]["t"]
	}
	return history
}

// bucketEdges is the bucket size, and the bucket start times covering start..end with
// at most dashMaxBuckets buckets where possible.
func bucketEdges(start, end float64) (int, []int) {
	size := dashBucketChoices[len(dashBucketChoices)-1]
	for _, choice := range dashBucketChoices {
		if (end-start)/float64(choice) <= dashMaxBuckets {
			size = choice
			break
		}
	}
	// Floor division by way of the remainder, which is exact where a quotient may round up.
	over := math.Mod(start, float64(size))
	if over < 0 {
		over += float64(size)
	}
	edges := []int{}
	for edge := int(math.Round((start-over)/float64(size))) * size; edge < int(end)+1; edge += size {
		edges = append(edges, edge)
	}
	return size, edges
}

// observation is one look at a resource: when, whether it was idle, and (for build
// slots) whether sessions were queued for it.
type observation struct {
	t      float64
	idle   bool
	queued bool
}

// stretch is one run of idle observations; open while it is still going on.
type stretch struct {
	start, end float64
	open       bool
}

// idleStretches is each run of idle observations, split at gaps in the record.
func idleStretches(observations []observation, now float64) []stretch {
	var stretches []stretch
	current, previous, running := 0.0, 0.0, false
	for _, seen := range observations {
		if running && seen.t-previous > dashGapSeconds {
			stretches = append(stretches, stretch{current, previous, false})
			running = false
		}
		if seen.idle && !running {
			current, running = seen.t, true
		} else if !seen.idle && running {
			stretches = append(stretches, stretch{current, seen.t, false})
			running = false
		}
		previous = seen.t
	}
	if running {
		if still := now-previous <= dashGapSeconds; still {
			stretches = append(stretches, stretch{current, now, true})
		} else {
			stretches = append(stretches, stretch{current, previous, false})
		}
	}
	return stretches
}

func averageStretch(stretches []stretch, from, to float64) Dict {
	var lengths []float64
	for _, s := range stretches {
		if s.start < to && s.end >= from {
			lengths = append(lengths, min(s.end, to)-s.start)
		}
	}
	average := 0.0
	if len(lengths) > 0 {
		average = pySum(lengths) / float64(len(lengths))
	}
	return Dict{"avg_s": average, "n": len(lengths)}
}

// tuneBackfill dates the tuner's samples, which carry a clock time only, and turns
// those from before the dashboard's own record began into observations. One sample it
// cannot read drops them all.
func tuneBackfill(e *Env, now float64, ownSince float64, haveOwn bool) []observation {
	tune := tuneHistory(e, dashHistorySeconds-1)
	if len(tune) == 0 {
		return nil
	}
	// Date the last line today, or yesterday if that is in the future.
	clockTime, _ := tune[len(tune)-1].at["t"].(string)
	stamp, err := time.ParseInLocation("2006-01-02 15:04:05", localTime(e.Now()).Format("2006-01-02 ")+clockTime, time.Local)
	if err != nil {
		return nil
	}
	last := float64(stamp.Unix())
	if last > now+120 {
		last -= 86400
	}
	var backfill []observation
	for _, r := range tune {
		ago, _ := number(r.at["ago"])
		if haveOwn && !(last-ago < ownSince-1) {
			continue
		}
		limit, limited := number(r.at["limit"])
		builds, built := number(r.at["builds"])
		queued, lined := number(r.at["queued"])
		if !limited || !built || !lined {
			return nil
		}
		backfill = append(backfill, observation{last - ago, limit-builds > 0, queued > 0})
	}
	return backfill
}

// idleHistory is the average idle-stretch length per time bucket, for build slots and
// for emulators.
func idleHistory(e *Env, samples []Dict, now float64) Dict {
	// `free` is general slots only: freeSlots() leaves module-lane builds out of the count.
	var own []observation
	for _, sample := range samples {
		if sample["free"] != nil {
			own = append(own, observation{num(sample, "t"), num(sample, "free") > 0, num(sample, "queued") > 0})
		}
	}
	ownSince := 0.0
	if len(own) > 0 {
		ownSince = own[0].t
	}
	build := append(tuneBackfill(e, now, ownSince, len(own) > 0), own...)

	emulators, serials := map[string][]observation{}, []string{} // in the order first seen
	var emuTimes []float64
	for _, sample := range samples {
		states, _ := sample["emu"].(Dict)
		names := make([]string, 0, len(states))
		for serial := range states {
			names = append(names, serial)
		}
		sort.Strings(names) // the order a sample is written in
		for _, serial := range names {
			if _, seen := emulators[serial]; !seen {
				serials = append(serials, serial)
			}
			emulators[serial] = append(emulators[serial], observation{t: num(sample, "t"), idle: states[serial] != "held"})
			emuTimes = append(emuTimes, num(sample, "t"))
		}
	}
	sort.Float64s(emuTimes)
	result := Dict{
		"interval_s": dashSampleSeconds, "now": now, "samples": len(samples),
		"history_since": nil, "build_since": nil, "build_own_since": nil, "emu_since": nil,
		"emulators": append([]string{}, serials...), "bucket_s": nil, "buckets": []Dict{},
	}
	sort.Strings(result["emulators"].([]string))
	var starts []float64
	if len(samples) > 0 {
		result["history_since"] = samples[0]["t"]
	}
	if len(build) > 0 {
		result["build_since"] = build[0].t
		starts = append(starts, build[0].t)
	}
	if len(own) > 0 {
		result["build_own_since"] = own[0].t
	}
	if len(emuTimes) > 0 {
		result["emu_since"] = emuTimes[0]
		starts = append(starts, emuTimes[0])
	}
	if len(starts) == 0 {
		return result
	}
	first := starts[0]
	for _, start := range starts {
		first = min(first, start)
	}
	size, edges := bucketEdges(first, now)
	buildStretches := idleStretches(build, now)
	var emuStretches []stretch
	for _, serial := range serials {
		emuStretches = append(emuStretches, idleStretches(emulators[serial], now)...)
	}
	within := func(observations []observation, from, to float64) bool {
		for _, seen := range observations {
			if from <= seen.t && seen.t < to {
				return true
			}
		}
		return false
	}
	buckets := []Dict{}
	for _, edge := range edges {
		from, to := float64(edge), float64(edge+size)
		bucket := Dict{"t": edge, "end": min(to, now), "build": nil, "emu": nil}
		if within(build, from, to) {
			average := averageStretch(buildStretches, from, to)
			// time in this bucket with a slot free although sessions were queued for one
			var wasted []float64
			for i, seen := range build {
				if i > 0 && from <= seen.t && seen.t < to && seen.idle && seen.queued && seen.t-build[i-1].t <= dashGapSeconds {
					wasted = append(wasted, seen.t-build[i-1].t)
				}
			}
			average["free_while_queued_s"] = pySum(wasted)
			bucket["build"] = average
		}
		units := 0
		for _, serial := range serials {
			if within(emulators[serial], from, to) {
				units++
			}
		}
		if units > 0 {
			average := averageStretch(emuStretches, from, to)
			average["units"] = units
			bucket["emu"] = average
		}
		buckets = append(buckets, bucket)
	}
	result["buckets"], result["bucket_s"] = buckets, size
	return result
}

var waitKinds = []string{"build", "lane", "emu", "wt"}

func resourceKind(key string) string {
	switch {
	case key == BuildSlot:
		return "build"
	case key == LaneSlot:
		return "lane"
	case isSerial(key):
		return "emu"
	}
	return "wt"
}

// wait is one stay in a line.
type wait struct {
	kind, key, session string
	ticket             any
	queued             float64
	end                float64
	ended              bool // end is set
	outcome            string
	now                float64 // for one still waiting
}

func (w wait) seconds() any {
	switch {
	case w.outcome == "waiting":
		return w.now - w.queued
	case w.ended:
		return w.end - w.queued
	}
	return nil
}

// latest is when the wait ended, or began if no end was logged.
func (w wait) latest() float64 {
	if w.ended && w.end != 0 {
		return w.end
	}
	return w.queued
}

func (w wait) view() Dict {
	view := Dict{"kind": w.kind, "key": w.key, "session": w.session, "ticket": w.ticket, "queued": w.queued,
		"end": nil, "outcome": w.outcome, "wait_s": w.seconds()}
	if w.ended {
		view["end"] = w.end
	}
	return view
}

// waitHistory is the queue waits in the event log: each `queued` is closed by the next
// grant, leave or expiry for that resource and session.
func waitHistory(b *Board, events []record) Dict {
	now, cutoff := b.now, b.now-dashHistorySeconds
	waitingTickets := map[any]bool{}
	for _, key := range b.queues.order() {
		for _, entry := range b.current(key) {
			if ticket, ok := entry["ticket"].(string); ok {
				waitingTickets[ticket] = true
			} else if entry["ticket"] == nil {
				waitingTickets[nil] = true
			}
		}
	}
	type pair struct{ key, session string }
	open, order := map[pair]wait{}, []pair{}
	closeWait := func(p pair) wait {
		w := open[p]
		delete(open, p)
		for i, other := range order {
			if other == p {
				order = append(order[:i:i], order[i+1:]...)
				break
			}
		}
		return w
	}
	outcomes := map[string]string{"granted-from-queue": "granted", "left-queue": "left", "queue-expired": "expired"}
	var ended []wait
	for _, r := range events {
		event := r.d
		name, _ := event["event"].(string)
		// `bumped` moves a session down the line; it is still waiting
		if _, closes := outcomes[name]; name != "queued" && !closes {
			continue
		}
		t, timed := eventTime(event)
		key, keyed := event["worktree"].(string)
		session, named := event["session"].(string)
		if !timed || !keyed || !named {
			continue
		}
		p := pair{key, session}
		_, waiting := open[p]
		switch {
		case name == "queued":
			if waiting { // the earlier place went without a log line (heartbeat lapsed or session died)
				dropped := closeWait(p)
				dropped.outcome = "dropped"
				ended = append(ended, dropped)
			}
			open[p] = wait{kind: resourceKind(key), key: key, session: session, ticket: event["ticket"], queued: t}
			order = append(order, p)
		case waiting:
			closed := closeWait(p)
			closed.end, closed.ended, closed.outcome = t, true, outcomes[name]
			ended = append(ended, closed)
		}
	}
	var waiting []wait
	for _, p := range order {
		w := open[p]
		ticket, text := w.ticket.(string)
		if (text && waitingTickets[ticket]) || (w.ticket == nil && waitingTickets[nil]) {
			w.outcome, w.now = "waiting", now
			waiting = append(waiting, w)
		} else {
			w.outcome = "dropped"
			ended = append(ended, w)
		}
	}
	recent := ended[:0:0]
	for _, w := range ended {
		if w.latest() >= cutoff {
			recent = append(recent, w)
		}
	}
	ended = recent

	summary := Dict{}
	for _, kind := range waitKinds {
		var granted, still []float64
		counts := map[string]int{}
		for _, w := range ended {
			if w.kind != kind {
				continue
			}
			counts[w.outcome]++
			if w.outcome == "granted" {
				granted = append(granted, w.end-w.queued)
			}
		}
		for _, w := range waiting {
			if w.kind == kind {
				still = append(still, now-w.queued)
			}
		}
		summary[kind] = Dict{
			"granted": len(granted), "avg_s": averageOrNull(granted),
			"left": counts["left"], "expired": counts["expired"], "dropped": counts["dropped"],
			"waiting": len(still), "waiting_avg_s": averageOrNull(still),
		}
	}
	// Still waiting first, then the most recently ended.
	all := append([]wait{}, waiting...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].queued < all[j].queued })
	byEnd := append([]wait{}, ended...)
	sort.SliceStable(byEnd, func(i, j int) bool { return byEnd[i].latest() > byEnd[j].latest() })
	all = append(all, byEnd...)
	if len(all) > 60 {
		all = all[:60]
	}
	waits := make([]Dict, len(all))
	for i, w := range all {
		waits[i] = w.view()
	}
	result := Dict{"now": now, "bucket_s": nil, "buckets": []Dict{}, "summary": summary, "waits": waits}
	if len(ended)+len(waiting) == 0 {
		return result
	}
	first := math.Inf(1)
	for _, w := range append(append([]wait{}, ended...), waiting...) {
		first = min(first, w.queued)
	}
	size, edges := bucketEdges(first, now)
	buckets := []Dict{}
	for _, edge := range edges {
		from, to := float64(edge), float64(edge+size)
		bucket := Dict{"t": edge, "end": min(to, now)}
		for _, kind := range waitKinds {
			var mine []float64
			for _, w := range ended {
				if w.outcome == "granted" && w.kind == kind && from <= w.end && w.end < to {
					mine = append(mine, w.end-w.queued)
				}
			}
			bucket[kind] = nil
			if len(mine) > 0 {
				bucket[kind] = Dict{"avg_s": pySum(mine) / float64(len(mine)), "n": len(mine)}
			}
		}
		buckets = append(buckets, bucket)
	}
	result["buckets"], result["bucket_s"] = buckets, size
	return result
}

func averageOrNull(values []float64) any {
	if len(values) == 0 {
		return nil
	}
	return pySum(values) / float64(len(values))
}
