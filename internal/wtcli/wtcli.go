// Package wtcli is the command line for worktree status and cleanup, shared by
// `panopticon worktrees` and the standalone `worktree-status` binary.
package wtcli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"panopticon/internal/core"
	"panopticon/internal/wtstatus"
)

// Usage is the flag summary, printed for -h.
const Usage = `Classify every git worktree as in-use, wip, parked, merged, dead or dangling.
Read-only unless --gc --apply is given.

Usage:
  %[1]s [--repo PATH]... [--state STATE]... [--json] [--no-gh]
  %[1]s --gc [--gc-states merged,dead,dangling] [--apply] [--progress]

States, in precedence order (first match wins):
  dangling  registered but its directory is gone/broken, or a directory under
            the worktree root that no repo registered (an orphan)
  in-use    a process has its cwd inside, it is locked, or git / Claude Code
            activity within --active-hours
  wip       uncommitted files, or commits on no remote (never removed)
  merged    its PR merged and HEAD not past the merged head, or HEAD in base
  dead      clean and pushed, and its PR closed unmerged or no PR and idle
            --idle-days
  parked    clean and pushed, open PR or recent activity (kept)

--gc removes merged and dead worktrees (and their local branches) and prunes
dangling registrations. It prints the plan and stops unless --apply is given.
Orphan directories are reported, never deleted. Just before each removal it
re-checks for a process or fresh activity in the worktree and skips it if found.
The scan runs git in every worktree and can take many minutes; --progress
prints how far it has got.

Flags:
`

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// Run executes the command line in args (without the program name) and returns
// the process exit code.
func Run(prog string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(prog, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var repos, states stringList
	fs.Var(&repos, "repo", "repo to scan (repeatable; default: cwd's repo plus every repo with a worktree under $WORKTREE_ROOT)")
	fs.Var(&states, "state", "only show this state (repeatable)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	noGh := fs.Bool("no-gh", false, "skip PR lookups")
	activeH := fs.Float64("active-hours", wtstatus.DefaultThresholds.Active.Hours(), "activity this recent counts as in-use")
	idleD := fs.Float64("idle-days", wtstatus.DefaultThresholds.Idle.Hours()/24, "a clean, pushed worktree with no PR idle this long is dead")
	gc := fs.Bool("gc", false, "plan removal of merged/dead worktrees and dangling registrations")
	gcStates := fs.String("gc-states", "merged,dead,dangling", "states --gc acts on")
	apply := fs.Bool("apply", false, "with --gc: run the plan")
	progress := fs.Bool("progress", false, "print a line as the scan advances (every 25 worktrees)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, Usage, prog)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	filter, err := parseStates(states)
	if err != nil {
		fmt.Fprintln(stderr, prog+":", err)
		return 2
	}
	gcSet, err := parseStates(strings.Split(*gcStates, ","))
	if err != nil {
		fmt.Fprintln(stderr, prog+":", err)
		return 2
	}
	th := wtstatus.Thresholds{
		Active: time.Duration(*activeH * float64(time.Hour)),
		Idle:   time.Duration(*idleD * 24 * float64(time.Hour)),
	}

	sc := wtstatus.NewScanner(!*noGh)
	if *progress {
		sc.Progress = func(repo string, done, total int) {
			if done%progressEvery == 0 || done == total {
				fmt.Fprintf(stdout, "scanned %d of %d worktrees of %s\n", done, total, core.AbbrevHome(repo))
			}
		}
	}
	rows, err := Scan(sc, repos, WorktreeRoot(), th, time.Now())
	if err != nil {
		fmt.Fprintln(stderr, prog+":", err)
		return 1
	}

	if *gc {
		steps := wtstatus.Plan(rows, gcSet)
		if !*apply {
			for _, st := range steps {
				for _, c := range st.Cmds() {
					fmt.Fprintln(stdout, "would run: "+strings.Join(c, " "))
				}
			}
			fmt.Fprintf(stderr, "\n%d step(s). Re-run with --apply to execute.\n", len(steps))
			return 0
		}
		skipped, failed := wtstatus.Apply(steps, sc.LiveRecheck(th, 30*time.Second, time.Now), stdout)
		fmt.Fprintf(stderr, "%d step(s): %d skipped, %d failed\n", len(steps), skipped, failed)
		if failed > 0 {
			return 1
		}
		return 0
	}

	shown := rows
	if len(filter) > 0 {
		keep := map[wtstatus.State]bool{}
		for _, s := range filter {
			keep[s] = true
		}
		shown = nil
		for _, r := range rows {
			if keep[r.State] {
				shown = append(shown, r)
			}
		}
	}
	if *asJSON {
		if shown == nil {
			shown = []wtstatus.Row{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(shown); err != nil {
			fmt.Fprintln(stderr, prog+":", err)
			return 1
		}
		return 0
	}
	Report(stdout, shown, rows)
	return 0
}

// WorktreeRoot is $WORKTREE_ROOT, or ~/projs/worktrees (create-worktree's root).
func WorktreeRoot() string {
	if r := os.Getenv("WORKTREE_ROOT"); r != "" {
		return r
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "projs", "worktrees")
}

// progressEvery is how many worktrees pass between --progress lines.
const progressEvery = 25

// Scan gathers and classifies. With no explicit repos it scans every repo
// DiscoverRepos finds and adds orphan directories under root.
func Scan(sc *wtstatus.Scanner, repos []string, root string, th wtstatus.Thresholds, now time.Time) ([]wtstatus.Row, error) {
	explicit := len(repos) > 0
	if !explicit {
		cwd, _ := os.Getwd()
		repos = wtstatus.DiscoverRepos(cwd, root)
	}
	var facts []wtstatus.Facts
	for _, r := range repos {
		fs, err := sc.Repo(r, nil)
		if err != nil {
			return nil, err
		}
		facts = append(facts, fs...)
	}
	if !explicit {
		known := map[string]bool{}
		for _, f := range facts {
			known[f.Path] = true
		}
		facts = append(facts, wtstatus.Orphans(root, known)...)
	}
	rows := make([]wtstatus.Row, len(facts))
	for i, f := range facts {
		rows[i] = wtstatus.Row{Facts: f, Verdict: wtstatus.Classify(f, now, th)}
	}
	return rows, nil
}

// Report prints shown grouped by state, then a count of every state in all.
func Report(w io.Writer, shown, all []wtstatus.Row) {
	for _, st := range wtstatus.States {
		var group []wtstatus.Row
		for _, r := range shown {
			if r.State == st {
				group = append(group, r)
			}
		}
		if len(group) == 0 {
			continue
		}
		sort.Slice(group, func(i, j int) bool { return group[i].Path < group[j].Path })
		fmt.Fprintf(w, "\n%s (%d)\n", st, len(group))
		for _, r := range group {
			label := r.Branch
			switch {
			case r.Orphan:
				label = "(orphan)"
			case label == "":
				label = "(detached)"
			}
			fmt.Fprintf(w, "  %-58s %-48s %s\n", core.AbbrevHome(r.Path), core.Trunc(label, 48), r.Reason)
		}
	}
	var counts []string
	for _, st := range wtstatus.States {
		n := 0
		for _, r := range all {
			if r.State == st {
				n++
			}
		}
		if n > 0 {
			counts = append(counts, fmt.Sprintf("%s=%d", st, n))
		}
	}
	fmt.Fprintln(w, "\n"+strings.Join(counts, "  "))
}

func parseStates(names []string) ([]wtstatus.State, error) {
	var out []wtstatus.State
	for _, n := range names {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		s, err := wtstatus.ParseState(n)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
