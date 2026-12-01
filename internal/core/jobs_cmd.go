package core

import (
	"fmt"
	"strconv"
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
	switch j.State {
	case JobQueued, JobRunning:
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
		if beg {
			return "✉️ composed — approve to send"
		}
		if ci {
			return "🔧 fix ready to review"
		}
		if fb {
			return "💬 feedback addressed — ready to review"
		}
		return "📄 ready to review"
	case JobRetried:
		return "🔁 retried (unrelated)"
	case JobPushing:
		if beg {
			return "📤 sending"
		}
		return "⬆ pushing"
	case JobPushed:
		if beg {
			return "✅ sent"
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
	s := a.LoadJobs()
	jobs := s.List()
	if len(jobs) == 0 {
		fmt.Fprintln(a.Out, "No remediation jobs.")
		return 0
	}
	fmt.Fprintf(a.Out, "%-7s %-18s %s\n", "PR", "STATE", "DETAIL")
	for _, j := range jobs {
		detail := j.Summary
		if j.State == JobFailed && j.Error != "" {
			detail = j.Error
		} else if j.State == JobNeedsInput && j.Question != "" {
			detail = j.Question
		}
		fmt.Fprintf(a.Out, "#%-6d %-18s %s\n", j.Number, JobGlyph(j), detail)
		if j.State == JobReadyReview || j.State == JobNeedsInput {
			fmt.Fprintf(a.Out, "        steer/push it in `panopticon watch` on the Jobs tab · cancel: panopticon cancel %d\n", j.Number)
		}
	}
	return 0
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

// RunCancel implements `panopticon cancel <n>`.
func (a *App) RunCancel(args []string) int {
	n, ok := parseJobNumber(a, args, "cancel")
	if !ok {
		return 1
	}
	a.loadJobContext()
	s := a.LoadJobs()
	j, ok := s.Get(n)
	if !ok {
		fmt.Fprintf(a.Err, "panopticon cancel: no job for PR #%d\n", n)
		return 1
	}
	j = a.CancelJob(j)
	s.Put(j)
	_ = a.SaveJobs(s)
	fmt.Fprintf(a.Out, "panopticon: cancelled job for PR #%d (session teardown delegated)\n", n)
	return 0
}
