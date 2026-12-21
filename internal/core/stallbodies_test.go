package core

import (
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
