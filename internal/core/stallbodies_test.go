package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The second pass's response, read down to what the blockers use: the Danger report
// opening a thread a script reporter opened (and a CODEOWNERS report's owner), a script
// reporter's opinion's Danger kind, and the PR comments' edit times, CodeRabbit marks
// and mentions. Other bots' and people's thread openers and opinions are skipped.
func TestParseStallBodies(t *testing.T) {
	raw := []byte(`{"data":{"sb7":{"pullRequest":{"number":7,
  "reviewThreads":{"nodes":[
    {"id":"T5","comments":{"nodes":[{"author":{"login":"life360-danger-bot_life360"},"body":"<td>@life360/gt-subs-android, please review these changes to your code ownership</td>"}]}},
    {"id":"T6","comments":{"nodes":[{"author":{"login":"life360-danger-bot_life360"},"body":"something else"}]}},
    {"id":"T1","comments":{"nodes":[{"author":{"login":"coderabbitai"},"body":"please review these changes to your code ownership"}]}},
    {"id":"T0","comments":{"nodes":[]}}]},
  "latestOpinionatedReviews":{"nodes":[{"id":"PRR_d","author":{"login":"life360-danger-bot_life360"},"body":"<!-- danger-joiner-fue2-e2e-block -->"},
    {"id":"PRR_c","author":{"login":"coderabbitai"},"body":"<!-- danger-joiner-fue2-e2e-block -->"}]},
  "comments":{"nodes":[
    {"author":{"login":"coderabbitai"},"createdAt":"2026-12-15T08:10:00Z","lastEditedAt":"2026-12-15T11:00:00Z","body":"<!-- This is an auto-generated comment: review paused by coderabbit.ai -->\n**Automatic approval withheld**"},
    {"author":{"login":"me"},"createdAt":"2026-12-15T11:10:00Z","lastEditedAt":null,"body":"@life360/gt-onboarding-android, could you clear it?\n@coderabbitai full review"}]}}},
 "sb8":{"pullRequest":null}}}`)
	got, err := parseStallBodies(raw)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	if _, ok := got[8]; ok || len(got) != 1 {
		t.Fatalf("a null pullRequest is no data: %+v", got)
	}
	b := got[7]
	if !reflect.DeepEqual(b.Threads, map[string]StallThreadReport{"T5": {StallDangerCodeowners, "life360/gt-subs-android"}, "T6": {}}) {
		t.Errorf("threads %+v", b.Threads)
	}
	if !reflect.DeepEqual(b.Reports, map[string]string{"PRR_d": StallDangerFUE2}) {
		t.Errorf("reports %+v", b.Reports)
	}
	want := []StallEvent{
		{Author: "coderabbitai", At: at("2026-12-15T08:10:00Z"), Edited: at("2026-12-15T11:00:00Z"), Marks: []string{stallMarkPaused, stallMarkWithheld}},
		{Author: "me", At: at("2026-12-15T11:10:00Z"), Marks: []string{"cmd:full review"}, Mentions: []string{"life360/gt-onboarding-android", "coderabbitai"}},
	}
	if !reflect.DeepEqual(b.Comments, want) {
		t.Errorf("comments %+v", b.Comments)
	}
}

// Two passes give the same blockers as one: the body-free first pass, with the second
// pass's bodies applied, classifies like a PR read whole.
func TestStallTwoPassMatchesSinglePass(t *testing.T) {
	old, asked := stallT0.Add(-time.Hour), stallT0.Add(-30*time.Minute)
	whole := approvedPR()
	whole.ReviewDecision = "REVIEW_REQUIRED"
	whole.Files, whole.FilesComplete = []string{".github/CODEOWNERS", "a/B.kt"}, true
	whole.Threads = []StallThread{
		{ID: "T5", Path: ".github/CODEOWNERS", Opener: dangerBot, LastAuthor: "me", LastAt: asked, Replied: true, Voices: []string{dangerBot, "me"},
			Report: StallDangerCodeowners, Owner: "life360/gt-subs-android"},
		{ID: "T6", Path: ".github/CODEOWNERS", Opener: dangerBot, LastAuthor: dangerBot, LastAt: old, Voices: []string{dangerBot},
			Report: StallDangerCodeowners, Owner: "aadams_life360"},
		{ID: "T1", Path: "a/B.kt", Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old, Voices: []string{"coderabbitai", "me"}, Replied: true},
		{ID: "T2", Path: "gone.kt", Opener: "alice", LastAuthor: "alice", LastAt: old, Voices: []string{"alice"}},
	}
	whole.Opinions = []StallReview{{Author: dangerBot, State: "CHANGES_REQUESTED", CommitOID: "old", At: old, ID: "PRR_d", Report: StallDangerFUE2},
		{Author: "carol", State: "CHANGES_REQUESTED", CommitOID: "old", At: old, ID: "PRR_c"}}
	whole.Comments = []StallEvent{{Author: "me", At: asked, Mentions: []string{"life360/gt-onboarding-android"}},
		{Author: "coderabbitai", At: old, Edited: asked, Marks: []string{stallMarkWithheld}}}

	// What the first pass gathers: everything but what bodies say.
	first := whole
	first.Threads = append([]StallThread(nil), whole.Threads...)
	for i := range first.Threads {
		first.Threads[i].Report, first.Threads[i].Owner = "", ""
	}
	first.Opinions = append([]StallReview(nil), whole.Opinions...)
	for i := range first.Opinions {
		first.Opinions[i].Report = ""
	}
	first.Comments = []StallEvent{{Author: "me", At: asked}, {Author: "coderabbitai", At: old}}
	// What the second pass reads (parseStallBodies' shape).
	bodies := StallBodies{
		Threads:  map[string]StallThreadReport{"T5": {StallDangerCodeowners, "life360/gt-subs-android"}, "T6": {StallDangerCodeowners, "aadams_life360"}},
		Reports:  map[string]string{"PRR_d": StallDangerFUE2},
		Comments: whole.Comments,
	}

	now := stallT0.Add(2 * time.Hour)
	v := AssessStall(first, now, time.Hour)
	if w := AssessStall(whole, now, time.Hour); !v.Stalled || !reflect.DeepEqual(v, w) {
		t.Fatalf("bodies changed the verdict:\n%+v\n%+v", v, w)
	}
	entries := []StallEntry{{PR: first, Verdict: v}}
	if err := addStallBlockers(entries, nil, now, func([]StallPR) (map[int]StallBodies, error) { return map[int]StallBodies{1: bodies}, nil },
		func(string) (StallRules, error) { return testStallRules, nil }); err != nil {
		t.Fatal(err)
	}
	want := stallBlockers(whole, v, testStallRules)
	if got := entries[0].Verdict.Blockers; !reflect.DeepEqual(got, want) {
		t.Fatalf("two passes:\n%+v\none pass:\n%+v", got, want)
	}
	if len(want) < 6 {
		t.Fatalf("the fixture should exercise threads, Danger, a person and approvals: %+v", want)
	}
}

// The second pass reads only the stalled PRs, once per gather for the rules, and
// nothing at all when none is stalled.
func TestProcessStallsReadsBodiesOnlyForStalledPRs(t *testing.T) {
	a := newTestApp(t.TempDir())
	var bodyCalls [][]int
	var ruleCalls []string
	a.StallBodies = func(prs []StallPR) (map[int]StallBodies, error) {
		bodyCalls = append(bodyCalls, stallNumbers(prs))
		return noStallBodies(prs)
	}
	a.StallRules = func(branch string) (StallRules, error) {
		ruleCalls = append(ruleCalls, branch)
		return testStallRules, nil
	}
	now := stallT0.Add(10 * time.Minute)
	run := a.ProcessStalls(stallFacts(now), now, false)
	if run.BlockersErr != nil || bodyCalls != nil || ruleCalls != nil {
		t.Fatalf("nothing stalled, yet the second pass ran: %v %v %v", run.BlockersErr, bodyCalls, ruleCalls)
	}
	now = stallT0.Add(2 * time.Hour)
	run = a.ProcessStalls(stallFacts(now), now, false)
	if run.BlockersErr != nil || !reflect.DeepEqual(bodyCalls, [][]int{{7}}) || !reflect.DeepEqual(ruleCalls, []string{"develop"}) {
		t.Fatalf("second pass: err %v, bodies %v, rules %v", run.BlockersErr, bodyCalls, ruleCalls)
	}
	for _, e := range run.Entries {
		if got := len(e.Verdict.Blockers) > 0; got != e.Verdict.Stalled {
			t.Errorf("#%d stalled %v but %d blockers", e.PR.Number, e.Verdict.Stalled, len(e.Verdict.Blockers))
		}
	}
}

// A failed second pass keeps every verdict, writes them, and reports why the blockers
// are missing.
func TestProcessStallsKeepsVerdictsWhenBlockersFail(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	for _, c := range []struct {
		name   string
		bodies func([]StallPR) (map[int]StallBodies, error)
		rules  func(string) (StallRules, error)
	}{
		{"bodies", func([]StallPR) (map[int]StallBodies, error) { return nil, errors.New("gh: rate limited") }, nil},
		{"bodies missing a PR", func([]StallPR) (map[int]StallBodies, error) { return map[int]StallBodies{}, nil }, nil},
		{"rules", nil, func(string) (StallRules, error) { return StallRules{}, errors.New("gh: 404") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newTestApp(t.TempDir())
			if c.bodies != nil {
				a.StallBodies = c.bodies
			}
			if c.rules != nil {
				a.StallRules = c.rules
			}
			run := a.ProcessStalls(stallFacts(now), now, false)
			if run.BlockersErr == nil || run.WriteErr != nil {
				t.Fatalf("run %+v", run)
			}
			f, err := a.ReadStalled()
			if err != nil {
				t.Fatal(err)
			}
			st := f.Stalled()
			if len(st) != 1 || st[0].Number != 7 || st[0].Verdict.Blockers != nil || len(st[0].Verdict.Reasons) == 0 {
				t.Fatalf("stalled.json %+v", st)
			}
			errb := a.Err.(interface{ String() string })
			a.reportStalls(run)
			if !strings.Contains(errb.String(), "could not read the stalled PRs' blockers") {
				t.Fatalf("poll's report %q", errb.String())
			}
		})
	}
}

// FetchStallBodies batches the stalled PRs like the first pass and fails on a PR the
// response lacks; FetchStallRules reads the ruleset once and each team's slug once per
// process. Of several pull_request rules the largest count wins, whatever their order.
func TestFetchStallBodiesAndRulesViaFakeGh(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	script := `#!/bin/bash
echo "$*" | cut -c1-60 >> "` + log + `"
case "$1 $2" in
  "api graphql")
    ids=$(printf '%s' "$*" | grep -o 'sb[0-9]*:' | tr -d 'sb:')
    out='{"data":{'; first=1
    for n in $ids; do
      [ "$n" = 999 ] && continue
      [ $first = 1 ] || out="$out,"; first=0
      out="$out\"sb$n\":{\"pullRequest\":{\"number\":$n,\"reviewThreads\":{\"nodes\":[]},\"latestOpinionatedReviews\":{\"nodes\":[]},\"comments\":{\"nodes\":[]}}}"
    done
    echo "$out}}" ;;
  "api repos/acme/widgets/rules/branches/develop")
    echo '[{"type":"deletion"},{"type":"pull_request","parameters":{"required_approving_review_count":2,"required_reviewers":[{"file_patterns":[".buildkite/**"],"reviewer":{"id":42,"type":"Team"}}]}},
      {"type":"pull_request","parameters":{"required_approving_review_count":1,"required_reviewers":[]}}]' ;;
  "api teams/42") echo '{"slug":"release","organization":{"login":"acme"}}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	a := gatherSelfApp(t)
	calls := func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	got, err := a.FetchStallBodies(stallPRs(seq(1, 12)...))
	if err != nil || len(got) != 12 || len(calls()) != 2 {
		t.Fatalf("12 stalled PRs: %d read, err %v, calls %v", len(got), err, calls())
	}
	if _, err := a.FetchStallBodies(stallPRs(5, 999)); err == nil || !strings.Contains(err.Error(), "no data for PR #999") {
		t.Fatalf("a missing PR: %v", err)
	}
	stallTeamSlugs.Lock()
	delete(stallTeamSlugs.m, 42)
	stallTeamSlugs.Unlock()
	for range 2 {
		rs, err := a.FetchStallRules("develop")
		want := StallRules{Approvals: 2, Teams: []StallRequiredTeam{{Slug: "acme/release", Patterns: []string{".buildkite/**"}}}}
		if err != nil || !reflect.DeepEqual(rs, want) {
			t.Fatalf("rules %+v, err %v", rs, err)
		}
	}
	teams := 0
	for _, c := range calls() {
		if strings.HasPrefix(c, "api teams/42") {
			teams++
		}
	}
	if teams != 1 {
		t.Fatalf("the team's slug was read %d times, want once: %v", teams, calls())
	}
	if _, err := a.FetchStallRules("main"); err == nil {
		t.Fatal("a failed rules read is an error")
	}
}

// stallPRs are bare stalled PRs numbered nums, for the second pass's fetch.
func stallPRs(nums ...int) []StallPR {
	out := make([]StallPR, len(nums))
	for i, n := range nums {
		out[i] = StallPR{Number: n}
	}
	return out
}

func stallNumbers(prs []StallPR) []int {
	out := make([]int, len(prs))
	for i, pr := range prs {
		out[i] = pr.Number
	}
	return out
}

// CodeRabbit's replies on android#43664's DeviceFocusHiltBridgeModule.kt thread
// (PRRT_kwDONdXxn87ALbDA), after the author's emulator runs: each asks for checks only
// someone with a real Tile can run.
const (
	stallLiveDeviceReply = "<!-- coderabbit-ai-generated:v1 -->\n\n@bzweber_life360 The reported pet-tracker run on `6dea5894217` covers pause/resume and logout. " +
		"The base crashed during logout, so a complete logout comparison is unavailable.\n\n" +
		"Before merging, verify Tile BLE focus, Find, and Ring → Stop on the current head against the base. " +
		"Also confirm that a real BLE ring failure during Find counts `recordTileRingError` once. Legacy `tile-action` ring events remain unverified.\n\n" +
		"I am not marking this finding as addressed yet.\n\n<sub><i>You are interacting with an AI system.</i></sub>\n\n<!-- This is an auto-generated reply by CodeRabbit -->"
	stallLiveBLECapable = "@bzweber_life360 The reported Tile GPS and pet GPS results match the base for the paths exercised.\n\n" +
		"Tile BLE, Ring → Stop, and `recordTileRingError` during Find remain unverified. Before merging, use a BLE-capable setup to run those cases " +
		"and compare the events and counts with the baseline. Confirm that a ring error during Find is counted once.\n\nI am not marking the finding as addressed yet."
	stallLiveRealBLE = "@bzweber_life360 The reported Tile BLE run covers focus, Find, and Ring → Stop, but it predates the per-subscription change.\n\n" +
		"Before merging, repeat those paths on the current PR head and compare their events and counts with the base. " +
		"Also exercise a real BLE ring failure during Find and confirm `recordTileRingError` is counted once."
)

// Which bot replies ask for verification only a person with real hardware can run.
func TestStallDeviceCheck(t *testing.T) {
	for _, c := range []struct {
		body string
		want bool
	}{
		{stallLiveDeviceReply, true},
		{stallLiveBLECapable, true},
		{stallLiveRealBLE, true},
		{"Please test this on a physical device before merging.", true},
		{"Verify the crash no longer reproduces on a real device", true},
		{"Run the on-device tests for the camera flow.", true},
		{"Confirm on real hardware that the scan stops.", true},
		// No device wording: another round for an agent.
		{"The null check still misses the empty list. Please handle it and add a test.", false},
		{"I am not marking this finding as addressed yet.", false},
		{"", false},
		{"  \n", false},
		// Device wording without an ask, or an ask an agent can run.
		{"This only matters on a real device.", false},
		{"Run it on an emulator or a real device and attach the logs.", false},
		// One sentence must carry both: the device and the ask.
		{"Please run the unit tests again. The crash only shows on a real device.", false},
		{"The emulator run covers the GPS path. Verify the BLE path on a real device.", true},
		{"No need to verify on a real device; the unit test covers it.", false},
		{"Confirm that hardware acceleration stays off for this view.", false},
		{"Verify the on-device cache is cleared on logout.", false},
		// Quoted, code and HTML-comment wording is not the bot's ask.
		{"> Please verify on a real device.\nThanks, the fix looks right now.", false},
		{"```\n// verify on a real device\n```\nLooks good.", false},
		{"Looks good; `verifyOnRealDevice()` is fine, and so is `confirm on a real device`.", false},
		{"<!-- verify on a real device -->Looks good.", false},
		{"See https://example.com/verify-on-a-real-device for the checklist.", false},
		// Only the first stallMaxReviewBody bytes of the prose are read, after the code
		// (CodeRabbit's "Analysis chain" scripts) is left out.
		{strings.Repeat("a", stallMaxReviewBody) + " Verify on a real device.", false},
		{"```shell\n" + strings.Repeat("rg -n foo\n", stallMaxReviewBody/10) + "```\nVerify on a real device.", true},
	} {
		if got := stallDeviceCheck(c.body); got != c.want {
			t.Errorf("%q: %v, want %v", c.body, got, c.want)
		}
	}
}

// stallLiveDevicePR is android#43664 as the first pass sees it: CodeRabbit's finding on
// DeviceFocusHiltBridgeModule.kt, the author's replies, CodeRabbit's last reply.
func stallLiveDevicePR() (StallPR, time.Time) {
	last := time.Date(2026, 12, 21, 16, 28, 59, 0, time.UTC)
	pr := approvedPR()
	pr.CommittedAt = last.Add(-2 * time.Hour)
	pr.Threads = []StallThread{{ID: "PRRT_kwDONdXxn87ALbDA", Path: "kokolib/src/main/java/com/life360/koko/dagger/DeviceFocusHiltBridgeModule.kt",
		Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: last, Replied: true, Voices: []string{"coderabbitai", "me"}}}
	return pr, last
}

// The live case end to end: the second pass reads only that thread's last comment,
// finds the device ask, and the thread waits on a person, not an agent; its key differs
// from the agent-actionable "another round" it was, so an open ticket gets a "blockers
// changed" comment.
func TestStallDeviceCheckLiveCase(t *testing.T) {
	pr, last := stallLiveDevicePR()
	q := buildStallBodiesGraphQL("life360", "android", []StallPR{pr})
	if want := `dc1_0: node(id:"PRRT_kwDONdXxn87ALbDA"){... on PullRequestReviewThread{id comments(last:1){`; !strings.Contains(q, want) {
		t.Fatalf("query lacks %s:\n%s", want, q)
	}
	body, _ := json.Marshal(stallLiveDeviceReply)
	raw := []byte(`{"data":{"dc1_0":{"id":"PRRT_kwDONdXxn87ALbDA","comments":{"nodes":[{"author":{"login":"coderabbitai","__typename":"Bot"},"createdAt":"2026-12-21T16:28:59Z","body":` +
		string(body) + `}]}},"sb1":{"pullRequest":{"number":1,"reviewThreads":{"nodes":[]},"latestOpinionatedReviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
	got, err := parseStallBodies(raw)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]time.Time{"PRRT_kwDONdXxn87ALbDA": last}; !reflect.DeepEqual(got[1].DeviceChecks, want) {
		t.Fatalf("device checks %+v", got[1].DeviceChecks)
	}
	now := last.Add(2 * time.Hour)
	v := AssessStall(pr, now, time.Hour)
	before := v
	before.Blockers = stallBlockers(pr, v, testStallRules)
	entries := []StallEntry{{PR: pr, Verdict: v}}
	if err := addStallBlockers(entries, nil, now, func([]StallPR) (map[int]StallBodies, error) { return got, nil },
		func(string) (StallRules, error) { return testStallRules, nil }); err != nil {
		t.Fatal(err)
	}
	after := entries[0].Verdict
	b := after.Blockers[0]
	if blockerKeys(after) != "device-check awaiting-reply-bot user" || b.Thread != "PRRT_kwDONdXxn87ALbDA" || !b.Since.Equal(last) ||
		b.What != "coderabbitai asks for verification on a real device on DeviceFocusHiltBridgeModule.kt: a person must run it" {
		t.Fatalf("blockers %+v", after.Blockers)
	}
	if after.Actionable() {
		t.Fatalf("no agent can run it: %+v", after.Blockers)
	}
	if blockerKeys(before) != "needs-fix awaiting-reply-bot user +agent" || StallBlockersKey(before) == StallBlockersKey(after) {
		t.Fatalf("without the finding it is another round, under another key: %s", blockerKeys(before))
	}
}

// Without the second pass's finding, or with one for an older comment (the bot spoke
// again since), a disputed thread is another round, as before. A reply that isn't a
// review bot's, an empty thread and a null node give no finding.
func TestStallDeviceCheckMissingKeepsAnotherRound(t *testing.T) {
	pr, last := stallLiveDevicePR()
	now := last.Add(2 * time.Hour)
	v := AssessStall(pr, now, time.Hour)
	for name, b := range map[string]StallBodies{
		"no finding":            {},
		"an older comment's":    {DeviceChecks: map[string]time.Time{"PRRT_kwDONdXxn87ALbDA": last.Add(-time.Hour)}},
		"another thread's":      {DeviceChecks: map[string]time.Time{"PRRT_other": last}},
		"an empty findings map": {DeviceChecks: map[string]time.Time{}},
	} {
		entries := []StallEntry{{PR: pr, Verdict: v}}
		if err := addStallBlockers(entries, nil, now, func([]StallPR) (map[int]StallBodies, error) { return map[int]StallBodies{1: b}, nil },
			func(string) (StallRules, error) { return testStallRules, nil }); err != nil {
			t.Fatal(err)
		}
		if got := blockerKeys(entries[0].Verdict); got != "needs-fix awaiting-reply-bot user +agent" ||
			!strings.Contains(entries[0].Verdict.Blockers[0].What, "still disputes the fix") {
			t.Errorf("%s: %s", name, got)
		}
	}
	body, _ := json.Marshal("Please verify on a real device.")
	raw := []byte(`{"data":{
  "dc1_0":{"id":"T1","comments":{"nodes":[{"author":{"login":"me","__typename":"User"},"createdAt":"2026-12-21T16:28:59Z","body":` + string(body) + `}]}},
  "dc1_1":{"id":"T2","comments":{"nodes":[]}},
  "dc1_2":null,
  "dc1_3":{"id":"T3","comments":{"nodes":[{"author":{"login":"coderabbitai","__typename":"Bot"},"createdAt":"2026-12-21T16:28:59Z","body":"Please add a test."}]}},
  "sb1":{"pullRequest":{"number":1,"reviewThreads":{"nodes":[]},"latestOpinionatedReviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
	got, err := parseStallBodies(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[1].DeviceChecks) != 0 {
		t.Fatalf("findings %+v", got[1].DeviceChecks)
	}
}

// The second pass reads the last comment of only the threads a review bot still
// disputes; the first pass reads no body at all.
func TestStallBodiesQueryReadsOnlyDisputedThreads(t *testing.T) {
	old := stallT0.Add(-time.Hour)
	th := func(id, path string, resolved bool, voices ...string) StallThread {
		return StallThread{ID: id, Path: path, Resolved: resolved, Opener: voices[0], LastAuthor: voices[len(voices)-1], LastAt: old,
			Replied: containsOther(voices), Voices: dedupe(voices)}
	}
	pr := approvedPR()
	pr.Number = 5
	pr.Files, pr.FilesComplete = []string{"a/B.kt", "a/C.kt"}, true
	pr.Threads = []StallThread{
		th("T_disputed", "a/B.kt", false, "coderabbitai", "me", "coderabbitai"),
		th("T_claude", "a/C.kt", false, "claude", "me", "claude"),
		th("T_resolved", "a/B.kt", true, "coderabbitai", "me", "coderabbitai"),
		th("T_answered", "a/B.kt", false, "coderabbitai", "me"),
		th("T_unanswered", "a/B.kt", false, "coderabbitai"),
		th("T_person", "a/B.kt", false, "alice", "me", "alice"),
		th("T_moot", "gone.kt", false, "coderabbitai", "me", "coderabbitai"),
		th("T_danger", "a/B.kt", false, dangerBot, "me", dangerBot),
		th("T_own", "a/B.kt", false, "me"),
		th("T_ownbot", "a/B.kt", false, "me", "coderabbitai"), // a bot answered your note: it disputes too
	}
	q := buildStallBodiesGraphQL("life360", "android", []StallPR{pr})
	for _, want := range []string{`dc5_0: node(id:"T_disputed")`, `dc5_1: node(id:"T_claude")`, `dc5_2: node(id:"T_ownbot")`} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %s:\n%s", want, q)
		}
	}
	for _, not := range []string{"T_resolved", "T_answered", "T_unanswered", "T_person", "T_moot", "T_danger", `"T_own"`, "dc5_3"} {
		if strings.Contains(q, not) {
			t.Errorf("query reads %s:\n%s", not, q)
		}
	}
	if strings.Count(q, "comments(last:1)") != 3 {
		t.Errorf("one last comment per disputed thread:\n%s", q)
	}
	if q := buildSelfGraphQL("life360", "android", []int{5}); strings.Contains(q, "body") {
		t.Errorf("the first pass reads a body:\n%s", q)
	}
}

// The finding is kept in stalled.json and reused while nothing happens on the PR: the
// next gather reads nothing and gives the same person-held blocker.
func TestProcessStallsReusesTheDeviceCheck(t *testing.T) {
	a := newTestApp(t.TempDir())
	reads := 0
	last := stallT0.Add(-20 * time.Minute)
	a.StallBodies = func(prs []StallPR) (map[int]StallBodies, error) {
		reads++
		out := map[int]StallBodies{}
		for _, pr := range prs {
			out[pr.Number] = StallBodies{DeviceChecks: map[string]time.Time{"PRRT_d": last}}
		}
		return out, nil
	}
	now := stallT0.Add(2 * time.Hour)
	facts := stallFacts(now)
	facts.PRs[0].Stall.Threads = []StallThread{{ID: "PRRT_d", Path: "a/B.kt", Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: last,
		Replied: true, Voices: []string{"coderabbitai", "me"}}}
	var runs []StallRun
	for i := range 2 {
		run := a.ProcessStalls(facts, now.Add(time.Duration(i)*time.Minute), false)
		if run.BlockersErr != nil || run.WriteErr != nil {
			t.Fatalf("run %+v", run)
		}
		runs = append(runs, run)
	}
	if reads != 1 {
		t.Fatalf("%d reads, want 1", reads)
	}
	if got := blockerKeys(runs[1].Entries[0].Verdict); got != "device-check awaiting-reply-bot user" ||
		!reflect.DeepEqual(runs[0].Entries[0].Verdict.Blockers, runs[1].Entries[0].Verdict.Blockers) {
		t.Fatalf("reused blockers %s:\n%+v\n%+v", got, runs[0].Entries[0].Verdict.Blockers, runs[1].Entries[0].Verdict.Blockers)
	}
	f, _ := a.ReadStalled()
	if r := f.Records()[7]; r.Bodies == nil || !r.Bodies.DeviceChecks["PRRT_d"].Equal(last) {
		t.Fatalf("stalled.json keeps the finding: %+v", r.Bodies)
	}
}
