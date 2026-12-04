package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// reviewCached is a render model with one OTHERS PR due a re-review (#88), as Derive
// builds it: listed under 🔁 and in ReviewOthers.
func reviewCached() core.RenderModel {
	return core.RenderModel{
		Commits:      []core.ListRow{{Number: 88, Title: "Their change", URL: "https://github.com/acme/widgets/pull/88"}},
		ReviewOthers: []core.ReviewCandidate{{Number: 88, Branch: "their-feat", Base: "develop", LastCommitAt: "2026-10-01T11:00:00Z"}},
	}
}

// TestRexReviewJobFromCommitsRow: a due re-review dispatches a review job carrying the
// PR's branches; under Rex, p on its 🔁 row types the POST instruction (never a push) and
// x clears it.
func TestRexReviewJobFromCommitsRow(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m, f, _ := rexModel(t, a)
	m.app.AutoFix, m.app.MaxJobs = "confirm", 2
	m.cached = reviewCached()
	m.dispatchJobs()

	j, ok := m.jobs.Get(88)
	if !ok || j.Kind != "review" || j.Branch != "their-feat" || j.Base != "develop" || j.RexBlockID != "block:1" {
		t.Fatalf("review job not dispatched as expected: ok=%v %+v", ok, j)
	}

	m.expanded, m.secCursor, m.rowCursor = secCommits, secCommits, 0
	nm, _ := m.Update(key('p'))
	m = nm.(Model)
	sends := f.callsTo("send", "-b", "block:1")
	if len(sends) != 1 {
		t.Fatalf("p on the 🔁 row should send to the job's block, got %q", f.calls())
	}
	instr := sends[0][len(sends[0])-1]
	if !strings.Contains(instr, "post it to the PR") || strings.Contains(instr, "git push") {
		t.Errorf("a review job must be told to post, not push: %q", instr)
	}

	nm, _ = m.Update(key('x'))
	m = nm.(Model)
	if _, ok := m.jobs.Get(88); ok || len(f.callsTo("block", "close", "block:1")) != 1 {
		t.Errorf("x on the 🔁 row closes the block and clears the job: calls %q", f.calls())
	}
}

// TestMuxPushReviewJobPostsNotPushes: in the PTY mux a live row carries only its session,
// so p must look the job up to send a review job the post instruction.
func TestMuxPushReviewJobPostsNotPushes(t *testing.T) {
	marker := t.TempDir()
	stub := fmt.Sprintf(`while IFS= read -r line; do printf '%%s\n' "$line" >> %q/"$PANOPTICON_SESSION_ID"; done`, marker)
	a, _ := seedMuxApp(t, stub)
	a.AutoFix, a.MaxJobs = "confirm", 2
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.activeTab = tabJobs
	m.cached = reviewCached()
	(&m).dispatchJobs()
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	m.muxSel, m.muxFocused = 0, 0
	j, _ := m.jobs.Get(88)

	nm, _ := m.Update(key('p'))
	m = nm.(Model)
	mf := filepath.Join(marker, j.SessionID)
	waitUntil(t, "the instruction to reach the review job's PTY", func() bool {
		b, err := os.ReadFile(mf)
		return err == nil && strings.Contains(string(b), "post it to the PR")
	})
	if b, _ := os.ReadFile(mf); strings.Contains(string(b), "git push") {
		t.Errorf("a review job must never be told to push: %q", b)
	}
}

// TestCommitsPanelShowsReviewGlyph: the expanded 🔁 panel carries a PR's review-job glyph
// after its title, within the frame width; a row without a job gets none.
func TestCommitsPanelShowsReviewGlyph(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.cached = reviewCached()
	m.cached.Commits = append(m.cached.Commits, core.ListRow{Number: 77, Title: "Quiet one", URL: "u"})
	m.jobs.Put(core.Job{Number: 88, Kind: "review", State: core.JobReadyReview})
	m.expanded, m.secCursor, m.rowCursor = secCommits, secCommits, 0

	out := m.render()
	var row88, row77 string
	for _, l := range strings.Split(out, "\n") {
		plain := escRe.ReplaceAllString(l, "")
		if strings.Contains(plain, "Their change") {
			row88 = plain
		}
		if strings.Contains(plain, "Quiet one") {
			row77 = plain
		}
		if w := visibleWidth(l); w > m.width {
			t.Errorf("line overflows width %d (%d): %q", m.width, w, plain)
		}
	}
	if !strings.Contains(row88, "🔎 review ready to post") {
		t.Errorf("#88's 🔁 row should show its job glyph, got %q\n%s", row88, out)
	}
	if row77 == "" || strings.Contains(row77, "🔎") {
		t.Errorf("#77 has no job and should show no glyph, got %q", row77)
	}
}

// TestMuxPRLineForReviewJob: a review job's PR is not a SELF row, so the line above its
// session names it from the 🔁 list instead of calling it untracked.
func TestMuxPRLineForReviewJob(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.cached = reviewCached()
	got := escRe.ReplaceAllString(m.muxPRLine(&muxSession{num: 88}, 80)[0], "")
	if !strings.Contains(got, "#88") || !strings.Contains(got, "Their change") || strings.Contains(got, "no longer tracked") {
		t.Errorf("review job PR line = %q", got)
	}
}

// TestReviewJobUsesReviewModel: a review job starts in the review model and a SELF job in
// the fix model, each stamped on the job so a re-attach resumes in it.
func TestReviewJobUsesReviewModel(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.FixModel, a.ReviewModel = "opus", "sonnet"
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.cached = reviewCached()
	m.createJobSession(core.JobIntent{Number: 88, Kind: "review"})
	m.createJobSession(core.JobIntent{Number: 37, Kind: "feedback"})
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if j, _ := m.jobs.Get(88); j.Model != "sonnet" {
		t.Errorf("review job model = %q, want the review model", j.Model)
	}
	if j, _ := m.jobs.Get(37); j.Model != "opus" {
		t.Errorf("feedback job model = %q, want the fix model", j.Model)
	}
}

// TestSettingsReviewModelCyclesAndPersists: the review model row starts at opus, steps
// through the aliases (no "default" step — unset means opus), persists to config.json,
// and leaves the fix model alone.
func TestSettingsReviewModelCyclesAndPersists(t *testing.T) {
	m := settingsModel(t, false)
	m.app.FixModel = "opus"
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setReviewModel)
	if m.app.ReviewModel != "opus" {
		t.Fatalf("precondition: review model should default to opus, got %q", m.app.ReviewModel)
	}
	for _, want := range []string{"sonnet", "haiku", "fable", "opus"} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.ReviewModel != want {
			t.Fatalf("right: want %q, got %q", want, m.app.ReviewModel)
		}
		if c := m.app.ReadFullConfig(); c.ReviewModel != want || c.FixModel != "opus" {
			t.Errorf("review model %q not persisted on its own: config review %q, fix %q", want, c.ReviewModel, c.FixModel)
		}
	}
	if m.app.FixModel != "opus" {
		t.Errorf("the review model row must not change the fix model, got %q", m.app.FixModel)
	}
	if !strings.Contains(m.render(), "review model") {
		t.Errorf("settings panel should show the review model row")
	}
}

// TestSettingsAutoReviewTogglesAndStopsDispatch: the auto-review row starts on, toggles
// and persists; while off, a due re-review is not dispatched.
func TestSettingsAutoReviewTogglesAndStopsDispatch(t *testing.T) {
	t.Setenv("PANOPTICON_AUTOREVIEW", "")
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setAutoReview)
	if !m.app.AutoReview || !strings.Contains(m.render(), "Off stops new re-reviews") {
		t.Fatalf("precondition: auto-review should start on with its description shown")
	}
	for _, want := range []bool{false, true} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.AutoReview != want {
			t.Fatalf("right: want %v, got %v", want, m.app.AutoReview)
		}
		if got := m.app.ReadFullConfig().AutoReview; got == nil || *got != want {
			t.Errorf("auto-review %v not persisted, config has %v", want, got)
		}
	}

	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs, a.AutoReview = "confirm", 2, false
	d := NewModel(a, 0, 600)
	d.width, d.height = 100, 40
	d.cached = reviewCached()
	(&d).dispatchJobs()
	for _, s := range d.muxSessions {
		defer s.close()
	}
	if _, ok := d.jobs.Get(88); ok {
		t.Errorf("auto-review off must not dispatch a re-review")
	}
}
