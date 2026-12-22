// Package core holds panopticon's framework-independent logic: interval parsing,
// repo resolution, the native gh gather, the facts->derive transform,
// notification construction, and state/config persistence, plus the remediation
// jobs, review-beg, ticketing and merge-queue features built on them. See README.md
// in this directory.
//
// None of this imports Bubble Tea; the TUI (package tui) and main both build on it.
package core

// PRFact is one record from the collector's `prs` array. SELF records populate
// the review/merge/CI fields; OTHERS records populate only the OTHERS subset.
type PRFact struct {
	Number                 int        `json:"number"`
	AuthoredByMe           bool       `json:"authoredByMe"`
	Title                  string     `json:"title"`
	URL                    string     `json:"url"`
	Branch                 string     `json:"branch,omitempty"` // headRefName — for worktree lookup (SELF) + job prompts
	Base                   string     `json:"base,omitempty"`   // baseRefName — for job prompts
	IsDraft                bool       `json:"isDraft"`
	RD                     string     `json:"rd"`
	MS                     string     `json:"ms"`
	C                      int        `json:"c"`
	R                      int        `json:"r"`
	LastReview             *string    `json:"lastReview"`
	Fails                  []string   `json:"fails"`
	Stale                  bool       `json:"stale"`
	MyLastActivityAt       *string    `json:"myLastActivityAt"`
	LatestOthersActivityAt *string    `json:"latestOthersActivityAt"`
	LastCommitAt           *string    `json:"lastCommitAt"`
	WaitingFeedback        bool       `json:"waitingFeedback"`
	FailDetails            []CheckRef `json:"failDetails,omitempty"`  // failing checks + Buildkite build links
	NodeID                 string     `json:"id,omitempty"`           // GraphQL node id (SELF PRs) — the enqueue mutation's target
	HeadOid                string     `json:"headOid,omitempty"`      // headRefOid (SELF PRs) — pins the commit an enqueue was decided on
	InMergeQueue           bool       `json:"inMergeQueue,omitempty"` // isInMergeQueue (SELF PRs)
	// Stall is what stall detection needs beyond the fields above (SELF PRs; see
	// stall.go). nil on OTHERS PRs and on collect-cmd facts that carry none.
	Stall *StallInput `json:"stall,omitempty"`
}

// CheckRef is a failing status check and the build URL to triage it.
type CheckRef struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// CIFailure is the CI-triage dispatch signal for one SELF PR: its current failing
// check names (the debounce signature) and the Buildkite build URL(s).
type CIFailure struct {
	Number int
	Checks []string
	URLs   []string
}

// Facts is the whole collector JSON object (the facts contract).
type Facts struct {
	GeneratedAt   string   `json:"generatedAt"`
	PRs           []PRFact `json:"prs"`
	Notifications []Notif  `json:"notifications"`
}

// Notif is both a model-authored notification and a CLI-derived one.
type Notif struct {
	Emoji   string `json:"emoji"`
	Number  int    `json:"number"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Message string `json:"message"`
}

// PriorState is the prior per-PR state keyed by PR-number string. It is exported
// as an alias so callers (the TUI) can hold and pass it through Derive /
// ComputeMergedClosed without needing to construct the unexported element type.
type PriorState = map[string]priorRec

// priorRec is a permissive read of a stored per-PR state record. Zero values
// stand in for jq's `// 0` / `// ""` / `// false` / `// []` defaults.
type priorRec struct {
	AuthoredByMe           bool     `json:"authoredByMe"` // SELF record (see selfState)
	MS                     string   `json:"ms"`
	C                      int      `json:"c"`
	R                      int      `json:"r"`
	LastReview             *string  `json:"lastReview"`
	Fails                  []string `json:"fails"`
	Stale                  bool     `json:"stale"`
	RD                     string   `json:"rd"`
	ResponseSinceMyComment bool     `json:"responseSinceMyComment"`
	CommitsSinceMyComment  bool     `json:"commitsSinceMyComment"`
}

// selfState is the persisted SELF record shape (drop-in with the bash schema).
type selfState struct {
	AuthoredByMe           bool     `json:"authoredByMe"`
	IsDraft                bool     `json:"isDraft"`
	RD                     string   `json:"rd"`
	MS                     string   `json:"ms"`
	C                      int      `json:"c"`
	R                      int      `json:"r"`
	LastReview             *string  `json:"lastReview"`
	Fails                  []string `json:"fails"`
	Stale                  bool     `json:"stale"`
	MyLastActivityAt       *string  `json:"myLastActivityAt"`
	LatestOthersActivityAt *string  `json:"latestOthersActivityAt"`
	ResponseSinceMyComment bool     `json:"responseSinceMyComment"`
	WaitingFeedback        bool     `json:"waitingFeedback"`
}

// otherState is the persisted OTHERS record shape.
type otherState struct {
	AuthoredByMe          bool    `json:"authoredByMe"`
	MyLastActivityAt      *string `json:"myLastActivityAt"`
	LastCommitAt          *string `json:"lastCommitAt"`
	CommitsSinceMyComment bool    `json:"commitsSinceMyComment"`
}

// DispRec is the disposition-check output for a dropped PR.
type DispRec struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Disposition string `json:"disposition"` // "merged" | "closed"
	Base        string `json:"base"`        // baseRefName (the branch it merged into)
	// Branch and Head are the PR's head branch and its last commit: what a worktree
	// must be on, and not be ahead of, for its work to be wholly in the merge.
	Branch string `json:"branch,omitempty"`
	Head   string `json:"head,omitempty"`
}

// Row is a Table 1 (SELF) render row.
type Row struct {
	Number  int
	Changed bool
	Draft   bool
	Title   string
	URL     string
	Branch  string // headRefName — resolved to a worktree path on the row's second line
	Base    string // baseRefName — the rebase/merge target handed to a job session
	Review  string
	Merge   string
	Flags   string
	// The facts RowStatuses reads to decide what the row shows given the settings:
	// the review decision, the effective merge state (Merge's source), whether a check
	// is failing, whether the PR is in the merge queue, and its head commit.
	RD           string
	MS           string
	Failing      bool
	InMergeQueue bool
	HeadOid      string
}

// ListRow is a 💬 / 🔁 render row (# + title only, no timestamp column).
type ListRow struct {
	Number int
	New    bool
	Title  string
	URL    string
}

// MCRow is a merged/closed render row.
type MCRow struct {
	Emoji  string
	Number int
	Title  string
	URL    string
}

// RenderModel is the derived render + persistence model. It mirrors, field for
// field, the object the bash derive.jq emitted, plus DirtySelf (the remediation
// dispatch signal).
type RenderModel struct {
	// GeneratedAt is when the gather started (this machine's clock, RFC3339), before
	// anything was read from GitHub: what happened to a PR since may be missing.
	GeneratedAt   string
	State         map[string]interface{}
	MergedClosed  []MCRow
	Table1        []Row
	Responses     []ListRow
	Commits       []ListRow
	Notifications []Notif
	// DirtySelf lists SELF PR numbers whose effective (known) mergeState is DIRTY —
	// the rebase-remediation dispatch signal.
	DirtySelf []int
	// CIFailures lists SELF PRs with failing checks — the CI-triage dispatch signal.
	CIFailures []CIFailure
	// FeedbackSelf lists SELF PR numbers with reviewDecision CHANGES_REQUESTED OR a
	// waiting-feedback signal — the address-PR-feedback dispatch signal.
	FeedbackSelf []int
	// OthersActivityAt maps a SELF PR number to its latest human (non-bot, non-me)
	// review/comment timestamp — what lets feedback re-dispatch after an auto-cleared job.
	OthersActivityAt map[int]string
	// QueueReady lists SELF PRs ready for the merge queue (see queueReady), on any base
	// branch — the auto-enqueue signal (EligibleEnqueue keeps App.BaseBranch's), desc order.
	QueueReady []QueueCandidate
	// ReviewOthers lists non-draft OTHERS PRs with a commit after my last review/comment
	// (the 🔁 condition) — the re-review dispatch signal, desc order.
	ReviewOthers []ReviewCandidate
	// StalledSelf lists the stalled SELF PRs whose blockers give an agent session work
	// (StallVerdict.Actionable), with their stall keys and prstall tickets — the stalled
	// dispatch signal. Derive does not fill it: the stall verdicts come after it, so watch
	// sets it from them (App.StalledCandidates).
	StalledSelf []StalledCandidate
}

// ReviewCandidate is one OTHERS PR due a re-review. LastCommitAt is what lets a review
// re-dispatch after an auto-cleared review job (only for a commit newer than that job).
type ReviewCandidate struct {
	Number       int
	Branch       string
	Base         string
	LastCommitAt string
}

// HeadOf returns a SELF PR's head commit from the last gather, "" when it is not known.
func (rm RenderModel) HeadOf(n int) string {
	for _, r := range rm.Table1 {
		if r.Number == n {
			return r.HeadOid
		}
	}
	return ""
}

// PRBranches returns the head and base branch of a PR from the last gather — a SELF row
// or a re-review candidate — for a job's prompt; "" when the PR is neither.
func (rm RenderModel) PRBranches(n int) (head, base string) {
	for _, r := range rm.Table1 {
		if r.Number == n {
			return r.Branch, r.Base
		}
	}
	for _, r := range rm.ReviewOthers {
		if r.Number == n {
			return r.Branch, r.Base
		}
	}
	return "", ""
}
