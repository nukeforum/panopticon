package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Stall-ticket upkeep: one ticket per stalled SELF PR, labelled with its reason codes,
// closed (resolved) as soon as the PR stops being stalled, and a new one filed if it
// stalls again. It is a port of agentbus's prstall (prstall/run.go) and keeps its ticket
// format, so the agents that work these tickets see no difference. Panopticon knows no
// ticket system here: it talks to a StallTicketStore (internal/agentbus is the one for
// agentbus's CLI), and only when the stall-tickets setting is on.

// StallComponent is the ticket component stall tickets are filed under; StallChannel is
// where new and re-stalled PRs are announced.
const (
	StallComponent = "pr-stalled"
	StallChannel   = "#pr-stalled"
)

// stallMaxBody keeps ticket bodies and posts under agentbus's default 4 KiB cap.
const stallMaxBody = 4000

// Notes on the tickets. The last one the store's service wrote says whether the PR was
// last seen stalled or active, so no state is kept outside the tickets.
const (
	stallNoteResumed = "no longer stalled"
	stallNoteRestall = "stalled again"
	// stallNoteResumedOld is how tickets prstall filed before 2026-12-16 say it.
	stallNoteResumedOld = "activity resumed"
)

// ErrStallStoreFull is what StallTicketStore.File returns when the store has no room:
// the PR is skipped this run and filed by a later one.
var ErrStallStoreFull = errors.New("stall ticket store is full")

// StallTicketStore is where stall tickets live. Every method acts as the store's own
// service (Service), which may only change tickets it filed.
type StallTicketStore interface {
	// Service is the name the store files and acts under; a ticket event or close by
	// it is the store's own.
	Service() string
	// Tickets returns every retained ticket the service filed in StallComponent, open or
	// closed, oldest first. It writes nothing.
	Tickets() ([]StallTicket, error)
	// File files a ticket for the user and returns its id (ErrStallStoreFull when full).
	File(t NewStallTicket) (int64, error)
	Label(id int64, labels []string) error
	Comment(id int64, text string) error
	// Close resolves an open ticket.
	Close(id int64, resolution string) error
	// Announce posts text to channel.
	Announce(channel, text string) error
}

// StallTicket is one ticket as the upkeep reads it.
type StallTicket struct {
	ID         int64
	Title      string
	Body       string    // as filed
	Open       bool      // not closed
	Closed     time.Time // when it closed; zero while open
	ClosedBy   string
	Resolution string
	Labels     []string
	History    []StallTicketEvent // oldest first
	Assignee   string             // who claimed it ("" if no one); stalled jobs read it
}

// StallTicketEvent is one entry in a ticket's history.
type StallTicketEvent struct {
	By, Note string
}

// NewStallTicket is a ticket to file. Its title is the body's first line.
type NewStallTicket struct {
	Kind, Component, Body string
	Labels                []string
}

// StallEntry is one SELF PR with its verdict.
type StallEntry struct {
	PR      StallPR
	Verdict StallVerdict
}

// AssessStalls judges every SELF PR the gather carried stall input for, in fact order.
// prev is the previous gather's verdicts by PR number (StalledFile.Verdicts), nil if none.
// A stacked PR's BasePR is the gathered PR whose branch it merges into.
func AssessStalls(facts Facts, prev map[int]StallVerdict, now time.Time, stall time.Duration) []StallEntry {
	var out []StallEntry
	byBranch := map[string]int{}
	for _, f := range facts.PRs {
		if f.Branch != "" {
			byBranch[f.Branch] = f.Number
		}
	}
	for _, f := range facts.PRs {
		if pr, ok := StallPRFor(f); ok {
			pr.Prev = prev[pr.Number]
			if pr.Base != pr.DefaultBranch {
				pr.BasePR = byBranch[pr.Base]
			}
			out = append(out, StallEntry{PR: pr, Verdict: AssessStall(pr, now, stall)})
		}
	}
	return out
}

// StallSyncOptions configure one upkeep run.
type StallSyncOptions struct {
	Repo   string        // owner/name
	Stall  time.Duration // the stall threshold, for the ticket body
	DryRun bool          // plan only: write nothing
	// State returns OPEN, CLOSED or MERGED for a PR that has a ticket but left the open
	// list.
	State func(number int) (string, error)
}

// StallAction is one thing a run did (or, in a dry run, would do).
type StallAction struct {
	Kind   string // file, restall, resumed, label, blockers, close, closed-episode, full
	PR     int
	Ticket int64 // 0 for a dry-run filing
	Text   string
	Labels []string // label: the ticket's new labels (the stall's reason codes)
}

// StallSyncReport summarizes a run.
type StallSyncReport struct {
	Open, Stalled int
	Automated     int // stalled PRs held only by scripts and review bots
	Actions       []StallAction
}

func (r StallSyncReport) count(kind string) int {
	n := 0
	for _, a := range r.Actions {
		if a.Kind == kind {
			n++
		}
	}
	return n
}

// Summary is the one log line per run.
func (r StallSyncReport) Summary() string {
	s := fmt.Sprintf("%d open, %d stalled (%d held only by scripts or bots): filed %d, re-stalled %d, resumed %d, closed %d",
		r.Open, r.Stalled, r.Automated, r.count("file"), r.count("restall"), r.count("resumed"), r.count("close"))
	if n := r.count("blockers"); n > 0 {
		s += fmt.Sprintf(", blockers updated %d", n)
	}
	if n := r.count("full"); n > 0 {
		s += fmt.Sprintf(", not filed (ticket store full) %d", n)
	}
	return s
}

// Changed reports whether the run changed (or would change) any ticket.
func (r StallSyncReport) Changed() bool {
	for _, a := range r.Actions {
		if a.Kind != "closed-episode" {
			return true
		}
	}
	return false
}

// stallShortRepo is the name part of owner/name, as used in ticket titles.
func stallShortRepo(repo string) string {
	_, name, ok := strings.Cut(repo, "/")
	if !ok {
		return repo
	}
	return name
}

var stallTitleRe = regexp.MustCompile(`^Stalled PR ([a-z0-9._-]+)#(\d+):`)

// stallTicketPR returns the PR number a stall ticket is about, or 0.
func stallTicketPR(t StallTicket, repo string) int {
	m := stallTitleRe.FindStringSubmatch(t.Title)
	if m == nil || m[1] != stallShortRepo(repo) {
		return 0
	}
	n, _ := strconv.Atoi(m[2])
	return n
}

// stallLastNote is the note of the newest event the service itself recorded.
func stallLastNote(t StallTicket, service string) string {
	for i := len(t.History) - 1; i >= 0; i-- {
		if e := t.History[i]; e.By == service {
			return e.Note
		}
	}
	return ""
}

// stallResumed reports whether the service's last word on t is that its PR stopped
// being stalled.
func stallResumed(t StallTicket, service string) bool {
	n := stallLastNote(t, service)
	return strings.HasPrefix(n, stallNoteResumed) || strings.HasPrefix(n, stallNoteResumedOld)
}

// stallClosedByResume reports whether the service closed t because its PR stopped being
// stalled. Unlike a close by the desk or the user (which parks the PR until new
// activity), that close must not stop the PR's next stall from being filed.
func stallClosedByResume(t StallTicket, service string) bool {
	return t.ClosedBy == service && strings.HasPrefix(t.Resolution, stallNoteResumed)
}

// SyncStallTickets brings the store's tickets in line with entries (the SELF PRs judged
// this gather; open is every open SELF PR number, drafts and PRs without a verdict
// included): one active ticket per stalled PR, closed (resolved) as soon as its PR no
// longer meets the stalled criteria or merges or closes. A PR that stalls again gets a
// new ticket. Every read happens before any write, so a failed read changes nothing.
func SyncStallTickets(store StallTicketStore, entries []StallEntry, open map[int]bool, o StallSyncOptions) (StallSyncReport, error) {
	var rep StallSyncReport
	service := store.Service()
	tickets, err := store.Tickets()
	if err != nil {
		return rep, err
	}
	active, lastClosed := map[int]StallTicket{}, map[int]StallTicket{}
	for _, t := range tickets {
		n := stallTicketPR(t, o.Repo)
		switch {
		case n == 0:
		case t.Open:
			active[n] = t
		case !t.Closed.IsZero() && (lastClosed[n].Closed.IsZero() || t.Closed.After(lastClosed[n].Closed)):
			lastClosed[n] = t
		}
	}

	type filing struct{ e StallEntry }
	var file []filing
	var actions []StallAction // everything but filings, in order
	// Tickets whose PR left the open list: ask GitHub why.
	var gone []int
	for n := range active {
		if !open[n] {
			gone = append(gone, n)
		}
	}
	sort.Ints(gone)
	for _, n := range gone {
		if o.State == nil {
			return rep, fmt.Errorf("stall tickets: no PR state lookup for #%d", n)
		}
		state, err := o.State(n)
		if err != nil {
			return rep, err
		}
		if state == "MERGED" || state == "CLOSED" {
			actions = append(actions, StallAction{Kind: "close", PR: n, Ticket: active[n].ID, Text: "PR " + strings.ToLower(state)})
		}
	}
	rep.Open = len(open)
	for _, e := range entries {
		pr, v := e.PR, e.Verdict
		if v.Stalled {
			rep.Stalled++
			if v.Automated {
				rep.Automated++
			}
		}
		if v.Unknown {
			// GitHub is still computing whether it can merge: decide next run, rather
			// than say "no longer stalled" now and "stalled again" then.
			continue
		}
		t, has := active[pr.Number]
		labels := stallLabels(v)
		if has && v.Stalled && !slices.Equal(t.Labels, labels) {
			actions = append(actions, StallAction{Kind: "label", PR: pr.Number, Ticket: t.ID,
				Text: "labels: " + strings.Join(labels, ", "), Labels: labels})
		}
		switch {
		case has && v.Stalled && stallResumed(t, service):
			actions = append(actions, StallAction{Kind: "restall", PR: pr.Number, Ticket: t.ID,
				Text: fmt.Sprintf("%s: quiet for %s; %s", stallNoteRestall, StallRound(v.Idle), strings.Join(StallCodes(v), ", "))})
		case has && !v.Stalled:
			actions = append(actions, StallAction{Kind: "resumed", PR: pr.Number, Ticket: t.ID, Text: stallNoteResumed + ": " + v.Skip})
		case !has && v.Stalled:
			if c, ok := lastClosed[pr.Number]; ok && !stallClosedByResume(c, service) && !c.Closed.Before(v.Since) {
				// Closed (by the desk, say) after this quiet spell began: don't re-file it.
				actions = append(actions, StallAction{Kind: "closed-episode", PR: pr.Number, Ticket: c.ID,
					Text: "ticket closed during this quiet spell; waiting for new activity"})
				continue
			}
			file = append(file, filing{e})
		}
		// Re-analysis: post the blockers again when they changed materially since the
		// ticket last carried them (after a "stalled again" note, so it reads in order).
		// Without blockers (their read failed) there is nothing to compare.
		if has && v.Stalled && len(v.Blockers) > 0 && stallBlockersChanged(t, service, v) {
			actions = append(actions, StallAction{Kind: "blockers", PR: pr.Number, Ticket: t.ID, Text: stallBlockersComment(v)})
		}
	}
	// File (and announce) PRs held only by scripts and review bots first: an agent can
	// clear those without waiting on a person. Then the most recently active.
	sort.SliceStable(file, func(i, j int) bool {
		a, b := file[i].e.Verdict, file[j].e.Verdict
		if a.Automated != b.Automated {
			return a.Automated
		}
		return a.Since.After(b.Since)
	})
	for _, a := range actions {
		if a.Kind != "closed-episode" && !o.DryRun {
			if err := applyStallAction(store, a, o.Repo); err != nil {
				return rep, err
			}
		}
		rep.Actions = append(rep.Actions, a)
	}
	for _, fl := range file {
		a := StallAction{Kind: "file", PR: fl.e.PR.Number, Text: stallTicketTitle(o.Repo, fl.e.PR), Labels: stallLabels(fl.e.Verdict)}
		if !o.DryRun {
			id, err := store.File(NewStallTicket{Kind: "review", Component: StallComponent,
				Body: StallTicketBody(o.Repo, o.Stall, fl.e), Labels: a.Labels})
			if errors.Is(err, ErrStallStoreFull) {
				// The store's cap is the only limit: the rest wait for room and are filed
				// by a later run.
				rep.Actions = append(rep.Actions, StallAction{Kind: "full", PR: fl.e.PR.Number, Text: a.Text + " (ticket store full)"})
				continue
			}
			if err != nil {
				return rep, err
			}
			a.Ticket = id
			if err := store.Announce(StallChannel, stallAnnouncement(o.Repo, fl.e, id)); err != nil {
				return rep, err
			}
		}
		rep.Actions = append(rep.Actions, a)
	}
	return rep, nil
}

func applyStallAction(store StallTicketStore, a StallAction, repo string) error {
	switch a.Kind {
	case "close", "resumed":
		return store.Close(a.Ticket, a.Text)
	case "label":
		return store.Label(a.Ticket, a.Labels)
	case "blockers":
		return store.Comment(a.Ticket, a.Text)
	case "restall":
		if err := store.Comment(a.Ticket, a.Text); err != nil {
			return err
		}
		return store.Announce(StallChannel, stallClip(fmt.Sprintf("stalled again: %s#%d (ticket #%d): %s", stallShortRepo(repo), a.PR, a.Ticket, a.Text)))
	}
	return fmt.Errorf("unknown stall action %q", a.Kind)
}

// stallLabels are a stalled PR's ticket labels: its reason codes, once each and sorted,
// as agentbus stores them, so its dashboard can filter by reason.
func stallLabels(v StallVerdict) []string {
	out := []string{}
	for _, r := range v.Reasons {
		if !slices.Contains(out, r.Code) {
			out = append(out, r.Code)
		}
	}
	sort.Strings(out)
	return out
}

func stallTicketTitle(repo string, pr StallPR) string {
	return fmt.Sprintf("Stalled PR %s#%d: %s", stallShortRepo(repo), pr.Number, pr.Title)
}

// StallTriageDirective is the first step for whoever triages a stall ticket, the same on
// every one (the user's directive; pipeline issues left out, the user's rule). It comes
// before the reasons so clipping a long body never cuts it. It is prstall's, naming
// panopticon as the one that keeps the ticket (nothing parses that wording).
const StallTriageDirective = "Triage first: identify every thing that has held this PR up " +
	"(unanswered reviews or comments, missing approvals, blocking bot reviews such as Danger, unanswered pings, " +
	"design or product decisions, stacked or blocked-by PRs) and itemize them in a comment " +
	"on this ticket, each with who or what it waits on and since when. " +
	"CI failures are never a stall cause, and neither are other pipeline issues such as merge conflicts or the merge queue: " +
	"panopticon handles and surfaces those, so don't list them. Panopticon closes this ticket as soon as the PR no longer meets " +
	"the stalled criteria (red CI, a conflict, new activity, mergeable) or merges or closes, and files a new one if it stalls again."

// StallTicketBody is a stall ticket's body: prstall's format, naming panopticon.
func StallTicketBody(repo string, stall time.Duration, e StallEntry) string {
	var s strings.Builder
	v := e.Verdict
	fmt.Fprintln(&s, stallTicketTitle(repo, e.PR))
	fmt.Fprintln(&s, e.PR.URL)
	fmt.Fprintf(&s, "CI green at %s; quiet since %s (%s, threshold %s): no commits, comments or reviews since.\n",
		v.CIDone.Local().Format("2006-01-02 15:04 MST"), v.Since.Local().Format("2006-01-02 15:04 MST"), StallRound(v.Idle), StallRound(stall))
	if v.Automated {
		fmt.Fprintln(&s, "Held only by scripts and review bots: nothing here waits on a person.")
	}
	fmt.Fprintln(&s, StallTriageDirective)
	fmt.Fprintln(&s, "Why it may be held (panopticon's read, a starting point for triage):")
	for _, r := range v.Reasons {
		fmt.Fprintf(&s, "- %s\n", r.Text)
	}
	stallBlockersSection(&s, v)
	fmt.Fprintln(&s, "To help it move: handle the points above (reply, fix, re-trigger a review bot). Don't approve, merge or dismiss reviews without the user's OK.")
	fmt.Fprint(&s, "Filed by panopticon, which closes this ticket as soon as the PR is no longer stalled, or merges or closes.")
	return stallClip(s.String()) // the title line and URL come first, so they survive
}

// stallBlockersSection writes v's blockers into a ticket body or comment: their key
// (StallBlockersKey), then who must do what, since when, which threads and reviews, and
// whether an agent session can act.
func stallBlockersSection(s *strings.Builder, v StallVerdict) {
	if len(v.Blockers) == 0 {
		return
	}
	fmt.Fprintf(s, "%s%s\n", stallKeyPrefix, StallBlockersKey(v))
	if v.Actionable() {
		fmt.Fprintln(s, "Blockers (an agent session can act on those marked [agent]; [draft] = it drafts a post for the user's OK):")
	} else {
		fmt.Fprintln(s, "Blockers (all wait on people: nothing for an agent session to do):")
	}
	for _, g := range StallBlockerGroups(v) {
		fmt.Fprintln(s, stallBlockerLine(g, true))
	}
}

// stallBlockerLine is one grouped blocker as the ticket lists it, with or without its
// since.
func stallBlockerLine(g StallBlockerGroup, since bool) string {
	var s strings.Builder
	fmt.Fprintf(&s, "- %s", g.Short())
	var at []string
	if since && !g.Since.IsZero() {
		at = append(at, "since "+g.Since.Local().Format("2006-01-02 15:04 MST"))
	}
	if len(g.Threads) > 0 {
		at = append(at, "thread "+strings.Join(g.Threads, " "))
	}
	if g.Review != "" {
		at = append(at, "review "+g.Review)
	}
	if len(at) > 0 {
		fmt.Fprintf(&s, " (%s)", strings.Join(at, "; "))
	}
	switch {
	case g.Draft:
		fmt.Fprint(&s, " [agent][draft]")
	case g.Actionable:
		fmt.Fprint(&s, " [agent]")
	}
	return s.String()
}

// stallKeyPrefix starts the line that records which blockers a ticket body or comment
// lists, so a later run (or a restarted panopticon) knows what the ticket last said.
const stallKeyPrefix = "Blockers key: "

var stallKeyRe = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(stallKeyPrefix) + `([0-9a-f]{12})\b`)

// StallBlockersKey identifies v's blockers by what matters to whoever works the ticket:
// the set of their class, code, who, thread and review ids, and whether an agent can
// act. Their since, what text and order don't change it.
func StallBlockersKey(v StallVerdict) string {
	items := make([]string, 0, len(v.Blockers))
	for _, b := range v.Blockers {
		items = append(items, strings.Join([]string{b.Class, b.Code, b.Who, b.Thread, b.Review, strconv.FormatBool(b.Actionable)}, "\x1f"))
	}
	sort.Strings(items)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(items), "\n")))
	return hex.EncodeToString(sum[:6])
}

// stallBlockersChanged reports whether v's blockers differ from what ticket t last
// listed: the key of the service's newest comment that has one, else of its body. A
// body filed before keys existed is compared line by line without the since times;
// one with no blockers section at all differs.
func stallBlockersChanged(t StallTicket, service string, v StallVerdict) bool {
	key := StallBlockersKey(v)
	for i := len(t.History) - 1; i >= 0; i-- {
		if e := t.History[i]; e.By == service {
			if m := stallKeyRe.FindStringSubmatch(e.Note); m != nil {
				return m[1] != key
			}
		}
	}
	if m := stallKeyRe.FindStringSubmatch(t.Body); m != nil {
		return m[1] != key
	}
	listed, ok := stallListedBlockers(t.Body)
	if !ok {
		return true
	}
	var now []string
	for _, g := range StallBlockerGroups(v) {
		now = append(now, stallBlockerLine(g, false))
	}
	return !slices.Equal(listed, now)
}

var (
	stallSinceItemRe = regexp.MustCompile(`\(since [^;)]*(?:; )?`)
	stallEmptyParRe  = regexp.MustCompile(` \(\)`)
)

// stallListedBlockers are the blocker lines of a body filed before keys existed, without
// their since times; false when it has no blockers section.
func stallListedBlockers(body string) ([]string, bool) {
	var out []string
	in := false
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "Blockers ("):
			in = true
		case in && strings.HasPrefix(line, "- "):
			out = append(out, stallEmptyParRe.ReplaceAllString(stallSinceItemRe.ReplaceAllString(line, "("), ""))
		case in:
			return out, true
		}
	}
	return out, in
}

// stallBlockersComment is the ticket comment that re-lists v's blockers after they
// changed.
func stallBlockersComment(v StallVerdict) string {
	var s strings.Builder
	fmt.Fprintln(&s, "blockers changed (panopticon's new read; it replaces the earlier list):")
	stallBlockersSection(&s, v)
	return stallClip(strings.TrimRight(s.String(), "\n"))
}

// stallClip keeps s within stallMaxBody bytes, cutting on a character boundary.
func stallClip(s string) string {
	if len(s) <= stallMaxBody {
		return s
	}
	s = s[:stallMaxBody-len("…")]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}

func stallAnnouncement(repo string, e StallEntry, id int64) string {
	return stallClip(fmt.Sprintf("stalled PR %s#%d (ticket #%d), quiet %s [%s]: %s", stallShortRepo(repo), e.PR.Number, id,
		StallRound(e.Verdict.Idle), strings.Join(StallCodes(e.Verdict), ", "), e.PR.Title))
}
