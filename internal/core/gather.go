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
// __typename == "Bot" signal when available; otherwise (an author with only a
// login, e.g. from `gh pr view`) falls back to the login denylist/pattern.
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
	// GitHub (or a proxy in front of it) answering with a body that isn't JSON, such as
	// a plain-text "no healthy upstream": gh, or its --jq, fails to decode it.
	"no healthy upstream", "invalid character", "unexpected end of json input",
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

// selfPRFields are the per-PR fields `gh pr view` fetches on the fallback path (a
// PR whose check rollup overflows one GraphQL page — see gatherSelf).
const selfPRFields = "number,title,url,headRefName,baseRefName,isDraft,reviewDecision,mergeStateStatus,updatedAt,statusCheckRollup,reviews,comments"

// selfPRConcurrency bounds parallel fallback `gh pr view` calls.
const selfPRConcurrency = 6

// SELF detail is fetched as batched GraphQL: selfBatchSize PRs per query (measured
// against GitHub on 88 PRs: 10/query ≈ 4s; 50/query timed out; 88/query returned
// partial data with resource-limit errors), selfBatchConcurrency queries in flight.
const (
	selfBatchSize        = 10
	selfBatchConcurrency = 3
)

// fetchSelfPRViews fetches each PR's full detail via `gh pr view` in parallel (gh
// pages every connection, so this is exact for any size) and returns a JSON array in
// the shape parseSelfPRs reads, in nums order.
func (a *App) fetchSelfPRViews(nums []int) ([]byte, string, error) {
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
		}(i, n)
	}
	wg.Wait()

	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, r := range results {
		if r.err != nil {
			return nil, fmt.Sprintf("gh pr view %d: %s", nums[i], r.se), fmt.Errorf("gh pr view %d failed: %v", nums[i], r.err)
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(r.raw)
	}
	buf.WriteByte(']')
	return buf.Bytes(), "", nil
}

// prListLimit is the --limit on the PR list/search calls. gh pages these for us; 1000
// is GitHub search's hard result cap. The old limit of 100 truncated silently, 12 PRs
// above a real user's 88 open ones.
const prListLimit = 1000

// checkListCap fails a list that came back full. A full list may be truncated, and
// the PRs past the cap would vanish from the tables (reading as merged/closed), so
// fail loudly instead of guessing.
func checkListCap(n int, what string) error {
	if n >= prListLimit {
		return fmt.Errorf("%d %s hit the %d-result list cap; panopticon cannot see past it", n, what, prListLimit)
	}
	return nil
}

// gatherSelf builds the SELF facts: list the open PR numbers (cheap — numbers only;
// heavy fields on the list call exceed GitHub's resource limits), then fetch detail +
// waitingFeedback for selfBatchSize PRs per batched GraphQL query. A PR whose check
// rollup has more than one page (>100 contexts) has its checks re-fetched via `gh pr
// view`, which pages, so a failing check can never be silently cut off.
func (a *App) gatherSelf(ts, me string, now time.Time, deny map[string]bool) ([]PRFact, error) {
	listArgs := []string{"pr", "list", "--repo", a.Repo, "--author", "@me", "--state", "open", "--limit", strconv.Itoa(prListLimit),
		"--json", "number"}
	listRaw, listErr, err := a.runGh(listArgs...)
	if err != nil {
		a.writeLastError(ts, "gh pr list failed: "+err.Error(), "gh "+strings.Join(listArgs, " "), listErr)
		return nil, fmt.Errorf("gh pr list failed: %v", err)
	}
	var listed []struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(listRaw, &listed); err != nil {
		a.writeLastError(ts, "parse PR number list: "+err.Error(), "gh "+strings.Join(listArgs, " "), string(listRaw))
		return nil, fmt.Errorf("parse PR number list: %v", err)
	}
	if err := checkListCap(len(listed), "open self-authored PRs"); err != nil {
		a.writeLastError(ts, err.Error(), "gh "+strings.Join(listArgs, " "), "")
		return nil, err
	}
	if len(listed) == 0 {
		return nil, nil
	}
	nums := make([]int, len(listed))
	for i, l := range listed {
		nums[i] = l.Number
	}

	type batch struct {
		raw []byte
		se  string
		err error
	}
	var chunks [][]int
	for i := 0; i < len(nums); i += selfBatchSize {
		chunks = append(chunks, nums[i:min(i+selfBatchSize, len(nums))])
	}
	owner, name := splitRepo(a.Repo)
	results := make([]batch, len(chunks))
	sem := make(chan struct{}, selfBatchConcurrency)
	var wg sync.WaitGroup
	for i, c := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, c []int) {
			defer wg.Done()
			defer func() { <-sem }()
			raw, se, err := a.runGh("api", "graphql", "-f", "query="+buildSelfGraphQL(owner, name, c))
			results[i] = batch{raw: raw, se: se, err: err}
		}(i, c)
	}
	wg.Wait()

	details := map[int]selfDetail{}
	waiting := map[int]bool{}
	for i, r := range results {
		what := fmt.Sprintf("gh api graphql -f query=<self batch %d/%d: PRs %v>", i+1, len(chunks), chunks[i])
		if r.err != nil {
			a.writeLastError(ts, "gh api graphql (self) failed: "+r.err.Error(), what, r.se)
			return nil, fmt.Errorf("gh api graphql (self) failed: %v", r.err)
		}
		d, perr := parseSelfDetails(r.raw)
		if perr == nil {
			var w map[int]bool
			if w, perr = parseSelfGraphQL(r.raw, deny, me); perr == nil {
				for n, v := range w {
					waiting[n] = v
				}
			}
		}
		if perr != nil {
			a.writeLastError(ts, "parse self graphql: "+perr.Error(), what, string(r.raw))
			return nil, fmt.Errorf("parse self graphql: %v", perr)
		}
		for n, v := range d {
			details[n] = v
		}
	}

	out := make([]PRFact, 0, len(nums))
	idx := map[int]int{}
	var overflow []int
	for _, n := range nums {
		d, ok := details[n]
		if !ok {
			// A listed PR the batch returned no data for: never drop it silently (it
			// would read as merged/closed) — fail the gather loudly instead.
			a.writeLastError(ts, fmt.Sprintf("self graphql returned no data for PR #%d", n), "gh api graphql -f query=<self batched>", "")
			return nil, fmt.Errorf("self graphql returned no data for PR #%d", n)
		}
		if d.moreChecks {
			overflow = append(overflow, n)
		}
		f := selfFact(d.pr, d.comments, d.reviews, me, now, deny)
		f.WaitingFeedback = waiting[n]
		if d.stall != nil {
			d.stall.Author = me // the SELF list is author:@me
			f.Stall = d.stall
		}
		idx[n] = len(out)
		out = append(out, f)
	}

	if len(overflow) > 0 {
		raw, se, err := a.fetchSelfPRViews(overflow)
		if err != nil {
			a.writeLastError(ts, "gh pr view (check-rollup overflow) failed: "+err.Error(), "gh pr view <n> --json "+selfPRFields, se)
			return nil, err
		}
		exact, perr := parseSelfPRs(raw, me, now, deny)
		if perr != nil {
			a.writeLastError(ts, "parse self PRs: "+perr.Error(), "gh pr view <n> --json "+selfPRFields, string(raw))
			return nil, fmt.Errorf("parse self PRs: %v", perr)
		}
		// Take ONLY the check results from the exact fetch: everything else the batch
		// already has completely, and with __typename bot detection pr view lacks.
		for _, e := range exact {
			f := &out[idx[e.Number]]
			f.Fails, f.FailDetails = e.Fails, e.FailDetails
		}
	}
	return out, nil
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

	selfPRs, err := a.gatherSelf(ts, me, now, deny)
	if err != nil {
		return Facts{}, err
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
		args := []string{"search", "prs", "--repo", a.Repo, "--state", "open", flag, "@me", "--limit", strconv.Itoa(prListLimit),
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
		if err := checkListCap(len(res), "open PRs matching "+flag+" @me"); err != nil {
			a.writeLastError(ts, err.Error(), "gh "+strings.Join(args, " "), "")
			return nil, err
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
			Branch: act.head, Base: act.base, IsDraft: act.draft,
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

// ghCheck is one statusCheckRollup context: a CheckRun (status/conclusion/name/
// detailsUrl) or a StatusContext (state/context/targetUrl). gh pr view and GraphQL
// use the same field names.
type ghCheck struct {
	Typename   string `json:"__typename"`
	Status     string `json:"status"`     // CheckRun: QUEUED/IN_PROGRESS/COMPLETED
	Conclusion string `json:"conclusion"` // CheckRun: SUCCESS/FAILURE/…
	State      string `json:"state"`      // StatusContext: SUCCESS/PENDING/FAILURE/ERROR/EXPECTED
	Name       string `json:"name"`
	Context    string `json:"context"`
	DetailsURL string `json:"detailsUrl"` // CheckRun build link (Buildkite)
	TargetURL  string `json:"targetUrl"`  // StatusContext build link (Buildkite)
	// CompletedAt (CheckRun) and CreatedAt (StatusContext) date the result, for stall
	// detection's "CI green since". Only the batched GraphQL path fetches them.
	CompletedAt string `json:"completedAt"`
	CreatedAt   string `json:"createdAt"`
}

type ghReview struct {
	Author      ghAuthor `json:"author"`
	SubmittedAt string   `json:"submittedAt"`
	State       string   `json:"state"`  // batched GraphQL path only (stall detection)
	Commit      *ghOID   `json:"commit"` // batched GraphQL path only (stall detection)
	ID          string   `json:"id"`     // latestOpinionatedReviews only (stall blockers)
	Body        string   `json:"body"`   // latestOpinionatedReviews only (stall blockers)
}

type ghOID struct {
	OID string `json:"oid"`
}

// ghThreadComment is one fetched comment of a review thread (the newest 10). ReplyTo is
// the comment it answers: GitHub threads every reply to the thread's first comment, so
// ReplyTo's author is the thread's opener even when the first comment wasn't fetched.
type ghThreadComment struct {
	Author    ghAuthor `json:"author"`
	CreatedAt string   `json:"createdAt"`
	Body      string   `json:"body"` // SELF batched query only (stall blockers)
	ReplyTo   *struct {
		Author ghAuthor `json:"author"`
	} `json:"replyTo"`
}

// ghThread is one review thread of the SELF batched query.
type ghThread struct {
	ID         string `json:"id"`   // SELF batched query only (stall blockers)
	Path       string `json:"path"` // SELF batched query only (stall blockers)
	IsResolved bool   `json:"isResolved"`
	IsOutdated bool   `json:"isOutdated"`
	Comments   struct {
		Nodes []ghThreadComment `json:"nodes"`
	} `json:"comments"`
}

// opener is who started the thread: the author of the comment the oldest fetched one
// replies to, or of the oldest fetched one itself when it is the first. ok is false for
// a thread with no comments fetched.
func (t ghThread) opener() (ghAuthor, bool) {
	cs := t.Comments.Nodes
	if len(cs) == 0 {
		return ghAuthor{}, false
	}
	if cs[0].ReplyTo != nil {
		return cs[0].ReplyTo.Author, true
	}
	return cs[0].Author, true
}

type ghComment struct {
	Author       ghAuthor `json:"author"`
	CreatedAt    string   `json:"createdAt"`
	LastEditedAt string   `json:"lastEditedAt"` // SELF batched query only (stall blockers)
	Body         string   `json:"body"`         // SELF batched query only (stall blockers)
}

// ghSelfPR is one SELF PR's detail in `gh pr view --json` shape.
type ghSelfPR struct {
	Number            int         `json:"number"`
	Title             string      `json:"title"`
	URL               string      `json:"url"`
	HeadRefName       string      `json:"headRefName"`
	BaseRefName       string      `json:"baseRefName"`
	IsDraft           bool        `json:"isDraft"`
	ReviewDecision    string      `json:"reviewDecision"`
	MergeStateStatus  string      `json:"mergeStateStatus"`
	UpdatedAt         string      `json:"updatedAt"`
	StatusCheckRollup []ghCheck   `json:"statusCheckRollup"`
	ID                string      `json:"id"`
	HeadRefOid        string      `json:"headRefOid"`
	IsInMergeQueue    bool        `json:"isInMergeQueue"`
	Reviews           []ghReview  `json:"reviews"`
	Comments          []ghComment `json:"comments"`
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

// parseSelfPRs computes SELF PRFacts from `gh pr view --json …` output (an array).
// gh pages every connection, so the comment/review counts are the slice lengths.
func parseSelfPRs(raw []byte, me string, now time.Time, deny map[string]bool) ([]PRFact, error) {
	var list []ghSelfPR
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := make([]PRFact, 0, len(list))
	for _, p := range list {
		out = append(out, selfFact(p, len(p.Comments), len(p.Reviews), me, now, deny))
	}
	return out, nil
}

// selfFact computes one SELF PRFact. comments/reviews are the TOTAL counts (the
// newFeedback diff signal) — on the GraphQL path p carries only the latest page of
// nodes, which still holds the newest timestamps the activity fields need.
func selfFact(p ghSelfPR, comments, reviews int, me string, now time.Time, deny map[string]bool) PRFact {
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
		stale = t.Before(now.Add(-staleCutoff))
	}
	return PRFact{
		Number: p.Number, AuthoredByMe: true, Title: p.Title, URL: p.URL, Branch: p.HeadRefName, Base: p.BaseRefName,
		IsDraft: p.IsDraft, RD: p.ReviewDecision, MS: p.MergeStateStatus,
		C: comments, R: reviews,
		LastReview: strOrNil(lastReview), Fails: fails, Stale: stale,
		MyLastActivityAt: strOrNil(myLast), LatestOthersActivityAt: strOrNil(otherLast),
		FailDetails: failDetails,
		NodeID:      p.ID, HeadOid: p.HeadRefOid, InMergeQueue: p.IsInMergeQueue,
	}
}

// selfDetail is one PR's parsed batched-GraphQL detail.
type selfDetail struct {
	pr                ghSelfPR    // latest-page nodes in gh pr view shape
	comments, reviews int         // totalCounts
	moreChecks        bool        // check rollup overflowed its page → refetch via gh pr view
	stall             *StallInput // stall detection's extra input (Author is set by gatherSelf)
}

// ghSelfDetailResp is the detail half of the SELF batched query response (the
// waitingFeedback half is read from the same bytes by parseSelfGraphQL).
type ghSelfDetailResp struct {
	Data map[string]struct {
		PullRequest *struct {
			Number           int    `json:"number"`
			Title            string `json:"title"`
			URL              string `json:"url"`
			HeadRefName      string `json:"headRefName"`
			BaseRefName      string `json:"baseRefName"`
			IsDraft          bool   `json:"isDraft"`
			ReviewDecision   string `json:"reviewDecision"`
			MergeStateStatus string `json:"mergeStateStatus"`
			UpdatedAt        string `json:"updatedAt"`
			ID               string `json:"id"`
			HeadRefOid       string `json:"headRefOid"`
			IsInMergeQueue   bool   `json:"isInMergeQueue"`
			ReviewThreads    struct {
				Nodes []ghThread `json:"nodes"`
			} `json:"reviewThreads"`
			LatestOpinionatedReviews struct {
				Nodes []ghReview `json:"nodes"`
			} `json:"latestOpinionatedReviews"`
			Files struct {
				PageInfo struct {
					HasNextPage bool `json:"hasNextPage"`
				} `json:"pageInfo"`
				Nodes []struct {
					Path string `json:"path"`
				} `json:"nodes"`
			} `json:"files"`
			ReviewRequests struct {
				Nodes []struct {
					RequestedReviewer *struct {
						Typename     string `json:"__typename"`
						Login        string `json:"login"`
						CombinedSlug string `json:"combinedSlug"`
					} `json:"requestedReviewer"`
				} `json:"nodes"`
			} `json:"reviewRequests"`
			Commits struct {
				Nodes []struct {
					Commit struct {
						CommittedDate     string `json:"committedDate"`
						StatusCheckRollup *struct {
							State    string `json:"state"`
							Contexts struct {
								PageInfo struct {
									HasNextPage bool `json:"hasNextPage"`
								} `json:"pageInfo"`
								Nodes []ghCheck `json:"nodes"`
							} `json:"contexts"`
						} `json:"statusCheckRollup"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
			Reviews struct {
				TotalCount int        `json:"totalCount"`
				Nodes      []ghReview `json:"nodes"`
			} `json:"reviews"`
			Comments struct {
				TotalCount int         `json:"totalCount"`
				Nodes      []ghComment `json:"nodes"`
			} `json:"comments"`
		} `json:"pullRequest"`
		DefaultBranchRef *struct {
			Name string `json:"name"`
		} `json:"defaultBranchRef"`
	} `json:"data"`
}

// parseSelfDetails reads the per-PR detail out of a SELF batched query response,
// keyed by PR number. A null pullRequest is omitted (the caller fails on a missing PR).
func parseSelfDetails(raw []byte) (map[int]selfDetail, error) {
	var resp ghSelfDetailResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := map[int]selfDetail{}
	for alias, node := range resp.Data {
		if !strings.HasPrefix(alias, "sf") || node.PullRequest == nil {
			continue
		}
		pr := node.PullRequest
		d := selfDetail{
			pr: ghSelfPR{
				Number: pr.Number, Title: pr.Title, URL: pr.URL, HeadRefName: pr.HeadRefName, BaseRefName: pr.BaseRefName,
				IsDraft: pr.IsDraft, ReviewDecision: pr.ReviewDecision, MergeStateStatus: pr.MergeStateStatus, UpdatedAt: pr.UpdatedAt,
				ID: pr.ID, HeadRefOid: pr.HeadRefOid, IsInMergeQueue: pr.IsInMergeQueue,
				Reviews: pr.Reviews.Nodes, Comments: pr.Comments.Nodes,
			},
			comments: pr.Comments.TotalCount,
			reviews:  pr.Reviews.TotalCount,
		}
		st := &StallInput{ChecksComplete: true}
		if node.DefaultBranchRef != nil {
			st.DefaultBranch = node.DefaultBranchRef.Name
		}
		for _, c := range pr.Commits.Nodes {
			st.CommittedAt = parseStallTime(c.Commit.CommittedDate)
			if r := c.Commit.StatusCheckRollup; r != nil {
				d.pr.StatusCheckRollup = append(d.pr.StatusCheckRollup, r.Contexts.Nodes...)
				d.moreChecks = d.moreChecks || r.Contexts.PageInfo.HasNextPage
				st.Rollup = r.State
				st.ChecksComplete = !r.Contexts.PageInfo.HasNextPage
				for _, x := range r.Contexts.Nodes {
					if x.Typename == "StatusContext" {
						st.Checks = append(st.Checks, StallCheck{Name: x.Context, Result: x.State, Done: parseStallTime(x.CreatedAt)})
					} else {
						st.Checks = append(st.Checks, StallCheck{Name: x.Name, Status: x.Status, Result: x.Conclusion, Done: parseStallTime(x.CompletedAt)})
					}
				}
			}
		}
		st.Reviews, st.Opinions = stallReviews(pr.Reviews.Nodes), stallReviews(pr.LatestOpinionatedReviews.Nodes)
		for _, t := range pr.ReviewThreads.Nodes {
			st.Threads = append(st.Threads, stallThread(t))
		}
		for _, c := range pr.Comments.Nodes {
			who := stallLogin(c.Author)
			marks, mentions := stallCommentFacts(who, c.Body)
			st.Comments = append(st.Comments, StallEvent{Author: who, At: parseStallTime(c.CreatedAt),
				Edited: parseStallTime(c.LastEditedAt), Marks: marks, Mentions: mentions})
		}
		// A PR with no files fetched (none, or a response without the field) has no
		// complete list: no thread is judged moot from it.
		st.FilesComplete = len(pr.Files.Nodes) > 0 && !pr.Files.PageInfo.HasNextPage
		for _, f := range pr.Files.Nodes {
			st.Files = append(st.Files, f.Path)
		}
		for _, rq := range pr.ReviewRequests.Nodes {
			switch r := rq.RequestedReviewer; {
			case r == nil:
			case r.CombinedSlug != "":
				st.Requested = append(st.Requested, r.CombinedSlug)
			case r.Login != "":
				st.Requested = append(st.Requested, r.Login)
			}
		}
		d.stall = st
		out[pr.Number] = d
	}
	return out, nil
}

type othersActivity struct {
	myLast     *string
	lastCommit *string
	head, base string // headRefName / baseRefName — named in a review job's prompt
	draft      bool   // a draft is not ready for review, so it gets no review job
}

type ghGraphQLResp struct {
	Data map[string]struct {
		PullRequest struct {
			HeadRefName string `json:"headRefName"`
			BaseRefName string `json:"baseRefName"`
			IsDraft     bool   `json:"isDraft"`
			Reviews     struct {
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
// lastCommitAt (any commit), and carries its head/base branch and draft flag. Bot
// filtering does not apply to OTHERS.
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
		pr := node.PullRequest
		out[n] = othersActivity{myLast: strOrNil(myLast), lastCommit: strOrNil(lastCommit),
			head: pr.HeadRefName, base: pr.BaseRefName, draft: pr.IsDraft}
	}
	return out, nil
}

// ghSelfGraphQLResp is the SELF batched query response (unresolved review
// threads + last commit + review/comment timestamps for waitingFeedback).
type ghSelfGraphQLResp struct {
	Data map[string]struct {
		PullRequest struct {
			ReviewThreads struct {
				Nodes []ghThread `json:"nodes"`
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
			op, _ := th.opener()
			login, typ := op.Login, op.Typename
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

// buildSelfGraphQL builds one aliased block per SELF PR carrying everything SELF
// needs: the PR detail (scalars, the last commit's check rollup, review/comment
// totals + latest nodes) and the waitingFeedback inputs (unresolved review threads,
// last commit date, review/comment authors+timestamps).
func buildSelfGraphQL(owner, name string, numbers []int) string {
	var sb strings.Builder
	sb.WriteString("query{")
	for _, n := range numbers {
		sb.WriteString(fmt.Sprintf(
			`sf%d: repository(owner:%q,name:%q){pullRequest(number:%d){number title url headRefName baseRefName isDraft reviewDecision mergeStateStatus updatedAt id headRefOid isInMergeQueue `+
				`reviewThreads(first:100){nodes{id path isResolved isOutdated comments(last:10){nodes{author{login __typename} createdAt body replyTo{author{login __typename}}}}}} `+
				`commits(last:1){nodes{commit{committedDate statusCheckRollup{state contexts(first:100){pageInfo{hasNextPage} nodes{__typename ... on CheckRun{name status conclusion detailsUrl completedAt} ... on StatusContext{context state targetUrl createdAt}}}}}}} `+
				`reviews(last:100){totalCount nodes{author{login __typename} submittedAt state commit{oid}}} `+
				`latestOpinionatedReviews(first:100){nodes{id author{login __typename} submittedAt state commit{oid} body}} `+
				`files(first:100){pageInfo{hasNextPage} nodes{path}} `+
				`reviewRequests(first:20){nodes{requestedReviewer{__typename ... on User{login} ... on Team{combinedSlug}}}} `+
				`comments(last:100){totalCount nodes{author{login __typename} createdAt lastEditedAt body}}} defaultBranchRef{name}} `,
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
			`pr%d: repository(owner:%q,name:%q){pullRequest(number:%d){headRefName baseRefName isDraft reviews(last:100){nodes{author{login __typename} submittedAt}} comments(last:100){nodes{author{login __typename} createdAt}} commits(last:1){nodes{commit{committedDate}}}}} `,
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

// ---- stall detection input (see stall.go) ---------------------------------

// stallLogin is a login as stall detection compares it: a deleted account (a null
// author, decoded as "") is "ghost", as GitHub shows it.
func stallLogin(a ghAuthor) string {
	if a.Login == "" {
		return "ghost"
	}
	return a.Login
}

// parseStallTime reads a GitHub timestamp; an empty or bad one is the zero time.
func parseStallTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func stallReviews(rs []ghReview) []StallReview {
	var out []StallReview
	for _, r := range rs {
		oid := ""
		if r.Commit != nil {
			oid = r.Commit.OID
		}
		who := stallLogin(r.Author)
		sr := StallReview{Author: who, State: r.State, CommitOID: oid, At: parseStallTime(r.SubmittedAt), ID: r.ID}
		if stallScript(who) {
			sr.Report = stallReportKind(r.Body)
		}
		out = append(out, sr)
	}
	return out
}

// stallThread reads a review thread as stall detection sees it: its opener, its newest
// comment, and whether anyone but the opener wrote one of the comments fetched.
//
// For the blockers it also keeps the thread's id and file, everyone who spoke, and, when
// a script reporter opened it and its opening comment was fetched, which Danger report
// that is and the code owner it names. Bodies aren't kept.
func stallThread(t ghThread) StallThread {
	th := StallThread{Resolved: t.IsResolved, ID: t.ID, Path: t.Path}
	op, ok := t.opener()
	if !ok {
		return th
	}
	th.Opener = stallLogin(op)
	cs := t.Comments.Nodes
	last := cs[len(cs)-1]
	th.LastAuthor, th.LastAt = stallLogin(last.Author), parseStallTime(last.CreatedAt)
	for _, c := range cs {
		who := stallLogin(c.Author)
		th.Replied = th.Replied || who != th.Opener
		if !containsStr(th.Voices, who) {
			th.Voices = append(th.Voices, who)
		}
	}
	if first := cs[0]; first.ReplyTo == nil && stallScript(th.Opener) {
		th.Report = stallReportKind(first.Body)
		if th.Report == StallDangerCodeowners {
			th.Owner = stallCodeOwner(first.Body)
		}
	}
	return th
}
