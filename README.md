# Panopticon

A single-binary GitHub PR watcher with a full-screen terminal dashboard.

On each tick Panopticon asks `gh` about your PRs, works out what changed since
the last tick, and sends one desktop notification per change. One screen tells
you which of your own PRs need a rebase, are failing CI, or have review feedback
waiting on you, and which PRs you reviewed have since gotten new commits.

It can also act on what it finds. It can start an interactive `claude` session
per PR to rebase it, triage a failing build, address review feedback, move a
stalled PR along, or re-review someone else's PR, and you watch and steer each session from the
dashboard. It can also ask for reviews in Slack, hand each merged PR to a
ticketing plugin that updates its ticket, and add approved PRs to the merge
queue.

The watch ticks don't run a model. They are plain `gh` calls, so they cost
nothing and finish fast. A model runs only for a job you can see.

## Requirements

- Go 1.26+ to build
- [`gh`](https://cli.github.com/), authenticated
- Optional:
  - `claude` (Claude Code), for remediation, re-review and beg sessions
  - the `worktree` CLI, so job sessions start in the PR's worktree
  - [Rex](#rex), to host job sessions as Rex tabs
  - `terminal-notifier`, for clickable notifications

## Build & install

```bash
cd panopticon
go build -o panopticon .
ln -sf "$PWD/panopticon" ~/bin/panopticon   # any directory on your PATH

# optional: the standalone worktree classifier
go build -o ~/bin/worktree-status ./cmd/worktree-status
```

## Quick start

```bash
cd /path/to/your/repo     # or pass --repo owner/name from anywhere
panopticon start          # pin the repo, write config.json, record a baseline
panopticon watch          # live dashboard; q or Ctrl-C to quit
```

In `watch`, the bottom line of every screen lists the keys that work there,
for the row or panel you are on. `?` opens the full help: every key, what each
tab, job, setting and panel does, and the glyph legend. `panopticon --help`
lists the same keys. They all come from one key table, described in
[internal/tui](internal/tui/README.md#keys-one-table-the-tip-line-and-help).

For hands-off logging instead of the dashboard, `start` prints a crontab line
that runs `panopticon poll`. Use cron *or* `watch`, not both. Only one
panopticon writer runs at a time (`hold` and `unhold` excepted: they work
alongside a running `watch`).

## Commands

```
panopticon start [interval] [--repo owner/name] [--clone path] [--debug]
panopticon watch [--ticks N | --once] [--interval SECONDS] [--repo owner/name] [--debug]
panopticon poll  [--repo owner/name] [--debug]
panopticon stop
panopticon jobs
panopticon cancel <n>
panopticon stalled [--json]
panopticon hold <pr>... | unhold <pr>... | holds
panopticon worktrees [--repo PATH]... [--state STATE]... [--json] [--no-gh]
panopticon worktrees --gc [--gc-states merged,dead,dangling] [--apply] [--progress]
panopticon atc [status | emulators | disk | cleanup [--apply] | serve | ...]
```

| Command | Does |
|---|---|
| `start` | Pins the repo, writes `config.json`, records a baseline (no notifications), and prints the cron line. |
| `watch` | Runs the live dashboard. Only `watch` starts sessions or queues merges. |
| `poll` | Gathers once, prints markdown tables to stdout, and notifies. For cron. |
| `stop` | Removes the cron entry. |
| `jobs` / `cancel <n>` | Lists remediation jobs, or cancels one (through a running `watch` if there is one). |
| `hold <pr>...` / `unhold <pr>...` / `holds` | Holds PRs (no jobs, no merge-queue adds), clears those holds, or lists them. Works with or without a running `watch`, which applies a change before its next dispatch. |
| `stalled` | Lists your stalled PRs and why, from the last gather. Read-only. `--json` for scripts. |
| `worktrees` | Sorts every git worktree into a state and cleans up the finished ones. |
| `atc` | Air traffic control for the Claude Code sessions on this machine. `panopticon atc help` lists its commands. |

The full reference, including repo resolution, locking and the
corrupt-file rules, is in [internal/core/README.md](internal/core/README.md#commands).

## What it does

| Feature | In short | Docs |
|---|---|---|
| Dashboard | Your PRs with review, merge, CI, stale and draft state; replies waiting on you; new commits on PRs you reviewed | [internal/tui](internal/tui/README.md) |
| Notifications | One per change, sent through Rex, `terminal-notifier` or `osascript` | [internal/core](internal/core/README.md#notifications) |
| Remediation jobs | `claude` sessions that rebase, triage CI (checking the playbook file's known false alarms first), address feedback, or resolve a stalled PR (following that file, and claiming its stall ticket) on your PRs. They push only when you say so, unless `PANOPTICON_AUTOFIX=auto`; a stalled job may correct your PR's description without asking. A job goes once its PR is merged or closed | [internal/core/jobs.md](internal/core/jobs.md) |
| Re-review | A `claude` review session when a PR you reviewed gets a new commit | [internal/core/jobs.md](internal/core/jobs.md#re-review-of-others-prs-kindreview) |
| Review-beg | Flag PRs and Panopticon drafts a daily Slack review request. Nothing posts until you accept it | [internal/core/beg.md](internal/core/beg.md) |
| Tickets on merge | Reports each merged PR to a ticketing provider, compiled in or side-loaded, and shows its items in the `J` panel. This repo ships none | [ticketing](ticketing/README.md) |
| Merge queue | Adds approved, clean PRs that target the base branch to the merge queue | [internal/core/mergequeue.md](internal/core/mergequeue.md) |
| Stalled PRs | Marks your PRs that are green and approved but still not merging after an hour of quiet, with the reasons (threads waiting, a change request, a review bot behind the head, behind base, stacked …). Red CI, conflicts and the merge queue never count. With the stall-tickets setting on (off by default), keeps one agentbus ticket per stalled PR, as agentbus's prstall did | [internal/core/stalled.md](internal/core/stalled.md) |
| Worktree status | Sorts worktrees into dangling, in-use, wip, merged, dead or parked, and removes the finished ones | [internal/wtstatus](internal/wtstatus/README.md) |
| ATC | Keeps concurrent Claude Code sessions out of each other's way: one session per worktree and per emulator, a limit on concurrent Gradle builds, emulator recycling, removal of merged PRs' worktrees, and a hold on builds when the disk is nearly full. [Plugins](#plugins) teach it about your own tools | [internal/atc](internal/atc/README.md) |

You can pause the automated parts. Press `h` on a PR to hold it, which
stops jobs and merge-queue adds for that PR. From a shell, or from another
agent, `panopticon hold <pr>...` does the same, `panopticon unhold <pr>...`
clears it and `panopticon holds` lists the held PRs; a running `watch` picks
the change up within a second, and always before it next starts a job or
queues a merge. Drafts are held automatically.
Re-review, the merge queue and remediation (`autofix off`) can each be
turned off in the settings screen (`s` in `watch`), and the stall tickets
turned on there.

### Rex

When `watch` runs in a [Rex](internal/tui/README.md#hosting-job-sessions-in-rex)
pane, each job session opens as its own Rex tab instead of in the built-in
Jobs tab, and notifications go through Rex.

## Plugins

Panopticon has two plugin points. Both keep knowledge of a particular tool or
ticketing system out of this repository.

| Plugin | Extends | Written as | Reference |
|---|---|---|---|
| Ticketing provider | What happens to a merged PR's ticket, and the `J` panel | A Go `ticketing.Provider`, compiled in or side-loaded as its own program | [ticketing/README.md](ticketing/README.md) |
| ATC plugin | Which Bash commands ATC refuses, and what they lease | Any program that reads a JSON request and prints a JSON answer | [internal/atc/README.md § Plugins](internal/atc/README.md#plugins) |

### Writing a ticketing provider

1. Implement `ticketing.Provider` from package `panopticon/ticketing`. Only
   `Work` may be slow. Everything else is called from the UI thread.
2. Keep your state in `Env.StateDir`. `Record` must save before it returns,
   because `poll` records without running `Work`. `pluginkit` has
   `AtomicWrite` and helpers for running headless `claude` sessions. Start
   them with `RunSessionRetry(ctx, pluginkit.ClaudeStartWait, …)`: Claude
   Code's npm autoupdate takes `claude` away for several seconds while it
   reinstalls, and the session waits for it to come back instead of failing.
3. Ship it in one of two ways:
   - **Side-loaded:** a `main` that calls `os.Exit(ticketing.Main(p))`. Its
     `go.mod` needs `require panopticon v0.0.0` and
     `replace panopticon => <path to this repo>`.
   - **Compiled in:** call `ticketing.Register` from an `init`, and build a
     `main` that imports your package and calls `cli.Main()`.
4. Point `config.json` at it:

   ```json
   {"ticketing": {"provider": "exec", "exec": ["~/tools/merged-log/merged-log"]}}
   ```

   Or choose it with the settings screen's `tickets` row.

<details>
<summary>A complete side-loaded provider that lists merged PRs in the J panel</summary>

```go
// merged-log is a side-loaded ticketing provider that lists merged PRs.
package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"panopticon/pluginkit"
	"panopticon/ticketing"
)

type provider struct {
	mu   sync.Mutex
	path string
	prs  []ticketing.MergedPR
}

func (p *provider) Name() string  { return "merged-log" }
func (p *provider) Title() string { return "Merged log" }

func (p *provider) Open(env ticketing.Env) error {
	p.path = filepath.Join(env.StateDir, "merged-log.json")
	if b, err := os.ReadFile(p.path); err == nil {
		return json.Unmarshal(b, &p.prs)
	}
	return nil
}

func (p *provider) Close() error { return nil }

// Record must persist before it returns, and ignore PRs it already has.
func (p *provider) Record(prs []ticketing.MergedPR) (ticketing.Outcome, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[int]bool{}
	for _, pr := range p.prs {
		seen[pr.Number] = true
	}
	for _, pr := range prs {
		if !seen[pr.Number] {
			p.prs = append(p.prs, pr)
		}
	}
	b, err := json.Marshal(p.prs)
	if err != nil {
		return ticketing.Outcome{}, err
	}
	return ticketing.Outcome{}, pluginkit.AtomicWrite(p.path, b)
}

func (p *provider) Resume() (ticketing.Outcome, error) { return ticketing.Outcome{}, nil }

func (p *provider) Work(ctx context.Context, id string) (ticketing.Outcome, error) {
	return ticketing.Outcome{}, nil
}

func (p *provider) Act(id, key string) (ticketing.Outcome, error) { return ticketing.Outcome{}, nil }

func (p *provider) Items() ([]ticketing.Item, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var items []ticketing.Item
	for _, pr := range p.prs {
		n := strconv.Itoa(pr.Number)
		items = append(items, ticketing.Item{ID: n, PR: pr.Number, Label: "#" + n, State: "merged", Title: pr.Title})
	}
	return items, nil
}

func (p *provider) Settings() ([]ticketing.Setting, error)           { return nil, nil }
func (p *provider) Set(key, value string) (ticketing.Outcome, error) { return ticketing.Outcome{}, nil }

func main() { os.Exit(ticketing.Main(&provider{})) }
```

</details>

The full contract (`Outcome`, items and actions, settings, cancellation,
`Commander`) and the wire protocol are in [ticketing/README.md](ticketing/README.md).

### Writing an ATC plugin

ATC's `PreToolUse` hook starts the plugin for each Bash command that matches
its `match` pattern. The request is a JSON object passed as the plugin's last
argument. It includes `command`, `script`, `session`, `cwd` and `state_dir`.
The plugin prints one JSON object:

| Key | Effect |
|---|---|
| `deny` | Refuses the command and tells the session why. |
| `resources` | Emulator serials or worktree paths to lease, as if the command had named them. |
| `what` | What the command is doing, shown to other sessions it blocks. |
| `notes` | Passed to the session alongside an allowed command. |

`{}` means the command is none of the plugin's business. A plugin that fails,
times out or prints anything else is logged and ignored. Plugins must not
write ATC's state files.

Register the plugin in `~/.claude/atc/atc.json`:

```json
{"plugins": [{"name": "sim", "match": "\\bsimtool\\s+start\\b",
              "command": ["python3", "~/.claude/atc/plugins/sim/plugin.py"]}]}
```

This plugin refuses `simtool start` without a serial, and leases the emulator
when a serial is given:

```python
#!/usr/bin/env python3
"""ATC plugin: lease the emulator a `simtool start` names, refuse one that names none."""
import json, re, sys

req = json.loads(sys.argv[-1])            # the request is the last argument
m = re.search(r"--serial\s+(emulator-\d+)", req["command"])
if not m:
    print(json.dumps({"deny": "simtool start needs --serial emulator-NNNN"}))
else:
    print(json.dumps({"resources": [m.group(1)], "what": "running a simulation"}))
```

## Configuration

Settings live in `~/.panopticon/config.json`. Most of them can be changed in
the settings screen (`s` in `watch`), and every one can be overridden with a
`PANOPTICON_*` environment variable. At startup an environment variable wins
over `config.json`, which wins over the built-in default. The ones you're most
likely to want:

| Variable | Default | |
|---|---|---|
| `PANOPTICON_DIR` | `~/.panopticon` | State and config directory. Point it at a scratch dir to experiment. |
| `PANOPTICON_AUTOFIX` | `confirm` | `off` · `confirm` (sessions wait for your push) · `auto` (sessions push) |
| `PANOPTICON_CLONE` | — | Local clone: used for worktree paths and as the session cwd |
| `PANOPTICON_MAX_JOBS` | `2` | Concurrent job sessions (a job waiting for you without a live session doesn't count) |
| `PANOPTICON_NOTIFY` | `1` | `0` prints notifications instead of sending them |
| `PANOPTICON_STALL_TICKETS` | `0` | `1` keeps one agentbus ticket per stalled PR |

All fields and variables: [internal/core/README.md § Configuration](internal/core/README.md#configuration).

State files (`state.json`, `jobs.json`, `beg.json`, …) live in
`$PANOPTICON_DIR`. A file that is present but can't be parsed stops the run
rather than being silently reset. If a gather fails, the reason is in
`panopticon-last-error.txt`, or press `e` in `watch`.

## Development

```bash
go test ./...          # hermetic: fake gh, stubbed sessions, no network
go test -race ./...    # must be race-clean
go vet ./...
gofmt -l .             # should print nothing
```

| Path | What lives there |
|---|---|
| `main.go` | Calls `cli.Main` |
| `cli/` | Subcommand and flag parsing; wires `core` and `tui` together. Public, so another `main` can be panopticon with a provider compiled in |
| [`ticketing/`](ticketing/README.md) | The ticketing plugin point: the Provider contract, compiled-in registry, side-loading protocol |
| `pluginkit/` | Helpers panopticon shares with plugins: claude reply parsing, atomic writes, session runs that wait out a claude reinstall, session-error records |
| [`internal/core/`](internal/core/README.md) | Gather → derive → notify → persist, jobs, beg, tickets, merge queue. No TUI dependency. |
| [`internal/tui/`](internal/tui/README.md) | The Bubble Tea `watch` dashboard, the PTY job multiplexer, Rex hosting |
| [`internal/wtstatus/`](internal/wtstatus/README.md) | Worktree classification and cleanup |
| [`internal/wtcli/`](internal/wtcli/README.md) | The `worktrees` / `worktree-status` command line |
| [`internal/atc/`](internal/atc/README.md) | Air traffic control: the Claude Code hooks, the board, the services |
| `cmd/worktree-status/` | The standalone `worktree-status` binary |
| `panopticon.sh` | The original bash version, kept as a fallback (not on PATH) |

Panopticon began as a Go port of `panopticon.sh`, whose collector was a
headless `claude -p` session. The port collects with `gh` directly, runs the
dashboard on Bubble Tea, and keeps the bash version's `state.json` schema.
