# internal/atc — air traffic control

Several Claude Code sessions working on one machine get in each other's way:
two edit the same worktree, six start Gradle builds at once, two drive the same
emulator, and the disk fills up. ATC sits in every session's tool calls (a
Claude Code hook) and keeps them apart. It runs no model and no server of its
own: each tool call runs `panopticon atc hook`, which reads a few small state
files, decides, and exits.

macOS only. Android-specific in two places (Gradle builds, `adb` emulators);
the worktree and build-limit rules apply to any repository.

## Contents

- [What it enforces](#what-it-enforces)
- [Setting it up](#setting-it-up)
- [Commands](#commands)
- [Settings](#settings)
- [Plugins](#plugins)
- [Disk space](#disk-space)
- [The services](#the-services)
- [Seeing the board](#seeing-the-board)
- [State files](#state-files)
- [How it was ported, and how it is tested](#how-it-was-ported-and-how-it-is-tested)
- [Files](#files)

## What it enforces

| Resource | Rule |
|---|---|
| Worktree | One session at a time. The first session to write in a worktree (an edit, a git state change, a build) holds it; the lease lapses 30 minutes after that session's last write there, or at once when the session exits. A running build keeps the lease alive. Reads are never restricted. See [What counts as a write](#what-counts-as-a-write-in-a-worktree). |
| Emulator | One session at a time may drive it (install, input, `am start`, UI automation). Reading from it (`logcat`, `dumpsys`) is not restricted. A script that drives one counts, and keeps the lease while it runs: see [Scripts that drive an emulator](#scripts-that-drive-an-emulator). An emulator held by a session that is itself waiting for a build slot is given up after 5 minutes, unless the waiting build's command names that emulator: then it stays with the session until the build has run or left the line. |
| Simulator | The same as an emulator, by its identifier: one session at a time may drive it (`simctl boot`, `install`, `launch`, `erase`…, or tests run through `xcodebuild`); looking at it is not restricted. See [Xcode builds and simulators](#xcode-builds-and-simulators). |
| Build slots | At most `builds.limit` builds run at once (default 4), Gradle's and Xcode's together. One more slot is kept for builds that only name tasks in light modules (`:module:task`), so a quick module test does not wait behind full builds. |
| Disk | Under `disk.critical_gb` free, no new build starts until a clean-up has run. The worktree of a merged pull request is removed once nothing uses it. See [Disk space](#disk-space). |
| Pressure | Off unless `pressure.probes` is set. While a probe reads over its level (memory, swap), the service stops what is idle, one thing at a time, and never anything in use. See [Pressure](#pressure). |

A refused tool call is not an error to the session: the hook's answer says who
holds the resource, puts the session in a first-come line, and gives it a
ticket. `panopticon atc wait <ticket>` blocks until the resource is reserved
for that session, which then has 10 minutes to use it (2 minutes for an
emulator, where a missed turn moves the session down two places, and three
misses drop it from the line). The build line is not strictly first come: a
build whose emulator has sat idle for 10 minutes moves ahead of builds that are
not holding an emulator, each of which is overtaken at most twice.

Run `wait` as the whole background command. It ends by itself, so nothing needs
to watch it: a loop that polls for it with `pgrep -f` matches its own command
line and never ends. `panopticon atc status` lists any process still waiting
for a ticket that is in no line (`stale waiter: …`).

A refused Bash command runs none of its parts: an edit chained in front of a build
is lost with it and has to be made again, in a command of its own. The refusal of a
build says so.

`adb` is recognised as a command on the line, inside what a shell is told to run
(`bash -c "adb …"`), and behind a function or variable the same command defines
(`a() { adb -s emulator-5554 "$@"; }; a install app.apk`, `A="adb -s …"; $A install …`).
In any other quoted text, such as a message or a search pattern, it is a mention and
needs no lease.

### What counts as a write in a worktree

An `Edit`, `Write` or `NotebookEdit` of a file in it; a Gradle or Xcode build run there;
and a git command that changes the checkout or its branch: `commit`,
`checkout`, `switch`, `rebase`, `merge`, `reset`, `stash`, `pull`, `push`,
`cherry-pick`, `add`, `rm`, `mv`, `restore`, `clean`, `apply`, `am`, `revert`,
`worktree remove` and `worktree move`, with or without `-C <dir>`, `-c
<key=value>` or `--<option>` before the verb, also inside quotes or backticks
(`bash -c 'git pull'`, ``x=`git stash` ``). `push` counts because it
publishes the branch the holder may be rebasing or committing on. Everything
else is a read: `status`, `log`, `diff`, `show`, `fetch`, `merge-base`,
`ls-remote`, `worktree list`. So are `tag` and `branch`, which change refs every
worktree shares rather than this one's checkout (git refuses to force-move or
delete a branch checked out anywhere), and a `fetch` into a checked-out branch,
which git refuses too.

A Bash command is in the worktree it names by path, absolute or from the home
folder (`~/…`, `$HOME/…`, `${HOME}/…`, `"$HOME"/…`, `"${HOME}"/…`), or else
the one it is run in. A sub-agent's shell stays where its session started, so
its commands usually name the worktree (`cd ~/<root>/<worktree> && git commit
…`).

### Scripts that drive an emulator

A command that runs a shell or Python script (`bash rep.sh`, `python3
drive.py`) often names neither adb nor the emulator, so the hook reads the
script, and the shell scripts it runs or sources. When it changes a device
through adb or one of `devices.tool_patterns`, the emulator is leased as if the
command had driven it. Which emulator is, in this order: the one among the
script's arguments; the one the script sets a variable to or passes to `adb
-s`; the one the command does; the one the script falls back on
(`${1:-emulator-5554}`). When that gives several, or none, nothing is leased.

The lease remembers the script. While it runs, the service keeps the lease
fresh (it looks every `builds.watch_seconds`), so a long run does not lose its
emulator halfway, and a sub-agent that ends its turn with the script still
running keeps the emulator until the script is done.

Not seen: a script in another language, one that finds its emulator at run
time, and one started by a program other than the shell. `panopticon atc
emulators` then calls the emulator free. Put its serial on the command line.

### Xcode builds and simulators

A build run through `xcodebuild` takes a build slot and leases its worktree as
a Gradle build does, and the two share the one limit and the one line. What
counts is a setting (`builds.xcode.build_patterns`): by default `xcodebuild`,
`tuist build|test|cache`, `swift build|test|run` and `fastlane <lane>`,
however they are launched (`xcrun`, `arch`, `bundle exec`, `mise exec --`,
`tuist xcodebuild`, a shell script that runs one). An invocation that only
asks or fetches is not a build (`builds.xcode.skip_patterns`: `-version`,
`-find` (which `xcrun` runs for every tool it looks up), `-list`, `-showBuildSettings`, `-resolvePackageDependencies`, `fastlane
match`, …), nor is an `xcodebuild` whose only action is `clean`.

A running build is a process whose program matches
`builds.xcode.process_pattern` (`xcodebuild`, `swift-build`); the tools above
all end in one. Its worktree is the one its working folder is in (read once,
with `lsof`), since the command line does not say. Several such processes in one
folder are one build. Until that process shows up, the command that starts it
(`tuist test`, a script matching `builds.xcode.build_patterns`) keeps the slot
for as long as it runs; a build started with a tool (`builds.tool_patterns`)
has no such command, and keeps it for `builds.grant_pending_seconds`. A build
started from the Xcode app is not seen: it runs no such process.

Xcode's build output is measured with the other folders of the ledger and
cleaned up when it is left unused; see [Continuous clean-up](#continuous-clean-up).

A build can also be started by a tool that is not the shell, such as one an
MCP server offers; the hook never sees a command for it. Name such tools in
`builds.tool_patterns` and add them to the hook's matcher (see
[Setting it up](#setting-it-up)): a call to one then takes a build slot, waits
in the same line and is refused in a worktree that is already building, as a
build command is. Its worktree is the one a path in the tool's input names,
or else the one the session is in. Once it runs it is counted like any other
build, by its process.

A simulator is leased by its identifier, in capitals as `simctl` prints it. A
command drives one when it runs a `simctl` verb that changes it (`boot`,
`shutdown`, `erase`, `install`, `uninstall`, `launch`, `terminate`, `openurl`,
`push`, `privacy`, `location`, `spawn`, `io … recordVideo`, …), runs tests
through `xcodebuild` (`test`, `test-without-building`), or matches
`devices.tool_patterns` and names it. Everything else only looks (`list`,
`bootstatus`, `get_app_container`, `listapps`, `io … screenshot`), and looking
at a simulator a session holds keeps its lease alive. Building *for* a
simulator (`xcodebuild build -destination …id=…`) does not drive it.

A driving command that names no identifier (`booted`, `all`, a device name, a
test with no `id=` in its destination) lands on whatever is booted, which
`devices.simulator_list` lists. With one simulator booted that is the one
leased; with several the command is refused and told to name one; with none
there is nothing to protect. `panopticon atc emulators` lists the booted
simulators with the emulators.

The limit on emulators, the idle shut-down, the roster and memory restarts
know only emulators. ATC never starts a simulator, and stops one only under
[pressure](#pressure), when `pressure.simulators` is on and nobody is using it.
With no Xcode on the machine none of this runs: no command matches, no process
matches, and the listing does not answer.

### Sub-agents

By default a session and every sub-agent it starts are one holder, so two
sub-agents of one session can drive the same emulator or build in the same
worktree at once, and share one place in a line. With `agents.separate` on,
each sub-agent holds leases and places in line of its own (Claude Code names
the sub-agent in the hook's input):

- Two sub-agents of one session exclude each other exactly as two sessions do.
- A session and its own sub-agents still share. A sub-agent may work in what
  its session holds, or use a place reserved for it, and the session may take
  back what a sub-agent holds. The lease moves to whoever used it last, logged
  as `passed`.
- When a sub-agent finishes, what it held passes to its session (`handed-back`),
  except an emulator [its script](#scripts-that-drive-an-emulator) is still driving,
  so the next sub-agent can carry on in the same worktree. The lease keeps the
  time of its last write, so it lapses 30 minutes after the sub-agent's last
  write there, as it would have for the sub-agent. A sub-agent that
  stops with a `wait` running has paused, not finished, and keeps what it holds.
- The stop hook holds only the one that queued: a sub-agent is kept from
  finishing while it has a place in line and nothing to wake it, and its
  session is not held for it.

This needs the stop hook registered for `SubagentStop` (see
[Setting it up](#setting-it-up)). A session that read its hooks before that was
registered never reports a sub-agent finishing, so a sub-agent that has left
what it holds unused for `agents.idle_seconds` (and has no build running there)
gives way to another sub-agent of its session. To other sessions the lease
stands for its usual length.

A session never loses work to ATC: it only ever refuses a call before it runs.
And ATC fails open. If the hook itself hits an error, it logs an `error` event
and lets the call through. The one exception is a build ATC runs out of time to
judge (the process list does not answer, or its state stays locked past
`builds.hook_deadline_seconds`): that build is refused and told to retry,
logged as `deny-build` for `atc`, because letting it through is how a busy
machine gets busier.

What counts as a build is decided from the command text: a `gradlew` or
`gradle` invocation in command position (not inside a quoted string or a
heredoc, and not a query: `--status`, `--stop`, `--version`, `-v` or `help`
as its first argument), directly or through a wrapper (`timeout`, `nohup`,
`env`, `bash`, …), or inside a shell script the command runs, up to three
scripts deep. A shell script is a name ending in `.sh`, or a path to a file
that starts with a shell's `#!` line (the Python original looked only inside
`.sh` files, so a script kept without the extension ran its build past the
limit). A script whose Gradle invocations are all queries is not a build, and
nor is a script a shell only reads (`sh -n`). A build started by a script counts as running in the worktree
the script changes into (its first `cd` that names one), wherever the script
is kept: that worktree is leased, and the build's slot is held there until
the build ends. The Python original recorded it under the first worktree the
command named, which could be the script's own folder.

A Gradle task that installs or tests on devices (`install…`, `uninstall…`,
`connected…AndroidTest`, `connectedCheck`) runs on every attached device unless
the command names one, so with more than one attached it is refused until it
carries `ANDROID_SERIAL=<serial>`. Only a task of a Gradle invocation counts:
a mention in a message or a search pattern does not, nor does `installDist`
and its like, which install a program on this machine. The Python original
matched the command's text and refused both.

## Setting it up

1. Tell ATC where worktrees live and which modules are heavy, in
   `~/.claude/atc/atc.json` (see [Settings](#settings)). Without it, only
   `~/.claude/worktrees/*` is watched.
2. Add the hooks to `~/.claude/settings.json`:

   ```json
   {
     "hooks": {
       "PreToolUse": [
         {"matcher": "Edit|Write|NotebookEdit|Bash",
          "hooks": [{"type": "command", "command": "/path/to/panopticon atc hook", "timeout": 30}]}
       ],
       "Stop": [
         {"hooks": [{"type": "command", "command": "/path/to/panopticon atc stop-hook", "timeout": 30}]}
       ],
       "SubagentStop": [
         {"hooks": [{"type": "command", "command": "/path/to/panopticon atc stop-hook", "timeout": 30}]}
       ]
     }
   }
   ```

   To gate builds started by other tools (see `builds.tool_patterns`), add
   their names to the matcher, which is a regular expression:
   `"Edit|Write|NotebookEdit|Bash|mcp__server__build_tool"`.

   The Stop hook stops a session that is in a line from ending its turn and
   being forgotten there: if its turn has come it is told to use it, and
   otherwise to leave a `wait` running (so it is woken) or give up its place.
   The `SubagentStop` entry does the same for a sub-agent and is only acted on
   with `agents.separate` on (see [Sub-agents](#sub-agents)).

   Claude Code runs a command whose hook has not answered by its `timeout`,
   so a short one lets builds past the limit when the machine is overloaded.
   Keep it well above `builds.hook_deadline_seconds`.
3. Start the services: `panopticon atc service install`
   (see [The services](#the-services)).

Sessions are told how to behave by the hook's own messages; nothing needs to go
in `CLAUDE.md`.

## Commands

```
panopticon atc [status]                    the board: builds, leases and queues
panopticon atc emulators                   which emulators are free, and which roster ones are down
panopticon atc wait <ticket>               block until the ticket's turn comes (exit 0) or it has left the line (exit 1)
panopticon atc leave <ticket>              give up a place in line
panopticon atc release <key>               give up a worktree or emulator
panopticon atc seed <key> <session-name>   record a lease for a live session
panopticon atc limit [N]                   show or set the build limit (1 or more)
panopticon atc builds [HOURS]              how long builds have taken, and how often a slot stood empty
panopticon atc emulator-memory             each emulator's host memory and uptime
panopticon atc recycle <serial> [--auto]   restart an emulator to free its memory
panopticon atc recycle-sweep               measure emulators; restart one that is due and free
panopticon atc disk                        free disk space, and whether builds are held back
panopticon atc pressure                    what each pressure probe reads now, and what has been stopped for it
panopticon atc cleanup [--apply]           show what the disk clean-up would remove; --apply removes it
panopticon atc merged                      merged pull requests' worktrees waiting to be removed
panopticon atc merged-sweep                remove those that nothing uses any more
panopticon atc reclaim                     one pass of the continuous clean-up (see Continuous clean-up)
panopticon atc ledger                      measure the ledger's folders now, if a measurement is due
panopticon atc serve                       run the tuner, recycler, disk and pressure monitors, merged clean-up and reclaim
panopticon atc service [install|uninstall] the launchd job that keeps 'serve' running; bare: its status
panopticon atc dashboard [--port N]        the web dashboard, on 127.0.0.1
panopticon atc hook | stop-hook            called by Claude Code, with the tool call on stdin
```

`release` takes a lease away from whoever holds it. Use it on your own
session's leases, or with the holder's agreement.

## Settings

`~/.claude/atc/atc.json` (or the file `$ATC_CONFIG` names). Everything is
optional; a missing file means the defaults. A key that is not a setting is an
error, not ignored. While the settings cannot be used the hook lets every call
through and the services do not start; the event log says so once
(`settings-error`).

```json
{
  "workspaces": {"roots": ["~/src/worktrees", "~/.claude/worktrees/*"]},
  "builds":     {"limit": 4, "heavy_modules": ["core", "app"]},
  "devices":    {"run_directory": "device-runs",
                 "tool_patterns": ["\\bua2[\"']?\\s+(?:-d|--device)\\b"]},
  "disk":       {"critical_gb": 20}
}
```

| Key | Default | |
|---|---|---|
| `workspaces.roots` | `["~/.claude/worktrees/*"]` | Folders whose children are worktrees. A trailing `/*` means one level further down (one folder per repository). |
| `workspaces.lease_seconds` | 1800 | How long a worktree or emulator stays held after its holder's last activity. |
| `queues.ttl_seconds` | 1200 | A place in line lapses if its session neither retries nor has a `wait` running for this long. A place dropped for this, or because its session is no longer running, is logged as `queue-dropped` with the reason. |
| `queues.offer_seconds` | 600 | How long a freed worktree or build slot is kept for the session first in line. |
| `builds.limit` | 4 | Concurrent builds. `panopticon atc limit N`, the tuner and [pressure](#pressure) change the limit in force (`config.json`); this is only its starting value. |
| `builds.command_pattern` | `^(gradlew\|gradle\|build\w*\.sh)$` | Basenames that are a build command. |
| `builds.tool_patterns` | `[]` | Regular expressions for the names of tools, other than the shell, whose call starts a build; each must match the whole name. The hook's matcher has to include them. |
| `builds.xcode.build_patterns` | `xcodebuild`, `tuist build\|test\|cache`, `swift build\|test\|run`, `fastlane <lane>` | Regular expressions for invocations that are an Xcode build, matched from the start of `<command> <arguments>` once a launcher is taken off. `[]` turns Xcode builds off. See [Xcode builds and simulators](#xcode-builds-and-simulators). |
| `builds.xcode.skip_patterns` | questions and fetches | Invocations matching a build pattern that are not builds. |
| `builds.xcode.process_pattern` | `^(?:xcodebuild\|swift-build)$` | The program name of a running Xcode build. `""`: none is looked for. |
| `builds.lane_slots` | 1 | Slots kept for module builds. |
| `builds.grant_pending_seconds`, `builds.grant_gap_seconds` | 60, 30 | How long a build let through holds its slot before its process shows up, and after its process has gone. One command can run several builds in a row (a script that builds a tool, then the app); without the gap the slot was offered to the next in line between two of them, and that session was then refused. A session starting its own next build does not wait the gap out. An Xcode build whose command is still running keeps its slot past the first time: preparing the build (generating a project, fetching packages) can take minutes. A folder holds one slot, however many builds are let through in it, and a session's next build there takes over the one its last build left. |
| `builds.watch_seconds` | 10 | How often the service looks for builds that have ended, to record how long each ran, and for the ones running, so that a short build's slot is freed soon after it; and for scripts that drive an emulator. See [Build times](#build-times). 0 for never. |
| `builds.hook_deadline_seconds` | 20 | A build the hook cannot judge within this long is refused and told to retry. Keep it under the hook's `timeout` in `settings.json`. 0 for no deadline. |
| `builds.heavy_modules` | `[]` | Modules whose tasks do not qualify for the module-build slot. |
| `devices.run_directory` | — | A folder under a root holding one sub-folder per emulator serial; working in `…/<run_directory>/emulator-5554` counts as using that emulator. |
| `devices.tool_patterns` | `[]` | Regular expressions for commands, other than `adb` and `simctl`, that drive the emulator or simulator they name. |
| `devices.simulator_list` | `["xcrun", "simctl", "list", "devices", "booted"]` | The command that lists the booted simulators. Point it at a particular Xcode's `simctl` when `xcrun` does not find one. `[]`: none are listed. |
| `devices.parked_lease_seconds` | 300 | Lease length for an emulator whose holder is waiting for a build slot with a build that does not name it. |
| `devices.claim_seconds`, `bump_places`, `max_misses` | 120, 2, 3 | The emulator line: time to take a turn, places lost for missing it, misses allowed. |
| `devices.idle_boost_seconds`, `boost_max_overtakes` | 600, 2 | When a build waiting with an idle emulator moves up the build line, and how often any one build can be overtaken. |
| `devices.roster` | `[]` | The emulators the machine is meant to have running: `{"serial": "emulator-5556", "command": ["~/…/emulator", "-avd", "<name>", "-port", "5556"]}` each. The service starts one that is gone with its command, which must bring it up on that serial's port. See [The roster](#the-roster). |
| `devices.max_emulators` | 0 | How many emulators the machine runs at once, whoever started them; 0 for no limit. Over it, the free one unused longest is shut down, and the roster starts none. See [The limit on emulators](#the-limit-on-emulators). |
| `devices.idle_seconds` | 0 | An emulator nobody has held or used for this long is shut down, to give its memory back; 0 for never. One on the roster comes back when it is wanted. See [Idle emulators](#idle-emulators). |
| `devices.roster_grace_seconds` | 120 | How long a roster emulator may be gone before the service starts it, so that someone restarting it by hand is not raced. |
| `recycle.footprint_mb`, `uptime_seconds` | 16384, 86400 | An emulator over either is due a restart. |
| `recycle.quiet_seconds` | 600 | A due emulator is restarted only once nobody has used or queued for it for this long. |
| `recycle.sweep_seconds` | 300 | How often the service measures emulators. |
| `tuner.window`, `idle_to_raise`, `max_limit` | 5, 30, 10 | Raise the limit by one after this many one-minute samples at the limit with builds waiting and mean CPU idle above this percentage, never past the maximum. |
| `disk.critical_gb` | 20 | Free space under which builds are held. 0 turns the check off. |
| `disk.check_seconds` | 60 | How often the service checks, to warn. (The hook checks on every build regardless.) |
| `disk.cleanup` | `panopticon worktrees --gc --progress` | The clean-up's steps; each has a `name`, a `preview` command and an `apply` command. |
| `disk.cleanup_merged` | true | Remove the worktree of a pull request that has merged once nothing uses it. See [Merged worktrees](#merged-worktrees). |
| `disk.trace_removal` | false | Delete a finished worktree's folder in ATC, recording what each directory listing gave, before git is asked to remove the worktree. A diagnostic for removals git abandons; see [Merged worktrees](#merged-worktrees). |
| `disk.merged_seconds` | 300 | How often the service tries the merged worktrees still waiting. |
| `disk.reclaim` | see [Continuous clean-up](#continuous-clean-up) | What the service removes by itself because it can be made again: `seconds`, `tiers`, `build_output`, `build_cache`, `subagents`, `run_files`, `run_file_days`, `caches`, `cache_seconds`. |
| `disk.sample_seconds` | 300 | How often free space is recorded for the rate. 0 turns it off. |
| `disk.warn_gb` | 0 | Free space under which you and the sessions are told, once. Nothing is held. 0 turns it off. |
| `disk.fall_gb`, `disk.fall_seconds` | 0, 3600 | The same when free space has fallen by more than this many GB within this long, going by the recorded samples. 0 GB turns it off. |
| `disk.ledger`, `disk.ledger_seconds` | Gradle, emulator, cache and Xcode build-output folders; a day | The folders measured for the ledger besides the worktree roots, and how often. 0 turns it off. |
| `dashboard.port` | 8765 | The web dashboard's port. |
| `agents.separate` | false | Give each sub-agent leases and places in line of its own. Turn it on only with the `SubagentStop` hook registered. See [Sub-agents](#sub-agents). |
| `agents.idle_seconds` | 300 | A sub-agent that has left what it holds unused this long gives way to another sub-agent of its session. |
| `pressure.probes` | `[]` | What is measured, and the levels that are a warning or critical. With none, pressure is not watched. See [Pressure](#pressure). |
| `pressure.seconds` | 60 | How often the probes are run. At most one thing is stopped each time. |
| `pressure.emulators` | true | Under pressure, shut down an emulator nobody holds or waits for, after the shed commands. |
| `pressure.simulators` | false | Under pressure, shut down a booted simulator nobody holds, waits for or has used lately, after the emulators. Needs `devices.simulator_list`. |
| `pressure.announce_seconds` | 0 | How long a warning must have lasted before the other sessions are told of it. Critical is told at once. |
| `pressure.shed` | `[]` | Commands that stop idle things of your own (build daemons), tried in order, before the emulators. |
| `pressure.limit_drop`, `limit_seconds` | 1, 600 | How far the build limit may be lowered when nothing idle is left, and the least time between two steps down. 0 for never. |
| `pressure.calm_seconds` | 1800 | How long every probe must have been normal before the build limit is put back and the roster and the tuner carry on. |
| `announce` | `[]` | A command that tells the other sessions something; the message is added as its last argument. Run when pressure starts (see `pressure.announce_seconds`), gets worse and ends, and for the disk warnings. Empty: nobody is told. |
| `plugins` | `[]` | Programs that tell the hook about tools it does not know. See [Plugins](#plugins). |

`$ATC_DIR` moves the state folder (default `~/.claude/atc`).

## Plugins

ATC knows worktrees, builds and `adb`. A tool of your own that starts emulators,
or drives several at once, or should be limited in some way ATC has no rule
for, is taught to it with a plugin: a program outside this one that the hook
asks about the commands you choose. Nothing about any such tool is built in.

```json
{"plugins": [{"name": "sim",
              "match": "\\bsimtool\\s+(setup|start)\\b",
              "command": ["python3", "~/.claude/atc/plugins/sim/plugin.py"],
              "timeout_seconds": 10}]}
```

| Key | Meaning |
|---|---|
| `name` | What the plugin is called in refusals and in the event log. |
| `match` | A regular expression. The plugin is started only for a Bash command that matches, or that runs a script whose text matches, so other commands cost nothing. |
| `command` | The program and its arguments. A leading `~/` is the home folder. The request is added as the last argument. |
| `timeout_seconds` | How long the hook waits. Default 10. |

The request is one JSON object:

| Key | Value |
|---|---|
| `version` | 1 |
| `plugin` | The plugin's `name`. |
| `session` | The Claude Code session id. |
| `command` | The command, with heredoc bodies removed. |
| `script` | The text of the scripts the command runs, two levels deep; empty when it runs none. |
| `cwd` | The session's working directory. |
| `state_dir` | ATC's state folder. |
| `atc` | How a session runs ATC (`panopticon atc`), for use in messages. |

The plugin prints one JSON object. Every key is optional; `{}` means the command
is none of its business.

| Key | Effect |
|---|---|
| `deny` | The command is refused and the session is told this text. Logged as a `deny` event on `plugin:<name>`. Nothing is leased. |
| `resources` | What the command uses: emulator serials (`emulator-5554`) and paths inside worktrees. Each goes through the same leases and lines as if the command had named it: it is taken for the session, or the command is refused and given a ticket when another session holds it. |
| `what` | What the command does to those resources, for the refusal another session sees ("running a simulation"). |
| `notes` | Told to the session alongside an allowed command. |

Every matching plugin is asked, in the order listed; the first refusal ends it.
A plugin that cannot be run, runs out of time or prints something else is
logged as a `plugin-error` event and ignored, as is a resource that is neither
a serial nor in a worktree: plugins fail open like the rest of the hook.

A plugin runs before the board is locked, so it may be slow without holding up
other sessions, and it must not write ATC's state files. It decides from what
it can read itself. It cannot hold a resource for longer than the usual lease,
and it sees Bash commands only.

## Disk space

A build that runs out of disk fails in ways that look like anything but that,
and many worktrees each with a build folder fill a disk quickly.

- **Notice.** Two warnings can come before any of this, both off unless set:
  free space under `disk.warn_gb` (`disk-low`, a `DISK low` line; `disk-low-ok`
  when it is back over), and free space that has fallen by more than
  `disk.fall_gb` within `disk.fall_seconds` (`disk-falling`, a `DISK falling`
  line). Each is said once, as a desktop notification and to the other
  sessions through `announce`, and holds nothing. A disk that cannot be read
  is not taken for a low one.
- **Warning.** When free space on the home volume drops under
  `disk.critical_gb`, the service logs `disk-critical`, prints a `DISK critical`
  line and sends one desktop notification. The ATC tab and the dashboard show
  `BUILDS HELD`.
- **Hold.** From then on the hook refuses every new build (builds already
  running are left alone). The session is told why, told not to delete
  anything itself, and told to tell you. Such a build is refused, not queued:
  there is no telling when space will return.
- **Clean-up.** `panopticon atc cleanup` prints what the clean-up would remove
  and removes nothing. `panopticon atc cleanup --apply` runs it. **ATC never
  starts this clean-up on its own**: what it deletes is your decision. (What
  ATC does remove by itself is listed under [Merged worktrees](#merged-worktrees)
  and [Continuous clean-up](#continuous-clean-up): finished work and things
  that can be made again.) While a
  clean-up runs, builds stay held even if space has already returned, so a
  build does not start in a worktree that is being removed. A session
  refused then is told to wait, and a preview started meanwhile exits at once
  instead of scanning every worktree beside it.
- **Progress.** A clean-up prints each line of each step as it comes. How far
  it has got (how long it has run, the step, and that step's last line) is in
  `panopticon atc disk`, on the ATC tab and on the dashboard, so any session
  can see it. The
  default step scans every worktree before it removes one, and reports that
  too (`scanned 250 of 1200 worktrees`).
- **Release.** Builds start again when the clean-up has finished and free
  space is back over the threshold. If the clean-up did not free enough, it
  says so and exits 1, and the hold stays. Freeing space any other way lifts
  the hold too: the hook measures the disk itself on every build.

The default clean-up is `panopticon worktrees --gc --apply --progress`, which removes
worktrees whose work is merged, dead or dangling
([wtstatus](../wtstatus/README.md)). Add steps for whatever else is large on
your machine (Gradle caches, emulator snapshots) in `disk.cleanup`.

### Merged worktrees

Waiting for the disk to run short means one long clean-up with every build
held. So the worktree of a pull request that has merged is removed as it
goes, without being asked (`disk.cleanup_merged`; set it to `false` to turn
this off). It is the one thing ATC deletes on its own.

- **The signal.** When `watch` sees one of your pull requests merge, it tells
  ATC the worktree that has that branch checked out (`Env.NoteMerged`), with
  the pull request's last commit. That only puts the worktree in line
  (`merged.json`, event `merged`); nothing is removed then. `watch` reports
  only where ATC is in use on the machine. A merge that `panopticon poll`
  records (cron) is not reported: its worktree is left for the full clean-up.
- **The sweep.** Every `disk.merged_seconds` the service tries each worktree
  in line (`Env.MergedSweep`; by hand, `panopticon atc merged-sweep`). One is
  removed, with its local branch, only when all of this holds:
  - no session holds it or waits for it, and no build runs in it (the board);
  - it is still on the merged branch;
  - [wtstatus](../wtstatus/README.md) calls it `merged`: no process has its
    working directory inside, no git or Claude Code activity in the last two
    hours, no uncommitted or untracked file, and no commit that the pull
    request did not have.

  `git worktree remove` is run without `--force`, so git refuses too if a
  file changed in between.
- **Waiting.** A worktree that fails a check stays in line and is tried again
  at the next sweep, so one in use goes once its session is done with it. The
  first reason is logged (`cleanup-merged-waiting`) and printed; `panopticon
  atc merged`, the ATC tab and the dashboard show the current one. A worktree
  with unsaved work waits until you deal with it.
- **Forgetting.** A worktree that has been moved to another branch, or is
  already gone, is dropped from the line untouched (`cleanup-merged-dropped`).
- **A removal git abandons.** `git worktree remove` can fail partway
  ("Directory not empty", seen on about half of the worktrees that hold
  build output) after it
  has already dropped the worktree, leaving a plain folder git can no longer
  be asked to remove. The removal code shared with the full clean-up then
  deletes the rest of the folder and the branch itself (see
  [wtstatus](../wtstatus/README.md#cleanup)); it never does so for a worktree
  git still has, or for a folder that has become a checkout again. Before
  deleting, it looks for files written since git started, and the `CLEANUP
  removed` line in the service log names them (`written during the removal:
  …`) or says there were none, and then names the directory git stopped at
  (or `the top folder`) and what it still holds: a file that something else
  wrote while git was deleting is one way a directory is left not empty. If the
  folder cannot be deleted either, it stays in line marked `partial`
  (`cleanup-merged-partial`) and is tried again at the next sweep.
- **Removal** is logged as `cleanup-merged` and printed as `CLEANUP removed`.
  The sweep does nothing while the full clean-up runs.

With `disk.trace_removal` on, ATC makes git's own checks (nothing uncommitted,
not locked, no submodule), deletes the folder itself the way git does (one
open listing per directory, each entry deleted before the next is asked for),
and only then has git remove the worktree. The `CLEANUP removed` line then
starts `traced removal:` and says either that every listing ended with nothing
left, or which directory's listing ended early, after how many entries and
with how many left. A listing that ends early is read again, so the folder
goes either way. A worktree git would refuse is not traced and is left to git.

The board is read just before each removal, but a session that takes the
worktree in the seconds the removal takes is not stopped by it.

### Continuous clean-up

Most of a full disk is things that can be made again. The service removes
them as they go stale, every `disk.reclaim.seconds` (15 minutes), so the hold
above is a last resort. `panopticon atc reclaim` runs one pass by hand;
`disk.reclaim.seconds: 0` turns all of it off, and each part has its own
switch. Nothing here deletes work.

| What | Goes when | Setting |
|---|---|---|
| Build output in a checkout (`build`, `.gradle` folders) | The checkout has been idle for the tier's days, no session holds or waits for it, no build or other process runs in it. Only folders git ignores; a folder with a tracked file in it is not one. A folder that is not a git checkout is never touched. | `build_output` (the folder names; empty: off) |
| Build-cache entries | Not used for the tier's days. Gradle's lock and bookkeeping files stay. | `build_cache` (the folder; `""`: off) |
| A subagent's worktree (`agent-*`) | Nobody holds or waits for it, nothing has touched it for two hours, nothing is uncommitted, and it has no commit that another branch or a remote does not also have. Removed with its branch, by the same code as merged worktrees. | `subagents` (the name pattern; `""`: off) |
| Run files (`*.apk` under the run directory) | Older than `run_file_days` (2), unless the device its run belongs to is held. Before that, identical copies are replaced by copy-on-write clones (`cp -c`), which take no room of their own. | `run_files` (the name pattern; `""`: off) |
| Caches of unused tool versions | Checked once a day (`cache_seconds`). A folder goes when nothing in it has changed for the rule's `idle_days`, it is not among the `keep_newest` newest, and, for Gradle, no worktree's wrapper asks for that version and no daemon of that version has run in that time. | `caches` (the rules; empty: off) |
| Xcode's build output (the folders in `~/Library/Developer/Xcode/DerivedData`) | One of the `caches` rules: a project's folder, or a cache the builds share, goes when nothing in it has changed for 7 days. One that a build is still writing to is never that idle, so only what is left behind goes. | `caches` |

**Tiers.** Build output and build-cache entries go sooner the less space is
free. `disk.reclaim.tiers` is a list of `{below_gb, idle_days}`; the tier with
the lowest `below_gb` that free space is under applies. The defaults: under
400 GB free, idle 7 days; under 200 GB, 3 days; under 100 GB, 1 day. With
more free than every tier, neither is touched.

**How idle is judged.** By the holder's last move on the board, git's own
files for the checkout (index, HEAD, reflog), and the build folders at its
top. A checkout is gone through once and then left until one of those
changes, so a sweep does not walk every worktree every time; a sweep takes at
most 8 checkouts and 15 subagent worktrees and leaves the rest to the next.

Each removal is logged (`reclaim-build-output`, `reclaim-build-cache`,
`cleanup-subagent`, `reclaim-run-files`, `reclaim-run-files-shared`,
`reclaim-cache`) and printed by the service as a `RECLAIM` or `CLEANUP` line.

The same pass forgets the lease of a worktree whose folder is gone
(`lease-forgotten`), however it was removed, so the board lists only worktrees
that exist. A lease that is held or has a line is left, and so is a lapsed one
whose folder stands: it records when the worktree was last used.
The sweep does nothing while the full clean-up runs. What it remembers
between passes is in `reclaim.json`.

### Where the space goes

- **Rate.** The disk monitor records free space and the number of running
  builds every `disk.sample_seconds` (5 minutes) in `disk-samples.jsonl`.
  `panopticon atc disk`, the ATC tab and the dashboard say how fast free space
  has been falling over the last three hours and, at that rate, when builds
  would be held. A rise of more than 5 GB between two samples is taken for a
  clean-up, and the rate is measured from after it.
- **Ledger.** Every `disk.ledger_seconds` (a day), while no build is running,
  or with builds running once it is an eighth of that (three hours) past due,
  the service measures the worktree roots and the folders in
  `disk.ledger` with `du` at background priority, and appends the sizes to
  `disk-ledger.jsonl`. `panopticon atc disk`, the tab and the dashboard list
  the latest sizes with the change since the measurement before, which is
  what says where the space went.

## The services

`panopticon atc serve` runs these loops in one process:

| Loop | Every | Does |
|---|---|---|
| Tuner | minute | Samples builds, queue length and CPU idle into `tune.log`; raises the build limit by one when the machine has spent a full window at the limit with builds waiting and CPU to spare. Up only, and not under [pressure](#pressure). |
| Recycler | `recycle.sweep_seconds` | Measures each emulator's host memory and uptime; restarts one that is due and that nobody is using or waiting for, and notes the others so their holders are told. |
| Scripts | `builds.watch_seconds` | Keeps the lease on an emulator fresh while the script it was taken for runs. See [Scripts that drive an emulator](#scripts-that-drive-an-emulator). |
| Builds | `builds.watch_seconds` | Logs how long each build ran once it has ended. See [Build times](#build-times). |
| Roster | 30 s | Starts a roster emulator that has been gone for the grace. Only runs when `devices.roster` is set. See [The roster](#the-roster). |
| Emulators | 30 s | Shuts down the free emulator unused longest when more are running than `devices.max_emulators`, and one unused for `devices.idle_seconds`. Only runs when either is set. See [The limit on emulators](#the-limit-on-emulators) and [Idle emulators](#idle-emulators). |
| Pressure | `pressure.seconds` | Runs the probes; while one is over its level, stops one idle thing; puts the build limit back once it has been calm. Only runs when `pressure.probes` is set. See [Pressure](#pressure). |
| Disk monitor | `disk.check_seconds` | Warns once when free space goes under the threshold, and once when it recovers. Records free space for the rate. |
| Merged clean-up | `disk.merged_seconds` | Removes the worktrees of merged pull requests that nothing uses any more. See [Merged worktrees](#merged-worktrees). |
| Reclaim | `disk.reclaim.seconds` | Removes stale build output, build-cache entries, finished subagent worktrees, old run files and caches of unused tool versions. See [Continuous clean-up](#continuous-clean-up). |
| Ledger | half an hour | Measures folder sizes when a measurement is due and no build is running. See [Where the space goes](#where-the-space-goes). |

One failed pass is printed (`TUNER error`, `BUILDS error`, `SCRIPTS error`, `RECYCLER error`, `ROSTER error`, `EMULATORS error`, `PRESSURE error`, `DISK error`,
`CLEANUP error`, `RECLAIM error`, `LEDGER error`) and
does not stop the loop. `panopticon atc service install` writes a launchd job
(`~/Library/LaunchAgents/com.panopticon.atc.plist`) that starts `serve` at
login and restarts it if it dies, with output in `~/.claude/atc/serve.log`.
The hook works without the services; you only lose tuning, build times, automatic emulator
restarts, the roster, the limit on emulators, the response to pressure, the disk warning (the disk hold itself is in the hook), the
removal of merged worktrees, which then wait in line, and the continuous
clean-up.

### The roster

Leases and queues only help when there is an emulator to lease. `devices.roster`
names the emulators the machine should always have, each with the command that
starts it; ATC knows nothing else about them, so any kind of emulator can be
on it. Every 30 seconds the service looks at each one:

- Listed by adb as ready: nothing to do.
- Gone for less than `devices.roster_grace_seconds`, being restarted by the
  recycler, or listed by adb but not ready (someone is booting it): left alone.
- Gone for the grace: started with its command, output in
  `~/.claude/atc/roster-<serial>.log`. One boot at a time. It counts as up once
  it reports that it has booted.
- Not booted within `recycle.restart_seconds`, or the command could not be run:
  a failure, tried again after that long, doubling with each failure in a row
  up to an hour.
- Its AVD (the `-avd` name in the command) is already running on another
  serial: not started, since a second start of the same AVD fails. It is
  started once the other one is gone.
- The machine is under [pressure](#pressure), or was until less than
  `pressure.calm_seconds` ago: not started.
- Shut down for going unused ([Idle emulators](#idle-emulators)): not started
  until it is wanted.

The roster only starts emulators. It never stops one, and it does not stop
other emulators from being started beside it (the limit and the idle time
below do). A
roster emulator that is down is
listed by `panopticon atc emulators`, the ATC tab and the web dashboard with
where it stands, and a session whose command names it is told that ATC is
bringing it back. The events are `roster-starting`, `roster-started` and
`roster-failed`. A change to the roster takes effect when the service is
restarted.

### The limit on emulators

Each running emulator costs host memory whether or not anyone is using it.
`devices.max_emulators` is how many the machine runs at once, counting every
emulator adb lists, on the roster or not, and any being restarted or booted.

- When more are running, the service shuts down one a sweep (`adb emu kill`)
  until the machine is back at the limit: the one nobody holds, nobody is in
  line for, and nobody has used for the longest. An emulator never leased has
  been unused since it came up, and one whose holder released it since the
  release. The event is `retired`.
- An emulator a build in the build line is for (named by its command, or
  queued for by its session) counts as one someone is in line for. Its
  holder's lease lapses while the session waits, so other sessions may take
  it, but no sweep shuts it down or restarts it.
- An emulator in use is never shut down, and nor is one that has been up or
  untouched for less than `recycle.quiet_seconds`, so one just started has
  time to be taken. With none to spare the machine stays over the limit until
  one falls free.
- An emulator shut down for [pressure](#pressure) is shut down by the same
  rule, whether or not a limit is set.
- At the limit the roster starts nothing. An emulator started outside the
  roster so takes the place of the roster emulator that was unused longest,
  which is listed as down for that reason and comes back once a place is free.

Its data (apps, sign-in) is kept; what was running in it is not.

### Idle emulators

An emulator that nobody uses still holds its memory. With `devices.idle_seconds`
set, the service shuts down one a sweep that nobody holds, nobody is in line
for and nobody has used for that long, whether or not a limit is set and
whether or not it is on the roster. It is chosen by the rule the limit uses,
so one in use is never shut down. The event is `retired-idle`. With a roster,
the last running emulator that is free is left up however long it goes unused:
the roster would only start another in its place.

A roster emulator shut down this way is not started again after the grace. It
is listed as down for that reason, and comes back when it is wanted:

- **A command names it.** The hook lets the command through with a note that
  ATC is starting it, and the roster starts it at its next sweep.
- **No running emulator is free.** Every one is held or has a line, and none
  is booting: the roster starts the first one it shut down, after the grace,
  so that a session looking for an emulator finds one. Under
  [pressure](#pressure) that waits until emulators may be started again.

Both are logged as `roster-woken`, with which it was. An emulator that is not
on the roster stays down, as with the limit. Its data is kept.

### Build times

Every `builds.watch_seconds` the service notes the builds running. When one
has gone it logs `build-finished`: the worktree, how long the build ran, the
mean number of builds running while it did (`with`), and the start of its
command line (`tasks`), and for an Xcode build its program (`tool`); with
both kinds finished the report also splits the times by what built. The start comes from the process's own elapsed time,
so a build already running when the service starts is timed in full. The end
is when the build was last seen, so a time is short by up to one interval,
and a build that starts and ends between two looks is not recorded. A look
the machine is too busy to answer is skipped.

`panopticon atc builds [HOURS]` sums up the last hours (24 by default):

```
builds finished in the last 24h: 41 (1.7 an hour), 5h12m of building in all
  average 7m36s, median 5m02s, 9 in 10 under 18m40s
  longest 31m05s: /work/alpha :app:assembleDebug
  by how many builds ran at once:
    1 at once: 6 build(s), average 3m10s, median 2m45s
    3 at once: 35 build(s), average 8m22s, median 6m10s
slots, from the tuner's 1440 samples (one a minute):
  builds were waiting in 900; a slot was not building in 140 of those (16%)
  CPU idle averaged 4% with every slot building (760 samples)
  CPU idle averaged 38% with fewer (680 samples)
```

The second half is read from `tune.log`, which holds a day at most. A slot
that is not building while builds wait is one being handed over: offered to
the session first in line, which has yet to start its build, or held for
`builds.grant_gap_seconds` after a build ended. Each CPU figure is a
five-second reading taken once a minute.

### Pressure

A machine short of memory slows every session on it, and what frees memory
soonest is whatever is running with nobody using it. `pressure.probes` names
what to measure; with none set, none of this runs. ATC does not know what a
probe measures: each is a command that prints a number, and the levels at
which that number is a warning or critical.

```json
{"pressure": {
   "probes": [
     {"name": "memory", "command": ["sysctl", "-n", "kern.memorystatus_vm_pressure_level"],
      "warning": 2, "critical": 4},
     {"name": "swap", "command": ["sysctl", "-n", "vm.swapusage"],
      "pattern": "used = ([0-9.]+)M", "rise": 4096, "rise_seconds": 600}],
   "shed": [{"name": "idle build daemons", "command": ["~/.claude/atc/stop-idle-daemons"]}]},
 "announce": ["~/bin/tell-sessions"]}
```

| Probe key | Meaning |
|---|---|
| `name` | What the probe is called in messages and in the event log. |
| `command` | The program and its arguments. A leading `~/` is the home folder. |
| `pattern` | A regular expression whose first group is the number in what the command prints. Without it the output must be the number alone. |
| `warning`, `critical` | The number at or over which the probe is at that level. |
| `rise`, `rise_seconds` | A warning when the number has grown by more than `rise` within `rise_seconds`. |
| `timeout_seconds` | How long the command may take. Default 10. |

Every `pressure.seconds` the service runs the probes. While one is over a
level it takes one step, the first of these that has something to do, and
measures again before the next:

1. **The shed commands** (`pressure.shed`), in the order listed. Each is a
   program of yours that stops idle things of one kind, which ATC knows
   nothing about: for instance one that asks the build tool for its daemons
   and stops those it lists as idle. It prints one line for each thing it
   stopped, and nothing when there was nothing idle. Each has a `name`, a
   `command`, a `timeout_seconds` (60) and an `again_seconds` (600), the least
   time between two runs of it. One that prints nothing, fails (it cannot be
   run, or exits non-zero), or ran too recently gives way to the next step.
   They come first: an idle daemon costs nothing to lose, and an emulator
   takes minutes to bring back.
2. **An idle emulator** (`pressure.emulators`). The one nobody holds, nobody is
   in line for and nobody has used for the longest is shut down (`adb emu
   kill`), by the rule [the limit on emulators](#the-limit-on-emulators) uses:
   never one in use, and never one up or untouched for less than
   `recycle.quiet_seconds`.
   A roster emulator shut down this way stays down until it is wanted, as one
   shut down for [going unused](#idle-emulators) does: started again all
   together once it was calm, they brought the pressure back.
3. **An idle simulator** (`pressure.simulators`, off unless set). The booted
   one unused for the longest is shut down (`simctl shutdown`). It is never one
   a session holds or is in line for, and never one booted, driven, released or
   tested on within `recycle.quiet_seconds`. A lease does not show every use:
   tests started by a script take none. So a simulator also counts as used
   while a build that names it runs (an Xcode build that names none counts for
   all of them), and as in use while any process outside it names it. Use that
   leaves no such trace, such as a person clicking in its window, is not seen.
   Whoever wants it next boots it again.
4. **The build limit**, lowered by one. Builds already running carry on; fewer
   start. It goes at most `pressure.limit_drop` under where it was, one step
   every `pressure.limit_seconds`, never under 1, and not at all once you
   have set the limit by hand in the meantime.

When no step has anything to do, the service says so once (a `PRESSURE` line
and a desktop notification) and does nothing more. **ATC never stops a
running build, or an emulator or simulator it can see in use**: that is your
decision.

- **A probe that does not answer** (it cannot be run, runs out of time, or
  prints no number) is not acted on. The probes that did answer still count.
  While one is silent the pressure is not called over either.
- **Recovery.** When every probe reads normal again the service says so. The
  build limit stays lowered, the tuner raises nothing and the roster starts
  nothing until that has lasted `pressure.calm_seconds`; then the limit is
  put back where it was (unless you set it by hand since) and the roster
  brings its emulators back. An emulator that is not on the roster stays
  down. Pressure that returns within the calm period starts it again.
- **Telling people.** The start, a step up from warning to critical and the
  recovery are told to the other sessions with the `announce` command, if
  one is set; the start and a step up also as a desktop notification.
  `pressure.announce_seconds` holds back the announcement of a warning until
  it has lasted that long, so that one over in a minute interrupts nobody;
  its end is then not announced either. Critical is announced at once, and
  the steps above, the log and the notification never wait.

The events are `pressure` (a change of level, with the probe and its
reading), `pressure-shed` (each thing stopped), `limit` (each step down, and
the putting back), `pressure-nothing-idle`, `pressure-ok` (the recovery),
`pressure-probe-error` and `pressure-shed-error`, and `announce-error` for an
`announce` command that could not be run or exited non-zero. The service prints `PRESSURE` and
`LIMIT` lines for the same. `panopticon atc pressure` runs the probes now and
prints what each reads and where the monitor stands; it stops nothing. What
the monitor remembers between passes is in `pressure.json`.

The web dashboard shows the same: a **Machine pressure** tile with the level,
a notice above the board while the machine is under pressure, and a section
with each probe's reading at the service's last pass against its warning and
critical levels, and what was stopped or lowered for pressure lately. The
dashboard runs no probe itself; when the service has not run them for ten
passes it says nobody is watching.

## Seeing the board

- `panopticon atc status`, in a terminal.
- The **ATC tab** in `panopticon watch` (`3` or `a`): see
  [the TUI README](../tui/README.md#atc-tab).
- `panopticon atc dashboard`: a web page on `http://127.0.0.1:8765/`.
  Nothing else depends on it. `panopticon watch` starts one when it starts,
  unless one is already running, and `o` on the ATC tab opens it in the
  browser. It is started detached, so it outlives `watch`, and logs to
  `dashboard.out`. A running dashboard records its process and port in
  `dashboard.json`; that is how `watch` finds it, also when the configured
  port was taken and it moved to the next.

The tab and the page show the same things: the board (builds and their lines,
worktrees, emulators, free disk and the `BUILDS HELD` notice with the
clean-up's progress, merged worktrees waiting to be removed) and what the logs
say happened lately (recent events with a filter, how long sessions waited in
line per kind of resource, the tuner, each emulator's restarts and memory).
The page draws the histories as charts; the tab gives each a line or two,
and for the tuner its decisions, not its samples. On the page an emulator's
restarts and its memory over time are under its row in the emulators table:
select the row to open it. Rows stay open across refreshes and reloads. The
module build lane is in the builds section, and merged worktrees waiting to
be removed are in the worktrees section.

`status` works the board out under ATC's lock, as the hook does, and saves
nothing. The tab and the page only read, and the tab does it in two reads:

- `Env.Snapshot` is the board. The tab takes one every three seconds while
  it is shown, and `watch`'s job dispatcher takes one on every collect, to
  decide whether a PR's worktree is free before starting a job session in it
  ([jobs.md](../core/jobs.md)). It takes ATC's lock, works out the queues as
  a writer would, and saves and logs nothing. Every session's hook waits on
  that lock, so the slow parts (`ps`, `adb`) are read before it is taken, and
  nothing that reads a log belongs in it.
- `Env.History` is the logs (`events.jsonl`, `tune.log`,
  `dashboard-samples.jsonl`), for the tab's lower sections. It reads a few
  megabytes, so the tab asks for it only when it opens, every 30 seconds
  after, and on `r`. It takes no lock and writes and logs nothing. Its figures come from
  the functions behind the page's charts (`dashboard_history.go`), so the two
  views cannot disagree. What only the tab needs is worked out beside them
  (`history.go`): which events are routine noise (`acquire`, `queued`,
  `lane-build`, and the `deny-build` logged for every build refused while the
  disk is short), and why the limit was held, which the event log does not
  record: the tuner's rule (`tuneRule`, the one `serve` runs) is replayed over `tune.log`.

The dashboard takes no lock either, and keeps a history file of its own: it
is the only thing that records emulator memory over time, so with no
dashboard running the tab has restarts to show but no memory trend, and says
so.

## State files

In `~/.claude/atc/` (`$ATC_DIR`). JSON, written whole through a temp file and a
rename, under an exclusive `flock` on `lock`.

| File | Holds |
|---|---|
| `leases.json` | worktree or emulator → holding session, its name, last activity, the worktree's path, the script driving the emulator and when it was last seen |
| `queues.json` | resource → the sessions in line, in order, with tickets and offers |
| `build-grants.json` | builds let through that still hold a slot: not yet shown by `ps`, running, or only just ended |
| `module-builds.json` | builds running in the module-build slot |
| `builds-running.json` | the builds seen running at the service's last look, each with when it started |
| `xcode-folders.json` | the folder each running Xcode build works in, read once per build |
| `config.json` | the build limit in force |
| `emulator-health.json` | each emulator's last measured memory and uptime, its restart state, when its lease was last released, and whether it was shut down for going unused |
| `roster.json` | where each roster emulator stood at the last sweep; `roster-<serial>.log` is the output of its start command |
| `disk.json`, `cleanup.json` | the disk monitor's last state, and which warnings it has given; the running clean-up's PID and progress |
| `simulators.json` | when each simulator was last seen used other than through its lease: by a build, or until it was released (`any`: by a build that names none) |
| `pressure.json` | the pressure monitor's level and since when, what it has stopped and lowered, when each shed command last ran, each probe's reading at the last pass, a rising probe's recent readings |
| `dashboard.json` | the running web dashboard's process and port |
| `dashboard.out` | the output of a dashboard that `panopticon watch` started |
| `merged.json` | merged pull requests' worktrees waiting to be removed, each with why it is still waiting |
| `reclaim.json` | what the continuous clean-up has already gone through: checkouts trimmed, subagent worktrees kept, run files hashed, the last cache check |
| `disk-samples.jsonl` | free space and running builds, one line every five minutes |
| `disk-ledger.jsonl` | folder sizes, one line per measurement |
| `events.jsonl` | one line per decision (`deny`, `queued`, `granted-from-queue`, `release`, `limit`, `recycled`, `build-finished`, `disk-critical`, `cleanup-merged`, `pressure`, `pressure-shed`, `error`, …) |
| `tune.log` | the tuner's samples |
| `dashboard-samples.jsonl` | the web dashboard's own history (free slots, emulator states and memory, one line every 30 s, kept for 24 h); written only while the dashboard runs, read by the ATC tab too |
| `atc.json` | the settings |
| `settings-error` | the last trouble with the settings that was logged, so it is logged once |

Which sessions are alive comes from Claude Code's own `~/.claude/sessions/`.

## How it was ported, and how it is tested

ATC began as a Python script. This package is a port, and behaves as that
script did, file formats included, so the two can be swapped without clearing
state. The port was checked two ways against the original, using a binary
built with `-tags atcsim`:

- **Simulation.** `world_sim.go` replaces the machine (clock, process table,
  `adb`, random tickets) with one a harness controls. The harness drives the
  original and the port through the same seeded sequence of hook calls,
  commands and changes in the world, and compares every state file, event and
  printed message after every step.
- **Corpus.** `classify_sim.go` adds `panopticon atc classify`, which says how
  the hook reads each of a list of commands (build? which worktree? which
  emulator?). The harness feeds it every Bash command found in recent Claude
  Code transcripts and compares the answers with the original's.

Neither file is compiled into a normal build. Everything reaches the machine
through the `World` interface (`world.go`), which is also how the unit tests
(`atc_test.go`) run against a fake machine with a clock that only moves when
told.

One known oddity is kept from the original: a session that
`~/.claude/sessions/` does not list is dropped from a line as soon as it joins,
which surfaces as an `error` event, and its call is let through.

## Files

```
env.go           Settings (atc.json) and their defaults; Env: settings + machine + paths
world.go         World: the seam to the clock, processes, signals, disk
shell.go         reading a shell command: heredocs, quoting, command position, wrappers, scripts
detect.go        what a command is: a build (and which kind), a git write, an emulator drive; running builds
xcode.go         Xcode builds and simulators: which commands build, the running builds, which commands drive a simulator
state.go         the state files, the event log, the lock
board.go         Board: leases and queues loaded under the lock; who holds what; the lines and their rules
messages.go      what a session is told
hook.go          the PreToolUse and Stop hooks
owner.go         who holds a lease or a place in line: a session, or one of its sub-agents
plugin.go        plugins: programs the hook asks about commands it does not know
recycle.go       emulator memory, restart, sweep
roster.go        the roster: emulators the service keeps running
retire.go        the limit on emulators: shutting down the one unused longest (and which one that is)
pressure.go      pressure: the probes, the steps taken while one is over its level, the putting back
disk.go          the disk hold, the monitor's check and its warnings, the clean-up
merged.go        merged pull requests' worktrees: the line, the sweep, the git remover
reclaim.go       the continuous clean-up: build output, build cache, subagent worktrees, run files, tool caches
disk_trend.go    free-space samples and the rate; the ledger of folder sizes
driver.go        scripts that drive an emulator: which one, and keeping its lease while they run
simulator.go     shutting down an idle simulator under pressure, and what counts as using one
serve.go         the services: tuner (and its rule, tuneRule), recycler loop, roster loop, pressure loop, disk monitor, merged clean-up, reclaim, ledger
service.go       the launchd job
snapshot.go      the read-only board for the TUI and the dispatcher
history.go       the read-only history for the TUI: events, waits, build-limit decisions, emulators
dashboard*.go    the web dashboard: server, board views, histories (shared with history.go); dashboard/index.html is the page, dashboard/favicon.svg its logo and tab icon
cli.go           panopticon atc …
world_sim.go     (atcsim) the simulated machine
classify_sim.go  (atcsim) the classify command
```
