package core

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// CronMarker tags the cron line so `stop` can find and remove it.
const CronMarker = "# panopticon-watch"

// SelfPath is the absolute path to the running binary, used in the cron hint.
var SelfPath = func() string {
	if p, err := os.Executable(); err == nil {
		return p
	}
	return os.Args[0]
}()

// RunStart implements `start [interval] [--repo owner/name] [--clone path] [--debug]`.
func (a *App) RunStart(args []string) int {
	var intervalArg, repoArg, cloneArg string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--repo":
			i++
			if i < len(args) {
				repoArg = args[i]
			}
		case strings.HasPrefix(arg, "--repo="):
			repoArg = arg[len("--repo="):]
		case arg == "--clone":
			i++
			if i < len(args) {
				cloneArg = args[i]
			}
		case strings.HasPrefix(arg, "--clone="):
			cloneArg = arg[len("--clone="):]
		case arg == "--debug":
			a.Debug = true
		case strings.HasPrefix(arg, "-"):
			return a.die("start: unknown option '" + arg + "'")
		default:
			intervalArg = arg
		}
	}

	interval := ParseInterval(intervalArg)
	_ = os.MkdirAll(a.Dir, 0o755)
	lock, ok := a.LockFor("start")
	if !ok {
		return 1
	}
	defer lock.Release()
	repo := ResolveRepoStart(repoArg)
	if !ValidRepo(repo) {
		fmt.Fprintln(a.Err, "panopticon start: could not determine the repo — run from inside the target git repo, or pass --repo owner/name")
		return 1
	}
	a.ResolveContext(repo)
	a.Interval = interval

	// Optional local-clone HINT for remediation: --clone > PANOPTICON_CLONE. Not
	// required — the remediation session sets up its own isolated workspace; this is
	// only passed into the prompt as a hint / used as the session cwd. panopticon
	// runs no git, so there is no cwd auto-detection.
	clone := cloneArg
	if clone == "" {
		clone = os.Getenv("PANOPTICON_CLONE")
	}
	a.ClonePath = clone

	if err := a.WriteConfig(interval, repo, clone); err != nil {
		return a.die("could not write config: " + err.Error())
	}
	cloneDisp := clone
	if cloneDisp == "" {
		cloneDisp = "(none — optional; the session sets up its own workspace)"
	}
	fmt.Fprintf(a.Out, "panopticon start — repo %s, @%s, interval %ds, autofix %s, clone %s (dir: %s)\n\n",
		a.RepoDisp, a.MeDisp, interval, a.AutoFix, cloneDisp, a.Dir)

	facts, err := a.Gather()
	if err == nil {
		// Baseline = self-diff: derive state from the facts, then re-derive against
		// that same state so nothing is flagged changed and no notification fires.
		baseline := Derive(facts, PriorState{}, nil)
		baselineStored := StateToPrior(baseline.State)
		rm := Derive(facts, baselineStored, nil)
		a.RenderStdout(rm)
		if werr := a.WriteState(rm); werr == nil {
			fmt.Fprintf(a.Out, "Baseline snapshot written to %s (no notifications on baseline).\n", a.StatePath)
		}
	} else {
		kind := "gh"
		if os.Getenv("PANOPTICON_COLLECT_CMD") != "" {
			kind = "collect-cmd"
		}
		fmt.Fprintf(a.Err, "panopticon: baseline collection failed — %s\n", err.Error())
		fmt.Fprintf(a.Out, "Config written; run 'watch' or 'poll' once the collector (%s) is available. Diagnostics: %s\n", kind, a.LastErrorFile)
	}
	fmt.Fprintln(a.Out)
	a.PrintCronHint(interval)
	return 0
}

// RunPoll implements `poll [--repo owner/name] [--debug]`.
func (a *App) RunPoll(args []string) int {
	var repoArg string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--repo":
			i++
			if i < len(args) {
				repoArg = args[i]
			}
		case strings.HasPrefix(arg, "--repo="):
			repoArg = arg[len("--repo="):]
		case arg == "--debug":
			a.Debug = true
		default:
			return a.die("poll: unknown option '" + arg + "'")
		}
	}

	_ = os.MkdirAll(a.Dir, 0o755)
	lock, ok := a.LockFor("poll")
	if !ok {
		return 1
	}
	defer lock.Release()
	interval, cfgRepo, cfgClone := a.ReadConfig()
	repo := ResolveRepoPinned(repoArg, cfgRepo)
	if !ValidRepo(repo) {
		fmt.Fprintln(a.Err, "panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first")
		return 1
	}
	a.ResolveContext(repo)
	a.Interval = interval
	if a.ClonePath == "" {
		a.ClonePath = cfgClone
	}

	stored := a.ReadStored()
	fmt.Fprintf(a.Out, "panopticon poll — repo %s, @%s, %s (dir: %s)\n\n", a.RepoDisp, a.MeDisp, nowUTC(), a.Dir)

	facts, err := a.Gather()
	if err != nil {
		fmt.Fprintf(a.Err, "panopticon: collection failed — %s\n", err.Error())
		fmt.Fprintf(a.Err, "panopticon: diagnostics stashed at %s\n", a.LastErrorFile)
		return 1
	}
	mc := a.ComputeMergedClosed(facts.PRs, stored)
	rm := Derive(facts, stored, mc)
	a.RenderStdout(rm)
	tickets, ticketErr := a.RecordMergedTickets(MergedSelf(mc, stored))
	n := len(rm.Notifications)
	if n == 0 {
		fmt.Fprintln(a.Out, "Steady-state: no changes this cycle — no notifications fired.")
	} else {
		fmt.Fprintf(a.Out, "Changes this cycle (%d) — one notification per changed item:\n", n)
		for _, no := range rm.Notifications {
			fmt.Fprintf(a.Out, "  - %s #%d %s — %s (%s)\n", no.Emoji, no.Number, no.Message, no.Title, no.URL)
		}
		a.FireNotifications(rm)
	}
	// Merged SELF PRs reach the ticketing provider, or its queue, BEFORE state.json prunes
	// them. Only when neither took them does state.json stay as it was, so the next poll
	// detects the merges again.
	if ticketErr != nil {
		fmt.Fprintf(a.Err, "panopticon: could not record merged PRs with the ticketing provider (%v) — state not saved, will retry\n", ticketErr)
		return 1
	}
	if m := tickets.Outcome.Message; m != "" {
		fmt.Fprintf(a.Out, "\nTickets: %s — the next 'panopticon watch' carries on (J).\n", m)
	}
	if tickets.Queued > 0 {
		fmt.Fprintf(a.Err, "panopticon: ticketing provider: %v — %d merged PR(s) kept in %s, recorded on the next poll or watch\n",
			tickets.Why, tickets.Queued, a.TicketQueuePath)
	}
	_ = a.WriteState(rm)
	a.reportStalls(a.ProcessStalls(facts, time.Now(), a.StallTickets))

	a.reportBegEligible(rm)
	if tickets.Queued > 0 {
		return 1
	}
	return 0
}

// reportStalls prints poll's stall line: the stalled count and, when the stall-tickets
// setting is on, the ticket upkeep's summary or failure. A failed upkeep wrote nothing
// (it reads before it writes); the next poll or watch tries again.
func (a *App) reportStalls(run StallRun) {
	if run.ReadErr != nil {
		fmt.Fprintf(a.Err, "panopticon: could not read the previous stall verdicts: %v\n", run.ReadErr)
	}
	if run.BlockersErr != nil {
		fmt.Fprintf(a.Err, "panopticon: could not read the stalled PRs' blockers: %v\n", run.BlockersErr)
	}
	if run.WriteErr != nil {
		fmt.Fprintf(a.Err, "panopticon: could not write %s: %v\n", a.StalledPath, run.WriteErr)
	}
	n := 0
	for _, e := range run.Entries {
		if e.Verdict.Stalled {
			n++
		}
	}
	if n > 0 {
		fmt.Fprintf(a.Out, "\nStalled: %d PR(s) — 'panopticon stalled' lists them and why.\n", n)
	}
	switch {
	case run.SyncErr != nil:
		fmt.Fprintf(a.Err, "panopticon: stall tickets: %v — nothing changed, will retry\n", run.SyncErr)
	case run.Report != nil && run.Report.Changed():
		fmt.Fprintf(a.Out, "Stall tickets: %s\n", run.Report.Summary())
	}
}

// reportBegEligible honors the clock trigger in the one-shot poll path. poll is a
// non-interactive cron entry: beg drafts are ephemeral and reviewed only in `watch`,
// and the redesign forbids auto-send, so poll deliberately does NOT compose (that would
// spawn a real `claude` in cron and throw the result away) or send. It instead runs the
// SAME shared eligibility predicate (ClockBatches) and logs a one-line summary so cron
// logs surface that N PR(s) are beg-eligible and await review in `watch`.
func (a *App) reportBegEligible(rm RenderModel) {
	begs := a.LoadBegs()
	today, wd := NowDate()
	rows := make([]BegRow, 0, len(rm.Table1))
	for _, r := range rm.Table1 {
		rows = append(rows, BegRow{Number: r.Number, URL: r.URL, Approved: r.Review == "✅"})
	}
	batches, _ := begs.ClockBatches(today, wd, rows)
	if len(batches) == 0 {
		return
	}
	n := 0
	targets := make([]string, 0, len(batches))
	for _, b := range batches {
		n += len(b.PRs)
		targets = append(targets, NormalizeChannel(b.Target))
	}
	fmt.Fprintf(a.Out, "\nBeg: %d PR(s) eligible across %s — review & send in `panopticon watch` (press d).\n",
		n, strings.Join(targets, ", "))
}

// RunStop implements `stop` — remove the marked cron entry (or say how).
func (a *App) RunStop() int {
	out, _ := exec.Command("crontab", "-l").Output()
	current := string(out)
	if current != "" && strings.Contains(current, CronMarker) {
		lines := strings.Split(strings.TrimRight(current, "\n"), "\n")
		var keep, removed []string
		for _, l := range lines {
			if strings.Contains(l, CronMarker) {
				removed = append(removed, l)
			} else {
				keep = append(keep, l)
			}
		}
		payload := ""
		if len(keep) > 0 {
			payload = strings.Join(keep, "\n") + "\n"
		}
		c := exec.Command("crontab", "-")
		c.Stdin = strings.NewReader(payload)
		_ = c.Run()
		fmt.Fprintln(a.Out, "panopticon stop — removed panopticon cron entr(ies):")
		for _, l := range removed {
			fmt.Fprintf(a.Out, "  %s\n", l)
		}
	} else {
		fmt.Fprintln(a.Out, "panopticon stop — no panopticon cron entry found. A foreground 'watch' is stopped with Ctrl-C.")
		fmt.Fprintln(a.Out, "If you scheduled polling another way (launchd, external scheduler), remove that entry manually.")
	}
	return 0
}

// PrintCronHint prints the foreground/cron guidance (with the removal marker).
func (a *App) PrintCronHint(interval int) {
	mins := interval / 60
	if mins < 1 {
		mins = 1
	}
	self := SelfPath
	fmt.Fprintf(a.Out, "Foreground dashboard:  %s watch\n", self)
	fmt.Fprintln(a.Out, "Hands-off via cron (one-shot poll; cron granularity is minutes):")
	if mins >= 60 {
		fmt.Fprintf(a.Out, "  0 * * * * %s poll >> %s/panopticon.log 2>&1 %s\n", self, a.Dir, CronMarker)
	} else {
		fmt.Fprintf(a.Out, "  */%d * * * * %s poll >> %s/panopticon.log 2>&1 %s\n", mins, self, a.Dir, CronMarker)
	}
	fmt.Fprintf(a.Out, "  (crontab -e ; the '%s' marker lets 'panopticon stop' remove it.)\n", CronMarker)
}

func (a *App) die(msg string) int {
	fmt.Fprintf(a.Err, "panopticon: %s\n", msg)
	return 1
}

// StateToPrior round-trips a derived state object into the prior-record map used
// as `stored` (mirrors bash passing derived .state back into derive as JSON).
func StateToPrior(state map[string]interface{}) PriorState {
	b, err := json.Marshal(state)
	if err != nil {
		return PriorState{}
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return PriorState{}
	}
	out := make(PriorState, len(raw))
	for k, v := range raw {
		var pr priorRec
		_ = json.Unmarshal(v, &pr)
		out[k] = pr
	}
	return out
}
