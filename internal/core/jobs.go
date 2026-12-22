package core

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"time"
)

// JobState is the lifecycle state of a remediation job.
type JobState string

const (
	JobQueued      JobState = "queued"
	JobRunning     JobState = "running"
	JobNeedsInput  JobState = "needs_input"
	JobReadyReview JobState = "ready_review"
	JobPushing     JobState = "pushing"
	JobPushed      JobState = "pushed"
	JobRetried     JobState = "retried" // CI: unrelated failure, pipeline retried (terminal)
	JobNoop        JobState = "noop"    // session found nothing to do — no change made (terminal)
	JobFailed      JobState = "failed"
	JobCancelled   JobState = "cancelled"
)

// jobDebounce is how long a terminal job blocks re-dispatch for the same PR.
const jobDebounce = 30 * time.Minute

// Job is one remediation job. Kind is "rebase" (merge conflict), "ci" (pipeline
// failure), "feedback" (open review feedback — CHANGES_REQUESTED / waiting
// feedback), "stalled" (a stalled PR whose blockers give an agent work: stalledjob.go) —
// all on a SELF PR — or "review" (a re-review of an OTHERS PR that got commits since my
// last review/comment). panopticon delegates git/workspace setup to
// the session: Workspace is where the SESSION reported it worked, Diff is the
// agent-reported change.
// SessionID is captured from the headless `claude -p` envelope so the chat overlay
// / `reply` / approve-push can `claude -r` (resume) it. FailSig is the failing-
// check signature a CI job triaged (debounce). BuildURLs are the Buildkite build
// links handed to a CI session.
type Job struct {
	Number    int      `json:"number"`
	Kind      string   `json:"kind"` // "rebase" | "ci" | "feedback" | "stalled" | "review"
	State     JobState `json:"state"`
	Workspace string   `json:"workspace,omitempty"` // where the SESSION set up its isolated work (agent-reported)
	Branch    string   `json:"branch"`              // headRefName (hint for the prompt)
	HeadOid   string   `json:"headOid,omitempty"`   // the PR's head commit when the job started ("" unknown)
	Base      string   `json:"base"`                // baseRefName (hint for the prompt)
	SessionID string   `json:"sessionId"`
	// Model is the claude --model the session was started with (App.ModelFor its kind at
	// creation; "" = claude's default). A re-attach passes it again so a resumed session
	// keeps its model even if the setting changed since.
	Model     string   `json:"model,omitempty"`
	StartedAt string   `json:"startedAt"`
	UpdatedAt string   `json:"updatedAt"`
	Summary   string   `json:"summary"`
	Diff      string   `json:"diff,omitempty"` // agent-reported unified diff (inline text or a path it wrote)
	Question  string   `json:"question"`
	Error     string   `json:"error"`
	FailSig   string   `json:"failSig,omitempty"`
	Related   bool     `json:"related,omitempty"`
	BuildURLs []string `json:"buildUrls,omitempty"`

	// Stalled-job fields (Kind == "stalled"; see stalledjob.go). StallKey is the PR's
	// stall key when the job started (StallJobKey): the job, and the memo it leaves, hold
	// the PR off until the key changes. Blockers are stage 1's blockers the seed lists.
	// Ticket is the PR's open prstall ticket the job claimed (0: none, or not yet);
	// TicketErr why claiming or noting the outcome failed; TicketNoted that the job's
	// outcome is on the ticket. WaitingOn is what the session last reported the PR waits
	// on (the status file's waiting_on).
	StallKey    string         `json:"stallKey,omitempty"`
	Blockers    []StallBlocker `json:"blockers,omitempty"`
	Ticket      int64          `json:"ticket,omitempty"`
	TicketErr   string         `json:"ticketErr,omitempty"`
	TicketNoted bool           `json:"ticketNoted,omitempty"`
	WaitingOn   []WaitingOn    `json:"waitingOn,omitempty"`

	// RexBlockID is the Rex block hosting this job's session (set only by a Rex-backed
	// watch; a PTY-backed one leaves such a job alone). Non-empty means the session is believed live: it is cleared when
	// Rex reports the program exited or panopticon closes the block, and checked against
	// `rex block ls` at startup. RexSession is the Rex session the block lives in: Rex
	// resolves block IDs only within a session, and a later watch may run in another one.
	RexBlockID string `json:"rexBlockId,omitempty"`
	RexSession string `json:"rexSession,omitempty"`

	// Beg-job fields (Kind == "beg"). A beg job batches one Slack review request for
	// a set of SELF PRs sharing one target channel: BegPRs are the PR numbers,
	// BegURLs the PR links handed to the compose session, BegChannel the target
	// (#name or resolved id), and BegMessage the composed message text approved in
	// the TUI before the send phase posts it.
	BegPRs     []int    `json:"begPrs,omitempty"`
	BegURLs    []string `json:"begUrls,omitempty"`
	BegChannel string   `json:"begChannel,omitempty"`
	BegMessage string   `json:"begMessage,omitempty"`
}

// IsTerminal reports whether a job state is an end state (no further transitions).
func IsTerminal(s JobState) bool {
	switch s {
	case JobPushed, JobRetried, JobNoop, JobFailed, JobCancelled:
		return true
	}
	return false
}

// IsCheckedOff reports whether the job finished successfully with nothing left for the
// user — pushed, or the session found nothing to do. Checked-off jobs auto-clear (see
// ClearCheckedOff) so later PR activity can dispatch a fresh session.
func (j Job) IsCheckedOff() bool {
	return j.State == JobPushed || j.State == JobNoop
}

// IsTerminal reports whether the job has reached an end state.
func (j Job) IsTerminal() bool {
	return IsTerminal(j.State)
}

// IsActive reports whether the job is in flight: not terminal. An active job blocks a
// second job on the same PR and survives a restart. Whether it also takes a MaxJobs slot
// is TakesSlot's call: a job waiting on the user takes one only while its session is live.
func (j Job) IsActive() bool {
	switch j.State {
	case JobQueued, JobRunning, JobNeedsInput, JobReadyReview, JobPushing:
		return true
	}
	return false
}

// InProgressProcessState reports whether the job is in an actively-processing state
// (queued/running/pushing) — the states that imply a session process should be doing
// work for it right now. This is the ACTIVE set MINUS needs_input and ready_review,
// which are active but legitimately wait on the USER (and so are durable across a
// panopticon restart), not on a running process. Terminal states never qualify.
//
// It is the shared basis for the "no live session" row badge and the startup
// reconciliation: a job in one of these states with no registry session either just
// started (a brief race) or — after a fresh start, when the registry is empty by
// definition — was orphaned when the previous process died.
func (j Job) InProgressProcessState() bool {
	switch j.State {
	case JobQueued, JobRunning, JobPushing:
		return true
	}
	return false
}

// TakesSlot reports whether the job takes one of the MaxJobs slots. A job that is
// actively processing (InProgressProcessState: queued/running/pushing) always does. A job
// waiting on the user (needs_input / ready_review) does only while live reports its
// session live: one whose session has ended (closed, or lost with a previous panopticon
// run) runs nothing until it is re-attached, so it must not keep new jobs from starting.
// It is still active (IsActive): it keeps its PR from getting a second job and keeps its
// state. live == nil means no session is live. Terminal jobs never take a slot.
func (j Job) TakesSlot(live func(Job) bool) bool {
	if j.InProgressProcessState() {
		return true
	}
	return j.IsActive() && live != nil && live(j)
}

// ReconcileOrphanedJobs fails every job stuck in an actively-processing state
// (InProgressProcessState) and returns the reconciled PR numbers, sorted. It is meant
// to run once at startup, when the live-session registry is empty by definition, so
// any such job's process died with the previous panopticon run and would otherwise
// masquerade as still working. Reconciled jobs become terminal (failed) — clearable
// with `x`, and no longer IsActive(), so the PR is eligible for a fresh auto-dispatch
// next cycle if it still qualifies. needs_input / ready_review (waiting on the user)
// and already-terminal jobs are left untouched. live, when non-nil, exempts a job whose
// session outlived the previous run (a Rex-hosted session keeps running when panopticon
// quits). The caller persists the store.
func (s *JobStore) ReconcileOrphanedJobs(live func(Job) bool) []int {
	var reconciled []int
	for k, j := range s.Jobs {
		if !j.InProgressProcessState() || (live != nil && live(j)) {
			continue
		}
		j.State = JobFailed
		j.Error = "session not running (panopticon restarted)"
		j.Summary = "session not running (panopticon restarted)"
		j.Question = ""
		j.UpdatedAt = nowUTC()
		s.Jobs[k] = j
		reconciled = append(reconciled, j.Number)
	}
	sort.Ints(reconciled)
	return reconciled
}

// JobStore is the persisted set of jobs keyed by PR number (jobs.json). Cleared holds the
// memos of ended jobs whose record is gone, at most one per PR and kind, so re-dispatch
// still waits for something new (see clearedBlocks) whatever other kinds ran since. Read
// and write it through memo, remember and forget: a PR's latest memo is under its number,
// which is all that binaries before per-kind memos read or write, and its earlier memos
// of other kinds are under "<number>/<kind>" (memoKey), which those binaries ignore and
// write back unchanged. RexOrphans holds the Rex blocks
// whose job record is gone (cleared, or replaced by a newer job for the PR) while the
// block may still be running: watch keeps closing them until Rex reports them gone.
type JobStore struct {
	Jobs       map[string]Job        `json:"jobs"`
	Cleared    map[string]ClearedJob `json:"cleared,omitempty"`
	RexOrphans []RexOrphan           `json:"rexOrphans,omitempty"`

	// ended is when each PR's last job record was removed, whatever its state and
	// whichever way it went, for endedSince. It is not saved: a gather does not outlive
	// the process that started it, so every gather of a later process started after it.
	ended map[string]string
}

// RexOrphan is a Rex block that outlived its job record. A block ID is never forgotten
// while the block may be alive: removing or replacing a record that holds one moves the
// block here (orphanRexBlock), and only RexBlockGone takes it off the list. Number, Kind,
// SessionID, Branch and Workspace say what the session was; Why how its record went;
// Error the last failed close, if any (shown by `panopticon jobs`).
type RexOrphan struct {
	Number     int    `json:"number"`
	Kind       string `json:"kind"`
	SessionID  string `json:"sessionId,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	RexBlockID string `json:"rexBlockId"`
	RexSession string `json:"rexSession,omitempty"`
	Why        string `json:"why"`
	OrphanedAt string `json:"orphanedAt"`
	Error      string `json:"error,omitempty"`
	FailedAt   string `json:"failedAt,omitempty"`
}

// orphanRexBlock keeps j's Rex block, if it has one, on RexOrphans (once per block).
func (s *JobStore) orphanRexBlock(j Job, why string) {
	if j.RexBlockID == "" {
		return
	}
	for _, o := range s.RexOrphans {
		if o.RexBlockID == j.RexBlockID && o.RexSession == j.RexSession {
			return
		}
	}
	s.RexOrphans = append(s.RexOrphans, RexOrphan{Number: j.Number, Kind: j.Kind, SessionID: j.SessionID,
		Branch: j.Branch, Workspace: j.Workspace, RexBlockID: j.RexBlockID, RexSession: j.RexSession,
		Why: why, OrphanedAt: nowUTC()})
}

// RexBlockGone records that Rex block blockID of PR number is gone (Rex reported its exit
// or closed it, or no longer lists it): the PR's record forgets it, and so does
// RexOrphans. It is the only way a block ID leaves the store. It reports whether
// anything changed.
func (s *JobStore) RexBlockGone(number int, blockID string) bool {
	if blockID == "" {
		return false
	}
	changed := false
	if j, ok := s.Get(number); ok && j.RexBlockID == blockID {
		j.RexBlockID, j.RexSession = "", ""
		s.put(j)
		changed = true
	}
	kept := s.RexOrphans[:0]
	for _, o := range s.RexOrphans {
		if o.Number == number && o.RexBlockID == blockID {
			changed = true
			continue
		}
		kept = append(kept, o)
	}
	s.RexOrphans = kept
	if len(s.RexOrphans) == 0 {
		s.RexOrphans = nil
	}
	return changed
}

// NoteRexOrphanFailure records why closing orphaned block blockID failed.
func (s *JobStore) NoteRexOrphanFailure(blockID, why string) {
	for i := range s.RexOrphans {
		if s.RexOrphans[i].RexBlockID == blockID {
			s.RexOrphans[i].Error, s.RexOrphans[i].FailedAt = why, nowUTC()
		}
	}
}

// ClearedJob is the memo an ended job leaves when its record goes: when it auto-clears
// checked off, when a job of another kind replaces it (put), and, for a stalled job,
// whenever it is cleared (Drop).
type ClearedJob struct {
	Kind      string   `json:"kind"`
	State     JobState `json:"state"`
	FailSig   string   `json:"failSig,omitempty"`
	StallKey  string   `json:"stallKey,omitempty"`
	StartedAt string   `json:"startedAt"`
	// ClearedAt is when the record was cleared or, for one a job of another kind
	// replaced, when it was last updated (its end).
	ClearedAt string `json:"clearedAt"`
	// HeadOid, on a rebase or ci memo, is the PR's head commit when the first job of
	// another kind since then started ("" while none did, or unknown). Once the head is
	// another commit, the memo no longer blocks (clearedBlocks).
	HeadOid string `json:"headOid,omitempty"`
}

// ClearCheckedOff removes every checked-off (pushed / noop) job from the store, leaving a
// ClearedJob memo for each, and returns the removed jobs sorted by PR number. keep, when
// non-nil, exempts a PR (e.g. the session the user is typing into right now). The caller
// tears down any live session and persists the store; a cleared job's Rex block stays on
// RexOrphans until the teardown (or a later retry) confirms it gone.
func (s *JobStore) ClearCheckedOff(keep func(int) bool) []Job {
	var out []Job
	for _, j := range s.Jobs {
		if !j.IsCheckedOff() || (keep != nil && keep(j.Number)) {
			continue
		}
		s.remember(j, nowUTC())
		s.remove(j.Number, "auto-cleared ("+string(j.State)+")")
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Number < out[b].Number })
	return out
}

// memoKey is the Cleared key of PR number's memo of a kind that is not its latest.
func memoKey(number int, kind string) string {
	return itoa(number) + "/" + kind
}

// memo returns the PR's memo of the kind. The one under the bare number is the newer
// where both are of the kind (an older binary wrote it over this one's file).
func (s *JobStore) memo(number int, kind string) (ClearedJob, bool) {
	if c, ok := s.Cleared[itoa(number)]; ok && c.Kind == kind {
		return c, true
	}
	c, ok := s.Cleared[memoKey(number, kind)]
	return c, ok && c.Kind == kind
}

// forget drops the PR's memo of the kind, and no other.
func (s *JobStore) forget(number int, kind string) {
	if c, ok := s.Cleared[itoa(number)]; ok && c.Kind == kind {
		delete(s.Cleared, itoa(number))
	}
	delete(s.Cleared, memoKey(number, kind))
}

// remember leaves j's memo, dated at, as its PR's latest. It replaces the memo of j's
// kind and keeps the other kinds', except those a push by j made moot.
func (s *JobStore) remember(j Job, at string) {
	s.forget(j.Number, j.Kind)
	s.forgetIfPushed(j)
	if s.Cleared == nil {
		s.Cleared = map[string]ClearedJob{}
	}
	if last, ok := s.Cleared[itoa(j.Number)]; ok && last.Kind != "" {
		s.Cleared[memoKey(j.Number, last.Kind)] = last
	}
	s.Cleared[itoa(j.Number)] = ClearedJob{Kind: j.Kind, State: j.State, FailSig: j.FailSig, StallKey: j.StallKey,
		StartedAt: j.StartedAt, ClearedAt: at}
}

// headKinds are the kinds whose memo is about one head commit: a conflict, or a set of
// failing checks. A new head makes it moot.
var headKinds = []string{"rebase", "ci"}

// forgetIfPushed drops the PR's headKinds memos when j pushed.
func (s *JobStore) forgetIfPushed(j Job) {
	if j.State != JobPushed {
		return
	}
	for _, k := range headKinds {
		s.forget(j.Number, k)
	}
}

// noteHead records j's starting head on the PR's headKinds memos that have none, so a
// push during or after j shows even when j does not report it (a stalled job that pushed
// and then ended "nothing to do", a cancelled one).
func (s *JobStore) noteHead(j Job) {
	for _, k := range headKinds {
		if c, ok := s.memo(j.Number, k); ok && c.HeadOid == "" && j.HeadOid != "" {
			c.HeadOid = j.HeadOid
			key := itoa(j.Number)
			if s.Cleared[key].Kind != k {
				key = memoKey(j.Number, k)
			}
			s.Cleared[key] = c
		}
	}
}

// Drop removes j's PR's job record, as `x` on the Jobs tab does. A stalled job leaves
// its memo, whatever its state, so the PR gets no new stalled job until its stall key
// changes; the other kinds leave none (they rely on their signal and the debounce). The
// stored record's Rex block, if it still has one, stays on RexOrphans.
func (s *JobStore) Drop(j Job) {
	if j.Kind == "stalled" {
		s.remember(j, nowUTC())
	}
	cur, _ := s.Get(j.Number)
	s.remove(j.Number, "cleared ("+string(cur.State)+")")
}

// ClearEnded removes the job record of a PR that ended (how: "merged" or "closed"),
// whatever the job's state. It leaves no memo, for a stalled job either: a merged PR never
// comes back, and one that is closed and reopened starts over, as the job's question or
// unfinished work went with the record. Memos the PR already has stay. The record's Rex
// block, if any, stays on RexOrphans until the caller's teardown confirms it gone.
func (s *JobStore) ClearEnded(number int, how string) {
	s.remove(number, "cleared (its PR was "+how+")")
}

// remove deletes the PR's record, keeping its Rex block, if it still has one, on
// RexOrphans (why: how the record went), and dates the job's end (endedSince).
func (s *JobStore) remove(number int, why string) {
	if j, ok := s.Get(number); ok {
		s.orphanRexBlock(j, why)
		if s.ended == nil {
			s.ended = map[string]string{}
		}
		s.ended[itoa(number)] = nowUTC()
	}
	delete(s.Jobs, itoa(number))
}

// endedSince reports whether the PR's last job ended after the gather that started at
// gatheredAt (RenderModel.GeneratedAt) began. What that gather read of the PR may predate
// what the job did (the head it pushed, the threads it resolved), so nothing is started
// from it; the next gather decides. An ended record is dated by its last update, a
// removed one by its removal, both this machine's clock like gatheredAt. They can be a
// little later than the real end, which costs one gather at most. Times are whole
// seconds, so an end in the gather's starting second counts as after it. An unparsable
// time (no gather yet) rules nothing out.
func (s *JobStore) endedSince(number int, gatheredAt string) bool {
	end := s.ended[itoa(number)]
	if j, ok := s.Get(number); ok && j.IsTerminal() {
		end = j.UpdatedAt
	}
	g, gerr := time.Parse(time.RFC3339, gatheredAt)
	t, terr := time.Parse(time.RFC3339, end)
	return gerr == nil && terr == nil && !t.Before(g)
}

// clearedBlocks reports whether an ended job's memo c still holds off a new intent of
// the given kind for the PR. A memo holds off only its own kind:
//   - feedback after a feedback job: only once a human posted new activity
//     (othersAt) after that job started — review decisions and unresolved threads
//     linger after a push, so the bare signal would re-dispatch every tick;
//   - review after a review job: only once a commit landed (commitAt) after that job
//     started — a review the user chose not to post leaves the 🔁 signal standing;
//   - stalled after a stalled job, in any end state: while the PR's stall key (sig) is
//     the one that job started under;
//   - ci after a ci job that did not push, on the SAME failing-check signature (sig):
//     blocked;
//   - rebase after a rebase that did not push: the usual per-PR debounce from the clear;
//   - feedback or review after one that failed or was cancelled (a job of another kind
//     replaced its record): that debounce, as while its record was there.
//
// Jobs of other kinds that ran since change nothing for feedback, review and stalled:
// their activity time, commit time and key say by themselves whether something is new.
// A rebase or ci memo is about one head commit, so it stops blocking once the head
// moved under a job of another kind: a reported push drops the memo (forgetIfPushed), and
// an unreported one shows as a head (the PR's current one) other than the memo's HeadOid.
// With no other job since, a head the user moved does not count. A pushed rebase / ci
// memo never blocks — the push changed the head, so a still-dirty or still-failing PR is
// a genuinely new problem.
func clearedBlocks(c ClearedJob, kind, sig, othersAt, commitAt, head string, now time.Time) bool {
	if c.Kind != kind {
		return false
	}
	recent := func() bool {
		t, err := time.Parse(time.RFC3339, c.ClearedAt)
		return err == nil && now.Sub(t) <= jobDebounce
	}
	headMoved := c.HeadOid != "" && head != "" && c.HeadOid != head
	unfinished := c.State == JobFailed || c.State == JobCancelled
	switch kind {
	case "feedback":
		if unfinished {
			return recent()
		}
		return othersAt == "" || othersAt <= c.StartedAt
	case "review":
		if unfinished {
			return recent()
		}
		return commitAt == "" || commitAt <= c.StartedAt
	case "ci":
		return IsTerminal(c.State) && c.State != JobPushed && c.FailSig == sig && !headMoved
	case "stalled":
		return c.StallKey == sig
	case "rebase":
		return IsTerminal(c.State) && c.State != JobPushed && !headMoved && recent()
	}
	return false
}

// LoadJobs reads jobs.json (empty store if absent/invalid).
func (a *App) LoadJobs() *JobStore {
	s := &JobStore{Jobs: map[string]Job{}}
	b, err := os.ReadFile(a.JobsPath)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.Jobs == nil {
		s.Jobs = map[string]Job{}
	}
	return s
}

// SaveJobs atomically persists the store.
func (a *App) SaveJobs(s *JobStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWrite(a.JobsPath, b)
}

// Get returns the job for a PR number.
func (s *JobStore) Get(number int) (Job, bool) {
	j, ok := s.Jobs[itoa(number)]
	return j, ok
}

// HasActiveJob reports whether PR number has an in-flight (IsActive) job. Such a job
// keeps the PR out of the merge queue (EligibleEnqueue) as well as from a second job: a
// running or pushing job is about to move the head, and one waiting on the user
// (needs_input / ready_review) may hold work in the worktree that is not pushed yet.
func (s *JobStore) HasActiveJob(number int) bool {
	j, ok := s.Get(number)
	return ok && j.IsActive()
}

// Put upserts a job (stamping UpdatedAt). The record supersedes the PR's memo of its own
// kind; the other kinds' memos stay, and an ended job of another kind that it replaces
// leaves its own (see put). A record it replaces whose Rex block j does not carry (a
// new job for the PR while the old one's tab is still open) leaves that block on
// RexOrphans: forgetting a block that is gone takes RexBlockGone.
func (s *JobStore) Put(j Job) {
	if old, ok := s.Get(j.Number); ok && old.RexBlockID != "" &&
		(old.RexBlockID != j.RexBlockID || old.RexSession != j.RexSession) {
		why := "replaced by a new " + j.Kind + " job"
		if old.SessionID == j.SessionID {
			why = "its record was rewritten without it"
		}
		s.orphanRexBlock(old, why)
	}
	s.put(j)
}

// put is Put without the Rex block check.
func (s *JobStore) put(j Job) {
	if old, ok := s.Get(j.Number); ok && old.Kind != j.Kind && old.IsTerminal() {
		s.remember(old, old.UpdatedAt)
	}
	s.forget(j.Number, j.Kind)
	s.forgetIfPushed(j)
	s.noteHead(j)
	j.UpdatedAt = nowUTC()
	s.Jobs[itoa(j.Number)] = j
}

// ActiveCount counts in-flight (IsActive) jobs, as if every waiting job's session were
// live. It is the cap count for EligibleDispatch, which knows nothing of sessions;
// EligibleJobs counts SlotsTaken instead.
func (s *JobStore) ActiveCount() int {
	n := 0
	for _, j := range s.Jobs {
		if j.IsActive() {
			n++
		}
	}
	return n
}

// SlotsTaken counts the jobs that take a MaxJobs slot (TakesSlot) given live.
func (s *JobStore) SlotsTaken(live func(Job) bool) int {
	n := 0
	for _, j := range s.Jobs {
		if j.TakesSlot(live) {
			n++
		}
	}
	return n
}

// ClearTerminalJobs removes every terminal job (pushed/retried/failed/cancelled)
// from the store (through Drop, so a stalled job leaves its memo) and returns the
// count removed.
func (s *JobStore) ClearTerminalJobs() int {
	n := 0
	for _, j := range s.Jobs {
		if j.IsTerminal() {
			s.Drop(j)
			n++
		}
	}
	return n
}

// List returns jobs sorted by PR number (descending).
func (s *JobStore) List() []Job {
	out := make([]Job, 0, len(s.Jobs))
	for _, j := range s.Jobs {
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out
}

// eligibleForDispatch reports whether a PR (with an optional existing job) may be
// (re)dispatched now: no record, or a terminal record older than the debounce.
func eligibleForDispatch(j Job, exists bool, now time.Time) bool {
	if !exists {
		return true
	}
	if !j.IsTerminal() {
		return false
	}
	t, err := time.Parse(time.RFC3339, j.UpdatedAt)
	if err != nil {
		return false
	}
	return now.Sub(t) > jobDebounce
}

// EligibleDispatch decides which DIRTY SELF PRs to enqueue this cycle, honoring
// AutoFix mode, per-PR debounce, and the global MaxJobs cap (ActiveCount: with no
// session knowledge, every waiting job counts as live). It does NOT check
// the clone (a missing clone surfaces as a failed job from the runner, so the
// reason is visible rather than silently skipped).
func (a *App) EligibleDispatch(dirtySelf []int, s *JobStore, now time.Time) []int {
	if a.AutoFix == "off" {
		return nil
	}
	active := s.ActiveCount()
	var out []int
	for _, n := range dirtySelf {
		if active >= a.MaxJobs {
			break
		}
		j, exists := s.Get(n)
		if !eligibleForDispatch(j, exists, now) {
			continue
		}
		out = append(out, n)
		active++
	}
	return out
}

// JobIntent is a decision to (re)dispatch a job for a PR.
type JobIntent struct {
	Number    int
	Kind      string // "rebase" | "ci" | "feedback" | "stalled" | "review"
	FailSig   string
	BuildURLs []string
	// Stalled is the candidate a "stalled" intent is for (its key, blockers and ticket).
	Stalled StalledCandidate
}

// SignatureOf is the debounce signature for a CI failing-check set (sorted names).
func SignatureOf(checks []string) string {
	cp := append([]string(nil), checks...)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

// ciEligible: a CI job may (re)dispatch if there is no prior job, or the prior job
// is not the same CI signature (a new/changed failure set). A same-signature CI
// job — active or terminal — is NOT re-dispatched (debounce by signature).
func ciEligible(j Job, exists bool, sig string) bool {
	if !exists {
		return true
	}
	if j.Kind == "ci" && j.FailSig == sig {
		return false
	}
	return true
}

// EligibleJobs decides which jobs to (re)dispatch this cycle across all kinds.
// Priority per PR is rebase (DIRTY) > ci (failing checks) > feedback (changes
// requested / waiting feedback) > stalled (a stalled PR with actionable blockers whose
// prstall ticket no other agent claimed, held off while its stall key is the one a
// previous stalled job started under: stalledEligible); review (an OTHERS PR with commits since my last
// review/comment, drafts excluded in Derive; none while AutoReview is off) is
// considered after every SELF kind; at most one intent per PR; one active job per
// PR; global MaxJobs cap; AutoFix off disables everything. A terminal feedback (or review) job is held off re-dispatch by
// the shared per-PR backoff (eligibleForDispatch) so a PR that still shows the signal
// is not re-queued every tick. A kind whose job record is gone is held off by its memo
// (clearedBlocks), whatever other kinds ran on the PR since.
//
// A PR that is HELD is excluded from every kind — panopticon takes NO automated
// remediation for it regardless of updates. The effective hold predicate is
// explicitlyHeld(pr) || pr.Draft: `held` is the caller-passed explicit user-hold
// set (watch passes holds.json as it last re-read it), and drafts are
// derived here from rm.Table1 (a draft is always auto-held). Holding also keeps a PR
// out of the merge queue (EligibleEnqueue); beg and notifications are unaffected.
//
// A PR in leased (its worktree is in use by another process: WorktreeLeases) is skipped
// for every kind too, but only for this cycle: nothing is recorded, so it is considered
// again on the next tick and starts once the worktree is free. It takes no MaxJobs slot.
//
// A PR whose last job ended after rm's gather started is skipped for every kind as well
// (endedSince): the gather may have read the PR as it was before that job's work. The
// next gather decides.
//
// live reports whether a job's session is live; the cap counts SlotsTaken(live), so a
// needs_input / ready_review job whose session has ended takes no slot (nil: no session
// is live). It changes only the count: such a job is still active, so its PR still gets
// no second job.
func (a *App) EligibleJobs(rm RenderModel, s *JobStore, held, leased map[int]bool, live func(Job) bool, now time.Time) []JobIntent {
	return a.eligibleJobs(rm, s, held, leased, live, now, a.MaxJobs)
}

// eligibleJobs is EligibleJobs with the concurrent-job cap as a parameter, so
// RowStatuses can ask which jobs panopticon would start were a slot free.
func (a *App) eligibleJobs(rm RenderModel, s *JobStore, held, leased map[int]bool, live func(Job) bool, now time.Time, maxJobs int) []JobIntent {
	if a.AutoFix == "off" {
		return nil
	}
	// Draft SELF PRs are auto-held: build the draft set from the render model so a
	// draft is skipped even without an explicit hold entry.
	draftSelf := map[int]bool{}
	for _, r := range rm.Table1 {
		if r.Draft {
			draftSelf[r.Number] = true
		}
	}
	skip := func(n int) bool {
		return held[n] || draftSelf[n] || leased[n] || s.endedSince(n, rm.GeneratedAt)
	}
	// A record of the kind itself decides for its kind; no record, or one of another
	// kind, leaves that to the kind's memo.
	blocked := func(n int, kind, sig, commitAt string) bool {
		if j, ok := s.Get(n); ok && j.Kind == kind {
			return false
		}
		c, ok := s.memo(n, kind)
		return ok && clearedBlocks(c, kind, sig, rm.OthersActivityAt[n], commitAt, rm.HeadOf(n), now)
	}

	active := s.SlotsTaken(live)
	emitted := map[int]bool{}
	var out []JobIntent

	for _, n := range rm.DirtySelf {
		if active >= maxJobs {
			return out
		}
		if emitted[n] || skip(n) {
			continue
		}
		j, exists := s.Get(n)
		if exists && j.IsActive() {
			continue // one active job per PR
		}
		if !eligibleForDispatch(j, exists, now) || blocked(n, "rebase", "", "") {
			continue
		}
		out = append(out, JobIntent{Number: n, Kind: "rebase"})
		emitted[n] = true
		active++
	}

	for _, cf := range rm.CIFailures {
		if active >= maxJobs {
			return out
		}
		n := cf.Number
		if emitted[n] || skip(n) {
			continue
		}
		j, exists := s.Get(n)
		if exists && j.IsActive() {
			continue
		}
		sig := SignatureOf(cf.Checks)
		if !ciEligible(j, exists, sig) || blocked(n, "ci", sig, "") {
			continue
		}
		out = append(out, JobIntent{Number: n, Kind: "ci", FailSig: sig, BuildURLs: cf.URLs})
		emitted[n] = true
		active++
	}

	for _, n := range rm.FeedbackSelf {
		if active >= maxJobs {
			return out
		}
		if emitted[n] || skip(n) {
			continue // already getting a rebase/ci intent this cycle (priority), or held
		}
		j, exists := s.Get(n)
		if exists && j.IsActive() {
			continue // one active job per PR
		}
		if !eligibleForDispatch(j, exists, now) || blocked(n, "feedback", "", "") {
			continue
		}
		out = append(out, JobIntent{Number: n, Kind: "feedback"})
		emitted[n] = true
		active++
	}

	for _, sc := range rm.StalledSelf {
		if active >= maxJobs {
			return out
		}
		n := sc.Number
		if emitted[n] || skip(n) || sc.ClaimedByOther() {
			continue // a higher-priority kind this cycle, held, or another agent's ticket
		}
		j, exists := s.Get(n)
		if exists && j.IsActive() {
			continue
		}
		if !stalledEligible(j, exists, sc.Key, now) || blocked(n, "stalled", sc.Key, "") {
			continue
		}
		out = append(out, JobIntent{Number: n, Kind: "stalled", Stalled: sc})
		emitted[n] = true
		active++
	}

	// Re-reviews of OTHERS PRs come last, so a PR of my own gets a free slot first.
	if !a.AutoReview {
		return out
	}
	for _, rc := range rm.ReviewOthers {
		if active >= maxJobs {
			return out
		}
		n := rc.Number
		if emitted[n] || skip(n) {
			continue
		}
		j, exists := s.Get(n)
		if exists && j.IsActive() {
			continue
		}
		if !eligibleForDispatch(j, exists, now) || blocked(n, "review", "", rc.LastCommitAt) {
			continue
		}
		out = append(out, JobIntent{Number: n, Kind: "review"})
		emitted[n] = true
		active++
	}
	return out
}
