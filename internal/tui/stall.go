package tui

import (
	"strings"

	"panopticon/internal/core"
)

// The stalled-PR indicator on SELF rows. Kept in this one file so it stays apart from
// the rest of the row's status glyphs: what counts as stalled, and what the badge and
// the reasons line say, is core's (core.StallBadge / core.StallDetail).

// stallLegend is the help overlay's legend line for the indicator.
const stallLegend = "stall   ⌛ stalled <idle> = green, approved, still unmergeable and quiet ≥1h; " +
	"the row's amber line says who must do what, and whether an agent can act ('panopticon stalled' lists them)"

// stallBadge is the suffix a SELF row's status cluster gets for a stalled PR: two
// spaces and core.StallBadge, or "" when the PR isn't stalled or has no verdict.
func stallBadge(stalls map[int]core.StallVerdict, n int) string {
	v, ok := stalls[n]
	if b := core.StallBadge(v, ok); b != "" {
		return "  " + b
	}
	return ""
}

// selfStallLine is a stalled SELF PR's reasons line, amber and indented under the Title
// column like the worktree line, truncated to the panel width. ok is false when the PR
// isn't stalled: the row then has no such line.
func selfStallLine(a *core.App, stalls map[int]core.StallVerdict, n, indent, innerW int) (string, bool) {
	v, ok := stalls[n]
	text := core.StallDetail(v, ok)
	if text == "" {
		return "", false
	}
	avail := innerW - indent
	if avail < 4 {
		avail = 4
	}
	return strings.Repeat(" ", indent) + sgr(a.Color, "33", core.Trunc(core.Asciiize(text), avail)), true
}

// stallTransient is the status-line note for a gather's stall work: why the verdicts or
// the ticket upkeep failed, or what the upkeep changed. "" when there is nothing to say.
func stallTransient(run core.StallRun) string {
	switch {
	case run.SyncErr != nil:
		return "stall tickets: " + core.Asciiize(run.SyncErr.Error())
	case run.WriteErr != nil:
		return "stalled.json: " + core.Asciiize(run.WriteErr.Error())
	case run.ReadErr != nil:
		return "stalled.json: " + core.Asciiize(run.ReadErr.Error())
	case run.BlockersErr != nil:
		return "stall blockers: " + core.Asciiize(run.BlockersErr.Error())
	case run.Report != nil && run.Report.Changed():
		return "stall tickets: " + run.Report.Summary()
	}
	return ""
}
