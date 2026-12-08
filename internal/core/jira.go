package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// jira.go brings a merged SELF PR's Jira ticket up to date: moved to Done, and its Fix
// Version filled in when Jira left it empty. panopticon makes no Jira calls itself. The
// work goes to headless haiku sessions that reach Jira only through the Barndoor
// gateway. Which ones run depends on the jira-approval setting (App.JiraApproval; RunJira):
//
//   - auto (default): one auto session reads the ticket and runs the writes it needs. A
//     write that does not go through (Barndoor holds it for approval, or it is refused)
//     comes back as a plan, and the update falls back to approval: steps 2 and 3.
//   - approve: 1. prepare: READ-ONLY. Reads the ticket and returns a plan: the exact tool
//     and arguments of each write it needs (PlannedWrite).
//
// A plan from either is checked here by validatePlan. Then:
//
//  2. the user reviews the plan in the `watch` Jira panel (key J) and accepts.
//  3. apply: runs exactly the planned writes, confirming any that Barndoor holds for
//     approval (the user's accept is that approval).
//
// Neither the prompts nor --allowedTools are what keep a session in its lane: Barndoor
// does not hold every write it lists as audited, and a user's own permission settings
// can admit tools --allowedTools leaves out. Each session runs with a PreToolUse hook,
// panopticon's own `__jira-guard`, that refuses every tool call the phase does not
// allow (JiraGuard). The store is persisted (jira.json), and a plan older than
// jiraPlanTTL is re-checked rather than applied.

// jiraModel is the model every Jira session runs on: the work is a few scripted tool
// calls, so it does not need the job-session model (FixModel).
const jiraModel = "haiku"

// jiraPlanTTL is how long a plan is offered for approval: it was worked out against the
// ticket as it was, so after a day it is re-checked instead of applied.
const jiraPlanTTL = 23 * time.Hour

// Barndoor tool names and the Jira server the sessions use. The Atlassian site
// (cloudId) is config.json's jiraSite (App.JiraSite).
const (
	barndoorSearch   = "mcp__claude_ai_Barndoor__search_tools"
	barndoorDescribe = "mcp__claude_ai_Barndoor__describe_tools"
	barndoorExecute  = "mcp__claude_ai_Barndoor__execute_tool"
	barndoorConfirm  = "mcp__claude_ai_Barndoor__confirm_write_operation"
	jiraServerID     = "atlassian-official"
)

// JiraState is where a merged PR's Jira update stands.
type JiraState string

const (
	JiraPreparing JiraState = "preparing" // first session (auto or prepare) queued or running
	JiraReady     JiraState = "ready"     // writes planned, awaiting the user's accept
	JiraApplying  JiraState = "applying"  // apply session running
	JiraDone      JiraState = "done"      // applied, or nothing needed changing
	JiraSkipped   JiraState = "skipped"   // no [KEY] in the PR title
	JiraFailed    JiraState = "failed"    // a session failed (r re-checks)
)

// PlannedWrite is one Jira write awaiting approval, as the prepare session proposes it
// or the auto session reports it held: the atlassian-official tool and its exact
// tool_args, and a one-line description for the review panel. The apply session may run
// exactly these, and the guard refuses anything else.
type PlannedWrite struct {
	Tool    string         `json:"tool"`
	Args    map[string]any `json:"args"`
	Summary string         `json:"summary"`
}

// JiraUpdate is one merged SELF PR's Jira update.
type JiraUpdate struct {
	PR    int       `json:"pr"`
	Key   string    `json:"key"` // "" when the title carried no [KEY] (State skipped)
	Title string    `json:"title"`
	URL   string    `json:"url"`
	Base  string    `json:"base"` // the branch it merged into
	State JiraState `json:"state"`
	// Summary is the prepare plan (ready), the outcome (done), or why it stopped
	// (skipped / failed).
	Summary    string         `json:"summary"`
	Writes     []PlannedWrite `json:"writes,omitempty"`
	PreparedAt string         `json:"preparedAt,omitempty"` // RFC3339, when Writes were planned
}

// Expired reports whether the plan is too old to apply without re-checking the ticket.
func (u JiraUpdate) Expired(now time.Time) bool {
	t, err := time.Parse(time.RFC3339, u.PreparedAt)
	return err != nil || now.Sub(t) > jiraPlanTTL
}

// JiraStore is the persisted set of Jira updates (jira.json), keyed by PR-number string.
type JiraStore struct {
	Updates map[string]JiraUpdate `json:"updates"`
}

// LoadJira reads jira.json (empty store if absent; entry points refuse a corrupt one
// first, see CheckStores).
func (a *App) LoadJira() *JiraStore {
	s := &JiraStore{Updates: map[string]JiraUpdate{}}
	if b, err := os.ReadFile(a.JiraPath); err == nil {
		_ = json.Unmarshal(b, s)
	}
	if s.Updates == nil {
		s.Updates = map[string]JiraUpdate{}
	}
	return s
}

// SaveJira atomically persists the store.
func (a *App) SaveJira(s *JiraStore) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(a.JiraPath, append(b, '\n'))
}

// Get returns the update for a PR.
func (s *JiraStore) Get(pr int) (JiraUpdate, bool) {
	u, ok := s.Updates[itoa(pr)]
	return u, ok
}

// Put stores (or replaces) an update.
func (s *JiraStore) Put(u JiraUpdate) { s.Updates[itoa(u.PR)] = u }

// Remove drops a PR's update.
func (s *JiraStore) Remove(pr int) { delete(s.Updates, itoa(pr)) }

// List returns the updates by PR number, descending (like the other sections).
func (s *JiraStore) List() []JiraUpdate {
	out := make([]JiraUpdate, 0, len(s.Updates))
	for _, u := range s.Updates {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PR > out[j].PR })
	return out
}

// Pending counts the updates waiting on the user (ready to accept).
func (s *JiraStore) Pending() int {
	n := 0
	for _, u := range s.Updates {
		if u.State == JiraReady {
			n++
		}
	}
	return n
}

// jiraKeyRe matches the title convention's leading bracketed key: "[ABC-123] …".
var jiraKeyRe = regexp.MustCompile(`^\s*\[([A-Z][A-Z0-9]+-[0-9]+)\]`)

// JiraKeyFromTitle returns the leading bracketed Jira key of a PR title, or "".
func JiraKeyFromTitle(title string) string {
	if m := jiraKeyRe.FindStringSubmatch(title); m != nil {
		return m[1]
	}
	return ""
}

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

// AddMerged records a Jira update for each newly merged SELF PR: preparing when its
// title names a ticket, skipped (with the reason) when it does not. A PR already in the
// store is left alone, so a re-detected merge never re-runs a finished update. Returns
// the entries added.
func (s *JiraStore) AddMerged(merged []DispRec) []JiraUpdate {
	var added []JiraUpdate
	for _, d := range merged {
		if _, ok := s.Get(d.Number); ok {
			continue
		}
		u := JiraUpdate{PR: d.Number, Title: d.Title, URL: d.URL, Base: d.Base,
			Key: JiraKeyFromTitle(d.Title), State: JiraPreparing}
		if u.Key == "" {
			u.State = JiraSkipped
			u.Summary = "no [KEY] at the start of the PR title — Jira not updated"
		}
		s.Put(u)
		added = append(added, u)
	}
	return added
}

// RecordMergedJira is the `poll` half of the Jira flow: poll (cron) starts no sessions,
// since Jira updates run in watch only, but a merge it detects is gone from state.json once it
// prunes it, so the next watch could never see it. Recording the entry as preparing
// lets that watch's startup reconcile run it. Returns the entries added.
func (a *App) RecordMergedJira(merged []DispRec) ([]JiraUpdate, error) {
	if !a.JiraEnabled() {
		return nil, nil
	}
	s := a.LoadJira()
	added := s.AddMerged(merged)
	if len(added) == 0 {
		return nil, nil
	}
	return added, a.SaveJira(s)
}

// Reconcile fixes up updates a previous watch left in flight: preparing entries are
// returned to be run again (a prepare has no side effects, and an auto session re-reads
// the ticket, so it does only what is still needed); an apply may or may not
// have landed, so applying entries fail with a note to check the ticket. A ready entry
// stored by an older panopticon (pending-write ids, no planned tool), or planned against
// another site than site, is prepared again.
func (s *JiraStore) Reconcile(site string) (reprepare []JiraUpdate) {
	for _, u := range s.List() {
		switch {
		case u.State == JiraPreparing:
			reprepare = append(reprepare, u)
		case u.State == JiraApplying || u.State == "confirming": // "confirming": older panopticon
			u.State = JiraFailed
			u.Summary = "panopticon stopped while applying — check " + u.Key + " in Jira, then r to re-check"
			u.Writes = nil
			s.Put(u)
		case u.State == JiraReady && validatePlan(site, u.Key, u.Writes) != nil:
			u.State, u.Writes, u.PreparedAt = JiraPreparing, nil, ""
			s.Put(u)
			reprepare = append(reprepare, u)
		}
	}
	return reprepare
}

// ---- fix version prediction --------------------------------------------------------

// PredictFixVersion returns the release a PR merged into baseBranch is on track for,
// read from origin/<baseBranch>'s version files in the clone, e.g. "26.49.0". It is ""
// when the PR did not merge into baseBranch (a release-branch fix has no "next cut"),
// there is no clone, or no version file matches. It reads the clone's last fetch.
func PredictFixVersion(clone, base, baseBranch string, files []VersionSource) string {
	if base != baseBranch || clone == "" {
		return ""
	}
	return parseVersionFiles(files, func(path string) string {
		out, err := exec.Command("git", "-C", clone, "show", "origin/"+baseBranch+":"+path).Output()
		if err != nil {
			return ""
		}
		return string(out)
	})
}

// parseVersionFiles returns the first capture of the first version file whose pattern
// matches its contents (read by show), normalized to major.minor.patch
// ("26.49" → "26.49.0").
func parseVersionFiles(files []VersionSource, show func(path string) string) string {
	v := ""
	for _, f := range files {
		if m := f.Re.FindStringSubmatch(show(f.Path)); m != nil && m[1] != "" {
			v = m[1]
			break
		}
	}
	if v != "" && strings.Count(v, ".") == 1 {
		v += ".0"
	}
	return v
}

// ---- the two sessions ----------------------------------------------------------------

// jiraStatus is the reply contract of both Jira sessions.
type jiraStatus struct {
	Status  string         `json:"status"` // prepare: ready | nothing | failed; auto: done | nothing | held | failed; apply: done | failed
	Summary string         `json:"summary"`
	Writes  []PlannedWrite `json:"writes"`
}

func parseJiraStatus(s string) (jiraStatus, error) {
	var st jiraStatus
	if err := json.Unmarshal([]byte(cleanStatusJSON(s)), &st); err != nil {
		return jiraStatus{}, fmt.Errorf("unparseable status: %v", err)
	}
	if st.Status == "" {
		return jiraStatus{}, errors.New("status object missing \"status\"")
	}
	return st, nil
}

// jiraReadTools are the atlassian-official tools the prepare session may call.
var jiraReadTools = map[string]bool{"getJiraIssue": true, "listJiraIssueTransitions": true, "getJiraProjectVersions": true}

// validatePlan accepts only the two writes this feature makes, on this ticket: a
// transition (transition {"id"} or {"name"}, nothing else), and an edit that sets
// exactly one Fix Version and no other field.
func validatePlan(site, key string, writes []PlannedWrite) error {
	if site == "" {
		return errors.New("no Jira site is configured (config.json jiraSite)")
	}
	for _, w := range writes {
		allowed := map[string]bool{"cloudId": true, "issueIdOrKey": true}
		switch w.Tool {
		case "transitionJiraIssue":
			allowed["transition"] = true
			if err := checkTransition(w.Args["transition"]); err != nil {
				return err
			}
		case "editJiraIssue":
			allowed["fields"] = true
			fields, _ := w.Args["fields"].(map[string]any)
			versions, _ := fields["fixVersions"].([]any)
			if len(fields) != 1 || len(versions) != 1 {
				return errors.New("edit must set exactly one fixVersions entry and nothing else")
			}
		default:
			return fmt.Errorf("unexpected write tool %q", w.Tool)
		}
		for k := range w.Args {
			if !allowed[k] {
				return fmt.Errorf("%s: unexpected argument %q", w.Tool, k)
			}
		}
		if w.Args["issueIdOrKey"] != key || w.Args["cloudId"] != site {
			return fmt.Errorf("%s must target %s on %s", w.Tool, key, site)
		}
	}
	return nil
}

// checkTransition accepts transitionJiraIssue's transition argument as Barndoor's
// schema has it: an object of exactly one non-empty string, id or name. (The flat
// transitionId / transitionName keys it once took are now refused upstream.)
func checkTransition(v any) error {
	if v == nil {
		return errors.New("transition names no transition")
	}
	bad := errors.New(`transition must be {"id":"<id>"} or {"name":"<name>"}, exactly one`)
	t, ok := v.(map[string]any)
	if !ok || len(t) != 1 {
		return bad
	}
	for k, val := range t {
		if s, isStr := val.(string); (k != "id" && k != "name") || !isStr || s == "" {
			return bad
		}
	}
	return nil
}

// jiraSteps is the walk through the ticket that the prepare and auto sessions share: the
// transition to Done and, when Jira left it empty, the predicted Fix Version, each with
// its exact tool arguments. act is what to do with a needed write: "plan" (prepare) or
// "call" (auto).
func jiraSteps(u JiraUpdate, site, predicted, act string) string {
	project := u.Key[:strings.IndexByte(u.Key, '-')]
	fix := "There is no predicted release for this PR (it did not merge into the base branch, or no version file could be read), so leave the Fix Version alone; say so in the summary."
	if predicted != "" {
		fix = fmt.Sprintf("If fixVersions is EMPTY: call getJiraProjectVersions with projectIdOrKey %q, status [\"unreleased\"] and query %q. "+
			"If exactly one version's name contains %q, %s editJiraIssue with args "+
			"{\"cloudId\":%q,\"issueIdOrKey\":%q,\"fields\":{\"fixVersions\":[{\"id\":\"<that version's id>\"}]}}. "+
			"If none or several match, leave it; say so in the summary. If fixVersions is already set, leave it.",
			project, predicted, predicted, act, site, u.Key)
	}
	return fmt.Sprintf(
		"Pull request: %s\nTitle: %q\nMerged into: %s\nTicket: %s\n\n"+
			"1. getJiraIssue %s: note its current status and fixVersions.\n"+
			"2. Status: if it is already Done, leave it. Otherwise listJiraIssueTransitions; if a transition goes directly to the status Done, "+
			"%s transitionJiraIssue with args {\"cloudId\":%q,\"issueIdOrKey\":%q,\"transition\":{\"id\":\"<its id>\"}}. If none goes directly to Done, leave it; name the current status in the summary.\n"+
			"3. Fix Version: %s\n\n",
		u.URL, u.Title, u.Base, u.Key, u.Key, act, site, u.Key, fix)
}

// jiraPreparePrompt asks for a plan of the writes the ticket needs. It runs no write.
func jiraPreparePrompt(u JiraUpdate, site, predicted string) string {
	return fmt.Sprintf(
		"Plan an automated Jira update for a merged pull request. This run is READ-ONLY: you may only READ Jira, and every write tool call will be refused. "+
			"Reach Jira only through the Barndoor gateway: server_id %q, cloudId %q, and only its read tools getJiraIssue, listJiraIssueTransitions and getJiraProjectVersions. "+
			"Read each tool's inputSchema from search_tools (or describe_tools) before its first call and use those exact parameter names.\n\n%s"+
			"Do NOT run any write: a human reviews the plan and a separate run applies it. "+
			"Your FINAL reply must be ONLY this JSON object, nothing else:\n"+
			"{\"status\":\"ready\",\"summary\":\"<one line: current status and fix version, and what the planned writes change>\",\"writes\":[{\"tool\":\"<transitionJiraIssue|editJiraIssue>\",\"args\":{<exact tool_args>},\"summary\":\"<one line, e.g. In Development -> Done>\"}]}\n"+
			"When nothing needs changing, reply {\"status\":\"nothing\",\"summary\":\"<why>\"}; on any error, {\"status\":\"failed\",\"summary\":\"<what went wrong>\"}.",
		jiraServerID, site, jiraSteps(u, site, predicted, "plan"))
}

// jiraAutoPrompt asks for the writes the ticket needs to be run now. A write that does
// not go through is not pursued: it is reported as held, for the user to approve.
func jiraAutoPrompt(u JiraUpdate, site, predicted string) string {
	return fmt.Sprintf(
		"Automated Jira update for a merged pull request. Reach Jira only through the Barndoor gateway: server_id %q, cloudId %q, "+
			"with its read tools getJiraIssue, listJiraIssueTransitions and getJiraProjectVersions and its write tools transitionJiraIssue and editJiraIssue, "+
			"used exactly as below on this ticket only; any other call will be refused. "+
			"Read each tool's inputSchema from search_tools (or describe_tools) before its first call and use those exact parameter names.\n\n%s"+
			"If a write returns an audit response with a pending_write_id instead of running, or is refused, it did NOT happen: do NOT confirm it, retry it, or try another way. "+
			"A human approves it in another tool. "+
			"Your FINAL reply must be ONLY one of these JSON objects, nothing else:\n"+
			"- every needed write ran, or nothing needed changing: {\"status\":\"done\",\"summary\":\"<one line: what changed, or why nothing did>\"}\n"+
			"- a needed write did not run: {\"status\":\"held\",\"summary\":\"<one line: what ran, and what did not and why>\",\"writes\":[{\"tool\":\"<transitionJiraIssue|editJiraIssue>\",\"args\":{<exact tool_args>},\"summary\":\"<one line, e.g. In Development -> Done>\"}]}, listing ONLY the writes that did not run\n"+
			"- any other error: {\"status\":\"failed\",\"summary\":\"<what went wrong>\"}.",
		jiraServerID, site, jiraSteps(u, site, predicted, "call"))
}

// jiraApplyPrompt runs exactly the writes the user accepted in the Jira panel.
func jiraApplyPrompt(u JiraUpdate) string {
	var list strings.Builder
	for i, w := range u.Writes {
		args, _ := json.Marshal(w.Args)
		fmt.Fprintf(&list, "%d. tool_name %q, tool_args %s (%s)\n", i+1, w.Tool, args, w.Summary)
	}
	return fmt.Sprintf(
		"A human reviewed the Jira writes below for %s in a separate tool (panopticon) and approved each of them, exactly as written. "+
			"Run each one, in order, with %s: server_id %q and exactly the tool_name and tool_args given; any other call will be refused. "+
			"If a call returns an audit response with a pending_write_id instead of running, the human's approval covers it: call %s with that pending_write_id. "+
			"Do not retry a write that fails; report it.\n\n%s\n"+
			"Your FINAL reply must be ONLY this JSON object: {\"status\":\"done\",\"summary\":\"<one line: what changed>\"} if every write landed, "+
			"otherwise {\"status\":\"failed\",\"summary\":\"<which writes failed and why>\"}.",
		u.Key, barndoorExecute, jiraServerID, barndoorConfirm, list.String())
}

// ---- the guard ------------------------------------------------------------------------

// Env the guard reads: the phase, the Jira site and the ticket (auto), and the approved
// plan as JSON (apply). The guard runs as its own process, so it has no App.
const (
	jiraGuardPhaseEnv = "PANOPTICON_JIRA_GUARD_PHASE"
	jiraGuardSiteEnv  = "PANOPTICON_JIRA_GUARD_SITE"
	jiraGuardKeyEnv   = "PANOPTICON_JIRA_GUARD_KEY"
	jiraGuardPlanEnv  = "PANOPTICON_JIRA_GUARD_PLAN"
)

// JiraGuard decides one PreToolUse call of a Jira session. It is an allowlist and fails
// closed: ToolSearch (to load Barndoor's schemas) and Barndoor search/describe are always
// allowed; execute_tool only on atlassian-official, and then only a read tool (prepare),
// a read tool or a write validatePlan accepts on site and key (auto), or exactly a planned write
// (apply); confirm_write_operation only in apply, so a write Barndoor holds in an auto
// run waits for the user. Everything else, including an unreadable payload, is denied.
// reason explains a denial.
func JiraGuard(phase, site, key string, plan []PlannedWrite, payload []byte) (allow bool, reason string) {
	var call struct {
		Tool  string `json:"tool_name"`
		Input struct {
			Server string          `json:"server_id"`
			Tool   string          `json:"tool_name"`
			Args   json.RawMessage `json:"tool_args"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(payload, &call); err != nil || call.Tool == "" {
		return false, "panopticon jira guard: unreadable tool call"
	}
	switch call.Tool {
	case "ToolSearch", barndoorSearch, barndoorDescribe:
		return true, ""
	case barndoorConfirm:
		if phase == "apply" {
			return true, ""
		}
		if phase == "auto" {
			return false, "panopticon jira guard: this run may not confirm a held write; report it as held so a human can approve it"
		}
		return false, "panopticon jira guard: this run is read-only; nothing may be confirmed"
	case barndoorExecute:
	default:
		return false, fmt.Sprintf("panopticon jira guard: %s is not available in this run", call.Tool)
	}
	if call.Input.Server != jiraServerID {
		return false, fmt.Sprintf("panopticon jira guard: only server_id %q is allowed", jiraServerID)
	}
	if phase == "prepare" {
		if jiraReadTools[call.Input.Tool] {
			return true, ""
		}
		return false, fmt.Sprintf("panopticon jira guard: this run is read-only; %s is refused — put the write in your plan instead", call.Input.Tool)
	}
	if phase == "auto" {
		args := argsMap(call.Input.Args)
		if jiraReadTools[call.Input.Tool] ||
			(key != "" && args != nil && validatePlan(site, key, []PlannedWrite{{Tool: call.Input.Tool, Args: args}}) == nil) {
			return true, ""
		}
		return false, fmt.Sprintf("panopticon jira guard: %s with these arguments is not an allowed write on %s", call.Input.Tool, orElse(key, "this ticket"))
	}
	if phase == "apply" {
		got := ""
		if args := argsMap(call.Input.Args); args != nil {
			b, _ := json.Marshal(args)
			got = string(b)
		}
		for _, w := range plan {
			if b, err := json.Marshal(w.Args); err == nil && w.Tool == call.Input.Tool && got != "" && got == string(b) {
				return true, ""
			}
		}
		return false, fmt.Sprintf("panopticon jira guard: %s with these arguments was not approved; run only the approved writes, exactly", call.Input.Tool)
	}
	return false, "panopticon jira guard: unknown phase"
}

// argsMap decodes tool_args, an object or a JSON string of one, into the shape a plan's
// Args has (so a re-encoding compares equal to the plan's, keys sorted). nil when
// unreadable.
func argsMap(raw json.RawMessage) map[string]any {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		raw = json.RawMessage(s)
	}
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// RunJiraGuard is the hidden `panopticon __jira-guard` hook command: it reads a
// PreToolUse payload on stdin and, for a call JiraGuard refuses, prints the deny
// decision. It always exits 0, so a denial is never mistaken for a hook failure (which
// Claude Code would let through).
func RunJiraGuard(stdin io.Reader, stdout io.Writer) int {
	payload, _ := io.ReadAll(stdin)
	var plan []PlannedWrite
	planErr := json.Unmarshal([]byte(os.Getenv(jiraGuardPlanEnv)), &plan)
	phase := os.Getenv(jiraGuardPhaseEnv)
	allow, reason := JiraGuard(phase, os.Getenv(jiraGuardSiteEnv), os.Getenv(jiraGuardKeyEnv), plan, payload)
	if phase == "apply" && planErr != nil {
		allow, reason = false, "panopticon jira guard: no readable approved plan"
	}
	if !allow {
		out, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reason}})
		fmt.Fprintln(stdout, string(out))
	}
	return 0
}

// jiraGuardCommand is the shell command the sessions' hook runs (a test seam).
var jiraGuardCommand = func() string { return shellQuote(SelfPath) + " __jira-guard" }

// shellQuote single-quotes s for sh.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// jiraGuardSettings is the --settings JSON that puts the guard in front of every tool.
func jiraGuardSettings() string {
	b, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{
		map[string]any{"matcher": ".*", "hooks": []any{map[string]any{"type": "command", "command": jiraGuardCommand()}}}}}})
	return string(b)
}

// checkJiraGuard runs the guard once on a call it must refuse. A hook that fails to run
// does not block the tool in Claude Code, so a session never starts behind a guard
// that is not working.
func checkJiraGuard(env []string) error {
	c := exec.Command("sh", "-c", jiraGuardCommand())
	c.Env = append(env, jiraGuardPhaseEnv+"=prepare")
	c.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"true"}}`)
	out, err := c.Output()
	if err != nil || !strings.Contains(string(out), `"permissionDecision":"deny"`) {
		return fmt.Errorf("the Jira tool guard (%s) is not working: %v %s", jiraGuardCommand(), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// JiraEnabled reports whether merged SELF PRs get Jira updates: config.json names a
// jiraSite.
func (a *App) JiraEnabled() bool { return a.JiraSite != "" }

// JiraStatusFilePath is where the PANOPTICON_JIRA_CMD stub reports (a real session
// replies instead). Apart from the job-<n>-status.json a fix session on the PR may use.
func (a *App) JiraStatusFilePath(pr int) string {
	return filepath.Join(a.Dir, fmt.Sprintf("jira-%d-status.json", pr))
}

// spawnJira runs one Jira phase ("prepare" | "auto" | "apply"), the headless haiku
// session behind the guard or the PANOPTICON_JIRA_CMD stub, and returns its status: the
// stub's status file, else the session's final reply. The stub sees PANOPTICON_JIRA_PHASE
// / _KEY / _PR / _PREDICTED, the guard's PANOPTICON_JIRA_GUARD_PHASE / _SITE / _KEY / _PLAN, and
// PANOPTICON_STATUS_FILE.
func (a *App) spawnJira(u JiraUpdate, phase, predicted string) (jiraStatus, error) {
	_ = os.MkdirAll(a.Dir, 0o755)
	statusFile := a.JiraStatusFilePath(u.PR)
	_ = os.Remove(statusFile)
	plan, _ := json.Marshal(u.Writes)
	env := append(os.Environ(),
		"PANOPTICON_STATUS_FILE="+statusFile,
		"PANOPTICON_JIRA_PHASE="+phase,
		"PANOPTICON_JIRA_KEY="+u.Key,
		"PANOPTICON_JIRA_PR="+itoa(u.PR),
		"PANOPTICON_JIRA_PREDICTED="+predicted,
		jiraGuardPhaseEnv+"="+phase,
		jiraGuardSiteEnv+"="+a.JiraSite,
		jiraGuardKeyEnv+"="+u.Key,
		jiraGuardPlanEnv+"="+string(plan))

	var c *exec.Cmd
	if stub := os.Getenv("PANOPTICON_JIRA_CMD"); stub != "" {
		c = exec.Command("bash", "-c", stub)
	} else {
		if _, err := exec.LookPath("claude"); err != nil {
			return jiraStatus{}, errors.New("claude not found on PATH (required for the Jira update)")
		}
		if err := checkJiraGuard(env); err != nil {
			return jiraStatus{}, err
		}
		prompt, tools, deny := jiraPreparePrompt(u, a.JiraSite, predicted), []string{barndoorSearch, barndoorDescribe, barndoorExecute}, barndoorConfirm
		switch phase {
		case "auto":
			prompt = jiraAutoPrompt(u, a.JiraSite, predicted)
		case "apply":
			prompt, tools, deny = jiraApplyPrompt(u), []string{barndoorSearch, barndoorDescribe, barndoorExecute, barndoorConfirm}, ""
		}
		args := []string{"-p", prompt, "--output-format", "json", "--model", jiraModel,
			"--settings", jiraGuardSettings(), "--allowedTools", strings.Join(tools, ",")}
		if deny != "" {
			args = append(args, "--disallowedTools", deny)
		}
		c = exec.Command("claude", args...)
	}
	c.Dir = a.cloneDir()
	c.Env = env
	out, _ := c.Output()
	raw := string(out)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- jira %s #%d session raw ---\n%s\n", phase, u.PR, raw))
	}
	if b, err := os.ReadFile(statusFile); err == nil && strings.TrimSpace(string(b)) != "" {
		if st, perr := parseJiraStatus(string(b)); perr == nil {
			return st, nil
		}
	}
	if strings.TrimSpace(raw) != "" {
		if st, perr := parseJiraStatus(unwrapResult(raw)); perr == nil {
			return st, nil
		}
	}
	errFile := fmt.Sprintf("jira-%d-last-error.txt", u.PR) // apart from a fix job's job-<n>-last-error.txt
	a.writeSessionError(errFile, fmt.Sprintf("jira #%d %s", u.PR, phase), raw, statusFile)
	return jiraStatus{}, fmt.Errorf("could not parse the Jira %s session's status (see %s)", phase, errFile)
}

// predictFixVersion is PredictFixVersion on this App's clone and workflow settings.
func (a *App) predictFixVersion(base string) string {
	return PredictFixVersion(a.cloneDir(), base, a.BaseBranch, a.VersionFiles)
}

// PrepareJira runs the read-only prepare session for a preparing update and returns it
// ready (a validated plan), done (nothing to change) or failed. now stamps PreparedAt.
func (a *App) PrepareJira(u JiraUpdate, now time.Time) JiraUpdate {
	u.Writes, u.PreparedAt = nil, ""
	st, err := a.spawnJira(u, "prepare", a.predictFixVersion(u.Base))
	switch {
	case err != nil:
		u.State, u.Summary = JiraFailed, "prepare: "+err.Error()
	case st.Status == "nothing" || (st.Status == "ready" && len(st.Writes) == 0):
		u.State, u.Summary = JiraDone, orElse(st.Summary, "nothing to change")
	case st.Status == "ready":
		if verr := validatePlan(a.JiraSite, u.Key, st.Writes); verr != nil {
			u.State, u.Summary = JiraFailed, "prepare proposed a write panopticon does not allow: "+verr.Error()
			return u
		}
		u.State, u.Summary, u.Writes = JiraReady, st.Summary, st.Writes
		u.PreparedAt = now.UTC().Format(time.RFC3339)
	default:
		u.State, u.Summary = JiraFailed, "prepare: "+orElse(st.Summary, "status "+st.Status)
	}
	return u
}

// RunJira runs the first session for a preparing update, by the jira-approval setting:
// AutoJira (auto, the default) or PrepareJira (approve).
func (a *App) RunJira(u JiraUpdate, now time.Time) JiraUpdate {
	if a.JiraApproval == "approve" {
		return a.PrepareJira(u, now)
	}
	return a.AutoJira(u, now)
}

// AutoJira runs the auto session for a preparing update: it applies what the ticket needs
// and returns the update done, or failed. A write that did not go through comes back as
// a plan, and the update falls back to approval: ready, with only those writes, stamped
// now like a prepared plan.
func (a *App) AutoJira(u JiraUpdate, now time.Time) JiraUpdate {
	u.Writes, u.PreparedAt = nil, ""
	st, err := a.spawnJira(u, "auto", a.predictFixVersion(u.Base))
	switch {
	case err != nil:
		u.State, u.Summary = JiraFailed, "auto: "+err.Error()
	case st.Status == "done" || st.Status == "nothing":
		u.State, u.Summary = JiraDone, orElse(st.Summary, "updated")
	case st.Status == "held" && len(st.Writes) == 0:
		u.State, u.Summary = JiraFailed, "auto: a write did not go through, but the session did not say which — check "+u.Key+" in Jira, then r to re-check"
	case st.Status == "held":
		if verr := validatePlan(a.JiraSite, u.Key, st.Writes); verr != nil {
			u.State, u.Summary = JiraFailed, "auto: a held write is not one panopticon allows: "+verr.Error()
			return u
		}
		u.State, u.Summary, u.Writes = JiraReady, "needs your approval: "+orElse(st.Summary, "a write did not go through"), st.Writes
		u.PreparedAt = now.UTC().Format(time.RFC3339)
	default:
		u.State, u.Summary = JiraFailed, "auto: "+orElse(st.Summary, "status "+st.Status)
	}
	return u
}

// ApplyJira runs the apply session for a plan the user accepted and returns the update
// done or failed. The plan is cleared either way: a retry (r) re-reads the ticket, so it
// plans only what is still needed.
func (a *App) ApplyJira(u JiraUpdate) JiraUpdate {
	if err := validatePlan(a.JiraSite, u.Key, u.Writes); err != nil || len(u.Writes) == 0 {
		u.State, u.Summary, u.Writes = JiraFailed, "apply: no valid plan to apply — r to re-check", nil
		return u
	}
	st, err := a.spawnJira(u, "apply", "")
	u.Writes = nil
	switch {
	case err != nil:
		u.State, u.Summary = JiraFailed, "apply: "+err.Error()
	case st.Status == "done":
		u.State, u.Summary = JiraDone, orElse(st.Summary, "updated")
	default:
		u.State, u.Summary = JiraFailed, "apply: "+orElse(st.Summary, "status "+st.Status)
	}
	return u
}
