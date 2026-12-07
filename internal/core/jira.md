# Jira updates for merged PRs

Code: `jira.go` (store, key extraction, fix-version prediction, plan
validation, sessions, the guard hook); the TUI side (first-session dispatch,
the `J` panel) is `../tui/jiraflow.go`.

When one of your (SELF) PRs merges, `watch` brings the Jira ticket named in its
title up to date: it moves the ticket to **Done** and fills in the **Fix
Version** if Jira left it empty. It is off until `config.json` names the
Atlassian site in `jiraSite` (e.g. `"jiraSite": "example.atlassian.net"`): with
none, a merge records nothing and starts no session. The settings-screen `jira`
row (`config.json` `jiraApproval`, `PANOPTICON_JIRA_APPROVAL`) picks how:

- **`auto` (default):** the update is applied right away. A write that does
  not go through, because Barndoor holds it for approval or refuses it, falls
  back to approval in the Jira panel.
- **`approve`:** nothing is written to Jira until you approve it in the Jira
  panel.

The parts of the flow:

- **Which ticket.** Only the leading bracketed key of the PR title, per the
  title convention: `[ABC-123] …` → `ABC-123` (`JiraKeyFromTitle`). A
  merged PR with no leading `[KEY]` is listed as *skipped* with that reason.
  Closed (unmerged) PRs and OTHERS PRs are ignored. SELF comes from the PR's
  last stored record, since a dropped PR is no longer in the live facts.
- **What the ticket needs.** On the tick that detects the merge, a headless
  `claude -p --model haiku` session reads the ticket through the **Barndoor**
  gateway (`atlassian-official`, on the `config.json` `jiraSite`) and works out:
  - a `transitionJiraIssue` to Done, if the ticket is not already Done and a
    transition goes *directly* to Done. Otherwise the summary names the
    current status and the status is left alone;
  - an `editJiraIssue` setting `fixVersions`, only if it is **empty**, the PR
    merged into the base branch (`config.json` `baseBranch`, default `main`),
    and exactly one unreleased project version matches the predicted next cut.
    The prediction is read from the `config.json` `versionFiles` on the clone's
    `origin/<baseBranch>`: the first file whose `pattern` matches gives the
    version (its first capture group), as `major.minor.patch` (`26.49` →
    `26.49.0`). It needs a configured `clone` and at least one version file,
    and it reflects that clone's last fetch.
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
