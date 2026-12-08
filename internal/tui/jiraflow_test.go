package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// jiraStubTUI mirrors the core PANOPTICON_JIRA_CMD seam: prepare plans two writes; auto
// replies with markerDir/auto-reply; apply records the plan the guard was handed to
// markerDir/applied and reports done.
// Each run of a phase is also counted in markerDir/<phase>.
func jiraStubTUI(markerDir string) string {
	return `echo x >> "` + markerDir + `/$PANOPTICON_JIRA_PHASE"; ` +
		`if [ "$PANOPTICON_JIRA_PHASE" = "apply" ]; then ` +
		`printf '%s' "$PANOPTICON_JIRA_GUARD_PLAN" > "` + markerDir + `/applied"; ` +
		`printf '%s' '{"status":"done","summary":"ABC-7 moved to Done"}' > "$PANOPTICON_STATUS_FILE"; ` +
		`elif [ "$PANOPTICON_JIRA_PHASE" = "auto" ]; then ` +
		`cat "` + markerDir + `/auto-reply" > "$PANOPTICON_STATUS_FILE"; ` +
		`else ` +
		`printf '%s' '` + jiraPlanJSON + `' > "$PANOPTICON_STATUS_FILE"; ` +
		`fi`
}

// jiraPlanJSON is the stub's prepare reply: a valid two-write plan for ABC-7.
const jiraPlanJSON = `{"status":"ready","summary":"In Development; fix version empty","writes":[` +
	`{"tool":"transitionJiraIssue","args":{"cloudId":"example.atlassian.net","issueIdOrKey":"ABC-7","transition":{"id":"791"}},"summary":"Transition ABC-7 to Done"},` +
	`{"tool":"editJiraIssue","args":{"cloudId":"example.atlassian.net","issueIdOrKey":"ABC-7","fields":{"fixVersions":[{"id":"1001"}]}},"summary":"Set fixVersions on ABC-7"}]}`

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

// jiraModel is a watch model whose Jira sessions are the stub, under the given
// jira-approval setting ("auto" | "approve").
// testJiraSite is the Jira site the Jira-flow tests configure (config.json jiraSite).
const testJiraSite = "example.atlassian.net"

func jiraModel(t *testing.T, approval string) (Model, string) {
	t.Helper()
	claude := installClaudeShimTUI(t)
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_JIRA_CMD", jiraStubTUI(mdir))
	app := begApp(t)
	app.JiraApproval = approval
	app.JiraSite = testJiraSite
	m := NewModel(app, 0, 600)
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

// TestJiraMergeToApply: under approve, a merge prepares a plan in the background, nothing is applied
// until the user accepts in the J panel, and an accept applies exactly the listed plan.
func TestJiraMergeToApply(t *testing.T) {
	m, mdir := jiraModel(t, "approve")
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	if u, _ := m.jira.Get(7); u.State != core.JiraPreparing {
		t.Fatalf("a keyed merge should start preparing, got %+v", u)
	}
	if u, _ := m.jira.Get(8); u.State != core.JiraSkipped {
		t.Errorf("an unkeyed merge should be skipped, got %+v", u)
	}
	drainBatch(t, &m, cmd)

	if runs(t, mdir, "prepare") != 1 || runs(t, mdir, "apply") != 0 {
		t.Fatalf("want one prepare and no apply before approval (prepare %d, apply %d)",
			runs(t, mdir, "prepare"), runs(t, mdir, "apply"))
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
	if cmd != nil || runs(t, mdir, "apply") != 0 {
		t.Errorf("accepting a skipped entry must not apply anything")
	}
	if !containsStripped(m.render(), "#8 has nothing to apply") {
		t.Errorf("the panel itself must say why the key did nothing:\n%s", m.render())
	}
	m, _ = pressJira(t, m, special(tea.KeyDown))
	m, cmd = pressJira(t, m, key('a'))
	if u, _ := m.jira.Get(7); u.State != core.JiraApplying {
		t.Fatalf("accept should move #7 to applying, got %+v", u)
	}
	if out := m.render(); !containsStripped(out, "applying to ABC-7") || !containsStripped(out, "applying…") {
		t.Errorf("the panel must show the apply is under way:\n%s", out)
	}
	drainBatch(t, &m, cmd)
	var applied []core.PlannedWrite
	b, _ := os.ReadFile(filepath.Join(mdir, "applied"))
	if json.Unmarshal(b, &applied) != nil || len(applied) != 2 || applied[0].Args["transition"].(map[string]any)["id"] != "791" {
		t.Errorf("apply must receive exactly the listed plan, got %q", b)
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraDone || u.Writes != nil || u.Summary != "ABC-7 moved to Done" {
		t.Errorf("#7 should be done with its single-use ids dropped: %+v", u)
	}
	if containsStripped(m.render(), "to approve") {
		t.Errorf("nothing awaits approval any more")
	}
}

// TestJiraStalePlanReprepares: accepting a plan over a day old re-reads the ticket
// instead of applying a plan that may no longer fit it.
func TestJiraStalePlanReprepares(t *testing.T) {
	m, mdir := jiraModel(t, "approve")
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	drainBatch(t, &m, cmd)

	real := jiraNow
	t.Cleanup(func() { jiraNow = real })
	jiraNow = func() time.Time { return real().Add(24 * time.Hour) }

	m.jiraOpen, m.jiraSel = true, 1 // #7 (the list is #8, #7)
	if !containsStripped(m.render(), "over a day old") {
		t.Errorf("the panel should say the plan is stale")
	}
	m, cmd = pressJira(t, m, key('a'))
	if u, _ := m.jira.Get(7); u.State != core.JiraPreparing {
		t.Fatalf("a stale accept should re-prepare, got %+v", u)
	}
	drainBatch(t, &m, cmd)
	if runs(t, mdir, "prepare") != 2 || runs(t, mdir, "apply") != 0 {
		t.Errorf("want a second prepare and still no apply (prepare %d, apply %d)",
			runs(t, mdir, "prepare"), runs(t, mdir, "apply"))
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraReady {
		t.Errorf("the fresh preview should be ready, got %+v", u)
	}
}

// TestJiraDismissAndStaleResult: a busy entry cannot be dismissed; a dismissed entry's
// late session result is dropped rather than resurrecting it.
func TestJiraDismissAndStaleResult(t *testing.T) {
	m, _ := jiraModel(t, "approve")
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
	m, mdir := jiraModel(t, "approve")
	m.jira.Put(core.JiraUpdate{PR: 7, Key: "ABC-7", Base: "develop", State: core.JiraFailed, Summary: "apply: transition 791 not available"})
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

// TestJiraOffWithoutSite: with no jiraSite, a merge records nothing and starts no
// session, and startup leaves what a past run stored alone.
func TestJiraOffWithoutSite(t *testing.T) {
	m, mdir := jiraModel(t, "auto")
	m.app.JiraSite = ""
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	drainBatch(t, &m, cmd)
	if len(m.jira.Updates) != 0 || runs(t, mdir, "auto")+runs(t, mdir, "prepare") != 0 {
		t.Errorf("no jiraSite: updates %+v, sessions auto %d prepare %d", m.jira.Updates, runs(t, mdir, "auto"), runs(t, mdir, "prepare"))
	}

	a := begApp(t)
	s := a.LoadJira()
	s.Put(core.JiraUpdate{PR: 1, Key: "ABC-1", State: core.JiraPreparing})
	if err := a.SaveJira(s); err != nil {
		t.Fatal(err)
	}
	if m := NewModel(a, 0, 600); len(m.jiraStartup) != 0 {
		t.Errorf("no jiraSite: startup must run no Jira session, got %+v", m.jiraStartup)
	}
}

// TestJiraStartupReconcile: a restart re-runs unfinished prepares and fails an
// interrupted apply (it may or may not have landed).
func TestJiraStartupReconcile(t *testing.T) {
	a := begApp(t)
	a.JiraSite = testJiraSite
	s := a.LoadJira()
	s.Put(core.JiraUpdate{PR: 1, Key: "ABC-1", State: core.JiraPreparing})
	s.Put(core.JiraUpdate{PR: 2, Key: "ABC-2", State: core.JiraApplying})
	if err := a.SaveJira(s); err != nil {
		t.Fatal(err)
	}
	m := NewModel(a, 0, 600)
	if len(m.jiraStartup) != 1 || m.jiraStartup[0].PR != 1 {
		t.Errorf("startup should re-prepare #1, got %+v", m.jiraStartup)
	}
	if u, _ := a.LoadJira().Get(2); u.State != core.JiraFailed {
		t.Errorf("an interrupted apply must be persisted as failed, got %+v", u)
	}
}

// TestJiraAutoApplies: under auto (the default), a merge updates the ticket in the
// background with no prepare, no plan and no approval.
func TestJiraAutoApplies(t *testing.T) {
	m, mdir := jiraModel(t, "auto")
	if err := os.WriteFile(filepath.Join(mdir, "auto-reply"), []byte(`{"status":"done","summary":"In Development → Done, fix 26.49.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	m, _ = pressJira(t, m, key('J'))
	if !containsStripped(m.render(), "updating…") {
		t.Errorf("an auto session in flight should read updating:\n%s", m.render())
	}
	m, _ = pressJira(t, m, key('J'))
	drainBatch(t, &m, cmd)
	if runs(t, mdir, "auto") != 1 || runs(t, mdir, "prepare") != 0 || runs(t, mdir, "apply") != 0 {
		t.Fatalf("want exactly one auto session (auto %d, prepare %d, apply %d)",
			runs(t, mdir, "auto"), runs(t, mdir, "prepare"), runs(t, mdir, "apply"))
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraDone || u.Writes != nil || !strings.Contains(u.Summary, "Done") {
		t.Errorf("#7 should be done with no plan: %+v", u)
	}
	if got, _ := m.app.LoadJira().Get(7); got.State != core.JiraDone {
		t.Errorf("the outcome must be persisted, got %+v", got)
	}
	if out := m.render(); containsStripped(out, "to approve") || !containsStripped(out, "ABC-7 — In Development") {
		t.Errorf("nothing should await approval, and the outcome should be announced:\n%s", out)
	}
}

// TestJiraAutoFallsBackToApproval: under auto, a write that did not go through comes back
// as a plan awaiting approval, and an accept applies exactly that write.
func TestJiraAutoFallsBackToApproval(t *testing.T) {
	m, mdir := jiraModel(t, "auto")
	held := `{"status":"held","summary":"moved to Done; Barndoor held the fix version","writes":[` +
		`{"tool":"editJiraIssue","args":{"cloudId":"example.atlassian.net","issueIdOrKey":"ABC-7","fields":{"fixVersions":[{"id":"1001"}]}},"summary":"Set fixVersions on ABC-7"}]}`
	if err := os.WriteFile(filepath.Join(mdir, "auto-reply"), []byte(held), 0o644); err != nil {
		t.Fatal(err)
	}
	nm, cmd := m.Update(mergedTick())
	m = nm.(Model)
	drainBatch(t, &m, cmd)
	u, _ := m.jira.Get(7)
	if u.State != core.JiraReady || len(u.Writes) != 1 || !strings.Contains(u.Summary, "needs your approval") {
		t.Fatalf("a held write should fall back to approval: %+v", u)
	}
	if runs(t, mdir, "apply") != 0 {
		t.Fatalf("nothing may be applied before the accept")
	}
	if out := m.render(); !containsStripped(out, "jira: 1 to approve (J)") || !containsStripped(out, "ABC-7 update needs your approval") {
		t.Errorf("the fallback should be flagged:\n%s", out)
	}
	m, _ = pressJira(t, m, key('J'))
	if !containsStripped(m.render(), "Set fixVersions on ABC-7") {
		t.Errorf("the panel should list the held write:\n%s", m.render())
	}
	m, cmd = pressJira(t, m, key('a'))
	drainBatch(t, &m, cmd)
	var applied []core.PlannedWrite
	b, _ := os.ReadFile(filepath.Join(mdir, "applied"))
	if json.Unmarshal(b, &applied) != nil || len(applied) != 1 || applied[0].Tool != "editJiraIssue" {
		t.Errorf("apply must receive exactly the held write, got %q", b)
	}
	if u, _ := m.jira.Get(7); u.State != core.JiraDone || runs(t, mdir, "auto") != 1 {
		t.Errorf("#7 should be done after one auto session and the apply: %+v (auto %d)", u, runs(t, mdir, "auto"))
	}
}

// TestJiraPanelEmpty: J opens an empty panel with a hint instead of nothing.
func TestJiraPanelEmpty(t *testing.T) {
	m, _ := jiraModel(t, "approve")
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
