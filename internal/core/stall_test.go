package core

import (
	"strings"
	"testing"
	"time"
)

var stallT0 = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) // when the fixture's CI finished

// greenPR is an approved PR whose checks all finished green at stallT0, with
// nothing since: stalled once an hour has passed.
func greenPR(n int) StallPR {
	return StallPR{Number: n, Title: "title", URL: "https://example/pull/1", Author: "me", HeadOID: "headsha1",
		ReviewDecision: "APPROVED", MergeState: "BLOCKED", Base: "develop", DefaultBranch: "develop", CommittedAt: stallT0.Add(-time.Hour), Rollup: "SUCCESS", ChecksComplete: true,
		Checks: []StallCheck{
			{Name: "build", Status: "COMPLETED", Result: "SUCCESS", Done: stallT0.Add(-5 * time.Minute)},
			{Name: "lint", Status: "COMPLETED", Result: "NEUTRAL", Done: stallT0.Add(-10 * time.Minute)},
			{Name: "optional", Status: "COMPLETED", Result: "SKIPPED", Done: stallT0.Add(-20 * time.Minute)},
			{Name: "buildkite", Result: "SUCCESS", Done: stallT0},
		},
		Reviews: []StallReview{{Author: "alice", State: "APPROVED", CommitOID: "headsha1", At: stallT0.Add(-30 * time.Minute)}},
	}
}

func codes(v StallVerdict) string {
	var cs []string
	for _, r := range v.Reasons {
		cs = append(cs, r.Code)
	}
	return strings.Join(cs, ",")
}

func TestAssessNotStalled(t *testing.T) {
	later := stallT0.Add(3 * time.Hour)
	cases := []struct {
		name string
		edit func(*StallPR)
		now  time.Time
		skip string
	}{
		{"draft", func(p *StallPR) { p.Draft = true }, later, "draft"},
		{"rollup failing", func(p *StallPR) { p.Rollup = "FAILURE" }, later, "CI not green (FAILURE)"},
		{"rollup pending", func(p *StallPR) { p.Rollup = "PENDING" }, later, "CI not green (PENDING)"},
		{"no rollup", func(p *StallPR) { p.Rollup = "" }, later, "CI not green (none)"},
		{"check running", func(p *StallPR) { p.Checks[0].Status, p.Checks[0].Result = "IN_PROGRESS", "" }, later, "CI not green (build: IN_PROGRESS)"},
		{"check failed", func(p *StallPR) { p.Checks[0].Result = "FAILURE" }, later, "CI not green (build: COMPLETED FAILURE)"},
		{"check needs action", func(p *StallPR) { p.Checks[1].Result = "ACTION_REQUIRED" }, later, "CI not green (lint: COMPLETED ACTION_REQUIRED)"},
		{"status pending", func(p *StallPR) { p.Checks[3].Result = "PENDING" }, later, "CI not green (buildkite: PENDING)"},
		{"checks truncated", func(p *StallPR) { p.ChecksComplete = false }, later, "too many checks to judge"},
		{"no checks", func(p *StallPR) { p.Checks = nil }, later, "no finished checks"},
		{"no reviews", func(p *StallPR) { p.Reviews = nil }, later, "no standing approval"},
		{"only a bot approved", func(p *StallPR) {
			p.Reviews = []StallReview{{Author: "coderabbitai", State: "APPROVED", CommitOID: "headsha1", At: stallT0.Add(-time.Hour)}}
		}, later, "no standing approval"},
		{"approval superseded by the same reviewer's change request", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "alice", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(-20 * time.Minute)})
		}, later, "no standing approval"},
		{"approval dismissed", func(p *StallPR) { p.Reviews[0].State = "DISMISSED" }, later, "no standing approval"},
		{"author approving themself", func(p *StallPR) { p.Reviews[0].Author = "me" }, later, "no standing approval"},
		{"mergeable", func(p *StallPR) { p.MergeState = "CLEAN" }, later, "GitHub can merge it (CLEAN)"},
		{"merge state unknown", func(p *StallPR) { p.MergeState = "UNKNOWN" }, later, "merge state unknown (UNKNOWN)"},
		{"merge state missing", func(p *StallPR) { p.MergeState = "" }, later, "merge state unknown (none)"},
		{"green under the threshold", func(p *StallPR) {}, stallT0.Add(59 * time.Minute), "active 59m ago (< 1h)"},
		{"comment after CI", func(p *StallPR) { p.Comments = []StallEvent{{Author: "bob", At: later.Add(-10 * time.Minute)}} }, later, "active 10m ago (< 1h)"},
		{"review after CI", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "COMMENTED", CommitOID: "headsha1", At: later.Add(-20 * time.Minute)})
		}, later, "active 20m ago (< 1h)"},
		{"thread reply after CI", func(p *StallPR) { p.Threads = []StallThread{{LastAuthor: "me", LastAt: later.Add(-5 * time.Minute)}} }, later, "active 5m ago (< 1h)"},
		{"commit after CI", func(p *StallPR) { p.CommittedAt = later.Add(-time.Minute) }, later, "active 1m ago (< 1h)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := greenPR(1)
			c.edit(&pr)
			v := AssessStall(pr, c.now, time.Hour)
			if v.Stalled || v.Skip != c.skip {
				t.Fatalf("got stalled=%v skip=%q, want skip %q", v.Stalled, v.Skip, c.skip)
			}
		})
	}
}

func TestAssessStalled(t *testing.T) {
	v := AssessStall(greenPR(1), stallT0.Add(time.Hour), time.Hour)
	if !v.Stalled || !v.CIDone.Equal(stallT0) || !v.Since.Equal(stallT0) || v.Idle != time.Hour || codes(v) != StallQuiet {
		t.Fatalf("at the threshold: %+v", v)
	}
	// Activity after CI restarts the clock: quiet an hour after it, the PR stalls.
	pr := greenPR(1)
	pr.Comments = []StallEvent{{Author: "bob", At: stallT0.Add(30 * time.Minute)}}
	v = AssessStall(pr, stallT0.Add(2*time.Hour), time.Hour)
	if !v.Stalled || !v.Since.Equal(stallT0.Add(30*time.Minute)) || v.Idle != 90*time.Minute {
		t.Fatalf("after late activity: %+v", v)
	}
}

// A check that re-completes on an unchanged head (Cycode re-scanning when the base
// moves) doesn't restart the stall clock while CI stayed green: the previous verdict's
// CIDone carries over. Anything else starts a fresh clock from the latest check.
func TestAssessStallCarriesCIDoneOnTheSameGreenHead(t *testing.T) {
	rescan := stallT0.Add(2 * time.Hour) // the re-completed check
	now := rescan.Add(10 * time.Minute)
	green := AssessStall(greenPR(1), stallT0.Add(30*time.Minute), time.Hour) // a gather before the re-scan
	redPR := greenPR(1)
	redPR.Checks[1].Result = "FAILURE" // build, checked first, finished green: no partial CIDone
	red := AssessStall(redPR, stallT0.Add(30*time.Minute), time.Hour)
	if !red.CIDone.IsZero() || red.Skip != "CI not green (lint: COMPLETED FAILURE)" {
		t.Fatalf("a red verdict must not record a CIDone to carry: %+v", red)
	}
	if green.HeadOID != "headsha1" || !green.CIDone.Equal(stallT0) {
		t.Fatalf("green verdict %+v", green)
	}
	otherHead, noHead, later := green, green, green
	otherHead.HeadOID = "oldhead0"
	noHead.HeadOID = "" // a stalled.json written before verdicts kept the head
	later.CIDone = rescan.Add(time.Minute)
	cases := []struct {
		name   string
		prev   StallVerdict
		edit   func(*StallPR)
		ciDone time.Time
		skip   string // "" for stalled
	}{
		{"same head, green before: clock kept", green, func(p *StallPR) {}, stallT0, ""},
		{"no previous verdict", StallVerdict{}, func(p *StallPR) {}, rescan, "active 10m ago (< 1h)"},
		{"previous verdict on another head", otherHead, func(p *StallPR) {}, rescan, "active 10m ago (< 1h)"},
		{"previous verdict without a head", noHead, func(p *StallPR) {}, rescan, "active 10m ago (< 1h)"},
		{"previous verdict red: a real rerun", red, func(p *StallPR) {}, rescan, "active 10m ago (< 1h)"},
		{"new head commit", green, func(p *StallPR) { p.HeadOID = "headsha2" }, rescan, "active 10m ago (< 1h)"},
		{"previous CIDone later is not taken", later, func(p *StallPR) {}, rescan, "active 10m ago (< 1h)"},
		{"activity still counts", green, func(p *StallPR) { p.Comments = []StallEvent{{Author: "bob", At: now.Add(-5 * time.Minute)}} }, stallT0, "active 5m ago (< 1h)"},
		{"red now, green before", green, func(p *StallPR) { p.Checks[0].Result = "FAILURE" }, time.Time{}, "CI not green (build: COMPLETED FAILURE)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := greenPR(1)
			pr.Checks = append(pr.Checks, StallCheck{Name: "Cycode: Secrets", Status: "COMPLETED", Result: "SUCCESS", Done: rescan})
			c.edit(&pr)
			pr.Prev = c.prev
			v := AssessStall(pr, now, time.Hour)
			if v.Stalled != (c.skip == "") || v.Skip != c.skip || !v.CIDone.Equal(c.ciDone) {
				t.Fatalf("got stalled=%v skip=%q ciDone=%v, want skip %q ciDone %v", v.Stalled, v.Skip, v.CIDone, c.skip, c.ciDone)
			}
			if c.skip == "" && (!v.Since.Equal(stallT0) || v.Idle != now.Sub(stallT0)) {
				t.Fatalf("clock not kept: %+v", v)
			}
		})
	}
}

func TestAssessReasons(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	old := stallT0.Add(-time.Hour)
	cases := []struct {
		name, want string
		edit       func(*StallPR)
	}{
		{"none", StallQuiet, func(p *StallPR) {}},
		{"addressed thread", StallAddressed, func(p *StallPR) {
			p.Threads = []StallThread{{LastAuthor: "me", LastAt: old}, {Resolved: true, LastAuthor: "me", LastAt: old}}
		}},
		{"resolved threads", StallQuiet, func(p *StallPR) {
			p.Threads = []StallThread{{Resolved: true, Opener: "alice", LastAuthor: "me", LastAt: old},
				{Resolved: true, Opener: "alice", LastAuthor: "alice", LastAt: old},
				{Resolved: true, Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old}}
		}},
		{"a person's thread nobody answered", StallAwaitingReply, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "alice", LastAuthor: "alice", LastAt: old}}
		}},
		{"a person's thread a bot replied to last", StallAwaitingReply, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "alice", LastAuthor: "coderabbitai", LastAt: old}}
		}},
		{"the author's own thread a person replied to", StallAwaitingReply, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "me", LastAuthor: "alice", LastAt: old}}
		}},
		{"the author's own thread nobody else commented on", StallOwnThread, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "me", LastAuthor: "me", LastAt: old}}
		}},
		{"the author's own thread a person replied to, author last", StallAddressed, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "me", LastAuthor: "me", LastAt: old, Replied: true}}
		}},
		{"the author's own thread, resolved", StallQuiet, func(p *StallPR) {
			p.Threads = []StallThread{{Resolved: true, Opener: "me", LastAuthor: "me", LastAt: old}}
		}},
		{"a review bot's thread nobody answered", StallAwaitingReplyBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old}}
		}},
		{"a script's thread nobody answered", StallAwaitingReplyBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "life360-danger-bot_life360", LastAuthor: "life360-danger-bot_life360", LastAt: old}}
		}},
		{"answered and unanswered, people's and bots'", StallAddressed + "," + StallAddressedBot + "," + StallAwaitingReply + "," + StallAwaitingReplyBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "alice", LastAuthor: "me", LastAt: old}, {Opener: "claude", LastAuthor: "me", LastAt: old},
				{Opener: "bob", LastAuthor: "bob", LastAt: old}, {Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old},
				{Resolved: true, Opener: "carol", LastAuthor: "carol", LastAt: old}}
		}},
		{"an old change request beyond the newest 50 reviews", StallChangesRequested, func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "old", At: old.Add(-48 * time.Hour)}}
			p.Reviews = append(manyComments(50), p.Reviews...)
		}},
		{"an old change request lifted by a newer approval in Reviews", StallQuiet, func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "old", At: old.Add(-48 * time.Hour)}}
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "APPROVED", CommitOID: "headsha1", At: old})
		}},
		{"an old script report lifted by a newer dismissal in Reviews", StallQuiet, func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "old", At: old.Add(-48 * time.Hour)}}
			p.Reviews = append(p.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "DISMISSED", CommitOID: "old", At: old})
		}},
		{"the author's own opinions are ignored", StallQuiet, func(p *StallPR) {
			p.Opinions = []StallReview{{Author: "me", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old}}
		}},
		{"changes requested", StallChangesRequested, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "old", At: old})
		}},
		{"a later comment doesn't lift a change request", StallChangesRequested, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "old", At: old},
				StallReview{Author: "bob", State: "COMMENTED", CommitOID: "headsha1", At: old})
		}},
		{"a later approval does", StallQuiet, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "old", At: old},
				StallReview{Author: "bob", State: "APPROVED", CommitOID: "headsha1", At: old})
		}},
		{"the author's own reviews are ignored", StallQuiet, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "me", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old})
		}},
		{"review required", StallNeedsReview, func(p *StallPR) { p.ReviewDecision = "REVIEW_REQUIRED" }},
		{"no decision, approval only on an old commit", StallNeedsReview, func(p *StallPR) {
			p.ReviewDecision, p.Reviews[0].CommitOID = "", "old"
		}},
		{"no decision, approved head", StallQuiet, func(p *StallPR) { p.ReviewDecision = "" }},
		{"approved decision without a head approval", StallQuiet, func(p *StallPR) { p.Reviews[0].CommitOID = "old" }},
		{"review bot on an old commit", StallAgentic, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "APPROVED", CommitOID: "old", At: old})
		}},
		{"review bot commented on the head", StallAgentic, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "claude", State: "COMMENTED", CommitOID: "headsha1", At: old})
		}},
		{"review bot requested changes on the head", StallAgentic, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old})
		}},
		{"review bot approved the head", StallQuiet, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "COMMENTED", CommitOID: "old", At: old.Add(-time.Hour)},
				StallReview{Author: "coderabbitai", State: "APPROVED", CommitOID: "headsha1", At: old})
		}},
		{"a review bot's thread answered", StallAddressedBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "coderabbitai", LastAuthor: "me", LastAt: old}}
		}},
		{"a script's thread answered", StallAddressedBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "life360-danger-bot_life360", LastAuthor: "me", LastAt: old}}
		}},
		{"a person's thread and a bot's thread answered", StallAddressed + "," + StallAddressedBot, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "alice", LastAuthor: "me", LastAt: old}, {Opener: "claude", LastAuthor: "me", LastAt: old}}
		}},
		{"script report requests changes", StallScript, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old})
		}},
		{"script report and a person both request changes", StallChangesRequested + "," + StallScript, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old},
				StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old})
		}},
		{"script report that only commented", StallQuiet, func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "life360-danger-bot_life360", State: "COMMENTED", CommitOID: "headsha1", At: old})
		}},
		{"several at once", StallAddressed + "," + StallNeedsReview + "," + StallAgentic, func(p *StallPR) {
			p.ReviewDecision = "REVIEW_REQUIRED"
			p.Threads = []StallThread{{LastAuthor: "me", LastAt: old}}
			p.Reviews = append(p.Reviews, StallReview{Author: "coderabbitai", State: "COMMENTED", CommitOID: "old", At: old})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := greenPR(1)
			c.edit(&pr)
			v := AssessStall(pr, now, time.Hour)
			if !v.Stalled || codes(v) != c.want {
				t.Fatalf("reasons %q (stalled=%v %q), want %q", codes(v), v.Stalled, v.Skip, c.want)
			}
		})
	}
}

// manyComments are n plain-comment reviews from a person, as fill a busy
// PR's newest 50.
func manyComments(n int) []StallReview {
	var out []StallReview
	for i := range n {
		out = append(out, StallReview{Author: "carol", State: "COMMENTED", CommitOID: "old", At: stallT0.Add(-time.Duration(n-i) * time.Minute)})
	}
	return out
}

// Bug of 2026-12-17: on android#43596 (56 reviews), Danger's standing change
// request from 12-05 had fallen out of reviews(last: 50).
func TestOldVerdictOnlyInOpinionsStands(t *testing.T) {
	pr := greenPR(1)
	old := stallT0.Add(-10 * 24 * time.Hour)
	pr.Reviews = append(manyComments(50), pr.Reviews...)
	pr.Opinions = []StallReview{pr.Reviews[len(pr.Reviews)-1],
		{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "old", At: old}}
	v := AssessStall(pr, stallT0.Add(2*time.Hour), time.Hour)
	if !v.Stalled || codes(v) != StallScript || !v.Automated {
		t.Fatalf("reasons %q automated %v (stalled %v %q), want script-report only", codes(v), v.Automated, v.Stalled, v.Skip)
	}
	// An approval known only from Opinions still counts as standing.
	pr = greenPR(1)
	pr.Opinions, pr.Reviews = pr.Reviews, manyComments(50)
	if v := AssessStall(pr, stallT0.Add(2*time.Hour), time.Hour); !v.Stalled {
		t.Fatalf("approval only in Opinions: %s", v.Skip)
	}
}

func TestAutomatedOnlyWhenNothingWaitsOnAPerson(t *testing.T) {
	now := stallT0.Add(2 * time.Hour)
	old := stallT0.Add(-time.Hour)
	danger := StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old}
	rabbit := StallReview{Author: "coderabbitai", State: "COMMENTED", CommitOID: "old", At: old}
	cases := []struct {
		name string
		want bool
		edit func(*StallPR)
	}{
		{"quiet", false, func(p *StallPR) {}},
		{"script report only", true, func(p *StallPR) { p.Reviews = append(p.Reviews, danger) }},
		{"review bot only", true, func(p *StallPR) { p.Reviews = append(p.Reviews, rabbit) }},
		{"bot thread only", true, func(p *StallPR) { p.Threads = []StallThread{{Opener: "claude", LastAuthor: "me", LastAt: old}} }},
		{"script report, review bot and bot thread", true, func(p *StallPR) {
			p.Reviews = append(p.Reviews, danger, rabbit)
			p.Threads = []StallThread{{Opener: "claude", LastAuthor: "me", LastAt: old}}
		}},
		{"script report but also needs a review", false, func(p *StallPR) {
			p.Reviews = append(p.Reviews, danger)
			p.ReviewDecision = "REVIEW_REQUIRED"
		}},
		{"review bot but a person requests changes", false, func(p *StallPR) {
			p.Reviews = append(p.Reviews, rabbit, StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: old})
		}},
		{"bot thread but also a person's thread", false, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "claude", LastAuthor: "me", LastAt: old}, {Opener: "alice", LastAuthor: "me", LastAt: old}}
		}},
		{"unanswered bot and script threads only", true, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old},
				{Opener: "life360-danger-bot_life360", LastAuthor: "life360-danger-bot_life360", LastAt: old}}
		}},
		// android#45097: one unresolved person's thread with no reply.
		{"an unanswered person's thread", false, func(p *StallPR) {
			p.Threads = []StallThread{{Opener: "alice", LastAuthor: "alice", LastAt: old}}
		}},
		// android#43596: a finding the author posted on their own PR waits on them.
		{"script report but also the author's own open thread", false, func(p *StallPR) {
			p.Reviews = append(p.Reviews, danger)
			p.Threads = []StallThread{{Opener: "me", LastAuthor: "me", LastAt: old}}
		}},
		{"script report but also an unanswered person's thread", false, func(p *StallPR) {
			p.Reviews = append(p.Reviews, danger)
			p.Threads = []StallThread{{Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: old}, {Opener: "alice", LastAuthor: "alice", LastAt: old}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pr := greenPR(1)
			c.edit(&pr)
			v := AssessStall(pr, now, time.Hour)
			if !v.Stalled || v.Automated != c.want {
				t.Fatalf("automated %v (reasons %q), want %v", v.Automated, codes(v), c.want)
			}
		})
	}
	// A PR that isn't stalled isn't automation-held either.
	pr := greenPR(1)
	pr.Reviews = append(pr.Reviews, danger)
	if v := AssessStall(pr, stallT0.Add(10*time.Minute), time.Hour); v.Stalled || v.Automated {
		t.Fatalf("not yet stalled: %+v", v)
	}
}

func TestReasonTextsNameTheDetails(t *testing.T) {
	pr := greenPR(1)
	pr.Threads = []StallThread{{LastAuthor: "me", LastAt: stallT0.Add(-time.Hour)}, {LastAuthor: "me", LastAt: stallT0.Add(-time.Hour)}}
	pr.Reviews = append(pr.Reviews, StallReview{Author: "coderabbitai", State: "COMMENTED", CommitOID: "0123456789", At: stallT0.Add(-time.Hour)})
	v := AssessStall(pr, stallT0.Add(2*time.Hour), time.Hour)
	got := v.Reasons[0].Text + " | " + v.Reasons[1].Text
	for _, want := range []string{"2 review threads you answered", "coderabbitai last reviewed 0123456, not the head headsha"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q lacks %q", got, want)
		}
	}
}

func TestAwaitingReplyTexts(t *testing.T) {
	pr := greenPR(1)
	pr.Threads = []StallThread{{Opener: "alice", LastAuthor: "alice"}, {Opener: "bob", LastAuthor: "bob"}, {Opener: "coderabbitai", LastAuthor: "coderabbitai"}}
	v := AssessStall(pr, stallT0.Add(2*time.Hour), time.Hour)
	if len(v.Reasons) != 2 || v.Reasons[0].Text != "2 review threads waiting on your reply" ||
		!strings.HasPrefix(v.Reasons[1].Text, "1 review-bot or script thread waiting on your reply") {
		t.Fatalf("reasons %+v", v.Reasons)
	}
}

func TestRoundDropsZeroUnits(t *testing.T) {
	for d, want := range map[time.Duration]string{30 * time.Second: "<1m", 45 * time.Minute: "45m",
		time.Hour: "1h", 2*time.Hour + 5*time.Minute + 40*time.Second: "2h5m", 10 * time.Hour: "10h"} {
		if got := StallRound(d); got != want {
			t.Errorf("StallRound(%v) = %q, want %q", d, got, want)
		}
	}
}

// Under the new rule: an approval on an older commit still counts, and so
// does one when another reviewer later requested changes (that's a reason,
// not a disqualifier). A comment after approving doesn't lift it.
func TestStandingApprovalsCount(t *testing.T) {
	later := stallT0.Add(3 * time.Hour)
	for _, c := range []struct {
		name string
		edit func(*StallPR)
	}{
		{"approval on an older commit", func(p *StallPR) { p.Reviews[0].CommitOID = "oldsha" }},
		{"another reviewer requests changes", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "bob", State: "CHANGES_REQUESTED", CommitOID: "headsha1", At: stallT0.Add(-20 * time.Minute)})
		}},
		{"approver comments afterwards", func(p *StallPR) {
			p.Reviews = append(p.Reviews, StallReview{Author: "alice", State: "COMMENTED", CommitOID: "headsha1", At: stallT0.Add(-20 * time.Minute)})
		}},
	} {
		pr := greenPR(1)
		c.edit(&pr)
		if v := AssessStall(pr, later, time.Hour); !v.Stalled {
			t.Errorf("%s: not stalled: %s", c.name, v.Skip)
		}
	}
}

// Unmergeable for a visible cause: each gets its own reason.
func TestMergeStateReasons(t *testing.T) {
	later := stallT0.Add(3 * time.Hour)
	for _, c := range []struct {
		state, base, want string
	}{
		{"BEHIND", "develop", "behind-base"},
		{"BLOCKED", "feature-x", "stacked"},
		{"BEHIND", "feature-x", "behind-base,stacked"},
		{"BLOCKED", "develop", "quiet"},
	} {
		pr := greenPR(1)
		pr.MergeState, pr.Base = c.state, c.base
		v := AssessStall(pr, later, time.Hour)
		if !v.Stalled || codes(v) != c.want {
			t.Errorf("%s on %s: stalled %v, codes %q, want %q", c.state, c.base, v.Stalled, codes(v), c.want)
		}
	}
	// With no default branch known, nothing is called stacked.
	pr := greenPR(1)
	pr.Base, pr.DefaultBranch = "feature-x", ""
	if v := AssessStall(pr, later, time.Hour); codes(v) != "quiet" {
		t.Errorf("unknown default branch: %q", codes(v))
	}
}

// A merge conflict is a pipeline issue, like red CI: panopticon's rebase job
// handles it, so a conflicted PR is never stalled, stacked or not.
func TestMergeConflictIsNotAStall(t *testing.T) {
	later := stallT0.Add(3 * time.Hour)
	for _, base := range []string{"develop", "feature-x"} {
		pr := greenPR(1)
		pr.MergeState, pr.Base = "DIRTY", base
		v := AssessStall(pr, later, time.Hour)
		if v.Stalled || v.Unknown || !strings.HasPrefix(v.Skip, "merge conflict") {
			t.Errorf("DIRTY on %s: stalled %v, unknown %v, skip %q", base, v.Stalled, v.Unknown, v.Skip)
		}
	}
}

// The merge queue is a pipeline issue (the user's rule): a queued PR is never stalled,
// even one that would be otherwise.
func TestMergeQueueIsNotAStall(t *testing.T) {
	pr := greenPR(1)
	pr.InMergeQueue = true
	v := AssessStall(pr, stallT0.Add(3*time.Hour), time.Hour)
	if v.Stalled || v.Unknown || v.Skip != "in the merge queue" {
		t.Fatalf("queued: %+v", v)
	}
}

// The TUI's indicator and detail line come from StallBadge / StallDetail: empty for a
// PR that isn't stalled or has no verdict.
func TestStallBadgeAndDetail(t *testing.T) {
	stalled := assessBlocked(greenPR(1), stallT0.Add(2*time.Hour+5*time.Minute), testStallRules)
	if got := StallBadge(stalled, true); got != "⌛ stalled 2h5m" {
		t.Fatalf("badge %q", got)
	}
	if got := StallDetail(stalled, true); got != "stalled [waiting on people]: user — nothing visible holds it: check branch protection" {
		t.Fatalf("detail %q", got)
	}
	bots := greenPR(1)
	bots.Reviews = append(bots.Reviews, StallReview{Author: "coderabbitai", State: "COMMENTED", CommitOID: "old", At: stallT0.Add(-time.Hour)},
		StallReview{Author: "claude", State: "CHANGES_REQUESTED", CommitOID: "old", At: stallT0.Add(-time.Hour)},
		StallReview{Author: "bob", State: "APPROVED", CommitOID: "old", At: stallT0.Add(-time.Hour)})
	bots.Threads = []StallThread{{ID: "T1", Path: "a/B.kt", Opener: "coderabbitai", LastAuthor: "coderabbitai", LastAt: stallT0.Add(-time.Hour), Voices: []string{"coderabbitai"}}}
	v := assessBlocked(bots, stallT0.Add(2*time.Hour), testStallRules)
	if got := StallDetail(v, true); got != "stalled [agent can act]: user — fix or answer coderabbitai's finding on B.kt; user — decide whether to re-trigger claude (never automatic)" {
		t.Fatalf("detail %q", got)
	}
	// A verdict from before blockers existed (an old stalled.json) lists its reasons.
	v.Blockers = nil
	if got := StallDetail(v, true); !strings.HasPrefix(got, "stalled: 1 review-bot or script thread waiting on your reply") ||
		!strings.Contains(got, "claude's last review on") && !strings.Contains(got, "claude last reviewed") ||
		!strings.HasSuffix(got, "(held only by scripts and review bots)") {
		t.Fatalf("legacy detail %q", got)
	}
	active := AssessStall(greenPR(1), stallT0.Add(10*time.Minute), time.Hour)
	for _, c := range []struct {
		v  StallVerdict
		ok bool
	}{{active, true}, {stalled, false}, {StallVerdict{}, false}} {
		if StallBadge(c.v, c.ok) != "" || StallDetail(c.v, c.ok) != "" {
			t.Errorf("not stalled (%+v, ok %v) shows a badge or detail", c.v, c.ok)
		}
	}
}

// StallPRFor maps a SELF fact's fields onto the stall view.
func TestStallPRForMapsFactFields(t *testing.T) {
	f := PRFact{Number: 4, AuthoredByMe: true, Title: "t", URL: "u", IsDraft: true, RD: "APPROVED", MS: "BEHIND", Base: "b",
		HeadOid: "h", InMergeQueue: true, Stall: &StallInput{Author: "me", DefaultBranch: "main", Rollup: "SUCCESS", ChecksComplete: true}}
	pr, ok := StallPRFor(f)
	if !ok || pr.Number != 4 || pr.Title != "t" || pr.URL != "u" || !pr.Draft || pr.ReviewDecision != "APPROVED" || pr.MergeState != "BEHIND" ||
		pr.Base != "b" || pr.HeadOID != "h" || !pr.InMergeQueue || pr.Author != "me" || pr.DefaultBranch != "main" || pr.Rollup != "SUCCESS" || !pr.ChecksComplete {
		t.Fatalf("stall PR %+v", pr)
	}
	f.Stall = nil
	if _, ok := StallPRFor(f); ok {
		t.Fatal("no stall input, yet a stall view")
	}
}
