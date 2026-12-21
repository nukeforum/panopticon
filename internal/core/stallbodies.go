package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The stall blockers' second pass. Stall detection reads no comment or review body, so
// the batched SELF query that runs every gather fetches none. Only when a PR is judged
// stalled are the stalled PRs read again, here: the bodies the blockers need (each
// review thread's opening comment, the latest opinions, the newest 100 PR comments, and
// each person's newest review) and the default branch's ruleset (how many approvals,
// which teams must review which paths). The bodies are read down to what
// stallblockers.go uses and not kept; what they say is kept in stalled.json, so a PR
// with nothing new isn't read again (stallBodiesReusable).

// StallBodies is what the second pass read about one stalled PR.
type StallBodies struct {
	// Threads are the Danger reports that open review threads, by thread id: only
	// threads a script reporter opened.
	Threads map[string]StallThreadReport `json:"threads,omitempty"`
	// Reports are the Danger kinds of the script reporters' opinions, by review id.
	Reports map[string]string `json:"reports,omitempty"`
	// Comments are the newest top-level comments, oldest first, with their edit times,
	// CodeRabbit marks and mentions.
	Comments []StallEvent `json:"comments,omitempty"`
	// ReviewNotes are the people's newest reviews whose bodies ask or request something
	// (stallReviewNoteKind), oldest first.
	ReviewNotes []StallReviewNote `json:"reviewNotes,omitempty"`
}

// StallThreadReport is the Danger report a thread opens with, and the code owner a
// CODEOWNERS report names.
type StallThreadReport struct {
	Report string `json:"report,omitempty"`
	Owner  string `json:"owner,omitempty"`
}

// StallReviewNote is a person's review whose body asks a question or requests a change:
// the review-level comment, not its threads. The body itself isn't kept.
type StallReviewNote struct {
	ID     string    `json:"id"`
	Author string    `json:"author"`
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"` // stallNoteQuestion or stallNoteRequest
}

// Review-body kinds.
const (
	stallNoteQuestion = "question"
	stallNoteRequest  = "request"
)

// StallRules is what a branch's rulesets require of a PR into it.
type StallRules struct {
	// Approvals is the most approving reviews any pull_request rule requires.
	Approvals int
	// Teams are the rules' required reviewer teams and the paths they must approve.
	Teams []StallRequiredTeam
}

// StallRequiredTeam is a team a ruleset requires to approve changes to Patterns.
type StallRequiredTeam struct {
	Slug     string // "org/slug"
	Patterns []string
}

// apply returns pr with the second pass's reading of its bodies filled in.
func (b StallBodies) apply(pr StallPR) StallPR {
	pr.Threads = append([]StallThread(nil), pr.Threads...)
	for i, t := range pr.Threads {
		if r, ok := b.Threads[t.ID]; ok && t.ID != "" {
			pr.Threads[i].Report, pr.Threads[i].Owner = r.Report, r.Owner
		}
	}
	pr.Opinions = append([]StallReview(nil), pr.Opinions...)
	for i, o := range pr.Opinions {
		if k, ok := b.Reports[o.ID]; ok && o.ID != "" {
			pr.Opinions[i].Report = k
		}
	}
	pr.Comments = b.Comments
	pr.ReviewNotes = b.ReviewNotes
	return pr
}

// stallBodiesBatch is how many stalled PRs one second-pass query reads: selfBatchSize,
// as for the first pass.
const stallBodiesBatch = selfBatchSize

// stallMaxReviewers bounds the people whose newest review one PR's second pass reads;
// stallMaxReviewBody is how much of a review body is read for what it asks.
const (
	stallMaxReviewers  = 10
	stallMaxReviewBody = 4000
)

// stallReviewers are the people whose newest review the second pass reads for pr: every
// reviewer the first pass saw but the author, review bots and script reporters, the most
// recent first, at most stallMaxReviewers.
func stallReviewers(pr StallPR) []string {
	last := map[string]time.Time{}
	for _, rs := range [][]StallReview{pr.Reviews, pr.Opinions} {
		for _, r := range rs {
			if r.Author == pr.Author || r.Author == "" || r.Author == "ghost" || stallAutomated(r.Author) {
				continue
			}
			if r.At.After(last[r.Author]) || last[r.Author].IsZero() {
				last[r.Author] = r.At
			}
		}
	}
	out := make([]string, 0, len(last))
	for who := range last {
		out = append(out, who)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := last[out[i]], last[out[j]]; !a.Equal(b) {
			return a.After(b)
		}
		return out[i] < out[j]
	})
	return out[:min(len(out), stallMaxReviewers)]
}

// buildStallBodiesGraphQL builds one aliased block per stalled PR. A thread's opening
// comment comes from comments(first:1), so it is read even on a thread longer than the
// first pass's newest 10. Each reviewer's newest review is its own reviews(author:,
// last:1) (aliased rv0, rv1, …): reading the newest reviews of all authors would carry
// CodeRabbit's long review bodies.
func buildStallBodiesGraphQL(owner, name string, prs []StallPR) string {
	var sb strings.Builder
	sb.WriteString("query{")
	for _, pr := range prs {
		var rv strings.Builder
		for i, who := range stallReviewers(pr) {
			fmt.Fprintf(&rv, `rv%d: reviews(author:%q,last:1){nodes{id author{login __typename} state submittedAt body}} `, i, who)
		}
		sb.WriteString(fmt.Sprintf(
			`sb%d: repository(owner:%q,name:%q){pullRequest(number:%d){number `+
				`reviewThreads(first:100){nodes{id comments(first:1){nodes{author{login __typename} body}}}} `+
				`latestOpinionatedReviews(first:100){nodes{id author{login __typename} body}} `+
				`comments(last:100){nodes{author{login __typename} createdAt lastEditedAt body}} %s}} `,
			pr.Number, owner, name, pr.Number, rv.String()))
	}
	sb.WriteString("}")
	return sb.String()
}

type ghStallBodiesPR struct {
	Number        int `json:"number"`
	ReviewThreads struct {
		Nodes []struct {
			ID       string `json:"id"`
			Comments struct {
				Nodes []struct {
					Author ghAuthor `json:"author"`
					Body   string   `json:"body"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	LatestOpinionatedReviews struct {
		Nodes []struct {
			ID     string   `json:"id"`
			Author ghAuthor `json:"author"`
			Body   string   `json:"body"`
		} `json:"nodes"`
	} `json:"latestOpinionatedReviews"`
	Comments struct {
		Nodes []struct {
			Author       ghAuthor `json:"author"`
			CreatedAt    string   `json:"createdAt"`
			LastEditedAt string   `json:"lastEditedAt"`
			Body         string   `json:"body"`
		} `json:"nodes"`
	} `json:"comments"`
}

// ghStallReviews is one rv alias: a reviewer's newest review.
type ghStallReviews struct {
	Nodes []struct {
		ID          string   `json:"id"`
		Author      ghAuthor `json:"author"`
		State       string   `json:"state"`
		SubmittedAt string   `json:"submittedAt"`
		Body        string   `json:"body"`
	} `json:"nodes"`
}

// parseStallBodies reads a second-pass response, keyed by PR number. A null
// pullRequest is omitted (FetchStallBodies fails on a missing PR).
func parseStallBodies(raw []byte) (map[int]StallBodies, error) {
	var resp struct {
		Data map[string]struct {
			PullRequest json.RawMessage `json:"pullRequest"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := map[int]StallBodies{}
	for alias, node := range resp.Data {
		if !strings.HasPrefix(alias, "sb") || len(node.PullRequest) == 0 || string(node.PullRequest) == "null" {
			continue
		}
		var pr ghStallBodiesPR
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(node.PullRequest, &pr); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(node.PullRequest, &fields); err != nil {
			return nil, err
		}
		b := StallBodies{Threads: map[string]StallThreadReport{}, Reports: map[string]string{}}
		for _, t := range pr.ReviewThreads.Nodes {
			if len(t.Comments.Nodes) == 0 {
				continue
			}
			first := t.Comments.Nodes[0]
			if !stallScript(stallLogin(first.Author)) {
				continue
			}
			r := StallThreadReport{Report: stallReportKind(first.Body)}
			if r.Report == StallDangerCodeowners {
				r.Owner = stallCodeOwner(first.Body)
			}
			b.Threads[t.ID] = r
		}
		for _, o := range pr.LatestOpinionatedReviews.Nodes {
			if stallScript(stallLogin(o.Author)) {
				b.Reports[o.ID] = stallReportKind(o.Body)
			}
		}
		for _, c := range pr.Comments.Nodes {
			who := stallLogin(c.Author)
			marks, mentions := stallCommentFacts(who, c.Body)
			b.Comments = append(b.Comments, StallEvent{Author: who, At: parseStallTime(c.CreatedAt),
				Edited: parseStallTime(c.LastEditedAt), Marks: marks, Mentions: mentions})
		}
		for k, v := range fields {
			if !strings.HasPrefix(k, "rv") {
				continue
			}
			var rs ghStallReviews
			if err := json.Unmarshal(v, &rs); err != nil {
				return nil, err
			}
			for _, r := range rs.Nodes {
				who := stallLogin(r.Author)
				if r.Author.Typename == "Bot" || stallAutomated(who) {
					continue // bots' review bodies (CodeRabbit's summaries) are no blockers
				}
				if kind := stallReviewNoteKind(r.State, r.Body); kind != "" {
					b.ReviewNotes = append(b.ReviewNotes, StallReviewNote{ID: r.ID, Author: who, At: parseStallTime(r.SubmittedAt), Kind: kind})
				}
			}
		}
		sort.Slice(b.ReviewNotes, func(i, j int) bool {
			if x, y := b.ReviewNotes[i], b.ReviewNotes[j]; !x.At.Equal(y.At) {
				return x.At.Before(y.At)
			}
			return b.ReviewNotes[i].ID < b.ReviewNotes[j].ID
		})
		out[pr.Number] = b
	}
	return out, nil
}

var (
	stallFenceRe    = regexp.MustCompile("(?s)```.*?(```|$)")
	stallInlineRe   = regexp.MustCompile("`[^`\n]*`")
	stallHTMLNoteRe = regexp.MustCompile(`(?s)<!--.*?(-->|$)`)
	stallQuoteRe    = regexp.MustCompile(`(?m)^\s*>.*$`)
	stallURLRe      = regexp.MustCompile(`https?://\S+`)
	stallNonBlockRe = regexp.MustCompile(`(?i)\bnon-?blocking\b|\bnot blocking\b`)
	stallAskRe      = regexp.MustCompile(`\?(?:[\s)"'\]]|$)`)
	stallRequestRe  = regexp.MustCompile(`(?i)\b(please|could you|can you|would you|needs? to|must|holding off|blocking)\b`)
)

// stallReviewNoteKind is what a person's review body asks of the author: a question
// (a "?" ending a sentence), a request (please, could you, needs to, must, holding
// off, blocking), or "" for none (an empty body, praise, a summary). Quotes, code, URLs
// and HTML comments are left out, and a body that calls itself non-blocking asks
// nothing. A change request's body is left to its own blocker (human-review), and a
// dismissed review asks nothing. Only the first stallMaxReviewBody bytes are read.
func stallReviewNoteKind(state, body string) string {
	if state != "COMMENTED" && state != "APPROVED" {
		return ""
	}
	if len(body) > stallMaxReviewBody {
		body = body[:stallMaxReviewBody]
	}
	for _, re := range []*regexp.Regexp{stallFenceRe, stallHTMLNoteRe, stallInlineRe, stallQuoteRe, stallURLRe} {
		body = re.ReplaceAllString(body, " ")
	}
	switch {
	case stallNonBlockRe.MatchString(body):
		return ""
	case stallAskRe.MatchString(body):
		return stallNoteQuestion
	case stallRequestRe.MatchString(body):
		return stallNoteRequest
	}
	return ""
}

// FetchStallBodies is the second pass's GraphQL read: the bodies of the stalled PRs
// prs, in batches of stallBodiesBatch, one query at a time (few PRs stall at once).
// Any failed query, or a PR it returned nothing for, fails the whole read.
func (a *App) FetchStallBodies(prs []StallPR) (map[int]StallBodies, error) {
	owner, name := splitRepo(a.Repo)
	out := map[int]StallBodies{}
	for i := 0; i < len(prs); i += stallBodiesBatch {
		chunk := prs[i:min(i+stallBodiesBatch, len(prs))]
		nums := make([]int, len(chunk))
		for j, pr := range chunk {
			nums[j] = pr.Number
		}
		raw, se, err := a.runGh("api", "graphql", "-f", "query="+buildStallBodiesGraphQL(owner, name, chunk))
		if err != nil {
			return nil, fmt.Errorf("stall bodies for %v: %v: %s", nums, err, strings.TrimSpace(se))
		}
		got, err := parseStallBodies(raw)
		if err != nil {
			return nil, fmt.Errorf("stall bodies for %v: %v", nums, err)
		}
		for _, n := range nums {
			b, ok := got[n]
			if !ok {
				return nil, fmt.Errorf("stall bodies: no data for PR #%s", strconv.Itoa(n))
			}
			out[n] = b
		}
	}
	return out, nil
}

// ghBranchRule is one rule of `GET repos/{repo}/rules/branches/{branch}`.
type ghBranchRule struct {
	Type       string `json:"type"`
	Parameters *struct {
		RequiredApprovingReviewCount int `json:"required_approving_review_count"`
		RequiredReviewers            []struct {
			FilePatterns []string `json:"file_patterns"`
			Reviewer     struct {
				ID   int64  `json:"id"`
				Type string `json:"type"`
			} `json:"reviewer"`
		} `json:"required_reviewers"`
	} `json:"parameters"`
}

// stallTeamSlugs caches team ids' "org/slug" for the life of the process: a team's slug
// doesn't change, so each is read once.
var stallTeamSlugs = struct {
	sync.Mutex
	m map[int64]string
}{m: map[int64]string{}}

// FetchStallRules is the second pass's ruleset read: one REST call for branch's rules,
// and one per required reviewer team not yet cached, for its slug.
func (a *App) FetchStallRules(branch string) (StallRules, error) {
	raw, se, err := a.runGh("api", "repos/"+a.Repo+"/rules/branches/"+branch)
	if err != nil {
		return StallRules{}, fmt.Errorf("rules for %s: %v: %s", branch, err, strings.TrimSpace(se))
	}
	var rules []ghBranchRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return StallRules{}, fmt.Errorf("rules for %s: %v", branch, err)
	}
	var out StallRules
	for _, r := range rules {
		if r.Type != "pull_request" || r.Parameters == nil {
			continue
		}
		out.Approvals = max(out.Approvals, r.Parameters.RequiredApprovingReviewCount)
		for _, rv := range r.Parameters.RequiredReviewers {
			if rv.Reviewer.Type != "Team" {
				continue
			}
			slug, err := a.stallTeamSlug(rv.Reviewer.ID)
			if err != nil {
				return StallRules{}, err
			}
			out.Teams = append(out.Teams, StallRequiredTeam{Slug: slug, Patterns: rv.FilePatterns})
		}
	}
	return out, nil
}

func (a *App) stallTeamSlug(id int64) (string, error) {
	stallTeamSlugs.Lock()
	defer stallTeamSlugs.Unlock()
	if s, ok := stallTeamSlugs.m[id]; ok {
		return s, nil
	}
	raw, se, err := a.runGh("api", "teams/"+strconv.FormatInt(id, 10))
	if err != nil {
		return "", fmt.Errorf("team %d: %v: %s", id, err, strings.TrimSpace(se))
	}
	var t struct {
		Slug         string `json:"slug"`
		Organization struct {
			Login string `json:"login"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(raw, &t); err != nil || t.Slug == "" {
		return "", fmt.Errorf("team %d: no slug (%v)", id, err)
	}
	s := t.Slug
	if t.Organization.Login != "" {
		s = t.Organization.Login + "/" + t.Slug
	}
	stallTeamSlugs.m[id] = s
	return s, nil
}

// stallGlobRe turns a ruleset file pattern into a regexp: "**" crosses folders, "*" and
// "?" don't. It is GitHub's fnmatch subset the rulesets use, not all of it (no braces
// or character classes).
func stallGlobRe(p string) *regexp.Regexp {
	var sb strings.Builder
	sb.WriteString("^")
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			sb.WriteString(".*")
			i++
		case c == '*':
			sb.WriteString("[^/]*")
		case c == '?':
			sb.WriteString("[^/]")
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	sb.WriteString("$")
	return regexp.MustCompile(sb.String())
}

// stallTouches reports whether any of files matches any of patterns.
func stallTouches(files, patterns []string) bool {
	for _, p := range patterns {
		re := stallGlobRe(p)
		for _, f := range files {
			if re.MatchString(f) {
				return true
			}
		}
	}
	return false
}

// StallCodeRabbitReread is how long a stalled PR's second read may be reused while
// CodeRabbit's summary can change a blocker: CodeRabbit edits it in place (paused,
// approval withheld), and an edit is no activity, so nothing else says to read again.
const StallCodeRabbitReread = 15 * time.Minute

// stallCodeRabbitEditable reports whether an in-place edit of CodeRabbit's summary can
// change pr's blockers: only its marks there decide them, and only while its change
// request stands (stallCodeRabbitBlocker).
func stallCodeRabbitEditable(pr StallPR) bool {
	for who, r := range stallVerdicts(pr) {
		if stallCodeRabbit(who) && r.State == "CHANGES_REQUESTED" {
			return true
		}
	}
	return false
}

// stallBodiesReusable reports whether the previous gather's second read of a stalled PR
// (prev, from stalled.json) still holds at now, so it isn't read again: it was stalled
// then with blockers on the same head and the same stall clock (no commit, comment,
// review or thread reply since), and, when CodeRabbit's summary can change a blocker,
// that read is younger than StallCodeRabbitReread.
func stallBodiesReusable(pr StallPR, v StallVerdict, prev StalledRecord, now time.Time) bool {
	p := prev.Verdict
	switch {
	case prev.Bodies == nil || !p.Stalled || len(p.Blockers) == 0:
		return false
	case p.HeadOID == "" || p.HeadOID != v.HeadOID || !p.Since.Equal(v.Since):
		return false
	case stallCodeRabbitEditable(pr) && now.Sub(prev.BodiesRead) >= StallCodeRabbitReread:
		return false
	}
	return true
}

// addStallBlockers gives every stalled entry its blockers: it reads the default
// branch's rules (rules) every time, and the bodies (bodies) of the stalled PRs whose
// previous read (prev, by PR number) doesn't still hold at now. It reads nothing when
// nothing is stalled. Each stalled entry's PR keeps the read it used (Bodies,
// BodiesRead) for the next gather. If a read fails the verdicts stand without blockers, and the error
// is returned.
func addStallBlockers(entries []StallEntry, prev map[int]StalledRecord, now time.Time,
	bodies func([]StallPR) (map[int]StallBodies, error), rules func(string) (StallRules, error)) error {
	var stalled, read []StallPR
	branch := ""
	for _, e := range entries {
		if e.Verdict.Stalled {
			stalled = append(stalled, e.PR)
			if !stallBodiesReusable(e.PR, e.Verdict, prev[e.PR.Number], now) {
				read = append(read, e.PR)
			}
			if branch == "" {
				branch = e.PR.DefaultBranch
			}
		}
	}
	if len(stalled) == 0 {
		return nil
	}
	var rs StallRules
	if branch != "" {
		var err error
		if rs, err = rules(branch); err != nil {
			return err
		}
	}
	bs := map[int]StallBodies{}
	if len(read) > 0 {
		var err error
		if bs, err = bodies(read); err != nil {
			return err
		}
	}
	for _, pr := range read {
		if _, ok := bs[pr.Number]; !ok {
			return fmt.Errorf("stall bodies: no data for PR #%d", pr.Number)
		}
	}
	for i, e := range entries {
		if !e.Verdict.Stalled {
			continue
		}
		b, ok := bs[e.PR.Number]
		at := now
		if !ok {
			p := prev[e.PR.Number]
			b, at = *p.Bodies, p.BodiesRead
		}
		entries[i].PR = b.apply(e.PR)
		entries[i].PR.Bodies, entries[i].PR.BodiesRead = &b, at
		entries[i].Verdict.Blockers = stallBlockers(entries[i].PR, e.Verdict, rs)
	}
	return nil
}
