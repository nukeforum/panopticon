package core

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIsBotDetection(t *testing.T) {
	deny := botLoginSet()
	// __typename wins
	if !isBot("realhuman", "Bot", deny) {
		t.Errorf("__typename==Bot should be a bot")
	}
	// denylist
	for _, l := range []string{"coderabbitai", "buildkite-bot_acme", "deploy-bot"} {
		if !isBot(l, "User", deny) {
			t.Errorf("%q should be a bot (denylist/pattern)", l)
		}
	}
	// pattern: -bot / _bot / [bot]
	for _, l := range []string{"some-bot", "other_bot_x", "dependabot[bot]"} {
		if !isBot(l, "", deny) {
			t.Errorf("%q should match bot pattern", l)
		}
	}
	// humans
	for _, l := range []string{"jdoe_acme", "alice", "robotics-team"} {
		if isBot(l, "User", deny) {
			t.Errorf("%q should NOT be a bot", l)
		}
	}
}

func TestBotLoginSetEnvExtensible(t *testing.T) {
	t.Setenv("PANOPTICON_BOT_LOGINS", "custombot_x, another")
	deny := botLoginSet()
	if !isBot("custombot_x", "User", deny) || !isBot("another", "User", deny) {
		t.Errorf("PANOPTICON_BOT_LOGINS not honored: %v", deny)
	}
}

func TestParseSelfPRs(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-08-13T00:00:00Z")
	raw := []byte(`[
	  {"number":5,"title":"t","url":"u","isDraft":false,
	   "reviewDecision":"CHANGES_REQUESTED","mergeStateStatus":"BLOCKED",
	   "updatedAt":"2026-08-10T00:00:00Z",
	   "statusCheckRollup":[
	     {"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"ci-fail"},
	     {"__typename":"CheckRun","status":"COMPLETED","conclusion":"SKIPPED","name":"skip"},
	     {"__typename":"CheckRun","status":"IN_PROGRESS","conclusion":"","name":"pending"},
	     {"__typename":"StatusContext","state":"FAILURE","context":"legacy-ctx"}
	   ],
	   "reviews":[
	     {"author":{"login":"me"},"submittedAt":"2026-08-01T00:00:00Z"},
	     {"author":{"login":"alice"},"submittedAt":"2026-08-05T00:00:00Z"},
	     {"author":{"login":"coderabbitai"},"submittedAt":"2026-08-09T00:00:00Z"}
	   ],
	   "comments":[
	     {"author":{"login":"buildkite-bot_acme"},"createdAt":"2026-08-11T00:00:00Z"},
	     {"author":{"login":"me"},"createdAt":"2026-08-02T00:00:00Z"}
	   ]},
	  {"number":6,"title":"fresh","url":"u6","isDraft":true,
	   "reviewDecision":"","mergeStateStatus":"UNKNOWN",
	   "updatedAt":"2026-08-12T23:00:00Z","statusCheckRollup":[],"reviews":[],"comments":[]}
	]`)
	prs, err := parseSelfPRs(raw, "me", now, botLoginSet())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 2 {
		t.Fatalf("want 2 prs, got %d", len(prs))
	}
	p := prs[0]
	// ci-fail (CheckRun COMPLETED/FAILURE) and legacy-ctx (StatusContext FAILURE) both
	// count; the SKIPPED CheckRun and the IN_PROGRESS one do not.
	if len(p.Fails) != 2 || p.Fails[0] != "ci-fail" || p.Fails[1] != "legacy-ctx" {
		t.Errorf("fails filter wrong: %v", p.Fails)
	}
	if p.RD != "CHANGES_REQUESTED" || p.MS != "BLOCKED" || p.C != 2 || p.R != 3 {
		t.Errorf("scalar fields wrong: %+v", p)
	}
	if p.LastReview == nil || *p.LastReview != "2026-08-09T00:00:00Z" {
		t.Errorf("lastReview should be max incl bot: %v", p.LastReview)
	}
	if p.MyLastActivityAt == nil || *p.MyLastActivityAt != "2026-08-02T00:00:00Z" {
		t.Errorf("myLastActivityAt wrong: %v", p.MyLastActivityAt)
	}
	if p.LatestOthersActivityAt == nil || *p.LatestOthersActivityAt != "2026-08-05T00:00:00Z" {
		t.Errorf("latestOthersActivityAt should exclude bots: %v", p.LatestOthersActivityAt)
	}
	if !p.Stale {
		t.Errorf("PR 5 should be stale (updatedAt 3 days old)")
	}
	if prs[1].Stale {
		t.Errorf("PR 6 should NOT be stale (updatedAt 1h old)")
	}
	if !prs[1].IsDraft {
		t.Errorf("PR 6 isDraft should be true")
	}
}

func TestParseGraphQL(t *testing.T) {
	raw := []byte(`{"data":{"pr100":{"pullRequest":{
	  "headRefName":"their-feat","baseRefName":"develop","isDraft":true,
	  "reviews":{"nodes":[
	    {"author":{"login":"me","__typename":"User"},"submittedAt":"2026-05-01T00:00:00Z"},
	    {"author":{"login":"other","__typename":"User"},"submittedAt":"2026-06-01T00:00:00Z"}
	  ]},
	  "comments":{"nodes":[
	    {"author":{"login":"me","__typename":"User"},"createdAt":"2026-05-15T00:00:00Z"},
	    {"author":{"login":"coderabbitai","__typename":"Bot"},"createdAt":"2026-07-01T00:00:00Z"}
	  ]},
	  "commits":{"nodes":[{"commit":{"committedDate":"2026-08-01T00:00:00Z"}}]}
	}}}}`)
	act, err := parseGraphQL(raw, "me")
	if err != nil {
		t.Fatal(err)
	}
	a := act[100]
	if a.myLast == nil || *a.myLast != "2026-05-15T00:00:00Z" {
		t.Errorf("myLast should be my latest activity: %v", a.myLast)
	}
	if a.lastCommit == nil || *a.lastCommit != "2026-08-01T00:00:00Z" {
		t.Errorf("lastCommit wrong: %v", a.lastCommit)
	}
	if a.head != "their-feat" || a.base != "develop" || !a.draft {
		t.Errorf("head/base/draft wrong: %+v", a)
	}
}

func TestBuildGraphQL(t *testing.T) {
	q := buildGraphQL("acme", "widgets", []int{7, 8})
	for _, want := range []string{"pr7: repository(owner:\"acme\",name:\"widgets\")", "pullRequest(number:7)", "pr8:", "commits(last:1)", "headRefName baseRefName isDraft"} {
		if !contains(q, want) {
			t.Errorf("graphql query missing %q: %s", want, q)
		}
	}
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

func TestParseSelfGraphQLUnresolvedThreads(t *testing.T) {
	deny := botLoginSet()
	mk := func(threadsJSON string) map[int]bool {
		raw := []byte(`{"data":{"sf1":{"pullRequest":{"reviewThreads":{"nodes":[` + threadsJSON +
			`]},"commits":{"nodes":[{"commit":{"committedDate":"2026-08-10T00:00:00Z"}}]},"reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
		w, err := parseSelfGraphQL(raw, deny, "me-login")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	// unresolved + human -> waiting
	if !mk(`{"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"alice","__typename":"User"}}]}}`)[1] {
		t.Errorf("unresolved human thread should be waiting")
	}
	// resolved -> not waiting
	if mk(`{"isResolved":true,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"alice","__typename":"User"}}]}}`)[1] {
		t.Errorf("resolved thread should NOT be waiting")
	}
	// unresolved but outdated -> ignored
	if mk(`{"isResolved":false,"isOutdated":true,"comments":{"nodes":[{"author":{"login":"alice","__typename":"User"}}]}}`)[1] {
		t.Errorf("outdated thread should be ignored")
	}
	// unresolved but bot-authored -> excluded
	if mk(`{"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"coderabbitai","__typename":"Bot"}}]}}`)[1] {
		t.Errorf("bot-authored thread should be excluded")
	}
}

func TestParseSelfGraphQLCommentAfterCommit(t *testing.T) {
	deny := botLoginSet()
	mk := func(reviews, comments string) map[int]bool {
		raw := []byte(`{"data":{"sf1":{"pullRequest":{"reviewThreads":{"nodes":[]},` +
			`"commits":{"nodes":[{"commit":{"committedDate":"2026-08-10T00:00:00Z"}}]},` +
			`"reviews":{"nodes":[` + reviews + `]},"comments":{"nodes":[` + comments + `]}}}}}`)
		w, err := parseSelfGraphQL(raw, deny, "me-login")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	// human comment AFTER last commit -> waiting
	if !mk(``, `{"author":{"login":"alice","__typename":"User"},"createdAt":"2026-08-11T00:00:00Z"}`)[1] {
		t.Errorf("human comment after last commit should be waiting")
	}
	// human review AFTER last commit -> waiting
	if !mk(`{"author":{"login":"alice","__typename":"User"},"submittedAt":"2026-08-12T00:00:00Z"}`, ``)[1] {
		t.Errorf("human review after last commit should be waiting")
	}
	// bot comment after commit -> NOT waiting
	if mk(``, `{"author":{"login":"coderabbitai","__typename":"Bot"},"createdAt":"2026-08-11T00:00:00Z"}`)[1] {
		t.Errorf("bot comment after commit should NOT be waiting")
	}
	// human comment BEFORE last commit -> NOT waiting
	if mk(``, `{"author":{"login":"alice","__typename":"User"},"createdAt":"2026-08-09T00:00:00Z"}`)[1] {
		t.Errorf("comment before last commit should NOT be waiting")
	}
	// SELF (PR author) review/comment AFTER last commit -> NOT waiting (regression:
	// #37567 was falsely flagged by the author's own COMMENTED reviews after a push).
	if mk(`{"author":{"login":"me-login","__typename":"User"},"submittedAt":"2026-08-11T00:00:00Z"}`, ``)[1] {
		t.Errorf("author's OWN review after last commit must NOT be waiting")
	}
	if mk(``, `{"author":{"login":"me-login","__typename":"User"},"createdAt":"2026-08-11T00:00:00Z"}`)[1] {
		t.Errorf("author's OWN comment after last commit must NOT be waiting")
	}
	// mix: my own review + a real reviewer after commit -> still waiting (the other's)
	if !mk(`{"author":{"login":"me-login","__typename":"User"},"submittedAt":"2026-08-11T00:00:00Z"},{"author":{"login":"alice","__typename":"User"},"submittedAt":"2026-08-11T00:00:01Z"}`, ``)[1] {
		t.Errorf("a non-author human review after commit should still be waiting")
	}
}

// TestParseSelfGraphQLSelfThreadExcluded: an unresolved thread the author started
// themselves is not feedback awaiting them.
func TestParseSelfGraphQLSelfThreadExcluded(t *testing.T) {
	deny := botLoginSet()
	raw := []byte(`{"data":{"sf1":{"pullRequest":{"reviewThreads":{"nodes":[` +
		`{"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"me-login","__typename":"User"}}]}}` +
		`]},"commits":{"nodes":[]},"reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`)
	w, err := parseSelfGraphQL(raw, deny, "me-login")
	if err != nil {
		t.Fatal(err)
	}
	if w[1] {
		t.Errorf("an unresolved thread authored by the PR author must NOT be waiting")
	}
}

func TestBuildSelfGraphQL(t *testing.T) {
	q := buildSelfGraphQL("acme", "widgets", []int{9})
	for _, want := range []string{"sf9: repository(owner:\"acme\",name:\"widgets\")", "reviewThreads(first:100)", "isResolved isOutdated", "commits(last:1)",
		"baseRefName", "mergeStateStatus", "statusCheckRollup{state contexts(first:100){pageInfo{hasNextPage}", "reviews(last:100){totalCount", "comments(last:100){totalCount",
		// stall detection's fields (stall.go)
		"comments(last:10){nodes{author{login __typename} createdAt replyTo{author{login __typename}}}}", "conclusion detailsUrl completedAt", "targetUrl createdAt",
		"submittedAt state commit{oid}", "latestOpinionatedReviews(first:100)", "defaultBranchRef{name}",
		// the stall blockers' cheap fields (stallblockers.go)
		"reviewThreads(first:100){nodes{id path isResolved", "latestOpinionatedReviews(first:100){nodes{id author{login __typename} submittedAt state commit{oid}}}",
		"files(first:100){pageInfo{hasNextPage} nodes{path}}", "reviewRequests(first:20){nodes{requestedReviewer{__typename ... on User{login} ... on Team{combinedSlug}}}}",
		"comments(last:100){totalCount nodes{author{login __typename} createdAt}}"} {
		if !contains(q, want) {
			t.Errorf("self graphql query missing %q: %s", want, q)
		}
	}
	// Bodies are the second pass's, read only for stalled PRs (stallbodies.go).
	for _, never := range []string{"body", "lastEditedAt"} {
		if contains(q, never) {
			t.Errorf("self graphql query asks for %q, which every gather would pay for: %s", never, q)
		}
	}
}

// TestGatherViaFakeGh exercises the full native path against an injected fake gh
// (PANOPTICON_GH), with no network.
func TestGatherViaFakeGh(t *testing.T) {
	bin := t.TempDir()
	reviewedJSON := `[{"number":100,"title":"other pr","url":"https://gh/100","author":{"login":"other","is_bot":false,"type":"User"}}]`
	graphqlJSON := `{"data":{"pr100":{"pullRequest":{"headRefName":"their-feat","baseRefName":"main","isDraft":true,"reviews":{"nodes":[{"author":{"login":"me","__typename":"User"},"submittedAt":"2026-05-01T00:00:00Z"}]},"comments":{"nodes":[]},"commits":{"nodes":[{"commit":{"committedDate":"2026-08-01T00:00:00Z"}}]}}}}}`
	selfGraphqlJSON := `{"data":{"sf5":{"pullRequest":{"number":5,"title":"self pr","url":"https://gh/5","headRefName":"feat","baseRefName":"develop","isDraft":false,"reviewDecision":"APPROVED","mergeStateStatus":"CLEAN","updatedAt":"2026-08-12T23:00:00Z","reviewThreads":{"nodes":[{"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"reviewer","__typename":"User"}}]}}]},"commits":{"nodes":[{"commit":{"committedDate":"2026-08-10T00:00:00Z","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}]},"reviews":{"totalCount":1,"nodes":[{"author":{"login":"reviewer","__typename":"User"},"submittedAt":"2026-08-11T00:00:00Z"}]},"comments":{"totalCount":0,"nodes":[]}}}}}`

	script := `#!/bin/bash
sub="$1 $2"
case "$sub" in
  "pr list")
    # The list must request numbers only (heavy fields exceed GitHub's resource limits).
    if printf '%s ' "$@" | grep -q 'statusCheckRollup'; then echo 'Resource limits for this query exceeded' >&2; exit 1; fi
    echo '[{"number":5}]' ;;
  "pr view") echo 'pr view must not be called (detail comes from batched graphql)' >&2; exit 1 ;;
  "search prs")
    if printf '%s ' "$@" | grep -q -- '--reviewed-by'; then
cat <<'J'
` + reviewedJSON + `
J
    else echo '[]'; fi
  ;;
  "api graphql")
    if printf '%s ' "$@" | grep -q 'reviewThreads'; then
cat <<'J'
` + selfGraphqlJSON + `
J
    else
cat <<'J'
` + graphqlJSON + `
J
    fi
  ;;
  *) echo '' ;;
esac
`
	fake := filepath.Join(bin, "fakegh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	defer func() { ghLogin = oldLogin }()

	t.Setenv("PANOPTICON_GH", fake)
	t.Setenv("PANOPTICON_COLLECT_CMD", "") // force native path
	dir := t.TempDir()

	a := &App{Dir: dir, LastErrorFile: filepath.Join(dir, "err.txt"), DebugLog: filepath.Join(dir, "dbg.log"),
		Out: &bytes.Buffer{}, Err: &bytes.Buffer{}, Repo: "acme/widgets", RepoDisp: "acme/widgets", MeDisp: "me"}

	facts, err := a.Gather()
	if err != nil {
		t.Fatalf("Gather error: %v", err)
	}
	if len(facts.PRs) != 2 {
		t.Fatalf("want 2 facts (1 self + 1 other), got %d: %+v", len(facts.PRs), facts.PRs)
	}
	var self, other *PRFact
	for i := range facts.PRs {
		if facts.PRs[i].AuthoredByMe {
			self = &facts.PRs[i]
		} else {
			other = &facts.PRs[i]
		}
	}
	if self == nil || self.Number != 5 || self.RD != "APPROVED" || self.MS != "CLEAN" || self.R != 1 || self.Base != "develop" {
		t.Errorf("self fact wrong: %+v", self)
	}
	if self == nil || !self.WaitingFeedback {
		t.Errorf("self waitingFeedback should be true (unresolved non-bot thread): %+v", self)
	}
	if other == nil || other.Number != 100 || other.Title != "other pr" {
		t.Errorf("other fact wrong: %+v", other)
	}
	if other == nil || other.MyLastActivityAt == nil || *other.MyLastActivityAt != "2026-05-01T00:00:00Z" {
		t.Errorf("other myLastActivityAt wrong: %+v", other)
	}
	if other == nil || other.LastCommitAt == nil || *other.LastCommitAt != "2026-08-01T00:00:00Z" {
		t.Errorf("other lastCommitAt wrong: %+v", other)
	}
	if other == nil || other.Branch != "their-feat" || other.Base != "main" || !other.IsDraft {
		t.Errorf("other head/base/draft wrong (a review job needs them): %+v", other)
	}
}

// TestFetchSelfPRViewsInOrder: the overflow fallback fetches each PR's exact detail
// via its own `pr view` and returns them as one JSON array in the requested order.
func TestFetchSelfPRViewsInOrder(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/bash
case "$1 $2" in
  "pr view") echo "{\"number\":$3,\"title\":\"pr $3\"}" ;;
  *) echo '' ;;
esac
`
	fake := filepath.Join(bin, "fakegh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	dir := t.TempDir()
	a := &App{Dir: dir, DebugLog: filepath.Join(dir, "dbg.log"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}, Repo: "acme/widgets"}

	raw, _, err := a.fetchSelfPRViews([]int{11, 12, 13})
	if err != nil {
		t.Fatalf("fetchSelfPRViews: %v", err)
	}
	var got []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("result not valid JSON array: %v\n%s", err, raw)
	}
	if len(got) != 3 || got[0].Number != 11 || got[1].Number != 12 || got[2].Number != 13 || got[2].Title != "pr 13" {
		t.Errorf("want PRs 11,12,13 in order with per-PR detail, got %+v", got)
	}
}
