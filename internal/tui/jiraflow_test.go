package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// jiraStubTUI mirrors the core PANOPTICON_JIRA_CMD seam: prepare queues two pending
// writes; confirm records the ids it was handed to markerDir/confirmed and reports done.
// Each run of a phase is also counted in markerDir/<phase>.
func jiraStubTUI(markerDir string) string {
	return `echo x >> "` + markerDir + `/$PANOPTICON_JIRA_PHASE"; ` +
		`if [ "$PANOPTICON_JIRA_PHASE" = "confirm" ]; then ` +
		`printf '%s' "$PANOPTICON_JIRA_WRITES" > "` + markerDir + `/confirmed"; ` +
		`printf '%s' '{"status":"done","summary":"ABC-7 moved to Done"}' > "$PANOPTICON_STATUS_FILE"; ` +
		`else ` +
		`printf '%s' '{"status":"ready","summary":"In Review; fix version empty","writes":[{"id":"pw-1","summary":"Transition ABC-7 to Done"},{"id":"pw-2","summary":"Set fixVersions on ABC-7"}]}' > "$PANOPTICON_STATUS_FILE"; ` +
		`fi`
}

func runs(t *testing.T, markerDir, phase string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(markerDir, phase))
	if err != nil {
		return 0
	}
	return strings.Count(string(b), "x")
}

// mergedTick is a collect result in which SELF PR #7 ([ABC-7]) and an unkeyed SELF PR #8
// merged.
func mergedTick() collectDoneMsg {
	return collectDoneMsg{rm: core.RenderModel{GeneratedAt: "t"}, mergedSelf: []core.DispRec{
		{Number: 7, Title: "[ABC-7] ship it", URL: "https://gh/7", Disposition: "merged", Base: "develop"},
		{Number: 8, Title: "no key", URL: "https://gh/8", Disposition: "merged", Base: "develop"},
	}}
}

func jiraModel(t *testing.T) (Model, string) {
	t.Helper()
	claude := installClaudeShimTUI(t)
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_JIRA_CMD", jiraStubTUI(mdir))
	m := NewModel(begApp(t), 0, 600)
	m.width, m.height = 120, 40
	t.Cleanup(func() {
		if _, err := os.Stat(claude); err == nil {
			t.Errorf("real claude fired during the Jira flow (stub seam bypassed)")
		}
	})
	return m, mdir
}

func pressJira(t *testing.T, m Model, k tea.KeyPressMsg) (Model, tea.Cmd) {
	t.Helper()
	nm, cmd := m.Update(k)
	return nm.(Model), cmd
}

// TestJiraMergeToApply: a merge prepares in the background, nothing is confirmed until
// the user accepts in the J panel, and an accept confirms exactly the listed ids.
func TestJiraMergeToApply(t *testing.T) {
	m, mdir := jiraModel(t)
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	if u, _ := m.jira.Get(7); u.State != core.JiraPreparing {
		t.Fatalf("a keyed merge should start preparing, got %+v", u)
	}
	if u, _ := m.jira.Get(8); u.State != core.JiraSkipped {
		t.Errorf("an unkeyed merge should be skipped, got %+v", u)
	}
	drainBatch(t, &m, cmd)

	if runs(t, mdir, "prepare") != 1 || runs(t, mdir, "confirm") != 0 {
		t.Fatalf("want one prepare and no confirm before approval (prepare %d, confirm %d)",
			runs(t, mdir, "prepare"), runs(t, mdir, "confirm"))
	}
	u, _ := m.jira.Get(7)
	if u.State != core.JiraReady || len(u.Writes) != 2 {
		t.Fatalf("prepare should leave #7 ready with 2 writes: %+v", u)
	}
	if got, _ := m.app.LoadJira().Get(7); got.State != core.JiraReady {
		t.Errorf("the ready update must be persisted, got %+v", got)
	}
	if !containsStripped(m.render(), "jira: 1 to approve (J)") {
		t.Errorf("header should flag the pending approval")
	}

	m, _ = pressJira(t, m, key('J'))
	out := m.render()
	for _, want := range []string{"Jira updates", "ABC-7", "Transition ABC-7 to Done", "Set fixVersions on ABC-7", "#8", "skipped"} {
		if !containsStripped(out, want) {
			t.Errorf("Jira panel missing %q:\n%s", want, out)
		}
	}

	// The list is #8, #7 (descending); J opened on #7, the one awaiting approval.
	if sel, _ := m.selectedJira(); sel.PR != 7 {
		t.Fatalf("J should select the ready #7, got #%d", sel.PR)
	}
	m, _ = pressJira(t, m, key('k'))
	if sel, _ := m.selectedJira(); sel.PR != 8 {
		t.Fatalf("k should move to #8, got #%d", sel.PR)
	}
	m, cmd = pressJira(t, m, key('a'))
	if cmd != nil || runs(t, mdir, "confirm") != 0 {
		t.Errorf("accepting a skipped entry must not confirm anything")
	}
	m, _ = pressJira(t, m, special(tea.KeyDown))
	m, cmd = pressJira(t, m, key('a'))
	if u, _ := m.jira.Get(7); u.State != core.JiraConfirming {
		t.Fatalf("accept should move #7 to confirming, got %+v", u)
	}
	drainBatch(t, &m, cmd)
	if b, _ := os.ReadFile(filepath.Join(mdir, "confirmed")); string(b) != "pw-1 pw-2" {
		t.Errorf("confirm must receive exactly the listed ids, got %q", b)
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraDone || u.Writes != nil || u.Summary != "ABC-7 moved to Done" {
		t.Errorf("#7 should be done with its single-use ids dropped: %+v", u)
	}
	if containsStripped(m.render(), "to approve") {
		t.Errorf("nothing awaits approval any more")
	}
}

// TestJiraExpiredPreviewReprepares: accepting a preview older than Barndoor's window
// prepares a fresh one instead of confirming ids that may have expired.
func TestJiraExpiredPreviewReprepares(t *testing.T) {
	m, mdir := jiraModel(t)
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	drainBatch(t, &m, cmd)

	real := jiraNow
	t.Cleanup(func() { jiraNow = real })
	jiraNow = func() time.Time { return real().Add(24 * time.Hour) }

	m.jiraOpen, m.jiraSel = true, 1 // #7 (the list is #8, #7)
	if !containsStripped(m.render(), "expired") {
		t.Errorf("the panel should say the preview expired")
	}
	m, cmd = pressJira(t, m, key('a'))
	if u, _ := m.jira.Get(7); u.State != core.JiraPreparing {
		t.Fatalf("an expired accept should re-prepare, got %+v", u)
	}
	drainBatch(t, &m, cmd)
	if runs(t, mdir, "prepare") != 2 || runs(t, mdir, "confirm") != 0 {
		t.Errorf("want a second prepare and still no confirm (prepare %d, confirm %d)",
			runs(t, mdir, "prepare"), runs(t, mdir, "confirm"))
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraReady {
		t.Errorf("the fresh preview should be ready, got %+v", u)
	}
}

// TestJiraDismissAndStaleResult: a busy entry cannot be dismissed; a dismissed entry's
// late session result is dropped rather than resurrecting it.
func TestJiraDismissAndStaleResult(t *testing.T) {
	m, _ := jiraModel(t)
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	m.jiraOpen, m.jiraSel = true, 1 // #7, still preparing

	m, _ = pressJira(t, m, key('x'))
	if _, ok := m.jira.Get(7); !ok {
		t.Fatalf("a preparing entry must not be dismissible")
	}
	m.jira.Put(core.JiraUpdate{PR: 7, Key: "ABC-7", State: core.JiraFailed, Summary: "boom"})
	m, _ = pressJira(t, m, key('x'))
	if _, ok := m.jira.Get(7); ok {
		t.Fatalf("x should dismiss a finished entry")
	}
	if _, ok := m.app.LoadJira().Get(7); ok {
		t.Errorf("the dismissal must be persisted")
	}

	drainBatch(t, &m, cmd) // the prepare started at merge time lands now
	if u, ok := m.jira.Get(7); ok {
		t.Errorf("a dismissed entry's late result must be dropped, got %+v", u)
	}

	// A result for an entry that has moved on (here: already done) is dropped too.
	m.jira.Put(core.JiraUpdate{PR: 9, Key: "ABC-9", State: core.JiraDone, Summary: "applied"})
	nm, _ = m.Update(jiraDoneMsg{u: core.JiraUpdate{PR: 9, Key: "ABC-9", State: core.JiraReady}, from: core.JiraPreparing})
	m = nm.(Model)
	if u, _ := m.jira.Get(9); u.State != core.JiraDone || u.Summary != "applied" {
		t.Errorf("a stale prepare result must not overwrite a done entry, got %+v", u)
	}

	// A re-detected merge does not re-add an entry that is still stored.
	nm, cmd = m.Update(mergedTick())
	m = nm.(Model)
	if u, _ := m.jira.Get(8); u.State != core.JiraSkipped {
		t.Errorf("#8 should be untouched: %+v", u)
	}
	drainBatch(t, &m, cmd)
}

// TestJiraRetryFailed: r re-checks a failed update, which goes back through prepare.
func TestJiraRetryFailed(t *testing.T) {
	m, mdir := jiraModel(t)
	m.jira.Put(core.JiraUpdate{PR: 7, Key: "ABC-7", Base: "develop", State: core.JiraFailed, Summary: "confirm: pw-2 expired"})
	m.jira.Put(core.JiraUpdate{PR: 8, State: core.JiraSkipped, Summary: "no key"})
	m.jiraOpen, m.jiraSel = true, 1 // #7

	m, cmd := pressJira(t, m, key('r'))
	drainBatch(t, &m, cmd)
	if u, _ := m.jira.Get(7); u.State != core.JiraReady || runs(t, mdir, "prepare") != 1 {
		t.Errorf("r should re-prepare #7 to ready, got %+v (prepares %d)", u, runs(t, mdir, "prepare"))
	}
	m.jiraSel = 0 // #8 has no key: nothing to re-check
	m, cmd = pressJira(t, m, key('r'))
	if cmd != nil || runs(t, mdir, "prepare") != 1 {
		t.Errorf("an unkeyed entry cannot be re-checked")
	}
}

// TestJiraStartupReconcile: a restart re-runs unfinished prepares and fails an
// interrupted confirm (it may or may not have applied).
func TestJiraStartupReconcile(t *testing.T) {
	a := begApp(t)
	s := a.LoadJira()
	s.Put(core.JiraUpdate{PR: 1, Key: "ABC-1", State: core.JiraPreparing})
	s.Put(core.JiraUpdate{PR: 2, Key: "ABC-2", State: core.JiraConfirming, Writes: []core.PendingWrite{{ID: "pw"}}})
	if err := a.SaveJira(s); err != nil {
		t.Fatal(err)
	}
	m := NewModel(a, 0, 600)
	if len(m.jiraStartup) != 1 || m.jiraStartup[0].PR != 1 {
		t.Errorf("startup should re-prepare #1, got %+v", m.jiraStartup)
	}
	if u, _ := a.LoadJira().Get(2); u.State != core.JiraFailed {
		t.Errorf("an interrupted confirm must be persisted as failed, got %+v", u)
	}
}

// TestJiraPanelEmpty: J opens an empty panel with a hint instead of nothing.
func TestJiraPanelEmpty(t *testing.T) {
	m, _ := jiraModel(t)
	m, _ = pressJira(t, m, key('J'))
	if !m.jiraOpen || !containsStripped(m.render(), "merged SELF PRs show up here") {
		t.Errorf("J should open the panel with an empty-state hint")
	}
	m, _ = pressJira(t, m, special(tea.KeyEsc))
	if m.jiraOpen {
		t.Errorf("esc should close the panel")
	}
	m, cmd := pressJira(t, m, key('a'))
	if cmd != nil {
		t.Errorf("a with the panel closed and no entries must do nothing")
	}
}
