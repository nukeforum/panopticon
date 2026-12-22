package core

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Stall detection: which of your open PRs are green, approved and quiet but still not
// merging, and why. It is a port of agentbus's prstall (prstall/stall.go), which it
// replaces; prstall's tests are ported in stall_test.go. A PR is stalled when its head's
// checks are all green, at least one person's approval stands, GitHub still won't merge
// it (BLOCKED or BEHIND), and nothing has happened for at least the stall threshold.
//
// Pipeline issues never make a PR stalled (the user's rule): red CI, a merge conflict
// (DIRTY) and the merge queue are panopticon's own business (its ci and rebase jobs and
// auto-queue), so a PR with one is skipped, and a ticket for it closes.

// DefaultStallThreshold is how long a green, approved, unmergeable PR must be quiet to
// count as stalled: prstall's --stall default.
const DefaultStallThreshold = time.Hour

// StallReviewBots are the review bots whose reviews have to be re-triggered by hand.
// GraphQL reports app logins without the "[bot]" suffix; both forms are listed so either
// spelling matches.
var StallReviewBots = []string{"coderabbitai", "coderabbitai[bot]", "claude", "claude[bot]"}

// StallScriptReporters are the accounts that post a script's report as a review
// (Danger). Their change requests are a script's verdict, not a person's: fix what the
// report flags and re-run it, or dismiss the review.
var StallScriptReporters = []string{"life360-danger-bot_life360"}

func stallReviewBot(login string) bool { return containsStr(StallReviewBots, login) }

func stallScript(login string) bool { return containsStr(StallScriptReporters, login) }

// stallAutomated reports whether login is a review bot or a script reporter.
func stallAutomated(login string) bool { return stallReviewBot(login) || stallScript(login) }

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Stall reason codes, in the order they are listed. They are also the ticket labels.
const (
	StallAddressed        = "addressed-unresolved" // the author answered a person's threads nobody resolved
	StallAddressedBot     = "addressed-bot"        // the author answered a bot's or script's threads nobody resolved
	StallAwaitingReply    = "awaiting-reply"       // a person's unresolved threads wait on the author's reply
	StallAwaitingReplyBot = "awaiting-reply-bot"   // a bot's or script's unresolved threads wait on the author's reply
	StallOwnThread        = "own-thread"           // the author's unresolved threads nobody else commented on
	StallChangesRequested = "changes-requested"    // a human's latest review still requests changes
	StallScript           = "script-report"        // a script reporter's latest review still requests changes
	StallNeedsReview      = "needs-review"         // no approving review on the head
	StallAgentic          = "agentic-reviewer"     // a review bot hasn't (re)reviewed the head
	StallBehind           = "behind-base"          // GitHub: the base moved on and the branch must be updated (BEHIND)
	StallStacked          = "stacked"              // its base isn't the default branch: it waits on the PR under it
	StallQuiet            = "quiet"                // none of the above: blocked by branch protection with no visible cause
)

// stallAutomatedReasons are the holds only scripts and review bots cause, so an agent
// can clear them without waiting on a person.
var stallAutomatedReasons = map[string]bool{StallAddressedBot: true, StallAwaitingReplyBot: true, StallScript: true, StallAgentic: true}

// StallInput is what the SELF gather adds to a PRFact for stall detection (PRFact.Stall):
// the parts of the PR that the rest of panopticon does not keep.
type StallInput struct {
	Author         string        `json:"author"`
	DefaultBranch  string        `json:"defaultBranch,omitempty"` // the repository's; Base differs when stacked
	CommittedAt    time.Time     `json:"committedAt"`             // the head commit's committedDate
	Rollup         string        `json:"rollup,omitempty"`        // the head's statusCheckRollup state; "" if none
	Checks         []StallCheck  `json:"checks,omitempty"`
	ChecksComplete bool          `json:"checksComplete"` // false if the head has more checks than were fetched
	Reviews        []StallReview `json:"reviews,omitempty"`
	Opinions       []StallReview `json:"opinions,omitempty"`
	Threads        []StallThread `json:"threads,omitempty"`
	Comments       []StallEvent  `json:"comments,omitempty"`
	// Files are the paths the PR changes (its diff against the base), for moot threads;
	// FilesComplete is false when it changes more than were fetched.
	Files         []string `json:"files,omitempty"`
	FilesComplete bool     `json:"filesComplete,omitempty"`
	// Requested are the reviewers asked and not yet heard from: logins and teams
	// ("org/slug").
	Requested []string `json:"requested,omitempty"`
}

// StallPR is everything AssessStall reads about one PR.
type StallPR struct {
	Number         int
	Title, URL     string
	Author         string
	Draft          bool
	HeadOID        string
	ReviewDecision string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED or ""
	MergeState     string // mergeStateStatus: CLEAN, BLOCKED, BEHIND, DIRTY, UNKNOWN, …
	InMergeQueue   bool
	Base           string // the branch it merges into
	DefaultBranch  string
	CommittedAt    time.Time
	Rollup         string
	Checks         []StallCheck
	ChecksComplete bool
	// Reviews are the newest submitted reviews, oldest first: enough for activity and
	// each review bot's latest review, but on a long-lived PR a reviewer's standing
	// verdict can be older than all of them.
	Reviews []StallReview
	// Opinions are GitHub's latestOpinionatedReviews: each reviewer's newest review that
	// approves or requests changes, however old. stallVerdicts reads them alongside
	// Reviews so an old verdict still counts.
	Opinions []StallReview
	Threads  []StallThread
	Comments []StallEvent
	// Files, FilesComplete and Requested are StallInput's (for the blockers).
	Files         []string
	FilesComplete bool
	Requested     []string
	// ReviewNotes are people's review-level bodies that ask or request something, from
	// the second pass only (stallbodies.go); nil before it ran.
	ReviewNotes []StallReviewNote
	// Bodies is what the second pass read of a stalled PR, and BodiesRead when it read
	// it (addStallBlockers): kept in stalled.json so the next gather can reuse it. nil
	// unless the blockers were read.
	Bodies     *StallBodies
	BodiesRead time.Time
	// BasePR is the open PR whose branch this one is stacked on, 0 if none is known.
	BasePR int
	// Prev is the previous gather's verdict on this PR (stalled.json), or the zero
	// verdict when it has none. AssessStall reads only its HeadOID and CIDone: while the
	// head is unchanged and CI has stayed green, CI went green when Prev says it did, so
	// a check that re-completes on the same head (a scanner re-running when the base
	// moves) doesn't restart the stall clock.
	Prev StallVerdict
}

// StallCheck is one CheckRun or StatusContext on the head commit.
type StallCheck struct {
	Name   string    `json:"name"`
	Status string    `json:"status,omitempty"` // CheckRun status (COMPLETED, …); "" for a StatusContext
	Result string    `json:"result"`           // CheckRun conclusion or StatusContext state
	Done   time.Time `json:"done"`             // CheckRun completedAt or StatusContext createdAt
}

// StallReview is one submitted review.
type StallReview struct {
	Author    string    `json:"author"`
	State     string    `json:"state"`
	CommitOID string    `json:"commit,omitempty"`
	At        time.Time `json:"at"`
	// ID and Report are read only for Opinions: the review's node id, and (from the
	// second pass, stallbodies.go) for a script reporter's the StallDangerRules kind its
	// body matches ("" if none).
	ID     string `json:"id,omitempty"`
	Report string `json:"report,omitempty"`
}

// StallThread is a review thread. Opener wrote its first comment; Last* describe its
// newest. Replied is whether anyone besides the opener wrote one of the comments
// fetched (the newest 10): a longer thread's middle goes unseen. Voices are everyone who
// wrote one of them.
type StallThread struct {
	Resolved   bool      `json:"resolved,omitempty"`
	Opener     string    `json:"opener,omitempty"`
	LastAuthor string    `json:"lastAuthor,omitempty"`
	LastAt     time.Time `json:"lastAt"`
	Replied    bool      `json:"replied,omitempty"`
	ID         string    `json:"id,omitempty"`   // node id
	Path       string    `json:"path,omitempty"` // the file it's on
	Voices     []string  `json:"voices,omitempty"`
	// Report is the StallDangerRules kind of a script reporter's opening comment, and
	// Owner the code owner a CODEOWNERS report names: both from the second pass.
	Report string `json:"report,omitempty"`
	Owner  string `json:"owner,omitempty"`
	// DeviceCheck is true when the last comment, a review bot's on a thread it still
	// disputes, asks for verification on a real device (stallDeviceCheck): from the
	// second pass.
	DeviceCheck bool `json:"deviceCheck,omitempty"`
}

// StallEvent is a top-level PR comment. Edited, Marks and Mentions come only from the
// second pass (stallbodies.go): when it was last edited, and what the blockers read from
// its body (stallCommentFacts).
type StallEvent struct {
	Author   string    `json:"author"`
	At       time.Time `json:"at"`
	Edited   time.Time `json:"edited,omitzero"`
	Marks    []string  `json:"marks,omitempty"`
	Mentions []string  `json:"mentions,omitempty"`
}

// StallReason is one way a PR may be held.
type StallReason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// StallVerdict is what AssessStall concludes about one PR.
type StallVerdict struct {
	Stalled bool   `json:"stalled"`
	Skip    string `json:"skip,omitempty"` // why it isn't stalled, when it isn't
	// Unknown is true when GitHub hasn't worked out the merge state yet (it recomputes
	// after the base moves): no verdict, so a ticket is left as it is.
	Unknown bool   `json:"unknown,omitempty"`
	HeadOID string `json:"head,omitempty"` // the head commit judged
	// CIDone is when the head's CI went green: its last check's finish, or the earlier
	// CIDone of the previous verdict on the same head when that one was green too (see
	// StallPR.Prev). It is zero unless every check is green.
	CIDone  time.Time     `json:"ciDone"`
	Since   time.Time     `json:"since"` // the later of CIDone and the last activity: the stall clock's start
	Idle    time.Duration `json:"idle"`
	Reasons []StallReason `json:"reasons,omitempty"`
	// Automated is true when every reason is one only scripts and review bots cause:
	// nothing waits on a person.
	Automated bool `json:"automated,omitempty"`
	// Blockers are what holds a stalled PR, who must act and whether an agent can
	// (stallblockers.go). ProcessStalls adds them after AssessStall, from a second read
	// of the stalled PRs' comment bodies; they are empty when that read failed, and in
	// verdicts written before they existed.
	Blockers []StallBlocker `json:"blockers,omitempty"`
}

// stallOK are the CheckRun conclusions that count as green.
var stallOK = map[string]bool{"SUCCESS": true, "NEUTRAL": true, "SKIPPED": true}

// stallUnmergeable are the mergeStateStatus values for a PR GitHub won't merge for a
// reason other than its checks or a conflict: branch protection (missing reviews,
// unresolved conversations) or a base that moved on.
var stallUnmergeable = map[string]bool{"BLOCKED": true, "BEHIND": true}

// StallPRFor builds the stall view of a SELF fact, or false when the gather carried no
// stall data for it (an OTHERS PR, or a collect-cmd fact without "stall").
func StallPRFor(f PRFact) (StallPR, bool) {
	if !f.AuthoredByMe || f.Stall == nil {
		return StallPR{}, false
	}
	s := f.Stall
	return StallPR{Number: f.Number, Title: f.Title, URL: f.URL, Author: s.Author, Draft: f.IsDraft,
		HeadOID: f.HeadOid, ReviewDecision: f.RD, MergeState: f.MS, InMergeQueue: f.InMergeQueue,
		Base: f.Base, DefaultBranch: s.DefaultBranch, CommittedAt: s.CommittedAt, Rollup: s.Rollup,
		Checks: s.Checks, ChecksComplete: s.ChecksComplete, Reviews: s.Reviews, Opinions: s.Opinions,
		Threads: s.Threads, Comments: s.Comments, Files: s.Files, FilesComplete: s.FilesComplete, Requested: s.Requested}, true
}

// AssessStall decides whether pr is stalled at now, given the stall threshold.
func AssessStall(pr StallPR, now time.Time, stall time.Duration) StallVerdict {
	v := StallVerdict{HeadOID: pr.HeadOID}
	switch {
	case pr.Draft:
		v.Skip = "draft"
		return v
	case pr.MergeState == "DIRTY":
		// A conflict is a pipeline issue, like red CI: panopticon's rebase job handles it.
		v.Skip = "merge conflict (panopticon's rebase job handles it)"
		return v
	case pr.InMergeQueue:
		// The merge queue is a pipeline issue too (the user's rule): panopticon's
		// auto-queue put it there, and the queue lands or ejects it.
		v.Skip = "in the merge queue"
		return v
	case pr.Rollup != "SUCCESS":
		v.Skip = "CI not green (" + stallOrNone(pr.Rollup) + ")"
		return v
	case !pr.ChecksComplete:
		v.Skip = "too many checks to judge"
		return v
	}
	var ciDone time.Time
	for _, c := range pr.Checks {
		green := c.Result == "SUCCESS"
		if c.Status != "" { // a CheckRun
			green = c.Status == "COMPLETED" && stallOK[c.Result]
		}
		if !green {
			v.Skip = fmt.Sprintf("CI not green (%s: %s)", c.Name, stallOrNone(c.Status+" "+c.Result))
			return v
		}
		if c.Done.After(ciDone) {
			ciDone = c.Done
		}
	}
	if ciDone.IsZero() {
		v.Skip = "no finished checks"
		return v
	}
	v.CIDone = ciDone
	// The previous verdict's CIDone is set only when its CI was all green, so on the same
	// head CI has been green since then: a re-completed check isn't a change. A new head,
	// or red or pending CI in between, starts a fresh clock.
	if p := pr.Prev; pr.HeadOID != "" && p.HeadOID == pr.HeadOID && !p.CIDone.IsZero() && p.CIDone.Before(v.CIDone) {
		v.CIDone = p.CIDone
	}
	if len(stallApprovers(pr)) == 0 {
		v.Skip = "no standing approval"
		return v
	}
	if !stallUnmergeable[pr.MergeState] {
		v.Skip = "GitHub can merge it (" + stallOrNone(pr.MergeState) + ")"
		if pr.MergeState == "" || pr.MergeState == "UNKNOWN" {
			v.Skip = "merge state unknown (" + stallOrNone(pr.MergeState) + ")"
			v.Unknown = true
		}
		return v
	}
	v.Since = v.CIDone
	for _, t := range stallActivity(pr) {
		if t.After(v.Since) {
			v.Since = t
		}
	}
	v.Idle = now.Sub(v.Since)
	if v.Idle < stall {
		v.Skip = fmt.Sprintf("active %s ago (< %s)", StallRound(v.Idle), StallRound(stall))
		return v
	}
	v.Stalled = true
	v.Reasons = stallReasons(pr)
	v.Automated = true
	for _, r := range v.Reasons {
		if !stallAutomatedReasons[r.Code] {
			v.Automated = false
		}
	}
	return v
}

// stallVerdicts returns each reviewer's newest review that isn't a plain comment, which
// (as on GitHub) is what still stands: commenting after requesting changes doesn't lift
// it, and a later change request supersedes the same reviewer's approval. The author's
// own reviews don't count. It reads Opinions as well as Reviews, so a verdict older than
// the newest reviews fetched (a Danger change request on a busy PR) still stands.
func stallVerdicts(pr StallPR) map[string]StallReview {
	out := map[string]StallReview{}
	for _, rs := range [][]StallReview{pr.Opinions, pr.Reviews} {
		for _, r := range rs {
			if r.Author == pr.Author || r.State == "COMMENTED" {
				continue
			}
			if had, ok := out[r.Author]; !ok || !r.At.Before(had.At) {
				out[r.Author] = r
			}
		}
	}
	return out
}

// stallApprovers are the people (not review bots or scripts) whose approval still
// stands, on any commit.
func stallApprovers(pr StallPR) []string {
	var out []string
	for who, r := range stallVerdicts(pr) {
		if r.State == "APPROVED" && !stallAutomated(who) {
			out = append(out, who)
		}
	}
	sort.Strings(out)
	return out
}

func stallActivity(pr StallPR) []time.Time {
	ts := []time.Time{pr.CommittedAt}
	for _, c := range pr.Comments {
		ts = append(ts, c.At)
	}
	for _, r := range pr.Reviews {
		ts = append(ts, r.At)
	}
	for _, t := range pr.Threads {
		ts = append(ts, t.LastAt)
	}
	return ts
}

func stallReasons(pr StallPR) []StallReason {
	var out []StallReason
	// An unresolved thread waits on a reviewer when the author spoke last (answered) and
	// on the author otherwise (awaiting). Either way it is a bot's when a review bot or
	// script opened it; on a thread the author opened, whoever spoke last is the other
	// side. A thread only the author commented on has no other side: it waits on the
	// author to fix or resolve it.
	addressed, addressedBot, awaiting, awaitingBot, own := 0, 0, 0, 0, 0
	for _, t := range pr.Threads {
		if t.Resolved {
			continue
		}
		switch stallThreadCode(pr, t) {
		case StallOwnThread:
			own++
		case StallAddressedBot:
			addressedBot++
		case StallAddressed:
			addressed++
		case StallAwaitingReplyBot:
			awaitingBot++
		default:
			awaiting++
		}
	}
	if addressed > 0 {
		out = append(out, StallReason{StallAddressed, fmt.Sprintf("%d review thread%s you answered but nobody resolved", addressed, stallPlural(addressed))})
	}
	if addressedBot > 0 {
		out = append(out, StallReason{StallAddressedBot, fmt.Sprintf("%d review-bot or script thread%s you answered but nobody resolved", addressedBot, stallPlural(addressedBot))})
	}
	if awaiting > 0 {
		out = append(out, StallReason{StallAwaitingReply, fmt.Sprintf("%d review thread%s waiting on your reply", awaiting, stallPlural(awaiting))})
	}
	if awaitingBot > 0 {
		out = append(out, StallReason{StallAwaitingReplyBot, fmt.Sprintf("%d review-bot or script thread%s waiting on your reply (fix or answer, then resolve)", awaitingBot, stallPlural(awaitingBot))})
	}
	if own > 0 {
		out = append(out, StallReason{StallOwnThread, fmt.Sprintf("%d of your own review threads still open with no other comments: fix or resolve", own)})
	}

	if pr.MergeState == "BEHIND" {
		out = append(out, StallReason{StallBehind, "behind " + stallOrNone(pr.Base) + ", which requires branches to be up to date: update the branch"})
	}
	if pr.DefaultBranch != "" && pr.Base != "" && pr.Base != pr.DefaultBranch {
		out = append(out, StallReason{StallStacked, "stacked on " + pr.Base + ", not " + pr.DefaultBranch + ": it lands after the PR under it"})
	}

	// Reviews arrive oldest first. latest is each reviewer's newest review; verdict is
	// what still stands (see stallVerdicts).
	latest, verdict := stallLatest(pr), stallVerdicts(pr)
	var asking, scripts []string
	for who, r := range verdict {
		switch {
		case r.State != "CHANGES_REQUESTED" || stallReviewBot(who):
		case stallScript(who):
			scripts = append(scripts, who)
		default:
			asking = append(asking, who)
		}
	}
	if len(asking) > 0 {
		sort.Strings(asking)
		out = append(out, StallReason{StallChangesRequested, "changes still requested by " + strings.Join(asking, ", ") + " (dismiss or re-review)"})
	}
	if len(scripts) > 0 {
		sort.Strings(scripts)
		out = append(out, StallReason{StallScript, "script report from " + strings.Join(scripts, ", ") + " still requests changes (fix what it flags and re-run it)"})
	}

	approvedHead := false
	for _, rs := range [][]StallReview{pr.Opinions, pr.Reviews} {
		for _, r := range rs {
			if r.State == "APPROVED" && r.CommitOID == pr.HeadOID {
				approvedHead = true
			}
		}
	}
	if pr.ReviewDecision == "REVIEW_REQUIRED" || (pr.ReviewDecision == "" && !approvedHead) {
		out = append(out, StallReason{StallNeedsReview, "no approving review on the head commit"})
	}

	var bots []string
	for who := range latest {
		if stallReviewBot(who) {
			bots = append(bots, who)
		}
	}
	sort.Strings(bots)
	for _, who := range bots {
		r := latest[who]
		switch {
		case r.CommitOID != pr.HeadOID:
			out = append(out, StallReason{StallAgentic, fmt.Sprintf("%s last reviewed %s, not the head %s: re-trigger it", who, stallShort(r.CommitOID), stallShort(pr.HeadOID))})
		case r.State == "CHANGES_REQUESTED" || r.State == "COMMENTED":
			out = append(out, StallReason{StallAgentic, fmt.Sprintf("%s's last review on the head is %s, with nothing newer: re-trigger it once its points are handled", who, strings.ToLower(strings.ReplaceAll(r.State, "_", " ")))})
		}
	}
	if len(out) == 0 {
		out = append(out, StallReason{StallQuiet, "green, approved and quiet, but GitHub won't merge it (" + stallOrNone(pr.MergeState) + "): check branch protection"})
	}
	return out
}

// StallCodes lists v's reason codes once each, in order: two review bots behind the
// head are two reasons but one code.
func StallCodes(v StallVerdict) []string {
	var codes []string
	seen := map[string]bool{}
	for _, r := range v.Reasons {
		if !seen[r.Code] {
			seen[r.Code] = true
			codes = append(codes, r.Code)
		}
	}
	return codes
}

// StallBadge is the SELF row's stall indicator: "" unless the PR is stalled. The TUI
// shows it as is; this is the one place that decides it.
func StallBadge(v StallVerdict, ok bool) string {
	if !ok || !v.Stalled {
		return ""
	}
	return "⌛ stalled " + StallRound(v.Idle)
}

// StallDetail is a stalled PR's detail line for the SELF row: "" unless the PR is
// stalled. It lists the blockers as "who — what" (grouped, see StallBlockerGroups),
// after whether an agent can act on any of them, so a truncated line keeps that. A
// verdict without blockers (written before they existed) lists its reasons.
func StallDetail(v StallVerdict, ok bool) string {
	if !ok || !v.Stalled {
		return ""
	}
	if len(v.Blockers) > 0 {
		var items []string
		for _, g := range StallBlockerGroups(v) {
			items = append(items, g.Short())
		}
		tag := "waiting on people"
		if v.Actionable() {
			tag = "agent can act"
		}
		return "stalled [" + tag + "]: " + strings.Join(items, "; ")
	}
	texts := make([]string, len(v.Reasons))
	for i, r := range v.Reasons {
		texts[i] = r.Text
	}
	s := "stalled: " + strings.Join(texts, "; ")
	if v.Automated {
		s += " (held only by scripts and review bots)"
	}
	return s
}

func stallShort(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return stallOrNone(oid)
}

func stallOrNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return strings.TrimSpace(s)
}

func stallPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// StallRound formats d to the minute ("2h5m", "1h", "45m", "<1m").
func StallRound(d time.Duration) string {
	d = d.Truncate(time.Minute)
	if d < time.Minute {
		return "<1m"
	}
	s := strings.TrimSuffix(d.String(), "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
