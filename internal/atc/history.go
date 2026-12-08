package atc

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

// A History is what ATC's logs say happened lately, for the watch TUI's ATC tab: the
// event log's tail, how long sessions waited in line, what the tuner decided about the
// build limit, and each emulator's restarts and memory. It is worked out by the functions
// behind the web dashboard's charts (dashboard_history.go).
//
// It is apart from Snapshot because it is slow to read (megabytes of logs) and changes
// slowly: a viewer asks for it now and then, and the read takes no lock, so no session's
// hook ever waits on it. Like Snapshot it writes and logs nothing.

const (
	historyEventCount = 1000 // events kept for a viewer to search
	historyLimitCount = 10
	// A probe is taken every dashMemorySeconds; three missed means nothing is recording.
	memoryStaleSeconds = 3 * dashMemorySeconds
	// The tuner samples once a minute; the page calls its last sample old after this long too.
	tuneStaleSeconds = 180
)

// routineEvents are logged on most tool calls, or beside a line that says the same
// (`queued` follows a `deny`): a reader looking for decisions does not want them.
var routineEvents = map[string]bool{"acquire": true, "lane-build": true, "queued": true}

// Event is one line of the event log.
type Event struct {
	Time     float64 // 0 when the line's stamp cannot be read
	Name     string
	Resource string // the worktree, emulator or slot it is about
	Session  string
	Detail   string // its other fields, as logged: holder=s1 · what=Edit
	Routine  bool   // high-volume noise, shown only when searched for
	Line     string // the whole line as logged, which is what a search reads
}

func eventOf(r record) Event {
	event := Event{Name: str(r.d, "event"), Resource: str(r.d, "worktree"), Session: str(r.d, "session"),
		Line: string(bytes.TrimSpace(r.raw))}
	event.Time, _ = eventTime(r.d)
	// Every refused build logs one while the disk is short; disk-critical already says so.
	event.Routine = routineEvents[event.Name] || (event.Name == "deny-build" && event.Resource == "disk")
	var rest []string
	for _, key := range objectKeys(r.raw) {
		switch key {
		case "t", "event", "worktree", "session":
			continue
		}
		value, text := r.d[key].(string)
		if !text {
			value = string(encode(r.d[key], false))
		}
		rest = append(rest, key+"="+value)
	}
	event.Detail = strings.Join(rest, " · ")
	return event
}

// Matches reports whether the line as logged contains needle, whatever its case. An
// empty needle matches every event.
func (ev Event) Matches(needle string) bool {
	return strings.Contains(strings.ToLower(ev.Line), strings.ToLower(strings.TrimSpace(needle)))
}

// LimitDecision is one thing decided about the build limit.
type LimitDecision struct {
	Time    float64 // when; for a limit held over several windows, the latest
	Since   float64 // held: the first of those windows
	Windows int     // held: how many
	Action  string  // "raised" (the tuner), "set" (by hand) or "held"
	Limit   int     // the limit after it
	Why     string
}

// Restart is one restart of an emulator.
type Restart struct {
	At          float64 // when it ended, or began if no end was logged
	Outcome     string  // "recycled", "failed", "running", or "unknown" when no result was logged
	Why         string  // as logged: "requested", "automatic sweep"; "" when not logged
	BeforeMB    float64 // its size before; 0 when not measured
	AfterMB     float64 // the first measurement after it came back; 0 when there is none
	BootSeconds float64
}

// MemoryPoint is one measurement of an emulator's host memory.
type MemoryPoint struct{ T, MB float64 }

// EmulatorHistory is one emulator's restarts and memory.
type EmulatorHistory struct {
	Serial   string
	AVD      string
	Restart  *Restart      // the latest; nil when the log has none
	Restarts int           // how many the log has
	Memory   []MemoryPoint // oldest first
}

// History is the logs, resolved for display.
type History struct {
	Now    float64
	Window float64 // seconds the waits and the memory cover

	Events []Event // the latest, newest first

	Waits []WaitTotals // one per kind of resource

	Limits   []LimitDecision // newest first
	Tuning   string          // why the limit stands where it does, by the tuner's latest sample; "" with no samples
	TunedAt  float64         // that sample's time
	TuneOld  bool            // the sample is old enough that the tuner is probably not running
	MaxLimit int

	Emulators   []EmulatorHistory // by serial
	MemoryFrom  float64           // the first and last memory measurement; 0 when there is none:
	MemoryTo    float64           // only a running web dashboard takes them
	MemoryOld   bool              // nothing is taking them now
	MemoryEvery float64           // seconds between two of them
	ThresholdMB float64           // the size at which an emulator is due a restart

	Problems []string // parts that could not be worked out, each with why
}

// History reads the logs. A part that cannot be worked out is named in Problems and
// left empty; the rest is still returned.
func (e *Env) History() History {
	quiet := *e
	quiet.Quiet = true
	h := History{Now: quiet.Now(), Window: dashHistorySeconds, MemoryEvery: dashMemorySeconds, MaxLimit: quiet.Tuner.MaxLimit, ThresholdMB: quiet.Recycle.FootprintMB}
	part := func(what string, work func()) { attemptPart(&h.Problems, what, work) }
	var events []record
	var samples []Dict
	var b *Board
	part("the logs", func() {
		// Not locked, as the dashboard's is not: only who is in line now is read from it.
		b = quiet.newBoard()
		h.Now = b.now
		events = quiet.eventTail()
		for _, sample := range sampleRecords(quiet.samplesPath()) {
			if t, _ := number(sample.d["t"]); t >= b.now-dashHistorySeconds {
				samples = append(samples, sample.d)
			}
		}
	})
	if b == nil {
		return h
	}
	part("events", func() {
		for _, r := range newest(events, historyEventCount) {
			h.Events = append(h.Events, eventOf(r))
		}
	})
	part("waits", func() {
		ended, waiting := waitsIn(b, events)
		for _, kind := range waitKinds {
			h.Waits = append(h.Waits, totalWaits(kind, ended, waiting, b.now))
		}
	})
	part("the build limit", func() { limitHistory(&quiet, events, b.now, &h) })
	part("emulators", func() { emulatorHistory(&quiet, events, samples, b.now, &h) })
	return h
}

// attemptPart runs one part of the history that the rest can do without: a log line
// that is not what its writer writes must not cost the viewer the other parts.
func attemptPart(problems *[]string, what string, work func()) {
	defer func() {
		if r := recover(); r != nil {
			*problems = append(*problems, fmt.Sprintf("%s: %v", what, panicError(r)))
		}
	}()
	work()
}

// limitHistory fills in what was decided about the build limit: the changes the event
// log records, and, since a limit that is held logs nothing, the holds the tuner's rule
// arrives at when replayed over its own samples.
func limitHistory(e *Env, events []record, now float64, h *History) {
	var decisions []LimitDecision
	for _, r := range events {
		if r.d["event"] != "limit" {
			continue
		}
		t, timed := eventTime(r.d)
		limit, ok := pyInt(r.d["value"])
		if !timed || !ok {
			continue
		}
		decision := LimitDecision{Time: t, Action: "set", Limit: limit, Why: "by hand"}
		if why := str(r.d, "why"); why != "" { // only the tuner gives a reason
			decision.Action, decision.Why = "raised", why
		}
		decisions = append(decisions, decision)
	}
	tune := tuneHistory(e, dashHistorySeconds-1)
	if end, dated := tuneEnd(e, tune, now); dated {
		var rule tuneRule
		for i, sample := range tune {
			builds, built := number(sample.at["builds"])
			limit, limited := number(sample.at["limit"])
			queued, lined := number(sample.at["queued"])
			idle, measured := number(sample.at["idle"])
			if !built || !limited || !lined || !measured {
				rule = tuneRule{}
				continue
			}
			ago, _ := number(sample.at["ago"])
			at := end - ago
			verdict, mean := rule.sample(e, int(builds), int(limit), int(queued), idle)
			why := ""
			switch {
			case verdict == tuneSlack && queued == 0:
				why = fmt.Sprintf("nobody is waiting for a build slot (%d of %d running)", int(builds), int(limit))
			case verdict == tuneSlack:
				why = fmt.Sprintf("%d waiting, but %d builds running is not exactly the limit of %d", int(queued), int(builds), int(limit))
			case verdict == tuneCounting:
				why = fmt.Sprintf("at the limit with %d waiting for %d of the %d samples it takes to decide", int(queued), len(rule.window), e.Tuner.Window)
			case verdict == tuneRaise:
				why = fmt.Sprintf("at the limit with %d waiting and CPU %.0f%% idle: raising it", int(queued), mean)
			case mean > e.Tuner.IdleToRaise:
				why = fmt.Sprintf("at the limit with %d waiting and CPU %.0f%% idle, but %d is the most it may be", int(queued), mean, int(limit))
			default:
				why = fmt.Sprintf("at the limit with %d waiting, CPU only %.0f%% idle (it takes over %.0f%%)", int(queued), mean, e.Tuner.IdleToRaise)
			}
			if verdict == tuneHold { // a raise is in the event log, where it really happened
				decisions = append(decisions, LimitDecision{Time: at, Since: at, Windows: 1, Action: "held", Limit: int(limit), Why: why})
			}
			if i == len(tune)-1 {
				h.Tuning, h.TunedAt, h.TuneOld = why, at, now-at > tuneStaleSeconds
			}
		}
	}
	sort.SliceStable(decisions, func(i, j int) bool { return decisions[i].Time < decisions[j].Time })
	// The tuner holds again every window while nothing changes: one line for the run.
	var merged []LimitDecision
	for _, decision := range decisions {
		if last := len(merged) - 1; last >= 0 && decision.Action == "held" && merged[last].Action == "held" && merged[last].Limit == decision.Limit {
			merged[last].Time, merged[last].Why = decision.Time, decision.Why
			merged[last].Windows++
			continue
		}
		merged = append(merged, decision)
	}
	for i := len(merged) - 1; i >= 0 && len(h.Limits) < historyLimitCount; i-- {
		h.Limits = append(h.Limits, merged[i])
	}
}

// emulatorHistory fills in each emulator's latest restart and its memory measurements.
func emulatorHistory(e *Env, events []record, samples []Dict, now float64, h *History) {
	byserial := map[string]*EmulatorHistory{}
	of := func(serial string) *EmulatorHistory {
		if byserial[serial] == nil {
			byserial[serial] = &EmulatorHistory{Serial: serial}
		}
		return byserial[serial]
	}
	restarts, _ := restartHistory(e, events, samples, now)
	for _, row := range restarts { // newest first
		serial, _ := row["serial"].(string)
		emulator := of(serial)
		if emulator.Restarts++; emulator.Restart != nil {
			continue
		}
		restart := &Restart{Outcome: str(row, "outcome"), Why: str(row, "why")}
		if restart.At, _ = number(row["end"]); restart.At == 0 {
			restart.At, _ = number(row["start"])
		}
		restart.BeforeMB, _ = number(row["before_mb"])
		restart.AfterMB, _ = number(row["after_mb"])
		restart.BootSeconds, _ = number(row["boot_seconds"])
		emulator.Restart, emulator.AVD = restart, str(row, "avd")
	}
	memory := memoryHistory(e, samples)
	times := memory["t"].([]any)
	for serial, series := range memory["series"].(map[string][]any) {
		emulator := of(serial)
		for i, size := range series {
			if mb, measured := number(size); measured {
				t, _ := number(times[i])
				emulator.Memory = append(emulator.Memory, MemoryPoint{T: t, MB: mb})
			}
		}
	}
	if len(times) > 0 {
		h.MemoryFrom, _ = number(times[0])
		h.MemoryTo, _ = number(times[len(times)-1])
		h.MemoryOld = now-h.MemoryTo > memoryStaleSeconds
	}
	for _, emulator := range byserial {
		h.Emulators = append(h.Emulators, *emulator)
	}
	sort.Slice(h.Emulators, func(i, j int) bool { return h.Emulators[i].Serial < h.Emulators[j].Serial })
}
