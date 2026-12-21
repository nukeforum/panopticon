package core

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// ---- interval parsing ------------------------------------------------------

func TestParseInterval(t *testing.T) {
	cases := map[string]int{
		"":     600,
		"600":  600,
		"30s":  60,   // clamped up from 30
		"45":   60,   // clamped up
		"90":   90,   // raw seconds
		"10m":  600,  // 600s
		"1h":   3600, // 3600s
		"2h":   3600, // clamped down from 7200
		"5000": 3600, // clamped down
		"abc":  600,  // garbage -> default
		"0":    60,   // clamped up
	}
	for in, want := range cases {
		if got := ParseInterval(in); got != want {
			t.Errorf("ParseInterval(%q)=%d want %d", in, got, want)
		}
	}
}

// ---- repo resolution / precedence -----------------------------------------

func TestValidRepo(t *testing.T) {
	valid := []string{"acme/widgets", "a/b/c", "o/n"}
	invalid := []string{"", "?", "/x", "x/", "noslash", "/"}
	for _, r := range valid {
		if !ValidRepo(r) {
			t.Errorf("ValidRepo(%q) = false, want true", r)
		}
	}
	for _, r := range invalid {
		if ValidRepo(r) {
			t.Errorf("ValidRepo(%q) = true, want false", r)
		}
	}
}

func TestRepoPrecedence(t *testing.T) {
	oldView := ghRepoView
	ghRepoView = func() string { return "cwd/repo" }
	defer func() { ghRepoView = oldView }()

	t.Setenv("PANOPTICON_REPO", "")
	if got := ResolveRepoStart("arg/repo"); got != "arg/repo" {
		t.Errorf("start arg precedence: got %q", got)
	}
	t.Setenv("PANOPTICON_REPO", "env/repo")
	if got := ResolveRepoStart(""); got != "env/repo" {
		t.Errorf("start env precedence: got %q", got)
	}
	t.Setenv("PANOPTICON_REPO", "")
	if got := ResolveRepoStart(""); got != "cwd/repo" {
		t.Errorf("start cwd fallback: got %q", got)
	}
	// pinned: arg > env > config; never cwd.
	if got := ResolveRepoPinned("arg/repo", "cfg/repo"); got != "arg/repo" {
		t.Errorf("pinned arg precedence: got %q", got)
	}
	t.Setenv("PANOPTICON_REPO", "env/repo")
	if got := ResolveRepoPinned("", "cfg/repo"); got != "env/repo" {
		t.Errorf("pinned env precedence: got %q", got)
	}
	t.Setenv("PANOPTICON_REPO", "")
	if got := ResolveRepoPinned("", "cfg/repo"); got != "cfg/repo" {
		t.Errorf("pinned config fallback: got %q", got)
	}
}

// ---- collector pipeline ----------------------------------------------------

// ---- derive ----------------------------------------------------------------

func ptr(s string) *string { return &s }

func deriveJSON(t *testing.T, facts Facts, stored PriorState, mc []DispRec) RenderModel {
	t.Helper()
	return Derive(facts, stored, mc)
}

func TestDeriveTable1DraftAndFlags(t *testing.T) {
	f := Facts{
		GeneratedAt: "2026-08-13T00:00:00Z",
		PRs: []PRFact{{
			Number: 10, AuthoredByMe: true, Title: "Draft PR", URL: "u10",
			IsDraft: true, RD: "APPROVED", MS: "CLEAN", C: 1, R: 1,
			Fails: []string{"ci-x"}, Stale: true,
		}},
	}
	rm := deriveJSON(t, f, PriorState{}, nil) // isNew -> changed
	if len(rm.Table1) != 1 {
		t.Fatalf("table1 len=%d", len(rm.Table1))
	}
	r := rm.Table1[0]
	if !r.Draft || !r.Changed || r.Review != "✅" || r.Merge != "🟢" || r.Flags != "🕒 ❌" {
		t.Errorf("row=%+v", r)
	}
	if len(rm.Notifications) != 1 || rm.Notifications[0].Emoji != "🆕" || rm.Notifications[0].Message != "opened" {
		t.Errorf("notifs=%+v", rm.Notifications)
	}
}

// TestDeriveTable1SortByMostRecentActivity: Table 1 (SELF) rows order by the
// later of myLastActivityAt/latestOthersActivityAt, descending — not by PR
// number — so the PR someone just commented on floats to the top.
func TestDeriveTable1SortByMostRecentActivity(t *testing.T) {
	f := Facts{
		PRs: []PRFact{
			{Number: 1, AuthoredByMe: true, Title: "oldest", URL: "u1", MyLastActivityAt: ptr("2026-08-01T00:00:00Z")},
			{Number: 2, AuthoredByMe: true, Title: "newest", URL: "u2", LatestOthersActivityAt: ptr("2026-08-03T00:00:00Z")},
			{Number: 3, AuthoredByMe: true, Title: "middle", URL: "u3", MyLastActivityAt: ptr("2026-08-02T00:00:00Z")},
			{Number: 4, AuthoredByMe: true, Title: "no-activity", URL: "u4"},
		},
	}
	rm := Derive(f, PriorState{}, nil)
	var order []int
	for _, r := range rm.Table1 {
		order = append(order, r.Number)
	}
	want := []int{2, 3, 1, 4} // newest activity first; no-activity (empty) sorts last
	if len(order) != len(want) {
		t.Fatalf("table1 order=%v want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("table1 order=%v want %v", order, want)
			break
		}
	}
}

func TestReviewGlyphPrecedence(t *testing.T) {
	cases := []struct {
		rd      string
		waiting bool
		want    string
	}{
		{"APPROVED", true, "✅"},          // decision beats waitingFeedback
		{"CHANGES_REQUESTED", true, "🔴"}, // decision beats waitingFeedback
		{"", true, "✉️"},                 // waiting beats "none"
		{"REVIEW_REQUIRED", true, "✉️"},  // waiting beats awaiting-review
		{"REVIEW_REQUIRED", false, "👀"},  // awaiting review
		{"", false, "👀"},                 // none -> awaiting review (no ⚪)
	}
	for _, c := range cases {
		if got := reviewGlyph(c.rd, c.waiting); got != c.want {
			t.Errorf("reviewGlyph(%q,%v)=%q want %q", c.rd, c.waiting, got, c.want)
		}
	}
}

func TestDeriveWaitingFeedbackGlyphAndPersist(t *testing.T) {
	f := Facts{PRs: []PRFact{{
		Number: 15, AuthoredByMe: true, Title: "pending", URL: "u", RD: "", MS: "BLOCKED",
		WaitingFeedback: true,
	}}}
	rm := deriveJSON(t, f, PriorState{}, nil)
	if rm.Table1[0].Review != "✉️" {
		t.Errorf("expected ✉️ waiting-feedback glyph, got %q", rm.Table1[0].Review)
	}
	b, _ := json.Marshal(rm.State["15"])
	if !strings.Contains(string(b), `"waitingFeedback":true`) {
		t.Errorf("state should persist waitingFeedback: %s", b)
	}
}

func TestDeriveMembershipResponsesCommits(t *testing.T) {
	f := Facts{
		PRs: []PRFact{
			{Number: 20, AuthoredByMe: true, Title: "self", URL: "u20",
				MyLastActivityAt: ptr("2026-08-01T00:00:00Z"), LatestOthersActivityAt: ptr("2026-08-02T00:00:00Z")},
			{Number: 21, AuthoredByMe: false, Title: "other", URL: "u21",
				MyLastActivityAt: ptr("2026-08-01T00:00:00Z"), LastCommitAt: ptr("2026-08-03T00:00:00Z")},
		},
	}
	rm := deriveJSON(t, f, PriorState{}, nil)
	if len(rm.Responses) != 1 || rm.Responses[0].Number != 20 || !rm.Responses[0].New {
		t.Errorf("responses=%+v", rm.Responses)
	}
	if len(rm.Commits) != 1 || rm.Commits[0].Number != 21 || !rm.Commits[0].New {
		t.Errorf("commits=%+v", rm.Commits)
	}
	// commitNew should yield a 🔁 notification
	found := false
	for _, n := range rm.Notifications {
		if n.Number == 21 && n.Emoji == "🔁" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 🔁 notif, got %+v", rm.Notifications)
	}
}

func TestDeriveUnknownMSPreservation(t *testing.T) {
	f := Facts{PRs: []PRFact{{Number: 30, AuthoredByMe: true, Title: "t", URL: "u", RD: "", MS: "UNKNOWN"}}}
	stored := PriorState{"30": {MS: "BLOCKED"}}
	rm := deriveJSON(t, f, stored, nil)
	if rm.Table1[0].Merge != "⛔" {
		t.Errorf("expected preserved BLOCKED (⛔), got %q", rm.Table1[0].Merge)
	}
	// effMs == prior -> no ms-change notification
	for _, n := range rm.Notifications {
		if strings.Contains(n.Message, "merge") || n.Emoji == "⛔" {
			t.Errorf("unexpected merge notif: %+v", n)
		}
	}
	// persisted ms is the preserved value
	b, _ := json.Marshal(rm.State["30"])
	if !strings.Contains(string(b), `"ms":"BLOCKED"`) {
		t.Errorf("state ms not preserved: %s", b)
	}
}

func TestDeriveSteadyStateSilent(t *testing.T) {
	f := Facts{PRs: []PRFact{{Number: 40, AuthoredByMe: true, Title: "t", URL: "u", RD: "APPROVED", MS: "CLEAN", C: 2, R: 3}}}
	baseline := Derive(f, PriorState{}, nil)
	prior := StateToPrior(baseline.State)
	rm := Derive(f, prior, nil)
	if len(rm.Notifications) != 0 {
		t.Errorf("steady state should be silent, got %+v", rm.Notifications)
	}
	if rm.Table1[0].Changed {
		t.Errorf("steady state row should not be changed")
	}
}

func TestDeriveModelEmptyNotificationsStillFires(t *testing.T) {
	// rd flip with model notifications = [] must still produce a CLI notification.
	f := Facts{
		Notifications: []Notif{}, // model gives nothing
		PRs:           []PRFact{{Number: 50, AuthoredByMe: true, Title: "t", URL: "u", RD: "APPROVED", MS: "CLEAN"}},
	}
	stored := PriorState{"50": {RD: "REVIEW_REQUIRED", MS: "CLEAN"}}
	rm := Derive(f, stored, nil)
	if len(rm.Notifications) != 1 || rm.Notifications[0].Emoji != "✅" || rm.Notifications[0].Message != "approved" {
		t.Errorf("expected CLI-derived ✅ approved, got %+v", rm.Notifications)
	}
}

func TestDeriveModelMessageOverride(t *testing.T) {
	f := Facts{
		Notifications: []Notif{{Number: 60, Message: "approved by alice"}},
		PRs:           []PRFact{{Number: 60, AuthoredByMe: true, Title: "t", URL: "u", RD: "APPROVED", MS: "CLEAN"}},
	}
	stored := PriorState{"60": {RD: "REVIEW_REQUIRED", MS: "CLEAN"}}
	rm := Derive(f, stored, nil)
	if len(rm.Notifications) != 1 || rm.Notifications[0].Message != "approved by alice" {
		t.Errorf("model message override failed: %+v", rm.Notifications)
	}
}

func TestDeriveMergedClosedPruneAndNotify(t *testing.T) {
	f := Facts{PRs: []PRFact{{Number: 70, AuthoredByMe: true, Title: "kept", URL: "u70"}}}
	mc := []DispRec{{Number: 99, Title: "gone", URL: "u99", Disposition: "merged"}}
	rm := Derive(f, PriorState{"70": {}, "99": {}}, mc)
	if _, ok := rm.State["99"]; ok {
		t.Errorf("merged PR 99 should be pruned from state")
	}
	if len(rm.MergedClosed) != 1 || rm.MergedClosed[0].Emoji != "🔀" {
		t.Errorf("mergedClosed=%+v", rm.MergedClosed)
	}
	found := false
	for _, n := range rm.Notifications {
		if n.Number == 99 && n.Emoji == "🔀" && n.Message == "merged" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 🔀 merged notif, got %+v", rm.Notifications)
	}
}

func TestDeriveStateShapeMinusTitleURL(t *testing.T) {
	f := Facts{PRs: []PRFact{
		{Number: 80, AuthoredByMe: true, Title: "t", URL: "u", RD: "APPROVED", MS: "CLEAN"},
		{Number: 81, AuthoredByMe: false, Title: "t2", URL: "u2", MyLastActivityAt: ptr("x")},
	}}
	rm := Derive(f, PriorState{}, nil)
	self, _ := json.Marshal(rm.State["80"])
	other, _ := json.Marshal(rm.State["81"])
	for _, s := range []string{string(self), string(other)} {
		if strings.Contains(s, `"title"`) || strings.Contains(s, `"url"`) {
			t.Errorf("state record leaked title/url: %s", s)
		}
	}
	if !strings.Contains(string(self), `"responseSinceMyComment"`) || !strings.Contains(string(self), `"isDraft"`) {
		t.Errorf("self state missing fields: %s", self)
	}
	if !strings.Contains(string(other), `"commitsSinceMyComment"`) {
		t.Errorf("other state missing commitsSinceMyComment: %s", other)
	}
}

// ---- notifications ---------------------------------------------------------

func TestDryRunLines(t *testing.T) {
	n := Notification{Subtitle: "✅ #1 approved", Message: "My PR", URL: "https://x", Group: "1"}
	tn := terminalNotifier{}.DryRun(n)
	if !strings.Contains(tn, `terminal-notifier -title "Panopticon" -subtitle "✅ #1 approved"`) ||
		!strings.Contains(tn, `-open "https://x" -group "panopticon-1"`) {
		t.Errorf("terminal-notifier dry line wrong: %s", tn)
	}
	os := osascriptNotifier{}.DryRun(Notification{Subtitle: "sub", Message: "msg"})
	if !strings.Contains(os, `osascript -e 'display notification "msg" with title "Panopticon" subtitle "sub"'`) {
		t.Errorf("osascript dry line wrong: %s", os)
	}
	none := noNotifier{}.DryRun(Notification{Subtitle: "sub", Message: "msg"})
	if !strings.Contains(none, "(no notifier) sub — msg") {
		t.Errorf("no-notifier dry line wrong: %s", none)
	}
	rex := (&RexNotifier{}).DryRun(Notification{Subtitle: "a;b", Message: "m"})
	if !strings.Contains(rex, `rex OSC 777 title "a,b" body "m"`) {
		t.Errorf("rex dry line wrong: %s", rex)
	}
}

func TestFireNotificationsDryRun(t *testing.T) {
	var buf bytes.Buffer
	a := &App{Out: &buf, Notifier: terminalNotifier{}, NotifyEnabled: false}
	rm := RenderModel{Notifications: []Notif{{Emoji: "🆕", Number: 5, Title: "New", URL: "u", Message: "opened"}}}
	a.FireNotifications(rm)
	if !strings.Contains(buf.String(), `-subtitle "🆕 #5 opened"`) || !strings.Contains(buf.String(), `-group "panopticon-5"`) {
		t.Errorf("fire dry-run output: %s", buf.String())
	}
}

// TestNotifyJobNeedsInputDryRun: a job blocked on needs_input fires its own OS
// notification (distinct group "job-<n>" so it doesn't collapse with PR
// notifications), carrying the job's question as the message.
func TestNotifyJobNeedsInputDryRun(t *testing.T) {
	var buf bytes.Buffer
	a := &App{Out: &buf, Notifier: terminalNotifier{}, NotifyEnabled: false, Repo: "acme/widgets"}
	j := Job{Number: 42, Kind: "rebase", State: JobNeedsInput, Question: "keep or drop the vendored patch?"}
	a.NotifyJobNeedsInput(j)
	out := buf.String()
	if !strings.Contains(out, `-subtitle "⏸ #42 rebase job needs input"`) ||
		!strings.Contains(out, `-message "keep or drop the vendored patch?"`) ||
		!strings.Contains(out, `-open "https://github.com/acme/widgets/pull/42"`) ||
		!strings.Contains(out, `-group "panopticon-job-42"`) {
		t.Errorf("NotifyJobNeedsInput dry-run output: %s", out)
	}
}

// ---- state / config persistence -------------------------------------------

func TestStatePersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	f := Facts{PRs: []PRFact{{Number: 90, AuthoredByMe: true, Title: "t", URL: "u", RD: "APPROVED", MS: "CLEAN", C: 2}}}
	rm := Derive(f, PriorState{}, nil)
	if err := a.WriteState(rm); err != nil {
		t.Fatal(err)
	}
	got := a.ReadStored()
	if _, ok := got["90"]; !ok {
		t.Fatalf("state not persisted: %+v", got)
	}
	if got["90"].RD != "APPROVED" || got["90"].C != 2 {
		t.Errorf("round-trip mismatch: %+v", got["90"])
	}
	// config
	if err := a.WriteConfig(600, "acme/widgets", "/tmp/clone"); err != nil {
		t.Fatal(err)
	}
	iv, repo, clone := a.ReadConfig()
	if iv != 600 || repo != "acme/widgets" || clone != "/tmp/clone" {
		t.Errorf("config round-trip: iv=%d repo=%q clone=%q", iv, repo, clone)
	}
}

func newTestApp(dir string) *App {
	return &App{
		Dir:             dir,
		StatePath:       filepath.Join(dir, "state.json"),
		ConfigPath:      filepath.Join(dir, "config.json"),
		DebugLog:        filepath.Join(dir, "panopticon-debug.log"),
		LastErrorFile:   filepath.Join(dir, "panopticon-last-error.txt"),
		JobsPath:        filepath.Join(dir, "jobs.json"),
		BegPath:         filepath.Join(dir, "beg.json"),
		HoldsPath:       filepath.Join(dir, "holds.json"),
		DroppedPath:     filepath.Join(dir, "dropped.json"),
		QueuePath:       filepath.Join(dir, "queue.json"),
		TicketQueuePath: filepath.Join(dir, "tickets-pending.json"),
		StalledPath:     filepath.Join(dir, "stalled.json"),
		BaseBranch:      "develop", // the fixtures' git-flow integration branch
		WorktreeDir:     filepath.Join(dir, "worktrees"),
		MaxJobs:         2,
		AutoFix:         "confirm",
		AutoReview:      true, // production default
		Out:             &bytes.Buffer{},
		Err:             &bytes.Buffer{},
		// The stall blockers' second pass reads nothing from GitHub in tests: every
		// stalled PR has no bodies, and the default branch needs 2 approvals.
		StallBodies: noStallBodies,
		StallRules:  func(string) (StallRules, error) { return testStallRules, nil },
	}
}

// testStallRules is the develop ruleset's approval count, with no required team.
var testStallRules = StallRules{Approvals: 2}

func noStallBodies(prs []StallPR) (map[int]StallBodies, error) {
	out := map[int]StallBodies{}
	for _, pr := range prs {
		out[pr.Number] = StallBodies{}
	}
	return out, nil
}
