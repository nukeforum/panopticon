package atc

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The services: what the original ran as separate daemons (the build-limit tuner and the
// emulator recycler), plus the disk monitor, in one long-lived process meant for launchd.

// Serve runs the services until the process is stopped. Each line it prints is stamped;
// the lines for a limit change, an error and a disk state change keep the words the
// original printed (LIMIT, TUNER error, RECYCLER error), which watchers look for.
func (e *Env) Serve(out io.Writer) error {
	var mu sync.Mutex
	say := lineWriter(func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(out, e.stamp("2006-01-02 15:04:05"), line)
	})
	started := "ATC services started: tuner, emulator recycler, disk monitor, merged-worktree clean-up, continuous reclaim"
	if len(e.Devices.Roster) > 0 {
		started += fmt.Sprintf(", emulator roster (%d)", len(e.Devices.Roster))
	}
	if e.Devices.MaxEmulators > 0 {
		started += fmt.Sprintf(", emulator limit (%d)", e.Devices.MaxEmulators)
	}
	if e.Devices.IdleSeconds > 0 {
		started += fmt.Sprintf(", idle emulators shut down (after %s)", minutes(e.Devices.IdleSeconds))
	}
	if len(e.Pressure.Probes) > 0 {
		started += fmt.Sprintf(", pressure monitor (%d)", len(e.Pressure.Probes))
	}
	fmt.Fprintln(say, started)
	every := func(seconds float64, name string, step func() error) {
		for {
			if err := guarded(step); err != nil {
				fmt.Fprintf(say, "%s error: %v\n", name, err)
			}
			e.Sleep(seconds)
		}
	}
	tuner := &Tuner{e: e}
	go every(55, "TUNER", func() error { return tuner.Step(say) })
	go every(e.Recycle.SweepSeconds, "RECYCLER", func() error { return e.RecycleSweep(say, false) })
	if e.Builds.WatchSeconds > 0 {
		go every(e.Builds.WatchSeconds, "BUILDS", e.BuildWatch)
		go every(e.Builds.WatchSeconds, "SCRIPTS", e.ScriptWatch)
	}
	if len(e.Devices.Roster) > 0 {
		go every(rosterSweepSeconds, "ROSTER", func() error { return e.RosterSweep(say) })
	}
	if e.Devices.MaxEmulators > 0 || e.Devices.IdleSeconds > 0 {
		go every(rosterSweepSeconds, "EMULATORS", func() error { return e.RetireSweep(say) })
	}
	if len(e.Pressure.Probes) > 0 {
		go every(e.Pressure.Seconds, "PRESSURE", func() error { return e.PressureSweep(say) })
	}
	if e.Disk.CleanupMerged && e.Disk.MergedSeconds > 0 {
		go every(e.Disk.MergedSeconds, "CLEANUP", func() error { return e.MergedSweep(say) })
	}
	if e.Disk.Reclaim.Seconds > 0 {
		go every(e.Disk.Reclaim.Seconds, "RECLAIM", func() error { return e.ReclaimSweep(say) })
	}
	if e.Disk.LedgerSeconds > 0 {
		go every(1800, "LEDGER", func() error { return e.LedgerStep(say) })
	}
	every(e.Disk.CheckSeconds, "DISK", func() error { return e.DiskCheck(say) })
	return nil
}

// guarded runs step, turning a panic into an error: one bad pass must not end the service.
func guarded(step func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if f, ok := r.(failure); ok {
				err = f.err
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	return step()
}

// lineWriter passes each complete line written to it to emit.
type lineWriter func(line string)

func (w lineWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			w(line)
		}
	}
	return len(p), nil
}

// Tuner right-sizes the build limit. It samples once a minute; when the machine has
// spent a full window at the limit with builds waiting and CPU to spare, it raises the
// limit by one. Up only, one step per window, capped, and not while the machine is
// under pressure (pressure.go, which is what lowers the limit).
type Tuner struct {
	e       *Env
	rule    tuneRule
	settled bool
}

// tuneVerdict is what one more sample means for the build limit.
type tuneVerdict int

const (
	tuneSlack    tuneVerdict = iota // not at the limit with builds waiting: nothing to decide
	tuneCounting                    // at the limit with builds waiting, the window not yet full
	tuneRaise                       // a full window with CPU to spare
	tuneHold                        // a full window, but the CPU is busy or the limit is at its maximum
)

// tuneRule is the tuner's rule apart from what it does about it, so the history can
// replay it over tune.log and say why the limit was held (history.go).
type tuneRule struct{ window []float64 }

// sample takes one sample; mean is the CPU idle over a window that has just filled.
func (r *tuneRule) sample(e *Env, builds, limit, queued int, idle float64) (verdict tuneVerdict, mean float64) {
	if builds != limit || queued == 0 {
		r.window = nil
		return tuneSlack, 0
	}
	if r.window = append(r.window, idle); len(r.window) < e.Tuner.Window {
		return tuneCounting, 0
	}
	for _, v := range r.window {
		mean += v / float64(len(r.window))
	}
	r.window = nil
	if mean > e.Tuner.IdleToRaise && limit < e.Tuner.MaxLimit {
		return tuneRaise, mean
	}
	return tuneHold, mean
}

// cpuIdle is the CPU idle % over five seconds (iostat's second sample; the first is since boot).
func (e *Env) cpuIdle() (float64, error) {
	out, err := e.Run(30*time.Second, "iostat", "-n", "0", "-w", "5", "-c", "2")
	if err != nil {
		return 0, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 3 {
		return 0, fmt.Errorf("iostat printed %q", out)
	}
	return strconv.ParseFloat(fields[2], 64)
}

// load1 is the one-minute load average; 0 when it cannot be read.
func (e *Env) load1() float64 {
	out, _ := e.Run(5*time.Second, "sysctl", "-n", "vm.loadavg")
	fields := strings.Fields(strings.Trim(strings.TrimSpace(out), "{}"))
	if len(fields) == 0 {
		return 0
	}
	load, _ := strconv.ParseFloat(fields[0], 64)
	return load
}

// Step takes one sample, records it in the tuner's log and raises the limit if a full
// window calls for it.
func (t *Tuner) Step(out io.Writer) error {
	e := t.e
	builds, err := e.runningBuilds(4 * time.Second)
	if err != nil {
		return err
	}
	limit, queued := e.buildLimit(), len(e.loadQueues().get(BuildSlot))
	idle, err := e.cpuIdle()
	if err != nil {
		return err
	}
	load := e.load1()
	sample := []field{F("t", e.stamp("15:04:05")), F("builds", len(builds)), F("limit", limit), F("queued", queued),
		F("idle", idle), F("load1", round1(load))}
	if err := appendLine(e.tunePath(), pyObject(sample)); err != nil {
		return err
	}
	switch verdict, mean := t.rule.sample(e, len(builds), limit, queued, idle); verdict {
	case tuneRaise:
		// Under pressure, and until it has been calm for a while, the limit is not raised.
		if hold := e.pressureHold(); hold != "" {
			if !t.settled {
				fmt.Fprintf(out, "LIMIT holding at %d: %s\n", limit, hold)
				t.settled = true
			}
			break
		}
		if err := e.setBuildLimit(limit + 1); err != nil {
			return err
		}
		if err := e.logEvent("limit", F("value", limit+1), F("why", fmt.Sprintf("idle %.0f%% at cap with %d queued", mean, queued))); err != nil {
			return err
		}
		fmt.Fprintf(out, "LIMIT raised %d -> %d: %d min at the cap with %d build(s) queued and CPU %.0f%% idle (load %.0f)\n",
			limit, limit+1, e.Tuner.Window, queued, mean, load)
		t.settled = false
	case tuneHold:
		if !t.settled {
			fmt.Fprintf(out, "LIMIT holding at %d: at the cap with %d queued, CPU only %.0f%% idle (load %.0f)\n", limit, queued, mean, load)
			t.settled = true
		}
	}
	return nil
}

func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}
