package core

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// loadJobContext fills Repo/ClonePath from config.json when not already set, so
// the non-TUI job subcommands can push/clean up.
func (a *App) loadJobContext() {
	_, repo, clone := a.ReadConfig()
	if a.Repo == "" {
		a.Repo = repo
		a.RepoDisp = repo
	}
	if a.ClonePath == "" {
		a.ClonePath = clone
	}
}

// JobGlyph maps a job (kind + state) to its compact inline tag.
func JobGlyph(j Job) string {
	ci := j.Kind == "ci"
	beg := j.Kind == "beg"
	fb := j.Kind == "feedback"
	rv := j.Kind == "review"
	st := j.Kind == "stalled"
	switch j.State {
	case JobQueued, JobRunning:
		if rv {
			return "🔎 re-reviewing"
		}
		if st {
			return "🧭 resolving stall"
		}
		if beg {
			return "✍ composing"
		}
		if ci {
			return "🔬 triaging"
		}
		if fb {
			return "💬 addressing feedback"
		}
		return "🔧 rebasing"
	case JobNeedsInput:
		return "⏸ needs input"
	case JobReadyReview:
		if rv {
			return "📄 review ready to post"
		}
		if beg {
			return "✉️ composed — approve to send"
		}
		if ci {
			return "📄 fix ready to review"
		}
		if fb {
			return "📄 feedback addressed — ready to review"
		}
		if st {
			return "📄 stall work ready to review"
		}
		return "📄 ready to review"
	case JobRetried:
		return "🔄 retried (unrelated)"
	case JobPushing:
		if beg {
			return "📤 sending"
		}
		return "⬆ pushing"
	case JobPushed:
		if beg {
			return "✅ sent"
		}
		if rv {
			return "✅ review posted"
		}
		return "✅ pushed"
	case JobNoop:
		return "✅ nothing to do"
	case JobFailed:
		return "⚠ failed"
	case JobCancelled:
		return "✖ cancelled"
	}
	return ""
}

// RunJobsList implements `panopticon jobs`.
func (a *App) RunJobsList(args []string) int {
	if err := a.CheckStores(); err != nil {
		return a.die("jobs: " + err.Error())
	}
	defer a.printPlaybookBehind()
	s := a.LoadJobs()
	jobs := s.List()
	if len(jobs) == 0 {
		fmt.Fprintln(a.Out, "No remediation jobs.")
		a.printRexOrphans(s)
		return 0
	}
	defer a.printRexOrphans(s)
	fmt.Fprintf(a.Out, "%-7s %-18s %s\n", "PR", "STATE", "DETAIL")
	for _, j := range jobs {
		detail := j.Summary
		if j.State == JobFailed && j.Error != "" {
			detail = j.Error
		} else if j.State == JobNeedsInput && j.Question != "" {
			detail = j.Question
		}
		fmt.Fprintf(a.Out, "#%-6d %-18s %s\n", j.Number, JobGlyph(j), detail)
		for _, w := range j.WaitingOn {
			fmt.Fprintf(a.Out, "        waiting on %s\n", w.Line())
		}
		if j.State == JobReadyReview || j.State == JobNeedsInput {
			fmt.Fprintf(a.Out, "        steer/push it in `panopticon watch` on the Jobs tab · cancel: panopticon cancel %d\n", j.Number)
		}
	}
	return 0
}

// printPlaybookBehind says so when the user's edited stalled playbook wasn't edited from
// the version this binary ships (StalledPlaybookBehind).
func (a *App) printPlaybookBehind() {
	behind, err := a.StalledPlaybookBehind()
	if err != nil {
		fmt.Fprintf(a.Out, "\nStalled playbook: %s\n", err)
	} else if behind {
		fmt.Fprintf(a.Out, "\nYour edited stalled playbook is not based on the shipped version: %s\n"+
			"        to update it, move it aside; the next stalled or ci job writes the shipped one, and your edits can go into that\n", a.StalledPlaybookPath())
	}
}

// printRexOrphans lists the Rex tabs that outlived their job record (JobStore.RexOrphans),
// which watch keeps trying to close.
func (a *App) printRexOrphans(s *JobStore) {
	if len(s.RexOrphans) == 0 {
		return
	}
	fmt.Fprintf(a.Out, "\nRex tabs left open by cleared or replaced jobs (watch keeps closing them):\n")
	for _, o := range s.RexOrphans {
		fmt.Fprintf(a.Out, "#%-6d %s block %s", o.Number, o.Kind, o.RexBlockID)
		if o.RexSession != "" {
			fmt.Fprintf(a.Out, " in %s", o.RexSession)
		}
		fmt.Fprintf(a.Out, " — %s", o.Why)
		if o.Workspace != "" {
			fmt.Fprintf(a.Out, "; worktree %s", o.Workspace)
		}
		fmt.Fprintln(a.Out)
		if o.Error != "" {
			fmt.Fprintf(a.Out, "        last close failed %s: %s\n", o.FailedAt, o.Error)
		}
	}
}

func parseJobNumber(a *App, args []string, verb string) (int, bool) {
	if len(args) == 0 {
		fmt.Fprintf(a.Err, "panopticon %s: missing PR number\n", verb)
		return 0, false
	}
	n, err := strconv.Atoi(args[0])
	if err != nil {
		fmt.Fprintf(a.Err, "panopticon %s: invalid PR number %q\n", verb, args[0])
		return 0, false
	}
	return n, true
}

// RunCancel implements `panopticon cancel <n>`. With no other panopticon running it
// updates jobs.json directly (under the directory lock). With a watch running, watch
// owns jobs.json and the live session, so the cancel is handed to it as a request and
// this waits for watch to apply it. A short-lived poll/start holder is waited out.
func (a *App) RunCancel(args []string) int {
	n, ok := parseJobNumber(a, args, "cancel")
	if !ok {
		return 1
	}
	if err := a.CheckStores(); err != nil {
		return a.die("cancel: " + err.Error())
	}
	a.loadJobContext()
	if _, ok := a.LoadJobs().Get(n); !ok {
		fmt.Fprintf(a.Err, "panopticon cancel: no job for PR #%d\n", n)
		return 1
	}

	deadline := time.Now().Add(cancelLockTimeout)
	for {
		lock, err := a.TryLock("cancel")
		if err == nil {
			defer lock.Release()
			break
		}
		var le *LockedError
		if !errors.As(err, &le) {
			return a.die("cancel: could not lock " + a.Dir + ": " + err.Error())
		}
		if le.Mode == "watch" {
			return a.cancelViaWatch(n, le.PID)
		}
		if time.Now().After(deadline) {
			return a.die("cancel: " + le.Error() + " — try again when it finishes")
		}
		time.Sleep(cancelPollEvery)
	}

	s := a.LoadJobs()
	j, ok := s.Get(n)
	if !ok {
		fmt.Fprintf(a.Err, "panopticon cancel: no job for PR #%d\n", n)
		return 1
	}
	s.Put(a.CancelJob(j))
	if err := a.SaveJobs(s); err != nil {
		return a.die("cancel: could not save jobs: " + err.Error())
	}
	fmt.Fprintf(a.Out, "panopticon: cancelled job for PR #%d\n", n)
	return 0
}

// cancelViaWatch hands the cancel to the running watch and waits for it to apply it.
func (a *App) cancelViaWatch(n, pid int) int {
	if err := a.RequestCancel(n); err != nil {
		return a.die("cancel: could not write request: " + err.Error())
	}
	deadline := time.Now().Add(cancelAckTimeout)
	for a.CancelRequestPending(n) {
		if time.Now().After(deadline) {
			fmt.Fprintf(a.Err, "panopticon cancel: request for PR #%d queued, but watch (pid %d) has not applied it after %s — it will on its next tick\n",
				n, pid, cancelAckTimeout)
			return 1
		}
		time.Sleep(cancelPollEvery)
	}
	fmt.Fprintf(a.Out, "panopticon: cancelled job for PR #%d (applied by watch, pid %d — its session was stopped)\n", n, pid)
	return 0
}
