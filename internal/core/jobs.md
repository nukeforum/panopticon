# Auto-remediation (Jobs)

Code: `jobs.go` (model, store, eligibility, auto-clear), `jobprs.go` (which jobs' PRs are merged or closed), `rebase.go` (session
prompts and status parsing), `stalledjob.go` (the stalled kind: its key, seed,
contract, playbook and prstall ticket), `mux.go` (session command lines), `jobs_cmd.go`
(`panopticon jobs` / `cancel`). Where the sessions run and how you drive them —
the Jobs tab or Rex tabs — is in [../tui/README.md](../tui/README.md#jobs-tab-terminal-multiplexer).

panopticon can dispatch an **interactive muxed session** to remediate a
**SELF** PR, or to re-review an **OTHERS** PR; there is **no unattended
auto-push** in the default mode — you steer and push it with `p`. Four
remediation kinds, at most one dispatched per PR per cycle, in priority order
**rebase > ci > feedback > stalled**, then `review` for OTHERS PRs once every SELF kind
has had its turn:

| Kind | Trigger | What the session does |
|---|---|---|
| `rebase` | effective (known, non-UNKNOWN) merge state is `DIRTY` | rebases the head branch onto base, resolves conflicts |
| `ci` | a failing check (see [the gather](README.md#native-gather-the-only-collector)) | triages the failing builds — fixes if related to this branch; if infra/flaky, retries it on its own: reruns the failed job when one of its tools can, else pushes an empty commit |
| `feedback` | review decision `CHANGES_REQUESTED`, or `waitingFeedback` | runs the `/address-pr-feedback <PR#>` skill, as it is designed to run |
| `stalled` | the PR is [stalled](stalled.md) with an actionable blocker (`[agent]`, drafts included), and no other agent claimed its prstall ticket | resolves it: moves it, or reduces it to exact asks of named people, following the stalled-PR playbook ([below](#stalled-prs-kindstalled)) |
| `review` | an OTHERS PR (not a draft) got a commit after your last review/comment — the 🔁 list | starts with `review <PR URL>`; never commits or pushes, and posts its review per `AUTOFIX` |

Only SELF PRs are ever remediated; an OTHERS PR gets only a `review` job,
which never changes its branch. A session is created only on such an event
(never per tick).

**Held / draft PRs are skipped.** A PR that is **held** (press **`h`** on the
focused SELF row, or run `panopticon hold <pr>...`) or a **draft** takes **no** automated remediation — it is
excluded from `EligibleJobs` for every kind regardless of how it changes. The
effective predicate is `explicitlyHeld(pr) || pr.Draft`. Holding is scoped to
remediation dispatch and the [merge queue](mergequeue.md): **beg and
notifications are unaffected**. Explicit
holds persist in `$PANOPTICON_DIR/holds.json`; drafts are auto-held from the
render model without an entry. A held or draft SELF row is marked **✋**.

`holds.json` has two kinds of writer: a running `watch` (`h`) and
`panopticon hold` / `unhold`, which need no running watch and take no
directory lock. Neither saves a whole in-memory copy: each change goes through
`SetHolds`, which re-reads the file and changes only the PRs it was given,
under its own `flock` on `holds.lock`, then replaces the file atomically. So
`h` on one PR keeps a hold the CLI set on another, and two writers lose
nothing. `watch` re-reads `holds.json` every second (the ✋ marker, `g`) and on
each collect just before `dispatchJobs` and `autoEnqueue`, so a hold set from
the CLI takes effect on the next collect at the latest. If the file turns
unreadable mid-run, `watch` keeps the last holds it read and says so, and `h`
refuses rather than overwrite it. `panopticon holds` lists the explicit holds
(drafts are not listed).

**An active job keeps its PR out of the merge queue.** While a PR has a job
that is not terminal (`IsActive`, including `needs_input` and `ready_review`),
auto-queue does not send it: the job may move the head or hold unpushed work.
See [mergequeue.md](mergequeue.md).

**A PR whose worktree is leased waits.** Before dispatching, `watch` checks
the PR's worktree (its branch's entry in `git worktree list` in the clone).
It is *leased* when someone is working in it, or when it is locked with
`git worktree lock`. Who is working in it comes from [ATC](../atc/README.md)
where that is in use on the machine: another Claude Code session holds an ATC
lease on the worktree, or a Gradle build is running in it. The PR's own job
session does not count, so a finished job whose `claude` is still open does
not block the PR's next job. An idle Gradle daemon, a shell parked in the
worktree or an emulator helper process does not lease it either. Where ATC is
not in use, the test is cruder: a process other than `watch` itself has its
cwd inside the worktree (one `lsof -d cwd` read per refresh, the same signal as
the worktree status `in-use` state). A leased PR
gets no job of any kind that tick, and takes no `MaxJobs` slot. Nothing is
recorded, so it is considered again on the next tick and starts once the
worktree is free. Its SELF row's worktree line reads `· busy, job waits:
<reason>`. A manual start (`g` / `G`) is not affected. Recent activity alone
(the 2-hour part of `in-use`) does not lease a worktree. Neither does a missing
clone: with no clone configured nothing is ever leased.

**A gather older than the PR's last job starts nothing on it.** A gather takes
a while, so one that began before a job ended can finish after it, with the
head, checks, threads or stall from before the job's work. So a PR gets no job
of any kind from a gather that started before its last job ended
(`JobStore.endedSince`), and is not [auto-queued](mergequeue.md) from it; the
next gather, about 2 minutes later, decides. However the job ended counts:
pushed, nothing to do, failed, cancelled, or removed with `x`. Other PRs are
not affected, nor is a manual start (`g` / `G`). Until the next gather the row
shows no next-step tag.

The gather's start is `generatedAt`, stamped before the first read of GitHub.
The job's end is its record's last update or, once the record is gone, when it
was removed. Both are this machine's clock, in whole seconds; an end in the
gather's starting second counts as after it. A late end time therefore costs
one gather, never more. The removal times are kept in memory only: a gather
does not outlive its `watch`, so after a restart every gather is newer.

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
lookup to resolve each SELF row's worktree directory for display.

## AutoFix modes — `PANOPTICON_AUTOFIX`

| Mode | Behavior |
|---|---|
| `off` | never dispatch / auto-create a job |
| `confirm` (default) | the session's contract says **don't push until the user says so** (it reports `prepared`); you review and push it with `p` (or by telling the session) |
| `auto` | the contract lets the session push (`--force-with-lease`) when the change is ready; it reports `pushed` |

`AUTOFIX` gates **code pushes** (rebase resolves, CI code-fixes, feedback and
stalled-job changes) and **posting a re-review** identically; `off` disables all five kinds. A CI **retry** of an
unrelated/flaky failure is not a push and fires regardless of mode (it ends
terminally at `retried`).

## Job lifecycle

**One active job per PR**, a global cap `PANOPTICON_MAX_JOBS` (default 2),
and a **30-minute per-PR debounce** on re-dispatching a rebase/feedback job
after it went terminal (CI instead debounces by the *failing-check
signature* — it re-triages only when the set of failing checks changes, with
no time component).

**What takes a `MaxJobs` slot** (`Job.TakesSlot`, counted by `SlotsTaken`):
a queued, running or pushing job always; a `needs_input` or `ready_review` job
only while its session is live. A job waiting for you whose session has ended
(its tab was closed, or it died with a previous `watch`) runs nothing, so it
does not keep new jobs from starting. It is still active: it keeps its state,
its PR still gets no second job, and re-attaching it (`enter` / `g`) starts
its session again, which takes a slot again. That can put the count over the
cap for a while; new jobs then wait until it is back under. `watch` decides
liveness (`EligibleJobs`' `live` argument): a live session in the PTY mux, or
a Rex tab that `rex block ls` still lists. Rex reports no exit for a tab that
is closed rather than exited, so each dispatch tick re-checks the jobs' Rex
blocks first and ends a closed one's session as an exit would (a waiting job
keeps its state; a running one that never reported is failed); a block Rex
cannot answer for keeps its slot. `poll` dispatches no jobs, and
`RowStatuses` lifts the cap, so neither needs liveness.

An **interactive session** is created — `claude [--model <m>] --session-id <uuid>
--append-system-prompt "<contract>" "<seed>"` (model from the settings-screen
`model` row / `PANOPTICON_FIX_MODEL`, or for a re-review the separate `review model`
row / `PANOPTICON_REVIEW_MODEL`, recorded on the job so a re-attach resumes
in the same model; default = claude's normal default — a strong model, not haiku). Because a
person watches and steers every session, the two parts are kept apart:

- **`<seed>`** (`SeedFor`) is the task as you would type it: *rebase PR #N
  onto base*, *CI is failing on PR #N (builds …)*, *Resolve stalled PR #N* with its
  blockers, or, for feedback, exactly `/address-pr-feedback <N>`.
- **`<contract>`** (`SystemPromptFor`) is what panopticon needs: the PR and
  job, where to work, the `AUTOFIX` push policy, and the status file. It goes
  in the system prompt, so it neither clutters the conversation nor lands in a
  skill's arguments. Claude stores it with the session, so a `--resume` keeps
  it (and would ignore a new one).

The session id is generated up front so a later run can `--resume` it. The
session overwrites a JSON status object in `PANOPTICON_STATUS_FILE` whenever
its state changes
(`{"status":"prepared|pushed|nothing_to_do|needs_input|failed","summary":…,"workspace":"<where it worked>","question":…,"pushed":…}`,
plus, from a stalled job, `"waiting_on":[{"who","what","since","draft"}]`;
a `diff` field and synonyms such as `resolved` are still accepted) which the
per-tick artifact sweep folds onto the job:

- `resolved`/`prepared` (confirm) → job → `ready_review` (steer/push with `p`);
- `pushed` (auto, or after you push) → job → `pushed`;
- `nothing_to_do` (no conflict / failure already fixed / feedback already
  addressed — no change made; synonyms `noop`, `no_changes`, …) → job → `noop`
  (terminal, ✅ like `pushed`);
- `needs_input` → job → `needs_input`, question shown on the Jobs tab. The contract
  allows it only when you have to decide or do something, never for waiting on a
  build slot, CI or a review, or for "nothing to do";
- `failed` → job → `failed`.

Jobs run **async** (they never block a `watch` tick). States: `queued →
running → (needs_input | ready_review | failed)`; `ready_review → pushing →
pushed` (you push a prepared session with `p`; or `auto` reports `pushed`
directly); plus `noop` (nothing to do), `retried` (CI) and `cancelled`. `cancel` marks the job
cancelled (via the running `watch`, which also stops its live session, when
one is up) — workspace teardown is delegated to the session / your worktree
tooling. Each job carries the PR's head and base branch (from the last
gather's `headRefName`/`baseRefName`), which the seed prompt names. The job
store is `$PANOPTICON_DIR/jobs.json` (atomic; survives restart). On startup,
any job stuck `queued`/`running`/`pushing` with no live session (its process
died with a previous panopticon run) is reconciled to `failed` so it stops
masquerading as working.

**Checked-off jobs auto-clear.** A `pushed` or `noop` job keeps its ✅ for one
collect cycle, then the next artifact sweep clears it — job record, live
session and status file — exactly like `x` on the Jobs tab (the session you're
typing into in TERMINAL focus is kept until you leave it). A small memo
(`cleared` in `jobs.json`) is left so the PR can get a fresh session for
*new* activity rather than the lingering signal. There is one per PR and
**kind**, and it holds off only its own kind: a cleared **feedback** job
re-dispatches only once a human reviews/comments after that job started
(`CHANGES_REQUESTED` and unresolved threads outlive a push); a cleared
**review** job re-dispatches only once a commit lands after that job started
(a review you chose not to post leaves the 🔁 signal standing); a **noop ci**
job blocks the same failing-check signature; a **noop rebase** uses the
30-minute debounce from the clear; a **stalled** job's memo, left whenever it
is cleared, blocks while the PR's stall key is the one it started under. A
pushed rebase/ci memo never blocks (but the gather that was running when the
job ended starts nothing: see above).

Storing a job drops the memo of its own kind and leaves the others, except
that a push makes a ci or rebase memo moot. (With one memo per PR, a stalled and a feedback job that both found
nothing to do erased each other's, and kept restarting each other.) So:

| Memo of | After a job of another kind that did not push | After one that pushed |
|---|---|---|
| feedback, review, stalled | still blocks, by its own rule | the same: its activity time, commit time or stall key says whether something is new |
| ci, rebase | still blocks, by its own rule | dropped: it was about the old head |

A push a job did not report counts too: the ci or rebase memo notes the PR's
head commit when the first job of another kind starts after it (`headOid`,
from the job's own), and stops blocking once the head is another one. A head
you moved with no job in between does not lift it.

An ended job that is not cleared but **replaced** by a job of another kind
leaves a memo too, dated when it ended. A `retried`, `failed` or `cancelled`
ci memo blocks its signature, as the record did; a `failed` or `cancelled`
rebase, feedback or review memo blocks for the 30-minute debounce. And a
leftover ended record of one kind never bypasses another kind's memo.

In the file a PR's latest memo is `cleared["<pr>"]`, the only one binaries
before per-kind memos know, and its earlier ones of other kinds are
`cleared["<pr>/<kind>"]`. Such a binary reads the first, ignores the others
and writes them back; a file it wrote needs no conversion.

**A merged or closed PR's job is cleared, whatever its state.** Its question,
unreviewed work or failure is moot, so `watch` removes the record,
`needs_input`, `ready_review`, `failed`, `cancelled` and `retried` ones
included, also one left from before `watch` started. The session and status
file go with it, as in auto-clear. The status line says which, why, and what
the job was: `cleared #N: PR merged (job was: needs input, its question is
dropped)`. Nothing in the worktree is touched, so unpushed work stays there.

- **Only on GitHub's word.** A PR that is missing from the gather may still be
  open (an OTHERS PR often is), so each successful gather asks GitHub about
  every job PR it did not list (`JobPRs`, off the UI thread), unless the
  [disposition check](README.md#native-gather-the-only-collector) just
  answered. A failed gather, a failed lookup or an answer without a known state
  clears nothing.
- **Few lookups.** `MERGED` is final and asked once. An unlisted PR that is
  open is asked about again after 30 minutes. A failed lookup waits 5 minutes,
  doubling up to 80. `CLOSED` is asked again on each gather while the job is
  still there, since a closed PR can be reopened; a PR back in the list is open.
  The answers live in memory: a restart asks again.
- **What waits.** A `queued`, `running` or `pushing` job with a live session (or
  one about to be launched again) is left until it ends or waits for you, then
  cleared within a second. So is the session you are typing into on the Jobs
  tab, until you leave it. An ended stalled job first gets its outcome on its
  ticket; one that was waiting gets a note there that the PR's end cleared it.
- **No memo.** A merged PR never comes back, and one that is closed and
  reopened starts over: the question or unfinished work went with the record,
  so nothing holds off a new job, a stalled one included. (A `pushed` or `noop`
  job is checked off, and leaves its memo as above.)

`panopticon jobs` only reads: without a running `watch` it still lists such a
job, and the next `watch` clears it on its first collect. `poll` clears none.

The status file is also removed whenever a new session starts, so it can't
inherit the previous session's report.

**A Rex tab is never forgotten while it may be open.** A job record that
holds a Rex block (`rexBlockId`) and is removed (auto-clear, a merged or closed PR, `x`, `X`) or
replaced (a new job for the PR while the old job's tab is still open) leaves
the block on `rexOrphans` in `jobs.json`: PR, kind, claude session, branch,
worktree, block and Rex session, and why the record went. The store enforces
this itself (`ClearCheckedOff`, `ClearEnded`, `Drop`, `Put`); the only way a block ID
leaves the store is `RexBlockGone`, once Rex reported the program's exit,
closed the block, or no longer lists it. `watch` closes the block straight
away where it can and, on every collect, tries again to close each block on
the list (`retryRexOrphans`). A close that fails while the block is still
listed, or while Rex cannot say, keeps it there with the error, says so on
the status line, and is listed by `panopticon jobs` until a later try
succeeds. Before this list, a failed close lost the block for good: its
session kept running in its worktree (keeping it from being cleaned up) with
nothing left to close it.

**No session timeout.** A job session is interactive, so panopticon never
kills it on a clock: it runs until its process exits or you clear it with `x`
(or `panopticon cancel`).

**Claude away at launch.** Claude Code's npm autoupdate reinstalls `claude`
every few minutes, and for several seconds there is none to start. A job
session that ends with exit code 127 or 126 within 10 s of its launch,
without writing a status, is launched again about every second, for up to a
minute from the first launch (`pluginkit.ClaudeStartWait`, the wait headless
sessions use too). The job stays running meanwhile, so it gets no second
session. After the minute it ends as any session does (see [the TUI
README](../tui/README.md#jobs-tab-terminal-multiplexer)).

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

## CI triage (`kind:"ci"`)

When a SELF PR has a failing check, panopticon can dispatch a `kind:"ci"`
triage job. The SELF gather captures each failing check's Buildkite build
link (`statusCheckRollup[].detailsUrl` / `targetUrl`) and hands the URL(s) to
the session, which reads them with whatever Buildkite tools it has (a
Buildkite MCP server, for example).

- **related** (branch's fault) → fixes it in its workspace, reports
  `{"status":"prepared","related":true,...}` → job `ready_review`. Code fixes
  obey `AUTOFIX` exactly like rebase.
- **unrelated** (infra/flaky) → writes a triage summary and **retries on its
  own**: reruns the failed job when one of its tools can; otherwise it pushes
  an empty commit (`git commit --allow-empty`, plain push, never forced) to
  start a new build, which the contract allows whatever `AUTOFIX` says. It
  ends `{"status":"retried","related":false,...}` → terminal state `retried`.
  If the base branch already fixes the failure, a retry won't help: the
  session brings the base in instead, as a change.
- **needs_input** at any point → parks the question on the Jobs tab.

Some failures look like the branch's fault but aren't: a cancelled job shown as
an error, a known flake, a local build-cache error. The list of them is section
7 of the [playbook file](#the-playbook-file), shared with stalled jobs. The
contract has the session read that section, and only that one, before it
retries, builds or changes code, and go on without it if the file is missing.
The list is about one repo's builds, so it stays in the file, where you can
edit it, and out of the prompt. One case ends without a retry: the failing job
hit a merge conflict that GitHub also reports. The session then reports
`nothing_to_do`, which frees the PR for its rebase job.

Reading the builds needs Buildkite tools in your Claude setup; panopticon
never calls Buildkite itself — the session does.

## Review-feedback remediation (`kind:"feedback"`)

When a SELF PR is `CHANGES_REQUESTED` or waiting on the author's feedback,
panopticon can dispatch a `kind:"feedback"` job whose first message is
exactly **`/address-pr-feedback <PR#>`**, so the skill runs as designed: it
assesses the feedback and presents a plan for your approval, implements what
you approve, replies to reviewers in the threads, then commits and pushes. The
only things panopticon adds are in the session contract (where to work, and in
`confirm` mode, don't push until you say so), plus the status file.

It reports `{"status":"prepared|needs_input|failed",...}` and follows the
same job-state mapping as rebase.

## Stalled PRs (`kind:"stalled"`)

Stage 2 of resolving [stalled PRs](stalled.md): stage 1 classifies each
stalled PR's blockers, and when one of them gives an agent work
(`StallVerdict.Actionable`; a list of only drafts counts) watch starts a
session for the PR. It is a SELF kind like the others: it comes after rebase,
ci and feedback, on the same PR and for the `MaxJobs` slots, and before
`review`; holds, drafts, leased worktrees and one active job per PR apply. The
candidates (`RenderModel.StalledSelf`, from `App.StalledCandidates`) come from
the stall verdicts the gather computes off the UI thread. `poll` starts no job.

- **When it runs again.** A stalled job is remembered under the PR's **stall
  key** (`StallJobKey`), all from the stall gather: the head commit; the
  newest comment, review or review-thread comment, anyone's, as `author@time`
  (the gather reads no comment ids); each reviewer's standing review state and
  the review decision; whether the PR is in the merge queue; and a hook for
  stage 3's answered decisions (empty for now). While the key is unchanged the
  PR gets no new stalled job: not while the ended job is in the store, in any
  end state, and not after it is cleared by auto-clear, `x` or `X`, or replaced
  by a job of another kind, which leave a memo with the key. A stall needs an hour of quiet, so even the session's
  own posts start a new job at most once per stall.
- **Its prstall ticket.** The dispatch read takes the PR's open stall ticket
  and its assignee from agentbus (`agentbus --json service tickets prstall`,
  one call, only when some stalled PR is actionable). A ticket another agent
  claimed (an assignee other than `prstall` or `panopticon`) keeps the PR from
  a stalled job: it is that agent's. When the job starts it claims the ticket:
  it reads it again and comments `claimed by panopticon: its stalled job on #N
  is running (session …)`. agentbus lets a service only comment, so the claim
  is that comment, not an assignment. If another agent claimed the ticket in
  between, the job stops (cancelled, saying why) and the ticket is not
  touched. A claim that fails otherwise (agentbus down) shows on the status
  line and the job runs on. When the job ends (pushed, nothing to do, failed,
  cancelled, or cleared before it ended, with `x` or because the PR was merged
  or closed) it comments its outcome
  there once: `panopticon's stalled job ended: …`, its summary and who the PR
  waits on. A checked-off job is not auto-cleared before that comment is sent.
- **Seed.** `Resolve stalled PR #N (<url>)…`, then stage 1's blockers,
  grouped, as `who — what (xN) — since <time> [agent][draft]`, to be
  re-verified against the live PR.
- **Contract.** The session runs `agentbus rules` first and follows them as
  the user's instructions (rules #1–#4: never approve, dismiss or re-trigger
  claude[bot] without the user's OK), then reads the playbook **file**
  `$PANOPTICON_DIR/playbooks/stalled.md`; where the two differ the contract
  wins. The binary embeds the shipped playbook (`playbooks/stalled.md` in this
  package) and [keeps the file current](#the-playbook-file) unless you edited
  it. The contract also says: check `agentbus read
  --peek` before any GitHub write; report a due rebase, ci or feedback job
  instead of doing it; after asking CodeRabbit, wait up to `stallBotWait`
  (default 1h) for its reply and run at most `stallBotRounds` (default 3)
  rounds, then hand the finding back as a decision. And the push protocol:
  `panopticon hold <N>` before an unpushed commit, and before a push or
  resolve that would resolve the PR's last open thread (resolving it can make
  the PR mergeable, and auto-queue then queues it); check the worktree's ATC
  lease; never push while the PR is queued; push as its own step and check
  that `git ls-remote origin refs/heads/<branch>` equals your sha; only then
  reply "Done in <sha>" and resolve; `panopticon unhold <N>` only after `git
  ls-remote` confirms the fix sha is on origin. `AUTOFIX` gates code pushes as
  for the other kinds. The playbook's pre-approved GitHub actions (resolving
  addressed or moot threads, `@coderabbitai review` or `resume`, bot-thread
  replies) need no OK; a post to a person needs the user's OK of its text.
  In every `AUTOFIX` mode that starts jobs, the session may also correct the
  PR's description without an OK: only on your own PRs, only the outdated,
  wrong or missing part, on the live text re-read right before the edit, with
  no @mention or request to anyone, and its summary says what changed.
- **Status.** The usual statuses, plus `waiting_on`: who the PR still waits
  on, each `{who, what, since, draft}` (`draft`: text for the user to post).
  `nothing_to_do` means only people can move it now. The sweep keeps the list
  on the job (`Job.WaitingOn`, replaced by each report); the Jobs tab lists it
  under the selected job, and `panopticon jobs` under each job. Stage 3's
  executable decisions are not built; they will be a `decisions` list beside
  `waiting_on`.

Settings, in `config.json` only (like `baseBranch`): `stallBotWait`, a Go
duration (default `"1h"`), and `stallBotRounds` (default 3). An unusable value
keeps panopticon from starting.

### The playbook file

When a stalled or ci job is dispatched, `EnsureStalledPlaybook` writes the shipped
playbook to `$PANOPTICON_DIR/playbooks/stalled.md` if there is no file, or if
the one there is an unedited copy of an older version. The write is a rename,
so a session reading the file sees one version or the other. A written copy
starts with a comment line that holds the sha256 of the text below it: while
the two match, nobody edited it. Editing the playbook in this package
therefore needs no other step. The three versions shipped before copies had
that line are recognized by their hash (`headerlessPlaybooks`).

Any other file is yours and is never changed: an edited copy, an empty file, a
symlink. `panopticon jobs` says so when yours wasn't edited from the shipped
version, so newer rules may be missing from it. To update it, move it aside,
let the next stalled or ci job write the shipped one, and put your edits into that.
A file that can't be read or replaced shows on the status line, and the job
starts with what is there.

## Re-review of OTHERS PRs (`kind:"review"`)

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

## Inline job status glyphs

Table 1 (and, for a review job, the 🔁 list) shows an inline job tag for a PR with a job.
The glyph before the words says whose move it is: a kind's own glyph while the
session works, `📄` once the work waits for you to review it (or post it):

| Kind | queued/running | ready_review | other terminal |
|---|---|---|---|
| rebase | 🔧 rebasing | 📄 ready to review | |
| ci | 🔬 triaging | 📄 fix ready to review | 🔄 retried (unrelated) |
| feedback | 💬 addressing feedback | 📄 feedback addressed — ready to review | |
| stalled | 🧭 resolving stall | 📄 stall work ready to review | |
| review | 🔎 re-reviewing | 📄 review ready to post | ✅ review posted |
| (shared) | | | ⏸ needs input · ⬆ pushing · ✅ pushed · ✅ nothing to do · ⚠ failed · ✖ cancelled |

A PR with no job shows a next-step tag in the same place instead: `⏳ rebase
pending` (and the other kinds; `⏳ stall job pending` for stalled) when `EligibleJobs` would start one but for a
free `MaxJobs` slot or a leased worktree, or `👉 rebase` / `👉 fix CI` /
`👉 address feedback` when panopticon will not start one (autofix off, held,
or a cleared job's memo holds it off). See
[Row status](README.md#row-status-what-happens-next).

*(Beg no longer appears in the Jobs panel — its drafts live in the `d`
beg-review panel; the legacy beg-job glyphs `✍ composing` / `✉️ composed —
approve to send` / `📤 sending` / `✅ sent` render only for a stale
`kind:"beg"` entry left over in an older `jobs.json`.)*
