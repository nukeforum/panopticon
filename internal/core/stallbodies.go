package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// The stall blockers' second pass. Stall detection reads no comment or review body, so
// the batched SELF query that runs every gather fetches none. Only when a PR is judged
// stalled are the stalled PRs read again, here: the bodies the blockers need (each
// review thread's opening comment, the latest opinions, the newest 100 PR comments) and
// the default branch's ruleset (how many approvals, which teams must review which
// paths). The bodies are read down to what stallblockers.go uses and not kept.

// StallBodies is what the second pass read about one stalled PR.
type StallBodies struct {
	// Threads are the Danger reports that open review threads, by thread id: only
	// threads a script reporter opened.
	Threads map[string]StallThreadReport
	// Reports are the Danger kinds of the script reporters' opinions, by review id.
	Reports map[string]string
	// Comments are the newest top-level comments, oldest first, with their edit times,
	// CodeRabbit marks and mentions.
	Comments []StallEvent
}

// StallThreadReport is the Danger report a thread opens with, and the code owner a
// CODEOWNERS report names.
type StallThreadReport struct {
	Report, Owner string
}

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
	return pr
}

// stallBodiesBatch is how many stalled PRs one second-pass query reads: selfBatchSize,
// as for the first pass.
const stallBodiesBatch = selfBatchSize

// buildStallBodiesGraphQL builds one aliased block per stalled PR. A thread's opening
// comment comes from comments(first:1), so it is read even on a thread longer than the
// first pass's newest 10.
func buildStallBodiesGraphQL(owner, name string, numbers []int) string {
	var sb strings.Builder
	sb.WriteString("query{")
	for _, n := range numbers {
		sb.WriteString(fmt.Sprintf(
			`sb%d: repository(owner:%q,name:%q){pullRequest(number:%d){number `+
				`reviewThreads(first:100){nodes{id comments(first:1){nodes{author{login __typename} body}}}} `+
				`latestOpinionatedReviews(first:100){nodes{id author{login __typename} body}} `+
				`comments(last:100){nodes{author{login __typename} createdAt lastEditedAt body}}}} `,
			n, owner, name, n))
	}
	sb.WriteString("}")
	return sb.String()
}

type ghStallBodiesResp struct {
	Data map[string]struct {
		PullRequest *struct {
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
		} `json:"pullRequest"`
	} `json:"data"`
}

// parseStallBodies reads a second-pass response, keyed by PR number. A null
// pullRequest is omitted (FetchStallBodies fails on a missing PR).
func parseStallBodies(raw []byte) (map[int]StallBodies, error) {
	var resp ghStallBodiesResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := map[int]StallBodies{}
	for alias, node := range resp.Data {
		if !strings.HasPrefix(alias, "sb") || node.PullRequest == nil {
			continue
		}
		pr := node.PullRequest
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
		out[pr.Number] = b
	}
	return out, nil
}

// FetchStallBodies is the second pass's GraphQL read: the bodies of the stalled PRs
// numbers, in batches of stallBodiesBatch, one query at a time (few PRs stall at once).
// Any failed query, or a PR it returned nothing for, fails the whole read.
func (a *App) FetchStallBodies(numbers []int) (map[int]StallBodies, error) {
	owner, name := splitRepo(a.Repo)
	out := map[int]StallBodies{}
	for i := 0; i < len(numbers); i += stallBodiesBatch {
		chunk := numbers[i:min(i+stallBodiesBatch, len(numbers))]
		raw, se, err := a.runGh("api", "graphql", "-f", "query="+buildStallBodiesGraphQL(owner, name, chunk))
		if err != nil {
			return nil, fmt.Errorf("stall bodies for %v: %v: %s", chunk, err, strings.TrimSpace(se))
		}
		got, err := parseStallBodies(raw)
		if err != nil {
			return nil, fmt.Errorf("stall bodies for %v: %v", chunk, err)
		}
		for _, n := range chunk {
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

// addStallBlockers gives every stalled entry its blockers: it reads the default
// branch's rules (rules) and the stalled PRs' bodies (bodies) first. It reads nothing
// when nothing is stalled. If a read fails the verdicts stand without blockers, and the
// error is returned.
func addStallBlockers(entries []StallEntry, bodies func([]int) (map[int]StallBodies, error), rules func(string) (StallRules, error)) error {
	var stalled []int
	branch := ""
	for _, e := range entries {
		if e.Verdict.Stalled {
			stalled = append(stalled, e.PR.Number)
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
	bs, err := bodies(stalled)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := bs[e.PR.Number]; e.Verdict.Stalled && !ok {
			return fmt.Errorf("stall bodies: no data for PR #%d", e.PR.Number)
		}
	}
	for i, e := range entries {
		if e.Verdict.Stalled {
			entries[i].PR = bs[e.PR.Number].apply(e.PR)
			entries[i].Verdict.Blockers = stallBlockers(entries[i].PR, e.Verdict, rs)
		}
	}
	return nil
}
