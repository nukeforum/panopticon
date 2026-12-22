package core

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// mergequeue.go adds approved SELF PRs to the merge queue. Each tick Derive lists the
// SELF PRs that are ready (QueueReady); EligibleEnqueue filters that by the auto-queue
// setting, explicit holds, active jobs and the attempt log (queue.json); EnqueuePR runs GitHub's
// enqueuePullRequest mutation for one PR. The attempt log keys each PR to the head
// commit last sent to the queue: GitHub takes a PR out of the queue when its merge
// group fails, and re-adding the same commit would only fail again, so a PR is sent
// again only after a new push (or, if the attempt itself failed, after a backoff).

// enqueueRetryBackoff is how long a FAILED enqueue attempt holds off a retry of the
// same head commit (a successful one holds it off until the head moves).
const enqueueRetryBackoff = 30 * time.Minute

// QueueCandidate is a SELF PR ready for the merge queue.
type QueueCandidate struct {
	Number  int
	NodeID  string // GraphQL node id (the mutation's pullRequestId)
	HeadOid string // the head commit the readiness was judged on (expectedHeadOid)
	Base    string // the PR's base branch (only App.BaseBranch PRs are enqueued)
	Title   string
	URL     string
}

// queueReady reports whether a SELF PR should go to the merge queue: it is not a draft, is APPROVED, GitHub reports its merge state CLEAN
// (every branch-protection requirement met: required checks green, no conflict, no
// required review or conversation outstanding), no check is failing (a failing
// non-required check leaves it UNSTABLE, which is not CLEAN, but a failing check is
// treated as a blocker either way), and it is not already queued. MS is the LIVE
// value: an UNKNOWN merge state is not CLEAN, so the PR waits for a known one.
func queueReady(p PRFact) bool {
	return p.AuthoredByMe && !p.IsDraft &&
		p.RD == "APPROVED" && p.MS == "CLEAN" && len(p.Fails) == 0 && !p.InMergeQueue &&
		p.NodeID != "" && p.HeadOid != ""
}

// QueueAttempt is the last enqueue attempt for one PR.
type QueueAttempt struct {
	HeadOid string `json:"headOid"`
	At      string `json:"at"`              // RFC3339
	Error   string `json:"error,omitempty"` // "" = the PR was added to the queue
}

// QueueStore is the persisted enqueue attempt log (queue.json), keyed by PR number.
type QueueStore struct {
	Attempts map[string]QueueAttempt `json:"attempts"`
}

// LoadQueue reads queue.json (empty store if absent).
func (a *App) LoadQueue() *QueueStore {
	s := &QueueStore{Attempts: map[string]QueueAttempt{}}
	b, err := os.ReadFile(a.QueuePath)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.Attempts == nil {
		s.Attempts = map[string]QueueAttempt{}
	}
	return s
}

// SaveQueue atomically persists the store.
func (a *App) SaveQueue(s *QueueStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(a.QueuePath, append(b, '\n'))
}

// Record logs an attempt for c (err nil = added to the queue).
func (s *QueueStore) Record(c QueueCandidate, err error, now time.Time) {
	at := QueueAttempt{HeadOid: c.HeadOid, At: now.UTC().Format(time.RFC3339)}
	if err != nil {
		at.Error = err.Error()
	}
	s.Attempts[itoa(c.Number)] = at
}

// Prune drops the attempts of PRs no longer in open (merged/closed), so the log does
// not grow without bound. Reports whether anything was dropped.
func (s *QueueStore) Prune(open map[int]bool) bool {
	changed := false
	for k := range s.Attempts {
		if n, err := strconv.Atoi(k); err != nil || !open[n] {
			delete(s.Attempts, k)
			changed = true
		}
	}
	return changed
}

// blocks reports whether the logged attempt for c rules out sending c now: an attempt
// on the same head commit that succeeded, or that failed within enqueueRetryBackoff.
func (s *QueueStore) blocks(c QueueCandidate, now time.Time) bool {
	at, ok := s.Attempts[itoa(c.Number)]
	if !ok || at.HeadOid != c.HeadOid {
		return false
	}
	if at.Error == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, at.At)
	return err != nil || now.Sub(t) < enqueueRetryBackoff
}

// queueOutlook is what the attempt log means for a ready PR whose head is head, as of
// a gather that started at gatheredAt (RFC3339) and saw the PR outside the queue.
type queueOutlook int

const (
	queueDue     queueOutlook = iota // no attempt rules out sending it: auto-queue sends it
	queueAdded                       // added after that gather started: in the queue, not yet seen there
	queueDropped                     // added before that gather, which saw it outside: GitHub took it out
	queueFailed                      // the last attempt at this head failed within enqueueRetryBackoff
)

// outlook reads the attempt log for PR n at head (see blocks). An unparsable gatheredAt
// (no gather yet) counts as before the attempt: the PR is taken to be in the queue.
func (s *QueueStore) outlook(n int, head, gatheredAt string, now time.Time) queueOutlook {
	if !s.blocks(QueueCandidate{Number: n, HeadOid: head}, now) {
		return queueDue
	}
	at := s.Attempts[itoa(n)]
	if at.Error != "" {
		return queueFailed
	}
	g, gerr := time.Parse(time.RFC3339, gatheredAt)
	t, terr := time.Parse(time.RFC3339, at.At)
	if gerr != nil || terr != nil || !t.Before(g) {
		return queueAdded
	}
	return queueDropped
}

// EligibleEnqueue returns the QueueReady PRs to send to the merge queue now: none
// when auto-queue is off; otherwise those that target BaseBranch, are not explicitly
// held (a hold means hands off), have no active job (jobs.HasActiveJob: the job may
// move the head or hold unpushed work, so the head judged ready is not the one to merge)
// nor one that ended after rm's gather started (jobs.endedSince: the PR was judged ready
// before that job's work), and are not blocked by the attempt log. A job that ended
// before the gather does not keep a PR out.
func (a *App) EligibleEnqueue(rm RenderModel, s *QueueStore, jobs *JobStore, held map[int]bool, now time.Time) []QueueCandidate {
	if !a.AutoQueue {
		return nil
	}
	var out []QueueCandidate
	for _, c := range rm.QueueReady {
		if c.Base != a.BaseBranch || held[c.Number] || jobs.HasActiveJob(c.Number) ||
			jobs.endedSince(c.Number, rm.GeneratedAt) || s.blocks(c, now) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// enqueueMutation adds a PR to its base branch's merge queue. expectedHeadOid makes
// GitHub refuse it if the PR has moved on since the gather that judged it ready.
const enqueueMutation = `mutation($id:ID!,$oid:GitObjectID){enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$oid}){mergeQueueEntry{position}}}`

// EnqueuePR adds one PR to the merge queue (gh exits non-zero when the mutation
// returns errors, e.g. the branch has no merge queue or the head moved).
func (a *App) EnqueuePR(c QueueCandidate) error {
	_, se, err := a.runGh("api", "graphql", "-f", "query="+enqueueMutation, "-f", "id="+c.NodeID, "-f", "oid="+c.HeadOid)
	if err != nil {
		if msg := strings.TrimSpace(se); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return nil
}

// NotifyEnqueued fires the OS notification for an enqueue attempt's outcome.
func (a *App) NotifyEnqueued(c QueueCandidate, err error) {
	subtitle := fmt.Sprintf("🚂 #%d added to the merge queue", c.Number)
	if err != nil {
		subtitle = fmt.Sprintf("⚠️ #%d could not join the merge queue", c.Number)
	}
	a.notify(Notification{Subtitle: subtitle, Message: c.Title, URL: c.URL, Group: "queue-" + itoa(c.Number)})
}
