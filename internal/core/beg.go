package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"panopticon/pluginkit"
)

// beg.go implements the review-beg feature (Phase A): a per-PR "flag me for a
// Slack review request" store (beg.json), a deterministic today-seam, the weekday
// / once-per-day guard, target batching, and the compose→approve→send job flow
// that rides on the existing job state machine (compose=running →
// ready_review="composed — awaiting approval" → send=pushing → pushed="sent").
//
// panopticon spawns NO Slack calls itself: the compose/send work is delegated to
// a headless `claude` session (or the PANOPTICON_BEG_CMD stub in tests). The user
// approves the exact composed text in the TUI before the send phase runs.

// BegFlag is one PR's beg intent: the target Slack channel and the date it was
// last begged (YYYY-MM-DD, "" = never) — the per-PR once/day guard.
type BegFlag struct {
	Target    string `json:"target"`
	LastBegOn string `json:"lastBegOn"`
}

// BegStore is the persisted beg intent (beg.json): flags keyed by PR-number string
// plus the last-used target (pre-fills the channel prompt).
type BegStore struct {
	Flags      map[string]BegFlag `json:"flags"`
	LastTarget string             `json:"lastTarget"`
}

// LoadBegs reads beg.json (empty store if absent/invalid).
func (a *App) LoadBegs() *BegStore {
	s := &BegStore{Flags: map[string]BegFlag{}}
	b, err := os.ReadFile(a.BegPath)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.Flags == nil {
		s.Flags = map[string]BegFlag{}
	}
	return s
}

// SaveBegs atomically persists the store (temp file + rename, mirroring SaveJobs).
func (a *App) SaveBegs(s *BegStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWrite(a.BegPath, b)
}

// Flagged reports whether a PR is currently beg-flagged.
func (s *BegStore) Flagged(number int) bool {
	_, ok := s.Flags[itoa(number)]
	return ok
}

// NowDate returns today's date (YYYY-MM-DD) and its weekday, honoring the
// PANOPTICON_TODAY override (a YYYY-MM-DD string) for deterministic tests and
// otherwise using time.Now(). All beg guard logic flows through this seam.
func NowDate() (date string, weekday time.Weekday) {
	if v := strings.TrimSpace(os.Getenv("PANOPTICON_TODAY")); v != "" {
		if t, err := time.Parse("2006-01-02", v); err == nil {
			return t.Format("2006-01-02"), t.Weekday()
		}
	}
	now := time.Now()
	return now.Format("2006-01-02"), now.Weekday()
}

// isWeekday reports Monday..Friday (beg is refused on weekends).
func isWeekday(wd time.Weekday) bool {
	return wd != time.Saturday && wd != time.Sunday
}

// Eligible returns the flagged PR numbers that may be begged now — flagged AND
// lastBegOn != today AND today is a weekday — in ascending order. When the set is
// empty, reason explains why (weekend / all begged today / none flagged) for the
// action bar.
func (s *BegStore) Eligible(today string, wd time.Weekday) (eligible []int, reason string) {
	if len(s.Flags) == 0 {
		return nil, "no PRs flagged to beg — tick a checkbox on a SELF PR first"
	}
	if !isWeekday(wd) {
		return nil, "beg skipped — no weekend begging (it's " + wd.String() + ")"
	}
	for k, f := range s.Flags {
		n, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		if f.LastBegOn == today {
			continue
		}
		eligible = append(eligible, n)
	}
	sort.Ints(eligible)
	if len(eligible) == 0 {
		return nil, "all flagged PRs already begged today (" + today + ")"
	}
	return eligible, ""
}

// BegBatch is one composed beg job's inputs: a target channel and the PRs (numbers
// + URLs) that share it.
type BegBatch struct {
	Target string
	PRs    []int
	URLs   []string
}

// BegDraft is one composed, pending-review beg message: the resolved target channel,
// the verbatim message text, and the PRs it covers. It is EPHEMERAL — staged in the
// TUI's beg-review panel awaiting the user's accept (post) / reject (discard), never
// persisted (a discarded or unacted draft is simply recomposed on a later eligible
// tick). See the review-panel wiring in internal/tui/model.go.
type BegDraft struct {
	Channel string
	Message string
	PRs     []int
}

// BegRow is the per-PR input the clock trigger needs from the render model: the PR
// number, its URL (empty = not open / no longer tracked → excluded), and whether its
// review decision is APPROVED (excluded — an approved PR no longer needs review-begging).
type BegRow struct {
	Number   int
	URL      string
	Approved bool
}

// ClockBatches computes the per-channel compose batches for the clock trigger and the
// manual `B` override: flagged AND open (a URL is present) AND NOT approved AND NOT
// begged today, on weekdays only, grouped per target channel (one batch each, reusing
// BuildBegBatches). When the set is empty, reason explains why (weekend / none flagged /
// nothing currently eligible) for the action bar; batches is nil in that case. This is
// the SINGLE eligibility predicate shared by the internal-clock tick and `B`.
func (s *BegStore) ClockBatches(today string, wd time.Weekday, rows []BegRow) (batches []BegBatch, reason string) {
	if len(s.Flags) == 0 {
		return nil, "no PRs flagged to beg — tick a checkbox on a SELF PR first"
	}
	if !isWeekday(wd) {
		return nil, "beg skipped — no weekend begging (it's " + wd.String() + ")"
	}
	urlByNum := map[int]string{}
	approved := map[int]bool{}
	for _, r := range rows {
		if r.URL != "" {
			urlByNum[r.Number] = r.URL
		}
		if r.Approved {
			approved[r.Number] = true
		}
	}
	var eligible []int
	for k, f := range s.Flags {
		n, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		if f.LastBegOn == today { // once/day-per-PR guard
			continue
		}
		if approved[n] { // skip APPROVED PRs (also auto-cleared on the tick)
			continue
		}
		if _, ok := urlByNum[n]; !ok { // not open / no longer tracked
			continue
		}
		eligible = append(eligible, n)
	}
	sort.Ints(eligible)
	if len(eligible) == 0 {
		return nil, "no eligible flagged PRs to beg right now (approved / begged today / not open)"
	}
	return s.BuildBegBatches(eligible, urlByNum), ""
}

// BuildBegBatches groups the eligible flagged PRs by their target channel, drawing
// each PR's URL from urlByNum (PRs absent from urlByNum — e.g. no longer open — are
// skipped). Batches are returned sorted by target; PRs within a batch ascend.
func (s *BegStore) BuildBegBatches(eligible []int, urlByNum map[int]string) []BegBatch {
	type prURL struct {
		num int
		url string
	}
	byTarget := map[string][]prURL{}
	for _, n := range eligible {
		url, ok := urlByNum[n]
		if !ok {
			continue
		}
		f, ok := s.Flags[itoa(n)]
		if !ok {
			continue
		}
		byTarget[f.Target] = append(byTarget[f.Target], prURL{num: n, url: url})
	}
	out := make([]BegBatch, 0, len(byTarget))
	for target, pairs := range byTarget {
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].num < pairs[j].num })
		b := BegBatch{Target: target}
		for _, p := range pairs {
			b.PRs = append(b.PRs, p.num)
			b.URLs = append(b.URLs, p.url)
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out
}

// NewBegJob builds a queued beg job for one batch. The synthetic Number is the
// NEGATED lowest PR in the batch: because a PR belongs to exactly one target,
// batches have disjoint PR sets, so their minima (and thus these keys) are unique;
// negating keeps them out of the positive PR-number keyspace remediation jobs use,
// so a beg job and a rebase/CI job never collide in jobs.json.
func NewBegJob(b BegBatch) Job {
	min := 0
	for i, n := range b.PRs {
		if i == 0 || n < min {
			min = n
		}
	}
	return Job{
		Number:     -min,
		Kind:       "beg",
		State:      JobQueued,
		StartedAt:  nowUTC(),
		BegPRs:     append([]int(nil), b.PRs...),
		BegURLs:    append([]string(nil), b.URLs...),
		BegChannel: NormalizeChannel(b.Target),
	}
}

// NormalizeChannel trims and ensures a single leading '#' for a channel NAME (an
// already-resolved id like "C0123" or a "#name" both pass through cleanly). Kept
// for display; the compose session resolves the id via slack_search_channels.
func NormalizeChannel(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if strings.HasPrefix(s, "#") {
		return "#" + strings.TrimLeft(s, "#")
	}
	// Leave resolved ids (Cxxxx / Gxxxx) and anything non-name-shaped untouched.
	if looksLikeChannelID(s) {
		return s
	}
	return "#" + s
}

func looksLikeChannelID(s string) bool {
	if len(s) < 2 {
		return false
	}
	switch s[0] {
	case 'C', 'G', 'D':
	default:
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// ApprovedSelfPRs returns the numbers of SELF PRs whose current review decision is
// APPROVED (ascending) — the beg-clear trigger set.
func ApprovedSelfPRs(facts Facts) []int {
	var out []int
	for _, p := range facts.PRs {
		if p.AuthoredByMe && p.RD == "APPROVED" {
			out = append(out, p.Number)
		}
	}
	sort.Ints(out)
	return out
}

// ClearFor removes the beg flags for the given PR numbers, returning the subset
// that was actually flagged (ascending). Shared by the watch loop (which operates
// on its live in-memory store to avoid a save-race with UI toggles) and
// ClearApprovedBegs.
func (s *BegStore) ClearFor(prNums []int) (cleared []int) {
	for _, n := range prNums {
		k := itoa(n)
		if _, ok := s.Flags[k]; ok {
			delete(s.Flags, k)
			cleared = append(cleared, n)
		}
	}
	sort.Ints(cleared)
	return cleared
}

// ClearApprovedBegs removes the beg flag for any flagged SELF PR whose current
// review decision is APPROVED (an approved PR no longer needs review-begging).
// Pure over its inputs; the watch loop composes the same primitives
// (ApprovedSelfPRs + BegStore.ClearFor) on its live store. Returns the cleared PRs.
func ClearApprovedBegs(store *BegStore, facts Facts) (cleared []int) {
	if store == nil {
		return nil
	}
	return store.ClearFor(ApprovedSelfPRs(facts))
}

// ---- beg session (compose / send), delegated to claude or the stub seam --------

// begComposeTools is the allow-list for the compose session: read + channel
// resolution ONLY — deliberately NO Slack send/draft tool, so the compose phase
// physically cannot post (belt-and-suspenders with the COMPOSE-ONLY prompt).
const begComposeTools = "Read,mcp__claude_ai_Slack__slack_search_channels"

// begSendMode returns "direct" (default — post immediately on approval) or "draft"
// (opt-in, hook-safe fallback). Direct honors the TUI approval by posting the exact
// approved text; the send session never invokes the /beg skill, so that skill's
// PreToolUse ask-hook (which would hang a headless send) never registers.
func (a *App) begSendMode() string {
	if strings.EqualFold(strings.TrimSpace(a.BegSend), "draft") {
		return "draft"
	}
	return "direct"
}

// begSendTool is the allow-list for the send session. Draft mode (default) uses
// slack_send_message_draft — which is NOT matched by the /beg skill's PreToolUse
// ask-hook, so it can never hang a headless session; direct mode allow-lists
// slack_send_message and relies on NOT loading the /beg skill (no ask-hook fires).
func (a *App) begSendTool() string {
	if a.begSendMode() == "direct" {
		return "Read,mcp__claude_ai_Slack__slack_send_message"
	}
	return "Read,mcp__claude_ai_Slack__slack_send_message_draft"
}

// begComposePrompt invokes the /beg skill (for the team's conventional format) in
// COMPOSE-ONLY mode: resolve the channel, compose the batched message, and write it
// to the status file — never send or draft.
func (a *App) begComposePrompt(j Job) string {
	return fmt.Sprintf(
		"/beg %s %s\n\n"+
			"STRICT OVERRIDES FOR THIS AUTOMATED RUN:\n"+
			"- COMPOSE ONLY. Do NOT send, draft, schedule, or post anything, and do NOT call any Slack send/draft/schedule tool. You have no such tool available.\n"+
			"- You MAY call slack_search_channels solely to resolve the channel id for %q.\n"+
			"- Compose ONE batched review-request message covering all the PR links above, in the team's conventional format.\n"+
			"- Write ONLY this JSON object to the file at the PANOPTICON_STATUS_FILE environment variable: "+
			"{\"status\":\"composed\",\"summary\":\"<the full message text, verbatim, ready to post>\",\"channel\":\"<#name or resolved id>\"}. "+
			"Put the entire message in \"summary\". It is fine to also narrate your work in your normal reply.",
		j.BegChannel, strings.Join(j.BegURLs, " "), j.BegChannel)
}

// begSendPrompt posts a message that a human already approved verbatim in the TUI.
// It deliberately does NOT invoke the /beg skill, so that skill's PreToolUse
// ask-hook (which would hang a headless send) never registers.
func (a *App) begSendPrompt(j Job) string {
	var action string
	if a.begSendMode() == "direct" {
		action = "Post the message to the channel EXACTLY as written using mcp__claude_ai_Slack__slack_send_message."
	} else {
		action = "Create a Slack DRAFT of the message in the channel EXACTLY as written using mcp__claude_ai_Slack__slack_send_message_draft (the human will hit send in Slack)."
	}
	return fmt.Sprintf(
		"A human has already reviewed and APPROVED the pull-request review-request message below, verbatim, in a separate tool. "+
			"Do NOT invoke the /beg skill. Do NOT edit, summarize, or re-word the message.\n\n"+
			"Channel: %s\n"+
			"Message (verbatim):\n<<<MESSAGE\n%s\nMESSAGE\n\n"+
			"%s\n"+
			"When done, write ONLY this JSON to the file at the PANOPTICON_STATUS_FILE environment variable: "+
			"{\"status\":\"sent\",\"summary\":\"<one-line confirmation; include a permalink if you have one, and say 'drafted — open Slack to send' if you drafted>\"}.",
		j.BegChannel, j.BegMessage, action)
}

// spawnBeg runs one beg phase ("compose" | "send") — the delegated claude session
// or the PANOPTICON_BEG_CMD stub — and returns the parsed status. Status channel: the
// per-job status file is authoritative, with a tolerant stdout/envelope fallback. The
// stub sees PANOPTICON_BEG_PHASE / _CHANNEL / _PRS / _URLS (+ PANOPTICON_MESSAGE on
// send) and PANOPTICON_STATUS_FILE.
func (a *App) spawnBeg(j Job, phase string) (fixStatus, string, error) {
	_ = os.MkdirAll(a.Dir, 0o755)
	statusFile := a.StatusFilePath(j.Number)
	_ = os.Remove(statusFile)

	prNums := make([]string, len(j.BegPRs))
	for i, n := range j.BegPRs {
		prNums[i] = itoa(n)
	}
	env := append(os.Environ(),
		"PANOPTICON_STATUS_FILE="+statusFile,
		"PANOPTICON_JOB_KIND=beg",
		"PANOPTICON_BEG_PHASE="+phase,
		"PANOPTICON_BEG_CHANNEL="+j.BegChannel,
		"PANOPTICON_BEG_PRS="+strings.Join(prNums, " "),
		"PANOPTICON_BEG_URLS="+strings.Join(j.BegURLs, " "))
	if phase == "send" {
		env = append(env, "PANOPTICON_MESSAGE="+j.BegMessage)
	}

	name, args := "bash", []string{"-c", os.Getenv("PANOPTICON_BEG_CMD")}
	if args[1] == "" {
		name = "claude"
		if phase == "compose" {
			args = []string{"-p", a.begComposePrompt(j), "--output-format", "json", "--allowedTools", begComposeTools}
		} else {
			args = []string{"-p", a.begSendPrompt(j), "--output-format", "json", "--allowedTools", a.begSendTool()}
		}
		if a.FixModel != "" {
			args = append(args, "--model", a.FixModel)
		}
	}
	out := pluginkit.RunSessionRetry(context.Background(), pluginkit.ClaudeStartWait, func() *exec.Cmd {
		c := exec.Command(name, args...)
		c.Dir = a.cloneDir()
		c.Env = env
		return c
	})
	raw := out.Stdout
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- beg %s session raw (%s) ---\n%s\n--- stderr ---\n%s\n", phase, out.Exit(), raw, out.Stderr))
	}
	if pluginkit.NotStarted(out.Err) {
		return fixStatus{}, "", fmt.Errorf("could not start %s (required for beg): %v", name, out.Err)
	}

	sid := extractSessionID(raw)
	if b, e := os.ReadFile(statusFile); e == nil && strings.TrimSpace(string(b)) != "" {
		if st, perr := parseStatusLenient(string(b)); perr == nil {
			return st, sid, nil
		}
	}
	if strings.TrimSpace(raw) != "" {
		if st, s2, perr := parseFixOutput(raw); perr == nil {
			if s2 != "" {
				sid = s2
			}
			return st, sid, nil
		}
	}
	a.writeJobError(j.Number, out, statusFile)
	return fixStatus{}, sid, fmt.Errorf("could not parse beg session status (%ssee job-%d-last-error.txt)", briefPrefix(out), j.Number)
}

// begDetail is the compact jobs-list detail for a beg job (the full text lives in
// BegMessage / the view panel).
func begDetail(j Job) string {
	n := len(j.BegPRs)
	noun := "PR"
	if n != 1 {
		noun = "PRs"
	}
	return fmt.Sprintf("%s (%d %s)", j.BegChannel, n, noun)
}

// StartBegJob runs the compose phase and lands the job at ready_review (composed,
// message stored) or failed. panopticon posts nothing here.
func (a *App) StartBegJob(j Job) Job {
	j.Kind = "beg"
	if j.StartedAt == "" {
		j.StartedAt = nowUTC()
	}
	j.State = JobRunning
	st, _, err := a.spawnBeg(j, "compose")
	if err != nil {
		return a.failJob(j, "beg compose error: "+err.Error())
	}
	return a.applyBegCompose(j, st)
}

// applyBegCompose maps the compose status onto the job: the composed message is
// stored on BegMessage (and the resolved channel on BegChannel); anything that is
// not a compose success fails the job.
func (a *App) applyBegCompose(j Job, st fixStatus) Job {
	if NormalizeStatus(st) != JobReadyReview {
		msg := st.Summary
		if msg == "" {
			msg = "compose produced no message"
		}
		return a.failJob(j, "beg compose failed: "+msg)
	}
	j.BegMessage = st.Summary
	if strings.TrimSpace(st.Channel) != "" {
		j.BegChannel = NormalizeChannel(st.Channel)
	}
	j.Summary = "composed for " + begDetail(j)
	j.Question = ""
	j.Error = ""
	j.State = JobReadyReview
	return j
}

// SendBegJob runs the send phase for an approved (ready_review) beg job — the
// user approved the exact text in the TUI, so the delegated session posts (or, in
// draft mode, drafts) it. Only a "sent"/"pushed" status succeeds → pushed.
func (a *App) SendBegJob(j Job) Job {
	if j.State != JobReadyReview {
		j.Error = "cannot send: beg job is not ready_review (state=" + string(j.State) + ")"
		return j
	}
	if j.Kind != "beg" {
		j.Error = "SendBegJob called on a non-beg job"
		return j
	}
	j.State = JobPushing
	a.AppendChat(j.Number, "user", "approved — send to "+j.BegChannel)
	st, _, err := a.spawnBeg(j, "send")
	if err != nil {
		return a.failJob(j, "beg send error: "+err.Error())
	}
	if NormalizeStatus(st) != JobPushed {
		msg := st.Summary
		if msg == "" {
			msg = "send produced no confirmation"
		}
		return a.failJob(j, "beg send failed: "+msg)
	}
	if st.Summary != "" {
		j.Summary = st.Summary
	}
	j.Question = ""
	j.State = JobPushed
	return j
}
