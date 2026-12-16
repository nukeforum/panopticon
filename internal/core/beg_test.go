package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// begStub is the PANOPTICON_BEG_CMD test seam (no real claude / Slack). It writes
// a canned status file per phase and records the env inputs to markerDir so tests
// can prove the URLs (compose) and the approved message + channel (send) flow.
func begStub(markerDir string) string {
	return `if [ "$PANOPTICON_BEG_PHASE" = "send" ]; then ` +
		`printf '%s' "$PANOPTICON_MESSAGE" > "` + markerDir + `/sent-message.txt"; ` +
		`printf '%s' "$PANOPTICON_BEG_CHANNEL" > "` + markerDir + `/sent-channel.txt"; ` +
		`printf '%s' '{"status":"sent","summary":"drafted - open Slack to send"}' > "$PANOPTICON_STATUS_FILE"; ` +
		`else ` +
		`printf '%s' "$PANOPTICON_BEG_URLS" > "` + markerDir + `/compose-urls.txt"; ` +
		`printf '%s' '{"status":"composed","summary":"please review these PRs","channel":"#resolved-dev"}' > "$PANOPTICON_STATUS_FILE"; ` +
		`fi`
}

func mustWeekday(t *testing.T, ymd string) time.Weekday {
	t.Helper()
	tm, err := time.Parse("2006-01-02", ymd)
	if err != nil {
		t.Fatalf("bad date %q: %v", ymd, err)
	}
	return tm.Weekday()
}

// ---- beg.json store round-trip (atomic) ------------------------------------

func TestBegStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadBegs()
	if len(s.Flags) != 0 {
		t.Fatalf("fresh store should be empty, got %+v", s.Flags)
	}
	s.Flags["37"] = BegFlag{Target: "#code-review", LastBegOn: "2026-08-14"}
	s.LastTarget = "#code-review"
	if err := a.SaveBegs(s); err != nil {
		t.Fatal(err)
	}
	// Atomic write must not leave temp files behind.
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".panopticon-") {
			t.Errorf("atomic write left a temp file: %s", e.Name())
		}
	}
	a2 := newTestApp(dir)
	got := a2.LoadBegs()
	if got.LastTarget != "#code-review" {
		t.Errorf("lastTarget lost: %q", got.LastTarget)
	}
	f, ok := got.Flags["37"]
	if !ok || f.Target != "#code-review" || f.LastBegOn != "2026-08-14" {
		t.Errorf("flag did not survive restart: %+v", got.Flags)
	}
}

// ---- NowDate seam ----------------------------------------------------------

func TestNowDateSeam(t *testing.T) {
	t.Setenv("PANOPTICON_TODAY", "2026-08-15") // a Saturday
	date, wd := NowDate()
	if date != "2026-08-15" || wd != time.Saturday {
		t.Errorf("PANOPTICON_TODAY not honored: date=%q wd=%v", date, wd)
	}
	// A garbage override falls back to time.Now() (not the literal string).
	t.Setenv("PANOPTICON_TODAY", "not-a-date")
	date2, _ := NowDate()
	if date2 == "not-a-date" {
		t.Errorf("invalid PANOPTICON_TODAY should fall back to time.Now(), got %q", date2)
	}
}

// ---- weekday / once-per-day guard ------------------------------------------

func TestBegEligibleGuard(t *testing.T) {
	fri := "2026-08-14"
	sat := "2026-08-15"
	friWd := mustWeekday(t, fri) // Friday
	satWd := mustWeekday(t, sat) // Saturday

	s := &BegStore{Flags: map[string]BegFlag{
		"37": {Target: "#code-review", LastBegOn: ""},           // fresh
		"41": {Target: "#code-review", LastBegOn: "2026-08-14"}, // begged today
	}}

	// Weekend: refused entirely regardless of flags.
	if got, reason := s.Eligible(sat, satWd); got != nil || reason == "" {
		t.Errorf("weekend must refuse: got=%v reason=%q", got, reason)
	}

	// Weekday: 37 fresh -> eligible; 41 begged-today -> excluded. Exact set.
	got, reason := s.Eligible(fri, friWd)
	if reason != "" {
		t.Errorf("weekday with a fresh PR should not report a reason: %q", reason)
	}
	if len(got) != 1 || got[0] != 37 {
		t.Errorf("eligible set: want exactly [37], got %v", got)
	}

	// All flagged already begged today -> empty with a reason.
	allBegged := &BegStore{Flags: map[string]BegFlag{"37": {Target: "#x", LastBegOn: fri}}}
	if got, reason := allBegged.Eligible(fri, friWd); len(got) != 0 || !strings.Contains(reason, "already begged") {
		t.Errorf("all-begged-today: want empty+reason, got=%v reason=%q", got, reason)
	}

	// No flags at all -> empty with a reason.
	empty := &BegStore{Flags: map[string]BegFlag{}}
	if got, reason := empty.Eligible(fri, friWd); len(got) != 0 || !strings.Contains(reason, "flagged") {
		t.Errorf("no-flags: want empty+reason, got=%v reason=%q", got, reason)
	}
}

// ---- batching per target ---------------------------------------------------

func TestBegBatchingByTarget(t *testing.T) {
	s := &BegStore{Flags: map[string]BegFlag{
		"37": {Target: "#code-review"},
		"41": {Target: "#code-review"},
		"52": {Target: "#platform"},
	}}
	urls := map[int]string{37: "u37", 41: "u41", 52: "u52", 99: "u99"}
	batches := s.BuildBegBatches([]int{52, 41, 37}, urls)

	if len(batches) != 2 {
		t.Fatalf("want 2 target batches, got %d: %+v", len(batches), batches)
	}
	// Sorted by target: #code-review then #platform.
	if batches[0].Target != "#code-review" || batches[1].Target != "#platform" {
		t.Fatalf("batches not sorted by target: %+v", batches)
	}
	// #code-review groups 37+41 (ascending), with parallel URLs.
	b0 := batches[0]
	if len(b0.PRs) != 2 || b0.PRs[0] != 37 || b0.PRs[1] != 41 {
		t.Errorf("#code-review PRs: want [37 41], got %v", b0.PRs)
	}
	if len(b0.URLs) != 2 || b0.URLs[0] != "u37" || b0.URLs[1] != "u41" {
		t.Errorf("#code-review URLs misaligned: %v", b0.URLs)
	}
	// #platform is 52 only.
	if len(batches[1].PRs) != 1 || batches[1].PRs[0] != 52 {
		t.Errorf("#platform PRs: want [52], got %v", batches[1].PRs)
	}

	// A flagged PR absent from urlByNum (e.g. no longer open) is skipped.
	part := s.BuildBegBatches([]int{37, 41, 52}, map[int]string{37: "u37"})
	if len(part) != 1 || part[0].Target != "#code-review" || len(part[0].PRs) != 1 || part[0].PRs[0] != 37 {
		t.Errorf("PRs without a URL should be skipped, got %+v", part)
	}
}

// ---- clock-trigger eligibility (flagged + open + not-approved + not-begged-today) ----

func TestClockBatches(t *testing.T) {
	fri := "2026-08-14"
	sat := "2026-08-15"
	friWd := mustWeekday(t, fri)
	satWd := mustWeekday(t, sat)

	s := &BegStore{Flags: map[string]BegFlag{
		"37": {Target: "#code-review"},                 // eligible
		"41": {Target: "#platform"},                    // eligible (other channel)
		"52": {Target: "#code-review", LastBegOn: fri}, // begged today -> skip
		"88": {Target: "#code-review"},                 // approved -> skip
		"99": {Target: "#code-review"},                 // not open (no URL) -> skip
	}}
	rows := []BegRow{
		{Number: 37, URL: "u37"},
		{Number: 41, URL: "u41"},
		{Number: 52, URL: "u52"},
		{Number: 88, URL: "u88", Approved: true},
		// 99 intentionally absent (not open / not tracked)
	}

	// Weekend refuses entirely.
	if b, reason := s.ClockBatches(sat, satWd, rows); b != nil || reason == "" {
		t.Errorf("weekend must refuse: batches=%v reason=%q", b, reason)
	}

	// Weekday: exactly #code-review(37) and #platform(41).
	batches, reason := s.ClockBatches(fri, friWd, rows)
	if reason != "" {
		t.Fatalf("eligible weekday should not report a reason: %q", reason)
	}
	if len(batches) != 2 {
		t.Fatalf("want 2 channel batches, got %+v", batches)
	}
	if batches[0].Target != "#code-review" || len(batches[0].PRs) != 1 || batches[0].PRs[0] != 37 {
		t.Errorf("#code-review batch should be [37] (52 begged-today, 88 approved, 99 not open excluded): %+v", batches[0])
	}
	if batches[1].Target != "#platform" || len(batches[1].PRs) != 1 || batches[1].PRs[0] != 41 {
		t.Errorf("#platform batch should be [41]: %+v", batches[1])
	}

	// No flags -> reason, no batches.
	if b, reason := (&BegStore{Flags: map[string]BegFlag{}}).ClockBatches(fri, friWd, rows); len(b) != 0 || reason == "" {
		t.Errorf("no flags: want empty+reason, got batches=%v reason=%q", b, reason)
	}

	// All excluded (approved/begged/not-open) -> reason, no batches.
	only := &BegStore{Flags: map[string]BegFlag{"52": {Target: "#x", LastBegOn: fri}}}
	if b, reason := only.ClockBatches(fri, friWd, rows); len(b) != 0 || reason == "" {
		t.Errorf("all-excluded: want empty+reason, got batches=%v reason=%q", b, reason)
	}
}

func TestNewBegJobSyntheticNumber(t *testing.T) {
	j := NewBegJob(BegBatch{Target: "code-review", PRs: []int{41, 37, 52}, URLs: []string{"a", "b", "c"}})
	if j.Number != -37 {
		t.Errorf("beg job Number should be -minPR (-37), got %d", j.Number)
	}
	if j.Kind != "beg" || j.State != JobQueued {
		t.Errorf("beg job wrong kind/state: %s/%s", j.Kind, j.State)
	}
	if j.BegChannel != "#code-review" {
		t.Errorf("channel not normalized with leading #: %q", j.BegChannel)
	}
}

// ---- compose -> approve -> send (stub seam; NO real claude/slack/git) -------

func TestBegComposeApproveSend(t *testing.T) {
	claudeMarker := installClaudeShim(t)
	gitMarker := installGitShim(t)
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_BEG_CMD", begStub(mdir))
	a := stubApp(t, "confirm")

	j := NewBegJob(BegBatch{Target: "#code-review", PRs: []int{41, 37}, URLs: []string{"https://gh/41", "https://gh/37"}})

	// compose -> ready_review, message + resolved channel stored.
	j = a.StartBegJob(j)
	if j.State != JobReadyReview {
		t.Fatalf("compose: want ready_review, got %s err=%s", j.State, j.Error)
	}
	if j.BegMessage != "please review these PRs" {
		t.Errorf("composed message not stored on the job: %q", j.BegMessage)
	}
	if j.BegChannel != "#resolved-dev" {
		t.Errorf("resolved channel from compose status not applied: %q", j.BegChannel)
	}
	if b, _ := os.ReadFile(mdir + "/compose-urls.txt"); !strings.Contains(string(b), "https://gh/37") || !strings.Contains(string(b), "https://gh/41") {
		t.Errorf("PR urls not passed to the compose phase: %q", string(b))
	}

	// approve -> send -> pushed; the approved message + resolved channel reach send.
	j = a.SendBegJob(j)
	if j.State != JobPushed {
		t.Fatalf("send: want pushed, got %s err=%s", j.State, j.Error)
	}
	if b, _ := os.ReadFile(mdir + "/sent-message.txt"); strings.TrimSpace(string(b)) != "please review these PRs" {
		t.Errorf("approved message not handed to the send phase: %q", string(b))
	}
	if b, _ := os.ReadFile(mdir + "/sent-channel.txt"); strings.TrimSpace(string(b)) != "#resolved-dev" {
		t.Errorf("resolved channel not handed to the send phase: %q", string(b))
	}

	if _, err := os.Stat(claudeMarker); err == nil {
		t.Errorf("real claude fired (stub seam bypassed)")
	}
	assertNoGit(t, gitMarker)
}

func TestBegComposeFailureFailsJob(t *testing.T) {
	t.Setenv("PANOPTICON_BEG_CMD", `printf '%s' '{"status":"failed","summary":"could not resolve channel"}' > "$PANOPTICON_STATUS_FILE"`)
	a := stubApp(t, "confirm")
	j := a.StartBegJob(NewBegJob(BegBatch{Target: "#x", PRs: []int{5}, URLs: []string{"u"}}))
	if j.State != JobFailed || !strings.Contains(j.Error, "could not resolve channel") {
		t.Fatalf("compose failure should fail the job, got %s err=%q", j.State, j.Error)
	}
}

// TestBegCrashKeepsStderr: a session that dies without a status says how it ended and
// what it printed to stderr, in the job's error and its job-<n>-last-error.txt.
func TestBegCrashKeepsStderr(t *testing.T) {
	t.Setenv("PANOPTICON_BEG_CMD", `echo 'Error: not logged in' >&2; exit 1`)
	a := stubApp(t, "confirm")
	j := a.StartBegJob(NewBegJob(BegBatch{Target: "#x", PRs: []int{5}, URLs: []string{"u"}}))
	if j.State != JobFailed || !strings.Contains(j.Error, "exit status 1: Error: not logged in") {
		t.Fatalf("the failure should carry the exit and stderr, got %s err=%q", j.State, j.Error)
	}
	b, err := os.ReadFile(filepath.Join(a.Dir, fmt.Sprintf("job-%d-last-error.txt", j.Number)))
	if err != nil || !strings.Contains(string(b), "session ended: exit status 1") || !strings.Contains(string(b), "Error: not logged in") {
		t.Errorf("error file = %q (%v)", b, err)
	}
}

// TestBegWaitsForClaudeToComeBack: claude missing from PATH when the compose phase starts
// (Claude Code reinstalling itself) is waited for, not a failed job.
func TestBegWaitsForClaudeToComeBack(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("PANOPTICON_BEG_CMD", "")
	back := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		sh := "#!/bin/sh\nprintf '%s' '{\"status\":\"composed\",\"summary\":\"please review\",\"channel\":\"#dev\"}' > \"$PANOPTICON_STATUS_FILE\"\n"
		back <- os.WriteFile(filepath.Join(bin, "claude"), []byte(sh), 0o755)
	}()
	a := stubApp(t, "confirm")
	j := a.StartBegJob(NewBegJob(BegBatch{Target: "#x", PRs: []int{5}, URLs: []string{"u"}}))
	if err := <-back; err != nil {
		t.Fatal(err)
	}
	if j.State != JobReadyReview || j.BegMessage != "please review" {
		t.Fatalf("want ready_review once claude is back, got %s err=%q", j.State, j.Error)
	}
}

// ---- auto-clear on approval ------------------------------------------------

func TestClearApprovedBegs(t *testing.T) {
	store := &BegStore{Flags: map[string]BegFlag{
		"37": {Target: "#code-review"},
		"41": {Target: "#code-review"},
	}}
	facts := Facts{PRs: []PRFact{
		{Number: 37, AuthoredByMe: true, RD: "APPROVED"},          // clear
		{Number: 41, AuthoredByMe: true, RD: "CHANGES_REQUESTED"}, // keep
		{Number: 99, AuthoredByMe: true, RD: "APPROVED"},          // not flagged -> no-op
		{Number: 12, AuthoredByMe: false, RD: "APPROVED"},         // not self -> ignored
	}}
	cleared := ClearApprovedBegs(store, facts)
	if len(cleared) != 1 || cleared[0] != 37 {
		t.Errorf("cleared set: want [37], got %v", cleared)
	}
	if _, ok := store.Flags["37"]; ok {
		t.Errorf("#37 flag should be cleared")
	}
	if _, ok := store.Flags["41"]; !ok {
		t.Errorf("#41 (changes requested) flag must remain")
	}
}

func TestNormalizeChannel(t *testing.T) {
	cases := map[string]string{
		"code-review":  "#code-review",
		"#code-review": "#code-review",
		"  #foo  ":     "#foo",
		"##bar":        "#bar",
		"C012ABC":      "C012ABC", // resolved id passes through
		"":             "",
	}
	for in, want := range cases {
		if got := NormalizeChannel(in); got != want {
			t.Errorf("NormalizeChannel(%q) = %q, want %q", in, got, want)
		}
	}
}
