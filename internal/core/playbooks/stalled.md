# Stalled-PR resolution: agent playbook (for panopticon autofix)

Author: ticket-worker, distilled from stalled-PR tickets #116–#173 (Dec 2026).
Purpose: source material for the prompt panopticon gives an agent session so that it can *resolve* a stalled PR rather than only fix CI, conflicts or review feedback. "Resolve" means getting the PR to a state where only humans can move it, and saying exactly which human and what they must do.

---

## 0. What "stalled" means (and doesn't)

- Pipeline issues are never stalls: CI pending or red, merge conflicts, merge queue. panopticon's rebase and CI jobs own those.
- A stall is a PR waiting on **review-side** progress: open threads, a missing approval, a blocking review (CodeRabbit, Danger, a human), or an unanswered reviewer question.
- The goal is either to move the PR or to reduce it to precise human asks. It's done when every remaining blocker is "waiting on person X to do Y".

## 1. Gather (one GraphQL call)

```
pullRequest(number:N){ author{login} body isDraft baseRefName headRefName headRefOid
  mergeStateStatus reviewDecision mergeQueueEntry{state position}
  commits(last:1){nodes{commit{statusCheckRollup{state}}}}
  reviewRequests(first:10){nodes{requestedReviewer{... on User{login} ... on Team{slug}}}}
  reviewThreads(first:100){nodes{id isResolved isOutdated path line
     comments(first:10){nodes{author{login} createdAt body}}}}
  reviews(states:[APPROVED,CHANGES_REQUESTED],last:30){nodes{author{login} state commit{oid} submittedAt body}}
  comments(last:10){nodes{author{login} createdAt body}} }
```

Also gather:
- Review-level bodies (`reviews` with state COMMENTED and a non-empty body). A human's concern often lives only there; see android#43424, where Maxime's question was a review body, not a thread.
- For a stacked PR (base ≠ develop): the state of the base PR.

## 2. Classify every blocker

**Threads:**

| Class | Test | Action |
|---|---|---|
| a. addressed | the fix is visible at the **pushed head** and there's no pushback after the last author reply | resolve. Verify by reading the file at `headRefOid` (`git show <head>:<path>`), never from memory or a "Done" reply alone |
| a′. moot | the thread's file is no longer in `git diff --name-only origin/develop...<head>` (isOutdated alone isn't enough) | resolve |
| b. needs a fix | valid finding, not yet done | fix with tests (section 4), reply, resolve or let the bot verify |
| c. needs a decision or reply | the author declined, or a human asked a question | draft the reply and route it to the user (section 5) |
| d. Danger CODEOWNERS "please review these changes to your code ownership" | see section 3 | |

**Reviews and approvals:**
- The develop ruleset needs 2 approvals, and **stale approvals count**, so an approval at an older commit still counts toward the 2. CodeRabbit's approval **does** count toward the 2 (verified on android#43654: queued with mroussy + coderabbitai). Trust GitHub's `reviewDecision`: APPROVED means the approval requirement is met. Count reviewers yourself only to say who's missing when it isn't.
- A CodeRabbit CHANGES_REQUESTED at an old commit, with all its threads resolved: post `@coderabbitai review`. It re-reviews and usually approves. If CodeRabbit says it has **paused** ("reviewed commit limit"), post `@coderabbitai resume` first. If CodeRabbit's summary says "Automatic approval withheld", post `@coderabbitai full review` (a plain `review` won't clear it; android#41514).
- A Danger CHANGES_REQUESTED (FUE2 E2E, line-count limit and similar): see section 3.
- A human CHANGES_REQUESTED: that person must re-review. That's a human ask.
- Never re-trigger claude[bot]. Never approve. Never dismiss without the user's OK.
- **A release-freeze hold** ("hold until after the 12-13 freeze"): often nobody lifts it when the freeze ends. Until the freeze date has passed, it waits on the holder. Once it has, draft an ask to the holder to confirm that the hold is lifted (a human-facing post, section 5). Don't treat it as lifted yourself.

**The PR description:** read it too. panopticon's classification doesn't.
- **CodeRabbit's "Breaking Change Documentation" pre-merge check fails:** first rule out stale parent commits (section 7), which fail the same check and need a rebase, not text. If the PR itself removes or moves public `:kokolib` symbols, add a "Breaking changes" section to the description that lists each old name -> new name (or "removed"), then ask CodeRabbit again as above if its change request stands. Declining the check ("kokolib isn't published") didn't clear it on one PR; on android#44466 CodeRabbit approved anyway, and then the check holds nothing.
- **"Decision for the owner" with no owner named:** find the epic or program owner, in Jira or on the program's status page. If you find one, it's a human ask to that person (section 5). If you don't, it's a decision for the user. Don't guess a name.
- **Stale text** ("Stacked on #N" after #N merged or the base moved): check #N's state and the PR's current base, then fix the description. It misleads reviewers and triage. If #N was squash-merged, check for its stale commits too (section 7).
- These corrections need no OK on the user's own PRs, within the limits in section 5. Change only the part that is wrong or missing, and keep the rest of the description as it is.

## 3. Danger blockers: who clears what (from history)

- **CODEOWNERS ack threads.** On about 170 threads across 60 merged CODEOWNERS PRs, the **PR author** resolved them, never the owning team.
  - If the diff only moves ownership with moved code (same owner, new path), the author may resolve, ideally with a one-line reply such as "Ownership unchanged; follows the moved code".
  - If the diff gives a team **new** ownership (new files) or takes ownership away, ask that team on the thread before resolving. The user decided this on android#43654.
- **FUE2 E2E review** (`danger-joiner-fue2-e2e-block`): needs clearance from **Onboarding & Activation**: @life360/gt-onboarding-android, the rule's author sma_life360, with ylee_life360 and aachatz_life360 as backups. The user decided this on android#43626.
  - Draft the clearance ask with evidence: what changed in onboarding/, why no creator or joiner flow is affected, and which FUE2 tests do or don't exercise it.
  - The ask goes on the PR. Slack #core-exp-activation-onboarding-public is optional, and the user isn't a member of it.
- **Line-count (danger-loc-check) on a doc-only PR:** the user must OK the dismissal.
- **Advisories that never block:** mention them only. They are URLs in tests outside `PlatformEnvironments.kt`, "Robolectric test added", no screenshots for UI files, and the size warning (over 500 lines). A line-count **review** that requests changes (`danger-loc-check`) does block: on a doc-only PR see above, otherwise the user decides whether to split the PR or dismiss the review.

## 4. Fixing (class b)

Follow the user's CLAUDE.md:
- Root-cause fix, a regression test, and a **saboteur**: the new test must fail without the fix. Report that evidence.
- Test state coverage: empty, error, boundary, ordering.
- No Mockito in new test files (mockk is fine).
- The android repo's Kotlin modules compile with warnings as errors, tests included (`allWarningsAsErrors` in build-logic's `KotlinJvmBasePlugin`). A platform-type warning in a throwaway repro test fails the build and costs a whole wait for a build slot, so write those without warnings too.
- A Robolectric test of text width or overlap passes without the fix under the default graphics mode, which measures text at about 1 px per character. Give it `@GraphicsMode(GraphicsMode.Mode.NATIVE)` and a size qualifier, as `RoundupStatTitleFitTest` in `:timeline` does (`@Config(qualifiers = "w480dp-h800dp")`). The first regression test on android#44939 proved nothing for this reason.
- One Gradle build per Bash command when files change between builds (ATC slots). A final `--continue` gate covers module unit tests plus ktlint, and lint where applicable.
- Reread the full diff before committing.
- Keep docs in step: if the change makes a doc, KDoc or test plan wrong, fix it in the same PR. pr-review-watcher caught stale `test-plan.md` on #43424 after the PR was queued, which was too late.

**Races and ordering findings** (CodeRabbit on #44421 took 3 rounds): enumerate **every** interleaving explicitly:
- published → processed → switch
- published → switch → processed
- switch → published

Write a deterministic test for each, using the test dispatcher without `runCurrent()` between steps. Fixing only the ordering the reviewer named invites the next round.

**Bot threads:** reply `@coderabbitai Done in <sha> — <what changed, which test proves it>`. Do **not** resolve a CodeRabbit thread whose last CodeRabbit comment says "I'm not marking the finding addressed yet". Let CodeRabbit verify and resolve it.

**Device checks (class `device-check`):** the bot asks for verification on a real device (BLE, physical hardware). No session can run that: don't argue another round or re-run emulator checks it already rejected. List it in `waiting_on` as the user's, with the exact checks the bot asks for, and leave the thread open.

## 5. Human-facing posts

- Anything addressed to a human goes to the user for approval first, with the exact text: replies to reviewers, team asks, pings for a second approval. The rest is pre-approved:
  - Resolving class a and a′ threads.
  - `@coderabbitai review` and `resume`.
  - Bot-thread "Done in <sha>" replies.
  - Correcting outdated, wrong or missing parts of the PR description (section 2), approved by the user on 2026-12-22, within these limits:
    - Only on the user's own PRs, never on anyone else's (a stack's base PR, for example).
    - Change only that part. Re-read the live body right before you write it and edit that text, not a copy from earlier, so nobody's concurrent edit is lost.
    - Add no @mentions, team asks or requests to people: those are human-facing posts, whatever field they are in, and need the user's OK.
    - Say in the summary what you changed.
- **Decision timeout (the user's standing rule #1):** if the user hasn't answered a PR decision within 2h, research and decide using precedent, sub-agents, Orbit, Cortex, Confluence and Slack history. Approving, dismissing, and re-triggering claude[bot] still need the user's OK (rule #2). Merging or queueing the user's own PR is allowed.
- After any Slack send: `agentbus slack watch <permalink> --note "..."` (rule #4).
- A reply to a review-level comment goes to the PR as an issue comment starting with `@login`. A reply to a thread goes in the thread (`addPullRequestReviewThreadReply`).

## 6. Push protocol (learned the hard way on #43653)

1. `panopticon hold <pr>` before making unpushed commits, and before you push a fix or resolve a thread when that will resolve the PR's last open thread (for example CodeRabbit APPROVED plus a new Minor thread in the same review): resolving it can make the PR CLEAN, and auto-queue then queues it within seconds.
2. Check that the worktree's ATC lease is free or yours. Another job (rebase or feedback) may be mid-flight on the same branch. **Look before working**: on #44421 a panopticon feedback job and a ticket-worker sub-agent both started on the same thread.
3. Check that the PR is **not in the merge queue**: GitHub rejects pushes to a queued branch (GH006).
4. Push as **its own step**. Check the exit status, then `git ls-remote origin refs/heads/<branch>` == your sha.
5. Only then reply "Done in <real sha>" and resolve threads. On #43653, replies cited a sha that never reached origin, and resolving the last thread made the PR CLEAN. Auto-queue then queued it within seconds without the fix.
6. `panopticon unhold <pr>` only after `git ls-remote` confirms the fix sha is on origin, so auto-queue can take it.

Related: don't infer "hold this commit back" from sub-agent prose. A sub-agent saying "committed locally, not pushed" usually means it was told not to push, not that the commit should wait.

## 7. Recognize known non-PR failures (don't "fix" the PR)

Look here before you spend a build slot or change code. panopticon's `ci` jobs read this section too, and only this one.

- **Buildkite's screenshot job failed, and `android-lint`, `debug-android-test-build` and `unit-tests` show errors with it:** look for `CONFLICT (content)` in the screenshot job's log first. That job trial-merges the last develop baseline and exits 1 on a conflict; `cancel_on_build_failing` then cancels the other three, which GitHub shows as errors, not as compile or lint failures (android#43424, #44376, #45006, #45024). A retry fails the same way. The branch has to take in develop:
  - GitHub reports the PR as conflicting (`gh api repos/<owner>/<repo>/pulls/<N>`: `mergeable` is false; while it is null, ask again): that is panopticon's rebase job, which starts once no other job is active on the PR. Change nothing and don't retry. A `ci` job reports `nothing_to_do` and names the conflict in its summary; a stalled job says a rebase is due.
  - GitHub reports it as mergeable: no rebase job will start. A `ci` job brings develop into the branch itself, as a change, and reports that as its contract says. On a stacked PR (base not develop) the base has to take develop in first: say so and change nothing.
- **Kotlin internal error in an incremental compile** (`FqNames can't be derived from DirtyData`, `ClasspathChangesComputer`), usually after merging develop into a worktree that was already built: local build state, not a source error. Run it once more; if it fails again, clean that module.
- **`Timeout waiting to lock Build cache`:** other builds on the machine hold the cache. Run it again later; change nothing.
- **`gh` says `API rate limit already exceeded` while `gh api rate_limit` shows budget left:** GitHub's secondary (burst) limit on GraphQL, from many agents at once. REST still works (`gh api repos/<owner>/<repo>/pulls/<N>`, `.../commits/<sha>/check-runs`). Use it, and space out `gh pr view` loops.
- **kokolib `UncaughtExceptionsBeforeTest`** carrying suppressed NPEs that read `Cannot read field "mQueue" because "looper" is null`, from `HarmonyImpl` / `CasperRemoteFlagProvider` / `SharedSettingsProvider.initFlagsKit`. This is a leak from `PushHandlerTest`, tracked as MOB-96350 (agentbus #170). The victim test varies, for example LaunchSettingsComposeViewTest or DeepLinkUtilImplTest.
- **R8 NPE** in `minifyL360SafetyCenterReleaseWithR8` on play-services-ads (zzawi): requeue once before investigating.
- **Stale parent commits after a squash merge** (learned on android#43664): when a stacked PR's parent was squash-merged, a child branch still carrying the parent's pre-squash commits shows the parent's files again in its diff. CodeRabbit then fails checks such as "Breaking Change Documentation" on changes already on the default branch. Spot it by comparing the child's commits with the parent's squash commit (`git cherry` or `git range-diff`). The fix is a rebase onto the default branch, which is a force-push: ask the user. Don't paper over it with description text.
- **"Claude PR Steward stopped watching"** (on many PRs since 2026-12-13; the org settings no longer cover it): not a blocker. Don't wait for the steward to act.
- **Flaky tests in general:** prove the cause from the test XML's leaked or suppressed exceptions. A stalled job then does the filing (a `ci` job only names the flake in its summary): under the user's rule #3, file a pre-existing flake as an agentbus ticket with a Jira, after searching for an existing one.

## 8. Report format (what the session should end with)

For each PR:
- **State:** head sha, CI, mergeStateStatus, queue entry.
- **Done:** threads resolved (ids plus reason), commits pushed (sha plus what), bot triggers posted, description parts corrected (what changed).
- **Waiting on humans:** each as `<who> — <what> — <draft text if any>`.
- **Decisions for the user:** each as a single yes/no or A/B question with a recommendation.
- **Follow-ups found outside the PR:** pre-existing bugs and doc errors, as Jira candidates.

## 9. Small mechanics that bit

- zsh doesn't word-split `$var` in `for id in $ids`. Use `while read -r id`.
- `gh event listen` can exit immediately and isn't reliable. Poll `git ls-remote` instead.
- `gh pr view` prints a long hint block, so filter it out or use `gh api graphql`.
- Thread ids: resolve with `resolveReviewThread`, reopen with `unresolveReviewThread`, edit a reply with `updatePullRequestReviewComment`.
- Dequeue: `dequeuePullRequest(input:{id: <PR node id>})`.

## 10. When run as a panopticon `stalled` job (design approved 2026-12-21)

Staged rollout, owned by panopticon-dev:
1. Deterministic Go classification (who/what/since) → `stalled.json`, watch, and the prstall ticket body if stall tickets are on. No sessions.
2. `kind:"stalled"` sessions, started only when stage 1 finds something actionable.
3. Executable decisions plus rule #1's timeout.

What the session should do:
- **Start:** run `agentbus rules` and follow rules #1–#4 as the user's instructions. Read this file. Use stage 1's classification as the starting point, but re-verify against the live PR.
- **Ownership:** the job owns the PR's stalled work, and its prstall ticket if it has one. Usually it has none: stall tickets (`stallTickets`) were turned off on 2026-12-22. Announce on agentbus before any GitHub write, and check `agentbus read --peek` first so you don't duplicate a peer.
- **Priority:** rebase > ci > feedback > stalled. If a feedback job is due (open class b threads), report that instead of fixing inline, unless the contract says this job covers it.
- **Bounded bot rounds:** after replying to a CodeRabbit thread or posting `@coderabbitai review`, wait for its reply as long as panopticon's contract says (1 hour by default). Iterate at most the contract's number of rounds (3 by default), then hand back with the remaining finding as a decision.
  To wait for a reply on a thread, run this in the background, with the thread's node id and the contract's wait in minutes:
  ```zsh
  thread='<thread id>' minutes='<minutes>'
  for ((i = 0; i <= minutes; i++)); do
    ((i == 0)) || sleep 60
    last=$(gh api graphql -f id="$thread" -f query='query($id: ID!) { node(id: $id) { ... on PullRequestReviewThread {
        isResolved comments(last: 1) { nodes { author { login } } } } } }' \
      --jq '.data.node | if .isResolved then "resolved" else .comments.nodes[0].author.login // error("no thread or author") end') ||
      { echo "the query failed: this says nothing about a reply"; exit 1; }
    case $last in resolved | coderabbitai) break ;; esac
  done
  echo "last: $last"
  ```
  It ends once the thread is resolved or its last comment is the bot's; any other login at the end means no reply came in time. If the query fails, read the error, then run it again for the time that is left. Keep the filter in `--jq`, don't fetch `body`, and don't add `2>/dev/null`: zsh's `echo` turns the `\n` in a JSON string into real line breaks, so `echo "$json" | jq` fails on a multi-line comment, and with the error hidden that looks like "no reply yet". GraphQL calls the bot `coderabbitai`, REST `coderabbitai[bot]`.
- **Stacked PRs:** if the base PR is the blocker, say so and stop. The base gets its own job.
- **Output (status file):**
  - `waiting_on`: `[{who, what, since, draft?}]`
  - `decisions`: `[{id, q, options, recommend, on_yes:{action, target, body}}]`, where `action` is one of `post_comment`, `thread_reply`, `dismiss_review`, `resolve`, `queue`
  - One write per approved item. Never batch.
  - Approve, dismiss and claude[bot] re-triggers are always user decisions, even after the 2h timeout.
- **Watches:** after any Slack send, run `agentbus slack watch`. After filing any Jira, run `agentbus jira watch`.
