# Merge queue for approved PRs

Code: `mergequeue.go`; the per-tick dispatch is `../tui/queueflow.go`.

`watch` adds your (SELF) PRs that target the base branch (`config.json`
`baseBranch`, default `main`; `App.BaseBranch`) to the
merge queue once they are approved and nothing blocks them. The
settings-screen `auto-queue` row (`config.json` `autoQueue`,
`PANOPTICON_AUTOQUEUE=0`) turns it off; it is on by default.

- **Ready (`queueReady`).** A SELF PR is ready when all of these hold, judged
  on the tick's live facts:
  - it is not a draft;
  - its review decision is `APPROVED`;
  - GitHub reports its merge state `CLEAN`: required checks green, no
    conflict, no required review or conversation outstanding. `BLOCKED`,
    `UNSTABLE`, `DIRTY` and `UNKNOWN` all wait (the *live* value is used, not
    the last known one Table 1 shows);
  - no check is failing;
  - it is not already in the queue (`isInMergeQueue`).

  Derive lists the ready PRs, on any base, as `RenderModel.QueueReady`.
- **Not sent (`EligibleEnqueue`).** A ready PR is skipped when its base is not
  the base branch (a PR stacked on another branch never qualifies), when it is held
  (`h`), when it has an active job (`JobStore.HasActiveJob`) or one that ended
  after the gather started (`JobStore.endedSince`), or when the
  attempt log already has an attempt at the same head
  commit that succeeded, or that failed less than 30 minutes ago. GitHub takes
  a PR out of the queue when its merge group fails; re-adding the same commit
  would fail again, so such a PR waits for a new push.
- **An active job keeps a PR out.** Any job that is not terminal counts
  (`Job.IsActive`): `queued`, `running` and `pushing` are about to move the
  head, and `needs_input` / `ready_review` may hold commits in the worktree
  that are not pushed yet (a local rebase, a prepared fix awaiting your push),
  so the head judged ready is not the one to merge. The PR is queued by the
  first gather that starts after the job ends (`pushed`, `noop`, `retried`,
  `failed`, `cancelled`) or is cleared (`x`): one already running then may have
  judged it on the state from before the job's work. A job left waiting on you keeps the PR out
  until you answer or clear it; its row shows the job's tag (`⏸ needs input`,
  `📄 …`) next to `🟢`, not `🚂`. A job on another PR changes nothing. There
  is no manual enqueue key, so this applies to every enqueue panopticon makes.
- **Enqueue (`EnqueuePR`).** One `enqueuePullRequest` GraphQL mutation per PR,
  run in the background, with `expectedHeadOid` set to the head commit the PR
  was judged on, so GitHub refuses it if the PR moved since the gather. The
  queue's own settings pick the merge method. The outcome is a notification
  (🚂 added / ⚠️ not added, with the title) and a status-line note carrying
  gh's error on failure. An enqueue still in flight is not started again by a
  later tick.
- **On the row.** A PR in the queue, or one auto-queue is sending, shows
  `🚂` in its merge slot instead of `🟢`. An approved, clean PR with an
  active job keeps `🟢` and shows the job's tag. One with no job that
  auto-queue will not send shows `👉 queue it` (auto-queue off, or held), `👉 merge it`
  (not on the base branch), `👉 dropped from queue` (this commit was added
  before the last gather, which saw it outside the queue) or `👉 enqueue
  failed` (within the 30-minute retry backoff). See
  [Row status](README.md#row-status-what-happens-next).
- **Persistence.** `$PANOPTICON_DIR/queue.json`
  (`{"attempts":{"<pr>":{"headOid","at","error"}}}`, atomic, refused if
  corrupt). PRs no longer open are pruned from it each tick.
- **`poll` does not enqueue.** Only `watch` does.
