package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJiraKeyFromTitle(t *testing.T) {
	for title, want := range map[string]string{
		"[MOB-12345] Fix the thing":  "MOB-12345",
		"  [AND-9] leading space ok": "AND-9",
		"[IOS2-7]x":                  "IOS2-7",
		"MOB-12345 no brackets":      "",
		"Fix [MOB-12345] not first":  "",
		"[mob-12345] lower case":     "",
		"[MOB-] no number":           "",
		"[MOB-12345 unclosed":        "",
		"":                           "",
	} {
		if got := JiraKeyFromTitle(title); got != want {
			t.Errorf("JiraKeyFromTitle(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestParseVersionFiles(t *testing.T) {
	cases := []struct{ ios, android, want string }{
		{"MY_BUNDLE_SHORT_VERSION = 26.49.1\n", "", "26.49.1"},
		{"A=1\nMY_BUNDLE_SHORT_VERSION=26.49\n", "", "26.49.0"},
		{"", "org.gradle.jvmargs=-Xmx4g\nlife360.versionName=26.49\n", "26.49.0"},
		{"", "life360.versionName=26.49.3\n", "26.49.0"}, // Android: major.minor only, like which-version
		{"MY_BUNDLE_SHORT_VERSION = 26.50.0", "life360.versionName=26.49", "26.50.0"},
		{"# MY_BUNDLE_SHORT_VERSION = 26.49.0", "", ""}, // not at line start
		{"", "", ""},
		{"garbage", "life360.versionName=next", ""},
	}
	for _, c := range cases {
		if got := parseVersionFiles(c.ios, c.android); got != c.want {
			t.Errorf("parseVersionFiles(%q, %q) = %q, want %q", c.ios, c.android, got, c.want)
		}
	}
}

// TestPredictFixVersionReadsOriginDevelop: the prediction comes from origin/develop's
// version file (not the working tree), and only for a PR that merged into develop.
func TestPredictFixVersionReadsOriginDevelop(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	clone := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", clone, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	write := func(v string) {
		if err := os.WriteFile(filepath.Join(clone, "gradle.properties"), []byte("life360.versionName="+v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("26.49")
	git("add", ".")
	git("commit", "-qm", "bump")
	git("update-ref", "refs/remotes/origin/develop", "HEAD")
	write("26.98") // a local commit past origin/develop must not leak into the prediction…
	git("commit", "-qam", "local bump")
	write("26.99") // …nor an uncommitted working-tree change

	if got := PredictFixVersion(clone, "develop"); got != "26.49.0" {
		t.Errorf("develop merge: got %q, want 26.49.0", got)
	}
	if got := PredictFixVersion(clone, "release-26.48"); got != "" {
		t.Errorf("release-branch merge should have no prediction, got %q", got)
	}
	if got := PredictFixVersion("", "develop"); got != "" {
		t.Errorf("no clone should have no prediction, got %q", got)
	}
	if got := PredictFixVersion(t.TempDir(), "develop"); got != "" {
		t.Errorf("a non-repo clone should have no prediction, got %q", got)
	}
}

// TestMergedSelfFromDerivedState: the SELF flag of a dropped PR survives the round trip
// through the persisted state (StateToPrior), so a merged SELF PR is recognized and an
// OTHERS PR or a closed one is not.
func TestMergedSelfFromDerivedState(t *testing.T) {
	facts := Facts{PRs: []PRFact{
		{Number: 1, AuthoredByMe: true, Title: "[MOB-1] mine"},
		{Number: 2, AuthoredByMe: false, Title: "[MOB-2] theirs"},
		{Number: 3, AuthoredByMe: true, Title: "[MOB-3] mine, closed"},
	}}
	stored := StateToPrior(Derive(facts, PriorState{}, nil).State)
	mc := []DispRec{
		{Number: 1, Disposition: "merged"},
		{Number: 2, Disposition: "merged"},
		{Number: 3, Disposition: "closed"},
		{Number: 4, Disposition: "merged"}, // never stored
	}
	got := MergedSelf(mc, stored)
	if len(got) != 1 || got[0].Number != 1 {
		t.Fatalf("MergedSelf = %+v, want only #1", got)
	}
	if MergedSelf(nil, stored) != nil {
		t.Errorf("no dispositions should yield nothing")
	}
}

// TestDispositionCarriesBase: the gh disposition lookup asks for baseRefName and records
// it, so the Jira update knows whether the PR merged into develop.
func TestDispositionCarriesBase(t *testing.T) {
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
	dir := t.TempDir()
	fake := filepath.Join(dir, "fakegh")
	script := "#!/bin/bash\ncase \"$*\" in *baseRefName*) " +
		`echo '{"state":"MERGED","mergedAt":"2026-12-03T00:00:00Z","title":"[MOB-7] t","url":"u","baseRefName":"develop"}';; ` +
		"*) exit 1;; esac\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	a := newTestApp(dir)
	a.Repo = "acme/widgets"
	got := a.ComputeMergedClosed(nil, PriorState{"7": {}})
	if len(got) != 1 || got[0].Base != "develop" || got[0].Disposition != "merged" || got[0].Number != 7 {
		t.Fatalf("disposition = %+v, want #7 merged into develop", got)
	}
}

func TestJiraStoreAddMerged(t *testing.T) {
	s := &JiraStore{Updates: map[string]JiraUpdate{}}
	s.Put(JiraUpdate{PR: 3, Key: "MOB-3", State: JiraDone, Summary: "already handled"})
	added := s.AddMerged([]DispRec{
		{Number: 1, Title: "[MOB-1] keyed", URL: "u1", Base: "develop"},
		{Number: 2, Title: "no key here"},
		{Number: 3, Title: "[MOB-3] re-detected"},
	})
	if len(added) != 2 {
		t.Fatalf("added %d, want 2 (the existing #3 is left alone): %+v", len(added), added)
	}
	if u, _ := s.Get(1); u.State != JiraPreparing || u.Key != "MOB-1" || u.Base != "develop" || u.URL != "u1" {
		t.Errorf("#1 = %+v, want preparing MOB-1", u)
	}
	if u, _ := s.Get(2); u.State != JiraSkipped || u.Key != "" || !strings.Contains(u.Summary, "[KEY]") {
		t.Errorf("#2 = %+v, want skipped with a reason", u)
	}
	if u, _ := s.Get(3); u.State != JiraDone || u.Summary != "already handled" {
		t.Errorf("#3 was overwritten: %+v", u)
	}
	if s.AddMerged(nil) != nil {
		t.Errorf("nothing merged should add nothing")
	}
}

// transitionWrite / fixVersionWrite are valid planned writes for MOB-42.
func transitionWrite() PlannedWrite {
	return PlannedWrite{Tool: "transitionJiraIssue", Summary: "In Development -> Done",
		Args: map[string]any{"cloudId": jiraCloudID, "issueIdOrKey": "MOB-42", "transitionId": "791"}}
}

func fixVersionWrite() PlannedWrite {
	return PlannedWrite{Tool: "editJiraIssue", Summary: "fix version 26.49.0",
		Args: map[string]any{"cloudId": jiraCloudID, "issueIdOrKey": "MOB-42",
			"fields": map[string]any{"fixVersions": []any{map[string]any{"id": "1001"}}}}}
}

func TestJiraStorePersistAndCheck(t *testing.T) {
	a := newTestApp(t.TempDir())
	if got := a.LoadJira(); len(got.Updates) != 0 {
		t.Fatalf("absent file should load empty, got %+v", got)
	}
	s := a.LoadJira()
	s.Put(JiraUpdate{PR: 42, Key: "MOB-42", State: JiraReady, Writes: []PlannedWrite{transitionWrite()}})
	if err := a.SaveJira(s); err != nil {
		t.Fatal(err)
	}
	u, ok := a.LoadJira().Get(42)
	if !ok || len(u.Writes) != 1 || validatePlan("MOB-42", u.Writes) != nil || u.Writes[0].Args["transitionId"] != "791" {
		t.Errorf("round trip lost the plan: %+v", u)
	}
	if err := os.WriteFile(a.JiraPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.CheckStores(); err == nil || !strings.Contains(err.Error(), "jira.json") {
		t.Errorf("a corrupt jira.json must be refused, got %v", err)
	}
}

func TestJiraStoreReconcile(t *testing.T) {
	s := &JiraStore{Updates: map[string]JiraUpdate{}}
	s.Put(JiraUpdate{PR: 1, Key: "MOB-1", State: JiraPreparing})
	s.Put(JiraUpdate{PR: 2, Key: "MOB-2", State: JiraApplying, Writes: []PlannedWrite{transitionWrite()}})
	s.Put(JiraUpdate{PR: 42, Key: "MOB-42", State: JiraReady, Writes: []PlannedWrite{transitionWrite()}})
	// Stored by the previous panopticon: a pending-write id, no planned tool.
	s.Put(JiraUpdate{PR: 4, Key: "MOB-4", State: JiraReady, Writes: []PlannedWrite{{Summary: "old pending id"}}})
	s.Put(JiraUpdate{PR: 5, Key: "MOB-5", State: "confirming"})
	re := s.Reconcile()
	if len(re) != 2 || re[0].PR != 4 || re[1].PR != 1 {
		t.Errorf("reprepare = %+v, want #4 (old-format plan) and #1", re)
	}
	if u, _ := s.Get(4); u.State != JiraPreparing || u.Writes != nil {
		t.Errorf("an old-format ready entry must go back to preparing: %+v", u)
	}
	for _, pr := range []int{2, 5} {
		if u, _ := s.Get(pr); u.State != JiraFailed || u.Writes != nil || !strings.Contains(u.Summary, "check MOB-") {
			t.Errorf("#%d: an interrupted apply must fail and drop its plan: %+v", pr, u)
		}
	}
	if u, _ := s.Get(42); u.State != JiraReady || len(u.Writes) != 1 {
		t.Errorf("a valid ready plan must survive a restart: %+v", u)
	}
}

func TestJiraUpdateExpired(t *testing.T) {
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	u := JiraUpdate{PreparedAt: at.Format(time.RFC3339)}
	if u.Expired(at.Add(22*time.Hour + 59*time.Minute)) {
		t.Errorf("under the TTL should not be expired")
	}
	if !u.Expired(at.Add(23*time.Hour + time.Minute)) {
		t.Errorf("past the TTL should be expired")
	}
	if !(JiraUpdate{}).Expired(at) || !(JiraUpdate{PreparedAt: "yesterday"}).Expired(at) {
		t.Errorf("a missing or unparseable PreparedAt must count as expired")
	}
}

func TestValidatePlan(t *testing.T) {
	mod := func(w PlannedWrite, f func(map[string]any)) PlannedWrite {
		b, _ := json.Marshal(w.Args)
		var args map[string]any
		_ = json.Unmarshal(b, &args)
		f(args)
		w.Args = args
		return w
	}
	ok := [][]PlannedWrite{
		nil,
		{transitionWrite()},
		{transitionWrite(), fixVersionWrite()},
		{mod(transitionWrite(), func(a map[string]any) { delete(a, "transitionId"); a["transitionName"] = "Done" })},
	}
	for _, p := range ok {
		if err := validatePlan("MOB-42", p); err != nil {
			t.Errorf("valid plan %+v refused: %v", p, err)
		}
	}
	bad := map[string]PlannedWrite{
		"other ticket":       mod(transitionWrite(), func(a map[string]any) { a["issueIdOrKey"] = "MOB-1" }),
		"other site":         mod(transitionWrite(), func(a map[string]any) { a["cloudId"] = "evil" }),
		"no transition":      mod(transitionWrite(), func(a map[string]any) { delete(a, "transitionId") }),
		"transition extras":  mod(transitionWrite(), func(a map[string]any) { a["fields"] = map[string]any{"resolution": "x"} }),
		"edit other field":   mod(fixVersionWrite(), func(a map[string]any) { a["fields"] = map[string]any{"summary": "x"} }),
		"edit extra field":   mod(fixVersionWrite(), func(a map[string]any) { a["fields"].(map[string]any)["labels"] = []any{"x"} }),
		"two versions":       mod(fixVersionWrite(), func(a map[string]any) { a["fields"] = map[string]any{"fixVersions": []any{1, 2}} }),
		"edit extra arg":     mod(fixVersionWrite(), func(a map[string]any) { a["additional_fields"] = map[string]any{} }),
		"other write tool":   {Tool: "addOrEditJiraIssueComment", Args: map[string]any{"cloudId": jiraCloudID, "issueIdOrKey": "MOB-42"}},
		"no tool (old plan)": {Summary: "pending id"},
	}
	for name, w := range bad {
		if validatePlan("MOB-42", []PlannedWrite{transitionWrite(), w}) == nil {
			t.Errorf("%s: plan must be refused", name)
		}
	}
}

func guardCall(tool, server, inner string, args string) []byte {
	return []byte(fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":%q,"tool_input":{"server_id":%q,"tool_name":%q,"tool_args":%s,"session_id":"s"}}`,
		tool, server, inner, args))
}

// TestJiraGuard: the allowlist each phase runs behind. Prepare can only read; auto can
// read and run an allowed write on its own ticket, but never confirm a held one; apply
// can run exactly the approved writes and confirm; nothing else ever passes.
func TestJiraGuard(t *testing.T) {
	plan := []PlannedWrite{transitionWrite(), fixVersionWrite()}
	read := guardCall(barndoorExecute, jiraServerID, "getJiraIssue", `{"cloudId":"life360.atlassian.net","issueIdOrKey":"MOB-42"}`)
	tr := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionId":"791","issueIdOrKey":"MOB-42","cloudId":"life360.atlassian.net"}`)
	trString := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `"{\"cloudId\":\"life360.atlassian.net\",\"issueIdOrKey\":\"MOB-42\",\"transitionId\":\"791\"}"`)
	trOther := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionId":"11","issueIdOrKey":"MOB-42","cloudId":"life360.atlassian.net"}`)
	trExtra := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionId":"791","issueIdOrKey":"MOB-42","cloudId":"life360.atlassian.net","fields":{}}`)
	fix := guardCall(barndoorExecute, jiraServerID, "editJiraIssue", `{"cloudId":"life360.atlassian.net","issueIdOrKey":"MOB-42","fields":{"fixVersions":[{"id":"1001"}]}}`)
	otherServer := guardCall(barndoorExecute, "slack", "getJiraIssue", `{}`)
	confirm := []byte(`{"tool_name":"` + barndoorConfirm + `","tool_input":{"pending_write_id":"pw"}}`)
	trByName := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionName":"Done","issueIdOrKey":"MOB-42","cloudId":"life360.atlassian.net"}`)
	trOtherTicket := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionId":"791","issueIdOrKey":"MOB-1","cloudId":"life360.atlassian.net"}`)
	editSummary := guardCall(barndoorExecute, jiraServerID, "editJiraIssue", `{"cloudId":"life360.atlassian.net","issueIdOrKey":"MOB-42","fields":{"summary":"x"}}`)
	comment := guardCall(barndoorExecute, jiraServerID, "addCommentToJiraIssue", `{"cloudId":"life360.atlassian.net","issueIdOrKey":"MOB-42","commentBody":"x"}`)
	unreadableArgs := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `"not json"`)
	for _, c := range []struct {
		name, phase string
		payload     []byte
		allow       bool
	}{
		{"prepare: read", "prepare", read, true},
		{"prepare: ToolSearch", "prepare", []byte(`{"tool_name":"ToolSearch","tool_input":{"query":"x"}}`), true},
		{"prepare: search_tools", "prepare", []byte(`{"tool_name":"` + barndoorSearch + `","tool_input":{"query":"x"}}`), true},
		{"prepare: describe_tools", "prepare", []byte(`{"tool_name":"` + barndoorDescribe + `","tool_input":{}}`), true},
		{"prepare: transition (the bug)", "prepare", tr, false},
		{"prepare: edit", "prepare", fix, false},
		{"prepare: confirm", "prepare", confirm, false},
		{"prepare: other server", "prepare", otherServer, false},
		{"prepare: Write", "prepare", []byte(`{"tool_name":"Write","tool_input":{"file_path":"/tmp/x"}}`), false},
		{"prepare: Bash", "prepare", []byte(`{"tool_name":"Bash","tool_input":{"command":"true"}}`), false},
		{"prepare: execute_workflow", "prepare", []byte(`{"tool_name":"mcp__claude_ai_Barndoor__execute_workflow","tool_input":{}}`), false},
		{"prepare: native Slack", "prepare", []byte(`{"tool_name":"mcp__claude_ai_Slack__slack_send_message","tool_input":{}}`), false},
		{"apply: approved transition (any key order)", "apply", tr, true},
		{"apply: approved transition as a JSON string", "apply", trString, true},
		{"apply: approved fix version", "apply", fix, true},
		{"apply: confirm", "apply", confirm, true},
		{"apply: unapproved transition", "apply", trOther, false},
		{"apply: approved tool, extra argument", "apply", trExtra, false},
		{"apply: read is not in the plan", "apply", read, false},
		{"apply: other server", "apply", otherServer, false},
		{"apply: Bash", "apply", []byte(`{"tool_name":"Bash","tool_input":{"command":"true"}}`), false},
		{"auto: read", "auto", read, true},
		{"auto: ToolSearch", "auto", []byte(`{"tool_name":"ToolSearch","tool_input":{"query":"x"}}`), true},
		{"auto: transition on its ticket", "auto", tr, true},
		{"auto: transition as a JSON string", "auto", trString, true},
		{"auto: transition by name", "auto", trByName, true},
		{"auto: any transition id on its ticket", "auto", trOther, true},
		{"auto: fix version", "auto", fix, true},
		{"auto: confirm a held write", "auto", confirm, false},
		{"auto: transition on another ticket", "auto", trOtherTicket, false},
		{"auto: transition with extra argument", "auto", trExtra, false},
		{"auto: edit another field", "auto", editSummary, false},
		{"auto: comment", "auto", comment, false},
		{"auto: unreadable tool_args", "auto", unreadableArgs, false},
		{"auto: other server", "auto", otherServer, false},
		{"auto: Bash", "auto", []byte(`{"tool_name":"Bash","tool_input":{"command":"true"}}`), false},
		{"unknown phase", "", read, false},
		{"garbage payload", "prepare", []byte(`not json`), false},
		{"empty payload", "apply", nil, false},
	} {
		allow, reason := JiraGuard(c.phase, "MOB-42", plan, c.payload)
		if allow != c.allow {
			t.Errorf("%s: allow = %v, want %v (%s)", c.name, allow, c.allow, reason)
		}
		if !allow && reason == "" {
			t.Errorf("%s: a denial needs a reason for the model", c.name)
		}
	}
	if allow, _ := JiraGuard("apply", "MOB-42", nil, tr); allow {
		t.Errorf("apply with an empty plan must refuse every write")
	}
	trNoTicket := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"transitionId":"791","issueIdOrKey":"","cloudId":"life360.atlassian.net"}`)
	for _, p := range [][]byte{tr, trNoTicket} {
		if allow, _ := JiraGuard("auto", "", nil, p); allow {
			t.Errorf("auto with no ticket must refuse every write, even one naming no ticket: %s", p)
		}
	}
	if allow, _ := JiraGuard("auto", "", nil, read); !allow {
		t.Errorf("auto with no ticket may still read")
	}
}

// TestRunJiraGuard: the hook command prints Claude Code's deny decision for a refused
// call, nothing for an allowed one, and refuses an apply with no readable plan.
func TestRunJiraGuard(t *testing.T) {
	plan, _ := json.Marshal([]PlannedWrite{transitionWrite()})
	t.Setenv(jiraGuardKeyEnv, "MOB-42")
	run := func(phase, planEnv string, payload []byte) string {
		t.Setenv(jiraGuardPhaseEnv, phase)
		t.Setenv(jiraGuardPlanEnv, planEnv)
		var out bytes.Buffer
		if code := RunJiraGuard(bytes.NewReader(payload), &out); code != 0 {
			t.Fatalf("the guard must always exit 0 (a failing hook does not block), got %d", code)
		}
		return out.String()
	}
	tr := guardCall(barndoorExecute, jiraServerID, "transitionJiraIssue", `{"cloudId":"life360.atlassian.net","issueIdOrKey":"MOB-42","transitionId":"791"}`)
	out := run("prepare", "", tr)
	var d struct {
		H map[string]string `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("deny output is not JSON: %q", out)
	}
	if d.H["hookEventName"] != "PreToolUse" || d.H["permissionDecision"] != "deny" || !strings.Contains(d.H["permissionDecisionReason"], "read-only") {
		t.Errorf("prepare must deny a transition with a reason: %+v", d.H)
	}
	if out := run("apply", string(plan), tr); out != "" {
		t.Errorf("an approved write must pass silently, got %q", out)
	}
	// Apply otherwise lets confirm_write_operation through; with no readable plan even
	// that is refused.
	confirm := []byte(`{"tool_name":"` + barndoorConfirm + `","tool_input":{"pending_write_id":"pw"}}`)
	if out := run("apply", string(plan), confirm); out != "" {
		t.Errorf("apply with a plan allows a confirm, got %q", out)
	}
	if out := run("apply", "not json", confirm); !strings.Contains(out, `"deny"`) {
		t.Errorf("an unreadable plan must refuse even a confirm, got %q", out)
	}
	// Auto runs with no plan: the ticket key from the env is what scopes its writes.
	if out := run("auto", "", tr); out != "" {
		t.Errorf("auto must pass a write on its own ticket, got %q", out)
	}
	if out := run("auto", "", confirm); !strings.Contains(out, `"deny"`) || !strings.Contains(out, "held") {
		t.Errorf("auto must refuse a confirm, telling the model to report the write held, got %q", out)
	}
	t.Setenv(jiraGuardKeyEnv, "MOB-1")
	if out := run("auto", "", tr); !strings.Contains(out, `"deny"`) {
		t.Errorf("auto must refuse a write on a ticket other than its own, got %q", out)
	}
}

// installFakeGuard points the sessions' hook at a script (the test binary cannot serve
// `__jira-guard`) that answers like the real guard would for the preflight probe.
func installFakeGuard(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "guard")
	if err := os.WriteFile(p, []byte("#!/bin/bash\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := jiraGuardCommand
	jiraGuardCommand = func() string { return shellQuote(p) + " __jira-guard" }
	t.Cleanup(func() { jiraGuardCommand = old })
	return p
}

// TestJiraSessionNeedsWorkingGuard: a hook that fails does not block a tool call in
// Claude Code, so no session starts unless the guard demonstrably denies.
func TestJiraSessionNeedsWorkingGuard(t *testing.T) {
	t.Setenv("PANOPTICON_JIRA_CMD", "")
	marker := installClaudeShim(t)
	for name, script := range map[string]string{
		"crashing guard": "exit 3",
		"allow-all":      "exit 0",
	} {
		installFakeGuard(t, script)
		a := newTestApp(t.TempDir())
		u := a.PrepareJira(JiraUpdate{PR: 42, Key: "MOB-42", State: JiraPreparing}, time.Now())
		if u.State != JiraFailed || !strings.Contains(u.Summary, "guard") {
			t.Errorf("%s: want a failed prepare naming the guard, got %+v", name, u)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: claude was started behind a broken guard", name)
		}
	}
}

// jiraStub is a PANOPTICON_JIRA_CMD that writes body to the status file and records the
// env it saw to dir/env-<phase>.
func jiraStub(dir, body string) string {
	return `env | grep '^PANOPTICON_JIRA_' > "` + dir + `/env-$PANOPTICON_JIRA_PHASE"; cat > "$PANOPTICON_STATUS_FILE" <<'EOF'
` + body + `
EOF`
}

func readStubEnv(t *testing.T, dir, phase string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "env-"+phase))
	if err != nil {
		t.Fatalf("stub did not run for %s: %v", phase, err)
	}
	return string(b)
}

func TestPrepareJira(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	base := JiraUpdate{PR: 42, Key: "MOB-42", Title: "[MOB-42] x", Base: "release-26.48", State: JiraPreparing}
	plan, _ := json.Marshal([]PlannedWrite{transitionWrite(), fixVersionWrite()})
	foreign, _ := json.Marshal([]PlannedWrite{{Tool: "transitionJiraIssue", Summary: "s",
		Args: map[string]any{"cloudId": jiraCloudID, "issueIdOrKey": "MOB-1", "transitionId": "1"}}})
	cases := []struct {
		name, body string
		want       JiraState
		writes     int
	}{
		{"ready", `{"status":"ready","summary":"In Development → Done","writes":` + string(plan) + `}`, JiraReady, 2},
		{"nothing", `{"status":"nothing","summary":"already Done"}`, JiraDone, 0},
		{"ready but empty", `{"status":"ready","summary":"s","writes":[]}`, JiraDone, 0},
		{"plan for another ticket", `{"status":"ready","summary":"s","writes":` + string(foreign) + `}`, JiraFailed, 0},
		{"old pending-id plan", `{"status":"ready","summary":"s","writes":[{"id":"pw1","summary":"?"}]}`, JiraFailed, 0},
		{"failed", `{"status":"failed","summary":"no such issue"}`, JiraFailed, 0},
		{"unparseable", `I could not do it`, JiraFailed, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			a := newTestApp(dir)
			t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, c.body))
			got := a.PrepareJira(base, now)
			if got.State != c.want || len(got.Writes) != c.writes {
				t.Fatalf("state %s with %d writes, want %s with %d: %+v", got.State, len(got.Writes), c.want, c.writes, got)
			}
			if (got.State == JiraReady) != (got.PreparedAt == now.Format(time.RFC3339)) {
				t.Errorf("PreparedAt %q must be stamped exactly when ready", got.PreparedAt)
			}
			if got.State == JiraFailed && got.Summary == "" {
				t.Errorf("a failure needs a reason")
			}
			env := readStubEnv(t, dir, "prepare")
			for _, want := range []string{"PANOPTICON_JIRA_KEY=MOB-42", "PANOPTICON_JIRA_PREDICTED=\n", "PANOPTICON_JIRA_GUARD_PHASE=prepare"} {
				if !strings.Contains(env, want) {
					t.Errorf("stub env missing %q (a release-branch merge has no prediction):\n%s", want, env)
				}
			}
		})
	}
}

func TestApplyJira(t *testing.T) {
	u := JiraUpdate{PR: 42, Key: "MOB-42", State: JiraApplying, Writes: []PlannedWrite{transitionWrite(), fixVersionWrite()}}
	for body, want := range map[string]JiraState{
		`{"status":"done","summary":"MOB-42 → Done, fix 26.49.0"}`:     JiraDone,
		`{"status":"failed","summary":"transition 791 not available"}`: JiraFailed,
		`nope`: JiraFailed,
	} {
		dir := t.TempDir()
		a := newTestApp(dir)
		t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, body))
		got := a.ApplyJira(u)
		if got.State != want || got.Writes != nil {
			t.Errorf("%s: got %s with writes %v, want %s and the plan dropped", body, got.State, got.Writes, want)
		}
		env := readStubEnv(t, dir, "apply")
		var plan []PlannedWrite
		for _, line := range strings.Split(env, "\n") {
			if v, ok := strings.CutPrefix(line, jiraGuardPlanEnv+"="); ok {
				_ = json.Unmarshal([]byte(v), &plan)
			}
		}
		if len(plan) != 2 || validatePlan("MOB-42", plan) != nil || !strings.Contains(env, jiraGuardPhaseEnv+"=apply") {
			t.Errorf("the guard must receive exactly the approved plan:\n%s", env)
		}
	}
	// An invalid plan never reaches a session.
	dir := t.TempDir()
	a := newTestApp(dir)
	t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, `{"status":"done"}`))
	bad := u
	bad.Writes = []PlannedWrite{{Summary: "old pending id"}}
	if got := a.ApplyJira(bad); got.State != JiraFailed {
		t.Errorf("an invalid plan must fail without running, got %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "env-apply")); err == nil {
		t.Errorf("an invalid plan must not start an apply session")
	}
}

// TestAutoJira: the auto session's outcome. Writes that ran make the update done; a write
// that did not go through falls back to approval as a validated plan of only that write.
func TestAutoJira(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	base := JiraUpdate{PR: 42, Key: "MOB-42", Title: "[MOB-42] x", Base: "develop", State: JiraPreparing}
	held, _ := json.Marshal([]PlannedWrite{fixVersionWrite()})
	foreign, _ := json.Marshal([]PlannedWrite{{Tool: "transitionJiraIssue", Summary: "s",
		Args: map[string]any{"cloudId": jiraCloudID, "issueIdOrKey": "MOB-1", "transitionId": "1"}}})
	cases := []struct {
		name, body string
		want       JiraState
		writes     int
		summary    string
	}{
		{"done", `{"status":"done","summary":"In Development → Done, fix 26.49.0"}`, JiraDone, 0, "In Development → Done"},
		{"nothing", `{"status":"nothing","summary":"already Done"}`, JiraDone, 0, "already Done"},
		{"held: falls back to approval", `{"status":"held","summary":"moved to Done; fix version held","writes":` + string(held) + `}`, JiraReady, 1, "needs your approval: moved to Done"},
		{"held, but no writes listed", `{"status":"held","summary":"s","writes":[]}`, JiraFailed, 0, "check MOB-42"},
		{"held write for another ticket", `{"status":"held","summary":"s","writes":` + string(foreign) + `}`, JiraFailed, 0, "not one panopticon allows"},
		{"a plan is not an auto outcome", `{"status":"ready","writes":` + string(held) + `}`, JiraFailed, 0, "status ready"},
		{"failed", `{"status":"failed","summary":"no such issue"}`, JiraFailed, 0, "no such issue"},
		{"unparseable", `I could not do it`, JiraFailed, 0, "could not parse"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			a := newTestApp(dir)
			t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, c.body))
			got := a.AutoJira(base, now)
			if got.State != c.want || len(got.Writes) != c.writes || !strings.Contains(got.Summary, c.summary) {
				t.Fatalf("got %s with %d writes (%q), want %s with %d (%q)", got.State, len(got.Writes), got.Summary, c.want, c.writes, c.summary)
			}
			if (got.State == JiraReady) != (got.PreparedAt == now.Format(time.RFC3339)) {
				t.Errorf("PreparedAt %q must be stamped exactly when it falls back to approval", got.PreparedAt)
			}
			if got.State == JiraReady && validatePlan("MOB-42", got.Writes) != nil {
				t.Errorf("a fallback plan must be valid: %+v", got.Writes)
			}
			env := readStubEnv(t, dir, "auto")
			for _, want := range []string{jiraGuardPhaseEnv + "=auto", jiraGuardKeyEnv + "=MOB-42", jiraGuardPlanEnv + "=null"} {
				if !strings.Contains(env, want) {
					t.Errorf("stub env missing %q:\n%s", want, env)
				}
			}
		})
	}
}

// TestRunJiraFollowsSetting: the first session is auto by default (an unset or
// unrecognized setting included) and prepare only under "approve".
func TestRunJiraFollowsSetting(t *testing.T) {
	u := JiraUpdate{PR: 42, Key: "MOB-42", State: JiraPreparing}
	for setting, phase := range map[string]string{"": "auto", "auto": "auto", "approve": "prepare"} {
		dir := t.TempDir()
		a := newTestApp(dir)
		a.JiraApproval = setting
		t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, `{"status":"nothing","summary":"already Done"}`))
		if got := a.RunJira(u, time.Now()); got.State != JiraDone {
			t.Errorf("%q: %+v", setting, got)
		}
		readStubEnv(t, dir, phase)
		other := map[string]string{"auto": "prepare", "prepare": "auto"}[phase]
		if _, err := os.Stat(filepath.Join(dir, "env-"+other)); err == nil {
			t.Errorf("%q must run only the %s session, but %s ran too", setting, phase, other)
		}
	}
}

// TestJiraSessionsArgv: every session runs haiku headless behind the guard hook, prepare
// and auto with confirm denied outright, and the claude -p reply is the status when no stub file
// is written.
func TestJiraSessionsArgv(t *testing.T) {
	t.Setenv("PANOPTICON_JIRA_CMD", "")
	guard := installFakeGuard(t, `cat >/dev/null; echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"x"}}'`)
	bin := t.TempDir()
	argv := filepath.Join(bin, "argv")
	sh := "#!/bin/bash\nprintf '%s\\0' \"$@\" > " + argv + "\n" +
		`echo '{"type":"result","result":"Done.\n{\"status\":\"done\",\"summary\":\"ok\"}","session_id":"s"}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := newTestApp(t.TempDir())
	u := JiraUpdate{PR: 42, Key: "MOB-42", URL: "https://x/pull/42", Title: "[MOB-42] t", Base: "develop",
		Writes: []PlannedWrite{transitionWrite()}}

	flag := func(args []string, name string) string {
		for i, s := range args {
			if s == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	read := func() []string {
		b, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	}
	checkGuard := func(args []string) {
		t.Helper()
		var s struct {
			Hooks struct {
				Pre []struct {
					Matcher string
					Hooks   []struct{ Type, Command string }
				} `json:"PreToolUse"`
			}
		}
		if err := json.Unmarshal([]byte(flag(args, "--settings")), &s); err != nil || len(s.Hooks.Pre) != 1 ||
			s.Hooks.Pre[0].Matcher != ".*" || len(s.Hooks.Pre[0].Hooks) != 1 ||
			s.Hooks.Pre[0].Hooks[0].Command != shellQuote(guard)+" __jira-guard" {
			t.Errorf("the guard hook must cover every tool: %q (%v)", flag(args, "--settings"), err)
		}
	}

	if got := a.ApplyJira(u); got.State != JiraDone {
		t.Fatalf("reply fallback: %+v", got)
	}
	args := read()
	checkGuard(args)
	if flag(args, "--model") != "haiku" || !strings.Contains(flag(args, "--allowedTools"), barndoorConfirm) {
		t.Errorf("apply argv = %q", args)
	}
	if p := flag(args, "-p"); !strings.Contains(p, `"transitionId":"791"`) || !strings.Contains(p, "MOB-42") {
		t.Errorf("apply prompt must spell out the approved write: %q", p)
	}

	a.PrepareJira(u, time.Now())
	args = read()
	checkGuard(args)
	tools := flag(args, "--allowedTools")
	if flag(args, "--model") != "haiku" || strings.Contains(tools, "confirm") || flag(args, "--disallowedTools") != barndoorConfirm {
		t.Errorf("prepare must run haiku with confirm denied outright: %q", args)
	}
	p := flag(args, "-p")
	for _, want := range []string{"MOB-42", jiraServerID, jiraCloudID, "READ-ONLY", "Do NOT run any write", "no predicted release"} {
		if !strings.Contains(p, want) {
			t.Errorf("prepare prompt missing %q", want)
		}
	}

	a.AutoJira(u, time.Now())
	args = read()
	checkGuard(args)
	tools = flag(args, "--allowedTools")
	if flag(args, "--model") != "haiku" || strings.Contains(tools, "confirm") || flag(args, "--disallowedTools") != barndoorConfirm {
		t.Errorf("auto must run haiku with confirm denied outright, so a held write waits for approval: %q", args)
	}
	p = flag(args, "-p")
	for _, want := range []string{"MOB-42", jiraServerID, jiraCloudID, "call transitionJiraIssue", "do NOT confirm it", "no predicted release"} {
		if !strings.Contains(p, want) {
			t.Errorf("auto prompt missing %q", want)
		}
	}
	if strings.Contains(p, "READ-ONLY") {
		t.Errorf("the auto session gets the auto prompt, not prepare's")
	}
}

func TestJiraPreparePromptFixVersion(t *testing.T) {
	u := JiraUpdate{Key: "MOB-5", Base: "develop"}
	p := jiraPreparePrompt(u, "26.49.0")
	for _, want := range []string{`"MOB"`, `"26.49.0"`, "fixVersions is EMPTY", "exactly one", `"fixVersions":[{"id"`} {
		if !strings.Contains(p, want) {
			t.Errorf("prepare prompt with a prediction missing %q", want)
		}
	}
	if p := jiraPreparePrompt(u, ""); strings.Contains(p, "fixVersions is EMPTY") || !strings.Contains(p, "leave the Fix Version alone") {
		t.Errorf("without a prediction the prompt must not ask for a Fix Version")
	}
	if p := jiraAutoPrompt(u, ""); strings.Contains(p, "fixVersions is EMPTY") || !strings.Contains(p, "leave the Fix Version alone") {
		t.Errorf("without a prediction the auto prompt must not ask for a Fix Version")
	}
	p = jiraAutoPrompt(u, "26.49.0")
	for _, want := range []string{"fixVersions is EMPTY", `call editJiraIssue with args`, `call transitionJiraIssue with args`, "do NOT confirm it", `"status":"held"`} {
		if !strings.Contains(p, want) {
			t.Errorf("auto prompt missing %q", want)
		}
	}
}

// pollMergeSetup runs start with SELF #1 ([MOB-1]) and OTHERS #2 open, then points the
// collector at a tick where both are gone and the disposition check reports them merged.
// It returns the app for the poll and a marker path that any Jira session would create.
func pollMergeSetup(t *testing.T) (*App, string) {
	t.Helper()
	dir, fixtures := t.TempDir(), t.TempDir()
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "tester", "" }
	t.Cleanup(func() { ghLogin = oldLogin })
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_REPO", "")
	t.Setenv("PANOPTICON_NOTIFY", "0")
	marker := filepath.Join(fixtures, "jira-session-ran")
	t.Setenv("PANOPTICON_JIRA_CMD", "touch "+marker)

	open := `{"generatedAt":"t0","prs":[` +
		`{"number":1,"authoredByMe":true,"title":"[MOB-1] mine","url":"https://gh/1","rd":"REVIEW_REQUIRED","ms":"CLEAN","fails":[]},` +
		`{"number":2,"authoredByMe":false,"title":"[MOB-2] theirs","url":"https://gh/2"}]}`
	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+writeFile(t, fixtures, "open.json", open))
	a := NewApp(false, false)
	a.Out, a.Err = &bytes.Buffer{}, &bytes.Buffer{}
	if code := a.RunStart([]string{"--repo", "acme/widgets"}); code != 0 {
		t.Fatalf("start exit %d: %s", code, a.Err)
	}

	t.Setenv("PANOPTICON_COLLECT_CMD", "cat "+writeFile(t, fixtures, "gone.json", `{"generatedAt":"t1","prs":[]}`))
	t.Setenv("PANOPTICON_DISPOSITION_CMD",
		`echo '{"number":'$PANOPTICON_PR_NUMBER',"title":"[MOB-'$PANOPTICON_PR_NUMBER'] x","url":"u","disposition":"merged","base":"develop"}'`)
	a = NewApp(false, false)
	a.Out, a.Err = &bytes.Buffer{}, &bytes.Buffer{}
	return a, marker
}

// TestPollRecordsMergedForWatch: a merge that cron's poll detects (and then prunes from
// state.json) is recorded for the next watch to prepare; poll itself starts no session.
func TestPollRecordsMergedForWatch(t *testing.T) {
	a, marker := pollMergeSetup(t)
	if code := a.RunPoll(nil); code != 0 {
		t.Fatalf("poll exit %d: %s", code, a.Err)
	}
	s := a.LoadJira()
	if u, ok := s.Get(1); !ok || u.State != JiraPreparing || u.Key != "MOB-1" || u.Base != "develop" {
		t.Errorf("SELF #1 should be recorded as preparing: %+v", u)
	}
	if _, ok := s.Get(2); ok {
		t.Errorf("an OTHERS merge must not be recorded")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("poll must not start a Jira session (approval needs watch)")
	}
	if !strings.Contains(a.Out.(*bytes.Buffer).String(), "Jira: 1 merged PR(s) recorded") {
		t.Errorf("poll should log the recorded merge: %s", a.Out)
	}
	if _, kept := a.ReadStored()["1"]; kept {
		t.Errorf("the merged PR should be pruned from state.json once recorded")
	}
	if re := a.LoadJira().Reconcile(); len(re) != 1 || re[0].PR != 1 {
		t.Errorf("the next watch's reconcile should prepare #1, got %+v", re)
	}
}

// TestPollKeepsStateWhenJiraRecordFails: if the record cannot be saved, state.json is
// left as it was so the next poll detects the merge again instead of losing it.
func TestPollKeepsStateWhenJiraRecordFails(t *testing.T) {
	a, _ := pollMergeSetup(t)
	// A read-only PANOPTICON_DIR: jira.json reads as absent, but its save cannot create
	// its temp file. (A corrupt jira.json would be refused earlier, by CheckStores.)
	if err := os.Chmod(a.Dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(a.Dir, 0o755) })
	if code := a.RunPoll(nil); code != 1 {
		t.Fatalf("poll should fail when the Jira record cannot be saved, got %d", code)
	}
	if !strings.Contains(a.Err.(*bytes.Buffer).String(), "could not record merged PRs for Jira") {
		t.Errorf("stderr should explain: %s", a.Err)
	}
	if _, kept := a.ReadStored()["1"]; !kept {
		t.Errorf("state.json must keep #1 so the merge is detected again")
	}
}

// TestJiraParseFailureHasOwnErrorFile: an unparseable Jira session is stashed in
// jira-<n>-last-error.txt, leaving a fix job's job-<n>-last-error.txt for the same PR alone.
func TestJiraParseFailureHasOwnErrorFile(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	jobErr := writeFile(t, dir, "job-42-last-error.txt", "the fix job's error")
	t.Setenv("PANOPTICON_JIRA_CMD", "echo 'no status here'")
	u := a.PrepareJira(JiraUpdate{PR: 42, Key: "MOB-42", State: JiraPreparing}, time.Now())
	if u.State != JiraFailed || !strings.Contains(u.Summary, "jira-42-last-error.txt") {
		t.Fatalf("want a failure naming the Jira error file, got %+v", u)
	}
	b, err := os.ReadFile(filepath.Join(dir, "jira-42-last-error.txt"))
	if err != nil || !strings.Contains(string(b), "no status here") || !strings.Contains(string(b), "jira #42 prepare") {
		t.Errorf("Jira error file = %q (%v)", b, err)
	}
	if b, _ := os.ReadFile(jobErr); string(b) != "the fix job's error" {
		t.Errorf("the fix job's error file was overwritten: %q", b)
	}
}
