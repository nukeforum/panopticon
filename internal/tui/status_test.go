package tui

import (
	"strings"
	"testing"

	"panopticon/internal/core"
)

// statusModel is a watch model whose cached render model is Derive'd from prs, so the
// rows carry the facts core.RowStatuses reads.
func statusModel(t *testing.T, prs ...core.PRFact) Model {
	t.Helper()
	a := begApp(t)
	a.BaseBranch, a.AutoFix, a.AutoQueue, a.AutoReview = "main", "confirm", true, true
	m := NewModel(a, 0, 600)
	m.width = 140
	m.cached = core.Derive(core.Facts{GeneratedAt: "2026-12-18T12:00:00Z", PRs: prs}, core.PriorState{}, nil)
	return m
}

func statusPR(n int, title, rd, ms string) core.PRFact {
	return core.PRFact{Number: n, AuthoredByMe: true, Title: title, URL: "https://gh/x", Base: "main",
		RD: rd, MS: ms, NodeID: "N", HeadOid: "h"}
}

// bodyRow returns the plain text of the frame body line containing title.
func bodyRow(t *testing.T, m Model, title string) string {
	t.Helper()
	_, body, _ := m.buildFrame()
	for _, ln := range body {
		if plain := escRe.ReplaceAllString(ln, ""); strings.Contains(plain, title) {
			return plain
		}
	}
	t.Fatalf("row for %q not found", title)
	return ""
}

// TestSelfRowShowsQueuedUnderAutoQueue: an approved, clean PR reads "✅ 🚂" (queued)
// while auto-queue is on, and "✅ 🟢  👉 queue it" when it is off — never the bare
// "approved + clean" pair either way.
func TestSelfRowShowsQueuedUnderAutoQueue(t *testing.T) {
	m := statusModel(t, statusPR(41, "Ready one", "APPROVED", "CLEAN"))
	row := bodyRow(t, m, "Ready one")
	if !strings.Contains(row, "✅ 🚂") || strings.Contains(row, "🟢") || strings.Contains(row, "👉") {
		t.Errorf("auto-queue on: want ✅ 🚂 and no 🟢/👉, got %q", row)
	}

	m.app.AutoQueue = false
	row = bodyRow(t, m, "Ready one")
	if !strings.Contains(row, "✅ 🟢  "+core.NextQueue) || strings.Contains(row, "🚂") {
		t.Errorf("auto-queue off: want ✅ 🟢 + %q, got %q", core.NextQueue, row)
	}
}

// TestSelfRowJobTagOutranksNext: a DIRTY PR shows the pending rebase while it has no
// job, the job's own tag once it has one, and the yours tag with autofix off.
func TestSelfRowJobTagOutranksNext(t *testing.T) {
	m := statusModel(t, statusPR(42, "Dirty one", "", "DIRTY"))
	if row := bodyRow(t, m, "Dirty one"); !strings.Contains(row, "💥  ⏳ rebase pending") {
		t.Errorf("no job, autofix on: want the pending rebase, got %q", row)
	}
	m.jobs.Put(core.Job{Number: 42, Kind: "rebase", State: core.JobRunning})
	row := bodyRow(t, m, "Dirty one")
	if !strings.Contains(row, "🔧 rebasing") || strings.Contains(row, "⏳") {
		t.Errorf("with a job: want only its tag, got %q", row)
	}
	m.jobs = &core.JobStore{Jobs: map[string]core.Job{}}
	m.app.AutoFix = "off"
	if row := bodyRow(t, m, "Dirty one"); !strings.Contains(row, "💥  👉 rebase") {
		t.Errorf("autofix off: want the yours tag, got %q", row)
	}
}

// TestCommitsRowShowsPendingReReview: an expanded 🔁 row whose re-review waits for a
// slot shows ⏳ after its title; turning auto-review off removes it.
func TestCommitsRowShowsPendingReReview(t *testing.T) {
	mine, theirs := "2026-12-18T10:00:00Z", "2026-12-18T11:00:00Z"
	m := statusModel(t, core.PRFact{Number: 77, Title: "Their change", URL: "https://gh/77", MyLastActivityAt: &mine, LastCommitAt: &theirs})
	m.expanded, m.rowCursor = secCommits, 0
	if row := bodyRow(t, m, "Their change"); !strings.Contains(row, "⏳ re-review pending") {
		t.Errorf("want a pending re-review, got %q", row)
	}
	m.app.AutoReview = false
	if row := bodyRow(t, m, "Their change"); strings.Contains(row, "⏳") {
		t.Errorf("auto-review off: no pending tag, got %q", row)
	}
}

// TestMuxPRLineUsesRowStatus: the PR line above a job's emulator shows the same merge
// slot as the Tracker row.
func TestMuxPRLineUsesRowStatus(t *testing.T) {
	m := statusModel(t, statusPR(43, "Queued one", "APPROVED", "CLEAN"))
	got := escRe.ReplaceAllString(m.muxPRLine(&muxSession{num: 43}, 100)[0], "")
	if !strings.Contains(got, "✅ 🚂") {
		t.Errorf("mux PR line = %q, want ✅ 🚂", got)
	}
}

// TestStatusTagsFitBudget: rows carrying the widest next-step tags do not overflow.
func TestStatusTagsFitBudget(t *testing.T) {
	m := statusModel(t,
		statusPR(44, "Feedback one", "CHANGES_REQUESTED", "BLOCKED"),
		statusPR(45, "Dropped one", "APPROVED", "CLEAN"))
	m.width = 80
	m.app.Color = true
	m.queue.Attempts["45"] = core.QueueAttempt{HeadOid: "h", At: "2026-12-18T11:00:00Z"}
	_, body, _ := m.buildFrame()
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range body {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
	if row := bodyRow(t, m, "Dropped one"); !strings.Contains(row, core.NextDropped) {
		t.Errorf("want %q, got %q", core.NextDropped, row)
	}
	if row := bodyRow(t, m, "Feedback one"); !strings.Contains(row, "⏳ feedback job pending") {
		t.Errorf("want a pending feedback job, got %q", row)
	}
}
