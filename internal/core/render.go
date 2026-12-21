package core

import (
	"fmt"
	"strings"
)

// The legend's lines, shared by the poll key block and the watch help overlay.
const (
	keyReview = "review  ✅ approved · 🔴 changes requested · ✉️ waiting feedback · 👀 awaiting review"
	keyFlags  = "flags   🕒 stale (≥18h) · ❌ failing CI · 📝 draft · ✋ held (no auto-remediation; drafts auto-held)"
	keyMarks  = "marks   bright green = changed this cycle · 🔀 merged (dropped) · 🚪 closed/unmerged (dropped)"
)

// KeyBlock is the canonical five-line key block. The poll stdout render emits it
// verbatim (cron logs rely on it). poll shows GitHub's state only (it neither queues
// nor starts jobs), so it has no settings-aware glyphs; watch's legend is WatchKeyBlock.
const KeyBlock = "Key:\n" + keyReview + "\n" +
	"merge   🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown\n" +
	keyFlags + "\n" + keyMarks

// WatchKeyBlock is the glyph legend of the `watch` help overlay (see tui.helpPanel):
// KeyBlock's lines, with the settings-aware merge slot and next-step tags of
// RowStatuses and the inline job tags of JobGlyph.
const WatchKeyBlock = "Key:\n" + keyReview + "\n" +
	"merge   🚂 in the merge queue, or auto-queue is adding it (it waits while the PR has an active job) · 🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown\n" +
	keyFlags + "\n" +
	"next    (a PR with no job) ⏳ … pending = panopticon starts it once a job slot or the worktree frees · " +
	"👉 … = yours, panopticon won't: queue it · merge it (not on the base branch) · dropped from queue · enqueue failed · " +
	"rebase · fix CI · address feedback\n" +
	"job     🔧 rebasing · 🔬 triaging · 💬 addressing feedback · 🔎 re-reviewing · 📄 ready for you to review (or post) · " +
	"⏸ needs input · ⬆ pushing · ✅ pushed / posted / nothing to do · 🔄 retried (unrelated) · ⚠ failed · ✖ cancelled\n" +
	keyMarks

// Link wraps visible text in an OSC 8 hyperlink to url when hyperlinks are on.
// The escapes are zero-width so callers size the visible text first.
func (a *App) Link(url, visible string) string {
	if a.Hyperlinks {
		return "\x1b]8;;" + url + "\x1b\\" + visible + "\x1b]8;;\x1b\\"
	}
	return visible
}

// Green wraps an already-sized line in bright-green SGR when color is on.
func (a *App) Green(s string) string {
	if a.Color {
		return "\x1b[92m" + s + "\x1b[0m"
	}
	return s
}

// RenderStdout writes the non-TUI markdown-ish tables (with full URLs) for poll,
// honoring hyperlink/color gating.
func (a *App) RenderStdout(rm RenderModel) {
	var b strings.Builder

	if len(rm.MergedClosed) > 0 {
		b.WriteString("🔀 Merged/closed since last poll (dropped from tracking):\n")
		for _, mc := range rm.MergedClosed {
			b.WriteString(fmt.Sprintf("%s %s — %s\n", mc.Emoji, mc.Title, a.Link(mc.URL, mc.URL)))
		}
		b.WriteString("\n")
	}

	b.WriteString("| PR | Status |\n|---|---|\n")
	for _, r := range rm.Table1 {
		draft := ""
		if r.Draft {
			draft = "📝 "
		}
		flags := ""
		if len(r.Flags) > 0 {
			flags = " " + r.Flags
		}
		line := "| " + r.Title + " | " + draft + r.Review + " " + r.Merge + flags + " — " + a.Link(r.URL, r.URL) + " |"
		if r.Changed {
			line = a.Green(line)
		}
		b.WriteString(line + "\n")
	}

	b.WriteString(KeyBlock + "\n")

	b.WriteString("\n💬 Responses to your comments (your PRs):\n")
	b.WriteString("| PR |\n|---|\n")
	if len(rm.Responses) > 0 {
		for _, r := range rm.Responses {
			line := "| " + r.Title + " — " + a.Link(r.URL, r.URL) + " |"
			if r.New {
				line = a.Green(line)
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("(bright green = newly entered this list since the previous poll)\n")
	} else {
		b.WriteString("_(none)_\n")
	}

	b.WriteString("\n🔁 Your review may be addressed — new commits (others' PRs):\n")
	b.WriteString("| PR |\n|---|\n")
	if len(rm.Commits) > 0 {
		for _, r := range rm.Commits {
			line := "| " + r.Title + " — " + a.Link(r.URL, r.URL) + " |"
			if r.New {
				line = a.Green(line)
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("(bright green = newly entered this list since the previous poll)\n")
	} else {
		b.WriteString("_(none)_\n")
	}
	b.WriteString("\n")

	fmt.Fprint(a.Out, b.String())
}
