package core

import (
	"bytes"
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

func TestJiraStorePersistAndCheck(t *testing.T) {
	a := newTestApp(t.TempDir())
	if got := a.LoadJira(); len(got.Updates) != 0 {
		t.Fatalf("absent file should load empty, got %+v", got)
	}
	s := a.LoadJira()
	s.Put(JiraUpdate{PR: 9, Key: "MOB-9", State: JiraReady, Writes: []PendingWrite{{ID: "pw1", Summary: "move"}}})
	if err := a.SaveJira(s); err != nil {
		t.Fatal(err)
	}
	if u, ok := a.LoadJira().Get(9); !ok || len(u.Writes) != 1 || u.Writes[0].ID != "pw1" {
		t.Errorf("round trip lost the update: %+v", u)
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
	s.Put(JiraUpdate{PR: 2, Key: "MOB-2", State: JiraConfirming, Writes: []PendingWrite{{ID: "x"}}})
	s.Put(JiraUpdate{PR: 3, Key: "MOB-3", State: JiraReady, Writes: []PendingWrite{{ID: "y"}}})
	re := s.Reconcile()
	if len(re) != 1 || re[0].PR != 1 {
		t.Errorf("reprepare = %+v, want only #1", re)
	}
	if u, _ := s.Get(2); u.State != JiraFailed || u.Writes != nil || !strings.Contains(u.Summary, "MOB-2") {
		t.Errorf("an interrupted confirm must fail and drop its writes: %+v", u)
	}
	if u, _ := s.Get(3); u.State != JiraReady || len(u.Writes) != 1 {
		t.Errorf("a ready update must survive a restart: %+v", u)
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
	cases := []struct {
		name, body string
		want       JiraState
		writes     int
	}{
		{"ready", `{"status":"ready","summary":"In Review → Done","writes":[{"id":"pw1","summary":"transition"},{"id":"pw2","summary":"fix version"}]}`, JiraReady, 2},
		{"nothing", `{"status":"nothing","summary":"already Done"}`, JiraDone, 0},
		{"ready but empty", `{"status":"ready","summary":"s","writes":[]}`, JiraDone, 0},
		{"blank id", `{"status":"ready","summary":"s","writes":[{"id":" ","summary":"?"}]}`, JiraFailed, 0},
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
			if !strings.Contains(env, "PANOPTICON_JIRA_KEY=MOB-42") || !strings.Contains(env, "PANOPTICON_JIRA_PREDICTED=\n") {
				t.Errorf("stub env (a release-branch merge has no prediction):\n%s", env)
			}
		})
	}
}

func TestConfirmJira(t *testing.T) {
	u := JiraUpdate{PR: 42, Key: "MOB-42", State: JiraConfirming,
		Writes: []PendingWrite{{ID: "pw1", Summary: "t"}, {ID: "pw2", Summary: "f"}}}
	for body, want := range map[string]JiraState{
		`{"status":"done","summary":"MOB-42 → Done, fix 26.49.0"}`: JiraDone,
		`{"status":"failed","summary":"pw2 expired"}`:              JiraFailed,
		`nope`: JiraFailed,
	} {
		dir := t.TempDir()
		a := newTestApp(dir)
		t.Setenv("PANOPTICON_JIRA_CMD", jiraStub(dir, body))
		got := a.ConfirmJira(u)
		if got.State != want || got.Writes != nil {
			t.Errorf("%s: got %s with writes %v, want %s and the single-use ids dropped", body, got.State, got.Writes, want)
		}
		if env := readStubEnv(t, dir, "confirm"); !strings.Contains(env, "PANOPTICON_JIRA_WRITES=pw1 pw2") {
			t.Errorf("confirm must receive exactly the approved ids:\n%s", env)
		}
	}
}

// TestJiraSessionsArgv: both sessions run haiku headless, the prepare session cannot
// confirm, the confirm session can do nothing but confirm, and the claude -p envelope
// is a status fallback when no status file is written.
func TestJiraSessionsArgv(t *testing.T) {
	t.Setenv("PANOPTICON_JIRA_CMD", "")
	bin := t.TempDir()
	argv := filepath.Join(bin, "argv")
	sh := "#!/bin/bash\nprintf '%s\\0' \"$@\" > " + argv + "\n" +
		`echo '{"type":"result","result":"{\"status\":\"done\",\"summary\":\"ok\"}","session_id":"s"}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := newTestApp(t.TempDir())
	u := JiraUpdate{PR: 5, Key: "MOB-5", URL: "https://x/pull/5", Title: "[MOB-5] t", Base: "develop",
		Writes: []PendingWrite{{ID: "pw-a", Summary: "move to Done"}}}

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

	if got := a.ConfirmJira(u); got.State != JiraDone {
		t.Fatalf("envelope fallback: %+v", got)
	}
	args := read()
	if flag(args, "--model") != "haiku" || flag(args, "--allowedTools") != barndoorConfirm ||
		flag(args, "--disallowedTools") != barndoorExecute {
		t.Errorf("confirm argv = %q", args)
	}
	if p := flag(args, "-p"); !strings.Contains(p, "pw-a") || !strings.Contains(p, "MOB-5") {
		t.Errorf("confirm prompt must name the approved id and ticket: %q", p)
	}

	a.PrepareJira(u, time.Now())
	args = read()
	tools := flag(args, "--allowedTools")
	if flag(args, "--model") != "haiku" || !strings.Contains(tools, barndoorExecute) || strings.Contains(tools, "confirm") ||
		flag(args, "--disallowedTools") != barndoorConfirm {
		t.Errorf("prepare must run haiku with execute, and with confirm denied outright: %q", args)
	}
	p := flag(args, "-p")
	for _, want := range []string{"MOB-5", jiraServerID, jiraCloudID, "Do NOT confirm", "no predicted release"} {
		if !strings.Contains(p, want) {
			t.Errorf("prepare prompt missing %q", want)
		}
	}
}

func TestJiraPreparePromptFixVersion(t *testing.T) {
	u := JiraUpdate{Key: "MOB-5", Base: "develop"}
	p := jiraPreparePrompt(u, "26.49.0")
	for _, want := range []string{`"MOB"`, `"26.49.0"`, "fixVersions is EMPTY", "exactly one"} {
		if !strings.Contains(p, want) {
			t.Errorf("prepare prompt with a prediction missing %q", want)
		}
	}
	if strings.Contains(jiraPreparePrompt(u, ""), "getJiraProjectVersions") {
		t.Errorf("without a prediction the prompt must not ask to set a Fix Version")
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
