package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Each gather's stall verdicts are kept in $PANOPTICON_DIR/stalled.json for `panopticon
// stalled`, and, when the stall-tickets setting is on, the stall tickets are brought in
// line with them (stalltickets.go).

// StalledRecord is one SELF PR's verdict as stalled.json keeps it.
type StalledRecord struct {
	Number  int          `json:"number"`
	Title   string       `json:"title"`
	URL     string       `json:"url"`
	Verdict StallVerdict `json:"verdict"`
	// Bodies is what the blockers' second read found (not the bodies themselves), and
	// BodiesRead when: the next gather reuses it while nothing happened on the PR
	// (stallBodiesReusable). Only a stalled PR with blockers has it.
	Bodies     *StallBodies `json:"bodies,omitempty"`
	BodiesRead time.Time    `json:"bodiesRead,omitzero"`
}

// StalledFile is stalled.json: every SELF PR the last gather judged.
type StalledFile struct {
	GeneratedAt string          `json:"generatedAt"` // the gather's
	Threshold   string          `json:"threshold"`   // the stall threshold, e.g. "1h"
	PRs         []StalledRecord `json:"prs"`
}

// Stalled is the records whose PR is stalled, in gather order.
func (f StalledFile) Stalled() []StalledRecord {
	out := []StalledRecord{}
	for _, r := range f.PRs {
		if r.Verdict.Stalled {
			out = append(out, r)
		}
	}
	return out
}

// Verdicts keys the file's verdicts by PR number: the previous gather's, for AssessStalls.
func (f StalledFile) Verdicts() map[int]StallVerdict {
	out := make(map[int]StallVerdict, len(f.PRs))
	for _, r := range f.PRs {
		out[r.Number] = r.Verdict
	}
	return out
}

// Records keys the file's records by PR number: the previous gather's, for the
// blockers' reuse of their second read.
func (f StalledFile) Records() map[int]StalledRecord {
	out := make(map[int]StalledRecord, len(f.PRs))
	for _, r := range f.PRs {
		out[r.Number] = r
	}
	return out
}

// StallVerdicts keys entries' verdicts by PR number, for the TUI.
func StallVerdicts(entries []StallEntry) map[int]StallVerdict {
	out := make(map[int]StallVerdict, len(entries))
	for _, e := range entries {
		out[e.PR.Number] = e.Verdict
	}
	return out
}

// WriteStalled records entries as the last gather's verdicts.
func (a *App) WriteStalled(generatedAt string, entries []StallEntry) error {
	f := StalledFile{GeneratedAt: generatedAt, Threshold: StallRound(DefaultStallThreshold), PRs: []StalledRecord{}}
	for _, e := range entries {
		f.PRs = append(f.PRs, StalledRecord{Number: e.PR.Number, Title: e.PR.Title, URL: e.PR.URL, Verdict: e.Verdict,
			Bodies: e.PR.Bodies, BodiesRead: e.PR.BodiesRead})
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(a.StalledPath, b)
}

// ErrNoStalled is ReadStalled's error when no gather has recorded verdicts yet.
var ErrNoStalled = errors.New("no stall verdicts yet: run 'panopticon watch' or 'panopticon poll' first")

// ReadStalled loads stalled.json.
func (a *App) ReadStalled() (StalledFile, error) {
	var f StalledFile
	b, err := os.ReadFile(a.StalledPath)
	if errors.Is(err, os.ErrNotExist) {
		return f, ErrNoStalled
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %v", a.StalledPath, err)
	}
	return f, nil
}

// StallRun is what ProcessStalls did after one gather.
type StallRun struct {
	Entries []StallEntry
	// Report is the ticket upkeep's, when the stall-tickets setting is on and it ran.
	Report *StallSyncReport
	// ReadErr is why the previous verdicts could not be read (not their absence): the PRs
	// were judged without them, so a re-completed check may have restarted a stall clock.
	ReadErr error
	// BlockersErr is why the stalled PRs' blockers could not be read (the second pass:
	// their bodies, or the default branch's rules). The verdicts stand without blockers.
	BlockersErr error
	WriteErr    error // stalled.json could not be written
	SyncErr     error // the ticket upkeep failed (it writes nothing once a read fails)
}

// ProcessStalls judges a successful gather's SELF PRs at now, against the previous
// gather's verdicts in stalled.json, records the new verdicts there and, when
// keepTickets (the stall-tickets setting, a.StallTickets, read by the caller so a
// goroutine never races the settings screen) is on, brings the stall tickets in line. watch runs it after each gather, off the UI thread; poll runs it too.
func (a *App) ProcessStalls(facts Facts, now time.Time, keepTickets bool) StallRun {
	var run StallRun
	prevFile, err := a.ReadStalled()
	if err != nil && !errors.Is(err, ErrNoStalled) {
		run.ReadErr = err
	}
	run.Entries = AssessStalls(facts, prevFile.Verdicts(), now, DefaultStallThreshold)
	bodies, rules := a.StallBodies, a.StallRules
	if bodies == nil {
		bodies = a.FetchStallBodies
	}
	if rules == nil {
		rules = a.FetchStallRules
	}
	run.BlockersErr = addStallBlockers(run.Entries, prevFile.Records(), now, bodies, rules)
	run.WriteErr = a.WriteStalled(facts.GeneratedAt, run.Entries)
	if !keepTickets {
		return run
	}
	if a.StallStore == nil {
		run.SyncErr = errors.New("stall tickets are on but no ticket store is configured")
		return run
	}
	open := map[int]bool{}
	for _, f := range facts.PRs {
		if f.AuthoredByMe {
			open[f.Number] = true
		}
	}
	rep, err := SyncStallTickets(a.StallStore, run.Entries, open, StallSyncOptions{Repo: a.Repo, Stall: DefaultStallThreshold, State: a.PRState})
	run.Report, run.SyncErr = &rep, err
	return run
}

// PRState returns OPEN, CLOSED or MERGED for PR n in the pinned repo.
func (a *App) PRState(n int) (string, error) {
	out, se, err := a.runGh("pr", "view", strconv.Itoa(n), "--repo", a.Repo, "--json", "state")
	if err != nil {
		return "", fmt.Errorf("gh pr view %d --json state: %v: %s", n, err, strings.TrimSpace(se))
	}
	var v struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("gh pr view %d --json state: %v", n, err)
	}
	if v.State == "" {
		return "", fmt.Errorf("gh pr view %d --json state: no state", n)
	}
	return v.State, nil
}

// RunStalled implements `panopticon stalled [--json]`: the stalled SELF PRs and their
// reasons from the last gather. It is read-only: it runs no gather and writes nothing.
func (a *App) RunStalled(args []string) int {
	asJSON := false
	for _, arg := range args {
		switch arg {
		case "--json":
			asJSON = true
		default:
			return a.die("stalled: unknown option '" + arg + "' (usage: panopticon stalled [--json])")
		}
	}
	f, err := a.ReadStalled()
	if err != nil {
		return a.die("stalled: " + err.Error())
	}
	stalled := f.Stalled()
	if asJSON {
		b, err := json.MarshalIndent(stalled, "", "  ")
		if err != nil {
			return a.die("stalled: " + err.Error())
		}
		fmt.Fprintln(a.Out, string(b))
		return 0
	}
	if len(stalled) == 0 {
		fmt.Fprintf(a.Out, "No stalled PRs (gather of %s, threshold %s).\n", f.GeneratedAt, f.Threshold)
		return 0
	}
	fmt.Fprintf(a.Out, "%d stalled PR(s) (gather of %s, threshold %s):\n", len(stalled), f.GeneratedAt, f.Threshold)
	for _, r := range stalled {
		v := r.Verdict
		fmt.Fprintf(a.Out, "\n#%d %s\n  %s\n  quiet %s since %s [%s]\n", r.Number, r.Title, r.URL, StallRound(v.Idle),
			v.Since.Local().Format("2006-01-02 15:04 MST"), strings.Join(StallCodes(v), ", "))
		if v.Automated {
			fmt.Fprintln(a.Out, "  held only by scripts and review bots")
		}
		for _, re := range v.Reasons {
			fmt.Fprintf(a.Out, "  - %s\n", re.Text)
		}
		for _, g := range StallBlockerGroups(v) {
			mark := ""
			if g.Actionable {
				mark = " [agent]"
			}
			fmt.Fprintf(a.Out, "  > %s%s\n", g.Short(), mark)
		}
	}
	return 0
}
