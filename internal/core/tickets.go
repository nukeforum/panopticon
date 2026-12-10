package core

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"panopticon/ticketing"
)

// tickets.go connects panopticon to its ticketing provider (package ticketing): what
// happens to the ticket behind a SELF PR once it merges. Panopticon knows no ticketing
// system. It reports each merged SELF PR to the active provider, which keeps its own
// state; watch's tickets panel (J, ../tui/tickets.go) shows the provider's items and
// runs its work. config.json's ticketing object picks the provider (App.Ticketing).

// MergedSelf keeps the dispositions that are SELF PRs which merged (not closed). SELF
// comes from the PR's last stored record: a dropped PR is no longer in the live facts.
func MergedSelf(mc []DispRec, stored PriorState) []DispRec {
	var out []DispRec
	for _, d := range mc {
		if d.Disposition == "merged" && stored[itoa(d.Number)].AuthoredByMe {
			out = append(out, d)
		}
	}
	return out
}

// TicketPRs is merged dispositions as a ticketing provider takes them.
func TicketPRs(merged []DispRec) []ticketing.MergedPR {
	out := make([]ticketing.MergedPR, 0, len(merged))
	for _, d := range merged {
		out = append(out, ticketing.MergedPR{Number: d.Number, Title: d.Title, URL: d.URL, Base: d.Base})
	}
	return out
}

// TicketingEnv is what a ticketing provider is told when it opens.
func (a *App) TicketingEnv() ticketing.Env {
	return ticketing.Env{StateDir: a.Dir, CloneDir: a.cloneDir(), Repo: a.Repo, BaseBranch: a.BaseBranch, Debug: a.Debug}
}

// StartTicketing opens the provider for choice (nil for off). See ticketing.Start.
func (a *App) StartTicketing(choice string) (ticketing.Provider, error) {
	return ticketing.Start(choice, a.Ticketing, a.TicketingEnv(), SelfPath)
}

// TicketQueue is tickets-pending.json: merged SELF PRs the ticketing provider has not
// taken yet, because it did not start or its Record failed. A merge is gone from
// state.json once it is pruned, so it waits here, and the next poll or watch records it
// before anything else (RecordTickets). A broken provider so holds back no other state.
type TicketQueue struct {
	PRs []ticketing.MergedPR `json:"prs"`
}

// LoadTicketQueue reads the queue (absent = empty; CheckStores refuses a corrupt one at
// startup).
func (a *App) LoadTicketQueue() *TicketQueue {
	q := &TicketQueue{}
	if b, err := os.ReadFile(a.TicketQueuePath); err == nil {
		_ = json.Unmarshal(b, q)
	}
	return q
}

// saveTicketQueue persists the queue; an empty one removes the file.
func (a *App) saveTicketQueue(q *TicketQueue) error {
	if len(q.PRs) == 0 {
		if err := os.Remove(a.TicketQueuePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(q, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(a.TicketQueuePath, append(b, '\n'))
}

// TicketsResult is what RecordTickets did with the merges.
type TicketsResult struct {
	Outcome ticketing.Outcome // the provider's, when it took them
	Queued  int               // merges left in tickets-pending.json for the next try (0 = taken)
	Why     error             // why they were left there
}

// RecordTickets hands the queued merges and prs to p, the active provider, and empties
// the queue. If the provider did not start (startErr) or Record fails, every one of them
// is queued for the next try instead, and the result says why. With ticketing off (p and
// startErr nil) nothing is recorded and the queue is left as it is. The error is for a
// queue that cannot be read back or written: then the merges are in danger, and the
// caller must keep them some other way.
func (a *App) RecordTickets(p ticketing.Provider, startErr error, prs []ticketing.MergedPR) (TicketsResult, error) {
	q := a.LoadTicketQueue()
	all := append([]ticketing.MergedPR{}, q.PRs...)
	have := map[int]bool{}
	for _, pr := range all {
		have[pr.Number] = true
	}
	for _, pr := range prs {
		if !have[pr.Number] {
			have[pr.Number] = true
			all = append(all, pr)
		}
	}
	if len(all) == 0 || (p == nil && startErr == nil) {
		return TicketsResult{}, nil
	}
	why := startErr
	var o ticketing.Outcome
	if why == nil {
		if o, why = p.Record(all); why != nil {
			why = fmt.Errorf("%s: %w", p.Title(), why)
		}
	}
	if why == nil {
		if len(q.PRs) > 0 {
			if err := a.saveTicketQueue(&TicketQueue{}); err != nil {
				return TicketsResult{Outcome: o}, fmt.Errorf("could not empty %s: %w", a.TicketQueuePath, err)
			}
		}
		return TicketsResult{Outcome: o}, nil
	}
	if err := a.saveTicketQueue(&TicketQueue{PRs: all}); err != nil {
		return TicketsResult{}, fmt.Errorf("%v, and queuing them in %s failed: %w", why, a.TicketQueuePath, err)
	}
	return TicketsResult{Queued: len(all), Why: why}, nil
}

// RecordMergedTickets is poll's half of the ticketing flow: poll (cron) runs no ticket
// work, which happens in watch only, but a merge it detects is gone from state.json once
// it prunes it, so the next watch could never see it. Recording it with the active
// provider (RecordTickets) lets that watch's Resume run the work. It starts the provider
// only when there is a merge to record, new or queued.
func (a *App) RecordMergedTickets(merged []DispRec) (TicketsResult, error) {
	prs := TicketPRs(merged)
	if len(prs) == 0 && len(a.LoadTicketQueue().PRs) == 0 {
		return TicketsResult{}, nil
	}
	p, err := a.StartTicketing(a.Ticketing.Active())
	if p != nil {
		defer p.Close()
	}
	return a.RecordTickets(p, err, prs)
}

// SetTicketingOptions stores a provider's options (an Outcome's Options) in App.Ticketing.
func (a *App) SetTicketingOptions(name string, options json.RawMessage) {
	if a.Ticketing.Options == nil {
		a.Ticketing.Options = map[string]json.RawMessage{}
	}
	a.Ticketing.Options[name] = options
}

// SaveTicketing persists App.Ticketing to config.json, leaving the rest as it is.
func (a *App) SaveTicketing() error {
	c := a.ReadFullConfig()
	spec := a.Ticketing
	c.Ticketing = &spec
	return a.WriteFullConfig(c)
}

// legacyConfigKeys are config.json keys panopticon read before ticketing moved to a
// provider. One left behind would otherwise be ignored without a word.
var legacyConfigKeys = []string{"jiraSite", "jiraApproval", "versionFiles"}

// legacyConfigErr refuses a config.json that still has a pre-ticketing key.
func (a *App) legacyConfigErr() error {
	b, err := os.ReadFile(a.ConfigPath)
	if err != nil {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil // CheckStores reports a corrupt config.json
	}
	var found []string
	for _, k := range legacyConfigKeys {
		if _, ok := raw[k]; ok {
			found = append(found, k)
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.Strings(found)
	return fmt.Errorf("config.json: %s no longer read: ticket updates moved to a ticketing provider. "+
		"Move them into the provider's options (ticketing.options.<provider>) and remove them", strings.Join(found, ", "))
}
