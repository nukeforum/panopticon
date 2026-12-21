// Package cli is panopticon's command line: the body of its main. It is a package of its
// own so another main can be panopticon with more compiled in, such as a ticketing
// provider that registers itself from an init function:
//
//	package main
//
//	import (
//		"panopticon/cli"
//		_ "example.com/my-provider" // calls ticketing.Register
//	)
//
//	func main() { cli.Main() }
//
// Panopticon is a GitHub PR watcher with a Bubble Tea TUI (`watch`), a
// one-shot stdout mode (`poll`), a baseline `start`, and cron `stop`. Data is
// gathered each tick natively from `gh` (SELF via `gh pr list` + batched
// `gh api graphql`, OTHERS via `gh search prs` + one batched `gh api graphql`); the CLI derives the
// tables/flags/notifications and persists state. There is no model in the loop.
//
// It began as a port of panopticon.sh and keeps its subcommands, interval/repo
// resolution, state/config schema, derive/notify logic, rendering and cron
// behavior — with the TUI reimplemented on Bubble Tea/Lipgloss so the framework
// handles winsize/resize/synchronized output (the Warp fix).
package cli

import (
	"fmt"
	"os"
	"strings"

	"panopticon/internal/agentbus"
	"panopticon/internal/atc"
	"panopticon/internal/core"
	"panopticon/internal/tui"
	"panopticon/internal/wtcli"
	"panopticon/ticketing"
)

// builtInProviders names the compiled-in ticketing providers, for the help text.
func builtInProviders() string {
	if r := ticketing.Registered(); len(r) > 0 {
		return "compiled in: " + strings.Join(r, ", ")
	}
	return "no compiled-in provider"
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

const usage = `panopticon — watch your open GitHub PRs (Go / Bubble Tea)

Usage:
  panopticon start [interval] [--repo owner/name] [--clone path] [--debug]
  panopticon watch [--ticks N | --once] [--interval SECONDS] [--repo owner/name] [--debug]
  panopticon poll  [--repo owner/name] [--debug]
  panopticon stop
  panopticon jobs                 list auto-remediation jobs
  panopticon cancel  <n>          cancel a job (a running watch applies it + stops its session)
  panopticon stalled [--json]     your stalled PRs and why, from the last gather (read-only)
  panopticon hold   <pr>...       hold PRs: no remediation job, no auto-queue (a running
                                  watch applies it before its next dispatch)
  panopticon unhold <pr>...       clear those holds
  panopticon holds                list the held PRs
  panopticon worktrees [--gc [--apply]] ...
                                  classify every worktree (in-use, wip, merged, dead,
                                  dangling, parked) and clean up finished ones; also
                                  built standalone as worktree-status. -h for flags
  panopticon atc [command]        air traffic control for the machine's Claude Code
                                  sessions: one session per worktree and emulator, a
                                  limit on concurrent builds, a disk-space hold.
                                  'panopticon atc help' lists the commands
  panopticon --help

Data is gathered natively from 'gh' each tick (no model, no per-tick cost).

Modes:
  start   Pin the repo (+ optional --clone for remediation), write config.json,
          print the cron/watch hint, and gather once to establish state.json.
  watch   Long-running Bubble Tea dashboard. Owns the timer; each tick gathers,
          derives, repaints, notifies, persists, and dispatches remediation jobs.
          Bounded with --ticks N / --once. See "The watch dashboard" below.
  poll    One-shot for cron/logging: gather -> render -> notify -> persist. Silent on
          steady state. Remediation jobs are interactive muxed sessions (watch only), so
          poll dispatches none. Records merged SELF PRs with the ticketing provider
          for the next watch, without running its work; one the provider can't take
          waits in $PANOPTICON_DIR/tickets-pending.json for the next poll or watch.
          Honors the beg clock trigger by REPORTING how many PRs are beg-eligible
          (review & send them in 'watch' with d) — poll never composes or sends (no
          interactive reviewer in cron; drafts are ephemeral and auto-send is disabled).
  stop    Remove the '# panopticon-watch'-marked cron entry (or say how).

The watch dashboard: three tabs across the top, switched with 1 / 2 / 3 or tab.
Tracker shows your PRs and what each needs: SELF PRs (yours, always open), 💬 replies
to your comments, and 🔁 new commits on PRs you reviewed (each folds to one line; one
is open at a time). Each SELF row is two lines: title + status glyphs + its job's glyph,
then the PR's local worktree (from 'git worktree list' in --clone) and its state (see
'panopticon worktrees -h'); a stalled PR adds a third line with its reasons (see
Stalled PRs below). Jobs holds each remediation job's interactive claude
session (LIST focus picks one, TERMINAL focus types into it; ctrl+b leaves it). ATC
shows who is building and working where on this machine. When watch runs in a Rex pane
the job sessions are Rex tabs instead and there is no Jobs tab
(PANOPTICON_MUX_BACKEND=auto|pty|rex picks). The last line of every screen lists the
keys that work there; ? opens the full help (keys, topics, glyph legend), and so does h
outside a SELF row (where h holds the PR). A gather
failure shows 'collector: ERROR' in the header; e shows the gh command and its stderr.
The settings screen (s) edits interval, autofix, beg-send, max jobs, model, auto-review,
review model, tickets, auto-queue, stall tickets, color, notifications, padding and clone, plus the
ticketing provider's own settings; each change applies at once and persists to
config.json (an env var still wins at startup). Mouse: the wheel scrolls a page; a click
on a SELF row's [ ] checkbox flags it for a review-beg (mouse capture is on, so native
click-to-select needs a modifier, e.g. Option-drag in Warp).

Keys in watch, by where they work:
%s
Review-beg (SELF PRs): each SELF PR row has a checkbox — [ ] unflagged, [x] flagged,
[.] already begged today. Click it (or clear it) to flag; toggling on opens a small
channel prompt (pre-filled with your last target, else config.json begChannel). Begging is
CLOCK-DRIVEN: on every collect tick panopticon automatically composes an eligible batch
per channel — eligible = flagged AND open AND NOT approved AND NOT begged today, Mon–Fri
only. Each channel's PRs are grouped and COMPOSED (headless claude -p "/beg <chan>
<urls>", compose-only, resolves the channel) into a pending "beg draft" — an ephemeral,
in-memory review item (one per channel), NOT a Jobs entry and NOT persisted. A channel
with a draft already pending (or a compose in flight) is not recomposed, so the tick
never re-spawns claude for an unreviewed draft. Press B to run the same eligibility
immediately ("beg now"). When ≥1 draft is pending the pinned header shows
'beg drafts: N ready (d)'. Press d to open the beg-review panel: ↑/↓ move between drafts,
a/enter POSTS the selected draft to its channel, x discards it (it can recompose another
day), PgUp/PgDn scroll the message, d/esc/q close. Posting honors PANOPTICON_BEG_SEND
(direct [default] posts immediately; draft lands a hook-safe Slack draft you send by
hand); on a successful post each covered PR is marked begged-for-today (once/day guard).
A PR whose review turns APPROVED has its flag auto-cleared each tick. Flags persist in
$PANOPTICON_DIR/beg.json (drafts do not). PANOPTICON_TODAY (YYYY-MM-DD) overrides "today"
for testing.

Tickets: panopticon updates no ticketing system itself. Each merged SELF PR is reported
to the active ticketing provider (package ticketing), which does what its system needs;
the tickets panel (J) lists its items, and enter or the keys an item shows act on it.
The header shows '<provider>: N waiting on you (J)'. A provider is compiled in (the
default: the first one this build registers) or side-loaded: a program that speaks the
ticketing protocol on stdin/stdout. config.json's ticketing object picks it —
{"provider": "off" | "<compiled-in name>" | "exec", "exec": ["<program>", ...],
"options": {"<provider name>": {...}}} — and the settings screen's tickets row switches
it live. poll runs no ticket work; it records merges it sees with the provider, and the
next watch carries on. This build has: %s.

Merge queue: each watch tick adds your PRs that target baseBranch (config.json, default
main) to the merge queue once
they are approved with nothing blocking them: GitHub reports the merge state CLEAN, no
check is failing, and the PR is not a draft, not held (h) and not already queued. The
enqueue is pinned to the head commit it was judged on, and that commit is not sent again
(a PR GitHub drops from the queue waits for a new push; a failed attempt is retried after
30m). The auto-queue setting (PANOPTICON_AUTOQUEUE=0) turns it off. Attempts persist in
$PANOPTICON_DIR/queue.json. poll does not enqueue.

Stalled PRs: each gather judges your open PRs for a stall: every check on the head
green, a person's approval standing, GitHub still not merging it (BLOCKED or BEHIND),
and quiet (no commit, comment, review or thread reply) for 1h since the later of CI
finishing and the last activity. Pipeline issues never count: red CI, a merge conflict
(DIRTY) and the merge queue are panopticon's own (ci and rebase jobs, auto-queue). A
stalled SELF row shows '⌛ stalled <idle>' and a line with the reasons (threads waiting
on you or a reviewer, a change request, a script report, a review bot behind the head,
behind its base, stacked, or quiet with no visible cause). 'panopticon stalled [--json]'
lists them from $PANOPTICON_DIR/stalled.json. The stall-tickets setting
(PANOPTICON_STALL_TICKETS=1; default off) also keeps one agentbus ticket per stalled PR
(component pr-stalled, labelled with its reasons, announced on #pr-stalled), closes it
as soon as the PR stops being stalled or merges or closes, and files a new one if it
stalls again. It runs the agentbus CLI (PANOPTICON_AGENTBUS, else agentbus on PATH) and
needs its service commands.

Auto-remediation (SELF PRs only; kinds: rebase, ci, feedback): a DIRTY merge state
dispatches a rebase/resolve session; a failing check dispatches a CI triage session
(fixes it if related; if infra/flaky, retries on its own: reruns the failed job with a
tool that can, else pushes an empty commit);
a CHANGES_REQUESTED review decision OR waiting-feedback signal dispatches a session
that runs /address-pr-feedback to prepare the changes (it does NOT reply to
reviewers — you review and approve in panopticon first). Priority per PR is
rebase > ci > feedback (one intent per PR per cycle). panopticon runs NO git: it
hands the session the task + context and the session sets up its own isolated
workspace (your worktree tooling), runs git, and pushes.
Re-review (OTHERS PRs; kind: review): a non-draft PR you reviewed or commented on that
got a commit since your last activity (the 🔁 list) dispatches a session seeded with
"review <PR URL>", after every SELF kind, in its own model (PANOPTICON_REVIEW_MODEL /
the settings "review model" row; default opus). The auto-review setting
(PANOPTICON_AUTOREVIEW=0) turns it off. It never commits or pushes; posting its review
follows AUTOFIX like a push (p tells it to post). A review job that clears waits for a
newer commit before the PR is reviewed again.
A HELD PR (h in the SELF panel, or 'panopticon hold <pr>...') and a DRAFT PR are
skipped entirely — no rebase, ci, or feedback job is ever dispatched for them regardless
of updates, and they are not added to the merge queue (beg and notifications still
work). Explicit holds persist in $PANOPTICON_DIR/holds.json; drafts are auto-held
without an entry. 'hold' / 'unhold' work with or without a running watch, which
re-reads holds.json every second and before each dispatch; 'holds' lists them. A PR
whose worktree is leased gets no job until the worktree is free; its row says the job
waits. Leased means: another Claude Code session holds it or a build is running in it
(as 'panopticon atc' sees it), or it is git-worktree-locked. Where ATC is not in use,
any process with its cwd inside the worktree leases it instead.
A job is an INTERACTIVE watched session (claude --session-id <uuid> "<seed>"), so there
is NO unattended auto-push in the default mode: PANOPTICON_AUTOFIX = off (no auto-create)
| confirm (default; the seed tells the session to PREPARE the change and STOP before
pushing — report "prepared"/"ready" and wait; you steer or push it with p in the watched
session on the Jobs tab) | auto (the seed authorizes the session to push
--force-with-lease when done). CI retries are not gated. AUTOFIX=off disables all kinds
(rebase, ci, feedback, review). --clone / PANOPTICON_CLONE is an OPTIONAL hint (not required).
Cancelling or clearing an active job session (x on the Jobs tab) kills its underlying
process. The session reports a JSON status artifact to PANOPTICON_STATUS_FILE; a per-tick
sweep folds {glyph, summary, state} onto the job, which is the sole status home (the mux
side-list and the SELF-row inline glyph both read it). 'jobs' lists jobs and 'cancel <n>'
cancels one from a non-TTY/scripting context (handed to a running watch, which stops the
live session). start/poll/watch take an exclusive lock on PANOPTICON_DIR: only one runs
at a time (a cron poll refuses while a watch is up).

Interval: raw seconds (600) or suffixed (30s/10m/1h), clamped [60,3600], default 600.
Repo:     start = --repo > PANOPTICON_REPO > 'gh repo view' (cwd);
          watch/poll = --repo > PANOPTICON_REPO > config.json .repo (never cwd).

Requires: gh (authenticated); CI triage reads builds with the Buildkite tools in your
Claude setup.
Bot activity is filtered by login denylist/pattern (extend via
PANOPTICON_BOT_LOGINS) and GraphQL __typename==Bot.

Env: PANOPTICON_DIR, PANOPTICON_REPO, PANOPTICON_GH, PANOPTICON_BOT_LOGINS,
     PANOPTICON_AUTOFIX, PANOPTICON_CLONE, PANOPTICON_WORKTREE_DIR,
     PANOPTICON_MAX_JOBS, PANOPTICON_FIX_MODEL, PANOPTICON_REVIEW_MODEL, PANOPTICON_AUTOREVIEW,
     PANOPTICON_AUTOQUEUE, PANOPTICON_MUX_BACKEND (auto [default] | pty | rex),
     PANOPTICON_REX_SESSION (the Rex session job tabs open in),
     PANOPTICON_STALL_TICKETS, PANOPTICON_AGENTBUS,
     PANOPTICON_BEG_SEND (direct [default] | draft), PANOPTICON_TODAY (YYYY-MM-DD
     "today" override for beg guards), PANOPTICON_MUX_CMD / PANOPTICON_BEG_CMD (test seams),
     PANOPTICON_COLLECT_CMD (facts-JSON override / test seam),
     PANOPTICON_WORKTREE_CMD (worktree-list override / test seam),
     PANOPTICON_DISPOSITION_CMD, PANOPTICON_NOTIFY,
     PANOPTICON_NOTIFIER (auto [default: rex in a Rex terminal, else
     terminal-notifier, else osascript] | rex | terminal-notifier | osascript | none),
     PANOPTICON_COLOR,
     PANOPTICON_HYPERLINKS, PANOPTICON_PADDING, PANOPTICON_DEBUG.
`

func Main() {
	args := os.Args[1:]
	mode := "start"
	if len(args) > 0 {
		mode = args[0]
	}
	if mode == "--help" || mode == "-h" || mode == "help" {
		fmt.Printf(usage, tui.KeyReference(88), builtInProviders())
		return
	}

	var rest []string
	if len(args) > 1 {
		rest = args[1:]
	}

	// __ticketing runs a compiled-in ticketing provider's own command (its Env.Self, e.g.
	// a hook it puts in front of an agent session): hidden, and it needs none of the setup
	// below.
	if mode == ticketing.HiddenCommand {
		if len(rest) == 0 {
			fmt.Fprintln(os.Stderr, "panopticon: "+ticketing.HiddenCommand+" needs a provider name")
			os.Exit(2)
		}
		os.Exit(ticketing.RunCommand(rest[0], rest[1:], os.Stdin, os.Stdout, os.Stderr))
	}

	// atc is air traffic control for the machine's Claude Code sessions (see internal/atc).
	// Its hook runs on every tool call of every session, so it too skips the setup below.
	if mode == "atc" {
		os.Exit(atc.Main(rest, os.Stdin, os.Stdout, os.Stderr))
	}

	// worktrees needs none of the PR-watcher setup (gh check, App, notifier).
	if mode == "worktrees" {
		os.Exit(wtcli.Run("panopticon worktrees", rest, os.Stdout, os.Stderr))
	}

	// gh is a hard dependency for the gather modes unless the facts-JSON override
	// (PANOPTICON_COLLECT_CMD) is supplying data. Fail clearly at startup.
	if mode == "start" || mode == "watch" || mode == "poll" {
		if os.Getenv("PANOPTICON_COLLECT_CMD") == "" && !core.GhAvailable() {
			fmt.Fprintln(os.Stderr, "panopticon: gh not found on PATH — install and authenticate GitHub CLI (or set PANOPTICON_GH / PANOPTICON_COLLECT_CMD)")
			os.Exit(1)
		}
	}

	a := core.NewApp(isTerminal(os.Stdout), false)
	// Stall tickets live on agentbus, through its CLI; core knows only the interface.
	a.StallStore = agentbus.New(agentbus.Bin())
	if a.NotifierErr != nil {
		fmt.Fprintf(os.Stderr, "panopticon: %s\n", a.NotifierErr.Error())
		os.Exit(1)
	}
	if a.ConfigErr != nil {
		fmt.Fprintf(os.Stderr, "panopticon: %s\n", a.ConfigErr.Error())
		os.Exit(1)
	}
	if a.Notifier.Name() == core.NotifierNone && os.Getenv("PANOPTICON_NOTIFIER") != core.NotifierNone {
		fmt.Fprintln(os.Stderr, "panopticon: warning — not in a Rex terminal and neither terminal-notifier nor osascript found; notifications disabled (report-only).")
	}

	var code int
	switch mode {
	case "start":
		code = a.RunStart(rest)
	case "watch":
		code = tui.RunWatch(a, rest)
	case "poll":
		code = a.RunPoll(rest)
	case "stop":
		code = a.RunStop()
	case "jobs":
		code = a.RunJobsList(rest)
	case "cancel":
		code = a.RunCancel(rest)
	case "stalled":
		code = a.RunStalled(rest)
	case "hold":
		code = a.RunHold(rest)
	case "unhold":
		code = a.RunUnhold(rest)
	case "holds":
		code = a.RunHolds(rest)
	default:
		fmt.Fprintf(os.Stderr, "panopticon: unknown mode '%s' (expected: start | watch | poll | stop | jobs | cancel <n> | stalled | hold <pr>... | unhold <pr>... | holds | worktrees | atc)\n", mode)
		code = 1
	}
	os.Exit(code)
}
