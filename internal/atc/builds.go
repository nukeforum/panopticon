package atc

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// Build times. The service looks at the running builds every builds.watch_seconds and,
// when one has gone, logs how long it ran (`build-finished`). `panopticon atc builds`
// sums those up, next to what the tuner's samples say about slots standing empty.

// watchedBuild is a build the service has seen running.
type watchedBuild struct {
	Dir     string  `json:"dir"`
	Tasks   string  `json:"tasks"`
	Tool    string  `json:"tool,omitempty"` // the program of an Xcode build; "" for Gradle
	Started float64 `json:"started"`        // from the process's own elapsed time when first seen
	Seen    float64 `json:"seen"`           // when it was last seen running
	// Peers and Sightings give the mean number of builds running while this one ran.
	Peers     int `json:"peers"`
	Sightings int `json:"sightings"`
}

// maxTasks bounds the command line kept with a build.
const maxTasks = 200

// firstRunes is text cut to at most n characters.
func firstRunes(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n])
	}
	return text
}

func (e *Env) watchedPath() string { return e.path("builds-running.json") }

// loadWatched is the builds seen running at the last look, by process id.
func (e *Env) loadWatched() map[string]*watchedBuild {
	watched := map[string]*watchedBuild{}
	if !readJSON(e.watchedPath(), &watched) || watched == nil {
		return map[string]*watchedBuild{}
	}
	return watched
}

// BuildWatch is one look: it notes the builds running and logs each one that has ended
// since the last look. A build's end is when it was last seen, so its time is short by
// up to one interval, and a build that starts and ends between two looks is not seen.
//
// It also tells the board which builds it saw (sawBuilding), and which simulators they use.
func (e *Env) BuildWatch() error {
	began := e.Now()
	builds, err := e.runningBuilds(4 * time.Second)
	if errors.As(err, &slowError{}) {
		// A machine too busy to list its processes: the next look catches up, and the
		// tuner already reports this once a minute.
		return nil
	}
	if err != nil {
		return err
	}
	if err := e.sawBuilding(builds, began); err != nil {
		return err
	}
	now, watched := e.Now(), e.loadWatched()
	finish := func(pid string) error {
		was := watched[pid]
		delete(watched, pid)
		fields := []field{F("dir", was.Dir), F("seconds", int(math.Round(was.Seen-was.Started))),
			F("with", round1(float64(was.Peers)/float64(was.Sightings))), F("tasks", was.Tasks)}
		if was.Tool != "" {
			fields = append(fields, F("tool", was.Tool))
		}
		return e.logEvent("build-finished", fields...)
	}
	running := map[string]bool{}
	for _, b := range builds {
		running[b.pid] = true
		if was, known := watched[b.pid]; known && was.Dir != b.dir { // the process id has come round again
			if err := finish(b.pid); err != nil {
				return err
			}
		}
		if watched[b.pid] == nil {
			elapsed, err := parseElapsed(b.elapsed)
			if err != nil {
				return err
			}
			watched[b.pid] = &watchedBuild{Dir: b.dir, Tasks: firstRunes(b.tasks, maxTasks), Tool: b.tool, Started: now - elapsed}
		}
		seen := watched[b.pid]
		seen.Seen, seen.Peers, seen.Sightings = now, seen.Peers+len(builds), seen.Sightings+1
	}
	var ended []string
	for pid := range watched {
		if !running[pid] {
			ended = append(ended, pid)
		}
	}
	sort.Slice(ended, func(i, j int) bool {
		return watched[ended[i]].Seen < watched[ended[j]].Seen || (watched[ended[i]].Seen == watched[ended[j]].Seen && ended[i] < ended[j])
	})
	for _, pid := range ended {
		if err := finish(pid); err != nil {
			return err
		}
	}
	return writeFile(e.watchedPath(), encode(watched, true))
}

// sawBuilding marks the slots held for builds as seen running at a look begun at began.
// The hook marks them too, but only when it is called while they run: a build of a few
// seconds would else hold its slot as one that has yet to start (grant_pending_seconds).
// A slot given since the look began is left: what ran there then was an earlier build.
func (e *Env) sawBuilding(builds []build, began float64) error {
	if len(builds) == 0 {
		return nil
	}
	running := map[string]bool{}
	for _, b := range builds {
		running[b.dir] = true
	}
	return e.locked(func() error {
		if used := buildSimulators(builds); len(used) > 0 {
			if err := e.usedSimulators(began, used...); err != nil {
				return err
			}
		}
		grants, marked := e.loadGrants(), false
		for _, grant := range grants {
			if running[str(grant, "dir")] && num(grant, "t") <= began {
				grant["seen"], marked = began, true
			}
		}
		if !marked {
			return nil
		}
		return e.saveGrants(grants)
	})
}

// finishedBuild is one `build-finished` event.
type finishedBuild struct {
	dir, tasks string
	tool       string // "" for Gradle
	seconds    float64
	with       float64
}

// finishedBuilds is the builds logged as ended in the last window seconds, oldest first.
func (e *Env) finishedBuilds(window float64) []finishedBuild {
	var finished []finishedBuild
	for _, r := range e.eventTail() {
		if r.d["event"] != "build-finished" {
			continue
		}
		at, ok := eventTime(r.d)
		seconds, timed := r.d["seconds"].(float64)
		if !ok || !timed || at < e.Now()-window {
			continue
		}
		b := finishedBuild{seconds: seconds}
		b.dir, _ = r.d["dir"].(string)
		b.tasks, _ = r.d["tasks"].(string)
		b.with, _ = r.d["with"].(float64)
		b.tool, _ = r.d["tool"].(string)
		finished = append(finished, b)
	}
	return finished
}

func sortedTools(by map[string][]float64) []string {
	tools := make([]string, 0, len(by))
	for tool := range by {
		tools = append(tools, tool)
	}
	sort.Strings(tools)
	return tools
}

// span is a length of time for a report: 45s, 4m10s, 1h02m.
func span(seconds float64) string {
	whole := int(math.Round(seconds))
	switch {
	case whole < 60:
		return fmt.Sprintf("%ds", whole)
	case whole < 3600:
		return fmt.Sprintf("%dm%02ds", whole/60, whole%60)
	}
	return fmt.Sprintf("%dh%02dm", whole/3600, whole%3600/60)
}

// nearestRank is the value at the given share of the way up sorted, which is not empty.
func nearestRank(sorted []float64, share float64) float64 {
	return sorted[max(0, int(math.Ceil(share*float64(len(sorted))))-1)]
}

// slotUse is what the tuner's samples say about the build slots over a window.
type slotUse struct {
	waiting, empty      int     // samples with builds in line; those of them with a slot not building
	full, slack         int     // samples with every slot building; with fewer
	idleFull, idleSlack float64 // mean CPU idle % over each
}

// slotUseOver reads the tuner's samples from the last window seconds.
func slotUseOver(e *Env, window float64) slotUse {
	var use slotUse
	for _, sample := range tuneHistory(e, int(window)) {
		builds, a := number(sample.at["builds"])
		limit, b := number(sample.at["limit"])
		queued, c := number(sample.at["queued"])
		idle, d := sample.at["idle"].(float64)
		if !a || !b || !c || !d {
			continue
		}
		if queued > 0 {
			use.waiting++
			if builds < limit {
				use.empty++
			}
		}
		if builds >= limit {
			use.full++
			use.idleFull += idle
		} else {
			use.slack++
			use.idleSlack += idle
		}
	}
	if use.full > 0 {
		use.idleFull /= float64(use.full)
	}
	if use.slack > 0 {
		use.idleSlack /= float64(use.slack)
	}
	return use
}

// BuildReport prints how long the builds of the last hours took, split by how many ran
// at once, and how the slots and the CPU were used meanwhile.
func (e *Env) BuildReport(out io.Writer, hours float64) error {
	window := hours * 3600
	finished := e.finishedBuilds(window)
	label := strings.TrimSuffix(fmt.Sprintf("%.1f", hours), ".0") + "h"
	if len(finished) == 0 {
		fmt.Fprintf(out, "no build is recorded as finished in the last %s\n", label)
	} else {
		var times []float64
		total, longest := 0.0, finished[0]
		at := map[int][]float64{}
		for _, b := range finished {
			times, total = append(times, b.seconds), total+b.seconds
			if b.seconds > longest.seconds {
				longest = b
			}
			peers := max(1, int(math.Round(b.with)))
			at[peers] = append(at[peers], b.seconds)
		}
		sort.Float64s(times)
		fmt.Fprintf(out, "builds finished in the last %s: %d (%.1f an hour), %s of building in all\n",
			label, len(times), float64(len(times))/hours, span(total))
		fmt.Fprintf(out, "  average %s, median %s, 9 in 10 under %s\n",
			span(total/float64(len(times))), span(nearestRank(times, 0.5)), span(nearestRank(times, 0.9)))
		fmt.Fprintf(out, "  longest %s: %s %s\n", span(longest.seconds), longest.dir, longest.tasks)
		fmt.Fprintln(out, "  by how many builds ran at once:")
		var counts []int
		for peers := range at {
			counts = append(counts, peers)
		}
		sort.Ints(counts)
		for _, peers := range counts {
			sum := 0.0
			for _, seconds := range at[peers] {
				sum += seconds
			}
			sorted := append([]float64(nil), at[peers]...)
			sort.Float64s(sorted)
			fmt.Fprintf(out, "    %d at once: %d build(s), average %s, median %s\n",
				peers, len(sorted), span(sum/float64(len(sorted))), span(nearestRank(sorted, 0.5)))
		}
		// By what built, once more than Gradle has: the two take very different times.
		by := map[string][]float64{}
		for _, b := range finished {
			tool := b.tool
			if tool == "" {
				tool = "gradle"
			}
			by[tool] = append(by[tool], b.seconds)
		}
		if len(by) > 1 {
			fmt.Fprintln(out, "  by what built:")
			for _, tool := range sortedTools(by) {
				sorted := append([]float64(nil), by[tool]...)
				sort.Float64s(sorted)
				sum := 0.0
				for _, seconds := range sorted {
					sum += seconds
				}
				fmt.Fprintf(out, "    %s: %d build(s), average %s, median %s\n",
					tool, len(sorted), span(sum/float64(len(sorted))), span(nearestRank(sorted, 0.5)))
			}
		}
	}
	use := slotUseOver(e, window)
	if use.full+use.slack == 0 {
		fmt.Fprintln(out, "slots: the tuner has no samples from that time")
		return nil
	}
	fmt.Fprintf(out, "slots, from the tuner's %d samples (one a minute):\n", use.full+use.slack)
	if use.waiting == 0 {
		fmt.Fprintln(out, "  no build was waiting in any of them")
	} else {
		fmt.Fprintf(out, "  builds were waiting in %d; a slot was not building in %d of those (%.0f%%)\n",
			use.waiting, use.empty, 100*float64(use.empty)/float64(use.waiting))
	}
	if use.full > 0 {
		fmt.Fprintf(out, "  CPU idle averaged %.0f%% with every slot building (%d samples)\n", use.idleFull, use.full)
	}
	if use.slack > 0 {
		fmt.Fprintf(out, "  CPU idle averaged %.0f%% with fewer (%d samples)\n", use.idleSlack, use.slack)
	}
	return nil
}
