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
	fmt.Fprintln(say, "ATC services started: tuner, emulator recycler, disk monitor, merged-worktree clean-up")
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
	if e.Disk.CleanupMerged && e.Disk.MergedSeconds > 0 {
		go every(e.Disk.MergedSeconds, "CLEANUP", func() error { return e.MergedSweep(say) })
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
// limit by one. Up only, one step per window, capped.
type Tuner struct {
	e       *Env
	window  []float64
	settled bool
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
	if len(builds) != limit || queued == 0 {
		t.window = nil
		return nil
	}
	if t.window = append(t.window, idle); len(t.window) < e.Tuner.Window {
		return nil
	}
	mean := 0.0
	for _, v := range t.window {
		mean += v / float64(len(t.window))
	}
	t.window = nil
	switch {
	case mean > e.Tuner.IdleToRaise && limit < e.Tuner.MaxLimit:
		if err := e.setBuildLimit(limit + 1); err != nil {
			return err
		}
		if err := e.logEvent("limit", F("value", limit+1), F("why", fmt.Sprintf("idle %.0f%% at cap with %d queued", mean, queued))); err != nil {
			return err
		}
		fmt.Fprintf(out, "LIMIT raised %d -> %d: %d min at the cap with %d build(s) queued and CPU %.0f%% idle (load %.0f)\n",
			limit, limit+1, e.Tuner.Window, queued, mean, load)
		t.settled = false
	case !t.settled:
		fmt.Fprintf(out, "LIMIT holding at %d: at the cap with %d queued, CPU only %.0f%% idle (load %.0f)\n", limit, queued, mean, load)
		t.settled = true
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
