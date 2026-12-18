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
          Bounded with --ticks N / --once. The top line is a TAB BAR with two tabs:
          Tracker (the PR dashboard) and Jobs (the mux terminal-multiplexer). Switch with
          1 (Tracker), 2 (Jobs), tab/shift+tab (cycle), or t (Jobs, back-compat); the
          active tab is highlighted and both labels carry an amber ●N attention badge =
          jobs that are running / needs_input / ready_review / failed. The Tracker tab has
          three sections — SELF PRs, 💬 responses, 🔁 commits — below a pinned header; the
          pinned status line also shows 'sessions: N live' (live muxed job sessions; 0 when
          idle). SELF PRs is PINNED OPEN: always a full panel with its rows, and no unseen
          badge. Each SELF row is TWO LINES: title + status, then a dimmed second line with
          the local worktree directory for the PR's branch (from 'git worktree list' in
          --clone/PANOPTICON_CLONE, matched by headRefName; '(no worktree)' when none / no
          clone), followed once scanned by its worktree state ('· in-use: …', '· wip: …',
          '· parked'; see 'panopticon worktrees -h'); a stalled PR adds a third, amber line
          with its reasons (see Stalled PRs below). The other two are an ACCORDION —
          each collapses to a one-line title bar (a ▸ disclosure + an unseen '(N new)'
          badge), and at most ONE of them is expanded (a
          full panel with a ▾ disclosure and a row cursor) at a time; so SELF's rows and one
          expanded collapsible's rows can show together. A two-level cursor drives it: in
          SECTION focus (no collapsible open) ↑/↓ (k/j) move the section highlight and
          →/enter enters ROW focus on it (opening a collapsible; SELF is already shown, so
          this just adds the row cursor) (←/esc is a no-op — quit is q/ctrl+c); in ROW focus
          ↑/↓ move the row cursor (auto-scrolls it into view) and ←/esc exits (collapsing a
          collapsible; SELF's rows stay). The row-focused panel shows its row-action keys on
          their own row at its bottom-right. Per-row actions by panel: SELF — space toggle
          review-beg · g start a job session for the PR now (G forces past a hold) · h
          hold/unhold (a held PR takes NO auto-remediation and is not auto-queued; drafts are always held) · enter
          (or n) open the PR URL; 💬/🔁 — enter (or n) open the PR URL. n is the universal
          opener on every panel. A held or draft SELF row is marked ✋; a job's live status
          shows inline on its SELF row (and in full on the Jobs tab).
          Global keys work regardless of focus:
          B beg now (manual override) · d beg-review panel · J tickets panel ·
          r refresh · s settings · 1/2/tab switch tabs · t Jobs tab ·
          e collector-error panel · h/? help · q quit — the last row of the body
          right-justifies r/B/s/h/q alongside the scroll position. (h is help EXCEPT when
          the SELF panel is row-focused, where it holds the focused PR; ? is always help.) The scroll wheel,
          PgUp/PgDn (page), and Home/End (top/bottom) only scroll — they never move a
          cursor. Press h (or ?) for a full-screen help overlay listing EVERY key
          binding + the glyph legend (dismiss with h/?/esc/q); when taller than the
          window it is itself scrollable (↑/↓ k/j · PgUp/PgDn · Home/End · wheel). On a gather failure the
          header shows a compact 'collector: ERROR (e)'; press e for the full
          diagnostics (reason + gh command + stderr) in a separate panel.

Jobs tab (2 / tab / t): each remediation job IS an interactive muxed session. A left
side-list shows the MERGED live-sessions ∪ detached-jobs list, each joined with its
JobStore artifact (per row: #<n>/kind, a live ●/exited ○ glyph, an unread • dot, and the
folded status — ⏸ needs input / 📄 ready / ✅ pushed / ⚠ failed). A DETACHED job — a
stored job with NO live session (a pre-restructure job, or one whose session died / a
prior panopticon exited) — shows as a dim ◌ … detached row below the live ones, so a
stranded job is never invisible and can be cleared or resumed in-app. A right primary
panel renders the focused session's real TUI (PTY + x/vt emulator) with the PR status
line (#num  title  review/merge/flags) above the emulator. Sessions are AUTO-CREATED as
PRs become eligible (autofix confirm/auto — queued in the background, never stealing
focus; the tab badge lights up) or started by hand with g on a Tracker SELF row; the
empty-state explains this. LIST focus: ↑/↓ select · enter/→ on a live row focuses the
terminal, on a detached row RE-ATTACHES it (claude --resume — the row becomes live; a
detached job with no session id is a no-op, clear it with x) · p push (inject a push
instruction into the session) · x clear a terminal job / kill+drop a live one / remove a
detached job from the store (any state, terminal or stranded) · X clear ALL terminal jobs
(including detached ones) · + add a scratch $SHELL pane · 1/2/tab switch tabs · h/s/e open
the global overlays. TERMINAL focus: every key & mouse event forwards to the session
(including 1/2/tab — return to LIST focus first to switch tabs, and esc, which the
session receives like any other key); the leader ctrl+b returns to LIST focus. ctrl+q
returns to the Tracker tab (sessions keep running); quitting panopticon kills them all.

Settings (s): a full-screen overlay of editable runtime preferences — interval,
autofix, beg-send, max jobs, model (claude --model for job sessions), auto-review
(on | off), review model, tickets (the ticketing provider: off, a compiled-in one, or
exec), auto-queue (on | off), stall tickets (on | off), color, notifications, padding,
clone (the local clone read for SELF worktree dirs; repo is shown read-only), and then
the active ticketing provider's own settings, if it has any. ↑/↓ (k/j) move the
selection; ←/→ (or enter) change the selected value (enums cycle, toggles flip,
numerics step; clone opens a text editor — →/enter, type a path, Enter to save, empty
to disable, Esc to cancel). Every change applies to the live app
immediately AND is persisted to config.json. Startup precedence is env > config.json
> built-in default: an env var (e.g. PANOPTICON_AUTOFIX) still wins at launch, but
absent that, the value you last set in this screen is restored.
          Mouse: the scroll wheel page-scrolls the body; click a SELF PR's [ ]/[x]
          checkbox (SELF is always shown) to flag/unflag it for a review request
          (mouse capture is on, so native click-to-select needs a modifier, e.g.
          Option-drag in Warp).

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
  poll    One-shot for cron/logging: gather -> render -> notify -> persist. Silent on
          steady state. Remediation jobs are interactive muxed sessions (watch only), so
          poll dispatches none. Records merged SELF PRs with the ticketing provider
          for the next watch, without running its work; one the provider can't take
          waits in $PANOPTICON_DIR/tickets-pending.json for the next poll or watch.
          Honors the beg clock trigger by REPORTING how many PRs are beg-eligible
          (review & send them in 'watch' with d) — poll never composes or sends (no
          interactive reviewer in cron; drafts are ephemeral and auto-send is disabled).
  stop    Remove the '# panopticon-watch'-marked cron entry (or say how).

Auto-remediation (SELF PRs only; kinds: rebase, ci, feedback): a DIRTY merge state
dispatches a rebase/resolve session; a failing check dispatches a CI triage session
(via the buildkite MCP — fixes if related, retries the pipeline if unrelated/flaky);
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
A HELD PR (h in the SELF panel) and a DRAFT PR are skipped entirely — no rebase, ci,
or feedback job is ever dispatched for them regardless of updates, and they are not
added to the merge queue (beg and notifications still work). Explicit holds persist in
$PANOPTICON_DIR/holds.json; drafts are auto-held without an entry. A PR whose worktree
is leased gets no job until the worktree is free; its row says the job waits. Leased
means: another Claude Code session holds it or a build is running in it (as 'panopticon
atc' sees it), or it is git-worktree-locked. Where ATC is not in use, any process with
its cwd inside the worktree leases it instead.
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

Requires: gh (authenticated); CI triage also needs the buildkite MCP server.
Bot activity is filtered by login denylist/pattern (extend via
PANOPTICON_BOT_LOGINS) and GraphQL __typename==Bot.

Env: PANOPTICON_DIR, PANOPTICON_REPO, PANOPTICON_GH, PANOPTICON_BOT_LOGINS,
     PANOPTICON_AUTOFIX, PANOPTICON_CLONE, PANOPTICON_WORKTREE_DIR,
     PANOPTICON_MAX_JOBS, PANOPTICON_FIX_MODEL, PANOPTICON_REVIEW_MODEL, PANOPTICON_AUTOREVIEW,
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
		fmt.Printf(usage, builtInProviders())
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
	default:
		fmt.Fprintf(os.Stderr, "panopticon: unknown mode '%s' (expected: start | watch | poll | stop | jobs | cancel <n> | stalled | worktrees | atc)\n", mode)
		code = 1
	}
	os.Exit(code)
}
