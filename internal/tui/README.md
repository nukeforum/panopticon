# internal/tui

The `watch` dashboard: a Bubble Tea program built on
[`internal/core`](../core/README.md). Bubble Tea owns window size, resize and
synchronized output; Lipgloss draws the panels; bubblezone hit-tests the
checkbox column; job sessions run either in the in-process PTY multiplexer
(`creack/pty` + `charmbracelet/x/vt`) or as Rex tabs. Nothing in `core` imports
this package; `main.go` calls `tui.RunWatch` for `watch`.

## Contents

- [Tabs](#tabs)
- [Keys: one table, the tip line and help](#keys-one-table-the-tip-line-and-help)
- [Tracker tab: pinned SELF + accordion + two-level cursor](#tracker-tab-pinned-self--accordion--two-level-cursor)
- [Help overlay (`h` / `?`)](#help-overlay-h--)
- [Settings screen (`s`)](#settings-screen-s)
- [Jobs tab (terminal multiplexer)](#jobs-tab-terminal-multiplexer)
- [ATC tab](#atc-tab)
- [Hosting job sessions in Rex](#hosting-job-sessions-in-rex)
- [Files](#files)

The beg-review panel (`d`) and tickets panel (`J`) are described with their
features in [../core/beg.md](../core/beg.md) and [../../ticketing/README.md](../../ticketing/README.md).

## Tabs

The top rendered line is a **tab bar**: **Tracker** (the PR dashboard),
**Jobs** (the [mux terminal-multiplexer](#jobs-tab-terminal-multiplexer)) and
**ATC** (the [air traffic control board](#atc-tab)). Switch with **`1`**
(Tracker), **`2`** (Jobs), **`3`** or **`a`** (ATC), **`tab`/`shift+tab`**
(cycle), or **`t`** (Jobs, back-compat). The active tab is bold+reversed, and
the Tracker and Jobs labels carry an amber **`●N`** attention badge = the
number of jobs that are `running` / `needs_input` / `ready_review` / `failed`.
The global overlays (`h`/`?` help, `s` settings) open from any tab; switching
tabs never tears mux sessions down. Under [Rex](#hosting-job-sessions-in-rex)
there is no Jobs tab: the bar shows Tracker and ATC, `2` and `t` do nothing,
and `tab` goes between the two.

## Keys: one table, the tip line and help

Every key is a row of one table, `bindings` in `bindings.go`: its keys (the
`msg.String()` values the handlers match), its label, where it works (a
`keyCtx` bit per place: the Tracker's SECTION focus and each row kind, the Jobs
tab's LIST and TERMINAL focus, the ATC tab and its filter typing, and each
panel), the host it needs (the built-in Jobs tab, or Rex), its help text and
help section, and its tip. Three things are drawn from it:

- **The tip line.** The last row of every screen, at the same place on each
  (`pinFooter` pads or cuts the screen above it), lists the keys that work
  where the next key goes (`keyContext`, which follows `Update`'s dispatch
  order). A binding's tip can depend on the selection: `h hold` / `h unhold`,
  `x kill` / `x clear` / `x remove` on the Jobs tab, `g` only while it would
  start (or, under Rex, focus) a job, `d` only while drafts wait, `c` only
  while merged rows are pinned, `e` only while the gather fails. The tickets
  panel adds the keys the selected item offers. On the left the line carries
  the scroll position where the screen scrolls, or, where nothing else shows
  it, what the last key did. When the line is too narrow, whole entries are
  dropped, lowest priority (`prio`) first; help, quit and close go last, and
  the status is cut (at a word) before they are. Order on the line: this
  place's keys, then the ones that work everywhere (tabs, settings, refresh),
  then leaving.
- **The help overlay** (`helpPanel`, `help.go`): each section's short account of
  a topic, then the bindings of its group this run's host has.
- **`panopticon --help`**'s key list (`KeyReference`): every binding by section,
  with the ones a host lacks marked.

To add a key, handle it, then add its row to `bindings`.
`keytable_test.go` reads the handlers' source (`case "x"`, `key == "x"`,
`msg.Code == 'x'`, `ctrl+x`) and fails when a handled key has no binding for
the places that handler serves, or a binding claims a key no handler there
reads; a new `handle…Key` function must be added to its `handlerCtx`.
`tips_test.go` checks the tips per place and selection, that each offered key
does something when pressed there, and the narrow-width rules.

## Tracker tab: pinned SELF + accordion + two-level cursor

The Tracker body has three sections — **SELF PRs**, **💬 responses**, **🔁
commits** (see [core concepts](../core/README.md#core-concepts) for what each
lists and the glyph legend). **SELF PRs is pinned open**: it always renders as
a full bordered panel (`▾` disclosure) showing its rows, titled with their
count (`▾ SELF PRs (3)`, `(0)` when there are none), and carries **no**
`(N new)` badge (it's always visible, so "unseen" is meaningless). The other
two are an **accordion**: each collapses to a compact one-line title bar (`▸`
disclosure + an unseen `(N new)` badge), and at most **one** of them is
**expanded** at a time — so SELF's rows and one expanded collapsible's rows
show together.

Each **SELF PR row is two lines** (three when [stalled](#stalled-indicator)): the checkbox + title + status cluster on
the first (the cluster's merge slot and its next-step tag depend on the
settings — `🚂` for a PR auto-queue sends, `⏳` / `👉` for a job panopticon will
or will not start; see [Row status](../core/README.md#row-status-what-happens-next)), and a **dimmed second line showing the local worktree directory**
for the PR's branch — resolved each tick from `git worktree list` in the
configured clone (`PANOPTICON_CLONE` / `--clone` / the settings-screen
`clone` field), matched by `headRefName`, with `$HOME` abbreviated to `~`. A
branch with no checked-out worktree (or no clone configured) shows `(no
worktree)`. After each successful gather a separate background command
classifies just those worktrees (the [worktree status](../wtstatus/README.md)
scan, limited to the SELF rows' paths, with each row's open PR standing in for
the `gh` lookup) and appends the state: `· in-use: process cwd: 812:claude`,
`· wip: 3 uncommitted file(s)`, or a bare `· parked`. Until the first result
arrives, the line shows the path alone. When the PR's job is waiting because
another process is working in its worktree ([leased](../core/jobs.md)), the
state is replaced by `· busy, job waits: in use by session android-c9` (or,
where ATC is not in use, `process cwd: 812:claude`). The
classification runs separately because `git status` in a large repo's
worktrees takes seconds, and the PR refresh shouldn't wait for it.

### Stalled indicator

A SELF PR the last gather found **stalled** (green, approved, still not
mergeable and quiet for 1h; see [../core/stalled.md](../core/stalled.md)) gets
`⌛ stalled <idle>` at the end of its status cluster and a **third, amber
line** under the worktree line listing its blockers as `who - what`:
`stalled [agent can act]: user - fix or answer coderabbitai's finding on
B.kt; aadams_life360 - answer your CODEOWNERS ask (ownership change) (x8)`,
or `stalled [waiting on people]: …` when every blocker waits on a person or
on the user's own decision. The tag comes first so a truncated line keeps it;
blockers that read the same are shown once with `(xN)`. A verdict without
blockers (one from before they existed) shows its reasons instead:
`stalled: <reason>; <reason>…`, with `(held only by scripts and review bots)`
when nothing waits on a person. The line is truncated to the panel width. A PR that isn't stalled has neither. Both come from
`core.StallBadge` / `core.StallDetail` (the decision lives in core; this
package only places them, in `stall.go`). The verdicts are computed with the
gather, off the UI thread, together with the stall-ticket upkeep when that
setting is on; a failed upkeep, a `stalled.json` that couldn't be written, or
blockers that couldn't be read (`stall blockers: …`; the verdicts still show),
shows on the status line. A failed gather keeps the last verdicts, like the
rest of the table. The help overlay's legend explains the glyph.

**Two-level cursor.** In **SECTION focus** (no collapsible open) `↑`/`↓`
(`k`/`j`) move the section highlight and `→`/`enter` enters **ROW focus** on
the highlighted section (opening a collapsible — collapsing any other; SELF
is already shown, so this just adds the row cursor); `←`/`esc` is a no-op
here (quit is `q`/`ctrl+c`). In **ROW focus** `↑`/`↓` move the row cursor
(auto-scrolling it into view) and `←`/`esc` exits row focus — collapsing a
collapsible back to a bar, or (for SELF) just dropping the row cursor while
its rows stay. Only the row-focused section shows the `> ` row cursor. The
[tip line](#keys-one-table-the-tip-line-and-help) shows the focused row's keys.

Per-row actions, by row-focused panel:

- **SELF:** `space` toggles the [review-beg](../core/beg.md) flag on the
  focused PR (opens the channel prompt on flag-on) · **`g`** starts a job
  session for the focused PR **right now**, regardless of eligibility
  (**`G`** forces past a hold) — it runs on the Jobs tab and lights the badge
  (you stay on the Tracker) · **`h`** holds/unholds the focused PR · `enter`
  (or `n`) opens the PR's URL.
- **💬 / 🔁:** `enter` (or `n`) opens the focused PR's URL (read-only
  otherwise, except `p`/`x` on a 🔁 row's review job under
  [Rex](#hosting-job-sessions-in-rex)).

Opening a URL uses `PANOPTICON_OPEN_CMD` when set (runs `bash -c "<cmd>
<url>"`), else the OS opener (`open` on macOS, `xdg-open` elsewhere).

**Global keys** work in either focus: `B` beg now (manual override) · `c`
clear the pinned merged/closed rows · `d` beg-review panel · `J` tickets panel ·
`r` refresh · `s` settings · `1`/`2`/`3`/`tab` switch tabs (`t` Jobs, `a` ATC) · `e`
collector-error · `h`/`?` help · `q` quit. **`h` is context-sensitive:** it
holds the focused PR only when the SELF panel is row-focused, and opens help
everywhere else; **`?` always opens help**. `h` changes only that PR's entry in
`holds.json`, and the model re-reads the file every second and before each
dispatch, so holds set with `panopticon hold` / `unhold` while `watch` runs are
kept and honored (see [jobs.md](../core/jobs.md)). (Clearing jobs — `x`/`X` — and
pushing — `p` — live on the [Jobs tab](#jobs-tab-terminal-multiplexer).)

**Pinned merged/closed.** A SELF/OTHERS PR that merges or closes shows as a dim
`🔀`/`🚪 #n title (dropped)` row above the sections, marked `(pinned until
cleared)`. These rows stay **pinned** across ticks and restarts
(`$PANOPTICON_DIR/dropped.json`) until you press **`c`** (on the tip line while
there are any). (The OS notification still fires once, on the tick it drops.)

**Live-session indicator.** The pinned status line ends with `sessions: N
live` — the number of remediation sessions currently running (`0` when
idle). Cancelling or clearing an active job (`x`) kills its underlying
process.

**Scrolling.** The pinned header (tab bar, title, status) stays fixed; the
sections below form one scrollable body clipped to the window height, above
the tip line, which starts with `▲`/`▼` and the visible row span when the body
is taller than the window. Scroll with the mouse **wheel** (a full page, like `PgUp`/`PgDn`),
`PgUp`/`PgDn`, or `Home`/`End` — these move only the scroll offset, never a
cursor; `↑`/`↓` (`k`/`j`) are the sole cursor movers and auto-scroll the
focused row into view. Clicking a SELF checkbox still works while scrolled
(windowing runs before the mouse hit-test).

## Help overlay (`h` / `?`)

A full-screen overlay drawn from the [key table](#keys-one-table-the-tip-line-and-help):
a section per topic, each a short account and then its keys: the tabs, the
Tracker, a SELF row, the Jobs tab (built-in hosting only), what jobs do (their
kinds, `autofix`, the states, `p`, `x`/`X`, `panopticon jobs` / `cancel`), the
ATC tab, the settings (each one's explanation, from the settings screen), the
tickets panel, review-beg, built-in versus Rex hosting, and help and the
panels (with the mouse), then the glyph legend (`core.KeyBlock`, verbatim).
Keys the run's host lacks are left out. Dismissed with `h`, `?`, `esc`, or
`q`; `ctrl+c` still quits.
Height-clipped and independently scrollable (`↑`/`↓`/`k`/`j` ·
`PgUp`/`PgDn` · `Home`/`End` · wheel) when taller than the window; the
collect timer keeps ticking underneath while it's open.

## Settings screen (`s`)

A full-screen overlay of editable runtime preferences. `↑`/`↓` (`k`/`j`) move
the selection; `←`/`→` (or `enter`) change the selected value — enums cycle,
toggles flip, numerics step, and the free-text `clone` row opens a text
editor (`→`/`enter` to open, type a path, `enter` to save, empty to disable,
`esc` to cancel). Dismiss with `s`, `esc`, or `q`. Below the list, a
one-to-two sentence explanation of the currently-selected setting; the
[tip line](#keys-one-table-the-tip-line-and-help) leaves out `←/→` on a row
that does not change (`repo`).

| Setting | Type | Behavior |
| --- | --- | --- |
| `interval` | numeric | step ±60s, clamp `[60,3600]`; resets the countdown |
| `autofix` | enum | `off` → `confirm` → `auto` — see [AutoFix modes](../core/jobs.md#autofix-modes--panopticon_autofix) |
| `beg-send` | enum | `direct` → `draft` |
| `max jobs` | numeric | step ±1, clamp `≥1` |
| `model` | enum | `default` → `fable` → `opus` → `sonnet` → `haiku` — the `claude --model` new job sessions on your own PRs (and beg compose/send) start in; `default` passes no `--model`. A job keeps the model it started with, including on re-attach. A full model id from `PANOPTICON_FIX_MODEL` / `config.json` is honored but is not a step in the cycle |
| `auto-review` | toggle | on (default) / off — start [re-review](../core/jobs.md#re-review-of-others-prs-kindreview) sessions on others' PRs that got a commit since your last review/comment. Off stops new ones; a running one is left alone |
| `review model` | enum | `fable` → `opus` (default) → `sonnet` → `haiku`, for [re-review](../core/jobs.md#re-review-of-others-prs-kindreview) sessions on others' PRs only; set apart from `model` (`PANOPTICON_REVIEW_MODEL` / `config.json` `reviewModel`). There is no `default` step: unset means `opus` |
| `tickets` | enum | `off` → each compiled-in provider → `exec` (when `config.json` names a program): the [ticketing provider](../../ticketing/README.md) merged SELF PRs are reported to. Switching cancels the old one's running work and starts the new one; the choice is saved in `config.json` `ticketing.provider` |
| `auto-queue` | toggle | on (default) / off — add approved, unblocked SELF PRs that target the base branch (`config.json` `baseBranch`, default `main`) to the merge queue. See [Merge queue for approved PRs](../core/mergequeue.md) |
| `stall tickets` | toggle | off (default) / on — keep one agentbus ticket per [stalled](../core/stalled.md#stall-tickets) SELF PR: filed when it stalls, closed when it stops. Takes effect at the next gather (`config.json` `stallTickets`, `PANOPTICON_STALL_TICKETS`). The ⌛ indicator shows either way |
| `color` | toggle | on / off (affects rendering at once) |
| `notifications` | toggle | on / off |
| `padding` | numeric | step ±1, clamp `≥0` (affects rendering at once) |
| `clone` | text | the local clone read with `git worktree list` for SELF worktree dirs (and passed to remediation sessions). `→`/`enter` opens an editor; a leading `~` is expanded; empty disables it |
| `repo` | read-only | shown for reference |
| *(provider rows)* | enum | the active ticketing provider's own settings, labeled `<provider> <setting>`; each steps through the choices the provider gives, and the provider's new options are saved in `config.json` `ticketing.options` |

Every change is applied to the live app immediately (the next
gather/render/dispatch uses it) **and** persisted to `config.json` (atomic
temp+rename). At startup an exported env var still wins over the stored value;
see [startup precedence](../core/README.md#startup-precedence).

## Jobs tab (terminal multiplexer)

The **Jobs** tab (`2` / `tab` / `t`) is where **each remediation job IS an
interactive muxed session** — a real `claude --session-id <uuid>
--append-system-prompt "<contract>" "<seed>"` (new job) or `claude --resume
<id>` running under a **PTY** (`creack/pty`) with its output rendered by the
**`charmbracelet/x/vt`** terminal emulator, so the session's actual TUI
(colors, spinners, menus) renders inside panopticon. What starts a job, and
what the session is told, is in [../core/jobs.md](../core/jobs.md). (When
`watch` runs in a Rex pane, job sessions are Rex tabs instead and there is no
Jobs tab — see [Hosting job sessions in Rex](#hosting-job-sessions-in-rex).)

- **Auto-create (queue + badge).** On each collect tick, `dispatchJobs` feeds
  the unchanged `EligibleJobs` decision (holds / drafts / `MaxJobs` / per-PR
  priority) and creates a **background** muxed session per intent, added to
  the registry **without switching tabs** — the `●N` badge on both tab
  labels surfaces it. It tells `EligibleJobs` which jobs' sessions are live
  (`jobSessionLive`: a live registry session for the PR, or a recorded Rex
  tab), so a `needs_input` / `ready_review` job whose session has ended takes
  no `MaxJobs` slot ([jobs.md](../core/jobs.md#job-lifecycle)).
- **Layout.** A left **side-list** — the merged live-sessions ∪
  detached-jobs list (see below), one row each (`> ● #1234 rebase  📄
  ready`: the LIST cursor, a live `●` / exited `○` glyph, an unread `•` dot,
  and the folded artifact status — `⏸ needs input` / `📄 ready — steer/push`
  / `✅` / `⚠`) — beside a right **primary panel** rendering the focused
  session, with its PR status line (`#num title review/merge/flags`) above
  the emulator (a scratch shell shows none). Under the selected row, a
  [stalled job](../core/jobs.md#stalled-prs-kindstalled) lists who its PR
  waits on, from the session's last report (`↳ alice - approve`, at most 3
  and `↳ +N more`; `panopticon jobs` lists them all).
- **Detached jobs.** A **detached job** is a `jobs.json` entry whose PR
  number has **no live session** — a job whose session died, or one from a
  prior panopticon run. It renders below the live rows as a dim `◌ #1234
  rebase detached` row. `enter`/`→` **re-attaches** it (`claude --resume
  <id>` under a fresh PTY — a detached job with no session id is a no-op,
  clear it with `x`). `x` **removes** a detached job from the store
  regardless of state; `X` sweeps the **terminal** detached ones too.
- **Claude away at launch.** A job session that ends with exit code 127 or
  126 within 10 s of its launch, without writing a status, never started
  claude (an npm autoupdate was reinstalling it). It is launched again with
  the same command (same session id and seed, or the same resume) about every
  second, for up to `pluginkit.ClaudeStartWait` (1 minute) from the first
  launch, then ends as usual. Meanwhile the job stays running, shows as
  detached, and `enter` on it only says it is waiting. The same rule holds
  for Rex-hosted sessions (`relaunch.go`).
- **Status artifact sweep.** A watched session writes a JSON status to
  `PANOPTICON_STATUS_FILE`; a per-tick sweep folds `{glyph, summary, state}`
  onto the job. This is the sole status home — the side-list and the
  SELF-row inline glyph both read the folded `JobStore`.
- **Two-level focus.** **LIST** — `↑/↓` (`k`/`j`) select · `enter`/`→` on a
  live row focuses the terminal, on a detached row re-attaches it · **`p`
  push** (inject a `--force-with-lease` push instruction into the selected
  session's PTY) · **`x`** clear a terminal job / kill+drop a live one /
  remove a detached job (any state) · **`X`** clear ALL terminal jobs
  (including detached) · `+` add a scratch `$SHELL` pane · `1`/`2`/`3`/`tab`
  switch tabs · `h`/`?`/`s`/`e` open the global overlays (`q` does not quit
  here: `ctrl+q` first). The primary panel's top border says `LIST` or
  `TERMINAL`; the tip line names the selected row's keys (`enter` focuses or
  re-attaches, `x` kills, clears or removes), and shows what the last key did,
  as this tab has no other place for it. **TERMINAL** — every
  key & mouse event forwards to the session's PTY (**including** `1`/`2`/`tab`
  — return to LIST focus first to switch tabs — `esc`, and bracketed paste);
  the leader **`ctrl+b`** returns to LIST focus (`esc` is *not* a leader —
  the muxed TUI, e.g. Claude Code, relies on it, so it's forwarded).
  **`ctrl+q`** returns to the Tracker tab (sessions keep running); quitting
  panopticon kills all sessions.
- **Internals.** Per session: reader/drain/input/frame goroutines (emulator
  access serialized; input drain also forwards the emulator's DSR/DA
  auto-replies); only the focused session is re-rendered each frame (~40 Hz,
  damage-coalesced); resize applies to both the emulator and `pty.Setsize`;
  teardown SIGKILLs the process group.
- Test seam: `PANOPTICON_MUX_CMD` (a `bash -c <stub>` under the PTY instead
  of `claude`). `PANOPTICON_MUX_TRACE=<dir>` dumps raw PTY bytes, emulator
  logs and rendered frames per session, for debugging the terminal pipeline.

## Hosting job sessions in Rex

When `watch` runs in a Rex pane, each job session is started as a block in
Rex instead of in the in-process PTY multiplexer described above. Rex owns the
terminal, rendering, focus and lifetime, so **there is no Jobs tab**, and the
job keys move to the Tracker's SELF rows. Outside Rex nothing changes. The
`rex` CLI driver is `../core/rexmux.go`; the host that uses it is `rexjobs.go`.

`PANOPTICON_MUX_BACKEND` picks the backend:

| Value | Job sessions run |
|---|---|
| unset / `auto` | in Rex when `watch` runs in a Rex pane (`REX_BLOCK` set and confirmed with `rex whoami`), else in the PTY mux. If Rex can't be used (no `rex` CLI, Rex not answering, a stale inherited `REX_BLOCK`), the jobs go to the PTY mux and the startup message says why. |
| `pty` | in the PTY mux, even inside Rex. |
| `rex` | in Rex, even outside a Rex pane. If Rex can't be reached, `watch` refuses to start rather than fall back. |

Any other value is an error.

- **Where.** Job blocks go to the first of:
  1. the session named by `PANOPTICON_REX_SESSION`;
  2. panopticon's own session, when `watch` runs in a Rex pane;
  3. (`rex` only) a session labelled `panopticon-jobs`, created on first use.

  Each job gets its own tab, labelled `#<PR> <kind>`, opened without taking
  focus. (Split panes were tried and dropped: a column of jobs beside the
  dashboard halves into unusable sizes.)
- **Same command, same env.** The block runs the same `worktree -r … --
  claude …` / `claude …` command (and `PANOPTICON_MUX_CMD` stub) the PTY mux
  would, with the job env (`PANOPTICON_STATUS_FILE`, `PANOPTICON_SESSION_ID`, …)
  passed explicitly, since Rex starts blocks from the login shell's environment.
- **Record.** The job's block lives in `jobs.json` as `rexBlockId`, and the
  Rex session it was started in as `rexSession`. A non-empty ID means the
  session is running. Every later call (focus, push, close, liveness) is
  scoped to that session, so a block ID, which Rex resolves only within its
  session, still works when a later `watch` runs in a different session.
  A record that is cleared or replaced while it holds a block leaves the
  block on `rexOrphans` (see [jobs.md](../core/jobs.md)); every collect
  retries closing those (`retryRexOrphans`) until Rex reports each gone. A
  close that keeps failing is on the status line and in `panopticon jobs`.
- **Keys (SELF row; 🔁 row for a review job).** The tab bar and
  `1`/`2`/`tab`/`t` are gone, and the row's inline job glyph shows the job's
  state. A 🔁 row takes `p` and `x` only (review jobs start on their own).
  - `g` (`G` past a hold) starts a job. On a PR whose job is active, `g`
    instead focuses its tab, or resumes an ended session (`claude --resume`)
    in a new one.
  - `p` types the push instruction (for a review job, the post instruction)
    into the job's tab and presses Enter.
  - `x` closes the tab and clears the job.

  `panopticon cancel`, checked-off auto-clear and the clearing of a merged or
  closed PR's job also close the tab. If the
  close fails, the status line says so (after the "cleared" or "cancelled"
  note, not under it); a cancelled job keeps its block, and a cleared one's
  block goes on `rexOrphans` for the retry. With no
  Jobs tab, a `needs_input` question shows only in the job's own tab; the
  SELF row's glyph shows the state.
- **Exits.** panopticon follows `rex events` for its own hosting session. A
  block whose program exited 127 or 126 at once, before claude could start, is
  launched again in a new tab while claude is away (see *Claude away at
  launch* above); `g` meanwhile only says it is waiting. Otherwise, when a
  block's program exits, the status artifact is folded first. A job still
  queued/running/pushing after that is failed ("session exited (code N)
  without reporting a status"). If the event stream drops, it is restarted
  after 5s, and every hosted block is re-checked for exits missed in the gap.
  Rex sends no exit for a tab that is closed (by hand, say) rather than
  exited, so each dispatch tick also re-checks every job's block with `rex
  block ls` and ends the jobs whose block is gone, the same way: a waiting job
  keeps its state and frees its `MaxJobs` slot. A block whose check fails is
  kept.
- **Quitting keeps them.** Unlike the PTY mux, quitting `watch` leaves
  Rex-hosted sessions running. The next `watch` adopts every job whose block
  `rex block ls` still lists, and reconciles the rest as usual. If that check
  itself fails, jobs are left as they are and the startup message says so.
  Jobs adopted from another session are found and driven there, but their
  exits are not streamed; their status file is still folded every tick, and
  the dispatch tick's block re-check notices when their tab is gone.
- **Rex jobs seen from the PTY mux.** A `watch` on the PTY mux (outside Rex,
  or `pty`) leaves jobs running in Rex alone. Their Jobs-tab rows show
  `● #N kind (rex)` and count as live, and they are never failed as orphaned.
  `enter` and `p` on them refuse with a hint to run `watch` in a Rex pane.
  `x`, `panopticon cancel` and auto-clear close their Rex tab, when a `rex`
  CLI is available; `X` leaves the tabs of the jobs it clears to the next
  collect's retry, and without `rex` a cleared job's tab waits on
  `rexOrphans` until there is one. At startup and on each dispatch tick, with `rex`
  available, jobs whose Rex tab is gone are released and reconciled as usual.
  Without `rex`, they are left as they are and the startup message says so.
- **Notifications.** In a Rex pane, notifications go through Rex as well:
  panopticon writes them to its own pane as OSC 777, and Rex posts them as
  notifications from that pane. This follows from running in a Rex terminal, not
  from `PANOPTICON_MUX_BACKEND`. See [Notifications](../core/README.md#notifications).
- **Real-Rex test.** `PANOPTICON_REX_INTEGRATION=1 go test ./internal/core
  -run AgainstRealRex` drives a real Rex server in a throwaway session
  (launch, push, exit event, close).

## ATC tab

What [ATC](../atc/README.md) knows about the Claude Code sessions on this
machine, read-only. `o` opens ATC's web dashboard in the browser: `watch`
starts one when it starts unless one is already running, and `o` starts one
if it has gone since (press `o` again once it is up). First the board:

- a pinned summary: builds running against the limit, the module-build slot,
  free disk space with how fast it is falling, and when the board was read. When low disk space is holding
  builds back, a red `BUILDS HELD` line says why, and while a clean-up runs
  the line under it says how far that has got
- **BUILDS**: each running Gradle build, how long it has run, and the session
  holding its worktree; then who is waiting for a build slot and for how long
- **WORKTREES IN USE**: each worktree a session holds, when that session was
  last active, and who is waiting for it. Leases that have lapsed, or whose
  session is gone, are only counted in the heading; `l` lists them under the
  others, and `l` again hides them
- **EMULATORS**: each attached emulator with its AVD, host memory and uptime
  as last measured, who is using it, and `restart due` when it is over the
  recycling thresholds
- **MERGED, TO BE REMOVED**: worktrees of merged PRs that ATC has not removed
  yet, and why each is still waiting. Shown only when there are some
- **WHERE THE SPACE IS**: the folders ATC last measured, largest first, each
  with its change since the measurement before. Shown once there is one

Then what ATC's logs say happened lately (`atc.Env.History`):

- **WAITS IN LINE, LAST 24H**: per kind of resource (build slot, module-build
  slot, emulator, worktree), how many waits were granted and after how long on
  average, how many ended otherwise, and who is in line now
- **BUILD LIMIT**: why the tuner is leaving the limit where it is, by its
  latest sample, then its last few decisions: each raise with its reason, and
  each run of windows in which it held (`atcLimitRows`). A sample more than
  three minutes old is flagged: the tuner is probably not running
- **EMULATOR HISTORY**: one line per emulator (those attached, and any
  measured or restarted in the last 24 hours that has gone since): its memory
  over those hours as a row of bars (`memoryTrend`: each emulator on its own
  scale, blank where nothing was measured) with its size now and its range,
  and its last restart: when, why, how big it was and about how much that
  freed. Memory is recorded only while the web dashboard runs: with no record
  the section says so and draws no bars, and with one that has stopped it
  says when. The charts are on
  [the dashboard](../atc/README.md#seeing-the-board)
- **RECENT EVENTS**: the latest decisions in the event log, newest first
  (`atcEventRows`): denials, hand-offs and releases, grants and expiries from
  a line, limit changes, emulator restarts, disk state, clean-ups, merged
  worktrees. Routine lines (`acquire`, `queued`, `lane-build`, the
  `deny-build` of every build refused while the disk is short) are left out.
  `/` types a filter, which searches every line of the last thousand, routine
  ones included, whatever the case: `enter` keeps it, `esc` clears it. While
  it is typed, letters and digits go to the filter, not to the tabs; arrows
  still scroll, and `tab` still leaves

The board is read when the tab opens, every three seconds while it is shown
(`atcRefreshSeconds`), and on `r`. Reading it takes ATC's lock briefly and
writes nothing (`atc.Env.Snapshot`). The history is read apart from it, off
the UI goroutine and without the lock, when the tab opens (unless it was read
in the last thirty seconds), every thirty seconds while it is shown
(`atcHistorySeconds`), and on `r`: it reads
megabytes of logs, and every session's hook waits on the lock the board read
takes. Until the first read comes back the tab says `reading the logs…`.

Everything under the pinned summary scrolls as one (`atcScroll`): `↑`/`↓`,
`PgUp`/`PgDn`, `Home`/`End`. Lines wider than the window are cut.

The board's snapshot, taken on every collect as well, decides whether a PR's worktree is
[leased](../core/jobs.md) before a job is started in it. If ATC cannot be
opened, `watch` says so once at startup, the tab says it is not available, and
the lease check falls back to the process test.

When a SELF PR merges, `watch` also tells ATC which worktree has its branch
checked out (`mergedWorktrees`, `noteMergedCmd`), on the same tick that starts
the [ticketing](../../ticketing/README.md) record. ATC removes that worktree once nothing
uses it: see [Merged worktrees](../atc/README.md#merged-worktrees). `watch`
itself removes nothing.

## Files

```
model.go      Model + messages + NewModel/Init/Update (tick + collect dispatch) + tab switching + RunWatch
bindings.go   the key table (bindings), keyContext, the tip line (tips, fitTips) and pinning it to the window's foot (pinFooter)
help.go       the help overlay's sections and helpPanel, KeyReference for --help, helpRow/helpPara
keys.go       key/mouse routing, section/row navigation, hold toggle (context-sensitive h, via core.SetHolds), unseen tracking, help/error overlay keys
dispatch.go   Jobs-tab auto-create/manual start, artifact sweep, cancel-request apply, holds re-read, clearing checked-off jobs and those of merged/closed PRs (clearFinished), dropped sync
stalledjob.go stalled jobs' prstall tickets: the claim at start (a ticket another agent claimed stops the job), the outcome note at the end or when the job is cleared (oweStallNote), and x's memo (dropJob)
begflow.go    beg toggle/prompt, clock-driven beg compose/draft staging, d beg-review panel, B trigger
tickets.go    the ticketing provider: start/switch/stop, merged-PR Record (a failed one waits in core's tickets-pending.json, retried each tick while the provider runs and on its next start), Work off the UI thread (stale-result guard), J panel (items, actions), the provider's settings rows
queueflow.go  per-tick auto-enqueue (in-flight dedupe, attempt log prune/record, notify)
settings.go   settings overlay (keys, apply, persist, panel) + clone prompt
view.go       View/render/frame assembly, padding, scrolling, the tip line's scroll position, error panel
wtstatus.go   SELF-row worktree states: worktreeStatusCmd/Msg, classifySelfWorktrees, line suffix
stall.go      the stalled indicator on SELF rows (badge suffix, reasons line, help legend line) and the stall work's status-line note
frame.go      frame renderer (+ SELF beg checkbox column, beg-drafts and tickets header indicators, inline job glyph or next-step tag on SELF / 🔁 rows, ✋ held marker, shared prStatusLine)
mux.go        the Jobs-tab PTY/x-vt terminal multiplexer (session registry, side-list, primary panel, LIST/TERMINAL focus)
host.go       jobHost seam (where job sessions run) + hostFromEnv (auto/pty/rex + Rex session resolution) + ptyHost (the in-process mux; leaves Rex-hosted jobs alone)
rexjobs.go    rexHost: job sessions as Rex tabs — launch/push/close/focus/resume, startup adoption, exit-event handling, closing the tabs of cleared jobs (retryRexOrphans)
relaunch.go   both hosts: launching a job session again when it ended before claude could start (claude away during an npm reinstall)
atctab.go     the ATC tab: board read (atcCmd/atcSnapshotMsg) and history read (refreshATCHistory/atcHistoryMsg), keys (scrolling, events filter, lapsed-lease toggle, o for the web dashboard), atcLines (snapshot -> lines) and atcHistoryLines (history -> lines); reporting merged PRs' worktrees to ATC
```
