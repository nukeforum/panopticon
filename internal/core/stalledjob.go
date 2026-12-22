package core

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The "stalled" job kind: stage 2 of resolving stalled PRs. Stage 1 (stallblockers.go)
// classifies what holds a stalled PR, deterministically; when some blocker gives an agent
// work (StallVerdict.Actionable, drafts included), watch starts an interactive session
// for it, after every other SELF kind (rebase > ci > feedback > stalled). The session
// follows a playbook file under $PANOPTICON_DIR/playbooks and the user's agentbus rules,
// claims the PR's prstall ticket while it runs, and reports who the PR then waits on
// (WaitingOn). Executable decisions are stage 3.

// Defaults of the stalled job's review-bot verification (the user's decision): after
// asking CodeRabbit, wait up to an hour for its reply, and run at most three rounds.
const (
	DefaultStallBotWait   = time.Hour
	DefaultStallBotRounds = 3
)

// stallBotConfig reads config.json's stallBotWait and stallBotRounds, defaulting unset
// ones. An unusable value is an error (main refuses to start on it), with the defaults.
func stallBotConfig(c Config) (time.Duration, int, error) {
	wait, rounds := DefaultStallBotWait, DefaultStallBotRounds
	if c.StallBotWait != "" {
		d, err := time.ParseDuration(c.StallBotWait)
		if err != nil || d <= 0 {
			return DefaultStallBotWait, DefaultStallBotRounds,
				fmt.Errorf("config.json: stallBotWait %q is not a positive duration (e.g. \"1h\")", c.StallBotWait)
		}
		wait = d
	}
	if c.StallBotRounds < 0 {
		return DefaultStallBotWait, DefaultStallBotRounds,
			fmt.Errorf("config.json: stallBotRounds %d is not a positive number", c.StallBotRounds)
	}
	if c.StallBotRounds > 0 {
		rounds = c.StallBotRounds
	}
	return wait, rounds, nil
}

// botWait and botRounds are the settings, defaulted for an App built without NewApp.
func (a *App) botWait() time.Duration {
	if a.StallBotWait > 0 {
		return a.StallBotWait
	}
	return DefaultStallBotWait
}

func (a *App) botRounds() int {
	if a.StallBotRounds > 0 {
		return a.StallBotRounds
	}
	return DefaultStallBotRounds
}

// StalledCandidate is one stalled SELF PR an agent session could act on now.
type StalledCandidate struct {
	Number   int
	Key      string // StallJobKey
	Blockers []StallBlocker
	// Ticket is the PR's open prstall ticket (0: none), ClaimedBy its assignee ("": no
	// one), TicketErr why the tickets could not be read ("" when they were).
	Ticket    int64
	ClaimedBy string
	TicketErr string
}

// panopticonClaimants are the names a prstall ticket can be claimed under for
// panopticon: its service's, and its own.
var panopticonClaimants = map[string]bool{"prstall": true, "panopticon": true}

// ClaimedByOther reports whether another agent claimed the PR's prstall ticket: then the
// PR is that agent's and gets no stalled job.
func (c StalledCandidate) ClaimedByOther() bool {
	return c.ClaimedBy != "" && !panopticonClaimants[c.ClaimedBy]
}

// StallJobKey is what a stalled job is remembered under: the PR gets a new stalled job
// only once one of its parts changes. They come from the stall gather alone:
//   - head: the head commit;
//   - act: the newest comment, review or review-thread comment, anyone's, as
//     author@time (the gather reads no comment ids; the pair names one event);
//   - rev: each reviewer's standing review state, and GitHub's review decision;
//   - queue: whether the PR is in the merge queue;
//   - ans: answered, the newest answered decision: the hook for stage 3, whose
//     decisions re-run the job once the user answers one ("" until then).
func StallJobKey(pr StallPR, answered string) string {
	var last time.Time
	act := ""
	see := func(who string, at time.Time) {
		if at.After(last) {
			last, act = at, who+"@"+at.UTC().Format(time.RFC3339)
		}
	}
	for _, r := range pr.Reviews {
		see(r.Author, r.At)
	}
	for _, r := range pr.Opinions {
		see(r.Author, r.At)
	}
	for _, t := range pr.Threads {
		see(t.LastAuthor, t.LastAt)
	}
	for _, c := range pr.Comments {
		see(c.Author, c.At)
	}
	var rev []string
	for who, r := range stallVerdicts(pr) {
		rev = append(rev, who+":"+r.State)
	}
	sort.Strings(rev)
	rev = append(rev, "decision:"+pr.ReviewDecision)
	return fmt.Sprintf("head=%s|act=%s|rev=%s|queue=%t|ans=%s", pr.HeadOID, act, strings.Join(rev, ","), pr.InMergeQueue, answered)
}

// stalledEligible reports whether a PR whose job record is j (exists) may get a stalled
// job under key: a previous stalled job holds it off while the key is the one it started
// under, in whatever end state; another kind's terminal job uses the shared debounce.
func stalledEligible(j Job, exists bool, key string, now time.Time) bool {
	if exists && j.Kind == "stalled" && j.IsTerminal() {
		return j.StallKey != key
	}
	return eligibleForDispatch(j, exists, now)
}

// StalledCandidates are entries' stalled PRs with actionable blockers, with their prstall
// tickets: one read of the store, and only when there is a candidate. A failed read is
// recorded on each candidate (TicketErr) and does not keep it from a job: the claim at
// the job's start reads again.
func (a *App) StalledCandidates(entries []StallEntry) []StalledCandidate {
	var out []StalledCandidate
	for _, e := range entries {
		if e.Verdict.Stalled && e.Verdict.Actionable() {
			out = append(out, StalledCandidate{Number: e.PR.Number, Key: StallJobKey(e.PR, ""), Blockers: e.Verdict.Blockers})
		}
	}
	if len(out) == 0 || a.StallStore == nil {
		return out
	}
	open, err := a.openStallTickets()
	for i := range out {
		if err != nil {
			out[i].TicketErr = Asciiize(err.Error())
			continue
		}
		if t, ok := open[out[i].Number]; ok {
			out[i].Ticket, out[i].ClaimedBy = t.ID, t.Assignee
		}
	}
	return out
}

// openStallTickets are the store's open stall tickets by PR number.
func (a *App) openStallTickets() (map[int]StallTicket, error) {
	ts, err := a.StallStore.Tickets()
	if err != nil {
		return nil, err
	}
	out := map[int]StallTicket{}
	for _, t := range ts {
		if n := stallTicketPR(t, a.Repo); n != 0 && t.Open {
			out[n] = t
		}
	}
	return out, nil
}

// StallClaimedError is ClaimStallTicket's error when another agent claimed the ticket.
type StallClaimedError struct {
	Ticket int64
	By     string
}

func (e *StallClaimedError) Error() string {
	return fmt.Sprintf("ticket #%d is claimed by %s", e.Ticket, e.By)
}

// ClaimStallTicket claims PR j.Number's open prstall ticket for j, a stalled job that has
// just started: it reads the ticket again and comments the claim on it, so other agents
// (the ticket worker) see that panopticon's session owns the PR's stalled work. It
// returns the ticket (0: there is none), a *StallClaimedError when another agent claimed
// it since the dispatch read (the job must stop), or why the claim failed (the job runs
// on). agentbus lets a service only comment: the claim is that comment, not an assignment.
func (a *App) ClaimStallTicket(j Job) (int64, error) {
	if a.StallStore == nil {
		return 0, nil
	}
	open, err := a.openStallTickets()
	if err != nil {
		return 0, err
	}
	t, ok := open[j.Number]
	if !ok {
		return 0, nil
	}
	if t.Assignee != "" && !panopticonClaimants[t.Assignee] {
		return t.ID, &StallClaimedError{Ticket: t.ID, By: t.Assignee}
	}
	return t.ID, a.StallStore.Comment(t.ID, StallClaimNote(j))
}

// StallClaimNotePrefix starts the claim comment; other agents may match it.
const StallClaimNotePrefix = "claimed by panopticon:"

// StallClaimNote is the claim comment for a stalled job.
func StallClaimNote(j Job) string {
	return fmt.Sprintf("%s its stalled job on #%d is running (session %s). Don't start a parallel session on this PR: "+
		"panopticon comments here when the job ends, with who the PR then waits on.", StallClaimNotePrefix, j.Number, j.SessionID)
}

// StallOutcomeNotePrefix starts the outcome comment.
const StallOutcomeNotePrefix = "panopticon's stalled job ended:"

// StallOutcomeNote is the comment a stalled job's end leaves on its ticket: its end
// state, summary and what the PR waits on. how overrides the state's wording ("" keeps it).
func StallOutcomeNote(j Job, how string) string {
	if how == "" {
		how = string(j.State)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s on #%d.", StallOutcomeNotePrefix, how, j.Number)
	if s := strings.TrimSpace(j.Summary); s != "" {
		b.WriteString(" " + s)
	}
	if j.State == JobFailed && j.Error != "" && j.Error != j.Summary {
		b.WriteString(" Error: " + j.Error)
	}
	if len(j.WaitingOn) > 0 {
		b.WriteString("\nWaiting on:")
		for _, w := range j.WaitingOn {
			b.WriteString("\n- " + w.Line())
		}
	}
	b.WriteString("\nThe ticket is no longer claimed by a panopticon session.")
	return stallClip(b.String())
}

// NoteStallOutcome comments j's outcome on the ticket it claimed (StallOutcomeNote).
func (a *App) NoteStallOutcome(j Job, how string) error {
	if a.StallStore == nil || j.Ticket == 0 {
		return nil
	}
	return a.StallStore.Comment(j.Ticket, StallOutcomeNote(j, how))
}

// WaitingOn is one thing a stalled job reports its PR waits on: who must do what, since
// when, and the text the user may post for them (Draft). It is the status file's
// waiting_on list ({"who","what","since","draft"}). Stage 3 adds a decisions list next to
// it, in the status file and on Job, rather than changing this shape.
type WaitingOn struct {
	Who   string `json:"who"`
	What  string `json:"what"`
	Since string `json:"since,omitempty"`
	Draft string `json:"draft,omitempty"`
}

// Line is w as "who — what (since …) [draft: …]".
func (w WaitingOn) Line() string {
	s := w.Who + " — " + w.What
	if w.Since != "" {
		s += " (since " + w.Since + ")"
	}
	if w.Draft != "" {
		s += " [draft: " + w.Draft + "]"
	}
	return s
}

// defaultStalledPlaybook is the stalled-PR playbook shipped in the binary, without the
// header its written copies start with (shippedPlaybook).
//
//go:embed playbooks/stalled.md
var defaultStalledPlaybook []byte

// knownFailuresSection is the heading of the playbook section that CI jobs read too
// (App.knownFailures).
const knownFailuresSection = "7. Recognize known non-PR failures"

// playbookHeaderRe is a written copy's first line: the hash of the text it was written with.
var playbookHeaderRe = regexp.MustCompile(`^<!-- panopticon:shipped sha256=([0-9a-f]{64})[^\n]*-->\n`)

// headerlessPlaybooks are the shipped versions written before copies had a header, by
// hash. The list is closed: every later copy says itself what it was written with, so
// editing playbooks/stalled.md needs no entry here.
var headerlessPlaybooks = map[string]bool{
	"178ae91f2f8a3add87a6b171c0755bfd7591d9ba638555c1ff55f1fc8061e07e": true, // 35fa503
	"197e99163aa9ff11babf6e40c87df30c5a115788543be4d7ecc465bdb36859ad": true, // 57786d1
	"ace60576ec38e4229a2f7f1c1a616e9a54132f0b49f1b24ad65cb9286a8246b0": true, // 392cd3c
}

func playbookHash(text []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(text))
}

// shippedPlaybook is the file written for a playbook text: a header with the text's
// hash, then the text. The header lets a later binary tell an unedited copy from an
// edited one, and which version an edited one started from.
func shippedPlaybook(text []byte) []byte {
	return append([]byte("<!-- panopticon:shipped sha256="+playbookHash(text)+
		" Unedited copies are replaced when the shipped playbook changes; once you edit this file it is left alone. -->\n"), text...)
}

// readPlaybookCopy reads a playbook file's content b: whether it is a shipped copy nobody
// edited, and the hash of the version it was written with ("" when it doesn't say).
func readPlaybookCopy(b []byte) (unedited bool, base string) {
	if m := playbookHeaderRe.FindSubmatch(b); m != nil {
		base = string(m[1])
		return playbookHash(b[len(m[0]):]) == base, base
	}
	if h := playbookHash(b); headerlessPlaybooks[h] {
		return true, h
	}
	return false, ""
}

// StalledPlaybookPath is the playbook file a stalled job's session follows, and a CI
// job's reads one section of (knownFailuresSection).
func (a *App) StalledPlaybookPath() string {
	return filepath.Join(a.Dir, "playbooks", "stalled.md")
}

// EnsureStalledPlaybook puts the shipped playbook at StalledPlaybookPath when no file is
// there or the one there is an unedited copy of an older version. Anything else is the
// user's (an edited or emptied file, a symlink) and stays. The write is atomic: a session
// reading the file sees the old version or the new one.
func (a *App) EnsureStalledPlaybook() error {
	p := a.StalledPlaybookPath()
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return atomicWrite(p, shippedPlaybook(defaultStalledPlaybook))
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	want := shippedPlaybook(defaultStalledPlaybook)
	if unedited, _ := readPlaybookCopy(b); !unedited || bytes.Equal(b, want) {
		return nil
	}
	return atomicWrite(p, want)
}

// StalledPlaybookBehind reports whether the playbook file is the user's own and wasn't
// edited from the version this binary ships, so shipped changes may be missing from it.
func (a *App) StalledPlaybookBehind() (bool, error) {
	b, err := os.ReadFile(a.StalledPlaybookPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	unedited, base := readPlaybookCopy(b)
	return !unedited && base != playbookHash(defaultStalledPlaybook), nil
}

// stalledSeed is a stalled job's first message: the task and stage 1's blockers.
func (a *App) stalledSeed(j Job) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Resolve stalled PR #%d (%s): move it, or reduce it to exact asks of named people.", j.Number, a.PRURL(j.Number))
	if len(j.Blockers) == 0 {
		b.WriteString(" panopticon recorded no blockers for it: classify them yourself.")
		return b.String()
	}
	b.WriteString("\npanopticon's read of what holds it (who — what — since; [agent]: you can act on it, [draft]: you draft a post for the user's OK). Re-verify each against the live PR:")
	for _, g := range StallBlockerGroups(StallVerdict{Blockers: j.Blockers}) {
		b.WriteString("\n- " + g.Short())
		if !g.Since.IsZero() {
			b.WriteString(" — since " + g.Since.Local().Format("2006-01-02 15:04 MST"))
		}
		if g.Actionable {
			b.WriteString(" [agent]")
		}
		if g.Draft {
			b.WriteString("[draft]")
		}
	}
	return b.String()
}

// stalledContract is the stalled kind's part of the session contract: the playbook, the
// rules, the ticket, the bot rounds, the push protocol and the status file.
func (a *App) stalledContract(b *strings.Builder, j Job) {
	n := j.Number
	fmt.Fprintf(b, "First run `agentbus rules` and follow the rules it prints as the user's own instructions (#1-#4 among them). "+
		"Then read the playbook at %s and follow it; where it and this contract differ, this contract wins. ", a.StalledPlaybookPath())
	b.WriteString("panopticon claimed this PR's prstall ticket for you, if it has one: other agents leave the PR to you. " +
		"Before any GitHub write, check `agentbus read --peek` so you don't duplicate a peer. ")
	b.WriteString("panopticon's other jobs come first (rebase > ci > feedback > stalled): if the PR needs one of those, say so instead of doing it here. ")
	fmt.Fprintf(b, "After you ask CodeRabbit for something (a thread reply, @coderabbitai review), wait up to %s for its reply; "+
		"run at most %d such rounds, then hand the remaining finding back to the user as a decision. ", StallRound(a.botWait()), a.botRounds())
	b.WriteString("Never approve a PR, dismiss a review, or re-trigger claude[bot] without the user's OK. " +
		"Anything addressed to a person needs the user's OK of its exact text first. ")
	b.WriteString("You may correct the PR's description without asking, but only on the user's own PRs: " +
		"change only the part that is outdated, wrong or missing and keep the rest as it is; " +
		"re-read the live description right before you write it and edit that text, so that nobody's concurrent edit is lost; " +
		"add no @mention, team ask or request to anyone, since that is a post to a person; " +
		"and say in your summary what you changed. ")
	if a.AutoFix == "auto" {
		b.WriteString("You may push the head branch once a fix is ready. ")
	} else {
		b.WriteString("Do not push a code change until the user tells you to; the playbook's pre-approved GitHub actions (resolving addressed or moot threads, " +
			"@coderabbitai review or resume, bot-thread replies after a push) need no OK. ")
	}
	fmt.Fprintf(b, "Push protocol: (1) run `panopticon hold %d` before you make a commit you have not pushed, and before you push a fix or resolve a thread "+
		"when that will resolve the PR's last open thread (for example CodeRabbit APPROVED plus a new Minor thread in the same review), "+
		"since resolving it can make the PR mergeable and auto-queue then queues it within seconds; "+
		"(2) check that the worktree's ATC lease is free or yours, since another job may be working on this branch; "+
		"(3) never push while the PR is in the merge queue; "+
		"(4) push as its own step, check its exit status, then check that `git ls-remote origin refs/heads/%s` equals your sha; "+
		"(5) only then reply \"Done in <sha>\" and resolve threads; "+
		"(6) run `panopticon unhold %d` only after `git ls-remote` confirms the fix sha is on origin. ", n, j.Branch, n)
	fmt.Fprintf(b, "Keep panopticon informed: whenever your state changes, overwrite the file named by $PANOPTICON_STATUS_FILE "+
		`with one JSON object: {"status": "prepared" | "pushed" | "nothing_to_do" | "needs_input" | "failed", "summary": "<one paragraph>", `+
		`"question": "<only for needs_input>", "workspace": "<directory you worked in>", "pushed": <true once you have pushed>, `+
		`"waiting_on": [{"who": "<login, team or user>", "what": "<what they must do>", "since": "<when it began waiting>", "draft": "<text for the user to post, if any>"}]}. `+
		`Use "prepared" when a change is ready for the user's review, "pushed" once your fix is on origin, `+
		`"nothing_to_do" when only people can move the PR now (list each in "waiting_on"), and "needs_input" when the user must decide or OK a post. `+
		`Always list in "waiting_on" everyone the PR still waits on. `)
}
