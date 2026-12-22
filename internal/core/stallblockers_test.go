package core

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const dangerBot = "life360-danger-bot_life360"

// approvedPR is greenPR with the two approvals the develop ruleset needs (alice on the
// head, bob on an older commit: stale approvals count), so it has no approvals blocker.

// assessBlocked is AssessStall with the blockers ProcessStalls adds, under rs.
func assessBlocked(pr StallPR, now time.Time, rs StallRules) StallVerdict {
	v := AssessStall(pr, now, time.Hour)
	if v.Stalled {
		v.Blockers = stallBlockers(pr, v, rs)
	}
	return v
}
func approvedPR() StallPR {
	pr := greenPR(1)
	pr.Reviews = append(pr.Reviews, StallReview{Author: "bob", State: "APPROVED", CommitOID: "old", At: stallT0.Add(-2 * time.Hour)})
	return pr
}

// blockerKey is a blocker as the table tests compare it.
func blockerKey(b StallBlocker) string {
	k := b.Class + " " + b.Code + " " + b.Who
	if b.Actionable {
		k += " +agent"
	}
	if b.Draft {
		k += " +draft"
	}
	return k
}

func blockerKeys(v StallVerdict) string {
	var ks []string
	for _, b := range v.Blockers {
		ks = append(ks, blockerKey(b))
	}
	return strings.Join(ks, "; ")
}

func TestStallBlockers(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	old := stallT0.Add(-time.Hour)
	asked := stallT0.Add(-30 * time.Minute)
	th := func(id, path string, voices ...string) StallThread {
		// voices in order: the first opened it, the last spoke last.
		return StallThread{ID: id, Path: path, Opener: voices[0], LastAuthor: voices[len(voices)-1], LastAt: old,
			Replied: containsOther(voices), Voices: dedupe(voices)}
	}
	codeowners := func(voices ...string) StallThread {
		t := th("CO", ".github/CODEOWNERS", append([]string{dangerBot}, voices...)...)
		t.Report, t.Owner = StallDangerCodeowners, "life360/gt-subs-android"
		return t
	}
	danger := func(report string) func(*StallPR) {
		return func(p *StallPR) {
			p.Opinions = []StallReview{{Author: dangerBot, State: "CHANGES_REQUESTED", CommitOID: "old", At: old, ID: "PRR_d", Report: report}}
		}
	}
	crStale := func(p *StallPR) { // as gathered: in Reviews, and in Opinions with its id
		r := StallReview{Author: "coderabbitai", State: "CHANGES_REQUESTED", CommitOID: "old", At: old}
		p.Reviews = append(p.Reviews, r)
		r.ID = "PRR_cr"
		p.Opinions = []StallReview{r}
	}
	cases := []struct {
		name string
		edit func(*StallPR)
		want string
		what string // a substring of the first blocker's What
	}{
		{"nothing visible", func(p *StallPR) {}, "quiet quiet user", "check branch protection"},
		{"resolved threads hold nothing", func(p *StallPR) {
			p.Threads = []StallThread{{Resolved: true, Opener: "alice", LastAuthor: "alice", LastAt: old}}
		}, "quiet quiet user", ""},
		// a: the author answered last.
		{"a: a person's thread you answered", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "alice", "me")} },
			"addressed addressed-unresolved user +agent", "verify the fix at the head and resolve alice's thread on B.kt"},
		{"a: a bot's thread you answered", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "coderabbitai", "me")} },
			"addressed addressed-bot user +agent", "resolve coderabbitai's thread"},
		// a′: the file left the diff.
		{"a′: the thread's file is no longer in the diff", func(p *StallPR) {
			p.Files, p.FilesComplete = []string{"a/C.kt"}, true
			p.Threads = []StallThread{th("T", "a/B.kt", "alice", "alice")}
		}, "moot awaiting-reply user +agent", "B.kt is no longer in the diff"},
		{"a′ needs the whole file list", func(p *StallPR) {
			p.Files, p.FilesComplete = []string{"a/C.kt"}, false
			p.Threads = []StallThread{th("T", "a/B.kt", "alice", "alice")}
		}, "needs-fix awaiting-reply user +agent", ""},
		{"a′ not while the file is in the diff", func(p *StallPR) {
			p.Files, p.FilesComplete = []string{"a/B.kt"}, true
			p.Threads = []StallThread{th("T", "a/B.kt", "alice", "me")}
		}, "addressed addressed-unresolved user +agent", ""},
		// b: an open finding.
		{"b: a person's finding you haven't answered", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "alice")} },
			"needs-fix awaiting-reply user +agent", "fix or answer alice's finding on B.kt"},
		{"b: a bot's finding you haven't answered", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "coderabbitai")} },
			"needs-fix awaiting-reply-bot user +agent", "coderabbitai's finding"},
		{"b: the bot answered your fix back", func(p *StallPR) {
			p.Threads = []StallThread{th("T", "a/B.kt", "coderabbitai", "me", "coderabbitai")}
		}, "needs-fix awaiting-reply-bot user +agent", "coderabbitai still disputes the fix on B.kt"},
		{"the bot asks for verification on a real device: a person must run it", func(p *StallPR) {
			t := th("T", "a/B.kt", "coderabbitai", "me", "coderabbitai")
			t.DeviceCheck = true
			p.Threads = []StallThread{t}
		}, "device-check awaiting-reply-bot user", "coderabbitai asks for verification on a real device on B.kt: a person must run it"},
		{"a person asking for a device check is still a reply to draft", func(p *StallPR) {
			t := th("T", "a/B.kt", "alice", "me", "alice")
			t.DeviceCheck = true // never set for a person's thread; the person case wins anyway
			p.Threads = []StallThread{t}
		}, "needs-reply awaiting-reply user +agent +draft", "reply to alice on B.kt"},
		// c: a person answered the author back.
		{"c: a person answered your reply", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "alice", "me", "alice")} },
			"needs-reply awaiting-reply user +agent +draft", "reply to alice on B.kt"},
		{"c: a person replied on your own thread", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "me", "alice")} },
			"needs-reply awaiting-reply user +agent +draft", "reply to alice"},
		{"your own note", func(p *StallPR) { p.Threads = []StallThread{th("T", "a/B.kt", "me")} },
			"own-thread own-thread user", "your own note on B.kt"},
		// d: Danger CODEOWNERS.
		{"d: CODEOWNERS ack nobody answered", func(p *StallPR) { p.Threads = []StallThread{codeowners()} },
			"codeowners awaiting-reply-bot user +agent", "ack the CODEOWNERS change for life360/gt-subs-android"},
		{"d: you asked the owner", func(p *StallPR) { p.Threads = []StallThread{codeowners("me")} },
			"codeowners addressed-bot life360/gt-subs-android", "answer your CODEOWNERS ask"},
		{"d: the owner answered", func(p *StallPR) { p.Threads = []StallThread{codeowners("me", "dana")} },
			"codeowners awaiting-reply-bot user +agent", "someone answered on the CODEOWNERS thread for life360/gt-subs-android"},
		{"d: the owner answered and you thanked them last", func(p *StallPR) { p.Threads = []StallThread{codeowners("me", "dana", "me")} },
			"codeowners addressed-bot user +agent", "someone answered"},
		// android#43654: an agent posted the ask under the author's account, and another
		// tool took it for the ack. The author's replies are never the team's ack.
		{"d: only your own replies (the ask, twice) are no ack", func(p *StallPR) { p.Threads = []StallThread{codeowners("me", "me")} },
			"codeowners addressed-bot life360/gt-subs-android", "answer your CODEOWNERS ask"},
		{"d: a bot's reply after your ask is no ack", func(p *StallPR) { p.Threads = []StallThread{codeowners("me", "coderabbitai")} },
			"codeowners awaiting-reply-bot life360/gt-subs-android", "answer your CODEOWNERS ask"},
		{"d: a Danger thread that isn't CODEOWNERS is a bot finding", func(p *StallPR) {
			p.Threads = []StallThread{th("T", "a/B.kt", dangerBot)}
		}, "needs-fix awaiting-reply-bot user +agent", ""},
		// CodeRabbit.
		{"CodeRabbit's stale change request, threads resolved", crStale, "review-bot agentic-reviewer user +agent",
			"post '@coderabbitai review': its change request at old stands"},
		{"CodeRabbit's change request with its thread open: the thread is the blocker", func(p *StallPR) {
			crStale(p)
			p.Threads = []StallThread{th("T", "a/B.kt", "coderabbitai")}
		}, "needs-fix awaiting-reply-bot user +agent", ""},
		{"CodeRabbit paused", func(p *StallPR) {
			crStale(p)
			p.Comments = []StallEvent{{Author: "coderabbitai", At: old, Edited: asked, Marks: []string{stallMarkPaused}}}
		}, "review-bot agentic-reviewer user +agent", "post '@coderabbitai resume', then '@coderabbitai review'"},
		{"CodeRabbit withheld its approval (and paused)", func(p *StallPR) {
			crStale(p)
			p.Comments = []StallEvent{{Author: "coderabbitai", At: old, Edited: asked, Marks: []string{stallMarkPaused, stallMarkWithheld}}}
		}, "review-bot agentic-reviewer user +agent", "post '@coderabbitai full review'"},
		{"you asked CodeRabbit after it last spoke", func(p *StallPR) {
			crStale(p)
			p.Comments = []StallEvent{{Author: "coderabbitai", At: old, Marks: []string{stallMarkPaused}},
				{Author: "me", At: asked, Marks: []string{"cmd:review"}}}
		}, "review-bot agentic-reviewer coderabbitai", "re-review (you asked"},
		{"CodeRabbit answered your ask by withholding approval", func(p *StallPR) {
			crStale(p)
			p.Comments = []StallEvent{{Author: "me", At: old.Add(time.Minute), Marks: []string{"cmd:review"}},
				{Author: "coderabbitai", At: old.Add(-time.Hour), Edited: asked, Marks: []string{stallMarkWithheld}}}
		}, "review-bot agentic-reviewer user +agent", "full review"},
		{"a mention of CodeRabbit isn't an ask", func(p *StallPR) {
			crStale(p)
			p.Comments = []StallEvent{{Author: "me", At: asked, Mentions: []string{"coderabbitai"}}}
		}, "review-bot agentic-reviewer user +agent", "post '@coderabbitai review'"},
		{"CodeRabbit approved on an old commit: nothing to do", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "APPROVED", CommitOID: "old", At: old})
		}, "quiet quiet user", ""},
		// claude[bot]: the user's call, always.
		{"claude[bot] requests changes on the head", func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "claude", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old}}
			p.Reviews = append(p.Reviews, p.Opinions[0])
		}, "review-bot agentic-reviewer user", "decide whether to re-trigger claude (never automatic)"},
		{"claude[bot]'s stale change request, its threads resolved: still never automatic", func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "claude[bot]", State: "CHANGES_REQUESTED", CommitOID: "old", At: old}}
		}, "review-bot agentic-reviewer user", "re-trigger claude[bot]"},
		{"claude[bot] commented on an old commit: it holds nothing", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "claude", State: "COMMENTED", CommitOID: "old", At: old})
		}, "quiet quiet user", ""},
		{"claude[bot]'s review was dismissed", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "claude", State: "CHANGES_REQUESTED", CommitOID: "old", At: old},
				StallReview{Author: "claude", State: "DISMISSED", CommitOID: "old", At: old.Add(time.Minute)})
		}, "quiet quiet user", ""},
		{"claude[bot] approved an old commit: it stands", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "claude[bot]", State: "APPROVED", CommitOID: "old", At: old})
		}, "quiet quiet user", ""},
		// Danger change requests.
		{"Danger FUE2: draft the ask", danger(StallDangerFUE2), "script script-report user +agent +draft",
			"draft the ask to life360/gt-onboarding-android"},
		{"Danger FUE2: you asked the team", func(p *StallPR) {
			danger(StallDangerFUE2)(p)
			p.Comments = []StallEvent{{Author: "me", At: asked, Mentions: []string{"life360/gt-onboarding-android", "sma_life360"}}}
		}, "script script-report life360/gt-onboarding-android", "clear Danger's FUE2 E2E review"},
		{"Danger FUE2: an ask before the report doesn't count", func(p *StallPR) {
			danger(StallDangerFUE2)(p)
			p.Comments = []StallEvent{{Author: "me", At: old.Add(-time.Minute), Mentions: []string{"life360/gt-onboarding-android"}}}
		}, "script script-report user +agent +draft", ""},
		{"Danger FUE2: someone else's mention isn't your ask", func(p *StallPR) {
			danger(StallDangerFUE2)(p)
			p.Comments = []StallEvent{{Author: "alice", At: asked, Mentions: []string{"life360/gt-onboarding-android"}}}
		}, "script script-report user +agent +draft", ""},
		{"Danger line count on a docs-only PR", func(p *StallPR) {
			danger(StallDangerLOC)(p)
			p.Files, p.FilesComplete = []string{"README.md", "docs/guide.txt"}, true
		}, "script script-report user", "OK dismissing Danger's line-count review (docs-only PR)"},
		{"Danger line count on a code PR", func(p *StallPR) {
			danger(StallDangerLOC)(p)
			p.Files, p.FilesComplete = []string{"README.md", "a/B.kt"}, true
		}, "script script-report user", "split the PR"},
		{"Danger line count, file list incomplete", func(p *StallPR) {
			danger(StallDangerLOC)(p)
			p.Files = []string{"README.md"}
		}, "script script-report user", "split the PR"},
		{"an unknown Danger report", danger(""), "script script-report user +agent", "read " + dangerBot + "'s report"},
		{"a dismissed Danger report holds nothing", func(p *StallPR) {
			danger(StallDangerFUE2)(p)
			p.Reviews = append(p.Reviews, StallReview{Author: dangerBot, State: "DISMISSED", CommitOID: "old", At: asked})
		}, "quiet quiet user", ""},
		// People's change requests.
		{"a person's change request", func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "carol", State: "CHANGES_REQUESTED", CommitOID: "old", At: old, ID: "PRR_c"}}
		}, "human-review changes-requested carol", "re-review"},
		// Stacked and behind.
		{"stacked on a gathered PR", func(p *StallPR) { *p = greenPR(1); p.Base, p.BasePR = "feature-x", 7 },
			"stacked stacked #7", "land first: this PR is stacked on feature-x"},
		{"stacked on a branch with no PR known", func(p *StallPR) { p.Base = "feature-x" }, "stacked stacked base branch feature-x", ""},
		{"behind its base", func(p *StallPR) { p.MergeState = "BEHIND" }, "behind behind-base user", "update the branch with develop"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := approvedPR()
			c.edit(&pr)
			v := assessBlocked(pr, now, testStallRules)
			if !v.Stalled {
				t.Fatalf("not stalled: %s", v.Skip)
			}
			if got := blockerKeys(v); got != c.want {
				t.Fatalf("blockers %q, want %q (%+v)", got, c.want, v.Blockers)
			}
			if !strings.Contains(v.Blockers[0].What, c.what) {
				t.Fatalf("what %q, want it to contain %q", v.Blockers[0].What, c.what)
			}
			if v.Blockers[0].Since.IsZero() {
				t.Fatalf("no since: %+v", v.Blockers[0])
			}
		})
	}
}

// Approvals: GitHub's review decision is authoritative; without one, every approver
// GitHub could count is counted (bots too, as it counts coderabbitai's), stale ones
// included; a required reviewer team is named when the PR changes its paths.
func TestStallApprovalBlockers(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	old := stallT0.Add(-time.Hour)
	team := StallRules{Approvals: 2, Teams: []StallRequiredTeam{{Slug: "life360/mobile-release-team", Patterns: []string{".buildkite/**", "Dangerfile*"}}}}
	cases := []struct {
		name  string
		edit  func(*StallPR)
		want  string
		what  string
		rules StallRules // testStallRules when zero
	}{
		// Approvals: GitHub's decision is authoritative.
		{"APPROVED with one person's approval: GitHub counted enough", func(p *StallPR) { *p = greenPR(1) }, "quiet quiet user", "", StallRules{}},
		{"approval required, one counted", func(p *StallPR) {
			*p = greenPR(1)
			p.ReviewDecision, p.Requested = "REVIEW_REQUIRED", []string{"carol", "coderabbitai", "alice", "life360/gt-subs-android"}
		}, "approvals needs-review carol, life360/gt-subs-android", "approve: GitHub still requires approval (1 of 2 counted: alice)", StallRules{}},
		{"approval required, nobody requested", func(p *StallPR) { *p = greenPR(1); p.ReviewDecision = "REVIEW_REQUIRED" },
			"approvals needs-review reviewers", "(1 of 2 counted: alice)", StallRules{}},
		{"approval required with two counted (a required reviewer)", func(p *StallPR) {
			p.ReviewDecision, p.Requested = "REVIEW_REQUIRED", []string{"life360/mobile-release-android"}
		}, "approvals needs-review life360/mobile-release-android", "(2 of 2 counted: alice, bob)", StallRules{}},
		{"no decision: a bot's approval is counted, as GitHub counts coderabbitai's", func(p *StallPR) {
			*p = greenPR(1)
			p.ReviewDecision = ""
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "APPROVED", CommitOID: "old", At: old})
		}, "quiet quiet user", "", StallRules{}},
		{"no decision: one counted", func(p *StallPR) { *p = greenPR(1); p.ReviewDecision = "" },
			"approvals needs-review reviewers", "approve: 1 of 2 counted: alice", StallRules{}},
		{"no decision: stale approvals count", func(p *StallPR) { p.ReviewDecision = "" }, "quiet quiet user", "", StallRules{}},
		{"no decision: the same person twice is one approval", func(p *StallPR) {
			*p = greenPR(1)
			p.ReviewDecision = ""
			p.Reviews = append(p.Reviews, StallReview{Author: "alice", State: "APPROVED", CommitOID: "old", At: stallT0.Add(-3 * time.Hour)})
		}, "approvals needs-review reviewers", "1 of 2 counted", StallRules{}},
		{"no decision: the author's approval isn't counted", func(p *StallPR) {
			*p = greenPR(1)
			p.ReviewDecision = ""
			p.Reviews = append(p.Reviews, StallReview{Author: "me", State: "APPROVED", CommitOID: "headsha1", At: old})
		}, "approvals needs-review reviewers", "1 of 2 counted: alice", StallRules{}},
		{"changes requested hides the decision: the count decides", func(p *StallPR) {
			*p = greenPR(1)
			p.ReviewDecision = "CHANGES_REQUESTED"
		}, "approvals needs-review reviewers", "1 of 2 counted", StallRules{}},
		{"approval required and the PR changes a required team's paths", func(p *StallPR) {
			p.ReviewDecision, p.Requested = "REVIEW_REQUIRED", []string{"life360/mobile-release-team", "dana"}
			p.Files, p.FilesComplete = []string{"a/B.kt", ".buildkite/pipeline.yml"}, true
		}, "approvals needs-review life360/mobile-release-team, dana", "; life360/mobile-release-team must approve the paths it owns", team},
		{"a required team's paths, top-level glob", func(p *StallPR) {
			p.ReviewDecision = "REVIEW_REQUIRED"
			p.Files, p.FilesComplete = []string{"Dangerfile.df.kts"}, true
		}, "approvals needs-review life360/mobile-release-team", "must approve", team},
		{"a required team's paths untouched", func(p *StallPR) {
			p.ReviewDecision = "REVIEW_REQUIRED"
			p.Files, p.FilesComplete = []string{"a/B.kt", "x/.buildkite/y"}, true
		}, "approvals needs-review reviewers", "(2 of 2 counted: alice, bob)", team},
		{"a required team, file list incomplete: not named", func(p *StallPR) {
			p.ReviewDecision = "REVIEW_REQUIRED"
			p.Files = []string{".buildkite/pipeline.yml"}
		}, "approvals needs-review reviewers", "", team},
		{"APPROVED holds nothing even on a required team's paths", func(p *StallPR) {
			p.Files, p.FilesComplete = []string{".buildkite/pipeline.yml"}, true
		}, "quiet quiet user", "", team},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := approvedPR()
			c.edit(&pr)
			rs := c.rules
			if rs.Approvals == 0 {
				rs = testStallRules
			}
			v := assessBlocked(pr, now, rs)
			if !v.Stalled {
				t.Fatalf("not stalled: %s", v.Skip)
			}
			if got := blockerKeys(v); got != c.want {
				t.Fatalf("blockers %q, want %q (%+v)", got, c.want, v.Blockers)
			}
			if !strings.Contains(v.Blockers[0].What, c.what) {
				t.Fatalf("what %q, want it to contain %q", v.Blockers[0].What, c.what)
			}
		})
	}
}

// Ruleset file patterns: "**" crosses folders, "*" and "?" don't.
func TestStallGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, file string
		want          bool
	}{
		{".buildkite/**", ".buildkite/pipeline.yml", true},
		{".buildkite/**", ".buildkite/a/b/c.sh", true},
		{".buildkite/**", "x/.buildkite/y", false},
		{"Dangerfile*", "Dangerfile.df.kts", true},
		{"Dangerfile*", "a/Dangerfile", false},
		{"scripts/test/**", "scripts/testing/x", false},
		{"scripts/*.sh", "scripts/run.sh", true},
		{"scripts/*.sh", "scripts/a/run.sh", false},
		{"a?c", "abc", true},
		{"a?c", "a/c", false},
		{"a.b", "aXb", false},
	} {
		if got := stallTouches([]string{c.file}, []string{c.pattern}); got != c.want {
			t.Errorf("%q vs %q: %v, want %v", c.pattern, c.file, got, c.want)
		}
	}
}

func containsOther(voices []string) bool {
	for _, v := range voices {
		if v != voices[0] {
			return true
		}
	}
	return false
}

func dedupe(xs []string) []string {
	var out []string
	for _, x := range xs {
		if !containsStr(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// Blockers carry the ids and times a session needs: the thread's id and file, the
// review's id, and since when each has waited.
func TestStallBlockerIDsAndSince(t *testing.T) {
	pr := approvedPR()
	asked := stallT0.Add(-20 * time.Minute)
	pr.Threads = []StallThread{{ID: "PRRT_1", Path: ".github/CODEOWNERS", Opener: dangerBot, LastAuthor: "me", LastAt: asked, Replied: true,
		Voices: []string{dangerBot, "me"}, Report: StallDangerCodeowners, Owner: "life360/gt-subs-android"}}
	pr.Opinions = []StallReview{{Author: dangerBot, State: "CHANGES_REQUESTED", CommitOID: "old", At: stallT0.Add(-time.Hour), ID: "PRR_d", Report: StallDangerFUE2}}
	pr.Comments = []StallEvent{{Author: "me", At: asked, Mentions: []string{"life360/gt-onboarding-android"}}}
	v := assessBlocked(pr, stallT0.Add(2*time.Hour), testStallRules)
	if len(v.Blockers) != 2 {
		t.Fatalf("blockers %+v", v.Blockers)
	}
	co, fue := v.Blockers[0], v.Blockers[1]
	if co.Thread != "PRRT_1" || co.Path != ".github/CODEOWNERS" || !co.Since.Equal(asked) || co.Who != "life360/gt-subs-android" {
		t.Errorf("codeowners %+v", co)
	}
	if fue.Review != "PRR_d" || !fue.Since.Equal(asked) || fue.Who != "life360/gt-onboarding-android" {
		t.Errorf("fue2 %+v", fue)
	}
	if v.Actionable() {
		t.Error("both wait on teams: not actionable")
	}
}

func TestStallVerdictActionable(t *testing.T) {
	wait := StallBlocker{Class: StallBlockApprovals, Who: "carol"}
	act := StallBlocker{Class: StallBlockNeedsFix, Who: StallUser, Actionable: true}
	draft := StallBlocker{Class: StallBlockNeedsReply, Who: StallUser, Actionable: true, Draft: true}
	user := StallBlocker{Class: StallBlockReviewBot, Who: StallUser} // claude[bot]: the user's decision
	for _, c := range []struct {
		name string
		bs   []StallBlocker
		want bool
	}{
		{"none", nil, false},
		{"all wait on people or the user", []StallBlocker{wait, user}, false},
		{"one fix among waits", []StallBlocker{wait, act, user}, true},
		{"a draft to write", []StallBlocker{wait, draft}, true},
	} {
		if got := (StallVerdict{Blockers: c.bs}).Actionable(); got != c.want {
			t.Errorf("%s: actionable %v, want %v", c.name, got, c.want)
		}
	}
}

// A stacked PR names the gathered PR under it.
func TestAssessStallsFindsTheBasePR(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	base, top := approvedPR(), approvedPR()
	base.Number, top.Number, top.Base = 7, 8, "feature-x"
	in := func(pr StallPR) *StallInput {
		return &StallInput{Author: pr.Author, DefaultBranch: pr.DefaultBranch, CommittedAt: pr.CommittedAt, Rollup: pr.Rollup,
			Checks: pr.Checks, ChecksComplete: pr.ChecksComplete, Reviews: pr.Reviews}
	}
	facts := Facts{PRs: []PRFact{
		{Number: 7, AuthoredByMe: true, Branch: "feature-x", Base: "develop", RD: "APPROVED", MS: "BLOCKED", HeadOid: "headsha1", Stall: in(base)},
		{Number: 8, AuthoredByMe: true, Branch: "feature-y", Base: "feature-x", RD: "APPROVED", MS: "BLOCKED", HeadOid: "headsha1", Stall: in(top)},
	}}
	es := AssessStalls(facts, nil, now, time.Hour)
	if err := addStallBlockers(es, nil, now, noStallBodies, func(string) (StallRules, error) { return testStallRules, nil }); err != nil {
		t.Fatal(err)
	}
	if len(es) != 2 || es[0].PR.BasePR != 0 || es[1].PR.BasePR != 7 {
		t.Fatalf("entries %+v", es)
	}
	if got := blockerKeys(es[1].Verdict); got != "stacked stacked #7" {
		t.Fatalf("blockers %q", got)
	}
}

// Danger's CODEOWNERS threads for one owner are one line; the earliest since wins.
func TestStallBlockerGroups(t *testing.T) {
	t1, t2 := stallT0, stallT0.Add(-time.Hour)
	v := StallVerdict{Blockers: []StallBlocker{
		{Who: "aadams_life360", What: "ack", Thread: "A", Since: t1},
		{Who: StallUser, What: "fix", Thread: "B", Since: t1},
		{Who: "aadams_life360", What: "ack", Thread: "C", Since: t2},
	}}
	gs := StallBlockerGroups(v)
	if len(gs) != 2 || gs[0].N != 2 || strings.Join(gs[0].Threads, ",") != "A,C" || !gs[0].Since.Equal(t2) || gs[1].N != 1 {
		t.Fatalf("groups %+v", gs)
	}
	if gs[0].Short() != "aadams_life360 — ack (x2)" || gs[1].Short() != "user — fix" {
		t.Fatalf("short %q / %q", gs[0].Short(), gs[1].Short())
	}
	if StallBlockerGroups(StallVerdict{}) != nil {
		t.Fatal("no blockers, yet groups")
	}
}

// The reading of comment bodies: CodeRabbit's states only from CodeRabbit, commands and
// mentions only from people, and nothing from other bots.
func TestStallCommentFacts(t *testing.T) {
	paused := "<!-- This is an auto-generated comment: review paused by coderabbit.ai -->"
	for _, c := range []struct {
		author, body    string
		marks, mentions string
	}{
		{"coderabbitai", paused + "\n**Automatic approval withheld**", "paused,withheld", ""},
		{"coderabbitai[bot]", paused, "paused", ""},
		{"coderabbitai", "@coderabbitai review", "", ""},
		{"me", paused + "\n@coderabbitai review\n  @CodeRabbitAI Full Review please\n@coderabbitai resume", "cmd:review,cmd:full review,cmd:resume", "coderabbitai,CodeRabbitAI"},
		{"me", "Thanks @coderabbitai review it again", "", "coderabbitai"},
		{"me", "ping @life360/gt-onboarding-android and @sma_life360. mail a@b.com", "", "life360/gt-onboarding-android,sma_life360"},
		{dangerBot, "@life360/gt-onboarding-android please", "", ""},
		{"me", "", "", ""},
	} {
		m, n := stallCommentFacts(c.author, c.body)
		if strings.Join(m, ",") != c.marks || strings.Join(n, ",") != c.mentions {
			t.Errorf("%s %q: marks %v mentions %v, want %q %q", c.author, c.body, m, n, c.marks, c.mentions)
		}
	}
}

// The Danger table: each report is told by its marker, from the bodies seen on real PRs.
func TestStallReportKind(t *testing.T) {
	for _, c := range []struct{ body, kind, owner string }{
		{`<td>@aadams_life360, please review these changes to your code ownership</td>`, StallDangerCodeowners, "aadams_life360"},
		{`<span></span>@life360/gt-subs-android, please review these changes to your code ownership</td>`, StallDangerCodeowners, "life360/gt-subs-android"},
		{"Once you've done this, a reviewer can dismiss this review.\n\n<!-- danger-joiner-fue2-e2e-block -->", StallDangerFUE2, ""},
		{"The PR is 1011 lines (excluding res directories) which exceeds the size limit of 1,000 added or modified lines.", StallDangerLOC, ""},
		{"## 📊 Full Coverage Report", "", ""},
		{"", "", ""},
	} {
		if k := stallReportKind(c.body); k != c.kind {
			t.Errorf("%q: kind %q, want %q", c.body, k, c.kind)
		}
		if o := stallCodeOwner(c.body); o != c.owner {
			t.Errorf("%q: owner %q, want %q", c.body, o, c.owner)
		}
	}
}

// stalled.json keeps the blockers, and a file written before they existed still reads:
// its verdicts have none, so nothing is actionable.
func TestStalledJSONBlockersRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	pr := approvedPR()
	pr.Threads = []StallThread{{ID: "PRRT_1", Path: "a/B.kt", Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: stallT0, Voices: []string{"coderabbitai"}}}
	v := assessBlocked(pr, stallT0.Add(2*time.Hour), testStallRules)
	if err := a.WriteStalled("2026-12-15T14:00:00Z", []StallEntry{{PR: pr, Verdict: v}}); err != nil {
		t.Fatal(err)
	}
	f, err := a.ReadStalled()
	if err != nil {
		t.Fatal(err)
	}
	got := f.PRs[0].Verdict
	if len(got.Blockers) != 1 || got.Blockers[0] != v.Blockers[0] || !got.Actionable() {
		t.Fatalf("round trip %+v, want %+v", got.Blockers, v.Blockers)
	}
	raw, _ := os.ReadFile(a.StalledPath)
	if !strings.Contains(string(raw), `"blockers"`) || !strings.Contains(string(raw), `"thread": "PRRT_1"`) || strings.Contains(string(raw), `"review": ""`) {
		t.Fatalf("stalled.json %s", raw)
	}

	legacy := `{"generatedAt":"2026-12-15T14:00:00Z","threshold":"1h","prs":[{"number":3,"title":"t","url":"u",
	  "verdict":{"stalled":true,"head":"h","ciDone":"2026-12-15T12:00:00Z","since":"2026-12-15T12:00:00Z","idle":7200000000000,
	  "reasons":[{"code":"quiet","text":"q"}]}}]}`
	if err := os.WriteFile(a.StalledPath, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err = a.ReadStalled()
	if err != nil {
		t.Fatal(err)
	}
	if lv := f.PRs[0].Verdict; !lv.Stalled || lv.Blockers != nil || lv.Actionable() || StallDetail(lv, true) != "stalled: q" {
		t.Fatalf("legacy verdict %+v", lv)
	}
	// A verdict with no blockers writes no "blockers" key, as before.
	b, _ := json.Marshal(StallVerdict{Stalled: true})
	if strings.Contains(string(b), "blockers") {
		t.Fatalf("empty blockers written: %s", b)
	}
}
