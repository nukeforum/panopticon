# Panopticon — Watch My PRs (Go / Bubble Tea)

Panopticon is a single-binary GitHub PR watcher with a stable full-screen TUI
(`watch`), a one-shot stdout mode (`poll`), a baseline `start`, and a cron
`stop`. On each tick it gathers PR facts **natively from `gh`**, derives the
tables/flags/notifications from a deterministic diff against the last snapshot,
fires desktop notifications (through Rex when it runs in a Rex pane), and persists state — so you get one dashboard that
tells you which of your own PRs need a rebase, are failing CI, or have review
feedback sitting in your court, plus which PRs you're reviewing that got new
commits. Optionally it can dispatch an interactive `claude` session per PR to
actually fix the problem (rebase the conflict, triage the CI failure, address
review feedback), which you watch and steer inside the same TUI. There is **no
model in the loop for the watch/poll ticks themselves** — those ticks are
effectively free and near-instant; a model is invoked only for an actual
remediation job.

It began as a port of the original `panopticon.sh` (kept in this directory as
a fallback, not on PATH) and keeps its subcommands, interval/repo resolution,
state/config schema, derive/notify logic, and cron behavior. Two things
changed from the bash version:

1. **Native gather.** Per-tick data collection is done directly with `gh`
   (previously a headless `claude -p` session). Everything the model produced
   was an expensive `gh` wrapper, so the model, its prompt, the JSON-repair
   pipeline, and the `PANOPTICON_COLLECT_MODEL` / `PANOPTICON_MAX_RETRIES` env
   vars are gone.
2. **Bubble Tea TUI.** `watch` is a Bubble Tea program, so the framework owns
   window-size/resize (`WindowSizeMsg`) and synchronized output. That fixes a
   rendering bug some terminals (e.g. Warp) had with the raw-ANSI bash
   version; no `--plain`/`--alt` toggle is needed anymore (both flags are
   still accepted on `watch` for backward compatibility, but are no-ops).

## Contents

- [Build & install](#build--install)
- [Quick start](#quick-start)
- [CLI reference](#cli-reference)
- [How data flows: gather → derive → render/notify/persist](#how-data-flows-gather--derive--rendernotifypersist)
- [Core concepts](#core-concepts)
- [Auto-remediation (Jobs)](#auto-remediation-jobs)
- [Review-beg (Slack review requests)](#review-beg-slack-review-requests)
- [Jira updates for merged PRs](#jira-updates-for-merged-prs)
- [Merge queue for approved PRs](#merge-queue-for-approved-prs)
- [The `watch` TUI](#the-watch-tui)
- [Worktree status (`panopticon worktrees`)](#worktree-status-panopticon-worktrees)
- [Configuration](#configuration)
- [Cron & hands-off running](#cron--hands-off-running)
- [Architecture](#architecture)
- [Module layout](#module-layout)

## Build & install

Requires Go 1.26+ and `gh` (authenticated). Dependencies (Bubble Tea,
Lipgloss, teatest, `x/vt`, `creack/pty`, bubblezone) resolve through the
normal module cache — see `go.mod` (module `panopticon`, go 1.26.5).

```bash
cd ~/tools/panopticon-src
go build -o panopticon .
# put it on PATH (this repo ships a symlink):
ln -sf ~/tools/panopticon-src/panopticon ~/tools/panopticon
```

The same module also builds the standalone `worktree-status` command (see
[Worktree status](#worktree-status-panopticon-worktrees)):

```bash
go build -o ~/tools/bin/worktree-status ./cmd/worktree-status
```

`~/tools/panopticon` is the PATH entry; the compiled binary lives beside this
README. The original `panopticon.sh` is retained as a fallback (not on PATH).

Run the test suite (fully hermetic — no network, fake `gh` / facts-JSON seam):

```bash
go test ./...
go test -race ./...   # must be race-clean (the mux PTY/emulator teardown is concurrent)
go vet ./...
gofmt -l .        # should print nothing
```

## Quick start

```bash
cd /path/to/your/repo         # or use --repo owner/name from anywhere
panopticon start              # pins the repo, writes config.json, baselines state
panopticon watch              # live dashboard (Ctrl-C to quit)
# — or, for hands-off cron logging instead of the live dashboard —
panopticon start              # prints the exact crontab line to add
```

## CLI reference

```
panopticon start [interval] [--repo owner/name] [--clone path] [--debug]
panopticon watch [--ticks N | --once] [--interval SECONDS] [--repo owner/name] [--debug]
panopticon poll  [--repo owner/name] [--debug]
panopticon stop
panopticon jobs
panopticon cancel <n>
panopticon worktrees [--repo PATH]... [--state STATE]... [--json] [--no-gh]
panopticon worktrees --gc [--gc-states merged,dead,dangling] [--apply]
panopticon --help
```

- **`start`** — resolve and **pin the repo**, write `config.json` (interval +
  repo + optional `--clone`, preserving any settings-screen fields already
  stored — see the [settings screen](#settings-screen-s)), print the
  cron/`watch` hint, and gather once to establish the baseline `state.json`.
  **No notifications** on baseline. Interval: raw seconds (`600`) or suffixed
  (`30s`/`10m`/`1h`), clamped `[60,3600]`, default 600. Repo resolution:
  `--repo` → `PANOPTICON_REPO` → `gh repo view` (cwd). Fails fast (no config
  written) if none yields a valid `owner/name`.
- **`watch`** — the live Bubble Tea dashboard. cwd-independent: reads the
  pinned repo from `config.json` (`--repo`/`PANOPTICON_REPO` win), never the
  working directory. Owns the timer; each tick gathers → derives → repaints →
  fires one notification per changed item → persists `state.json` →
  auto-dispatches any newly-eligible remediation jobs. A live countdown ticks
  each second between gathers. Runs until Ctrl-C, or bounded by `--ticks N`
  (`--once` = `--ticks 1`). `--interval` here is raw seconds (min 1), useful
  for testing. `--plain`/`--alt` are accepted but ignored (Bubble Tea owns the
  TUI).
- **`poll`** — one-shot for cron/logging, likewise cwd-independent. One
  gather → render full markdown tables to stdout (non-TUI, full URLs) →
  notify → persist. Silent on steady-state cycles. Color/OSC-8 links are
  TTY-gated so piped cron logs stay plain. `poll` never dispatches
  remediation jobs (those are interactive sessions, `watch`-only) and never
  composes or sends a beg draft — it only reports how many PRs are
  beg-eligible, for you to review in `watch`.
- **`stop`** — remove any `# panopticon-watch`-marked cron entry (or say
  how). A foreground `watch` is stopped with Ctrl-C.
- **`jobs`** — list remediation jobs from `jobs.json` (state + a one-line
  detail + a steer/push hint), for scripting or a quick look outside the TUI.
- **`cancel <n>`** — cancel PR `<n>`'s job. With no other panopticon
  running it marks the job cancelled in `jobs.json` directly. With a `watch`
  running, `watch` owns `jobs.json` and the live session, so `cancel` drops a
  `cancel-<n>.request` file instead; `watch` applies it on its next 1-second
  tick (stops the job's live session, marks it cancelled, persists) and
  `cancel` waits up to 5s for that, exiting non-zero if it isn't applied
  (the request stays queued). Behind a short-lived `poll`/`start` it waits
  up to 30s for the lock.
- **`worktrees`** — classify every git worktree and optionally clean up the
  finished ones; see [Worktree status](#worktree-status-panopticon-worktrees).
  It needs none of the PR-watcher setup: no pinned repo, no lock, and `gh`
  only for PR lookups (`--no-gh` skips them).

**One writer at a time.** `start`, `poll` and `watch` each take an exclusive
`flock` on `$PANOPTICON_DIR/panopticon.lock` (released automatically when the
process exits, however it exits). A second one refuses to run and names the
holder (`another panopticon is running (watch, pid N)`), so two writers can't
clobber `state.json` / `jobs.json`, double-fire notifications, or (two
watches) double-dispatch job sessions. `jobs` is read-only and takes no lock.

**Corrupt files stop the run.** A missing `state.json` / `config.json` /
`jobs.json` / `beg.json` / `holds.json` / `dropped.json` / `jira.json` / `queue.json` is a first run and
reads as empty. One that is *present but unparseable* makes `start`, `poll`,
`watch`, `jobs` and `cancel` refuse to run, naming the file. Read as empty, a
corrupt `state.json` would make every PR look new (a notification flood) and
lose merged/closed tracking, and the next save would destroy the evidence.
Repair the file, or `mv` it aside to start that file fresh.

If `watch`/`poll` cannot resolve a repo they fail fast and gather nothing:
`panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first`.
`gh` is a hard dependency for `start`/`watch`/`poll`: if it isn't on PATH (and
no `PANOPTICON_COLLECT_CMD` override is set), the CLI refuses to start.

## How data flows: gather → derive → render/notify/persist

Every tick runs the same pipeline, in `internal/core`, with no framework
dependency:

```
Gather()  →  Facts{prs: [...]}
    │
    ▼
Derive(facts, priorState, mergedClosed)  →  RenderModel{Table1, Responses,
    │                                        Commits, Notifications,
    │                                        DirtySelf, CIFailures,
    │                                        FeedbackSelf, State}
    ▼
RenderStdout() (poll)  /  RenderFrame() (watch TUI)   — draw the tables
FireNotifications()                                   — one notif per change
WriteState()                                           — persist state.json
EligibleJobs() → dispatch                              — watch only
```

### Native gather (the only collector)

`me` is resolved once via `gh api user --jq .login`. Then:

- **SELF (list, then batched GraphQL):** one heavy `gh pr list` over ~100
  PRs exceeds GitHub's GraphQL resource limits, so list numbers only:
  ```
  gh pr list --repo <repo> --author "@me" --state open --limit 1000 --json number
  ```
  then fetch every PR's detail **and** its `waitingFeedback` inputs in batched
  `gh api graphql` queries — **10 PRs per query, 3 queries in flight** — one
  aliased block per PR:
  ```
  sf<N>: repository(owner,name){pullRequest(number:N){
    number title url headRefName baseRefName isDraft reviewDecision mergeStateStatus updatedAt
    reviewThreads(first:100){nodes{isResolved isOutdated comments(first:1){nodes{author{login __typename}}}}}
    commits(last:1){nodes{commit{committedDate statusCheckRollup{contexts(first:100){pageInfo{hasNextPage}
      nodes{__typename ...on CheckRun{name status conclusion detailsUrl} ...on StatusContext{context state targetUrl}}}}}}}
    reviews(last:100){totalCount nodes{author{login __typename} submittedAt}}
    comments(last:100){totalCount nodes{author{login __typename} createdAt}} }}
  ```
  The batch size was measured against GitHub on 88 open PRs: 10/query ≈ 4s,
  25/query ≈ 6s, 50/query timed out, and all 88 in one query returned partial
  data with resource-limit errors. A PR whose check rollup has a second page
  (>100 contexts) has its checks (only) re-fetched exactly with `gh pr view <n> --json
  number,title,url,headRefName,baseRefName,isDraft,reviewDecision,mergeStateStatus,updatedAt,statusCheckRollup,reviews,comments`
  (gh pages every connection), so a failing check is never cut off. A listed
  PR the batch returns no data for fails the gather rather than being dropped.

  Per PR the CLI computes: `rd`=reviewDecision, `ms`=mergeStateStatus,
  `c`=comments.totalCount, `r`=reviews.totalCount, `lastReview`=max(reviews.submittedAt),
  `fails`=failing statusCheckRollup entries (name, else context), where a
  check is failing if it is a CheckRun with `status==COMPLETED` and
  `conclusion ∉ {SUCCESS,NEUTRAL,SKIPPED}`, **or** a StatusContext with
  `state ∈ {FAILURE,ERROR}` (legacy commit statuses — Buildkite pipelines
  commonly report this way; a PENDING/EXPECTED StatusContext or IN_PROGRESS
  CheckRun is not yet failing), `stale`=updatedAt older than 18h, `isDraft`,
  `branch`=headRefName (resolved to a worktree path on the SELF row's second
  line — see below), `base`=baseRefName (handed to job sessions),
  `myLastActivityAt`=max of my reviews/comments,
  `latestOthersActivityAt`=max of non-me, non-bot reviews/comments (the
  latest 100 of each carry the newest timestamps).

  `waitingFeedback` = **(any unresolved review thread —
  `isResolved==false`, ignoring `isOutdated==true` — with a non-bot,
  non-author author)** OR **(any non-bot human comment/review after the PR's
  last commit, excluding the PR's own author)** — i.e. feedback is sitting in
  your court. Bot authors are excluded via the bot detection below.
- **OTHERS:** `gh search prs --repo <repo> --state open --reviewed-by @me` ∪
  `--commenter @me` (`--json number,title,url,author`), unioned by number,
  minus self-authored. Every list call uses `--limit 1000` (GitHub search's
  hard cap; gh pages); a list that comes back full may be truncated, so the
  gather fails rather than let PRs past the cap read as merged/closed. Then a **single batched** `gh api graphql` query — one
  aliased `pr<N>: repository(owner,name){pullRequest(number:N){headRefName
  baseRefName isDraft reviews comments commits(last:1)}}` block per PR — yields, per PR,
  `myLastActivityAt` (author==me over reviews+comments), `lastCommitAt`
  (the last commit's `committedDate`), and the head/base branch and draft
  flag a [re-review job](#re-review-of-others-prs-kindreview) uses. Bot filtering does not apply to
  OTHERS.
- **Disposition** (merged/closed): `gh pr view <n> --repo <repo> --json
  state,mergedAt,title,url,baseRefName`, run only for stored PR numbers absent from the
  live set (stubbable via `PANOPTICON_DISPOSITION_CMD`). 🔀 merged / 🚪
  closed, notified and pruned. A PR whose lookup fails, or that is still
  `OPEN` (it only fell out of this tick's live set, e.g. search-index lag),
  is neither notified nor pruned: its stored state is carried forward and
  the lookup retried next tick, so a blip can't swallow a merged
  notification.
- **Transient retry.** Every `gh` call (including login and disposition)
  is retried up to twice (after 1s, then 3s) when its stderr looks like a
  network/server blip — connection reset/refused, timeouts, TLS handshake,
  DNS, HTTP 500/502/503/504, GitHub's "something went wrong while executing
  your query". Deterministic failures (auth, a bad query, a missing PR) fail
  immediately. A gather is still all-or-nothing once retries are exhausted.

Field shapes were verified against the installed `gh` (2.97.0) and the live
GraphQL API: `gh pr view` review/comment authors carry only `login` (which is why the
overflow fallback takes only checks from it — the batched path has
`__typename`, which is how e.g. `flip-ci` is recognized as a bot),
`mergeStateStatus` needs no preview header, `statusCheckRollup` entries are one of two shapes — a CheckRun
carries `__typename`/`status`/`conclusion`/`name`/`detailsUrl`, a
StatusContext carries `__typename`/`state`/`context`/`targetUrl` (no
status/conclusion) — the GraphQL author nodes carry `__typename`
("Bot"/"User"), and `pullRequest.reviewThreads.nodes` carry
`isResolved`/`isOutdated` plus the first comment's author.

#### Bot detection

An author is treated as automation if the GraphQL `author.__typename == "Bot"`
(where available), or its login is in the denylist, or its login matches the
bot pattern `(\[bot\]$)|((^|[-_])bot([-_]|$))` (catches `foo[bot]`,
`buildkite-bot_acme`, `deploy-bot`, …). The default denylist is
`coderabbitai`, `coderabbitai[bot]`, extensible
via **`PANOPTICON_BOT_LOGINS`** (comma-separated). Bot activity is excluded
from `latestOthersActivityAt` (so a bot never puts a SELF PR into the 💬
list); `rd`/`ms`/CI/`stale` stay bot-agnostic.

### How the CLI derives everything from the facts (`Derive`)

- `responseSinceMyComment` (SELF) / `commitsSinceMyComment` (OTHERS) from the
  timestamps.
- **Table 1** = SELF (review/merge/flags emoji from `rd`/`ms`/`stale`/`fails`,
  plus a 📝 draft glyph from `isDraft`); **💬** = SELF with
  `responseSinceMyComment`; **🔁** = OTHERS with `commitsSinceMyComment`.
- **Review glyph precedence:** `APPROVED→✅`, `CHANGES_REQUESTED→🔴` (a
  decision outranks the signal); otherwise `✉️` when `waitingFeedback`, else
  `👀` awaiting review. There is no "no decision yet" glyph distinct from 👀.
- **changed / new** (bright-green row) = diff each record vs prior `state`.
- **notifications** = one per changed item (🆕 opened, ✅/🔴/👀 review flip,
  🟢/⛔/💥/🟡 merge change, ❌ CI, 🕒 stale, 💬 reply/feedback, 🔁 new
  commit, 🔀/🚪 merged/closed) — fully CLI-derived from the diff.
  Steady-state fires nothing.
- **Effective `ms`** — UNKNOWN/empty live `ms` is replaced with the prior
  `ms`.
- **`state`** persisted = each record minus `title`/`url`, plus the derived
  `…SinceMyComment` booleans and effective `ms` — schema-identical to the
  bash version, so it interoperates with existing `~/.panopticon` files.
- `DirtySelf` / `CIFailures` / `FeedbackSelf` are the three remediation
  dispatch signals, and `ReviewOthers` (the non-draft 🔁 PRs) is the
  re-review signal — see [Auto-remediation](#auto-remediation-jobs).

## Core concepts

- **SELF vs OTHERS.** SELF = your own open PRs (`author:@me`); everything
  about review decision, merge state, CI, staleness, and draft status is
  computed for these. OTHERS = PRs you've reviewed or commented on but don't
  own; only "did a new commit land since my last activity" is tracked for
  these, and it is what dispatches a [re-review](#re-review-of-others-prs-kindreview).
- **Table 1 / 💬 Responses / 🔁 Commits.** Table 1 is the SELF panel — every
  row shows `#`, title, and a `[📝 ]<review> <merge> <flags>` status
  cluster. 💬 Responses lists SELF PRs where someone else has acted since
  your last comment/review (feedback sitting in your court). 🔁 Commits
  lists OTHERS PRs where a new commit landed since your last review activity
  (your review may now be addressed).
- **Glyphs.** The canonical legend, printed verbatim by `poll` and shown in
  the `watch` help overlay (`core.KeyBlock`):
  ```
  Key:
  review  ✅ approved · 🔴 changes requested · ✉️ waiting feedback · 👀 awaiting review
  merge   🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown
  flags   🕒 stale (≥18h) · ❌ failing CI · 📝 draft · ✋ held (no auto-remediation; drafts auto-held)
  marks   bright green = changed this cycle · muted row background = SELF PR associated with the focused Jobs row · 🔀 merged (dropped) · 🚪 closed/unmerged (dropped)
  ```
  (The "muted row background" phrase in the `marks` line is a holdover from
  an earlier rendering design; the current `watch` TUI actually surfaces a
  PR's job status as an inline glyph on its SELF row and in full on the Jobs
  tab, not a background tint — see [Auto-remediation](#auto-remediation-jobs).
  Everything else in the block is current.)
- **Merge/review state is bot-agnostic**; only the "is someone waiting on
  you" signals filter out automation (CodeRabbit, Danger, Buildkite bots).

## Auto-remediation (Jobs)

panopticon can dispatch an **interactive muxed session** (on the [Jobs
tab](#jobs-tab-terminal-multiplexer)) to remediate a **SELF** PR, or to
re-review an **OTHERS** PR; there is **no unattended auto-push** in the default
mode — you steer and push it with `p`. Three remediation kinds, at most one
dispatched per PR per cycle, in priority order **rebase > ci > feedback**, then
`review` for OTHERS PRs once every SELF kind has had its turn:

| Kind | Trigger | What the session does |
|---|---|---|
| `rebase` | effective (known, non-UNKNOWN) merge state is `DIRTY` | rebases the head branch onto base, resolves conflicts |
| `ci` | a failing check (see `checkFailing` above) | triages via the Buildkite MCP — fixes if related to this branch, retries the pipeline if infra/flaky |
| `feedback` | review decision `CHANGES_REQUESTED`, or `waitingFeedback` | runs the `/address-pr-feedback <PR#>` skill, as it is designed to run |
| `review` | an OTHERS PR (not a draft) got a commit after your last review/comment — the 🔁 list | starts with `review <PR URL>`; never commits or pushes, and posts its review per `AUTOFIX` |

Only SELF PRs are ever remediated; an OTHERS PR gets only a `review` job,
which never changes its branch. A session is created only on such an event
(never per tick).

**Held / draft PRs are skipped.** A PR that is **held** (press **`h`** on the
focused SELF row) or a **draft** takes **no** automated remediation — it is
excluded from `EligibleJobs` for every kind regardless of how it changes. The
effective predicate is `explicitlyHeld(pr) || pr.Draft`. Holding is scoped to
remediation dispatch and the [merge queue](#merge-queue-for-approved-prs): **beg and
notifications are unaffected**. Explicit
holds persist in `$PANOPTICON_DIR/holds.json` (atomic write, mirroring
`beg.json`); drafts are auto-held from the render model without an entry.
Both `watch` (live store) and `poll` (loads `holds.json` from disk) honor the
hold. A held or draft SELF row is marked **✋**.

**Delegated workspace — panopticon runs no git.** panopticon does not
reimplement git mechanics. It hands the session a high-level task + context
(repo `owner/name`, PR number, the failure specifics) and instructs it to
**set up its own isolated workspace the way your local environment does**
(your worktree tooling / dev conventions), do the work, and run git itself —
never touching your primary working checkout. panopticon detects, dispatches,
debounces, stores jobs, folds the agent-reported status artifact onto each
job, and renders the muxed session — you steer it and push with `p`. It
issues zero `git` commands itself.

**Launched in the PR's worktree.** When a clone is configured and the
`worktree` CLI is on `PATH`, every job session starts as `worktree -r <PR URL>
-- --session-id <uuid> --append-system-prompt "<contract>" "<seed>"`, run from
the clone. The CLI resolves the PR to its head branch (fork PRs included), finds
that branch's worktree or creates one under the shared naming convention, then
execs `claude` there. The contract tells the session to work in its cwd instead
of setting up a workspace. A
detached re-attach runs `worktree -r <PR URL> -- --resume <id>`, which
resolves to the same worktree. If the session reported a workspace that still
exists, the re-attach runs plain `claude --resume` there instead. Without a
clone, or without `worktree` on `PATH`, sessions start as plain `claude` and
set up their own workspace as described above.

**Optional clone hint.** `--clone <path>` / `PANOPTICON_CLONE` is recorded in
`config.json` and passed into the session prompt as a hint ("a local clone
may exist at …") and used as the session's cwd. It's **not required** — no
clone means the session sets up its own workspace from scratch. This is also
the only local git panopticon itself runs: a read-only `git worktree list`
lookup to resolve each SELF row's worktree directory for display (see below).

> A job is an **interactive muxed session** on the [Jobs
> tab](#jobs-tab-terminal-multiplexer) (`claude --session-id <uuid> "<seed>"`),
> auto-created in the background (queue + badge, never stealing focus). There
> is **no unattended auto-push** in the default mode — you steer/push a
> prepared session with `p`.

### AutoFix modes — `PANOPTICON_AUTOFIX`

| Mode | Behavior |
|---|---|
| `off` | never dispatch / auto-create a job |
| `confirm` (default) | the session's contract says **don't push until the user says so** (it reports `prepared`); you review and push it with `p` (or by telling the session) |
| `auto` | the contract lets the session push (`--force-with-lease`) when the change is ready; it reports `pushed` |

`AUTOFIX` gates **code pushes** (rebase resolves, CI code-fixes, feedback
changes) and **posting a re-review** identically; `off` disables all four kinds. A CI **retry** of an
unrelated/flaky failure is not a push and fires regardless of mode (it ends
terminally at `retried`).

### Job lifecycle

**One active job per PR**, a global cap `PANOPTICON_MAX_JOBS` (default 2),
and a **30-minute per-PR debounce** on re-dispatching a rebase/feedback job
after it went terminal (CI instead debounces by the *failing-check
signature* — it re-triages only when the set of failing checks changes, with
no time component).

An **interactive session** is created — `claude [--model <m>] --session-id <uuid>
--append-system-prompt "<contract>" "<seed>"` (model from the settings-screen
`model` row / `PANOPTICON_FIX_MODEL`, or for a re-review the separate `review model`
row / `PANOPTICON_REVIEW_MODEL`, recorded on the job so a re-attach resumes
in the same model; default = claude's normal default — a strong model, not haiku). Because a
person watches and steers every session, the two parts are kept apart:

- **`<seed>`** (`SeedFor`) is the task as you would type it: *rebase PR #N
  onto base*, *CI is failing on PR #N (builds …)*, or, for feedback, exactly
  `/address-pr-feedback <N>`.
- **`<contract>`** (`SystemPromptFor`) is what panopticon needs: the PR and
  job, where to work, the `AUTOFIX` push policy, and the status file. It goes
  in the system prompt, so it neither clutters the conversation nor lands in a
  skill's arguments. Claude stores it with the session, so a `--resume` keeps
  it (and would ignore a new one).

The session id is generated up front so a later run can `--resume` it. The
session overwrites a JSON status object in `PANOPTICON_STATUS_FILE` whenever
its state changes
(`{"status":"prepared|pushed|nothing_to_do|needs_input|failed","summary":…,"workspace":"<where it worked>","question":…,"pushed":…}`;
a `diff` field and synonyms such as `resolved` are still accepted) which the
per-tick artifact sweep folds onto the job:

- `resolved`/`prepared` (confirm) → job → `ready_review` (steer/push with `p`);
- `pushed` (auto, or after you push) → job → `pushed`;
- `nothing_to_do` (no conflict / failure already fixed / feedback already
  addressed — no change made; synonyms `noop`, `no_changes`, …) → job → `noop`
  (terminal, ✅ like `pushed`);
- `needs_input` → job → `needs_input`, question shown on the Jobs tab;
- `failed` → job → `failed`.

Jobs run **async** (they never block a `watch` tick). States: `queued →
running → (needs_input | ready_review | failed)`; `ready_review → pushing →
pushed` (you push a prepared session with `p`; or `auto` reports `pushed`
directly); plus `noop` (nothing to do), `retried` (CI) and `cancelled`. `cancel` marks the job
cancelled (via the running `watch`, which also stops its live session, when
one is up) — workspace teardown is delegated to the session / your worktree
tooling. Each job carries the PR's head and base branch (from the last
gather's `headRefName`/`baseRefName`), which the seed prompt names. The job store is `$PANOPTICON_DIR/jobs.json` (atomic; survives
restart). On startup, any job stuck `queued`/`running`/`pushing` with no
live session (its process died with a previous panopticon run) is
reconciled to `failed` so it stops masquerading as working.

**Checked-off jobs auto-clear.** A `pushed` or `noop` job keeps its ✅ for one
collect cycle, then the next artifact sweep clears it — job record, live
session and status file — exactly like `x` on the Jobs tab (the session you're
typing into in TERMINAL focus is kept until you leave it). A small memo
(`cleared` in `jobs.json`) is left so the PR can get a fresh session for
*new* activity rather than the lingering signal: a cleared **feedback** job
re-dispatches only once a human reviews/comments after that job started
(`CHANGES_REQUESTED` and unresolved threads outlive a push); a cleared
**review** job re-dispatches only once a commit lands after that job started
(a review you chose not to post leaves the 🔁 signal standing); a **noop ci**
job blocks the same failing-check signature; a **noop rebase** uses the
30-minute debounce from the clear. A pushed rebase/ci memo never blocks. The
status file is also removed whenever a new session starts, so it can't
inherit the previous session's report.

**Session timeout knob (currently not enforced).** `PANOPTICON_SESSION_TIMEOUT`
(default `15m`) is parsed and stored on the app config, but nothing in the
current code kills a session when it elapses — an interactive muxed session
simply runs until its child process exits or you kill it with `x` on the Jobs
tab. Treat this env var as reserved / a no-op for now rather than a real
per-session cap.

**Reliable status channel.** Each muxed session is given a
`PANOPTICON_STATUS_FILE` path and instructed to write ONLY its final JSON
status object there (it still narrates in its normal reply, which you read
live in the mux). The **per-tick artifact sweep** reads that file and folds
`{glyph, summary, state}` onto the job via a tolerant parse (fence-strip,
first-`{`..last-`}` slice, bounded brace-balance → `NormalizeStatus`). Absent
a status file the job simply keeps its current state. (The beg compose/send
sessions reuse the same tolerant parser, adding the `claude -p` envelope
`.result` fallback and a `$PANOPTICON_DIR/job-<n>-last-error.txt` diagnostic
on a total parse failure.)

**Forgiving status handling.** A session's final status is normalized:
ready-review synonyms (`resolved|fixed|prepared|done|complete|ready|ok|…`)
all collapse to `ready_review`; an unrecognized status with a `question` is
`needs_input`, with any `summary`/`diff`/`workspace` is `ready_review`; only
an explicit `failed` (or empty output) fails.

### CI triage (`kind:"ci"`)

When a SELF PR has a failing check, panopticon can dispatch a `kind:"ci"`
triage job. The SELF gather captures each failing check's Buildkite build
link (`statusCheckRollup[].detailsUrl` / `targetUrl`) and hands the URL(s) to
the session, which uses the **buildkite MCP** tools: `mcp__buildkite__get_build`,
`mcp__buildkite__read_logs`, `mcp__buildkite__get_failed_executions`,
`mcp__buildkite__list_builds`, `mcp__buildkite__retry_job`,
`mcp__buildkite__create_build`.

- **related** (branch's fault) → fixes it in its workspace, reports
  `{"status":"prepared","related":true,...}` → job `ready_review`. Code fixes
  obey `AUTOFIX` exactly like rebase.
- **unrelated** (infra/flaky) → writes a triage summary, **retries the
  pipeline**, ends `{"status":"retried","related":false,...}` → terminal
  state `retried` (no push — a retry never needs the push gate).
- **needs_input** at any point → parks the question on the Jobs tab.

This requires the buildkite MCP server configured in your Claude setup;
panopticon never calls Buildkite itself — the session does.

### Review-feedback remediation (`kind:"feedback"`)

When a SELF PR is `CHANGES_REQUESTED` or waiting on the author's feedback,
panopticon can dispatch a `kind:"feedback"` job whose first message is
exactly **`/address-pr-feedback <PR#>`**, so the skill runs as designed: it
assesses the feedback and presents a plan for your approval, implements what
you approve, replies to reviewers in the threads, then commits and pushes. The
only things panopticon adds are in the session contract (where to work, and in
`confirm` mode, don't push until you say so), plus the status file.

It reports `{"status":"prepared|needs_input|failed",...}` and follows the
same job-state mapping as rebase.

### Re-review of OTHERS PRs (`kind:"review"`)

When a PR you reviewed or commented on (but don't own) gets a commit after
your last review/comment — the condition that lists it under 🔁 — panopticon
dispatches a `kind:"review"` session whose first message is exactly
**`review <PR URL>`**. Drafts are skipped. It shares the job machinery: the
`MaxJobs` cap (SELF kinds are considered first each tick), one active job per
PR, the 30-minute terminal debounce, and the worktree launch (`worktree -r <PR
URL>` checks out the PR's head). It starts in its own model, the settings-screen
`review model` (`PANOPTICON_REVIEW_MODEL`, default `opus`), not the `model` your own PRs' jobs use.
The settings-screen `auto-review` row (`config.json` `autoReview`,
`PANOPTICON_AUTOREVIEW=0`) turns re-reviews off; it is on by default. Turning it
off stops new re-reviews from starting and leaves any running one alone.

The contract tells the session the PR is someone else's, so it must **never
commit to or push the branch**. Posting the review follows `AUTOFIX`: in
`confirm` it reports `prepared` and waits, and `p` tells it to post the review
(not to push); in `auto` it may post on its own. It reports
`{"status":"prepared|posted|nothing_to_do|needs_input|failed",...}`; `posted`
maps to the ✅ `pushed` state.

Posting a review moves your last activity past the last commit, so the PR
leaves 🔁 and gets no new job until its next commit. A review job that clears
without posting (`nothing_to_do`) leaves a memo that holds the PR off until a
commit lands after that job started.

The 🔁 panel shows each PR's job glyph after its title. Under Rex (no Jobs
tab) `p` and `x` work on a focused 🔁 row as they do on a SELF row.

### Inline job status glyphs

Table 1 (and, for a review job, the 🔁 list) shows an inline job tag for a PR with a job:

| Kind | queued/running | ready_review | other terminal |
|---|---|---|---|
| rebase | 🔧 rebasing | 📄 ready to review | |
| ci | 🔬 triaging | 🔧 fix ready to review | 🔁 retried (unrelated) |
| feedback | 💬 addressing feedback | 💬 feedback addressed — ready to review | |
| review | 🔎 re-reviewing | 🔎 review ready to post | ✅ review posted |
| (shared) | | | ⏸ needs input · ⬆ pushing · ✅ pushed · ✅ nothing to do · ⚠ failed · ✖ cancelled |

*(Beg no longer appears in the Jobs panel — its drafts live in the `d`
beg-review panel; the legacy beg-job glyphs `✍ composing` / `✉️ composed —
approve to send` / `📤 sending` / `✅ sent` render only for a stale
`kind:"beg"` entry left over in an older `jobs.json`.)*

## Review-beg (Slack review requests)

Flag your own PRs for a review request. Begging is **clock-driven**: every
collect tick automatically composes an eligible batch per channel into a
pending **beg draft**, which you review — **accept** (posts to Slack) or
**reject** (discard) — in a dedicated full-screen review panel. `B` runs the
same eligibility on demand; nothing is ever sent without your explicit
accept.

- **Checkbox column (SELF PRs).** Every SELF PR row starts with a checkbox:
  `[ ]` unflagged · `[x]` flagged (bright-cyan when color is on) · `[.]`
  already begged today (dimmed). Click it, or enter row focus on SELF
  (`→`/`enter`) and press `space` on the focused row.
- **Channel prompt.** Toggling a PR *on* opens a one-line prompt pre-filled
  with your last target (default `#code-review`). `Enter` flags it for that
  channel; `Esc` cancels and leaves it unflagged. Toggling *off* clears the
  flag entirely.
- **Clock trigger.** On every collect tick (and via `poll`, report-only), and
  on demand with **`B`**, panopticon computes the eligible set — flagged
  **AND** open **AND not APPROVED AND** last beg **not today**, **Mon–Fri**
  only (weekends refuse with a reason in the action bar) — via one shared
  predicate (`BegStore.ClockBatches`). Eligible PRs are grouped by target
  channel; each channel is **composed at most once per weekday** (the
  `lastBegOn` guard is stamped only on a successful post).
- **Compose → stage a draft.** Each eligible channel batch is composed via a
  headless `claude -p "/beg <channel> <urls>"` told to *compose only*
  (allow-listed to `Read` + `slack_search_channels`; **no** send tool),
  which writes the batched message + resolved channel to the status file.
  The result is staged as an **ephemeral beg draft** — one per channel, held
  in memory, **not** a `jobs.json` entry and **not** persisted. A channel
  that already has a pending draft (or a compose in flight) is not
  recomposed.
- **Draft-ready indicator + review panel.** When ≥1 draft is pending, the
  pinned header shows `beg drafts: N ready (d)`. Press **`d`** to open the
  full-screen beg-review panel: `↑`/`↓` move between drafts, **`a`/`enter`**
  POST the selected draft to its channel, **`x`** discard it, `PgUp`/`PgDn`
  scroll the message, `d`/`esc`/`q` close.
- **Accept posts.** Accepting reuses the existing send path (`SendBegJob`):
  on success each covered PR is stamped `lastBegOn = today` (the once/day
  guard), the draft is cleared. The send session deliberately does **not**
  invoke `/beg`, so that skill's send-approval hook never registers and
  cannot hang the headless session. Default is **direct**
  (`slack_send_message`, posts immediately); set `PANOPTICON_BEG_SEND=draft`
  for the hook-safe fallback (`slack_send_message_draft` lands a Slack draft
  you send by hand). **Reject** just discards the draft — no `lastBegOn`
  stamp.
- **Auto-clear on approval.** Each tick, any flagged PR whose review decision
  is now `APPROVED` has its flag cleared (`ClearApprovedBegs`).
- **Persistence.** Flags live in `$PANOPTICON_DIR/beg.json`
  (`{"flags":{"<pr>":{"target","lastBegOn"}},"lastTarget"}`), written
  atomically — never in `state.json`. `PANOPTICON_TODAY` (`YYYY-MM-DD`)
  overrides "today" for the guards so tests are deterministic.

## Jira updates for merged PRs

When one of your (SELF) PRs merges, `watch` brings the Jira ticket named in its
title up to date: it moves the ticket to **Done** and fills in the **Fix
Version** if Jira left it empty. The settings-screen `jira` row
(`config.json` `jiraApproval`, `PANOPTICON_JIRA_APPROVAL`) picks how:

- **`auto` (default):** the update is applied right away. A write that does
  not go through, because Barndoor holds it for approval or refuses it, falls
  back to approval in the Jira panel.
- **`approve`:** nothing is written to Jira until you approve it in the Jira
  panel.

The parts of the flow:

- **Which ticket.** Only the leading bracketed key of the PR title, per the
  title convention: `[MOB-12345] …` → `MOB-12345` (`JiraKeyFromTitle`). A
  merged PR with no leading `[KEY]` is listed as *skipped* with that reason.
  Closed (unmerged) PRs and OTHERS PRs are ignored. SELF comes from the PR's
  last stored record, since a dropped PR is no longer in the live facts.
- **What the ticket needs.** On the tick that detects the merge, a headless
  `claude -p --model haiku` session reads the ticket through the **Barndoor**
  gateway (`atlassian-official`, `life360.atlassian.net`) and works out:
  - a `transitionJiraIssue` to Done, if the ticket is not already Done and a
    transition goes *directly* to Done. Otherwise the summary names the
    current status and the status is left alone;
  - an `editJiraIssue` setting `fixVersions`, only if it is **empty**, the PR
    merged into `develop`, and exactly one unreleased project version matches
    the predicted next cut. The prediction is read from the clone's
    `origin/develop` version file, as the which-version skill does: iOS
    `BuildNumber.xcconfig` `MY_BUNDLE_SHORT_VERSION`, else Android
    `gradle.properties` `life360.versionName`, as `major.minor.0`. It needs a
    configured `clone`, and it reflects that clone's last fetch.
- **Auto session (`auto`).** That session runs the writes itself. It may not
  confirm a write Barndoor holds: it reports any write that did not go through
  as *held*, with its exact tool and `tool_args`, and the update becomes a
  plan awaiting your approval (*needs your approval: …*). An update where
  every write ran, or nothing needed changing, is *done*. Its summary is
  announced on the status line.
- **Prepare session (`approve`).** That session is read-only. It writes
  nothing and replies with a *plan*, the exact tool and `tool_args` of each
  write it proposes.

  Either way, panopticon checks a plan (`validatePlan`): only those two
  writes, only on this ticket and site, a transition with nothing but its id
  or name, and an edit of exactly one `fixVersions` entry and no other field.
  Anything else fails the update.
- **Review (`J`).** The pinned header shows `jira: N to approve (J)`. `J`
  opens the full-screen Jira panel on the first update awaiting approval. It
  shows each merged PR's state, its summary, and the writes an accept would
  run. **`a`/`enter`** apply them, **`r`** re-checks the ticket (a fresh
  session under the current setting), **`x`** dismisses an entry (nothing
  more is written), and `J`/`esc`/`q` close. The outcome of each key, such as
  "nothing to apply" or "applying…", shows on the panel's own status line.
- **Apply (headless haiku).** Accepting runs a haiku session that runs
  exactly the planned writes. If Barndoor holds one for approval, the session
  confirms it: your accept is that approval. The plan is dropped after every
  attempt; a failed apply is retried with `r`, which re-reads the ticket and
  handles only what is *still* needed. A plan over 23h old is re-checked on
  accept instead of applied.
- **The guard.** Neither the prompts nor `--allowedTools` keep a session in its
  lane: Barndoor did not hold a `transitionJiraIssue` it lists as audited, and
  your own permission settings can admit tools `--allowedTools` leaves out.
  Each session runs with a PreToolUse hook on **every** tool, panopticon's own
  hidden `panopticon __jira-guard` (`JiraGuard`), which fails closed. It allows
  `ToolSearch` and Barndoor `search_tools` / `describe_tools`, plus
  `execute_tool` on `atlassian-official` only:
  - prepare: `execute_tool` may only run `getJiraIssue`,
    `listJiraIssueTransitions` or `getJiraProjectVersions`;
  - auto: those reads, plus a write `validatePlan` accepts on this ticket.
    It can still pick *which* transition and *which* version, so `auto` trusts
    haiku with those two choices;
  - apply: `execute_tool` may only run a planned write with byte-for-byte the
    planned arguments.

  `confirm_write_operation` is allowed in apply only. Everything else is
  refused. A hook that fails to run does not block a tool in Claude Code, so
  before each session panopticon checks that the guard refuses a test call,
  and starts no session if it doesn't.
- **Persistence.** `$PANOPTICON_DIR/jira.json` (atomic, refused if corrupt).
  On restart an unfinished first session (auto or prepare) is re-run, under
  the current setting; an auto session re-reads the ticket, so it does only
  what is still needed. An interrupted apply is marked failed with a note to
  check the ticket, since it may or may not have landed. A ready entry left
  by an older panopticon (pending-write ids, no plan) is run again. A session
  whose reply can't be parsed is stashed in
  `$PANOPTICON_DIR/jira-<n>-last-error.txt`, separate from a fix job's
  `job-<n>-last-error.txt`.
- **Merges seen by `poll`.** `poll` (cron) starts no sessions: Jira updates
  run in `watch` only. It does record each merged SELF PR in `jira.json` as
  *preparing* before `state.json` prunes the PR, and the next `watch` runs it
  at startup. If that record can't be saved, `poll` exits 1 without saving
  `state.json`, so the next poll detects the merge again.

## Merge queue for approved PRs

`watch` adds your (SELF) PRs that target `develop` (`MergeQueueBase`) to the
merge queue once they are approved and nothing blocks them. The
settings-screen `auto-queue` row (`config.json` `autoQueue`,
`PANOPTICON_AUTOQUEUE=0`) turns it off; it is on by default.

- **Ready (`queueReady`).** A SELF PR is ready when all of these hold, judged
  on the tick's live facts:
  - its base is `develop` (a PR stacked on another branch never qualifies);
  - it is not a draft;
  - its review decision is `APPROVED`;
  - GitHub reports its merge state `CLEAN`: required checks green, no
    conflict, no required review or conversation outstanding. `BLOCKED`,
    `UNSTABLE`, `DIRTY` and `UNKNOWN` all wait (the *live* value is used, not
    the last known one Table 1 shows);
  - no check is failing;
  - it is not already in the queue (`isInMergeQueue`).

  Derive lists the ready PRs as `RenderModel.QueueReady`.
- **Not sent (`EligibleEnqueue`).** A ready PR is skipped when it is held
  (`h`), or when the attempt log already has an attempt at the same head
  commit that succeeded, or that failed less than 30 minutes ago. GitHub takes
  a PR out of the queue when its merge group fails; re-adding the same commit
  would fail again, so such a PR waits for a new push.
- **Enqueue (`EnqueuePR`).** One `enqueuePullRequest` GraphQL mutation per PR,
  run in the background, with `expectedHeadOid` set to the head commit the PR
  was judged on, so GitHub refuses it if the PR moved since the gather. The
  queue's own settings pick the merge method. The outcome is a notification
  (🚂 added / ⚠️ not added, with the title) and a status-line note carrying
  gh's error on failure. An enqueue still in flight is not started again by a
  later tick.
- **Persistence.** `$PANOPTICON_DIR/queue.json`
  (`{"attempts":{"<pr>":{"headOid","at","error"}}}`, atomic, refused if
  corrupt). PRs no longer open are pruned from it each tick.
- **`poll` does not enqueue.** Only `watch` does.

## The `watch` TUI

### Two tabs

The top rendered line is a **tab bar**: **Tracker** (the PR dashboard) and
**Jobs** (the [mux terminal-multiplexer](#jobs-tab-terminal-multiplexer)).
Switch with **`1`** (Tracker), **`2`** (Jobs), **`tab`/`shift+tab`** (cycle),
or **`t`** (Jobs, back-compat). The active tab is bold+reversed, and **both**
labels carry an amber **`●N`** attention badge = the number of jobs that are
`running` / `needs_input` / `ready_review` / `failed`. The global overlays
(`h`/`?` help, `s` settings, `e` error) open from either tab; switching tabs
never tears mux sessions down.

### Tracker tab: pinned SELF + accordion + two-level cursor

The Tracker body has three sections — **SELF PRs**, **💬 responses**, **🔁
commits**. **SELF PRs is pinned open**: it always renders as a full bordered
panel (`▾` disclosure) showing its rows, and carries **no** `(N new)` badge
(it's always visible, so "unseen" is meaningless). The other two are an
**accordion**: each collapses to a compact one-line title bar (`▸`
disclosure + an unseen `(N new)` badge), and at most **one** of them is
**expanded** at a time — so SELF's rows and one expanded collapsible's rows
show together.

Each **SELF PR row is two lines**: the checkbox + title + status cluster on
the first, and a **dimmed second line showing the local worktree directory**
for the PR's branch — resolved each tick from `git worktree list` in the
configured clone (`PANOPTICON_CLONE` / `--clone` / the settings-screen
`clone` field), matched by `headRefName`, with `$HOME` abbreviated to `~`. A
branch with no checked-out worktree (or no clone configured) shows `(no
worktree)`. After each successful gather a separate background command
classifies just those worktrees (the [worktree status](#worktree-status-panopticon-worktrees)
scan, limited to the SELF rows' paths, with each row's open PR standing in for
the `gh` lookup) and appends the state: `· in-use: process cwd: 812:claude`,
`· wip: 3 uncommitted file(s)`, or a bare `· parked`. Until the first result
arrives, the line shows the path alone. It runs separately because `git status`
in a large repo's worktrees takes seconds, and the PR refresh shouldn't wait
for it.

**Two-level cursor.** In **SECTION focus** (no collapsible open) `↑`/`↓`
(`k`/`j`) move the section highlight and `→`/`enter` enters **ROW focus** on
the highlighted section (opening a collapsible — collapsing any other; SELF
is already shown, so this just adds the row cursor); `←`/`esc` is a no-op
here (quit is `q`/`ctrl+c`). In **ROW focus** `↑`/`↓` move the row cursor
(auto-scrolling it into view) and `←`/`esc` exits row focus — collapsing a
collapsible back to a bar, or (for SELF) just dropping the row cursor while
its rows stay. Only the row-focused section shows the `> ` row cursor.

**Per-panel bottom-right shortcut row.** The row-focused panel renders its
context-sensitive row-action keys right-justified at its bottom-right —
**SELF:** `space beg · h hold · n/enter open`; **💬 / 🔁:** `n/enter open`.
(`g`/`G` — manually start a remediation job for the focused SELF PR — also
work whenever the SELF panel is row-focused, but are omitted from this
compact row for space; they're documented in the full help overlay below.
`n` is the universal opener on every panel: it opens the focused row's PR URL
in your browser.)

Per-row actions, by row-focused panel:

- **SELF:** `space` toggles the review-beg flag on the focused PR (opens the
  channel prompt on flag-on) · **`g`** starts a job session for the focused
  PR **right now**, regardless of eligibility (**`G`** forces past a hold) —
  it runs on the Jobs tab and lights the badge (you stay on the Tracker) ·
  **`h`** holds/unholds the focused PR · `enter` (or `n`) opens the PR's URL.
- **💬 / 🔁:** `enter` (or `n`) opens the focused PR's URL (read-only
  otherwise, except `p`/`x` on a 🔁 row's review job under
  [Rex](#hosting-job-sessions-in-rex)).

Opening a URL uses `PANOPTICON_OPEN_CMD` when set (runs `bash -c "<cmd>
<url>"`), else the OS opener (`open` on macOS, `xdg-open` elsewhere).

**Global keys** work in either focus: `B` beg now (manual override) · `c`
clear the pinned merged/closed rows · `d` beg-review panel · `J` Jira panel · `r` refresh · `s` settings · `1`/`2`/`tab` switch tabs ·
`t` Jobs tab · `e` collector-error · `h`/`?` help · `q` quit. **`h` is
context-sensitive:** it holds the focused PR only when the SELF panel is
row-focused, and opens help everywhere else; **`?` always opens help**.
(Clearing jobs — `x`/`X` — and pushing — `p` — live on the [Jobs
tab](#jobs-tab-terminal-multiplexer).)

**Pinned merged/closed.** A SELF/OTHERS PR that merges or closes shows as a dim
`🔀`/`🚪 #n title (dropped)` row above the sections. These rows stay **pinned**
across ticks and restarts (`$PANOPTICON_DIR/dropped.json`) until you press
**`c`**. (The OS notification still fires once, on the tick it drops.)

**Live-session indicator.** The pinned status line ends with `sessions: N
live` — the number of remediation sessions currently running (`0` when
idle). Cancelling or clearing an active job (`x`) kills its underlying
process.

**Scrolling.** The pinned header (tab bar, title, status) stays fixed; the
sections below form one scrollable body clipped to the window height. A
one-line indicator (`▲`/`▼` + the visible row span) always occupies the last
body row and right-justifies the global key hints (dropping the
lowest-value pieces first as the terminal narrows, down to `s · h · q`).
Scroll with the mouse **wheel** (a full page, like `PgUp`/`PgDn`),
`PgUp`/`PgDn`, or `Home`/`End` — these move only the scroll offset, never a
cursor; `↑`/`↓` (`k`/`j`) are the sole cursor movers and auto-scroll the
focused row into view. Clicking a SELF checkbox still works while scrolled
(windowing runs before the mouse hit-test).

### Help overlay (`h` / `?`)

A full-screen overlay listing **every** key binding, the mouse actions, the
context-specific overlay keys (Jobs/mux, channel-prompt, beg-review), and the
glyph legend. Dismissed with `h`, `?`, `esc`, or `q`; `ctrl+c` still quits.
Height-clipped and independently scrollable (`↑`/`↓`/`k`/`j` ·
`PgUp`/`PgDn` · `Home`/`End` · wheel) when taller than the window; the
collect timer keeps ticking underneath while it's open.

### Settings screen (`s`)

A full-screen overlay of editable runtime preferences. `↑`/`↓` (`k`/`j`) move
the selection; `←`/`→` (or `enter`) change the selected value — enums cycle,
toggles flip, numerics step, and the free-text `clone` row opens a text
editor (`→`/`enter` to open, type a path, `enter` to save, empty to disable,
`esc` to cancel). Dismiss with `s`, `esc`, or `q`. A footer shows a
one-to-two sentence explanation of the currently-selected setting.

| Setting | Type | Behavior |
| --- | --- | --- |
| `interval` | numeric | step ±60s, clamp `[60,3600]`; resets the countdown |
| `autofix` | enum | `off` → `confirm` → `auto` |
| `beg-send` | enum | `direct` → `draft` |
| `max jobs` | numeric | step ±1, clamp `≥1` |
| `model` | enum | `default` → `fable` → `opus` → `sonnet` → `haiku` — the `claude --model` new job sessions on your own PRs (and beg compose/send) start in; `default` passes no `--model`. A job keeps the model it started with, including on re-attach. A full model id from `PANOPTICON_FIX_MODEL` / `config.json` is honored but is not a step in the cycle |
| `auto-review` | toggle | on (default) / off — start [re-review](#re-review-of-others-prs-kindreview) sessions on others' PRs that got a commit since your last review/comment. Off stops new ones; a running one is left alone |
| `review model` | enum | `fable` → `opus` (default) → `sonnet` → `haiku`, for [re-review](#re-review-of-others-prs-kindreview) sessions on others' PRs only; set apart from `model` (`PANOPTICON_REVIEW_MODEL` / `config.json` `reviewModel`). There is no `default` step: unset means `opus` |
| `jira` | enum | `auto` ↔ `approve` — how a merged SELF PR's Jira update lands: `auto` (default) applies it right away and falls back to approval for any write that does not go through; `approve` waits for your accept in the `J` panel every time. See [Jira updates for merged PRs](#jira-updates-for-merged-prs) |
| `auto-queue` | toggle | on (default) / off — add approved, unblocked SELF PRs that target `develop` to the merge queue. See [Merge queue for approved PRs](#merge-queue-for-approved-prs) |
| `color` | toggle | on / off (affects rendering at once) |
| `notifications` | toggle | on / off |
| `padding` | numeric | step ±1, clamp `≥0` (affects rendering at once) |
| `clone` | text | the local clone read with `git worktree list` for SELF worktree dirs (and passed to remediation sessions). `→`/`enter` opens an editor; a leading `~` is expanded; empty disables it |
| `repo` | read-only | shown for reference |

Every change is applied to the live app immediately (the next
gather/render/dispatch uses it) **and** persisted to `config.json` (atomic
temp+rename).

**Startup precedence is env > `config.json` > built-in default.** `NewApp`
loads `config.json` first as the base, then applies each env-var override
where the env var is *set*. So an exported `PANOPTICON_AUTOFIX` still wins at
launch, but absent that, the value last set in the settings screen (in
`config.json`) wins over the built-in default. `color`/`notify` keep their
TTY/env behavior — the settings toggle persists an explicit choice that the
env can still override, and the config value only shifts the default the env
gating falls back to when the env var is unset.

### Jobs tab (terminal multiplexer)

The **Jobs** tab (`2` / `tab` / `t`) is where **each remediation job IS an
interactive muxed session** — a real `claude --session-id <uuid>
--append-system-prompt "<contract>" "<seed>"` (new job) or `claude --resume
<id>` running under a **PTY** (`creack/pty`) with its output rendered by the
**`charmbracelet/x/vt`** terminal emulator, so the session's actual TUI
(colors, spinners, menus) renders inside panopticon. (When `watch` runs in a
Rex pane, job sessions are Rex tabs instead and there is no Jobs tab — see
[Hosting job sessions in Rex](#hosting-job-sessions-in-rex).)

- **Auto-create (queue + badge).** On each collect tick, `dispatchJobs` feeds
  the unchanged `EligibleJobs` decision (holds / drafts / `MaxJobs` / per-PR
  priority) and creates a **background** muxed session per intent, added to
  the registry **without switching tabs** — the `●N` badge on both tab
  labels surfaces it.
- **Layout.** A left **side-list** — the merged live-sessions ∪
  detached-jobs list (see below), one row each (`> ● #1234 rebase  📄
  ready`: the LIST cursor, a live `●` / exited `○` glyph, an unread `•` dot,
  and the folded artifact status — `⏸ needs input` / `📄 ready — steer/push`
  / `✅` / `⚠`) — beside a right **primary panel** rendering the focused
  session, with its PR status line (`#num title review/merge/flags`) above
  the emulator (a scratch shell shows none).
- **Detached jobs.** A **detached job** is a `jobs.json` entry whose PR
  number has **no live session** — a job whose session died, or one from a
  prior panopticon run. It renders below the live rows as a dim `◌ #1234
  rebase detached` row. `enter`/`→` **re-attaches** it (`claude --resume
  <id>` under a fresh PTY — a detached job with no session id is a no-op,
  clear it with `x`). `x` **removes** a detached job from the store
  regardless of state; `X` sweeps the **terminal** detached ones too.
- **Status artifact sweep.** A watched session writes a JSON status to
  `PANOPTICON_STATUS_FILE`; a per-tick sweep folds `{glyph, summary, state}`
  onto the job. This is the sole status home — the side-list and the
  SELF-row inline glyph both read the folded `JobStore`.
- **Two-level focus.** **LIST** — `↑/↓` (`k`/`j`) select · `enter`/`→` on a
  live row focuses the terminal, on a detached row re-attaches it · **`p`
  push** (inject a `--force-with-lease` push instruction into the selected
  session's PTY) · **`x`** clear a terminal job / kill+drop a live one /
  remove a detached job (any state) · **`X`** clear ALL terminal jobs
  (including detached) · `+` add a scratch `$SHELL` pane · `1`/`2`/`tab`
  switch tabs · `h`/`s`/`e` open the global overlays. **TERMINAL** — every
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
  of `claude`).

### Hosting job sessions in Rex

When `watch` runs in a Rex pane, each job session is started as a block in
Rex instead of in the in-process PTY multiplexer described above. Rex owns the
terminal, rendering, focus and lifetime, so **there is no Jobs tab**, and the
job keys move to the Tracker's SELF rows. Outside Rex nothing changes.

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
- **Keys (SELF row; 🔁 row for a review job).** The tab bar and `1`/`2`/`tab`/`t` are gone, and the
  row's inline job glyph shows the job's state. A 🔁 row takes `p` and `x`
  only (review jobs start on their own).
  - `g` (`G` past a hold) starts a job. On a PR whose job is active, `g`
    instead focuses its tab, or resumes an ended session (`claude --resume`)
    in a new one.
  - `p` types the push instruction (for a review job, the post instruction)
    into the job's tab and presses Enter.
  - `x` closes the tab and clears the job.

  `panopticon cancel` and checked-off auto-clear also close the tab. With no
  Jobs tab, a `needs_input` question shows only in the job's own tab; the
  SELF row's glyph shows the state.
- **Exits.** panopticon follows `rex events` for its own hosting session. When a block's
  program exits, the status artifact is folded first. A job still
  queued/running/pushing after that is failed ("session exited (code N)
  without reporting a status"). If the event stream drops, it is restarted
  after 5s, and every hosted block is re-checked for exits missed in the gap.
- **Quitting keeps them.** Unlike the PTY mux, quitting `watch` leaves
  Rex-hosted sessions running. The next `watch` adopts every job whose block
  `rex block ls` still lists, and reconciles the rest as usual. If that check
  itself fails, jobs are left as they are and the startup message says so.
  Jobs adopted from another session are found and driven there, but their
  exits are not streamed; their status file is still folded every tick.
- **Rex jobs seen from the PTY mux.** A `watch` on the PTY mux (outside Rex,
  or `pty`) leaves jobs running in Rex alone. Their Jobs-tab rows show
  `● #N kind (rex)` and count as live, and they are never failed as orphaned.
  `enter` and `p` on them refuse with a hint to run `watch` in a Rex pane.
  `x`, `panopticon cancel` and auto-clear close their Rex tab, when a `rex`
  CLI is available. At startup, with `rex` available, jobs whose Rex tab is
  gone are released and reconciled as usual. Without `rex`, they are left as
  they are and the startup message says so.
- **Notifications.** In a Rex pane, notifications go through Rex as well:
  panopticon writes them to its own pane as OSC 777, and Rex posts them as
  notifications from that pane. This follows from running in a Rex terminal, not
  from `PANOPTICON_MUX_BACKEND`. See [Notifications](#notifications).
- **Real-Rex test.** `PANOPTICON_REX_INTEGRATION=1 go test ./internal/core
  -run AgainstRealRex` drives a real Rex server in a throwaway session
  (launch, push, exit event, close).

## Worktree status (`panopticon worktrees`)

Puts every linked git worktree into exactly one state and plans the cleanup of
the finished ones. The same code runs as `panopticon worktrees`, as the
standalone `worktree-status` binary (`cmd/worktree-status`, for use from any
shell and behind `worktree status` / `worktree gc` in `~/tools/bin`), and on
each SELF row's worktree line.

Repos scanned: cwd's repo plus every repo that owns a worktree directly under
`$WORKTREE_ROOT` (default `~/projs/worktrees`, `create-worktree`'s root), or
only the ones given with `--repo`. Claude Code's subagent worktrees
(`~/.claude/worktrees/<repo>/agent-*`) are included because git registers them
in the same repo. The primary worktree is never listed.

| state | means | `--gc` does |
|---|---|---|
| `dangling` | registered but its directory is gone/broken, or a directory under the root that no repo registered (orphan) | `git worktree prune` for the first kind; orphans are only reported |
| `in-use` | a process has its cwd inside, it is `git worktree lock`ed, or git / Claude Code activity within `--active-hours` (2) | nothing |
| `wip` | uncommitted files, or commits on no remote | nothing |
| `merged` | its PR merged and HEAD not past the merged head, or HEAD in the base branch (`origin/develop`, then `main`/`master`) | remove the worktree, `git branch -D` |
| `dead` | clean, every commit on a remote, and its PR closed unmerged, or no PR and idle `--idle-days` (14) | remove the worktree, `git branch -D` (recoverable from the remote) |
| `parked` | clean and pushed, with an open PR or recent activity | nothing |

The first matching row wins, in that order, and the order is the safety
argument: any sign of life or of unsaved work is caught before `merged` or
`dead` is considered. A branch with no commits beyond base yet is `parked`, not
`merged`, until it has been idle `--idle-days`.

**Signals.** Nothing is stored; every run derives each state from signals that
can't go stale:

- *Process cwd*: one `lsof -d cwd` read. This catches shells, `claude`, Gradle
  daemons, and emulators started from the worktree.
- *Last activity*: the newest of the worktree's git admin files (`index`,
  `HEAD`, `logs/HEAD` under `<repo>/.git/worktrees/<name>/`), the newest Claude
  Code transcript for a session rooted there
  (`~/.claude/projects/<path with / and . as ->/*.jsonl`), and for an
  `agent-<id>` worktree its subagent transcript
  (`~/.claude/projects/*/*/subagents/agent-<id>.jsonl`). A subagent never
  changes its process's cwd, so that transcript is the only sign it is still
  working. Every git call runs with `--no-optional-locks` so the scan's own
  `git status` never rewrites the index and resets this clock.
- *Merged*: `gh pr list` lookups by head branch (any author), and
  `merge-base --is-ancestor`. The PR is what makes squash merges work: after a
  squash merge and remote-branch deletion the local commits are on no remote,
  but they are exactly what the PR merged. A commit past the merged head is
  `wip`.

**Cleanup.** `--gc` prints the plan; `--gc --apply` runs it. Just before each
removal it re-checks the signals that change in minutes (process cwd, read at
most every 30s, and activity), since the scan can be minutes old by then, and
skips the worktree if either shows life. `git worktree remove` itself refuses a
worktree with uncommitted changes, and a failed removal skips that worktree's
branch deletion. A full scan of a repo the size of android with ~500 worktrees
takes several minutes, most of it `git status` in each worktree.

## Configuration

### `config.json` fields

Written by `start` and the settings screen (atomic temp+rename), read by all
of `start`/`watch`/`poll`. All fields except `intervalSeconds`/`repo` are
`omitempty` — an absent field falls through to the built-in default.

| Field | Type | Meaning |
|---|---|---|
| `intervalSeconds` | int | collect interval, seconds (default 600) |
| `repo` | string | pinned `owner/name` |
| `clonePath` | string | optional local-clone hint (`--clone` / `PANOPTICON_CLONE`) |
| `autofix` | string | `off` \| `confirm` \| `auto` |
| `begSend` | string | `direct` \| `draft` |
| `maxJobs` | int | concurrent-job cap (default 2) |
| `fixModel` | string | `claude --model` for SELF job and beg sessions (unset = claude's default) |
| `reviewModel` | string | `claude --model` for re-review sessions on OTHERS PRs (unset = `opus`; never falls back to `fixModel`) |
| `jiraApproval` | string | `auto` \| `approve` (unset = `auto`) |
| `autoReview` | bool\* | dispatch re-review jobs on OTHERS PRs (unset = on) |
| `autoQueue` | bool\* | add approved, unblocked `develop` PRs to the merge queue (unset = on) |
| `color` | bool\* | explicit color choice (unset = TTY-gated) |
| `notify` | bool\* | explicit notifications choice (unset = on) |
| `padding` | int\* | outer TUI gutter (unset = 2) |

\*Stored as a pointer so "unset" is distinguishable from `false`/`0`.

### Environment overrides

| Variable | Meaning |
|---|---|
| `PANOPTICON_DIR` | State/config dir (default `~/.panopticon`). Point at a scratch dir to test safely. |
| `PANOPTICON_REPO` | `owner/name` override (precedence over `config.json` for watch/poll; over `gh repo view` for start). |
| `PANOPTICON_GH` | Path to the `gh` binary (override / injection point for a fake gh in tests). |
| `PANOPTICON_BOT_LOGINS` | Comma-separated logins to add to the bot denylist. |
| `PANOPTICON_COLLECT_CMD` | Optional override whose stdout is the facts JSON (`{prs:[…]}`), bypassing native gh entirely. The hermetic test seam. |
| `PANOPTICON_DISPOSITION_CMD` | Stub for the merged/closed disposition check (PR number in `$PANOPTICON_PR_NUMBER`; emits `{number,title,url,disposition,base}`). |
| `PANOPTICON_WORKTREE_CMD` | Stub for the SELF-row worktree lookup (test seam): its stdout replaces `git worktree list --porcelain`. |
| `PANOPTICON_AUTOFIX` | Remediation mode: `off` \| `confirm` (default) \| `auto`. |
| `PANOPTICON_CLONE` | Optional local-clone hint (also `--clone`) — remediation-prompt hint / session cwd, and the source for `git worktree list` (the only git panopticon itself runs). Not required. |
| `PANOPTICON_WORKTREE_DIR` | Legacy/advisory worktree-dir hint (default `~/.panopticon/worktrees`); the remediation session owns its own workspace regardless. |
| `PANOPTICON_MAX_JOBS` | Global cap on concurrent remediation jobs (default 2). |
| `PANOPTICON_SESSION_TIMEOUT` | Parsed and stored (default `15m`, accepts Go durations like `900s`) but **not currently enforced** — a session runs until its process exits or is killed with `x`. |
| `PANOPTICON_FIX_MODEL` | Model for SELF job and beg sessions, passed as `claude --model` (alias or full id). Overrides the settings-screen `model` / `config.json` `fixModel`; default = claude's normal default (do not force haiku). |
| `PANOPTICON_REVIEW_MODEL` | Model for re-review sessions on OTHERS PRs, passed as `claude --model` (alias or full id). Overrides the settings-screen `review model` / `config.json` `reviewModel`; default = `opus`. Independent of `PANOPTICON_FIX_MODEL`. |
| `PANOPTICON_MUX_BACKEND` | Where job sessions run: `auto` (default: Rex blocks when `watch` runs in a Rex pane, else the in-process Jobs-tab mux), `pty` or `rex`. See [Hosting job sessions in Rex](#hosting-job-sessions-in-rex). Any other value is an error. |
| `PANOPTICON_REX_SESSION` | Rex session for job blocks when they run in Rex (default: panopticon's own session when it runs in a Rex pane, else, under `rex`, a `panopticon-jobs` session, created on first use). |
| `PANOPTICON_REX_BIN` | `rex` binary (default: `rex` on `PATH`; also a test seam). |
| `PANOPTICON_MUX_CMD` | Stub for a [Jobs-tab](#jobs-tab-terminal-multiplexer) mux session (test seam): runs `bash -c <stub>` under a PTY instead of `claude --session-id …`; sees the standard job env incl. `PANOPTICON_SESSION_ID`, `PANOPTICON_SEED`, `PANOPTICON_STATUS_FILE`. |
| `PANOPTICON_BEG_SEND` | Review-beg send path: `direct` (default) \| `draft`. |
| `PANOPTICON_TODAY` | `YYYY-MM-DD` override for the beg guards' notion of "today" (weekday + once/day). Deterministic-test seam. |
| `PANOPTICON_BEG_CMD` | Stub for the beg compose/send session (test seam): runs `bash -c <stub>` instead of `claude`. |
| `PANOPTICON_JIRA_APPROVAL` | How a merged SELF PR's Jira update lands: `auto` (default: applied at once, falling back to approval for any write that does not go through) \| `approve` (always wait for an accept in the `J` panel). Overrides the settings-screen `jira` row / `config.json` `jiraApproval`. |
| `PANOPTICON_AUTOREVIEW` | `0` = do not start re-review jobs on OTHERS PRs; any other non-empty value turns them on. Overrides the settings-screen `auto-review` row / `config.json` `autoReview`. Default on. |
| `PANOPTICON_AUTOQUEUE` | `0` = do not add approved PRs to the merge queue; any other non-empty value turns it on. Overrides the settings-screen `auto-queue` row / `config.json` `autoQueue`. Default on. |
| `PANOPTICON_JIRA_CMD` | Stub for the Jira prepare/auto/apply sessions (test seam): runs `bash -c <stub>` instead of `claude`, with `PANOPTICON_JIRA_PHASE` / `_KEY` / `_PR` / `_PREDICTED`, the guard's `PANOPTICON_JIRA_GUARD_PHASE` / `_KEY` / `_PLAN`, and `PANOPTICON_STATUS_FILE` for its reply. |
| `PANOPTICON_NOTIFY` | `0` = dry-run notifications. Default `1` (fire). |
| `PANOPTICON_NOTIFIER` | Notification channel: `auto` (default: `rex` in a Rex terminal, else `terminal-notifier`, else `osascript`) \| `rex` \| `terminal-notifier` \| `osascript` \| `none`. See [Notifications](#notifications). Any other value is an error. |
| `PANOPTICON_COLOR` | Bright-green changed rows / colored glyphs. Unset = auto (TTY on, pipe off); `1` forces on; `0` disables. |
| `PANOPTICON_HYPERLINKS` | Clickable OSC 8 PR links. Same gating as `PANOPTICON_COLOR`. |
| `PANOPTICON_PADDING` | `watch` outer margin. Unset = default (2-col gutter, 1 blank row top/bottom); a positive integer sets the gutter; `0` disables. `poll` is always unpadded. |
| `PANOPTICON_OPEN_CMD` | Override for opening a PR URL from the TUI (`n`/`enter`/`g`): runs `bash -c "<cmd> <url>"` instead of the OS opener (`open`/`xdg-open`). |
| `PANOPTICON_DEBUG` | `1` = verbose gh diagnostics (same as `--debug`). |
| `PANOPTICON_MUX_TRACE` | Diagnostic-only: a directory to dump raw PTY bytes / vt-emulator logs / rendered frames per mux session, for debugging the terminal pipeline. Off by default; not meant for normal use. |

The runtime preferences editable in the [settings screen](#settings-screen-s)
— `PANOPTICON_AUTOFIX`, `PANOPTICON_BEG_SEND`, `PANOPTICON_MAX_JOBS`,
`PANOPTICON_FIX_MODEL`, `PANOPTICON_REVIEW_MODEL`, `PANOPTICON_AUTOREVIEW`, `PANOPTICON_JIRA_APPROVAL`, `PANOPTICON_AUTOQUEUE`, `PANOPTICON_COLOR`, `PANOPTICON_NOTIFY`, `PANOPTICON_PADDING`, plus the
interval — are config-backed with startup precedence **env > `config.json` >
built-in default**, as described under [Settings screen](#settings-screen-s).

### Errors & debug

If a required `gh` call fails (not installed / not authenticated /
rate-limited / bad repo — or a transient error that outlasted its retries),
the gather fails gracefully: `poll` prints the
reason and exits non-zero; `watch` shows `collector: ERROR: <reason>` in the
status bar and keeps the last good frame (press `e` for the full
diagnostics) — **state is left untouched**. Every failure stashes the
failing command + stderr to `panopticon-last-error.txt` (even with debug
off). `--debug` / `PANOPTICON_DEBUG=1` additionally logs each `gh` command
run, raw JSON, and the computed fact count to `panopticon-debug.log`. That is
~1MB per gather at ~100 PRs, so past 20MB the log rotates to
`panopticon-debug.log.1` (replacing the previous one).

### Notifications

One notification per changed item, CLI-derived from the deterministic diff,
plus one when a job starts waiting on input and one per merge-queue attempt.
Fired only on change-cycles; silent on steady state.

The channel is pluggable (`core.Notifier`) and chosen once, at startup, by
`PANOPTICON_NOTIFIER`:

| Value | Channel |
|---|---|
| unset / `auto` | `rex` when panopticon's stdout is a Rex terminal (`REX_BLOCK` set and stdout a TTY), else `terminal-notifier` if on `PATH`, else `osascript`, else none (a stderr warning, report-only). |
| `rex` | Rex terminal notifications: an OSC 777 sequence (`ESC ] 777 ; notify ; <title> ; <body> BEL`) written to the Rex terminal panopticon runs in. Rex posts it as a native notification from that pane, under Rex's notification settings. The title is the headline (`✅ #12 approved`), the body the PR title or job question. OSC 777 has no URL or group, so the notification does not open the PR and does not replace an earlier one. Control characters in either field become spaces, and `;` in the title becomes `,`. Needs a Rex server that handles terminal notifications (Rex 1.0+; a 0.1 preview server ignores the sequence, so nothing is shown). |
| `terminal-notifier` | Clickable, opens the PR (`-open <url> -group panopticon-<n>`). |
| `osascript` | `display notification`; no URL or group. |
| `none` | No notifications, and no warning. |

Any other value is an error and panopticon refuses to start. Naming a
channel uses it unconditionally (`rex` outside Rex writes the sequence to
whatever terminal stdout is). Under `watch`, the `rex` channel's bytes go
through the Bubble Tea program's output (`tea.RawMsg`), so they reach the
terminal between frames, never inside one. A failed send does not stop the
cycle; with `--debug` it is logged to `panopticon-debug.log`.

`PANOPTICON_NOTIFY=0` dry-runs (prints the channel's command or sequence
instead of firing); in the TUI, dry-run prints are suppressed (`watch`
redirects `Out` to `io.Discard`) so they never corrupt the frame.

## Cron & hands-off running

`watch` is the foreground dashboard. For hands-off running, use `poll` from
cron (`start` prints the exact line):

```
*/10 * * * * ~/tools/panopticon-src/panopticon poll >> ~/.panopticon/panopticon.log 2>&1 # panopticon-watch
```

Cron granularity is minutes, so the persisted `intervalSeconds` maps to
`*/<minutes>` (hourly for ≥60 min). The `# panopticon-watch` marker lets
`panopticon stop` remove the line. Use cron `poll` *or* `watch`, not both:
while a `watch` holds the directory lock, a cron `poll` refuses to run (exit
1, holder named in the cron log). Because ticks no longer spawn a model,
there is no per-tick dollar cost — the only budget is `gh`/GitHub API rate
limits.

## Architecture

- **`internal/core`** has zero Bubble Tea (or any TUI framework) dependency —
  it's the collector, the `Derive` transform, notification construction, and
  state/config/job/beg/hold persistence, all unit-tested against canned JSON
  fixtures and stub commands (`PANOPTICON_COLLECT_CMD`, `PANOPTICON_MUX_CMD`,
  `PANOPTICON_BEG_CMD`, `PANOPTICON_JIRA_CMD`, `PANOPTICON_WORKTREE_CMD`, `PANOPTICON_DISPOSITION_CMD`,
  `PANOPTICON_REX_BIN`).
  This means the whole gather→derive→persist pipeline (and `poll`'s render
  path) can be tested and reasoned about with no terminal, no PTY, and no
  network.
- **`internal/tui`** builds on top of `core` with Bubble Tea/Lipgloss for
  `watch`: `Model`/`Update`/`View` (the accordion dashboard, overlays, mouse,
  bubblezone checkbox hit-testing), the frame renderer, and the PTY/`x/vt`
  mux layer for the Jobs tab. Nothing in `core` imports `tui`; `main.go`
  wires both together per subcommand.
- **`main.go`** just parses the subcommand and flags and dispatches to
  `core.App` methods (`start`/`poll`/`stop`/`jobs`/`cancel`) or
  `tui.RunWatch` (`watch`).

The pipeline in one line: **facts (native `gh`) → `Derive` → `RenderModel` →
render (stdout or TUI frame) + `FireNotifications` + `WriteState` +
(`watch`-only) job dispatch.**

## Module layout

```
main.go                     dispatch (start/watch/poll/stop/jobs/cancel/worktrees)
cmd/worktree-status/        standalone worktree-status binary (wtcli.Run)
internal/wtstatus/          worktree classification: Facts + Classify (pure), Scanner (git/lsof/transcript/gh signals), Plan/Apply/LiveRecheck cleanup
internal/wtcli/             the worktrees / worktree-status command line: flags, Scan, grouped report, --gc
internal/core/               framework-independent logic (unit-tested)
  app.go                    App struct + NewApp (env>config>default resolution, notifier detection)
  interval.go               interval parsing + clamp
  repo.go                   repo resolution / precedence / validity
  gather.go                 native gh gather (SELF pr list + batched detail/waitingFeedback graphql w/ pr-view overflow fallback, OTHERS search+graphql), bot detection, gh runner (transient retry)
  diag.go                   last-error + debug-log helpers
  derive.go                 facts -> render + persistence model (+ DirtySelf/CIFailures/FeedbackSelf/QueueReady)
  notify.go                 pluggable notification channels (Notifier: rex OSC 777, terminal-notifier, osascript, none) + firing
  state.go                  atomic state/config IO, merged/closed disposition
  lock.go                   single-writer flock on PANOPTICON_DIR + cancel-request handoff to a running watch
  stores.go                 CheckStores: refuse to run over a present-but-corrupt persisted file
  render.go                 poll stdout render + key block + link/green
  text.go                   asciiize / trunc / wrap / display-width helpers
  commands.go               start / poll / stop / cron hint / poll beg-eligibility report
  jobs.go                   Job model (incl. beg fields) + JobStore + dispatch eligibility (rebase + ci + feedback; skips held/draft PRs) + checked-off auto-clear memo (ClearCheckedOff)
  holds.go                  auto-remediation holds: holds.json store (atomic), Toggle/IsHeld/HeldSet
  dropped.go                pinned merged/closed rows: dropped.json store (atomic), Add/Clear/List
  rebase.go                 job session prompts (SeedFor: the task; SystemPromptFor: the panopticon contract), NormalizeStatus, readJobStatus/ApplyReportedStatus (artifact sweep), workDir; no git
  mux.go                    interactive muxed-session command builders (SeedFor, MuxCommandNew / MuxCommandResume via `worktree -r <PR URL>` when available, MuxShellCommand) + NewSessionID
  beg.go                    review-beg: beg.json store, NowDate seam, weekday/once-day guard, clock-trigger eligibility (ClockBatches), target batching, BegDraft, compose/send flow, auto-clear
  jira.go                   Jira updates for merged SELF PRs: jira.json store, [KEY] extraction, fix-version prediction, plan validation, haiku prepare/auto/apply sessions via Barndoor (RunJira picks by the jira-approval setting), the __jira-guard PreToolUse hook
  mergequeue.go             merge queue for approved develop PRs: queueReady, queue.json attempt log, EligibleEnqueue, EnqueuePR (enqueuePullRequest pinned to the head commit)
  chat.go                   per-job Q&A transcript store (AppendChat), used by the beg send path
  jobs_cmd.go               jobs / cancel CLI subcommands + JobGlyph
  worktree.go               branch -> worktree path map (via wtstatus.ParsePorcelain) + ~/home path abbreviation/expansion
  rexmux.go                 Rex CLI driver for the rex mux backend: ResolveMuxBackend, RexMux (Launch/Push/Close/Focus/BlockAlive/EnsureSession/In), child_exited parsing + WatchExits
internal/tui/               Bubble Tea watch dashboard
  model.go                  Model + messages + NewModel/Init/Update (tick + collect dispatch) + tab switching + RunWatch
  keys.go                   key/mouse routing, section/row navigation, hold toggle (context-sensitive h), unseen tracking, help/error overlay keys
  dispatch.go               Jobs-tab auto-create/manual start, artifact sweep, cancel-request apply, checked-off clear, dropped sync
  begflow.go                beg toggle/prompt, clock-driven beg compose/draft staging, d beg-review panel, B trigger
  jiraflow.go               merged-PR Jira flow: first-session dispatch (auto or prepare), J panel (apply/re-check/dismiss), stale-result guard
  queueflow.go              per-tick auto-enqueue (in-flight dedupe, attempt log prune/record, notify)
  settings.go               settings overlay (keys, apply, persist, panel) + clone prompt
  view.go                   View/render/frame assembly, padding, scrolling, help + error panels
  wtstatus.go               SELF-row worktree states: worktreeStatusCmd/Msg, classifySelfWorktrees, line suffix
  frame.go                  frame renderer (+ SELF beg checkbox column, beg-drafts and jira header indicators, inline job glyph on SELF rows, ✋ held marker, shared prStatusLine)
  mux.go                    the Jobs-tab PTY/x-vt terminal multiplexer (session registry, side-list, primary panel, LIST/TERMINAL focus)
  host.go                   jobHost seam (where job sessions run) + hostFromEnv (auto/pty/rex + Rex session resolution) + ptyHost (the in-process mux; leaves Rex-hosted jobs alone)
  rexjobs.go                rexHost: job sessions as Rex tabs — launch/push/close/focus/resume, startup adoption, exit-event handling
panopticon.sh               original bash implementation (fallback, not on PATH)
```
