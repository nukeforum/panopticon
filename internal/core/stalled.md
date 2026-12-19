# Stalled PRs and stall tickets

Code: `stall.go` (detection), `stalltickets.go` (ticket upkeep), `stalled.go`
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

## Where it shows

- The SELF row in `watch` gets `⌛ stalled <idle>` in its status cluster and an
  amber line under the worktree line with the reasons (see
  [../tui/README.md](../tui/README.md#stalled-indicator)). `StallBadge` and
  `StallDetail` decide both.
- `$PANOPTICON_DIR/stalled.json` holds every judged SELF PR's verdict from
  the last gather (`{generatedAt, threshold, prs: [{number, title, url,
  verdict}]}`; a verdict also records the `head` it judged). It is
  rewritten each gather, and read first for the previous verdicts. A corrupt
  one is not a stop-the-run file: the gather reports it (stderr in `poll`,
  the status line in `watch`), judges the PRs without it and replaces it.
- `panopticon stalled [--json]` lists the stalled PRs and their reasons from
  that file. It is read-only: no gather, no lock, no writes. `--json` prints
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
  `#pr-stalled`. PRs held only
  by scripts and review bots are filed first, then the most recently active;
- while it stays stalled, only its labels change, silently, as its reasons do;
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
