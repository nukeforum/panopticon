# Changelog

All notable changes to panopticon. Panopticon has no tagged releases, so
entries are grouped by the date they landed on `main`, newest first. Each
entry names its commit.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-22

### Added
- ATC: `pressure.announce_seconds` holds back the announcement of a memory
  warning until it has lasted that long; one that is over sooner is not
  announced, nor is its end. Critical is announced at once, and stopping what
  is idle never waits (a237ab1).
- ATC: with `pressure.simulators` on, a booted simulator nobody is using is
  shut down under pressure, after the idle emulators and before the build limit
  is lowered. A build or another process that names it counts as using it, as
  tests started by a script take no lease (a237ab1).
- ATC: a build started by a tool that is not the shell (one an MCP server
  offers, say) takes a build slot. Such a call never reached the hook as a
  command, so it ran past the limit. `builds.tool_patterns` names the tools,
  and the hook's matcher has to include them; a call to one waits in the same
  line as a build command and is refused in a worktree that is already
  building. Its worktree is the one a path in its input names, else the
  session's (ef74f33).
- ATC: Xcode's build output (`~/Library/Developer/Xcode/DerivedData`) is in
  the disk ledger, and a folder in it that nothing has written to for 7 days
  is removed by the continuous clean-up, as the caches of unused tool
  versions are (1470553).
- Stalled jobs: the playbook covers six blockers that kept coming back in
  stalled PRs: CodeRabbit's "Breaking Change Documentation" check, a "decision
  for the owner" with no owner named, a release-freeze hold nobody lifted,
  Danger's advisories that never block, stale description text ("Stacked on
  #N"), and "Claude PR Steward stopped watching". It no longer assumes the PR
  has a stall ticket (fc22dc3).
- Jobs: `panopticon jobs` says when your edited stalled playbook is not based
  on the version panopticon ships (d37d3b9).
- CI jobs: the session first checks the failure against the playbook's list of
  known failures that aren't the PR's (section 7 of
  `$PANOPTICON_DIR/playbooks/stalled.md`, now also written for ci jobs), before
  it retries, builds or changes code. The list gains four: the screenshot job's
  merge conflict that cancels lint, the test build and unit tests; Kotlin's
  incremental-compile internal error; the build-cache lock timeout; and
  GitHub's burst limit on GraphQL. The playbook's part on fixing gains two
  test-writing pitfalls: warnings as errors, and Robolectric's default text
  measurement (800be1c).
- Jobs: a job is cleared once GitHub says its PR is merged or closed, whatever
  its state, also one left from before `watch` started. Only pushed and
  nothing-to-do jobs cleared before, so a question or failure on a merged PR
  stayed on the Jobs tab for good (android#43146, #43611, #45110). A PR merely
  missing from the gather, a failed lookup and a failed gather clear nothing. A
  working session is left until it ends or waits, and the one you are typing
  into until you leave it. The status line says which job went, why, and that
  its question did; work in the worktree is not touched. A reopened PR starts
  over (92c915e).
- Stalled jobs: a session may correct outdated, wrong or missing parts of the
  description on your own PRs without asking. It edits the live text, only the
  part concerned, adds no @mention or request to anyone, and says in its
  summary what it changed (35ebe51).

### Changed
- ATC: the refusal of a build says that nothing in its command ran, so an edit
  chained in front of the build has to be made again (df00400).

### Fixed
- Stalled jobs: the playbook gives a loop that waits for a bot's reply on a
  thread. A session wrote its own, which ran the full hour although CodeRabbit
  had replied after two minutes: zsh's `echo` broke the JSON of a multi-line
  comment, and the loop hid the error. The new one filters in `gh --jq`, and a
  query that fails ends it instead of reading as "no reply yet" (638ac7b).
- ATC: an Xcode build whose project took more than a minute to prepare lost its
  slot before `xcodebuild` started, and one build more than the limit then ran.
  The slot is kept while the command that starts the build is running (1b7f7ca).
- ATC: an emulator shut down to free memory is listed as that, with the time it
  had really gone unused, and not as unused for `devices.idle_seconds` (08736d9).
- Jobs: a gather that was already running when a PR's job ended no longer
  starts another job on that PR, nor adds it to the merge queue: it may have
  read the PR as it was before the job's work. A rebase was started again
  seconds after one had pushed. The next gather decides; a manual start (`g`)
  works at once (030cd37).
- ATC: a build waiting for an emulator moved ahead of the others in line the
  moment that emulator was released, as if it had gone unused for long. Only
  the time since its last use counts now, a test that took no lease included
  (13a9fe6, e953b7d).
- ATC: a script that drives an emulator (`bash rep.sh`, `python3 drive.py`)
  takes its lease, and keeps it while it runs. The emulator was called free
  and given to another session halfway through. A sub-agent that ends its turn
  with such a script running keeps the emulator too (b0973ee).
- ATC: a build in a function written without spaces (`gw(){ ./gradlew …; }`)
  is seen as a build (b0973ee).
- ATC: a running `gradlew --status` (or `--stop`, `--version`) is not counted as
  a build. ATC's own clean-up of idle daemons runs one (8739902).
- ATC: while memory pressure keeps emulators from starting, none is logged as
  "started again"; whether one is wanted is judged once it is calm, and not at
  all if another has come free by then (8e06227).
- ATC: while an Xcode build ran, every hook call asked `lsof` for its folder,
  which takes seconds on a busy machine, with ATC's state locked. Sessions
  queued up behind it and builds were refused ("in use by other sessions for
  too long"). The folder is now read once per build (f486b0e).
- ATC: `adb` run through a function or variable the command defines (`a() { adb
  -s <serial> "$@"; }; a install …`) needs the emulator's lease like any other;
  it slipped past. A quoted text that only mentions such a command, as in a
  message or a search, is no longer refused (df00400).
- Merged/closed check: `gh` output that names no known PR state no longer reads
  as "closed". The PR stays unresolved and is looked up again on the next
  collect (92c915e).
- ATC: a build of a few seconds no longer holds its slot for a minute when no
  hook call happened to run beside it. The service, which looks at the running
  builds every `builds.watch_seconds`, now marks the slot as used, so it is
  freed `builds.grant_gap_seconds` after the build (98320dc).
- Stalled jobs: an updated playbook now reaches the sessions. The file at
  `$PANOPTICON_DIR/playbooks/stalled.md` was written once and never again, so
  a machine kept the version of its first stalled job. An unedited copy, also
  one written before this change, is now replaced when the next stalled job
  starts; a file you edited, emptied or linked stays as it is (d37d3b9).
- ATC: a build that dies within seconds and is started again is no longer
  refused for the slot the first one still holds. It takes that slot over,
  unless others are waiting in line (d9e78de).
- ATC: builds let through one after another in the same folder hold one build
  slot, not one each. A tool that builds itself for a second at every run was
  never seen building, so each run held a slot for a minute, and other builds
  were refused with slots free (c6ec082).
- Stall blockers: a review bot that keeps disputing a fix until it is checked
  on real hardware is no longer "another round" for an agent. On android#43664
  CodeRabbit asked, after the author's emulator runs, to "confirm that a real
  BLE ring failure during Find counts `recordTileRingError` once", which no
  session can do, so the PR looked agent-actionable for good. The blockers'
  second read now reads the last comment of only the threads a review bot
  still disputes, and one that asks for verification on a real device (real or
  physical device or hardware, BLE-capable, real BLE, on-device tests, with a
  verify, run, test or confirm in the same sentence) makes the thread a
  `device-check` blocker: yours, not an agent's. Only the finding is kept in
  `stalled.json`; an open ticket gets a `blockers changed` comment (392cd3c).
- Jobs: a job that ended with nothing new to do no longer runs again because a
  job of another kind ran on the PR in between. A PR kept one memo of its last
  ended job, and any new job erased it: on android#43664 a stalled job ran
  again under an unchanged stall key after a feedback job, and the two could
  keep restarting each other. `cleared` in `jobs.json` now holds one memo per
  PR and kind, also for an ended job that another kind's job replaces. A ci or
  rebase memo still gives way once another job pushed or the head moved under
  it. Older binaries can read the file, and theirs loads unchanged (51a1ece).
- Jobs: a job's Rex tab is no longer lost when its record goes while the tab
  is open. Auto-clear and `x` removed the record before closing the tab, so a
  failed close forgot the tab for good (and the "auto-cleared" note hid the
  failure); `X` and a new job for the same PR dropped the tab without closing
  it. The session kept running in its worktree, which kept ATC from cleaning
  it up. Such tabs are now kept on `rexOrphans` in `jobs.json` and closed on
  every collect until Rex reports them gone; one that keeps failing is on the
  status line and listed by `panopticon jobs` (8a6e226).

## 2026-12-21

### Added
- Stalled jobs: a stalled PR whose blockers give an agent work (drafts
  included) gets a `stalled` session, after rebase, ci and feedback and
  before review, under the usual holds, drafts, leases and max jobs. Its seed
  lists the blockers; its contract has it run `agentbus rules`, follow the
  playbook at `$PANOPTICON_DIR/playbooks/stalled.md` (written once from a copy
  in the binary, never over your edits), wait up to 1h for CodeRabbit and stop
  after 3 rounds (`stallBotWait`, `stallBotRounds` in `config.json`), and
  follow the push protocol: `panopticon hold` before unpushed commits and
  before resolving the last open thread, unhold only once `git ls-remote`
  shows the fix. It runs again only when the head, the newest comment or
  review, the review states or the queue state change. It claims the PR's
  prstall ticket with a comment and comments its outcome when it ends; a
  ticket another agent claimed keeps the PR from a job. The status file's new
  `waiting_on` list shows on the Jobs tab and in `panopticon jobs`
  (35fa503, b4ffbdb, fd156b7).
- ATC: Xcode builds and simulators. A build run through `xcodebuild`
  (also `tuist build|test|cache`, `swift build|test|run`, `fastlane <lane>`,
  however launched) takes a build slot and leases its worktree, sharing the
  limit and the line with Gradle builds. A simulator is leased by its
  identifier like an emulator: `simctl` verbs that change it and tests run
  through `xcodebuild` need the lease, looking does not, and a command that
  drives one without naming it is refused while several are booted.
  `panopticon atc emulators` lists booted simulators too, and `atc builds`
  splits times by what built. Settings: `builds.xcode.*`,
  `devices.simulator_list`; nothing runs on a machine without Xcode (a996e1f).
- Stall blockers: each stalled PR now lists what holds it, one entry per
  thing that has to happen, with who must act, what they must do, since when,
  the thread or review it concerns, and whether an agent session could do it
  now (`actionable`, `draft` for a post that needs the user's OK). Threads are
  addressed, moot (their file left the diff), needs a fix, needs a reply, or a
  Danger CODEOWNERS ask. A reply under the author's account is the ask, never
  the owner's ack. Approvals follow GitHub's review decision, and the count
  includes stale approvals and bots (GitHub counts coderabbitai's). A required
  reviewer team is named when the PR changes its paths, from the default
  branch's ruleset. CodeRabbit's change request becomes `review`, `full
  review` or `resume`, or a wait when you already asked. Danger's FUE2 and
  line-count reports go to who clears them (a table in `stallblockers.go`),
  and claude[bot] is always the user's call. A stacked PR names its base PR.
  The blockers are in `stalled.json`, the SELF row's amber line (`stalled
  [agent can act]: who - what; …`), `panopticon stalled` and the stall ticket
  body. Detection, reasons and ticket filing are unchanged, and nothing writes
  to GitHub. The bodies the blockers read come from a second query, only for
  the stalled PRs, so a gather stays near its old size (about 1.8 MB instead
  of 7.4 MB at 103 PRs with 4 stalled); if that read fails, the verdicts stand
  without blockers and the error shows on the status line. (`8c54a0b`,
  `af6a5f0`)
- Stall blockers stay current on the ticket: each upkeep run re-analyzes an
  open stall ticket's blockers and, when their set changes (class, code, who,
  thread or review, actionable), comments the new grouped list on the ticket.
  A moved since or a reworded line is no change, and an unchanged list is
  never posted, not even after a restart: the body and each comment carry a
  `Blockers key` line, so the ticket itself says what it last listed. People's
  review-level comments are now blockers too: a question in a reviewer's
  newest review body waits on your reply (drafted for your OK), a request on
  a fix or answer, until you write after it or they review again; bots' bodies
  stay out. They are read one review per person, about 0.6 KB per stalled PR.
  A stalled PR nothing happened on (same head, same stall clock) reuses its
  previous read from `stalled.json` instead of reading GitHub again, except
  every 15 minutes while CodeRabbit's change request stands, since CodeRabbit
  edits its summary in place; the blockers are still recomputed, and the
  default branch's rulesets read, on every gather. (`b36963c`)
- Holds from the command line: `panopticon hold <pr>...` and
  `panopticon unhold <pr>...` set and clear the same holds as `h`, and
  `panopticon holds` lists them, so an agent can keep a PR out of jobs and
  the merge queue without the TUI or turning it into a draft. They work
  while a `watch` runs: `watch` now re-reads `holds.json` every second and
  before each dispatch and enqueue, and `h` changes only its own PR's entry,
  so it no longer overwrites holds set from outside. (`859a521`)

### Fixed
- ATC: `xcodebuild -find <tool>`, which `xcrun` runs for every tool it looks
  up, was counted as a running Xcode build: dozens at once took the build
  slots for some seconds and were logged as finished builds (57786d1).
- ATC: a command that names a worktree from the home folder (`cd
  ~/projs/worktrees/x && …`, `$HOME/…`, `${HOME}/…`) is now in that worktree.
  Such commands, which is how a sub-agent usually works since its shell stays
  where its session started, neither refreshed the lease nor were checked
  against it, so a sub-agent's lease lapsed as soon as its build ended though
  it had just committed, and another session took the worktree from the
  session it was handed back to. (`7697329`)
- ATC: `git push`, `git worktree remove` and `git worktree move` count as
  writes in a worktree, so a session can no longer push the branch of a
  worktree another session holds; `git --<option> <verb>` is read as `git
  <verb>`. `git merge-base` is no longer mistaken for `git merge`. (`ab01d96`)
- ATC: a git write inside quotes or backticks (`bash -c 'git pull'`, `sh -c
  "git push"`, ``x=`git stash` ``) counts as a write again; `ab01d96` had
  read it as a read. A worktree named with the home variable quoted alone
  (`"$HOME"/…`, `"${HOME}"/…`) is now in that worktree too. (`9192b78`)
- Merge queue: auto-queue no longer adds a PR that has an active job
  (`queued`, `running`, `pushing`, `needs_input` or `ready_review`). Such a
  job may move the head or hold commits that are not pushed, so the queue
  could merge the PR without them. The PR is queued once the job ends or is
  cleared; meanwhile its row shows `🟢` and the job's tag, not `🚂`.
  (`1d91eb8`)
- ATC: the lease of a worktree whose folder is gone is forgotten by the
  reclaim pass (`lease-forgotten`), so removed worktrees no longer stay on
  the board as free rows for good. Held leases, leases with a line and
  emulator leases are left. (`0290eb2`)

### Changed
- ATC: the folder-size ledger no longer waits for ever for a moment with no
  build. Once a measurement is an eighth of `disk.ledger_seconds` (three
  hours) past due it is taken with builds running, so a machine that always
  has a build running still learns where its space went (1faf954).
- Tracker: the SELF PRs panel title counts its rows, `▾ SELF PRs (3)`, and
  shows `(0)` when there are none. (`adf705b`)

## 2026-12-20

### Fixed
- Jobs: a `needs_input` or `ready_review` job whose session has ended (its
  tab was closed, or it died with a previous `watch`) no longer takes a
  `MaxJobs` slot, so a few of them no longer stop every new job. It still
  keeps its state and still blocks a second job on its PR; re-attaching it
  takes a slot again. A Rex tab closed by hand sends no exit event, so each
  dispatch tick now re-checks the jobs' Rex blocks and releases the ones that
  are gone. (`0840fe8`)

## 2026-12-19

### Added
- ATC: `disk.trace_removal` (off by default) has ATC delete a finished
  worktree's folder itself, the way git does, and log any directory listing
  that ended with entries still in it, before git removes the worktree. A
  diagnostic for removals git abandons with "Directory not empty". (`c5be37c`)

### Fixed
- Dashboard: restarted soon after someone had the page open, it moved to the
  next port, because the port still held its predecessor's closed
  connections; the open page then went dead. It now takes its own port back.
  (`7ad3dab`)

## 2026-12-18

### Added
- Stalled PRs: panopticon judges each open SELF PR for a stall, with the
  criteria agentbus's prstall used (green CI, a standing approval, BLOCKED or
  BEHIND, quiet for 1h; conflicts, red CI and the merge queue never count). A
  stalled row shows `⌛ stalled <idle>` and a line with its reasons, and
  `panopticon stalled [--json]` lists them. The `stall tickets` setting
  (`stallTickets`, `PANOPTICON_STALL_TICKETS`; off by default) keeps one
  agentbus ticket per stalled PR in prstall's format, through agentbus's
  service commands, so prstall can be retired. (`91efd98`, `8e703b3`)
- TUI: one key table drives the help overlay, `--help`'s key list and a single
  tip line at the foot of every screen, which shows only the keys that work in
  the current tab, focus, panel and row. The help overlay now covers each tab,
  what jobs do, every setting, ATC, the tickets panel and Rex vs built-in
  hosting. (`c8322a1`)

### Changed
- Clean-up: the note for a removal that stopped in the top folder also says
  how long git had been deleting and which entry the folder lists first,
  which is where git stopped. (`4ca6afe`)
- Clean-up: when git abandons a removal without having changed any directory
  below the top, the log now says `git stopped at the top folder` and counts
  and lists what was left there, where it said nothing about where git
  stopped. (`8dc65a9`)
- TUI: PR rows show what panopticon will do, given the settings: `🚂` for a PR
  in the merge queue or one auto-queue is sending (not `✅ 🟢`), `⏳ <job>
  pending` for a job that will start once a slot or worktree is free, and
  `👉 …` for a step that is yours. Job tags that wait on you all start with
  `📄`; retried is `🔄`. The help legend lists them. (`6627a03`)
- Jobs: a CI job retries an infra or flaky failure on its own. It reruns the
  failed job when one of its tools can, and otherwise pushes an empty commit
  to start a new build, even when `AUTOFIX` would not let it push. If the base
  branch already fixes the failure, it brings the base in instead. (`4f3543c`)
- Jobs: every job is told to report `needs_input` only when you have to decide
  or do something, not while it waits for a build slot or CI, and not to say
  that nothing needs doing. (`4f3543c`)
- Clean-up: when `git worktree remove` stops partway and the clean-up finishes
  the removal, the log now names the files written into the folder since git
  started (`written during the removal: …`), or says there were none. This is
  to find what leaves a directory not empty. It also names the directory git
  stopped at, what that still holds, and any directory it could not read.
  (`75fe25f`, `a2865d4`)

### Fixed
- ATC: a place in line whose session had gone was logged as `queue-dropped`
  on every sweep (about every 30 s) until a hook next rewrote the line,
  because a sweep that only read the build line still reported it. It is now
  logged once, by the save that writes the line without it. (`0edb9f9`)
- Stalled PRs: a check re-completing on an unchanged, green head (Cycode
  re-scanning every open PR when develop moved) restarted the stall clock, so
  the stall ticket was closed as "active 2m ago" and a new one filed an hour
  later, leaving the triage on the old one. A gather now keeps the previous
  verdict's CI-green time while the head is the same and CI stayed green; a
  new head or a red or pending gather still starts a fresh clock. (`da55813`)
- Tests: the relaunch give-up tests could fail on a loaded machine, because
  dispatching the job used up their 1 s wait. (`0eb3861`)
- `--help` still said CI jobs retry "via the buildkite MCP". (`c912a4e`)
- Jobs: a job session launched while Claude Code's autoupdate was
  reinstalling claude ended at once with exit 127, and the job was failed.
  Such a session (exit 127 or 126 within 10 s, no status reported) is now
  launched again about every second, for up to a minute, on the Rex and the
  built-in hosts. (`eb61ce1`, #101)
- Jobs: a CI job's opening message told the session to retry a flaky build
  "with the Buildkite MCP tools", which sessions here do not have. It now
  says to retry when one of the session's tools can and, when none can, to
  ask the user to retry, naming the build and the job. (`b258589`, #99)
- Tests: `TestMuxReattachDetached` could read its stub's file between its
  creation and its write, and fail under load. (`e79d4b3`)

## 2026-12-17

### Added
- ATC: `panopticon watch` starts the web dashboard when it starts, unless one
  is already running, and `o` on the ATC tab opens it in the browser. A
  running dashboard records its process and port in `dashboard.json`.
  (`3b4da57`)
- ATC: the web dashboard shows machine pressure: a tile with the level, a
  notice above the board while under pressure, and a section with each
  probe's reading against its levels and what was stopped or lowered for
  pressure. (`3b4da57`)

### Changed
- ATC: an emulator named by its holder's waiting build stays with that
  session while the build waits or has a slot reserved, instead of being
  given up after five idle minutes. Other emulators the session holds are
  still given up, and the build-limit message says which is which.
  (`760025a`)

### Fixed
- ATC: with a roster, the last running emulator that was free was shut down
  for going unused and another was booted in its place seconds later, every
  idle time. The last free one is now left up. (`42c600c`)
- ATC: an emulator shut down for going unused (`devices.idle_seconds`) was
  started again by the roster about two minutes later, every time: the
  recycler forgot why it was down along with its measurements. It now stays
  down until it is wanted. (`9bb908f`)
- ATC: an emulator a build in the build line was for could be shut down for
  memory pressure, the emulator limit or going unused, or restarted, once its
  holder's lease had lapsed for waiting, sometimes seconds after the line
  moved that build up for it. It now counts as waited for. (`af23077`)
- ATC: a roster emulator shut down for going unused was started again a few
  minutes later when the roster looked at the devices just before the
  shutdown, so every two hours all of them went down and came back. It now
  stays down until it is wanted. (`d6fbbb4`)

## 2026-12-16

### Added
- Tickets panel (`J`): `o` opens the selected ticket's page in the browser.
  Providers give the page as the new `ticketing.Item` field `URL`. Only an
  absolute `http`/`https` URL with no spaces or control characters is opened,
  and the panel offers `o` only on an item that has one. `o` is now one of the
  panel's own keys, so an item's action can't use it.
- ATC: a pressure monitor. `pressure.probes` names commands that each print a
  number and the levels at which it is a warning or critical. While one is
  over, the service takes one step a sweep: shut down an emulator nobody
  holds, run the `pressure.shed` commands that stop idle things, then lower
  the build limit. Nothing in use is stopped. The roster starts nothing and
  the tuner raises nothing until it has been calm for
  `pressure.calm_seconds`; then the limit is put back. `panopticon atc
  pressure` shows what each probe reads. Off with no probes. (`dc2d5a1`)
- ATC: `disk.warn_gb` and `disk.fall_gb` warn once when free space is low or
  has fallen fast. Nothing is held for either. (`dc2d5a1`)
- ATC: `announce`, a command that tells other sessions of pressure and of the
  disk warnings. (`dc2d5a1`)
- ATC: `devices.idle_seconds` shuts down an emulator nobody has held or used
  for that long. A roster emulator shut down this way stays down until a
  command names it or no running emulator is free. Off by default. (`728b7e3`)
- ATC: build times. The service logs `build-finished` for each build that
  has ended, with how long it ran and how many ran alongside. `panopticon atc
  builds [HOURS]` gives the average, median and longest, split by how many
  builds ran at once, and how often a slot was not building while builds
  waited. `builds.watch_seconds` (10) sets how often it looks; 0 for never.
  (`bf8f599`)

### Changed
- ATC: a refusal now says to run `panopticon atc wait <ticket>` as the whole
  background command, since it ends by itself, and not to poll for it.
  `panopticon atc status` lists processes still waiting for a ticket that is
  in no line (`stale waiter`). (`6699d58`)
- ATC: under pressure the `pressure.shed` commands now run before an idle
  emulator is shut down, not after. (`768df22`)

### Fixed
- ATC: `atc wait` ended with exit 1, which means "the ticket left the line",
  when the machine was too busy for its process listing to answer in time,
  so a waiter still in line gave up its place. It now says so and looks
  again. (`3a0f3d6`)
- ATC: with several roster emulators shut down for going unused, the one
  woken for whoever comes next was followed by another each sweep until all
  were running again. One is now woken, and another only if it fails to
  start. (`2b6d9c8`)
- ATC: roster emulators shut down for pressure were all started again once
  it had been calm, wanted or not, which brought the pressure back. One shut
  down for pressure now stays down until it is wanted. (`f3af53e`)
- A beg session, or a plugin's session started with the new
  `pluginkit.RunSessionRetry`, waits up to a minute for `claude` when it
  can't start, instead of failing. Claude Code's npm autoupdate reinstalls
  `claude` in place, even at the same version: here it did so every few
  minutes, and each time `claude` was missing for up to 12 seconds and then
  briefly half-written. (`0977290`)
- ATC: a build behind a shell function, a brace group or a branch (`gw() {
  ./gradlew "$@"; }`, `{ ./gradlew …; }`, `then ./gradlew …`) was not seen
  as a build, so it ran past the limit without a slot. (`e884458`)
- ATC: the limit on emulators judged an emulator whose lease had been released
  by how long it had been up, so it could shut down one used minutes before.
  A release now records when, and the limit and the recycler count from it.
  (`dc2d5a1`)
- ATC: the limit on emulators and the pressure monitor logged an emulator as
  shut down before telling it to go, so one that did not answer was logged
  as done. They now log after the command. (`96b5722`)
- ATC: `panopticon atc limit` accepted 0 or less, which stops every build. A
  limit under 1 is now refused. (`96b5722`)
- ATC: a place in line dropped because its session had gone, or because it
  lapsed, left no trace. It is now logged as `queue-dropped` with the reason.
  (`8659d53`)
- ATC: a command that exited non-zero counted as having worked, so an
  emulator that refused to shut down was logged as shut down, a failed shed
  or `announce` command was not logged, and a launchd job that would not load
  was reported installed. Those now fail. (`b40cbf7`)
- ATC: settings that cannot be read left no event while the hook let every
  call through. Logged now as `settings-error`, once per error. (`b40cbf7`)
- ATC: a script whose only Gradle invocation is a query (`--status`), and a
  build script a shell only reads (`sh -n`), were held to the build limit.
  Neither is a build. (`3d9565b`)
- ATC: a build slot was offered to the next in line in the moment between
  two builds of one command, and that session was then refused. A slot is
  now held for `builds.grant_gap_seconds` (30) after its build ends, except
  from the same session's next build. (`40621f4`)

## 2026-12-15

### Added
- ATC: with `agents.separate` on, each sub-agent of a session holds its own
  leases and place in line, so two sub-agents of one session exclude each
  other as two sessions do. A session still shares with its own sub-agents.
  A finished sub-agent hands back what it held (`SubagentStop`), and one that
  leaves its leases unused for `agents.idle_seconds` gives way to a sibling.
  (`ebc5219`)
- ATC dashboard: a radar-scope logo and tab icon (`/favicon.svg`). (`10f0fc4`)
- ATC: `devices.max_emulators` limits how many emulators run at once, whoever
  started them. Over it, the service shuts down the free one unused longest;
  one in use, in a line or only just up is left alone. At the limit the
  roster starts nothing. (`702bb18`)

### Fixed
- ATC: a Gradle build run from a shell script without a `.sh` extension got
  past the build limit. A path to a file starting with a shell's `#!` line
  now counts as a script. (`3a94ea1`)
- ATC: the check that refuses a Gradle install naming no device matched the
  command's text. It refused messages and searches that only mentioned an
  install, and treated `installDist` as a device install. It now looks at the
  Gradle tasks themselves and leaves `install…Dist` tasks alone. (`3a94ea1`)

## 2026-12-10

### Added
- Ticketing provider plugins. Panopticon no longer has Jira built in: each
  merged SELF PR goes to the active provider, and the J panel shows that
  provider's items and actions. A provider is either compiled in (via the now
  public `cli.Main`) or a separate program speaking newline-delimited JSON-RPC
  on stdio. It is chosen with `config.json` `ticketing` or the settings
  screen's tickets row, and shared session helpers moved to `pluginkit`.
  (`ee73206`)

### Changed
- **Breaking:** the `jiraSite`, `jiraApproval` and `versionFiles` config keys
  are refused at startup, with a pointer to `ticketing.options`. (`ee73206`)
- A merge the ticketing provider can't take waits in `tickets-pending.json`
  and is handed over on the next poll or watch tick. Before, poll left
  `state.json` unsaved (re-notifying the merge every cycle) and watch dropped
  the merge. (`1a96408`)
- Headless sessions keep their stderr and exit status, so a beg session that
  dies says why in `job-<n>-last-error.txt`. (`1a96408`)
- ATC: a build is refused with a retry hint when the process list doesn't
  answer, ATC state stays locked, or the hook runs past
  `builds.hook_deadline_seconds` (default 20). Commands that aren't builds are
  still let through. The suggested hook timeout went from 5 to 30 seconds.
  (`f125ed4`)

### Fixed
- `gh` replies that aren't JSON ("no healthy upstream", "invalid
  character …") are retried like other transient failures, including
  `start`'s `gh repo view`. (`1a96408`)
- ATC: a wrapper script that changes into another worktree had its build
  recorded under the script's folder, so the same session kept getting new
  build slots. The build and lease are now recorded in the worktree it builds
  in. (`53617d9`)

## 2026-12-09

### Added
- ATC plugins: a configured program can be asked about matching Bash
  commands, and can refuse the command, lease the resources it names, or pass
  notes to the session. A plugin that fails is logged and ignored. (`8bf7d06`)
- ATC emulator roster (`devices.roster`): emulators the machine should keep
  running, each with its start command. The service restarts missing ones one
  at a time, with backoff, and doesn't interfere with recycles or manual
  boots. Missing roster emulators show in `atc emulators`, the tab and the web
  dashboard. (`8bf7d06`)

### Changed
- ATC web dashboard: each emulator's restarts and memory history open under
  its row. The module build lane moved in with the other builds, merged
  worktrees in with the worktrees, and the summaries show space used over
  capacity, warnings and errors in the last hour, and load against core count.
  (`9ebf145`)

### Fixed
- ATC: the event log's folder is created before the first event is written.
  (`8bf7d06`)

## 2026-12-08

### Added
- ATC: every 15 minutes, disk space that can be regenerated is reclaimed:
  - git-ignored build output in idle checkouts, waiting less the less space
    is free;
  - stale build-cache entries;
  - sub-agent worktrees with no commits or changes of their own;
  - APKs older than two days;
  - tool caches no Gradle wrapper uses.

  Identical run files share storage through copy-on-write clones. (`a67d51b`)
- ATC: free space is recorded every five minutes. The disk report, ATC tab
  and web view show how fast it is falling and when builds would be held, and
  a daily ledger of folder sizes shows which folders grew. (`a67d51b`)

### Fixed
- Jira transitions are sent as `transition {"id"|"name"}`, matching
  Barndoor's changed `transitionJiraIssue` schema. Since 2026-12-07, every
  move to Done had failed. (`fff95d9`)

## 2026-12-07

### Added
- **Air traffic control (ATC)**, ported from the Python scripts to Go as
  `panopticon atc …`, using the same state files (`04c85f6`). ATC keeps one
  session per worktree and per emulator, limits concurrent Gradle builds and
  recycles emulators. It also brings:
  - an ATC tab in watch (`3` or `a`);
  - disk monitoring that holds builds below `disk.critical_gb`;
  - `atc serve` and `atc service install` (launchd);
  - `atc dashboard`, the web view.
- The ATC tab matches the web view: time waiting in line, recent build-limit
  decisions, each emulator's restarts and memory trend, and recent events,
  with a filter (`/`) and a toggle for lapsed leases (`l`). The web view gained
  the disk tile, the build-hold banner and the merged-worktree queue.
  (`1985327`)
- Merged PRs' worktrees are removed as they go. Watch reports each merge to
  ATC, and the service removes the worktree and its local branch once nothing
  holds or builds in it. The sweep runs every `disk.merged_seconds` and is
  turned off with `disk.cleanup_merged`. `atc merged` lists the queue and
  `merged-sweep` runs a sweep by hand. (`775ad33`)
- Full clean-up streams each step's progress, shown by `atc disk` and the ATC
  tab, and there is a new `worktrees --gc --progress`. (`775ad33`)
- Job sessions aren't started in a worktree another process is using. Such a
  PR waits without using up a job slot, and its row says why. (`f689092`)

### Changed
- The job dispatcher asks ATC whether a worktree is in use, so idle Gradle
  daemons, parked shells and the PR's own finished job no longer block a job.
  (`04c85f6`)
- Org-specific values moved to `config.json`, with neutral defaults: Jira
  updates off, base branch `main`, no Fix Version prediction. The keys are
  `jiraSite`, `baseBranch`, `versionFiles` and `begChannel`. (`dacccdc`)
- ATC's launchd job runs at Interactive priority, and stopping it no longer
  takes restarted emulators down with it. An emulator restarted at background
  priority had taken 205 s to boot. (`b36a8aa`)

### Fixed
- `git worktree remove` can drop a worktree and then fail with "Directory not
  empty", leaving an orphan folder. The merged sweep and full clean-up now both
  finish such removals, using shared `wtstatus` code. (`20c2fdb`, `d1b2e93`)
- Commands that time out (such as `ps` or `adb` under load) are named in the
  error. (`b36a8aa`)

## 2026-12-04

### Added
- Approved, clean, non-draft SELF PRs targeting `develop` (the configurable `baseBranch`
  since 2026-12-07) join the
  merge queue automatically, pinned to the head commit. A commit that was
  queued once is never re-sent, and failed attempts retry after 30 minutes.
  Turned off with `autoQueue` or `PANOPTICON_AUTOQUEUE`. (`7c86015`)
- Others' PRs I reviewed get re-reviewed automatically when new commits land
  (🔁), with their own `reviewModel` setting (default opus). (`24a755f`)
- An `auto-review` toggle (`autoReview`, `PANOPTICON_AUTOREVIEW=0`) for those
  re-reviews. (`2ec9990`)
- Pluggable notifications (`PANOPTICON_NOTIFIER`: `auto`, `rex`,
  `terminal-notifier`, `osascript`, `none`). Inside a Rex pane they arrive as
  native Rex notifications (OSC 777). (`d8ad264`)

### Changed
- The README is now an overview, with detailed docs next to the code in each
  directory. (`556247c`)

### Removed
- `PANOPTICON_SESSION_TIMEOUT`, which was parsed but never enforced.
  (`d742ced`)

### Fixed
- The status sweep restamped unchanged jobs on every tick, so a finished job
  never aged out and its PR was never dispatched again. (`5f712f3`)
- Failed notification sends are logged with `--debug` instead of vanishing.
  (`d8ad264`)

## 2026-12-03

### Added
- A `model` setting for job and beg sessions (`fixModel`,
  `PANOPTICON_FIX_MODEL`). A re-attached job resumes in the model it started
  with. (`fc1bf3a`)
- The Jira ticket of a merged SELF PR moves to Done and gets a predicted Fix
  Version, through Barndoor, reviewed in the J panel. (`d97c313`)
- Jira sessions run behind a fail-closed `PreToolUse` guard and may only
  write the validated plan. A `jira` setting chooses `auto` (default) or
  `approve`. (`df63d5a`)
- Worktree classification ported from Python: dangling, in-use, wip, merged,
  dead or parked. Available as `panopticon worktrees [--gc]` and
  `cmd/worktree-status`, and each SELF row shows its worktree's state.
  (`d08b783`)

### Fixed
- A Jira prepare session could transition a ticket before approval. It is now
  read-only. (`df63d5a`)

## 2026-12-02

### Added
- Job sessions run as Rex tabs when watch runs in a Rex pane
  (`PANOPTICON_MUX_BACKEND`: `auto`, `pty`, `rex`). Rex jobs survive quitting
  and are adopted by the next watch. (`922a396`)

### Changed
- Job sessions start with the task as their first message, and panopticon's
  contract goes in `--append-system-prompt`. (`922a396`)
- A corrupt state, config, jobs, beg, holds or dropped file stops the
  command and names the file, instead of being read as empty. (`041d338`)
- The `--debug` log rotates at 20 MB. (`041d338`)
- PR list and search calls ask for up to 1000 results, and a full page fails
  the gather instead of silently dropping PRs. (`041d338`)

## 2026-12-01

### Added
- First release: a Go TUI/CLI that watches your GitHub PRs and others'
  review requests, works out review, CI and merge state, and dispatches
  Claude Code sessions for fixes, CI triage, rebases and review-request
  drafts. (`cdf0260`)

### Changed
- SELF PR details are fetched in batched GraphQL queries: 9 `gh` calls instead
  of 89 for 88 PRs, and roughly half the gather time. (`b089714`)
- `gh` calls retry on transient errors, and only one writer runs at a time
  (`flock`). (`c84fec1`)

### Fixed
- Job prompts were given empty head and base branch names. (`c84fec1`)
- A dropped PR whose lookup failed was pruned or misreported as closed.
  (`c84fec1`)
- Bot comments counted as human replies. (`b089714`)
- A data race in mux session teardown. (`c75f4cd`)
