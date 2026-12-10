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

// RecordMergedTickets is poll's half of the ticketing flow: poll (cron) runs no ticket
// work, which happens in watch only, but a merge it detects is gone from state.json once
// it prunes it, so the next watch could never see it. Recording it with the active
// provider lets that watch's Resume run the work. It starts the provider only when there
// is a merge to record, and returns the provider's message.
func (a *App) RecordMergedTickets(merged []DispRec) (string, error) {
	if len(merged) == 0 {
		return "", nil
	}
	p, err := a.StartTicketing(a.Ticketing.Active())
	if err != nil || p == nil {
		return "", err
	}
	defer p.Close()
	o, err := p.Record(TicketPRs(merged))
	if err != nil {
		return "", fmt.Errorf("%s: %w", p.Title(), err)
	}
	return o.Message, nil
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
