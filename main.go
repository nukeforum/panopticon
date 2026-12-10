// Command panopticon is a GitHub PR watcher with a Bubble Tea TUI (`watch`), a
// one-shot stdout mode (`poll`), a baseline `start`, and cron `stop`. Data is
// gathered each tick natively from `gh` (SELF via `gh pr list` + batched
// `gh api graphql`, OTHERS via `gh search prs` + one batched `gh api graphql`); the CLI derives the
// tables/flags/notifications and persists state. There is no model in the loop.
//
// It began as a port of panopticon.sh and keeps its subcommands, interval/repo
// resolution, state/config schema, derive/notify logic, rendering and cron
// behavior — with the TUI reimplemented on Bubble Tea/Lipgloss so the framework
// handles winsize/resize/synchronized output (the Warp fix).
package main

import "panopticon/cli"

func main() { cli.Main() }
