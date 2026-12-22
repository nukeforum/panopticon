package core

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Stall blockers: what holds a stalled PR, one entry per thing that has to happen, each
// saying who must act, what they must do, since when, and whether an agent session could
// do it now (Actionable). It is deterministic and reads only what the gather and the
// second read of the stalled PRs (stallbodies.go) fetched: no sessions, no GitHub
// writes. The classes are the stalled-PR playbook's (see stalled.md, "Blockers"); each
// blocker also carries the stall reason code it refines, so the reason
// list stays the summary and the blockers are its detail.

// Blocker classes. The playbook's thread classes are a (addressed), a′ (moot), b (needs a
// fix), c (needs a reply or decision) and d (Danger CODEOWNERS ack), and device-check
// is a b thread no agent can clear; the rest are its review and approval blockers.
const (
	StallBlockAddressed   = "addressed"    // a: the author answered last; verify the fix at the head and resolve
	StallBlockMoot        = "moot"         // a′: the thread's file is no longer in the PR's diff; resolve
	StallBlockNeedsFix    = "needs-fix"    // b: an open finding the author hasn't fixed or answered
	StallBlockNeedsReply  = "needs-reply"  // c: a person answered the author back; a reply needs the user's OK
	StallBlockDevice      = "device-check" // a bot still disputes the fix until it is verified on a real device
	StallBlockCodeowners  = "codeowners"   // d: Danger asks a code owner to review an ownership change
	StallBlockOwnThread   = "own-thread"   // the author's own note nobody else commented on
	StallBlockApprovals   = "approvals"    // GitHub still requires approval, or too few are counted
	StallBlockReviewBot   = "review-bot"   // CodeRabbit must re-review, or claude[bot] waits on the user
	StallBlockScript      = "script"       // a Danger change request
	StallBlockHumanReview = "human-review" // a person's standing change request
	StallBlockStacked     = "stacked"      // the base PR has to land first
	StallBlockBehind      = "behind"       // the branch must be brought up to date
	StallBlockQuiet       = "quiet"        // nothing visible: branch protection
)

// StallUser is the Who of a blocker that is the user's (the PR author's) move: an agent
// session may make it for them when the blocker is Actionable, else the user decides.
const StallUser = "user"

// StallBlocker is one thing holding a stalled PR.
type StallBlocker struct {
	Class string `json:"class"` // a StallBlock* class
	// Code is the stall reason code (StallAddressed, …) it belongs to. The verdict's
	// reasons needn't list it: blockers read more than they do (the two-approval rule
	// on an APPROVED decision; Opinions, for a bot's standing change request).
	Code string `json:"code"`
	// Who must act: a login, a team ("org/slug"), a bot, a base PR ("#N"), or StallUser.
	Who   string    `json:"who"`
	What  string    `json:"what"`
	Since time.Time `json:"since,omitzero"` // when it began waiting
	// Thread and Review are the GraphQL node ids it concerns; Path is the thread's file.
	Thread string `json:"thread,omitempty"`
	Review string `json:"review,omitempty"`
	Path   string `json:"path,omitempty"`
	// Actionable is true when an agent session has something to do now: verify and
	// resolve, fix, re-trigger a bot, or (Draft) write a human-facing post for the user's
	// OK.
	Actionable bool `json:"actionable,omitempty"`
	Draft      bool `json:"draft,omitempty"`
}

// Actionable reports whether some blocker of v gives an agent session work now. A PR
// whose blockers all wait on named people (or on the user's own decision) isn't.
func (v StallVerdict) Actionable() bool {
	for _, b := range v.Blockers {
		if b.Actionable {
			return true
		}
	}
	return false
}

// StallDangerRule is one kind of Danger report: how to recognize it, and who clears it.
// The table is the one place that knows which Danger rule goes to which team.
type StallDangerRule struct {
	Kind   string // StallThread.Report / StallReview.Report
	Marker string // text only this report carries
	// Who clears it ("" for codeowners: the owner the report names); What they do.
	Who, What string
	// DocsOnlyWhat replaces What when every file the PR changes is documentation.
	DocsOnlyWhat string
	// Draft: an agent drafts the clearance ask for the user's OK (until the user has
	// posted one: a PR comment of theirs, after the report, that mentions Who).
	Draft bool
}

// Danger report kinds.
const (
	StallDangerCodeowners = "codeowners"
	StallDangerFUE2       = "fue2"
	StallDangerLOC        = "loc"
)

// StallDangerRules are the Danger reports the blockers know, from the PR history the
// playbook distills (who cleared what).
var StallDangerRules = []StallDangerRule{
	{Kind: StallDangerCodeowners, Marker: "please review these changes to your code ownership"},
	{Kind: StallDangerFUE2, Marker: "danger-joiner-fue2-e2e-block", Who: "life360/gt-onboarding-android",
		What:  "clear Danger's FUE2 E2E review (rule author sma_life360; backups ylee_life360, aachatz_life360)",
		Draft: true},
	{Kind: StallDangerLOC, Marker: "exceeds the size limit of", Who: StallUser,
		What:         "decide: split the PR, or OK dismissing Danger's line-count review",
		DocsOnlyWhat: "OK dismissing Danger's line-count review (docs-only PR)"},
}

func stallDangerRule(kind string) (StallDangerRule, bool) {
	for _, r := range StallDangerRules {
		if r.Kind == kind {
			return r, true
		}
	}
	return StallDangerRule{}, false
}

// stallReportKind is the Danger rule whose marker body carries, or "".
func stallReportKind(body string) string {
	for _, r := range StallDangerRules {
		if strings.Contains(body, r.Marker) {
			return r.Kind
		}
	}
	return ""
}

var stallCodeOwnerRe = regexp.MustCompile(`@([A-Za-z0-9][\w./-]*),\s*` + regexp.QuoteMeta(stallDangerMarker(StallDangerCodeowners)))

func stallDangerMarker(kind string) string {
	r, ok := stallDangerRule(kind)
	if !ok {
		panic("no Danger rule " + kind)
	}
	return r.Marker
}

// stallCodeOwner is the owner a Danger CODEOWNERS report names ("" if none).
func stallCodeOwner(body string) string {
	if m := stallCodeOwnerRe.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return ""
}

// CodeRabbit's states and commands, as StallEvent.Marks records them.
const (
	stallMarkPaused     = "paused"   // its summary says it paused automatic reviews
	stallMarkWithheld   = "withheld" // its summary says it withheld its approval until a full review
	stallMarkCmdPrefix  = "cmd:"     // a "@coderabbitai <command>" line
	stallCmdReview      = "review"
	stallCmdFullReview  = "full review"
	stallCmdResume      = "resume"
	stallCodeRabbitUser = "coderabbitai"
)

var stallCodeRabbitStates = []struct{ mark, marker string }{
	{stallMarkPaused, "review paused by coderabbit.ai"},
	{stallMarkWithheld, "Automatic approval withheld"},
}

var (
	stallCmdRe     = regexp.MustCompile(`(?mi)^\s*@coderabbitai\s+(full review|review|resume)\b`)
	stallMentionRe = regexp.MustCompile(`(?:^|[^\w@/])@([A-Za-z0-9][\w.-]*(?:/[\w.-]+)?)`)
)

// stallCommentFacts reads a top-level PR comment's body down to what the blockers use:
// CodeRabbit's states from its own comments, and from anyone else's the CodeRabbit
// commands they post and whom they mention. The body itself isn't kept.
func stallCommentFacts(author, body string) (marks, mentions []string) {
	if stallCodeRabbit(author) {
		for _, s := range stallCodeRabbitStates {
			if strings.Contains(body, s.marker) {
				marks = append(marks, s.mark)
			}
		}
		return marks, nil
	}
	if stallAutomated(author) {
		return nil, nil
	}
	for _, m := range stallCmdRe.FindAllStringSubmatch(body, -1) {
		marks = append(marks, stallMarkCmdPrefix+strings.ToLower(m[1]))
	}
	seen := map[string]bool{}
	for _, m := range stallMentionRe.FindAllStringSubmatch(body, -1) {
		if h := strings.TrimRight(m[1], "."); !seen[h] {
			seen[h] = true
			mentions = append(mentions, h)
		}
	}
	return marks, mentions
}

func stallCodeRabbit(login string) bool {
	return strings.TrimSuffix(login, "[bot]") == stallCodeRabbitUser
}

// stallDocsOnly reports whether every file the PR changes is documentation. false when
// the file list is incomplete or empty.
func stallDocsOnly(pr StallPR) bool {
	if !pr.FilesComplete || len(pr.Files) == 0 {
		return false
	}
	for _, f := range pr.Files {
		ext := strings.ToLower(path.Ext(f))
		if ext != ".md" && ext != ".txt" && !strings.HasPrefix(f, "docs/") && !strings.Contains(f, "/docs/") {
			return false
		}
	}
	return true
}

// stallThreadOther is the other side of an unresolved thread: its opener, or whoever
// spoke last on a thread the author opened.
func stallThreadOther(pr StallPR, t StallThread) string {
	if t.Opener == pr.Author {
		return t.LastAuthor
	}
	return t.Opener
}

// stallOwnNote reports whether t is the author's thread nobody else commented on.
func stallOwnNote(pr StallPR, t StallThread) bool {
	return t.Opener == pr.Author && t.LastAuthor == pr.Author && !t.Replied
}

// stallBotDisputed reports whether t is an unresolved thread a review bot still
// disputes: the author spoke on it, a bot is its other side, and a review bot spoke
// last. The second pass reads such a thread's last comment (stallDeviceCheck); threads
// whose file left the diff are moot first and aren't read.
func stallBotDisputed(pr StallPR, t StallThread) bool {
	if t.Resolved || t.ID == "" || stallOwnNote(pr, t) || t.LastAuthor == pr.Author || !stallReviewBot(t.LastAuthor) {
		return false
	}
	if pr.FilesComplete && t.Path != "" && !containsStr(pr.Files, t.Path) {
		return false
	}
	return containsStr(t.Voices, pr.Author) && stallAutomated(stallThreadOther(pr, t))
}

// stallThreadCode is the reason code an unresolved thread gives (see stallReasons).
func stallThreadCode(pr StallPR, t StallThread) string {
	if stallOwnNote(pr, t) {
		return StallOwnThread
	}
	switch answered, bot := t.LastAuthor == pr.Author, stallAutomated(stallThreadOther(pr, t)); {
	case answered && bot:
		return StallAddressedBot
	case answered:
		return StallAddressed
	case bot:
		return StallAwaitingReplyBot
	default:
		return StallAwaitingReply
	}
}

// stallLatest is each reviewer's newest review of any state (Reviews are oldest first),
// the author's excluded.
func stallLatest(pr StallPR) map[string]StallReview {
	latest := map[string]StallReview{}
	for _, r := range pr.Reviews {
		if r.Author != pr.Author {
			latest[r.Author] = r
		}
	}
	return latest
}

// stallOpinion is the Opinions copy of r (they carry the id and the Danger report kind,
// Reviews don't), or r itself.
func stallOpinion(pr StallPR, r StallReview) StallReview {
	for _, o := range pr.Opinions {
		if o.Author == r.Author && o.At.Equal(r.At) {
			return o
		}
	}
	return r
}

func stallFile(p string) string {
	if p == "" {
		return "the PR"
	}
	return path.Base(p)
}

// stallBlockers classifies everything holding a stalled PR. v is its verdict (Since is
// the stall clock's start: the "since" of blockers no single event dates); rs is what
// the default branch's rulesets require.
func stallBlockers(pr StallPR, v StallVerdict, rs StallRules) []StallBlocker {
	var out []StallBlocker
	inDiff := map[string]bool{}
	for _, f := range pr.Files {
		inDiff[f] = true
	}
	for _, t := range pr.Threads {
		if !t.Resolved {
			out = append(out, stallThreadBlocker(pr, t, inDiff))
		}
	}
	out = append(out, stallReviewNoteBlockers(pr)...)
	out = append(out, stallReviewBlockers(pr)...)
	stacked := pr.DefaultBranch != "" && pr.Base != "" && pr.Base != pr.DefaultBranch
	if stacked {
		who := "base branch " + pr.Base
		if pr.BasePR != 0 {
			who = fmt.Sprintf("#%d", pr.BasePR)
		}
		out = append(out, StallBlocker{Class: StallBlockStacked, Code: StallStacked, Who: who,
			What: "land first: this PR is stacked on " + pr.Base, Since: v.Since})
	} else {
		out = append(out, stallApprovalBlockers(pr, v, rs)...)
	}
	if pr.MergeState == "BEHIND" {
		out = append(out, StallBlocker{Class: StallBlockBehind, Code: StallBehind, Who: StallUser,
			What: "update the branch with " + stallOrNone(pr.Base), Since: v.Since})
	}
	if len(out) == 0 {
		out = append(out, StallBlocker{Class: StallBlockQuiet, Code: StallQuiet, Who: StallUser,
			What: "nothing visible holds it: check branch protection", Since: v.Since})
	}
	return out
}

func stallThreadBlocker(pr StallPR, t StallThread, inDiff map[string]bool) StallBlocker {
	other := stallThreadOther(pr, t)
	b := StallBlocker{Code: stallThreadCode(pr, t), Who: StallUser, Since: t.LastAt, Thread: t.ID, Path: t.Path}
	file := stallFile(t.Path)
	authorSpoke := containsStr(t.Voices, pr.Author)
	switch {
	case pr.FilesComplete && t.Path != "" && !inDiff[t.Path]:
		// isOutdated alone isn't enough: the file must have left the diff altogether.
		b.Class, b.Actionable = StallBlockMoot, true
		b.What = "resolve " + other + "'s thread: " + file + " is no longer in the diff"
	case stallOwnNote(pr, t):
		b.Class, b.What = StallBlockOwnThread, "your own note on "+file+": act on it or resolve it"
	case stallScript(t.Opener) && t.Report == StallDangerCodeowners:
		b.Class = StallBlockCodeowners
		owner := stallOrNone(t.Owner)
		switch {
		case stallCodeownersAcked(pr, t):
			b.Actionable, b.What = true, "someone answered on the CODEOWNERS thread for "+owner+": resolve it or follow up"
		case authorSpoke:
			// The author's (or an agent's under the author's account) reply is the ask,
			// never the team's ack: the thread waits on the team and isn't resolvable.
			b.Who, b.What = owner, "answer your CODEOWNERS ask (ownership change)"
		default:
			b.Actionable = true
			b.What = "ack the CODEOWNERS change for " + owner + ": resolve if ownership only follows moved code, else draft an ask to " + owner
		}
	case t.LastAuthor == pr.Author:
		b.Class, b.Actionable = StallBlockAddressed, true
		b.What = "verify the fix at the head and resolve " + other + "'s thread on " + file
	case !authorSpoke:
		b.Class, b.Actionable = StallBlockNeedsFix, true
		b.What = "fix or answer " + other + "'s finding on " + file
	case stallAutomated(other) && t.DeviceCheck:
		// The bot's answer asks for verification on real hardware (stallDeviceCheck): no
		// agent session can run it, so it waits on a person with the device.
		b.Class = StallBlockDevice
		b.What = other + " asks for verification on a real device on " + file + ": a person must run it"
	case stallAutomated(other):
		// The bot answered the author's reply: it doesn't accept the fix yet.
		b.Class, b.Actionable = StallBlockNeedsFix, true
		b.What = other + " still disputes the fix on " + file + ": another round"
	default:
		b.Class, b.Actionable, b.Draft = StallBlockNeedsReply, true, true
		b.What = "reply to " + other + " on " + file + " (draft for your OK)"
	}
	return b
}

// stallReviewNoteBlockers are the people's review-level comments that still wait on the
// author: a review body that asks a question (c: a reply, drafted for the user's OK) or
// requests something (b: fix or answer), with no later word from the author (a PR
// comment, a review, or the last comment on a thread) and no later review from the same
// person (it supersedes theirs).
func stallReviewNoteBlockers(pr StallPR) []StallBlocker {
	var out []StallBlocker
	for _, n := range pr.ReviewNotes {
		if stallAuthorSpokeAfter(pr, n.At) || stallReviewedAfter(pr, n.Author, n.At) {
			continue
		}
		b := StallBlocker{Code: StallAwaitingReply, Who: StallUser, Since: n.At, Review: n.ID, Actionable: true}
		if n.Kind == stallNoteQuestion {
			b.Class, b.Draft = StallBlockNeedsReply, true
			b.What = "reply to " + n.Author + "'s review comment (draft for your OK)"
		} else {
			b.Class = StallBlockNeedsFix
			b.What = "fix or answer " + n.Author + "'s review comment"
		}
		out = append(out, b)
	}
	return out
}

// stallAuthorSpokeAfter reports whether the PR author wrote a PR comment or a review, or
// the last comment on a review thread, after at.
func stallAuthorSpokeAfter(pr StallPR, at time.Time) bool {
	for _, c := range pr.Comments {
		if c.Author == pr.Author && c.At.After(at) {
			return true
		}
	}
	for _, r := range pr.Reviews {
		if r.Author == pr.Author && r.At.After(at) {
			return true
		}
	}
	for _, t := range pr.Threads {
		if t.LastAuthor == pr.Author && t.LastAt.After(at) {
			return true
		}
	}
	return false
}

// stallReviewedAfter reports whether who submitted a review after at.
func stallReviewedAfter(pr StallPR, who string, at time.Time) bool {
	for _, rs := range [][]StallReview{pr.Reviews, pr.Opinions} {
		for _, r := range rs {
			if r.Author == who && r.At.After(at) {
				return true
			}
		}
	}
	return false
}

// stallCodeownersAcked reports whether a person other than the PR author answered on a
// Danger CODEOWNERS thread: only that counts as the code owner's ack. The author's own
// replies (whoever typed them) and bots' don't.
func stallCodeownersAcked(pr StallPR, t StallThread) bool {
	for _, v := range t.Voices {
		if v != pr.Author && v != t.Opener && !stallAutomated(v) && v != "ghost" {
			return true
		}
	}
	return false
}

func stallReviewBlockers(pr StallPR) []StallBlocker {
	var out []StallBlocker
	verdict := stallVerdicts(pr)
	who := make([]string, 0, len(verdict))
	for w := range verdict {
		who = append(who, w)
	}
	sort.Strings(who)
	for _, w := range who {
		r := verdict[w]
		if r.State != "CHANGES_REQUESTED" {
			continue
		}
		o := stallOpinion(pr, r)
		switch {
		case stallCodeRabbit(w):
			if b, ok := stallCodeRabbitBlocker(pr, o); ok {
				out = append(out, b)
			}
		case stallReviewBot(w):
			// claude[bot] is never re-triggered automatically (the user's rule #2): its
			// standing change request, on any commit, is the user's call. Its other reviews
			// behind the head (an approval, a comment, a dismissed one) hold nothing, like a
			// stale approval.
			out = append(out, StallBlocker{Class: StallBlockReviewBot, Code: StallAgentic, Who: StallUser,
				What: "decide whether to re-trigger " + w + " (never automatic)", Since: r.At, Review: o.ID})
		case stallScript(w):
			out = append(out, stallDangerBlocker(pr, o))
		default:
			out = append(out, StallBlocker{Class: StallBlockHumanReview, Code: StallChangesRequested, Who: w,
				What: "re-review: changes requested", Since: r.At, Review: o.ID})
		}
	}
	return out
}

// stallCodeRabbitBlocker is what CodeRabbit's standing change request r needs. Its open
// threads are blockers of their own, so while it has some the review adds none.
// Otherwise: wait for a re-review the author already asked for after CodeRabbit last
// spoke; else a full review when it withheld its approval; else resume, then review,
// when it paused; else a review.
func stallCodeRabbitBlocker(pr StallPR, r StallReview) (StallBlocker, bool) {
	last := r.At
	for _, x := range pr.Reviews {
		if stallCodeRabbit(x.Author) && x.At.After(last) {
			last = x.At
		}
	}
	for _, t := range pr.Threads {
		if stallCodeRabbit(t.LastAuthor) && t.LastAt.After(last) {
			last = t.LastAt
		}
		if !t.Resolved && stallCodeRabbit(stallThreadOther(pr, t)) {
			return StallBlocker{}, false
		}
	}
	marks := map[string]time.Time{}
	var asked time.Time
	for _, c := range pr.Comments {
		at := c.At
		if c.Edited.After(at) {
			at = c.Edited
		}
		switch {
		case stallCodeRabbit(c.Author):
			if at.After(last) {
				last = at
			}
			for _, m := range c.Marks {
				if at.After(marks[m]) {
					marks[m] = at
				}
			}
		case c.Author == pr.Author:
			for _, m := range c.Marks {
				if strings.HasPrefix(m, stallMarkCmdPrefix) && c.At.After(asked) {
					asked = c.At
				}
			}
		}
	}
	b := StallBlocker{Class: StallBlockReviewBot, Code: StallAgentic, Who: StallUser, Review: r.ID, Since: r.At, Actionable: true}
	behind := "its change request"
	if r.CommitOID != pr.HeadOID {
		behind = "its change request at " + stallShort(r.CommitOID)
	}
	switch {
	case asked.After(last):
		b.Who, b.What, b.Since, b.Actionable = r.Author, "re-review (you asked; "+behind+" stands)", asked, false
	case !marks[stallMarkWithheld].IsZero():
		b.What, b.Since = "post '@coderabbitai full review': it withheld its approval", marks[stallMarkWithheld]
	case !marks[stallMarkPaused].IsZero():
		b.What, b.Since = "post '@coderabbitai resume', then '@coderabbitai review': it paused ("+behind+" stands)", marks[stallMarkPaused]
	default:
		b.What = "post '@coderabbitai review': " + behind + " stands with its threads resolved"
	}
	return b, true
}

func stallDangerBlocker(pr StallPR, r StallReview) StallBlocker {
	b := StallBlocker{Class: StallBlockScript, Code: StallScript, Who: StallUser, Since: r.At, Review: r.ID}
	rule, ok := stallDangerRule(r.Report)
	if !ok || rule.Kind == StallDangerCodeowners {
		b.Actionable, b.What = true, "read "+r.Author+"'s report and fix what it flags, or turn it into a decision"
		return b
	}
	b.Who, b.What, b.Actionable, b.Draft = rule.Who, rule.What, rule.Draft, rule.Draft
	if rule.DocsOnlyWhat != "" && stallDocsOnly(pr) {
		b.What = rule.DocsOnlyWhat
	}
	if rule.Draft {
		// The user already asked the team: a comment of theirs after the report that
		// mentions it. Then it waits on the team.
		for _, c := range pr.Comments {
			if c.Author == pr.Author && c.At.After(r.At) && containsStr(c.Mentions, rule.Who) {
				b.Since, b.Actionable, b.Draft = c.At, false, false
			}
		}
		if b.Actionable {
			b.Who, b.What = StallUser, "draft the ask to "+rule.Who+" (with evidence) to "+rule.What
		}
	}
	return b
}

// stallApprovalBlockers is what a PR into the default branch still needs in approvals.
// GitHub's review decision is authoritative: APPROVED needs nothing. GitHub may count a
// bot's approval (coderabbitai's, with write access, counts toward the develop
// ruleset's 2) and the gather can't tell which bots do, so every distinct approver but
// the author is counted, stale approvals included, and the text gives the count as
// "counted", not as people. Without a decision either way (none, or CHANGES_REQUESTED,
// which hides it) a count below the rulesets' requirement is a blocker too. A required
// reviewer team whose paths the PR changes is named first.
func stallApprovalBlockers(pr StallPR, v StallVerdict, rs StallRules) []StallBlocker {
	if pr.ReviewDecision == "APPROVED" {
		return nil
	}
	counted := stallCountedApprovers(pr)
	required := pr.ReviewDecision == "REVIEW_REQUIRED"
	if !required && len(counted) >= rs.Approvals {
		return nil
	}
	var who []string
	if pr.FilesComplete {
		for _, t := range rs.Teams {
			if stallTouches(pr.Files, t.Patterns) && !containsStr(who, t.Slug) {
				who = append(who, t.Slug)
			}
		}
	}
	teams := len(who)
	for _, r := range pr.Requested {
		if !stallAutomated(r) && !containsStr(counted, r) && !containsStr(who, r) {
			who = append(who, r)
		}
	}
	if len(who) == 0 {
		who = []string{"reviewers"}
	}
	n := fmt.Sprintf("%d of %d counted", len(counted), rs.Approvals)
	if len(counted) > 0 {
		n += ": " + strings.Join(counted, ", ")
	}
	what := "approve: " + n
	if required {
		what = "approve: GitHub still requires approval (" + n + ")"
	}
	if teams > 0 {
		what += "; " + strings.Join(who[:teams], ", ") + " must approve the paths it owns"
	}
	return []StallBlocker{{Class: StallBlockApprovals, Code: StallNeedsReview, Who: strings.Join(who, ", "), Since: v.Since, What: what}}
}

// stallCountedApprovers are everyone whose approval stands, on any commit, but the
// author, bots included (see stallApprovalBlockers), sorted.
func stallCountedApprovers(pr StallPR) []string {
	var out []string
	for who, r := range stallVerdicts(pr) {
		if r.State == "APPROVED" {
			out = append(out, who)
		}
	}
	sort.Strings(out)
	return out
}

// StallBlockerGroup is blockers that read the same (Who and What), shown once.
type StallBlockerGroup struct {
	StallBlocker          // the first; Since is the earliest
	N            int      // how many
	Threads      []string // their thread ids
}

// StallBlockerGroups groups v's blockers by Who and What, in first-seen order: Danger's
// eight CODEOWNERS threads for one owner are one line.
func StallBlockerGroups(v StallVerdict) []StallBlockerGroup {
	var out []StallBlockerGroup
	at := map[[2]string]int{}
	for _, b := range v.Blockers {
		k := [2]string{b.Who, b.What}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, StallBlockerGroup{StallBlocker: b})
		}
		g := &out[i]
		g.N++
		if b.Thread != "" {
			g.Threads = append(g.Threads, b.Thread)
		}
		if !b.Since.IsZero() && (g.Since.IsZero() || b.Since.Before(g.Since)) {
			g.Since = b.Since
		}
	}
	return out
}

// Short is the group as "who — what", with "(xN)" for more than one.
func (g StallBlockerGroup) Short() string {
	s := g.Who + " — " + g.What
	if g.N > 1 {
		s += fmt.Sprintf(" (x%d)", g.N)
	}
	return s
}
