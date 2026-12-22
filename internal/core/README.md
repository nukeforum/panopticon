# internal/core

The framework-independent core of Panopticon: the native `gh` collector, the
`Derive` transform, notifications, persistence, and the logic behind jobs,
review-beg, ticketing and the merge queue. Nothing here imports Bubble Tea or
any other TUI framework, so the whole gather → derive → persist pipeline (and
`poll`'s render path) can be tested with no terminal, no PTY and no network.

Feature docs in this directory:

- [jobs.md](jobs.md) — auto-remediation (stalled-PR sessions included) and re-review sessions
- [beg.md](beg.md) — Slack review requests
- [../../ticketing/README.md](../../ticketing/README.md) — the ticketing provider merged PRs are reported to
- [mergequeue.md](mergequeue.md) — adding approved PRs to the merge queue
- [stalled.md](stalled.md) — stalled PRs, `panopticon stalled`, and the stall tickets

The `watch` dashboard that drives these is documented in
[../tui/README.md](../tui/README.md).

## Contents

- [Commands](#commands)
- [How data flows: gather → derive → render/notify/persist](#how-data-flows-gather--derive--rendernotifypersist)
- [Core concepts](#core-concepts)
- [Configuration](#configuration)
- [Errors & debug](#errors--debug)
- [Notifications](#notifications)
- [Cron & hands-off running](#cron--hands-off-running)
- [Files](#files)

## Commands

```
panopticon start [interval] [--repo owner/name] [--clone path] [--debug]
panopticon watch [--ticks N | --once] [--interval SECONDS] [--repo owner/name] [--debug]
panopticon poll  [--repo owner/name] [--debug]
panopticon stop
panopticon jobs
panopticon cancel <n>
panopticon stalled [--json]
panopticon hold <pr>...
panopticon unhold <pr>...
panopticon holds
panopticon worktrees [--repo PATH]... [--state STATE]... [--json] [--no-gh]
panopticon worktrees --gc [--gc-states merged,dead,dangling] [--apply]
panopticon --help
```

- **`start`** — resolve and **pin the repo**, write `config.json` (interval +
  repo + optional `--clone`, preserving any settings-screen fields already
  stored — see the [settings screen](../tui/README.md#settings-screen-s)), print the
  cron/`watch` hint, and gather once to establish the baseline `state.json`.
  **No notifications** on baseline. Interval: raw seconds (`600`) or suffixed
  (`30s`/`10m`/`1h`), clamped `[60,3600]`, default 600. Repo resolution:
  `--repo` → `PANOPTICON_REPO` → `gh repo view` (cwd). Fails fast (no config
  written) if none yields a valid `owner/name`.
- **`watch`** — the live Bubble Tea dashboard ([../tui](../tui/README.md)).
  cwd-independent: reads the pinned repo from `config.json`
  (`--repo`/`PANOPTICON_REPO` win), never the working directory. Owns the
  timer; each tick gathers → derives → repaints → fires one notification per
  changed item → persists `state.json` → auto-dispatches any newly-eligible
  remediation jobs. A live countdown ticks each second between gathers. Runs
  until Ctrl-C, or bounded by `--ticks N` (`--once` = `--ticks 1`).
  `--interval` here is raw seconds (min 1), useful for testing.
  `--plain`/`--alt` are accepted for backward compatibility but ignored
  (Bubble Tea owns the TUI).
- **`poll`** — one-shot for cron/logging, likewise cwd-independent. One
  gather → render full markdown tables to stdout (non-TUI, full URLs) →
  notify → persist. Silent on steady-state cycles. Color/OSC-8 links are
  TTY-gated so piped cron logs stay plain. `poll` never dispatches
  remediation jobs (those are interactive sessions, `watch`-only) and never
  composes or sends a beg draft — it only reports how many PRs are
  beg-eligible, for you to review in `watch`. It records each merged SELF PR
  with the ticketing provider, which runs the work in the next `watch`. A
  merge the provider can't take (it doesn't start, or its `Record` fails)
  waits in `tickets-pending.json`, and `poll` exits 1 saying so; the next
  `poll` or `watch` records it first. `state.json` is saved either way, so the
  merge is not detected or notified again. Only if the queue can't be written
  either is `state.json` left as it was, so the next poll detects the merge
  again. Like `watch`, it then judges the SELF PRs for a stall, writes
  `stalled.json` and, with the stall-tickets setting on, keeps the stall
  tickets ([stalled.md](stalled.md)); a failed upkeep is reported on stderr
  and doesn't change the exit status.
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
- **`stalled [--json]`** — the stalled SELF PRs, their reasons and blockers
  from the last gather's `stalled.json`; read-only, no lock. See [stalled.md](stalled.md).
- **`hold <pr>...` / `unhold <pr>...`** — hold PRs (no remediation job, no
  merge-queue add) or clear their holds in `holds.json`, the same holds `h`
  sets in `watch`. Each argument is a PR number (`123` or `#123`); a bad one
  rejects the whole command (exit 1, nothing written). A PR already in that
  state is a no-op, reported as such (exit 0). Works with or without a
  running `watch`, which re-reads `holds.json` every second and before each
  dispatch and enqueue; see [jobs.md](jobs.md). Only the PR number is checked:
  holding a number that is not one of your open PRs is harmless.
- **`holds`** — list the explicitly-held PRs; drafts, auto-held without an
  entry, are not listed.
- **`worktrees`** — classify every git worktree and optionally clean up the
  finished ones; see [../wtstatus](../wtstatus/README.md). It needs none of
  the PR-watcher setup: no pinned repo, no lock, and `gh` only for PR lookups
  (`--no-gh` skips them).

**One writer at a time.** `start`, `poll` and `watch` each take an exclusive
`flock` on `$PANOPTICON_DIR/panopticon.lock` (released automatically when the
process exits, however it exits). A second one refuses to run and names the
holder (`another panopticon is running (watch, pid N)`), so two writers can't
clobber `state.json` / `jobs.json`, double-fire notifications, or (two
watches) double-dispatch job sessions. `jobs` and `stalled` are read-only and take no lock.
`hold` / `unhold` take no directory lock either: `holds.json` has its own
(`holds.lock`, see [jobs.md](jobs.md)), so they work while a `watch` runs.

**Corrupt files stop the run.** A missing `state.json` / `config.json` /
`jobs.json` / `beg.json` / `holds.json` / `dropped.json` /
`queue.json` / `tickets-pending.json` is a first run and reads as empty. One that is *present but
unparseable* makes `start`, `poll`, `watch`, `jobs` and `cancel` refuse to run
(and `hold` / `unhold` / `holds`, over a corrupt `holds.json`),
naming the file. Read as empty, a corrupt `state.json` would make every PR look
new (a notification flood) and lose merged/closed tracking, and the next save
would destroy the evidence. Repair the file, or `mv` it aside to start that file
fresh. `stalled.json` is not one of these: every gather rewrites it whole. A
gather reads the previous one to keep stall clocks
([stalled.md](stalled.md#stalled)) and to reuse the blockers' second read of a
PR nothing happened on ([stalled.md](stalled.md#blockers)); a corrupt one is
reported, the PRs are judged without it (every stalled PR is read again), and
the gather replaces it. `panopticon stalled` fails on a
corrupt one.

If `watch`/`poll` cannot resolve a repo they fail fast and gather nothing:
`panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first`.
`gh` is a hard dependency for `start`/`watch`/`poll`: if it isn't on PATH (and
no `PANOPTICON_COLLECT_CMD` override is set), the CLI refuses to start.

## How data flows: gather → derive → render/notify/persist

Every tick runs the same pipeline:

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
    number title url headRefName baseRefName isDraft reviewDecision mergeStateStatus updatedAt id headRefOid isInMergeQueue
    reviewThreads(first:100){nodes{isResolved isOutdated
      comments(last:10){nodes{author{login __typename} createdAt replyTo{author{login __typename}}}}}}
    commits(last:1){nodes{commit{committedDate statusCheckRollup{state contexts(first:100){pageInfo{hasNextPage}
      nodes{__typename ...on CheckRun{name status conclusion detailsUrl completedAt}
                       ...on StatusContext{context state targetUrl createdAt}}}}}}}
    reviews(last:100){totalCount nodes{author{login __typename} submittedAt state commit{oid}}}
    latestOpinionatedReviews(first:100){nodes{author{login __typename} submittedAt state commit{oid}}}
    comments(last:100){totalCount nodes{author{login __typename} createdAt}} }
    defaultBranchRef{name} }
  ```
  The rollup `state`, the check and review dates and commits, the threads'
  newest 10 comments, `latestOpinionatedReviews` and `defaultBranchRef` feed
  [stall detection](stalled.md) (`PRFact.stall`); they add one connection per
  PR and no other rate-limit cost (see [stalled.md § GraphQL cost](stalled.md#graphql-cost)).
  A thread's opener, for `waitingFeedback` as for stalls, is the author its
  oldest fetched comment's `replyTo` names, or that comment's own author when
  it is the first.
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
  line — see [../tui](../tui/README.md#tracker-tab-pinned-self--accordion--two-level-cursor)),
  `base`=baseRefName (handed to job sessions),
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
  gather fails rather than let PRs past the cap read as merged/closed. Then a
  **single batched** `gh api graphql` query — one aliased
  `pr<N>: repository(owner,name){pullRequest(number:N){headRefName
  baseRefName isDraft reviews comments commits(last:1)}}` block per PR — yields, per PR,
  `myLastActivityAt` (author==me over reviews+comments), `lastCommitAt`
  (the last commit's `committedDate`), and the head/base branch and draft
  flag a [re-review job](jobs.md#re-review-of-others-prs-kindreview) uses. Bot
  filtering does not apply to OTHERS.
- **Disposition** (merged/closed): `gh pr view <n> --repo <repo> --json
  state,mergedAt,title,url,baseRefName`, run only for stored PR numbers absent from the
  live set (stubbable via `PANOPTICON_DISPOSITION_CMD`). 🔀 merged / 🚪
  closed, notified and pruned. A PR whose lookup fails or names no known
  state, or that is still `OPEN` (it only fell out of this tick's live set,
  e.g. search-index lag), is neither notified nor pruned: its stored state is
  carried forward and the lookup retried next tick, so a blip can't swallow a merged
  notification.
- **Transient retry.** Every `gh` call (including login and disposition)
  is retried up to twice (after 1s, then 3s) when its stderr looks like a
  network/server blip — connection reset/refused, timeouts, TLS handshake,
  DNS, HTTP 500/502/503/504, GitHub's "something went wrong while executing
  your query", or a response body that isn't JSON (a proxy's "no healthy
  upstream"; gh's "invalid character ..." decoding it). Deterministic
  failures (auth, a bad query, a missing PR) fail immediately. A gather is
  still all-or-nothing once retries are exhausted.

Field shapes were verified against the installed `gh` (2.97.0) and the live
GraphQL API: `gh pr view` review/comment authors carry only `login` (which is why the
overflow fallback takes only checks from it — the batched path has
`__typename`, which is how e.g. `flip-ci` is recognized as a bot),
`mergeStateStatus` needs no preview header, `statusCheckRollup` entries are one of two shapes — a CheckRun
carries `__typename`/`status`/`conclusion`/`name`/`detailsUrl`, a
StatusContext carries `__typename`/`state`/`context`/`targetUrl` (no
status/conclusion) — the GraphQL author nodes carry `__typename`
("Bot"/"User"), and `pullRequest.reviewThreads.nodes` carry
`isResolved`/`isOutdated` plus their comments. (The stall fields above,
`replyTo` and `latestOpinionatedReviews` among them, are taken from prstall's
query, which runs against the live API; they were not re-verified with this
`gh`.)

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
- `DirtySelf` / `CIFailures` / `FeedbackSelf` are three remediation
  dispatch signals, `ReviewOthers` (the non-draft 🔁 PRs) is the re-review
  signal — see [jobs.md](jobs.md) — and `StalledSelf` is the fourth, the
  stalled-job signal: `Derive` leaves it empty, and watch fills it from the
  stall verdicts ([jobs.md](jobs.md#stalled-prs-kindstalled)); and `QueueReady` is the merge-queue
  signal — see [mergequeue.md](mergequeue.md).

## Core concepts

- **SELF vs OTHERS.** SELF = your own open PRs (`author:@me`); everything
  about review decision, merge state, CI, staleness, and draft status is
  computed for these. OTHERS = PRs you've reviewed or commented on but don't
  own; only "did a new commit land since my last activity" is tracked for
  these, and it is what dispatches a [re-review](jobs.md#re-review-of-others-prs-kindreview).
- **Table 1 / 💬 Responses / 🔁 Commits.** Table 1 is the SELF panel — every
  row shows `#`, title, and a `[📝 ]<review> <merge> <flags>` status
  cluster; in `watch` it is followed by `✋` when held and by the PR's job
  tag or [next-step tag](#row-status-what-happens-next). 💬 Responses lists SELF PRs where someone else has acted since
  your last comment/review (feedback sitting in your court). 🔁 Commits
  lists OTHERS PRs where a new commit landed since your last review activity
  (your review may now be addressed).
- **Glyphs.** The canonical legend, printed verbatim by `poll`
  (`core.KeyBlock`):
  ```
  Key:
  review  ✅ approved · 🔴 changes requested · ✉️ waiting feedback · 👀 awaiting review
  merge   🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown
  flags   🕒 stale (≥18h) · ❌ failing CI · 📝 draft · ✋ held (no auto-remediation; drafts auto-held)
  marks   bright green = changed this cycle · 🔀 merged (dropped) · 🚪 closed/unmerged (dropped)
  ```
  `poll` shows GitHub's state only: it neither queues PRs nor starts jobs.
  The `watch` help overlay shows `core.WatchKeyBlock`, the same lines plus
  what `watch` will do about each PR given the settings (see
  [Row status](#row-status-what-happens-next)) and the inline job tags (listed
  in [jobs.md](jobs.md#inline-job-status-glyphs)).
- **Merge/review state is bot-agnostic**; only the "is someone waiting on
  you" signals filter out automation (CodeRabbit, Danger, Buildkite bots).

### Row status: what happens next

`RowStatuses` (`status.go`) decides the settings-aware part of each `watch`
row, so a row says what will happen rather than only GitHub's raw state. The
TUI renders it and decides nothing. It reads `autofix`, `auto-queue` and the
base branch, and asks the same eligibility code that starts jobs and enqueues
PRs (`EligibleJobs` with the `MaxJobs` cap and worktree leases lifted, and the
merge-queue attempt log), so it cannot disagree with what panopticon does.

- **Merge slot.** `🚂` replaces the merge glyph when the PR is in the merge
  queue (`isInMergeQueue`, whatever the settings), or when it is approved,
  `CLEAN`, not a draft, with no failing check, targets the base branch,
  auto-queue is on, it is not held, it has no active job nor one that ended
  after the last gather started (auto-queue waits for the job, then for the next
  gather: see [mergequeue.md](mergequeue.md)), and the attempt log does not rule it out
  (an attempt made after the last gather started counts as queued: GitHub has
  not been asked since). The row's merge state is the last known one, so a PR
  GitHub briefly reports `UNKNOWN` keeps its `🚂`; auto-queue sends it once the
  live state is `CLEAN` again.
- **Next-step tag**, shown where the job tag goes when the PR has no job:

  | PR state | Settings | Row shows |
  |---|---|---|
  | approved, clean, on the base branch | auto-queue on, not held | `✅ 🚂` |
  | approved, clean, on the base branch | auto-queue off, or held | `✅ 🟢  👉 queue it` |
  | approved, clean, on the base branch, with an active job (`queued` … `ready_review`) | any | `✅ 🟢` and the job's tag (e.g. `⏸ needs input`): auto-queue waits for the job |
  | approved, clean, on another base | any | `✅ 🟢  👉 merge it` |
  | approved, clean; auto-queue added this commit before the last gather, which saw it outside the queue | auto-queue on | `✅ 🟢  👉 dropped from queue` |
  | approved, clean; the last enqueue of this commit failed < 30 min ago | auto-queue on | `✅ 🟢  👉 enqueue failed` |
  | in the merge queue | any | `🚂` in the merge slot |
  | `DIRTY` / failing check / changes requested or waiting feedback, no job | autofix on, not held, a job would start but for a free slot or worktree | `⏳ rebase pending` / `⏳ CI triage pending` / `⏳ feedback job pending` |
  | the same, no job | autofix off, held, or a cleared job holds it off | `👉 rebase` / `👉 fix CI` / `👉 address feedback` |
  | stalled with an actionable blocker, no job | autofix on, not held, its ticket not claimed by another agent, a stalled job would start but for a free slot or worktree | `⏳ stall job pending` (otherwise no tag: the ⌛ line says who must act) |
  | any of those, with a job | any | the job's tag, no next-step tag |
  | any `⏳` or `👉` job tag above, no job, but its last job ended after the last gather started | any | no next-step tag until the next gather: the state is from before that job's work |
  | a draft | any | no next-step tag (a draft is yours in progress) |
  | anything else (awaiting review, or `BLOCKED` / `UNSTABLE` / `UNKNOWN` with nothing for a job to do) | any | no next-step tag (it waits on reviewers or GitHub) |
  | a 🔁 row, no job | auto-review on, autofix on, a re-review would start but for a free slot | `⏳ re-review pending` |

  The tags follow `EligibleJobs`' priority: rebase > ci > feedback > stalled. The queue
  tag is decided first, so an approved, clean PR waiting on feedback shows
  `👉 queue it` while auto-queue is off.

## Configuration

### `config.json` fields

Written by `start` and the [settings screen](../tui/README.md#settings-screen-s)
(atomic temp+rename), read by all of `start`/`watch`/`poll`. All fields except
`intervalSeconds`/`repo` are `omitempty` — an absent field falls through to the
built-in default.

| Field | Type | Meaning |
|---|---|---|
| `intervalSeconds` | int | collect interval, seconds (default 600) |
| `repo` | string | pinned `owner/name` |
| `clonePath` | string | optional local-clone hint (`--clone` / `PANOPTICON_CLONE`) |
| `autofix` | string | `off` \| `confirm` \| `auto` |
| `begSend` | string | `direct` \| `draft` |
| `maxJobs` | int | concurrent-job cap (default 2); a job waiting for you whose session has ended takes no slot ([jobs.md](jobs.md#job-lifecycle)) |
| `fixModel` | string | `claude --model` for SELF job and beg sessions (unset = claude's default) |
| `reviewModel` | string | `claude --model` for re-review sessions on OTHERS PRs (unset = `opus`; never falls back to `fixModel`) |
| `autoReview` | bool\* | dispatch re-review jobs on OTHERS PRs (unset = on) |
| `autoQueue` | bool\* | add approved, unblocked PRs that target `baseBranch` to the merge queue (unset = on) |
| `stallTickets` | bool\* | keep one agentbus ticket per stalled SELF PR ([stalled.md](stalled.md)) (unset = **off**) |
| `color` | bool\* | explicit color choice (unset = TTY-gated) |
| `notify` | bool\* | explicit notifications choice (unset = on) |
| `padding` | int\* | outer TUI gutter (unset = 2) |
| `baseBranch` | string | integration branch: the merge queue's base, also handed to the ticketing provider (unset = `main`) |
| `begChannel` | string | channel the beg prompt is pre-filled with before any target has been used (unset = empty) |
| `stallBotWait` | string | how long a [stalled job](jobs.md#stalled-prs-kindstalled) waits for CodeRabbit's reply after asking it, a Go duration (unset = `1h`) |
| `stallBotRounds` | int | how many CodeRabbit rounds a stalled job runs before handing the finding back (unset = 3) |
| `ticketing` | object | the ticketing provider: `provider`, `exec`, `options`. See [ticketing](../../ticketing/README.md#choosing-one). Its `provider` has a settings-screen row (`tickets`) |

`baseBranch`, `begChannel`, `stallBotWait` and `stallBotRounds` have no
settings-screen row and no env var: set them by editing `config.json`. An
unusable `stallBotWait` or `stallBotRounds` stops panopticon at startup. The settings screen keeps them when it writes the
file. Example for a git-flow repo:

```json
{
  "baseBranch": "develop",
  "begChannel": "#code-review",
  "ticketing": {"provider": "jira", "options": {"jira": {"site": "example.atlassian.net"}}}
}
```

`jiraSite`, `jiraApproval` and `versionFiles`, which panopticon read before
ticketing became a plugin, now stop it at startup, with a message saying where
they went (the provider's `options`).

\*Stored as a pointer so "unset" is distinguishable from `false`/`0`.

### Startup precedence

**env > `config.json` > built-in default.** `NewApp` loads `config.json` first
as the base, then applies each env-var override where the env var is *set*. So
an exported `PANOPTICON_AUTOFIX` still wins at launch, but absent that, the
value last set in the settings screen (in `config.json`) wins over the built-in
default. `color`/`notify` keep their TTY/env behavior — the settings toggle
persists an explicit choice that the env can still override, and the config
value only shifts the default the env gating falls back to when the env var is
unset.

The settings-screen preferences this applies to are `PANOPTICON_AUTOFIX`,
`PANOPTICON_BEG_SEND`, `PANOPTICON_MAX_JOBS`, `PANOPTICON_FIX_MODEL`,
`PANOPTICON_REVIEW_MODEL`, `PANOPTICON_AUTOREVIEW`,
`PANOPTICON_AUTOQUEUE`, `PANOPTICON_STALL_TICKETS`, `PANOPTICON_COLOR`, `PANOPTICON_NOTIFY`,
`PANOPTICON_PADDING`, plus the interval.

### Environment overrides

| Variable | Meaning |
|---|---|
| `PANOPTICON_DIR` | State/config dir (default `~/.panopticon`). Point at a scratch dir to test safely. |
| `PANOPTICON_REPO` | `owner/name` override (precedence over `config.json` for watch/poll; over `gh repo view` for start). |
| `PANOPTICON_GH` | Path to the `gh` binary (override / injection point for a fake gh in tests). |
| `PANOPTICON_BOT_LOGINS` | Comma-separated logins to add to the bot denylist. |
| `PANOPTICON_COLLECT_CMD` | Optional override whose stdout is the facts JSON (`{prs:[…]}`), bypassing native gh entirely. The hermetic test seam. |
| `PANOPTICON_DISPOSITION_CMD` | Stub for the merged/closed disposition check (PR number in `$PANOPTICON_PR_NUMBER`; emits `{number,title,url,disposition,base}`, and `branch` and `head` (the head branch and commit) for the merged-worktree clean-up). |
| `PANOPTICON_WORKTREE_CMD` | Stub for the SELF-row worktree lookup (test seam): its stdout replaces `git worktree list --porcelain`. |
| `PANOPTICON_AUTOFIX` | Remediation mode: `off` \| `confirm` (default) \| `auto`. See [jobs.md](jobs.md#autofix-modes--panopticon_autofix). |
| `PANOPTICON_CLONE` | Optional local-clone hint (also `--clone`) — remediation-prompt hint / session cwd, and the source for `git worktree list` (the only git panopticon itself runs). Not required. |
| `PANOPTICON_WORKTREE_DIR` | Legacy/advisory worktree-dir hint (default `~/.panopticon/worktrees`); the remediation session owns its own workspace regardless. |
| `PANOPTICON_MAX_JOBS` | Global cap on concurrent remediation jobs (default 2). A job waiting for you whose session has ended takes no slot. |
| `PANOPTICON_FIX_MODEL` | Model for SELF job and beg sessions, passed as `claude --model` (alias or full id). Overrides the settings-screen `model` / `config.json` `fixModel`; default = claude's normal default (do not force haiku). |
| `PANOPTICON_REVIEW_MODEL` | Model for re-review sessions on OTHERS PRs, passed as `claude --model` (alias or full id). Overrides the settings-screen `review model` / `config.json` `reviewModel`; default = `opus`. Independent of `PANOPTICON_FIX_MODEL`. |
| `PANOPTICON_MUX_BACKEND` | Where job sessions run: `auto` (default: Rex blocks when `watch` runs in a Rex pane, else the in-process Jobs-tab mux), `pty` or `rex`. See [Hosting job sessions in Rex](../tui/README.md#hosting-job-sessions-in-rex). Any other value is an error. |
| `PANOPTICON_REX_SESSION` | Rex session for job blocks when they run in Rex (default: panopticon's own session when it runs in a Rex pane, else, under `rex`, a `panopticon-jobs` session, created on first use). |
| `PANOPTICON_REX_BIN` | `rex` binary (default: `rex` on `PATH`; also a test seam). |
| `PANOPTICON_MUX_CMD` | Stub for a [Jobs-tab](../tui/README.md#jobs-tab-terminal-multiplexer) mux session (test seam): runs `bash -c <stub>` under a PTY instead of `claude --session-id …`; sees the standard job env incl. `PANOPTICON_SESSION_ID`, `PANOPTICON_SEED`, `PANOPTICON_STATUS_FILE`. |
| `PANOPTICON_BEG_SEND` | Review-beg send path: `direct` (default) \| `draft`. See [beg.md](beg.md). |
| `PANOPTICON_TODAY` | `YYYY-MM-DD` override for the beg guards' notion of "today" (weekday + once/day). Deterministic-test seam. |
| `PANOPTICON_BEG_CMD` | Stub for the beg compose/send session (test seam): runs `bash -c <stub>` instead of `claude`. |
| `PANOPTICON_AUTOREVIEW` | `0` = do not start re-review jobs on OTHERS PRs; any other non-empty value turns them on. Overrides the settings-screen `auto-review` row / `config.json` `autoReview`. Default on. |
| `PANOPTICON_AUTOQUEUE` | `0` = do not add approved PRs to the merge queue; any other non-empty value turns it on. Overrides the settings-screen `auto-queue` row / `config.json` `autoQueue`. Default on. See [mergequeue.md](mergequeue.md). |
| `PANOPTICON_STALL_TICKETS` | `0` = keep no stall tickets; any other non-empty value keeps them. Overrides the settings-screen `stall tickets` row / `config.json` `stallTickets`. Default off. See [stalled.md](stalled.md#stall-tickets). |
| `PANOPTICON_AGENTBUS` | The agentbus binary the stall tickets run (default `agentbus` on `PATH`; also a test seam). |
| `PANOPTICON_NOTIFY` | `0` = dry-run notifications. Default `1` (fire). |
| `PANOPTICON_NOTIFIER` | Notification channel: `auto` (default: `rex` in a Rex terminal, else `terminal-notifier`, else `osascript`) \| `rex` \| `terminal-notifier` \| `osascript` \| `none`. See [Notifications](#notifications). Any other value is an error. |
| `PANOPTICON_COLOR` | Bright-green changed rows / colored glyphs. Unset = auto (TTY on, pipe off); `1` forces on; `0` disables. |
| `PANOPTICON_HYPERLINKS` | Clickable OSC 8 PR links. Same gating as `PANOPTICON_COLOR`. |
| `PANOPTICON_PADDING` | `watch` outer margin. Unset = default (2-col gutter, 1 blank row top/bottom); a positive integer sets the gutter; `0` disables. `poll` is always unpadded. |
| `PANOPTICON_OPEN_CMD` | Override for opening a PR URL from the TUI (`n`/`enter`/`g`): runs `bash -c "<cmd> <url>"` instead of the OS opener (`open`/`xdg-open`). |
| `PANOPTICON_DEBUG` | `1` = verbose gh diagnostics (same as `--debug`). |
| `PANOPTICON_MUX_TRACE` | Diagnostic-only: a directory to dump raw PTY bytes / vt-emulator logs / rendered frames per mux session, for debugging the terminal pipeline. Off by default; not meant for normal use. |

## Errors & debug

If a required `gh` call fails (not installed / not authenticated /
rate-limited / bad repo — or a transient error that outlasted its retries),
the gather fails gracefully: `poll` prints the
reason and exits non-zero; `watch` shows `collector: ERROR` in the
status bar and keeps the last good frame (press `e`, which the tip line then
offers, for the reason and the full diagnostics) — **state is left untouched**. Every failure stashes the
failing command + stderr to `panopticon-last-error.txt` (even with debug
off). `--debug` / `PANOPTICON_DEBUG=1` additionally logs each `gh` command
run, raw JSON, and the computed fact count to `panopticon-debug.log`. That is
~1MB per gather at ~100 PRs, so past 20MB the log rotates to
`panopticon-debug.log.1` (replacing the previous one).

## Notifications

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
*/10 * * * * /path/to/panopticon poll >> ~/.panopticon/panopticon.log 2>&1 # panopticon-watch
```

Cron granularity is minutes, so the persisted `intervalSeconds` maps to
`*/<minutes>` (hourly for ≥60 min). The `# panopticon-watch` marker lets
`panopticon stop` remove the line. Use cron `poll` *or* `watch`, not both:
while a `watch` holds the directory lock, a cron `poll` refuses to run (exit
1, holder named in the cron log). Because ticks no longer spawn a model,
there is no per-tick dollar cost — the only budget is `gh`/GitHub API rate
limits.

## Files

Everything here is unit-tested against canned JSON fixtures and stub commands
(`PANOPTICON_COLLECT_CMD`, `PANOPTICON_MUX_CMD`, `PANOPTICON_BEG_CMD`,
`PANOPTICON_WORKTREE_CMD`, `PANOPTICON_DISPOSITION_CMD`, `PANOPTICON_REX_BIN`), and a
test-only ticketing provider. `PANOPTICON_REX_INTEGRATION=1 go test ./internal/core
-run AgainstRealRex` additionally drives a real Rex server in a throwaway
session.

```
app.go          App struct + NewApp (env>config>default resolution, notifier detection)
types.go        PRFact / Facts / RenderModel and the other shared record types
interval.go     interval parsing + clamp
repo.go         repo resolution / precedence / validity
gather.go       native gh gather (SELF pr list + batched detail/waitingFeedback graphql w/ pr-view overflow fallback, OTHERS search+graphql), bot detection, gh runner (transient retry)
diag.go         last-error + debug-log helpers
derive.go       facts -> render + persistence model (+ DirtySelf/CIFailures/FeedbackSelf/QueueReady)
notify.go       pluggable notification channels (Notifier: rex OSC 777, terminal-notifier, osascript, none) + firing
state.go        atomic state/config IO, merged/closed disposition
lock.go         single-writer flock on PANOPTICON_DIR (holds.json excepted) + cancel-request handoff to a running watch
stores.go       CheckStores: refuse to run over a present-but-corrupt persisted file
render.go       poll stdout render + key block + link/green
text.go         asciiize / trunc / wrap / display-width helpers
util.go         itoa helper
commands.go     start / poll / stop / cron hint / poll beg-eligibility report
jobs.go         Job model (incl. beg fields) + JobStore + dispatch eligibility (skips held/draft PRs) + ended jobs' memos, one per PR and kind (ClearCheckedOff, ClearEnded, remember, clearedBlocks)
jobprs.go       which jobs' PRs GitHub says are merged or closed (JobPRs), with the lookups bounded
holds.go        auto-remediation holds: holds.json store, SetHolds (read-modify-write under holds.lock), ReadHolds/IsHeld/HeldSet, the hold/unhold/holds commands
dropped.go      pinned merged/closed rows: dropped.json store (atomic), Add/Clear/List
rebase.go       job session prompts (SeedFor: the task; SystemPromptFor: the panopticon contract), NormalizeStatus, readJobStatus/ApplyReportedStatus (artifact sweep), workDir; no git
mux.go          interactive muxed-session command builders (MuxCommandNew / MuxCommandResume via `worktree -r <PR URL>` when available, MuxShellCommand) + NewSessionID
beg.go          review-beg: beg.json store, NowDate seam, weekday/once-day guard, clock-trigger eligibility (ClockBatches), target batching, BegDraft, compose/send flow, auto-clear
tickets.go      the ticketing bridge: MergedSelf, TicketPRs, the provider's Env, StartTicketing, RecordTickets and the tickets-pending.json queue (TicketQueue), poll's RecordMergedTickets, SaveTicketing, the legacy-key check
mergequeue.go   merge queue for approved base-branch PRs: queueReady, queue.json attempt log, EligibleEnqueue, EnqueuePR (enqueuePullRequest pinned to the head commit)
stall.go        stall detection (prstall's criteria): StallInput / StallPR, AssessStall, the reason codes, StallBadge / StallDetail
stallbodies.go  the blockers' second read, for stalled PRs only: their comment, opinion and people's newest review bodies and the last reply on threads a bot still disputes, for stallDeviceCheck (FetchStallBodies, reused from stalled.json while nothing happened: stallBodiesReusable) and the default branch's rulesets, read every gather (FetchStallRules); addStallBlockers
stallblockers.go a stalled PR's blockers (who must do what, since when, whether an agent can act): StallBlocker, the classes, StallDangerRules, the approvals rule, Actionable, StallBlockerGroups
stalltickets.go stall-ticket upkeep (prstall's run): StallTicketStore, SyncStallTickets, the ticket body and triage directive, the blockers' re-analysis (StallBlockersKey, a comment when they change)
stalled.go      stalled.json, ProcessStalls (the per-gather hook), PRState, `panopticon stalled`
chat.go         per-job Q&A transcript store (AppendChat), used by the beg send path
stalledjob.go   stalled jobs: candidates and their stall key, the ticket claim and outcome notes, the session prompt, and the playbook file (EnsureStalledPlaybook, StalledPlaybookBehind)
jobs_cmd.go     jobs / cancel CLI subcommands + JobGlyph
worktree.go     branch -> worktree path map and worktree leases (via wtstatus.ParsePorcelain / HoldersOf) + ~/home path abbreviation/expansion
rexmux.go       Rex CLI driver for the rex mux backend: ResolveMuxBackend, RexMux (Launch/Push/Close/Focus/BlockAlive/EnsureSession/In), child_exited parsing + WatchExits
```
