package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// staleCutoff is how old a SELF PR's updatedAt must be to count as stale.
const staleCutoff = 18 * time.Hour

// ---- bot detection ---------------------------------------------------------

var defaultBotLogins = []string{
	"coderabbitai", "coderabbitai[bot]",
}

// botPattern catches "<name>[bot]" and any login with a bot token delimited by
// start/end or - / _ (e.g. "buildkite-bot_acme", "deploy-bot").
var botPattern = regexp.MustCompile(`(\[bot\]$)|((^|[-_])bot([-_]|$))`)

// botLoginSet builds the effective denylist (defaults + PANOPTICON_BOT_LOGINS).
func botLoginSet() map[string]bool {
	set := make(map[string]bool)
	for _, l := range defaultBotLogins {
		set[strings.ToLower(l)] = true
	}
	if extra := os.Getenv("PANOPTICON_BOT_LOGINS"); extra != "" {
		for _, l := range strings.Split(extra, ",") {
			l = strings.TrimSpace(l)
			if l != "" {
				set[strings.ToLower(l)] = true
			}
		}
	}
	return set
}

// isBot reports whether an author is automation. Prefers the GraphQL
// __typename == "Bot" signal when available; otherwise (e.g. the SELF gh pr list
// author objects, which carry only a login) falls back to the login
// denylist/pattern.
func isBot(login, typename string, deny map[string]bool) bool {
	if typename == "Bot" {
		return true
	}
	ll := strings.ToLower(login)
	if deny[ll] {
		return true
	}
	return botPattern.MatchString(ll)
}

// ---- gh runner (injectable via PANOPTICON_GH) ------------------------------

func ghBin() string {
	if v := os.Getenv("PANOPTICON_GH"); v != "" {
		return v
	}
	return "gh"
}

// GhAvailable reports whether the gh collector binary is resolvable.
func GhAvailable() bool {
	_, err := exec.LookPath(ghBin())
	return err == nil
}

// ghRetryDelays is the backoff before each re-attempt of a gh call that failed
// transiently (len = max retries). A var so tests can zero the sleeps.
var ghRetryDelays = []time.Duration{1 * time.Second, 3 * time.Second}

// transientGhMarkers are lower-cased stderr fragments that mark a gh failure as a
// network/server blip worth retrying (as opposed to auth, a bad query, or a missing
// PR, which fail the same way every time and are returned immediately).
var transientGhMarkers = []string{
	"connection reset", "connection refused", "broken pipe", "unexpected eof",
	"i/o timeout", "timed out", "tls handshake", "no such host", "network is unreachable",
	"http 500", "http 502", "http 503", "http 504",
	"bad gateway", "service unavailable", "gateway timeout",
	"something went wrong while executing your query",
}

func transientGhFailure(stderr string) bool {
	s := strings.ToLower(stderr)
	for _, m := range transientGhMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// execGh runs gh with args, retrying (per ghRetryDelays) only when a failure's
// stderr looks transient. It returns the final attempt's stdout, stderr and error.
func execGh(args ...string) (stdout []byte, stderr string, err error) {
	for attempt := 0; ; attempt++ {
		c := exec.Command(ghBin(), args...)
		var so, se bytes.Buffer
		c.Stdout, c.Stderr = &so, &se
		err = c.Run()
		if err == nil || attempt >= len(ghRetryDelays) || !transientGhFailure(se.String()) {
			return so.Bytes(), se.String(), err
		}
		time.Sleep(ghRetryDelays[attempt])
	}
}

// runGh executes gh with the given args (with transient-failure retry), returning
// stdout, stderr, and error.
func (a *App) runGh(args ...string) (stdout []byte, stderr string, err error) {
	stdout, stderr, err = execGh(args...)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- gh %s ---\n%s\n", strings.Join(args, " "), stdout))
	}
	return stdout, stderr, err
}

// selfPRFields are the per-PR fields fetched for each of the user's own PRs.
const selfPRFields = "number,title,url,headRefName,baseRefName,isDraft,reviewDecision,mergeStateStatus,updatedAt,statusCheckRollup,reviews,comments,latestReviews"

// selfPRConcurrency bounds parallel `gh pr view` calls.
const selfPRConcurrency = 6

// fetchSelfPRsRaw lists the user's open PR numbers using listArgs (which must
// request only `--json number`), then fetches each PR's full detail via
// `gh pr view` in parallel. It returns a JSON array in the same shape the old
// single heavy `gh pr list` call produced, so parseSelfPRs is unchanged.
func (a *App) fetchSelfPRsRaw(listArgs []string) ([]byte, string, error) {
	listRaw, listErr, err := a.runGh(listArgs...)
	if err != nil {
		return nil, listErr, err
	}
	var nums []struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(listRaw, &nums); err != nil {
		return nil, string(listRaw), fmt.Errorf("parse PR number list: %v", err)
	}

	type result struct {
		raw []byte
		se  string
		err error
	}
	results := make([]result, len(nums))
	sem := make(chan struct{}, selfPRConcurrency)
	var wg sync.WaitGroup
	for i, n := range nums {
		wg.Add(1)
		sem <- struct{}{}
		go func(i, num int) {
			defer wg.Done()
			defer func() { <-sem }()
			raw, se, err := a.runGh("pr", "view", strconv.Itoa(num), "--repo", a.Repo, "--json", selfPRFields)
			results[i] = result{raw: bytes.TrimSpace(raw), se: se, err: err}
		}(i, n.Number)
	}
	wg.Wait()

	var buf bytes.Buffer
	buf.WriteByte('[')
	first := true
	for i, r := range results {
		if r.err != nil {
			return nil, fmt.Sprintf("gh pr view %d: %s", nums[i].Number, r.se), fmt.Errorf("gh pr view %d failed: %v", nums[i].Number, r.err)
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		buf.Write(r.raw)
	}
	buf.WriteByte(']')
	return buf.Bytes(), "", nil
}

// ---- Gather: the only collector -------------------------------------------

// Gather produces the per-PR fact set (Facts) natively from gh. If
// PANOPTICON_COLLECT_CMD is set it is used as a hermetic override that supplies
// the Facts JSON directly (the test seam), bypassing gh entirely.
func (a *App) Gather() (Facts, error) {
	ts := nowUTC()

	if !ValidRepo(a.Repo) {
		a.writeLastError(ts, "no repo configured (refusing to gather)", "guard: repo='"+a.Repo+"'", "")
		return Facts{}, fmt.Errorf("no repo configured")
	}

	// Test / override seam: run a command whose stdout is the Facts JSON.
	if cmd := os.Getenv("PANOPTICON_COLLECT_CMD"); cmd != "" {
		out, err := exec.Command("bash", "-c", cmd).Output()
		if err != nil && len(out) == 0 {
			a.writeLastError(ts, "collect-cmd failed: "+err.Error(), cmd, "")
			return Facts{}, fmt.Errorf("collect-cmd failed: %v", err)
		}
		var f Facts
		if jerr := json.Unmarshal(out, &f); jerr != nil {
			a.writeLastError(ts, "collect-cmd JSON invalid: "+jerr.Error(), cmd, string(out))
			return Facts{}, fmt.Errorf("collect-cmd JSON invalid: %v", jerr)
		}
		if a.Debug {
			a.appendDebug(fmt.Sprintf("\n===== gather %s (collect-cmd) =====\nfacts: %d PRs\n", ts, len(f.PRs)))
		}
		return f, nil
	}

	deny := botLoginSet()
	now := time.Now()

	me, loginDiag := ghLogin()
	if me == "" || me == "?" {
		a.writeLastError(ts, "could not resolve login", "gh api user --jq .login", loginDiag)
		return Facts{}, fmt.Errorf("could not resolve GitHub login (gh not authenticated?): %s", loginDiag)
	}

	// SELF (one call).
	// A single `gh pr list --json <heavy fields>` over ~100 PRs exceeds GitHub's
	// GraphQL resource limits, so list only the numbers (cheap) and then fetch
	// each PR's details separately with bounded concurrency.
	selfArgs := []string{"pr", "list", "--repo", a.Repo, "--author", "@me", "--state", "open", "--limit", "100",
		"--json", "number"}
	selfRaw, selfErr, err := a.fetchSelfPRsRaw(selfArgs)
	if err != nil {
		a.writeLastError(ts, "gh pr list failed: "+err.Error(), "gh "+strings.Join(selfArgs, " "), selfErr)
		return Facts{}, fmt.Errorf("gh pr list failed: %v", err)
	}
	selfPRs, perr := parseSelfPRs(selfRaw, me, now, deny)
	if perr != nil {
		a.writeLastError(ts, "parse self PRs: "+perr.Error(), "gh "+strings.Join(selfArgs, " "), string(selfRaw))
		return Facts{}, fmt.Errorf("parse self PRs: %v", perr)
	}

	// waitingFeedback per SELF PR: one batched GraphQL over the SELF numbers.
	if len(selfPRs) > 0 {
		nums := make([]int, 0, len(selfPRs))
		for _, p := range selfPRs {
			nums = append(nums, p.Number)
		}
		owner, name := splitRepo(a.Repo)
		q := buildSelfGraphQL(owner, name, nums)
		raw, se, err := a.runGh("api", "graphql", "-f", "query="+q)
		if err != nil {
			a.writeLastError(ts, "gh api graphql (self) failed: "+err.Error(), "gh api graphql -f query=<self batched>", se)
			return Facts{}, fmt.Errorf("gh api graphql (self) failed: %v", err)
		}
		waiting, gerr := parseSelfGraphQL(raw, deny, me)
		if gerr != nil {
			a.writeLastError(ts, "parse self graphql: "+gerr.Error(), "gh api graphql -f query=<self batched>", string(raw))
			return Facts{}, fmt.Errorf("parse self graphql: %v", gerr)
		}
		for i := range selfPRs {
			selfPRs[i].WaitingFeedback = waiting[selfPRs[i].Number]
		}
	}

	// OTHERS (reviewed-by ∪ commenter, minus self-authored).
	others, oerr := a.gatherOthers(ts, me)
	if oerr != nil {
		return Facts{}, oerr
	}

	prs := append(selfPRs, others...)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("\n===== gather %s (native gh) =====\nfacts: %d PRs (%d self, %d others)\n",
			ts, len(prs), len(selfPRs), len(others)))
	}
	return Facts{GeneratedAt: ts, PRs: prs}, nil
}

func (a *App) gatherOthers(ts, me string) ([]PRFact, error) {
	type searchPR struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		URL    string `json:"url"`
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	collect := func(flag string) ([]searchPR, error) {
		args := []string{"search", "prs", "--repo", a.Repo, "--state", "open", flag, "@me", "--limit", "100",
			"--json", "number,title,url,author"}
		raw, se, err := a.runGh(args...)
		if err != nil {
			a.writeLastError(ts, "gh search prs failed: "+err.Error(), "gh "+strings.Join(args, " "), se)
			return nil, fmt.Errorf("gh search prs failed: %v", err)
		}
		var res []searchPR
		if err := json.Unmarshal(raw, &res); err != nil {
			a.writeLastError(ts, "parse search prs: "+err.Error(), "gh "+strings.Join(args, " "), string(raw))
			return nil, fmt.Errorf("parse search prs: %v", err)
		}
		return res, nil
	}

	reviewed, err := collect("--reviewed-by")
	if err != nil {
		return nil, err
	}
	commented, err := collect("--commenter")
	if err != nil {
		return nil, err
	}

	// Union by number, drop self-authored.
	byNum := map[int]searchPR{}
	for _, s := range append(reviewed, commented...) {
		if s.Author.Login == me {
			continue
		}
		if _, ok := byNum[s.Number]; !ok {
			byNum[s.Number] = s
		}
	}
	if len(byNum) == 0 {
		return nil, nil
	}
	nums := make([]int, 0, len(byNum))
	for n := range byNum {
		nums = append(nums, n)
	}
	sort.Ints(nums)

	owner, name := splitRepo(a.Repo)
	q := buildGraphQL(owner, name, nums)
	raw, se, err := a.runGh("api", "graphql", "-f", "query="+q)
	if err != nil {
		a.writeLastError(ts, "gh api graphql failed: "+err.Error(), "gh api graphql -f query=<batched>", se)
		return nil, fmt.Errorf("gh api graphql failed: %v", err)
	}
	activity, perr := parseGraphQL(raw, me)
	if perr != nil {
		a.writeLastError(ts, "parse graphql: "+perr.Error(), "gh api graphql -f query=<batched>", string(raw))
		return nil, fmt.Errorf("parse graphql: %v", perr)
	}

	out := make([]PRFact, 0, len(nums))
	for _, n := range nums {
		s := byNum[n]
		act := activity[n]
		out = append(out, PRFact{
			Number: n, AuthoredByMe: false, Title: s.Title, URL: s.URL,
			MyLastActivityAt: act.myLast, LastCommitAt: act.lastCommit,
		})
	}
	return out, nil
}

// ---- pure parse / compute (unit-tested against canned JSON) ----------------

type ghAuthor struct {
	Login    string `json:"login"`
	Typename string `json:"__typename"`
}

type ghSelfPR struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	URL               string `json:"url"`
	HeadRefName       string `json:"headRefName"`
	BaseRefName       string `json:"baseRefName"`
	IsDraft           bool   `json:"isDraft"`
	ReviewDecision    string `json:"reviewDecision"`
	MergeStateStatus  string `json:"mergeStateStatus"`
	UpdatedAt         string `json:"updatedAt"`
	StatusCheckRollup []struct {
		Typename   string `json:"__typename"`
		Status     string `json:"status"`     // CheckRun: QUEUED/IN_PROGRESS/COMPLETED
		Conclusion string `json:"conclusion"` // CheckRun: SUCCESS/FAILURE/…
		State      string `json:"state"`      // StatusContext: SUCCESS/PENDING/FAILURE/ERROR/EXPECTED
		Name       string `json:"name"`
		Context    string `json:"context"`
		DetailsURL string `json:"detailsUrl"` // CheckRun build link (Buildkite)
		TargetURL  string `json:"targetUrl"`  // StatusContext build link (Buildkite)
	} `json:"statusCheckRollup"`
	Reviews []struct {
		Author      ghAuthor `json:"author"`
		SubmittedAt string   `json:"submittedAt"`
	} `json:"reviews"`
	Comments []struct {
		Author    ghAuthor `json:"author"`
		CreatedAt string   `json:"createdAt"`
	} `json:"comments"`
}

var successConclusions = map[string]bool{"SUCCESS": true, "NEUTRAL": true, "SKIPPED": true}

// checkFailing reports whether one statusCheckRollup entry is a FAILING check.
// The rollup mixes two shapes and a check can arrive as either:
//   - CheckRun (GitHub Actions, App checks): a `status` (QUEUED/IN_PROGRESS/COMPLETED)
//     plus a `conclusion`; failing == COMPLETED with a non-success conclusion.
//   - StatusContext (legacy commit statuses — Buildkite pipelines commonly
//     report THIS way, e.g. buildkite/unit-tests): a `state` (SUCCESS/PENDING/FAILURE/ERROR/
//     EXPECTED), no status/conclusion; failing == FAILURE or ERROR.
//
// Only genuinely-finished failures count: an IN_PROGRESS CheckRun and a PENDING/
// EXPECTED StatusContext are NOT failing (they surface as BLOCKED, not a CI job).
func checkFailing(status, conclusion, state string) bool {
	if status == "COMPLETED" && !successConclusions[conclusion] {
		return true
	}
	return state == "FAILURE" || state == "ERROR"
}

// parseSelfPRs computes SELF PRFacts from `gh pr list --json …` output.
func parseSelfPRs(raw []byte, me string, now time.Time, deny map[string]bool) ([]PRFact, error) {
	var list []ghSelfPR
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	staleBefore := now.Add(-staleCutoff)
	out := make([]PRFact, 0, len(list))
	for _, p := range list {
		var fails []string
		var failDetails []CheckRef
		for _, ch := range p.StatusCheckRollup {
			if checkFailing(ch.Status, ch.Conclusion, ch.State) {
				name := ch.Name
				if name == "" {
					name = ch.Context
				}
				fails = append(fails, name)
				url := ch.DetailsURL
				if url == "" {
					url = ch.TargetURL
				}
				failDetails = append(failDetails, CheckRef{Name: name, URL: url})
			}
		}
		var lastReview, myLast, otherLast string
		for _, r := range p.Reviews {
			if r.SubmittedAt != "" && r.SubmittedAt > lastReview {
				lastReview = r.SubmittedAt
			}
			switch {
			case r.Author.Login == me:
				myLast = maxTS(myLast, r.SubmittedAt)
			case !isBot(r.Author.Login, r.Author.Typename, deny):
				otherLast = maxTS(otherLast, r.SubmittedAt)
			}
		}
		for _, c := range p.Comments {
			switch {
			case c.Author.Login == me:
				myLast = maxTS(myLast, c.CreatedAt)
			case !isBot(c.Author.Login, c.Author.Typename, deny):
				otherLast = maxTS(otherLast, c.CreatedAt)
			}
		}
		stale := false
		if t, err := time.Parse(time.RFC3339, p.UpdatedAt); err == nil {
			stale = t.Before(staleBefore)
		}
		out = append(out, PRFact{
			Number: p.Number, AuthoredByMe: true, Title: p.Title, URL: p.URL, Branch: p.HeadRefName, Base: p.BaseRefName,
			IsDraft: p.IsDraft, RD: p.ReviewDecision, MS: p.MergeStateStatus,
			C: len(p.Comments), R: len(p.Reviews),
			LastReview: strOrNil(lastReview), Fails: fails, Stale: stale,
			MyLastActivityAt: strOrNil(myLast), LatestOthersActivityAt: strOrNil(otherLast),
			FailDetails: failDetails,
		})
	}
	return out, nil
}

type othersActivity struct {
	myLast     *string
	lastCommit *string
}

type ghGraphQLResp struct {
	Data map[string]struct {
		PullRequest struct {
			Reviews struct {
				Nodes []struct {
					Author      ghAuthor `json:"author"`
					SubmittedAt string   `json:"submittedAt"`
				} `json:"nodes"`
			} `json:"reviews"`
			Comments struct {
				Nodes []struct {
					Author    ghAuthor `json:"author"`
					CreatedAt string   `json:"createdAt"`
				} `json:"nodes"`
			} `json:"comments"`
			Commits struct {
				Nodes []struct {
					Commit struct {
						CommittedDate string `json:"committedDate"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
		} `json:"pullRequest"`
	} `json:"data"`
}

// parseGraphQL computes, per OTHERS PR, myLastActivityAt (author==me) and
// lastCommitAt (any commit). Bot filtering does not apply to OTHERS.
func parseGraphQL(raw []byte, me string) (map[int]othersActivity, error) {
	var resp ghGraphQLResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := map[int]othersActivity{}
	for alias, node := range resp.Data {
		n, err := strconv.Atoi(strings.TrimPrefix(alias, "pr"))
		if err != nil {
			continue
		}
		var myLast, lastCommit string
		for _, r := range node.PullRequest.Reviews.Nodes {
			if r.Author.Login == me {
				myLast = maxTS(myLast, r.SubmittedAt)
			}
		}
		for _, c := range node.PullRequest.Comments.Nodes {
			if c.Author.Login == me {
				myLast = maxTS(myLast, c.CreatedAt)
			}
		}
		for _, cm := range node.PullRequest.Commits.Nodes {
			lastCommit = maxTS(lastCommit, cm.Commit.CommittedDate)
		}
		out[n] = othersActivity{myLast: strOrNil(myLast), lastCommit: strOrNil(lastCommit)}
	}
	return out, nil
}

// ghSelfGraphQLResp is the SELF batched query response (unresolved review
// threads + last commit + review/comment timestamps for waitingFeedback).
type ghSelfGraphQLResp struct {
	Data map[string]struct {
		PullRequest struct {
			ReviewThreads struct {
				Nodes []struct {
					IsResolved bool `json:"isResolved"`
					IsOutdated bool `json:"isOutdated"`
					Comments   struct {
						Nodes []struct {
							Author ghAuthor `json:"author"`
						} `json:"nodes"`
					} `json:"comments"`
				} `json:"nodes"`
			} `json:"reviewThreads"`
			Commits struct {
				Nodes []struct {
					Commit struct {
						CommittedDate string `json:"committedDate"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
			Reviews struct {
				Nodes []struct {
					Author      ghAuthor `json:"author"`
					SubmittedAt string   `json:"submittedAt"`
				} `json:"nodes"`
			} `json:"reviews"`
			Comments struct {
				Nodes []struct {
					Author    ghAuthor `json:"author"`
					CreatedAt string   `json:"createdAt"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"pullRequest"`
	} `json:"data"`
}

// parseSelfGraphQL computes waitingFeedback per SELF PR:
//   - any UNRESOLVED (isResolved==false, ignoring isOutdated==true) review thread
//     whose first comment's author is a human OTHER than the PR author, OR
//   - any review/comment by a human OTHER than the PR author submitted after the
//     PR's last commit.
//
// Bot authors are excluded via isBot; the PR author (me) is excluded too —
// waitingFeedback is about OTHERS' feedback sitting in your court, so your own
// comments/reviews on your own PR (even after your last commit) must NOT trip it.
func parseSelfGraphQL(raw []byte, deny map[string]bool, me string) (map[int]bool, error) {
	var resp ghSelfGraphQLResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := map[int]bool{}
	for alias, node := range resp.Data {
		n, err := strconv.Atoi(strings.TrimPrefix(alias, "sf"))
		if err != nil {
			continue
		}
		pr := node.PullRequest
		waiting := false

		for _, th := range pr.ReviewThreads.Nodes {
			if th.IsResolved || th.IsOutdated {
				continue
			}
			var login, typ string
			if len(th.Comments.Nodes) > 0 {
				login = th.Comments.Nodes[0].Author.Login
				typ = th.Comments.Nodes[0].Author.Typename
			}
			if login != me && !isBot(login, typ, deny) {
				waiting = true
				break
			}
		}

		if !waiting {
			var lastCommit string
			for _, c := range pr.Commits.Nodes {
				lastCommit = maxTS(lastCommit, c.Commit.CommittedDate)
			}
			if lastCommit != "" {
				for _, r := range pr.Reviews.Nodes {
					if r.SubmittedAt > lastCommit && r.Author.Login != me && !isBot(r.Author.Login, r.Author.Typename, deny) {
						waiting = true
						break
					}
				}
				if !waiting {
					for _, c := range pr.Comments.Nodes {
						if c.CreatedAt > lastCommit && c.Author.Login != me && !isBot(c.Author.Login, c.Author.Typename, deny) {
							waiting = true
							break
						}
					}
				}
			}
		}
		out[n] = waiting
	}
	return out, nil
}

// buildSelfGraphQL builds one aliased block per SELF PR: unresolved review
// threads, the last commit date, and review/comment authors+timestamps.
func buildSelfGraphQL(owner, name string, numbers []int) string {
	var sb strings.Builder
	sb.WriteString("query{")
	for _, n := range numbers {
		sb.WriteString(fmt.Sprintf(
			`sf%d: repository(owner:%q,name:%q){pullRequest(number:%d){reviewThreads(first:100){nodes{isResolved isOutdated comments(first:1){nodes{author{login __typename}}}}} commits(last:1){nodes{commit{committedDate}}} reviews(last:100){nodes{author{login __typename} submittedAt}} comments(last:100){nodes{author{login __typename} createdAt}}}} `,
			n, owner, name, n))
	}
	sb.WriteString("}")
	return sb.String()
}

// buildGraphQL builds one aliased repository(...).pullRequest(...) block per PR.
func buildGraphQL(owner, name string, numbers []int) string {
	var sb strings.Builder
	sb.WriteString("query{")
	for _, n := range numbers {
		sb.WriteString(fmt.Sprintf(
			`pr%d: repository(owner:%q,name:%q){pullRequest(number:%d){reviews(last:100){nodes{author{login __typename} submittedAt}} comments(last:100){nodes{author{login __typename} createdAt}} commits(last:1){nodes{commit{committedDate}}}}} `,
			n, owner, name, n))
	}
	sb.WriteString("}")
	return sb.String()
}

func splitRepo(repo string) (owner, name string) {
	i := strings.Index(repo, "/")
	if i < 0 {
		return repo, ""
	}
	return repo[:i], repo[i+1:]
}

func maxTS(cur, cand string) string {
	if cand != "" && cand > cur {
		return cand
	}
	return cur
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}
