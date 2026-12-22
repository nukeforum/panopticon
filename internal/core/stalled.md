# Stalled PRs and stall tickets

Code: `stall.go` (detection), `stallblockers.go` (blockers), `stallbodies.go` (the blockers' second read), `stalltickets.go` (ticket upkeep), `stalled.go`
(`stalled.json`, `panopticon stalled`, the per-gather hook), the agentbus store in
`../agentbus/`; the TUI indicator is `../tui/stall.go`.

This is a port of agentbus's `prstall` (`agentbus-src/prstall`), which it
replaces. The criteria, reason codes, ticket format, labels and channel posts
are prstall's, and its tests are ported as `stall_test.go` and
`stalltickets_test.go`.

## Stalled

After every successful gather (`watch` and `poll`), each SELF PR is judged at
the current time (`AssessStalls`, `AssessStall`), against the previous
gather's verdict on it from `stalled.json` (`StallPR.Prev`). It is **stalled** when all of
these hold:

- the pipeline is green: the head's check rollup is `SUCCESS` and every check
  on the head finished green (CheckRuns `SUCCESS`, `NEUTRAL` or `SKIPPED`;
  status contexts `SUCCESS`). A head with more than 100 checks is skipped
  ("too many checks to judge");
- at least one person's approval stands, on any commit: their newest review
  that isn't a plain comment is an approval, so a later change request or a
  dismissal from the same reviewer supersedes it. Review bots, script
  reporters and the author don't count. Standing verdicts come from
  `latestOpinionatedReviews` as well as the newest 100 reviews, so an old one
  (Danger's, on a busy PR) still counts;
- GitHub still won't merge it: `mergeStateStatus` is `BLOCKED` or `BEHIND`. A
  `CLEAN` PR is mergeable. `UNKNOWN` (GitHub recomputes it after the base
  moves) is no verdict: its ticket is neither filed nor closed until GitHub
  knows;
- nothing has happened for at least the threshold (1h,
  `DefaultStallThreshold`): no commit, comment, review or review-thread reply.
  The clock starts at the later of when CI went green on the head and the last
  activity. CI went green when its last check finished, unless the previous
  gather's verdict was on the same head with CI green too: then it keeps that
  verdict's time (its `ciDone`, the ticket body's "CI green at"). A check that
  re-completes on an unchanged head (a scanner such as Cycode re-scanning
  every open PR when the base moves) is not activity and doesn't restart the
  clock. A new head commit, or a gather that saw red, pending or no finished
  checks (a real rerun after a failure), starts a fresh one, from the latest
  check. CI that went red and green again between two gathers isn't seen.

**Pipeline issues never count** (the user's rule): a draft, red or pending CI,
a merge conflict (`DIRTY`) and a PR in the merge queue are skipped, because
panopticon's ci and rebase jobs and auto-queue handle them. `BEHIND` does
count: it gets the `behind-base` reason.

A stalled PR gets one or more reasons, which are also its ticket's labels:

| Code | Means |
|---|---|
| `addressed-unresolved` | a person's review threads you answered last that nobody resolved |
| `addressed-bot` | the same, for threads a review bot or script reporter opened |
| `awaiting-reply` | a person's unresolved threads whose last comment isn't yours |
| `awaiting-reply-bot` | the same, for a review bot's or script's threads |
| `own-thread` | unresolved threads you opened that nobody else commented on |
| `changes-requested` | a person's standing change request |
| `script-report` | a script reporter (Danger) still requests changes |
| `needs-review` | review required, or no approving review on the head commit |
| `agentic-reviewer` | a review bot (`coderabbitai`, `claude`) last reviewed an older commit, or left comments or changes requested on the head with nothing newer |
| `behind-base` | the base moved on and branches must be up to date |
| `stacked` | its base isn't the repository's default branch |
| `quiet` | none of the above: branch protection blocks it with no visible cause |

On a thread you opened, whoever commented last counts as its other side. Of
each thread the newest 10 comments are read, and the opener comes from their
`replyTo` (GitHub threads every reply to the first comment). A PR whose only
reasons are `addressed-bot`, `awaiting-reply-bot`, `script-report` and
`agentic-reviewer` is **held only by scripts and review bots**. The bot and
script lists are `StallReviewBots` and `StallScriptReporters` in `stall.go`.

## Blockers

A stalled PR's verdict also lists its **blockers** (`StallBlocker`,
`stallblockers.go`): one per thing that must happen, each with its `class`,
the reason `code` it belongs to, `who` must act (a login, a team as
`org/slug`, a bot, a base PR as `#N`, or `user`: the PR author's move), `what`
they must do, `since` when it has waited, the `thread` or `review` node id and
the thread's `path`, and whether an agent session could act on it now
(`actionable`, with `draft` when that work is a human-facing post for the
user's OK). It is the deterministic first stage of resolving stalled PRs: it
starts no session and writes nothing to GitHub ([stalled jobs](#stalled-jobs)
are the second). `StallVerdict.Actionable()` is
true when at least one blocker is actionable; a PR whose blockers all wait on
named people, or on the user's own decision, isn't.

The blockers take a second read, after the verdicts (`ProcessStalls`,
`stallbodies.go`), and only when some PR is stalled. Stall detection reads no
body, so the gather's batched query fetches none; the second read gets, for
the stalled PRs only, each review thread's opening comment (`comments(first:1)`,
so a thread longer than 10 comments still has it), the latest opinions' bodies,
the newest 100 PR comments with their edit times, and each person's newest
review (`reviews(author:<login>, last:1)`, for every reviewer the gather saw
but the author, review bots and script reporters, the 10 most recent at most),
and the last comment of each thread a review bot still disputes
(`stallBotDisputed`: unresolved, still in the diff, you spoke on it, a bot is
its other side and a review bot spoke last; read by node id,
`node(id:){comments(last:1)}`, and no other thread's), plus the default
branch's rulesets (one REST call, `rules/branches/<branch>`). It keeps no body,
only what the blockers read from them.

**The rulesets are read on every gather** that has a stalled PR, even when
every stalled PR's bodies are reused (below): nothing caches them between
gathers, so a changed approval count or required team shows on the next
gather. Only each required reviewer team's slug (`teams/<id>`) is kept, for
the life of the process, since a team's slug doesn't change.

**A second read is reused** while nothing happened on the PR
(`stallBodiesReusable`): when the previous gather's verdict was stalled with
blockers, on the same head, with the same stall clock (`since`: no commit,
comment, review or thread reply since), its read is taken from `stalled.json`
(each record's `bodies` and `bodiesRead`) instead of GitHub. The blockers are
still recomputed every gather from that read, the gather's fresh first-pass
data and the fresh rulesets, so a base that moved (`BEHIND`), a new review
decision or a changed ruleset shows at once. One exception: CodeRabbit edits
its summary comment in place (paused, approval withheld), and an edit is no
activity. While CodeRabbit's change request stands, the only case its summary
decides a blocker, the read is reused for at most 15 minutes
(`StallCodeRabbitReread`) from when it was made. Watching every comment's
`lastEditedAt` in the first pass instead would cost bytes on every SELF PR at
every gather (about 30 bytes per comment, up to 100 comments per PR), against
one re-read of the few stalled PRs CodeRabbit holds every 15 minutes. Other
in-place edits (a person adding a mention or a CodeRabbit command by editing a
comment) aren't seen until the PR has activity.

If the second read fails, the verdicts stand without blockers: `stalled.json`
is written, the tickets are kept, and the error is reported like an
unreadable `stalled.json` (`watch`'s status line: `stall blockers: …`;
`poll`'s stderr). The next gather reads again.

The classes follow the stalled-PR playbook. Each unresolved review thread is
one blocker, judged in this order:

| Class | Playbook | When | Who | Actionable |
|---|---|---|---|---|
| `moot` | a′ | the PR's changed files were all fetched and the thread's file isn't among them (`isOutdated` alone isn't enough) | user | yes: resolve |
| `own-thread` | — | your own thread nobody else commented on (reason `own-thread`) | user | no: your note |
| `codeowners` | d | Danger asks a code owner to review an ownership change, and nobody has answered | user | yes: resolve if ownership only follows moved code, else draft an ask to the owner |
| `codeowners` | d | you (or an agent under your account) replied, and no other person has | the owner Danger names | no: your reply is the ask, never the owner's ack |
| `codeowners` | d | a person other than you (not a bot) answered | user | yes: resolve or follow up |
| `addressed` | a | you spoke last | user | yes: verify the fix at the head and resolve |
| `needs-fix` | b | you haven't spoken on it | user | yes: fix or answer |
| `device-check` | — | a review bot answered your reply back, and its last comment asks for verification on a real device (below) | user | no: a person with the device must run it |
| `needs-fix` | b | a bot or script answered your reply back (it doesn't accept the fix) | user | yes: another round |
| `needs-reply` | c | a person answered your reply back, or replied on your own thread | user | yes, a draft: the reply needs your OK |

A thread you answered last is `addressed` even if your answer declined the
finding (Go can't tell a fix from a decline): the session that verifies it at
the head turns a decline into a decision. Only the newest 10 comments of a
thread are read, as for the reasons.

A bot that keeps disputing a fix until someone checks it on hardware
(CodeRabbit on android#43664: "confirm that a real BLE ring failure during
Find counts `recordTileRingError` once", after the author's emulator runs) is
`device-check`, not another round: no agent session has the device. Its last
comment asks for that (`stallDeviceCheck`) when one sentence of it both names
real hardware (a real, physical or actual device, hardware, phone or handset;
on a device; on hardware; BLE-capable; real BLE or Bluetooth; an on-device
test, run or check) and asks to verify, run, test, exercise, confirm, validate
or repeat. A sentence that also names an emulator or simulator (an agent can
run that) or says the check isn't needed doesn't count, nor does a bare
"device" ("when device access is available"). Quotes, code, URLs and HTML
comments are left out first, then the first 4,000 bytes of what is left are
read (CodeRabbit often opens a reply with a long "Analysis chain" of the
scripts it ran). Only the finding is kept (`bodies.deviceChecks`: thread id →
the comment's time), and it holds only while that comment is still the
thread's last, so the bot's next reply is judged afresh. Without the finding
(no second read, a read from before it existed, or a newer comment) the
thread is `needs-fix`, as before. Of the 21 disputed threads on 100 of
your 101 open PRs (all life360/android, 2026-12-22) it found only the
android#43664 one. Its blocker
changes the blockers key, so an open ticket gets a `blockers changed` comment
when a thread turns into, or out of, a device check.

A person's review-level comment (the body of their newest review, not its
threads) is a blocker too, under the `awaiting-reply` code, when it asks
something and you haven't answered:

| Class | Playbook | When | Who | Actionable |
|---|---|---|---|---|
| `needs-reply` | c | the body asks a question (a `?` ending a sentence) | user | yes, a draft: the reply needs your OK |
| `needs-fix` | b | the body requests something (`please`, `could you`, `can you`, `would you`, `need(s) to`, `must`, `holding off`, `blocking`) | user | yes: fix or answer |

It is read from a `COMMENTED` or `APPROVED` review only: a standing change
request is already its own `human-review` blocker, and a dismissed review asks
nothing. Quotes, code, URLs and HTML comments are left out, a body that calls
itself non-blocking (`non-blocking`, `not blocking`) asks nothing, and only
its first 4,000 bytes are read. It is answered once you write a PR comment, a
review, or the last comment on a review thread after it, or once the same
person reviews again. Bots' review bodies (CodeRabbit's summaries; any
`Bot` account) are never blockers.

Reviews and approvals:

| Class | When | Who | Actionable |
|---|---|---|---|
| `human-review` | a person's standing change request | that person | no: they re-review |
| `script` | Danger's standing change request, by kind (`StallDangerRules`): FUE2 E2E | user, drafting the clearance ask; `life360/gt-onboarding-android` once you posted a PR comment after the report that mentions it | yes, a draft, until you asked |
| `script` | line count (`danger-loc-check`) | user: OK the dismissal (docs-only PR: every changed file `.md`, `.txt` or under `docs/`), else split or dismiss | no |
| `script` | any other Danger report | user | yes: read the report and fix it, or make it a decision |
| `review-bot` | CodeRabbit's standing change request with none of its threads open (its open threads are their own blockers): you asked it (`@coderabbitai review`, `full review` or `resume`) after it last spoke | coderabbitai | no: wait |
| `review-bot` | … else its summary says it withheld its approval | user | yes: `@coderabbitai full review` |
| `review-bot` | … else it paused | user | yes: `@coderabbitai resume`, then `@coderabbitai review` |
| `review-bot` | … else | user | yes: `@coderabbitai review` |
| `review-bot` | claude[bot]'s standing change request | user | no: never re-triggered automatically (rule #2) |
| `approvals` | into the default branch, GitHub's decision is `REVIEW_REQUIRED` ("GitHub still requires approval (N of M counted: …)") | a required reviewer team whose paths the PR changes, then the requested reviewers not yet heard from, else `reviewers` | no |
| `approvals` | no decision, or `CHANGES_REQUESTED` (which hides it), and fewer approvals counted than the rulesets require ("N of M counted: …") | as above | no |
| `stacked` | its base isn't the default branch (no approvals blocker then) | the gathered PR whose branch it is (`#N`), else `base branch <name>` | no: the base PR gets its own |
| `behind` | `BEHIND` | user | no |
| `quiet` | nothing above | user | no: check branch protection |

GitHub's review decision is authoritative: `APPROVED` means no approvals
blocker, however few people approved. GitHub counts some bots' approvals
(coderabbitai's counted toward the develop ruleset's 2 on android#43654), and
which bots count isn't visible, so the count is every distinct approver but the
author, stale approvals included, bots included, and it says "counted", not
"people". M is the most approvals any of the default branch's `pull_request`
rules requires. A required reviewer team is named when the PR's changed files
(all of them fetched) match its rule's `file_patterns` (`**` crosses folders,
`*` and `?` don't).

A CodeRabbit or claude[bot] review that approves, comments, or was dismissed
holds nothing, on any commit, like a stale approval; the `agentic-reviewer`
reason may still list it. The reasons are prstall's and unchanged, so a
blocker's code needn't be among them: a PR with `REVIEW_REQUIRED` gets the
`needs-review` reason, but one with no decision and too few approvals has the
`quiet` reason and an `approvals` blocker.

Which Danger report goes to which team is data, in `StallDangerRules`, and
nothing else knows it. The second read takes bodies only down to what the
blockers use: a thread's Danger kind and owner, an opinion's Danger kind,
CodeRabbit's paused and withheld states, the CodeRabbit commands and
mentions in people's comments, whether a person's review body asks a
question or requests something, and whether a bot's last reply on a disputed
thread asks for verification on a real device.

## Stalled jobs

Stage 2 acts on the blockers: a stalled PR with an actionable blocker gets a
`stalled` job, an interactive session that follows the stalled-PR playbook
(`$PANOPTICON_DIR/playbooks/stalled.md`, [kept
current](jobs.md#the-playbook-file) unless you edited it), claims the PR's
stall ticket, if it has one, while it runs, and comments its outcome there. It
may correct outdated or missing parts of your PR's description without asking. A
ticket another agent claimed keeps the PR from a job. The ticket's assignee is
the only ticket field the jobs add to what the upkeep reads. See [jobs.md](jobs.md#stalled-prs-kindstalled).
`ci` jobs read one section of the same file, the [known failures that are not
the PR's](jobs.md#ci-triage-kindci).

## Where it shows

- The SELF row in `watch` gets `⌛ stalled <idle>` in its status cluster and an
  amber line under the worktree line with the blockers as `who - what` (see
  [../tui/README.md](../tui/README.md#stalled-indicator)). `StallBadge` and
  `StallDetail` decide both.
- `$PANOPTICON_DIR/stalled.json` holds every judged SELF PR's verdict from
  the last gather (`{generatedAt, threshold, prs: [{number, title, url,
  verdict}]}`; a verdict also records the `head` it judged, and a stalled
  one its `blockers`, which an older file lacks; a stalled record with
  blockers also keeps what its second read found, `bodies` (Danger kinds,
  comment times, marks and mentions, review notes, device checks: no body
  text), and
  `bodiesRead`, for the next gather's reuse). It is
  rewritten each gather, and read first for the previous verdicts. A corrupt
  one is not a stop-the-run file: the gather reports it (stderr in `poll`,
  the status line in `watch`), judges the PRs without it and replaces it.
- `panopticon stalled [--json]` lists the stalled PRs, their reasons and
  their blockers (`> who — what`, `[agent]` when actionable) from that file. It is read-only: no gather, no lock, no writes. `--json` prints
  the stalled records as an array (`[]` when none). It exits 1 before any
  gather has written the file.

## Stall tickets

The **stall tickets** setting (settings row `stall tickets`, `config.json`
`stallTickets`, `PANOPTICON_STALL_TICKETS=1`) is **off by default**. When on,
each gather also brings the tickets in line (`SyncStallTickets`), in `watch`
off the UI thread and in `poll`:

- a newly stalled PR gets a ticket: `Stalled PR <repo-name>#N: <title>`, kind
  `review`, component `pr-stalled`, labelled with its reason codes, with
  prstall's body (URL, CI-green and quiet-since times, the triage directive
  first, then the reasons), which now names panopticon as the one that keeps
  and closes the ticket ("Filed by panopticon, …"); and a one-line post to
  `#pr-stalled`. The body also lists the blockers, grouped (who — what, since,
  thread and review ids, `[agent]` / `[draft]`), and whether an agent session
  can act, under a `Blockers key: <12 hex>` line. PRs held only
  by scripts and review bots are filed first, then the most recently active;
- while it stays stalled, its labels change silently as its reasons do, and
  its **blockers are re-analyzed** every run: when they change materially the
  ticket gets a comment, `blockers changed (…)`, with the new grouped list
  and its key (no channel post). Material means the set of each blocker's
  class, code, who, thread and review id and `actionable` (`StallBlockersKey`,
  a hash of that set); a since that moves, a reworded `what`, a renamed path
  or a different order is no change. What the ticket last said is the key on
  the service's newest comment that has one, else on the body, so nothing
  outside the ticket is kept and a restarted panopticon doesn't post the same
  list again. A ticket filed before keys existed is compared by its listed
  blocker lines without their since times, and one with no blockers section
  gets the list. A run whose blockers couldn't be read (the second read
  failed) posts nothing. (agentbus keeps a ticket's first event and newest 19:
  if 19 other comments push out the last keyed one, the body's key is compared,
  which can post the current list once more.)
- as soon as it is no longer stalled (activity, red CI, a conflict, the merge
  queue, a lost approval, mergeable) the ticket is closed as resolved with
  `no longer stalled: <why>`. When the PR merges or closes it is closed with
  `PR merged` / `PR closed` (one `gh pr view <n> --json state` per ticket whose
  PR left the open list);
- if it stalls again it gets a new ticket. A ticket still open whose last note
  is an older `no longer stalled` or `activity resumed` gets a `stalled again`
  comment and a post instead;
- a ticket someone else (the desk, the user) closed during a quiet spell is not
  re-filed until there is new activity and a new stall;
- a full ticket store skips the rest ("not filed (ticket store full)"), and a
  later run files them.

Every read (the tickets, the PR states) happens before any write, so a failure
changes nothing; `watch` shows it on the status line and `poll` on stderr, and
the next gather tries again. `poll` prints `Stall tickets: <summary>` when a
run changed something.

The tickets are kept through `StallTicketStore`, a small interface; core knows
no ticket system. `cli` wires in `../agentbus`, which runs the agentbus CLI
(`PANOPTICON_AGENTBUS`, else `agentbus` on `PATH`) as the service `prstall`,
so prstall's open tickets carry over. It needs agentbus's `service` commands;
see the package comment in `../agentbus/agentbus.go`.

## GraphQL cost

Stall detection reads only fields added to the SELF batched query; there is no
second gather. Per PR it adds:

- the repository's `defaultBranchRef{name}`, the rollup `state`, CheckRun
  `completedAt` and StatusContext `createdAt`, review `state commit{oid}`:
  scalars and objects, no rate-limit cost;
- review threads' `comments(first:1)` became `comments(last:10)` with
  `createdAt replyTo{author}`: the same connection with a larger page, so the
  same rate-limit cost, more nodes;
- `latestOpinionatedReviews(first:100)`: one more connection, 10 requests per
  10-PR batch.

GitHub prices a query at the requests its connections need, divided by 100.
The existing batch needs about 1,050 (1,000 of them for the per-thread
comments under `reviewThreads(first:100)`), about 11 points. The added
connection makes it about 1,060, still about 11 points.

The blockers add to that query, per PR, no body:

- thread `id path` and opinion `id`: fields, no rate-limit cost;
- `files(first:100){pageInfo{hasNextPage} nodes{path}}` and
  `reviewRequests(first:20)`: two connections, 20 requests per 10-PR batch,
  about 1,080 in all, still about 11 points. A PR with more than 100 changed
  files has no complete list, so none of its threads is judged moot and no
  required team is named.

Their bodies come from the second read, which runs each gather but only for
the stalled PRs it can't reuse, in batches of 10: per PR about 102 requests
(the opening comment under each of up to 100 threads, the opinions, the
comments) plus one per reviewer read (at most 10), about 1 point per stalled
PR, plus one REST call for the rulesets. Bodies cost bytes:
measured on one live life360/android batch of 10 SELF PRs (4 of them
stalled), the batched query was 142 KB before the blockers, 152 KB now, and
722 KB when it carried the bodies itself; the second read of the 4 stalled
PRs was 259 KB (about 65 KB per stalled PR, most of it CodeRabbit's summary
comment). With 103 SELF PRs, 4 of them stalled, a gather reads about 1.8 MB
instead of 7.4 MB.

The people's newest reviews add little: measured on one live life360/android
batch of 9 blocked SELF PRs, the second read was 520,847 bytes without them
and 526,250 with them (about 0.6 KB per PR). Reading every author's newest
reviews instead would have added 111 KB (`last:10`), 163 KB (`last:20`) or
309 KB (`last:100`), nearly all of it CodeRabbit's review bodies, which
`reviews(author:)` per person never fetches. A reused read costs nothing.

The disputed threads' last comments add one connection each (one request).
Measured on life360/android: android#43664's second read is 57,842 bytes, and
its one disputed thread's last comment adds 803 (1.4%). Across 100 of the 101
open SELF PRs there were 21 disputed threads, whose last comments came to 188 KB
in all if every one of those PRs were stalled at once: a median of about
2.2 KB, but one CodeRabbit reply (android#45233) carried 134 KB of learnings.
GraphQL can't clip a body, so a reply that long is read whole, once per
unreused read of a stalled PR. Reading the last comment of every thread
under `reviewThreads(first:100)` instead would carry every thread's newest
CodeRabbit comment, not only the disputed ones.
