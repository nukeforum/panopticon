package core

import "time"

// jobprs.go finds the jobs whose PR is merged or closed, so watch can clear their records
// (JobStore.ClearEnded). A PR missing from the gather proves nothing: only GitHub's own
// answer about that PR does. Each answer is kept in memory for as long as it can be
// trusted, so a job does not cost a lookup on every collect.

const (
	// jobPROpenRecheck is how long an unlisted PR that GitHub said is open (a re-reviewed
	// PR can be) is taken to be open.
	jobPROpenRecheck = 30 * time.Minute
	// jobPRRetry is the wait after a failed lookup. It doubles with each further failure
	// in a row, jobPRRetryDoublings times at most.
	jobPRRetry          = 5 * time.Minute
	jobPRRetryDoublings = 4
)

// JobPR is GitHub's last answer about the PR of a job that the gather did not list.
type JobPR struct {
	State string    // PRState's answer: OPEN, CLOSED or MERGED; "" when the lookup failed
	Fails int       // failed lookups in a row
	Next  time.Time // when to ask again (OPEN and failed ones; see JobPRs)
}

// Ended is "merged" or "closed" when GitHub said so, else "".
func (p JobPR) Ended() string {
	switch p.State {
	case "MERGED":
		return "merged"
	case "CLOSED":
		return "closed"
	}
	return ""
}

// JobPRs returns what is known about the PRs of jobs (PR numbers) after a successful
// gather that listed the open PRs listed and resolved mc (ComputeMergedClosed). A listed
// PR is open and gets no entry, which also drops an old answer once a PR is reopened. An
// unlisted one is taken from mc, or asked for (PRState), but not on every gather: MERGED
// is final and never asked again, OPEN is asked again after jobPROpenRecheck, and a failed
// lookup backs off. CLOSED is asked again each time, because a closed PR can be reopened;
// that costs little, since its job is cleared at once unless its session is working. It
// calls gh, so it must run off the UI thread; prev is not modified.
func (a *App) JobPRs(jobs []int, listed []PRFact, mc []DispRec, prev map[int]JobPR, now time.Time) map[int]JobPR {
	open := map[int]bool{}
	for _, p := range listed {
		open[p.Number] = true
	}
	resolved := map[int]string{}
	for _, d := range mc {
		switch d.Disposition {
		case "merged":
			resolved[d.Number] = "MERGED"
		case "closed":
			resolved[d.Number] = "CLOSED"
		}
	}
	out := map[int]JobPR{}
	for _, n := range jobs {
		if n <= 0 || open[n] {
			continue
		}
		if s := resolved[n]; s != "" {
			out[n] = JobPR{State: s}
			continue
		}
		p, known := prev[n]
		if known && (p.State == "MERGED" || (p.State != "CLOSED" && now.Before(p.Next))) {
			out[n] = p
			continue
		}
		state, err := a.PRState(n)
		if err != nil {
			wait := jobPRRetry << min(p.Fails, jobPRRetryDoublings)
			out[n] = JobPR{Fails: p.Fails + 1, Next: now.Add(wait)}
			continue
		}
		out[n] = JobPR{State: state, Next: now.Add(jobPROpenRecheck)}
	}
	return out
}
