package atc

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Disk space. A machine running many builds fills its disk, and a build that runs out
// of space fails in ways that look like anything but that. Under the critical threshold
// the user is warned and no new build starts; builds resume once a clean-up has run and
// there is room again. That clean-up is never started by ATC: the user starts it, and is
// shown first what it would remove. What is removed unasked is the worktree of a pull
// request that has merged (merged.go) and what can be made again (reclaim.go).

const gigabyte = 1 << 30

// cleaning returns the PID of a clean-up now running, or 0.
func (e *Env) cleaning() int {
	pid, _ := e.cleanup()
	return pid
}

// cleanup returns the PID of a clean-up now running (or 0) and how far it has got: its
// step and the last line that step printed.
func (e *Env) cleanup() (pid int, progress string) {
	var marker Dict
	if !readJSON(e.cleanupPath(), &marker) {
		return 0, ""
	}
	if pid := int(num(marker, "pid")); pid > 0 && e.Alive(pid) {
		progress := "running for " + minutes(e.Now()-num(marker, "started"))
		if step := str(marker, "step"); step != "" {
			progress += ", on " + step
		}
		if last := str(marker, "last"); last != "" {
			progress += ": " + last
		}
		return pid, progress
	}
	return 0, ""
}

// progressSeconds is the least time between two writes of a clean-up's progress; its
// steps can print hundreds of lines a second.
const progressSeconds = 2

// progressWidth is how much of a step's last line is kept.
const progressWidth = 160

// disk is the space on the home volume and whether it holds builds back.
func (e *Env) disk() DiskView {
	free, total := e.DiskSpace(e.Home)
	view := DiskView{FreeBytes: free, TotalBytes: total, CriticalBytes: uint64(e.Disk.CriticalGB * gigabyte)}
	if view.CriticalBytes == 0 || total == 0 {
		return view // the check is off, or the disk could not be read: hold nothing back
	}
	pid, progress := e.cleanup()
	view.Critical, view.Cleaning, view.Progress = free < view.CriticalBytes, pid != 0, progress
	switch {
	case view.Cleaning:
		// Builds and a clean-up that is removing worktrees must not run into each other.
		view.Hold = "The disk clean-up is running; builds start again when it has finished."
	case view.Critical:
		view.Hold = fmt.Sprintf("Disk space is critically low: %.1f GB free, and builds need at least %.0f GB. "+
			"No build starts until the clean-up has run and there is room again.",
			float64(free)/gigabyte, e.Disk.CriticalGB)
	}
	return view
}

// diskDetail is disk with what only a viewer wants: the rate and the ledger. The hook
// asks disk on every build, and must not read two more files to do it.
func (e *Env) diskDetail() DiskView {
	view := e.disk()
	view.Trend = e.diskTrend(view)
	view.Ledger, view.LedgerAt = e.ledger()
	return view
}

// DiskReport prints the disk's state.
func (e *Env) DiskReport(out io.Writer) error {
	view := e.diskDetail()
	fmt.Fprintf(out, "disk: %.1f GB free of %.1f GB", float64(view.FreeBytes)/gigabyte, float64(view.TotalBytes)/gigabyte)
	if view.CriticalBytes > 0 {
		fmt.Fprintf(out, " (builds are held back under %.0f GB)", e.Disk.CriticalGB)
	}
	fmt.Fprintln(out)
	if view.Trend != "" {
		fmt.Fprintf(out, "Free space is %s.\n", view.Trend)
	}
	if view.Hold != "" {
		fmt.Fprintf(out, "BUILDS HELD: %s\n", view.Hold)
		if view.Cleaning {
			fmt.Fprintf(out, "Clean-up: %s\n", view.Progress)
		} else {
			fmt.Fprintf(out, "`%s cleanup` shows what the clean-up would remove; `%s cleanup --apply` removes it.\n", e.Command, e.Command)
		}
	}
	if len(view.Ledger) > 0 {
		fmt.Fprintf(out, "\nFolder sizes, measured %s (change since the measurement before):\n", localTime(view.LedgerAt).Format("Jan 2 15:04"))
		for _, row := range view.Ledger {
			change := ""
			if row.Compared {
				change = fmt.Sprintf("  %+.1f", row.ChangeGB)
			}
			fmt.Fprintf(out, "%8.1f GB%s  %s\n", row.GB, change, row.Path)
		}
	}
	return nil
}

// DiskCheck is the monitor's step: it records the disk's state and reports a change in
// it once (to the event log, to out, and to the user as a notification).
func (e *Env) DiskCheck(out io.Writer) error {
	if err := e.DiskSample(); err != nil {
		return err
	}
	view := e.disk()
	state := "ok"
	if view.Critical {
		state = "critical"
	}
	var last Dict
	readJSON(e.diskPath(), &last)
	if str(last, "state") != state {
		freeGB := round1(float64(view.FreeBytes) / gigabyte)
		if state == "critical" {
			if err := e.logEvent("disk-critical", F("free_gb", freeGB), F("critical_gb", e.Disk.CriticalGB)); err != nil {
				return err
			}
			fmt.Fprintf(out, "DISK critical: %s\n", view.Hold)
			e.notify("Disk space is critically low", fmt.Sprintf("%.1f GB free. Builds are paused. Run: %s cleanup", float64(freeGB), e.Command))
		} else if has(last, "state") {
			if err := e.logEvent("disk-ok", F("free_gb", freeGB)); err != nil {
				return err
			}
			fmt.Fprintf(out, "DISK ok: %.1f GB free; builds may start again\n", float64(freeGB))
		}
	}
	record := Dict{"state": state, "free_bytes": view.FreeBytes, "checked": e.Now()}
	if err := e.diskWarnings(out, view, last, record); err != nil {
		return err
	}
	return writeFile(e.diskPath(), encode(record, false))
}

// diskWarnings tells the user and the sessions, once each, that free space is under
// disk.warn_gb or has fallen by more than disk.fall_gb within disk.fall_seconds. Nothing
// is held for either: they are the notice that comes before the hold. What has been
// said is kept in record, the monitor's state.
func (e *Env) diskWarnings(out io.Writer, view DiskView, last, record Dict) error {
	if view.TotalBytes == 0 {
		// The disk could not be read: say nothing, and keep what was said.
		for _, key := range []string{"low", "falling"} {
			if truthy(last[key]) {
				record[key] = true
			}
		}
		return nil
	}
	freeGB := float64(view.FreeBytes) / gigabyte
	if e.Disk.WarnGB > 0 && freeGB < e.Disk.WarnGB {
		record["low"] = true
		if !truthy(last["low"]) {
			if err := e.logEvent("disk-low", F("free_gb", round1(freeGB)), F("warn_gb", e.Disk.WarnGB)); err != nil {
				return err
			}
			text := fmt.Sprintf("%.1f GB of disk is free, under the %.0f GB to be warned at. Builds are held under %.0f GB.",
				freeGB, e.Disk.WarnGB, e.Disk.CriticalGB)
			fmt.Fprintf(out, "DISK low: %s\n", text)
			e.notify("Disk space is getting low", text)
			e.announce("ATC: " + text)
		}
	} else if truthy(last["low"]) {
		if err := e.logEvent("disk-low-ok", F("free_gb", round1(freeGB))); err != nil {
			return err
		}
		fmt.Fprintf(out, "DISK no longer low: %.1f GB free\n", freeGB)
	}
	if fell := e.diskFall(freeGB); e.Disk.FallGB > 0 && fell > e.Disk.FallGB {
		record["falling"] = true
		if !truthy(last["falling"]) {
			if err := e.logEvent("disk-falling", F("free_gb", round1(freeGB)), F("fell_gb", round1(fell)), F("seconds", e.Disk.FallSeconds)); err != nil {
				return err
			}
			text := fmt.Sprintf("Free disk space has fallen %.1f GB in the last %s, to %.1f GB.", fell, minutes(e.Disk.FallSeconds), freeGB)
			fmt.Fprintf(out, "DISK falling: %s\n", text)
			e.notify("Disk space is falling fast", text)
			e.announce("ATC: " + text)
		}
	}
	return nil
}

// diskFall is how far free space is under the most recorded within disk.fall_seconds.
func (e *Env) diskFall(freeGB float64) float64 {
	if e.Disk.FallGB <= 0 {
		return 0
	}
	now, most := e.Now(), freeGB
	for _, sample := range tailJSONLines(e.diskSamplesPath(), 64<<10) {
		if now-num(sample.d, "t") <= e.Disk.FallSeconds {
			most = max(most, num(sample.d, "free_gb"))
		}
	}
	return most - freeGB
}

// notify shows the user a desktop notification; best effort.
func (e *Env) notify(title, text string) {
	quote := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	_, _ = e.Run(10*time.Second, "osascript", "-e", "display notification "+quote(text)+" with title "+quote("ATC: "+title))
}

// Cleanup shows what the clean-up would remove or, with apply, removes it. While it
// runs no build starts. It returns the exit status: 0 done, 1 a step failed or another
// clean-up is already running.
func (e *Env) Cleanup(out io.Writer, apply bool) (status int, err error) {
	steps := e.Disk.Cleanup
	if len(steps) == 0 {
		fmt.Fprintln(out, "No clean-up steps are configured (disk.cleanup in the settings).")
		return 1, nil
	}
	command := func(argv []string) []string {
		if len(argv) > 0 && argv[0] == "panopticon" {
			if self, err := os.Executable(); err == nil {
				return append([]string{self}, argv[1:]...)
			}
		}
		return argv
	}
	before := e.disk()
	if !apply {
		// The scan behind a preview reads every worktree; beside a running clean-up it
		// only slows that down, and what it would list is being removed already.
		if pid := e.cleaning(); pid != 0 {
			fmt.Fprintf(out, "A clean-up is already running (pid %d): nothing to preview. `%s disk` shows the free space.\n", pid, e.Command)
			return 1, nil
		}
		fmt.Fprintf(out, "%.1f GB free. The clean-up would do this (nothing has been removed):\n", float64(before.FreeBytes)/gigabyte)
		for _, step := range steps {
			fmt.Fprintf(out, "\n== %s ==\n", step.Name)
			if len(step.Preview) == 0 {
				fmt.Fprintf(out, "(no preview) would run: %s\n", strings.Join(step.Apply, " "))
				continue
			}
			err := e.Stream(time.Hour, func(line string) { fmt.Fprintln(out, line) }, command(step.Preview)...)
			if err != nil {
				fmt.Fprintf(out, "could not preview: %v\n", err)
				status = 1
			}
		}
		fmt.Fprintf(out, "\nTo remove it: %s cleanup --apply\n", e.Command)
		return status, nil
	}

	if pid := e.cleaning(); pid != 0 {
		fmt.Fprintf(out, "A clean-up is already running (pid %d).\n", pid)
		return 1, nil
	}
	started, written := e.Now(), -1.0
	// mark records how far the clean-up has got, for `disk`, the ATC tab and the dashboard.
	mark := func(step, last string, force bool) error {
		if !force {
			if written >= 0 && e.Now()-written < progressSeconds {
				return nil
			}
			written = e.Now()
		}
		if len(last) > progressWidth {
			last = last[:progressWidth] + "…"
		}
		return writeFile(e.cleanupPath(), encode(Dict{"pid": os.Getpid(), "started": started, "step": step, "last": last}, false))
	}
	if err := mark("", "", true); err != nil {
		return 1, err
	}
	defer os.Remove(e.cleanupPath())
	if err := e.logEvent("cleanup-started", F("free_gb", round1(float64(before.FreeBytes)/gigabyte))); err != nil {
		return 1, err
	}
	for _, step := range steps {
		fmt.Fprintf(out, "== %s ==\n", step.Name)
		if err := mark(step.Name, "", true); err != nil {
			return 1, err
		}
		// Each line goes out as the step prints it: a step can run for an hour.
		err := e.Stream(4*time.Hour, func(line string) {
			fmt.Fprintln(out, line)
			if strings.TrimSpace(line) != "" {
				_ = mark(step.Name, strings.TrimSpace(line), false) // progress is best effort
			}
		}, command(step.Apply)...)
		if err != nil {
			fmt.Fprintf(out, "failed: %v\n", err)
			status = 1
		}
	}
	after := e.disk()
	freed := (float64(after.FreeBytes) - float64(before.FreeBytes)) / gigabyte
	if err := e.logEvent("cleanup-finished", F("free_gb", round1(float64(after.FreeBytes)/gigabyte)), F("freed_gb", round1(freed)),
		F("still_critical", after.Critical)); err != nil {
		return 1, err
	}
	fmt.Fprintf(out, "Clean-up finished: %.1f GB freed, %.1f GB free now.\n", freed, float64(after.FreeBytes)/gigabyte)
	if after.Critical {
		fmt.Fprintf(out, "That is still under the %.0f GB that builds need, so builds stay held. More has to go.\n", e.Disk.CriticalGB)
		status = 1
	}
	return status, nil
}
