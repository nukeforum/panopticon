package core

import (
	"reflect"
	"testing"
	"time"
)

// The SELF batched query's stall fields, parsed (prstall's github_test fixture, in the
// batched shape): a null author is "ghost", StatusContexts and CheckRuns are both
// checks, a rollup with more contexts than fetched is incomplete, opinions are read,
// and a thread's opener comes from replyTo when its first comment wasn't fetched. For
// the blockers: thread ids, files and voices; a Danger report's kind and code owner,
// from a thread's opening comment and from an opinion's body; the changed files; the
// requested reviewers, teams by their combined slug; CodeRabbit's state, the author's
// commands and mentions, and edit times, from top-level comments.
func TestParseSelfDetailsStallInput(t *testing.T) {
	raw := []byte(`{"data":{"sf7":{"defaultBranchRef":{"name":"develop"},"pullRequest":{"number":7,"headRefOid":"abc","baseRefName":"feature-x",
  "commits":{"nodes":[{"commit":{"committedDate":"2026-12-15T10:00:00Z",
    "statusCheckRollup":{"state":"SUCCESS","contexts":{"pageInfo":{"hasNextPage":true},"nodes":[
      {"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","completedAt":"2026-12-15T11:00:00Z"},
      {"__typename":"StatusContext","context":"buildkite","state":"SUCCESS","createdAt":"2026-12-15T11:30:00Z"}]}}}}]},
  "reviews":{"totalCount":1,"nodes":[{"author":null,"state":"APPROVED","submittedAt":"2026-12-15T09:00:00Z","commit":{"oid":"old"}}]},
  "latestOpinionatedReviews":{"nodes":[{"id":"PRR_d","author":{"login":"life360-danger-bot_life360"},"state":"CHANGES_REQUESTED","submittedAt":"2026-12-05T01:54:11Z","commit":{"oid":"ef53"},
    "body":"<!-- danger-joiner-fue2-e2e-block -->"}]},
  "files":{"pageInfo":{"hasNextPage":false},"nodes":[{"path":".github/CODEOWNERS"},{"path":"a/B.kt"}]},
  "reviewRequests":{"nodes":[{"requestedReviewer":{"__typename":"User","login":"carol"}},{"requestedReviewer":{"__typename":"Team","combinedSlug":"life360/gt-subs-android"}},{"requestedReviewer":null}]},
  "reviewThreads":{"nodes":[
    {"id":"T1","path":"a/B.kt","isResolved":false,"comments":{"nodes":[{"author":{"login":"coderabbitai"},"createdAt":"2026-12-15T09:00:00Z"},{"author":{"login":"me"},"createdAt":"2026-12-15T09:30:00Z","replyTo":{"author":{"login":"coderabbitai"}}}]}},
    {"id":"T5","path":".github/CODEOWNERS","isResolved":false,"comments":{"nodes":[{"author":{"login":"life360-danger-bot_life360"},"createdAt":"2026-12-15T09:00:00Z",
      "body":"<td>@life360/gt-subs-android, please review these changes to your code ownership</td>"}]}},
    {"isResolved":false,"comments":{"nodes":[{"author":{"login":"me"},"createdAt":"2026-12-15T09:40:00Z","replyTo":{"author":{"login":"alice"}}}]}},
    {"isResolved":true,"comments":{"nodes":[]}},
    {"isResolved":false,"comments":{"nodes":[{"author":{"login":"me"},"createdAt":"2026-12-15T09:00:00Z"},{"author":{"login":"me"},"createdAt":"2026-12-15T09:10:00Z","replyTo":{"author":{"login":"me"}}}]}}]},
  "comments":{"totalCount":3,"nodes":[{"author":{"login":"bob"},"createdAt":"2026-12-15T08:00:00Z"},
    {"author":{"login":"coderabbitai"},"createdAt":"2026-12-15T08:10:00Z","lastEditedAt":"2026-12-15T11:00:00Z","body":"<!-- This is an auto-generated comment: review paused by coderabbit.ai -->\n**Automatic approval withheld**"},
    {"author":{"login":"me"},"createdAt":"2026-12-15T11:10:00Z","body":"@life360/gt-onboarding-android @sma_life360, could you clear it? mail me@example.com\n@coderabbitai full review"}]}}},
 "sf8":{"pullRequest":{"number":8,"commits":{"nodes":[{"commit":{"committedDate":"2026-12-15T10:00:00Z","statusCheckRollup":null}}]},
  "reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
	d, err := parseSelfDetails(raw)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	p := d[7].stall
	if p == nil || p.DefaultBranch != "develop" || p.Rollup != "SUCCESS" || p.ChecksComplete || !p.CommittedAt.Equal(at("2026-12-15T10:00:00Z")) ||
		len(p.Checks) != 2 || p.Checks[0] != (StallCheck{"build", "COMPLETED", "SUCCESS", at("2026-12-15T11:00:00Z")}) ||
		p.Checks[1] != (StallCheck{"buildkite", "", "SUCCESS", at("2026-12-15T11:30:00Z")}) ||
		len(p.Reviews) != 1 || p.Reviews[0] != (StallReview{Author: "ghost", State: "APPROVED", CommitOID: "old", At: at("2026-12-15T09:00:00Z")}) ||
		len(p.Opinions) != 1 || p.Opinions[0] != (StallReview{Author: "life360-danger-bot_life360", State: "CHANGES_REQUESTED", CommitOID: "ef53",
		At: at("2026-12-05T01:54:11Z"), ID: "PRR_d", Report: StallDangerFUE2}) ||
		len(p.Comments) != 3 || p.Comments[0].Author != "bob" || len(p.Threads) != 5 {
		t.Fatalf("PR 7 stall input %+v", p)
	}
	for i, want := range []StallThread{
		{ID: "T1", Path: "a/B.kt", Opener: "coderabbitai", LastAuthor: "me", LastAt: at("2026-12-15T09:30:00Z"), Replied: true, Voices: []string{"coderabbitai", "me"}},
		{ID: "T5", Path: ".github/CODEOWNERS", Opener: "life360-danger-bot_life360", LastAuthor: "life360-danger-bot_life360", LastAt: at("2026-12-15T09:00:00Z"),
			Voices: []string{"life360-danger-bot_life360"}, Report: StallDangerCodeowners, Owner: "life360/gt-subs-android"},
		{Opener: "alice", LastAuthor: "me", LastAt: at("2026-12-15T09:40:00Z"), Replied: true, Voices: []string{"me"}}, // first comment not fetched: opener from replyTo
		{Resolved: true},
		{Opener: "me", LastAuthor: "me", LastAt: at("2026-12-15T09:10:00Z"), Voices: []string{"me"}},
	} {
		if !reflect.DeepEqual(p.Threads[i], want) {
			t.Errorf("thread %d = %+v, want %+v", i, p.Threads[i], want)
		}
	}
	if !p.FilesComplete || !reflect.DeepEqual(p.Files, []string{".github/CODEOWNERS", "a/B.kt"}) ||
		!reflect.DeepEqual(p.Requested, []string{"carol", "life360/gt-subs-android"}) {
		t.Errorf("files %v (complete %v), requested %v", p.Files, p.FilesComplete, p.Requested)
	}
	if c := p.Comments[1]; !c.Edited.Equal(at("2026-12-15T11:00:00Z")) || !reflect.DeepEqual(c.Marks, []string{stallMarkPaused, stallMarkWithheld}) || c.Mentions != nil {
		t.Errorf("CodeRabbit's comment %+v", c)
	}
	if c := p.Comments[2]; !reflect.DeepEqual(c.Marks, []string{"cmd:full review"}) ||
		!reflect.DeepEqual(c.Mentions, []string{"life360/gt-onboarding-android", "sma_life360", "coderabbitai"}) {
		t.Errorf("the author's comment %+v", c)
	}
	q := d[8].stall
	if q == nil || q.Rollup != "" || !q.ChecksComplete || q.DefaultBranch != "" || q.Opinions != nil || q.Threads != nil ||
		q.FilesComplete || q.Files != nil || q.Requested != nil {
		t.Fatalf("PR 8 stall input %+v", q)
	}
}

// waitingFeedback reads a thread's opener the same way: a person's thread whose first
// comment fell outside the newest 10 still counts as theirs.
func TestParseSelfGraphQLOpenerFromReplyTo(t *testing.T) {
	raw := []byte(`{"data":{"sf1":{"pullRequest":{"reviewThreads":{"nodes":[` +
		`{"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"me-login","__typename":"User"},"replyTo":{"author":{"login":"alice","__typename":"User"}}}]}}` +
		`]},"commits":{"nodes":[]},"reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
	w, err := parseSelfGraphQL(raw, botLoginSet(), "me-login")
	if err != nil {
		t.Fatal(err)
	}
	if !w[1] {
		t.Error("alice's thread (opener known only from replyTo) must be waiting on the author")
	}
}

// The gather hands each SELF fact its stall input, with the author set to the login.
func TestGatherSelfCarriesStallInput(t *testing.T) {
	batchGh(t, []int{1}, nil, nil)
	f, err := gatherSelfApp(t).Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.PRs) != 1 || f.PRs[0].Stall == nil || f.PRs[0].Stall.Author != "me" {
		t.Fatalf("facts %+v", f.PRs)
	}
	if _, ok := StallPRFor(f.PRs[0]); !ok {
		t.Fatal("a SELF fact with stall input has no stall view")
	}
}
