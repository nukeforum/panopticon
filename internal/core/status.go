package core

import (
	"math"
	"time"
)

// status.go decides the settings-aware part of a PR row: what panopticon will do about
// the PR given the enabled settings, rather than only GitHub's raw state. An approved,
// clean PR that auto-queue will send reads as queued, not as waiting for you; a PR with
// a conflict reads as a pending job when autofix will take it, and as yours when it
// will not. The TUI renders RowStatus and decides nothing itself.

// RowStatus is the settings-aware part of a PR row's status cluster.
type RowStatus struct {
	// Merge is the merge slot: 🚂 when the PR is in the merge queue or auto-queue is
	// adding it, else the row's merge-state glyph (Row.Merge).
	Merge string
	// Next is what happens next, shown where a job tag goes when the PR has no job:
	// "⏳ …" panopticon starts a job once a slot or the worktree is free, "👉 …" the
	// next step is yours (panopticon will not take it), "" nothing is due or it waits
	// on someone else.
	Next string
}

// The next-step tags. A ⏳ tag names the job panopticon will start; a 👉 tag names
// what is left for you.
const (
	NextQueue         = "👉 queue it"           // approved and clean, auto-queue will not send it
	NextMerge         = "👉 merge it"           // approved and clean, on a base other than the base branch
	NextDropped       = "👉 dropped from queue" // auto-queue added this commit; GitHub took it out
	NextEnqueueFailed = "👉 enqueue failed"     // the last enqueue of this commit failed (retried after a backoff)
)

var (
	pendingTag = map[string]string{
		"rebase":   "⏳ rebase pending",
		"ci":       "⏳ CI triage pending",
		"feedback": "⏳ feedback job pending",
		"stalled":  "⏳ stall job pending",
		"review":   "⏳ re-review pending",
	}
	yoursTag = map[string]string{
		"rebase":   "👉 rebase",
		"ci":       "👉 fix CI",
		"feedback": "👉 address feedback",
	}
)

// SignalKind is the job kind a SELF PR's state calls for, in EligibleJobs' priority:
// "rebase" (DIRTY) > "ci" (failing checks) > "feedback" (changes requested or waiting
// feedback) > "stalled" (stalled with actionable blockers), or "" when none. A stalled
// PR has no 👉 tag: its ⌛ line already says who must act.
func (rm RenderModel) SignalKind(n int) string {
	for _, d := range rm.DirtySelf {
		if d == n {
			return "rebase"
		}
	}
	for _, cf := range rm.CIFailures {
		if cf.Number == n {
			return "ci"
		}
	}
	for _, f := range rm.FeedbackSelf {
		if f == n {
			return "feedback"
		}
	}
	for _, c := range rm.StalledSelf {
		if c.Number == n {
			return "stalled"
		}
	}
	return ""
}

// RowStatuses is the settings-aware status of every SELF row and 🔁 row in rm, keyed
// by PR number. It reads the settings (AutoFix, AutoQueue, BaseBranch) and asks the
// same eligibility code that dispatches jobs and enqueues PRs, with the job cap and
// worktree leases lifted: a PR that would get a job but for those shows ⏳.
//
//   - Merge queue: a PR in the queue shows 🚂. An approved, CLEAN, non-draft PR with
//     no failing check shows 🚂 when auto-queue is on, it targets the base branch, it
//     is not held, its head commit is known and the attempt log does not rule it out (or the attempt was made
//     after the last gather started); else 👉 queue it (👉 merge it off the base
//     branch), 👉 dropped from queue, or 👉 enqueue failed. With an active job
//     (HasActiveJob) on the base branch it keeps its merge glyph and gets no queue tag:
//     auto-queue waits for the job, and the row shows the job's tag. The same goes for
//     a job that ended after rm's gather started (endedSince).
//   - Jobs, only for a PR with no job record (a job shows its own tag) and not a draft
//     (a draft is the user's work in progress): ⏳ <kind> pending when EligibleJobs
//     would start one, else 👉 <step> when the PR's state calls for a job panopticon
//     will not start (autofix off, held, or a cleared job holding it off). Neither when
//     the PR's last job ended after rm's gather started: the state is from before that
//     job's work, and the next gather decides.
//
// held is the explicit hold set; jobs and queue are the live stores.
func (a *App) RowStatuses(rm RenderModel, jobs *JobStore, queue *QueueStore, held map[int]bool, now time.Time) map[int]RowStatus {
	due := map[int]string{}
	for _, in := range a.eligibleJobs(rm, jobs, held, nil, nil, now, math.MaxInt) {
		due[in.Number] = in.Kind
	}
	out := make(map[int]RowStatus, len(rm.Table1)+len(rm.Commits))
	for _, r := range rm.Table1 {
		st := RowStatus{Merge: r.Merge}
		outdated := jobs.endedSince(r.Number, rm.GeneratedAt)
		if r.InMergeQueue {
			st.Merge = "🚂"
		} else if r.RD == "APPROVED" && r.MS == "CLEAN" && !r.Failing && !r.Draft {
			switch {
			case r.Base != a.BaseBranch:
				st.Next = NextMerge
			case jobs.HasActiveJob(r.Number) || outdated:
				// Auto-queue waits for the job, or for the first gather after it
				// (EligibleEnqueue); the row shows the job's tag, if it has one.
			case !a.AutoQueue || held[r.Number] || r.HeadOid == "":
				// (No head commit: a stub gather; auto-queue can't send it, see queueReady.)
				st.Next = NextQueue
			default:
				switch queue.outlook(r.Number, r.HeadOid, rm.GeneratedAt, now) {
				case queueDue, queueAdded:
					st.Merge = "🚂"
				case queueDropped:
					st.Next = NextDropped
				case queueFailed:
					st.Next = NextEnqueueFailed
				}
			}
		}
		if _, hasJob := jobs.Get(r.Number); st.Next == "" && !hasJob && !r.Draft && !outdated {
			if k, ok := due[r.Number]; ok {
				st.Next = pendingTag[k]
			} else if k := rm.SignalKind(r.Number); k != "" {
				st.Next = yoursTag[k]
			}
		}
		out[r.Number] = st
	}
	// A 🔁 row is the user's to re-review by definition; it only says so when
	// auto-review would start the re-review were a slot free.
	for _, r := range rm.Commits {
		if _, hasJob := jobs.Get(r.Number); !hasJob && due[r.Number] == "review" {
			out[r.Number] = RowStatus{Next: pendingTag["review"]}
		}
	}
	return out
}
