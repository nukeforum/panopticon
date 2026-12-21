package atc

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Where the space goes. Two records answer the questions a full disk raises too late:
// free space sampled every few minutes says how fast it is falling and when builds
// will be held; a ledger of folder sizes, measured when no build runs, says which
// folders took it.

// trendWindow is how far back the rate is measured; trendLeast is the shortest span
// that is worth calling a rate.
const (
	trendWindow = 3 * 3600.0
	trendLeast  = 20 * 60.0
	// A rise this large between two samples is a clean-up, not builds letting go of
	// space: the rate is measured from after it.
	trendJumpGB = 5.0
)

// LedgerRow is one measured folder.
type LedgerRow struct {
	Path     string
	GB       float64
	ChangeGB float64 // since the measurement before
	Compared bool    // there was a measurement before
}

// DiskSample records free space, at most every SampleSeconds; the monitor calls it.
func (e *Env) DiskSample() error {
	if e.Disk.SampleSeconds <= 0 {
		return nil
	}
	if samples := tailJSONLines(e.diskSamplesPath(), 4096); len(samples) > 0 &&
		e.Now()-num(samples[len(samples)-1].d, "t") < e.Disk.SampleSeconds {
		return nil
	}
	free, total := e.DiskSpace(e.Home)
	if total == 0 {
		return nil
	}
	builds, _ := e.runningBuilds(4 * time.Second)
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return err
	}
	// The file is read from its end; cut it down when it has grown past a few weeks.
	if info, err := os.Stat(e.diskSamplesPath()); err == nil && info.Size() > 1<<20 {
		var keep []byte
		for _, sample := range tailJSONLines(e.diskSamplesPath(), 1<<19) {
			keep = append(append(keep, sample.raw...), '\n')
		}
		if err := writeFile(e.diskSamplesPath(), keep); err != nil {
			return err
		}
	}
	return appendLine(e.diskSamplesPath(), pyObject([]field{F("t", round1(e.Now())),
		F("free_gb", round1(float64(free)/gigabyte)), F("builds", len(builds))}))
}

// diskTrend says how fast free space is falling and how long until builds are held;
// "" when there are too few samples to say.
func (e *Env) diskTrend(view DiskView) string {
	samples := tailJSONLines(e.diskSamplesPath(), 64<<10)
	now := e.Now()
	first := -1
	for i, sample := range samples {
		if now-num(sample.d, "t") > trendWindow {
			continue
		}
		if first < 0 || (i > 0 && num(sample.d, "free_gb")-num(samples[i-1].d, "free_gb") > trendJumpGB) {
			first = i
		}
	}
	if first < 0 {
		return ""
	}
	span := now - num(samples[first].d, "t")
	if span < trendLeast {
		return ""
	}
	freeGB := float64(view.FreeBytes) / gigabyte
	rate := (num(samples[first].d, "free_gb") - freeGB) / (span / 3600)
	over := "over the last " + minutes(span)
	switch {
	case rate < 0.5 && rate > -0.5:
		return "steady " + over
	case rate < 0:
		return fmt.Sprintf("rising %.1f GB an hour %s", -rate, over)
	}
	text := fmt.Sprintf("falling %.1f GB an hour %s", rate, over)
	if critical := float64(view.CriticalBytes) / gigabyte; critical > 0 && freeGB > critical {
		if hours := (freeGB - critical) / rate; hours < 48 {
			text += fmt.Sprintf("; builds would be held in about %.0f h", hours)
		} else {
			text += fmt.Sprintf("; builds would be held in about %.0f days", hours/24)
		}
	}
	return text
}

// ledgerFolders is what the ledger measures: the worktree roots and the settings' list.
func (e *Env) ledgerFolders() []string {
	seen, folders := map[string]bool{}, []string{}
	add := func(path string) {
		if _, err := os.Stat(path); err == nil && !seen[path] {
			seen[path] = true
			folders = append(folders, path)
		}
	}
	for _, root := range e.Workspaces.Roots {
		parents, _ := filepath.Glob(strings.TrimRight(e.expandHome(root), "/"))
		for _, parent := range parents {
			add(parent)
		}
	}
	for _, path := range e.Disk.Ledger {
		add(e.expandHome(path))
	}
	return folders
}

// folderGB measures a folder with du, at background priority where the machine has a
// way to ask for it: the measurement reads every file and must not slow a build.
func (e *Env) folderGB(path string) (float64, bool) {
	for _, argv := range [][]string{{"taskpolicy", "-b", "du", "-sk", path}, {"du", "-sk", path}} {
		out, err := e.Run(2*time.Hour, argv...)
		if fields := strings.Fields(out); err == nil && len(fields) > 0 {
			if kb, err := strconv.ParseFloat(fields[0], 64); err == nil {
				return kb / (1 << 20), true
			}
		}
	}
	return 0, false
}

// ledgerGrace is the share of disk.ledger_seconds a due measurement waits for a moment
// with no build before it is taken anyway.
const ledgerGrace = 1.0 / 8

// LedgerStep measures the folders when a measurement is due and nothing is building. On
// a machine that always has a build running that moment never comes, so a measurement
// that has waited ledgerGrace of the period past due is taken with builds running: du
// runs at background priority, and day-old sizes cannot say where today's space went.
func (e *Env) LedgerStep(out io.Writer) error {
	if e.Disk.LedgerSeconds <= 0 || e.cleaning() != 0 {
		return nil
	}
	overdue := false
	if last := tailJSONLines(e.ledgerPath(), 64<<10); len(last) > 0 {
		age := e.Now() - num(last[len(last)-1].d, "t")
		if age < e.Disk.LedgerSeconds {
			return nil
		}
		overdue = age >= e.Disk.LedgerSeconds*(1+ledgerGrace)
	}
	if !overdue {
		if builds, err := e.runningBuilds(4 * time.Second); err != nil || len(builds) > 0 {
			return err // a build is running: try again at the next step
		}
	}
	sizes := Dict{}
	for _, folder := range e.ledgerFolders() {
		if gb, ok := e.folderGB(folder); ok {
			sizes[folder] = round1(gb)
		}
	}
	if len(sizes) == 0 {
		return nil
	}
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return err
	}
	if err := appendLine(e.ledgerPath(), encode(Dict{"t": e.Now(), "sizes": sizes}, false)); err != nil {
		return err
	}
	fmt.Fprintf(out, "LEDGER measured %d folders\n", len(sizes))
	return nil
}

// ledger is the last measurement, largest first, and when it was taken.
func (e *Env) ledger() (rows []LedgerRow, at float64) {
	entries := tailJSONLines(e.ledgerPath(), 64<<10)
	if len(entries) == 0 {
		return nil, 0
	}
	latest := entries[len(entries)-1].d
	sizes, _ := latest["sizes"].(map[string]any)
	var before map[string]any
	if len(entries) > 1 {
		before, _ = entries[len(entries)-2].d["sizes"].(map[string]any)
	}
	for path, size := range sizes {
		gb, _ := size.(float64)
		row := LedgerRow{Path: path, GB: gb}
		if was, ok := before[path].(float64); ok {
			row.ChangeGB, row.Compared = gb-was, true
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].GB != rows[j].GB {
			return rows[i].GB > rows[j].GB
		}
		return rows[i].Path < rows[j].Path
	})
	return rows, num(latest, "t")
}
