package core

import (
	"testing"
	"time"
)

// The SELF batched query's stall fields, parsed (prstall's github_test fixture, in the
// batched shape): a null author is "ghost", StatusContexts and CheckRuns are both
// checks, a rollup with more contexts than fetched is incomplete, opinions are read,
// and a thread's opener comes from replyTo when its first comment wasn't fetched.
func TestParseSelfDetailsStallInput(t *testing.T) {
	raw := []byte(`{"data":{"sf7":{"defaultBranchRef":{"name":"develop"},"pullRequest":{"number":7,"headRefOid":"abc","baseRefName":"feature-x",
  "commits":{"nodes":[{"commit":{"committedDate":"2026-12-15T10:00:00Z",
    "statusCheckRollup":{"state":"SUCCESS","contexts":{"pageInfo":{"hasNextPage":true},"nodes":[
      {"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","completedAt":"2026-12-15T11:00:00Z"},
      {"__typename":"StatusContext","context":"buildkite","state":"SUCCESS","createdAt":"2026-12-15T11:30:00Z"}]}}}}]},
  "reviews":{"totalCount":1,"nodes":[{"author":null,"state":"APPROVED","submittedAt":"2026-12-15T09:00:00Z","commit":{"oid":"old"}}]},
  "latestOpinionatedReviews":{"nodes":[{"author":{"login":"life360-danger-bot_life360"},"state":"CHANGES_REQUESTED","submittedAt":"2026-12-05T01:54:11Z","commit":{"oid":"ef53"}}]},
  "reviewThreads":{"nodes":[
    {"isResolved":false,"comments":{"nodes":[{"author":{"login":"coderabbitai"},"createdAt":"2026-12-15T09:00:00Z"},{"author":{"login":"me"},"createdAt":"2026-12-15T09:30:00Z","replyTo":{"author":{"login":"coderabbitai"}}}]}},
    {"isResolved":false,"comments":{"nodes":[{"author":{"login":"me"},"createdAt":"2026-12-15T09:40:00Z","replyTo":{"author":{"login":"alice"}}}]}},
    {"isResolved":true,"comments":{"nodes":[]}},
    {"isResolved":false,"comments":{"nodes":[{"author":{"login":"me"},"createdAt":"2026-12-15T09:00:00Z"},{"author":{"login":"me"},"createdAt":"2026-12-15T09:10:00Z","replyTo":{"author":{"login":"me"}}}]}}]},
  "comments":{"totalCount":1,"nodes":[{"author":{"login":"bob"},"createdAt":"2026-12-15T08:00:00Z"}]}}},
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
		len(p.Reviews) != 1 || p.Reviews[0] != (StallReview{"ghost", "APPROVED", "old", at("2026-12-15T09:00:00Z")}) ||
		len(p.Opinions) != 1 || p.Opinions[0] != (StallReview{"life360-danger-bot_life360", "CHANGES_REQUESTED", "ef53", at("2026-12-05T01:54:11Z")}) ||
		len(p.Comments) != 1 || p.Comments[0].Author != "bob" || len(p.Threads) != 4 {
		t.Fatalf("PR 7 stall input %+v", p)
	}
	for i, want := range []StallThread{
		{false, "coderabbitai", "me", at("2026-12-15T09:30:00Z"), true},
		{false, "alice", "me", at("2026-12-15T09:40:00Z"), true}, // first comment not fetched: opener from replyTo
		{Resolved: true},
		{false, "me", "me", at("2026-12-15T09:10:00Z"), false},
	} {
		if p.Threads[i] != want {
			t.Errorf("thread %d = %+v, want %+v", i, p.Threads[i], want)
		}
	}
	q := d[8].stall
	if q == nil || q.Rollup != "" || !q.ChecksComplete || q.DefaultBranch != "" || q.Opinions != nil || q.Threads != nil {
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
