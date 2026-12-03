package core

import (
	"encoding/json"
	"errors"
	"fmt"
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
// work goes to two headless haiku sessions that reach Jira only through the Barndoor
// gateway, where every Jira write is audited: it returns a pending_write_id instead
// of running, and runs only once that id is confirmed.
//
//  1. prepare: reads the ticket and queues the needed writes (each comes back as a
//     pending write). The session has no confirm tool, so it cannot apply anything.
//  2. the user reviews the queued writes in the `watch` Jira panel (key J) and accepts.
//  3. confirm: confirms exactly the approved pending_write_ids. Its only tool is
//     confirm_write_operation, so it can do nothing else.
//
// Barndoor pending writes are single-use and expire after 24h, so the store is persisted
// (jira.json) and a stale preview is re-prepared instead of confirmed.

// jiraModel is the model both Jira sessions run on: the work is a few scripted tool
// calls, so it does not need the job-session model (FixModel).
const jiraModel = "haiku"

// jiraPendingTTL is how long a prepared preview is offered for confirmation. Barndoor
// expires a pending write after 24h; an hour of margin keeps a confirm from racing it.
const jiraPendingTTL = 23 * time.Hour

// Barndoor tool names and the Atlassian site the sessions use.
const (
	barndoorSearch   = "mcp__claude_ai_Barndoor__search_tools"
	barndoorDescribe = "mcp__claude_ai_Barndoor__describe_tools"
	barndoorExecute  = "mcp__claude_ai_Barndoor__execute_tool"
	barndoorConfirm  = "mcp__claude_ai_Barndoor__confirm_write_operation"
	jiraServerID     = "atlassian-official"
	jiraCloudID      = "life360.atlassian.net"
)

// JiraState is where a merged PR's Jira update stands.
type JiraState string

const (
	JiraPreparing  JiraState = "preparing"  // prepare session queued or running
	JiraReady      JiraState = "ready"      // writes queued, awaiting the user's accept
	JiraConfirming JiraState = "confirming" // confirm session running
	JiraDone       JiraState = "done"       // applied, or nothing needed changing
	JiraSkipped    JiraState = "skipped"    // no [KEY] in the PR title
	JiraFailed     JiraState = "failed"     // a session failed (r re-prepares)
)

// PendingWrite is one audited Barndoor write awaiting confirmation: the id
// confirm_write_operation takes, and Barndoor's own description of the write.
type PendingWrite struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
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
	Writes     []PendingWrite `json:"writes,omitempty"`
	PreparedAt string         `json:"preparedAt,omitempty"` // RFC3339, when Writes were queued
}

// Expired reports whether the queued writes are too old to confirm safely.
func (u JiraUpdate) Expired(now time.Time) bool {
	t, err := time.Parse(time.RFC3339, u.PreparedAt)
	return err != nil || now.Sub(t) > jiraPendingTTL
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

// jiraKeyRe matches the title convention's leading bracketed key: "[MOB-12345] …".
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
// since approval needs the TUI, but a merge it detects is gone from state.json once it
// prunes it, so the next watch could never see it. Recording the entry as preparing
// lets that watch's startup reconcile prepare it. Returns the entries added.
func (a *App) RecordMergedJira(merged []DispRec) ([]JiraUpdate, error) {
	s := a.LoadJira()
	added := s.AddMerged(merged)
	if len(added) == 0 {
		return nil, nil
	}
	return added, a.SaveJira(s)
}

// Reconcile fixes up updates a previous watch left in flight: a prepare has no side
// effects, so preparing entries are returned to be run again; a confirm may or may not
// have applied, so confirming entries fail with a note to check the ticket.
func (s *JiraStore) Reconcile() (reprepare []JiraUpdate) {
	for _, u := range s.List() {
		switch u.State {
		case JiraPreparing:
			reprepare = append(reprepare, u)
		case JiraConfirming:
			u.State = JiraFailed
			u.Summary = "panopticon stopped while confirming — check " + u.Key + " in Jira, then r to re-check"
			u.Writes = nil
			s.Put(u)
		}
	}
	return reprepare
}

// ---- fix version prediction --------------------------------------------------------

// Version files on develop that the release bump PR edits (the which-version skill's
// "next cut" source): iOS's xcconfig, Android's gradle.properties.
const (
	iosVersionFile     = "Life360/SupportingFiles/BuildConfigs/BuildNumber.xcconfig"
	androidVersionFile = "gradle.properties"
)

var (
	iosVersionRe     = regexp.MustCompile(`(?m)^MY_BUNDLE_SHORT_VERSION[ \t]*=[ \t]*([0-9]+\.[0-9]+(\.[0-9]+)?)`)
	androidVersionRe = regexp.MustCompile(`(?m)^life360\.versionName=([0-9]+\.[0-9]+)`)
)

// PredictFixVersion returns the release a PR merged into develop is on track for, read
// from origin/develop's version file in the clone, e.g. "26.49.0". It is "" when the PR
// did not merge into develop (a release-branch fix has no "next cut"), there is no
// clone, or neither version file parses. It reads the clone's last fetch of develop.
func PredictFixVersion(clone, base string) string {
	if base != "develop" || clone == "" {
		return ""
	}
	show := func(path string) string {
		out, err := exec.Command("git", "-C", clone, "show", "origin/develop:"+path).Output()
		if err != nil {
			return ""
		}
		return string(out)
	}
	return parseVersionFiles(show(iosVersionFile), show(androidVersionFile))
}

// parseVersionFiles extracts the next-cut version from the iOS xcconfig or, failing
// that, Android's gradle.properties, normalized to major.minor.patch ("26.49" → "26.49.0").
func parseVersionFiles(ios, android string) string {
	v := ""
	if m := iosVersionRe.FindStringSubmatch(ios); m != nil {
		v = m[1]
	} else if m := androidVersionRe.FindStringSubmatch(android); m != nil {
		v = m[1]
	}
	if v != "" && strings.Count(v, ".") == 1 {
		v += ".0"
	}
	return v
}

// ---- the two sessions ----------------------------------------------------------------

// jiraStatus is the status-file contract of both Jira sessions.
type jiraStatus struct {
	Status  string         `json:"status"` // prepare: ready | nothing | failed; confirm: done | failed
	Summary string         `json:"summary"`
	Writes  []PendingWrite `json:"writes"`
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

// jiraPrepareTools lets the prepare session find, read and call Jira tools through
// Barndoor, but not confirm, so every write it makes stays a pending preview.
var jiraPrepareTools = strings.Join([]string{"Read", barndoorSearch, barndoorDescribe, barndoorExecute}, ",")

// jiraPreparePrompt asks for the transition to Done and, when Jira left it empty, the
// predicted Fix Version, each queued as a pending write and none confirmed.
func jiraPreparePrompt(u JiraUpdate, predicted string) string {
	project := u.Key[:strings.IndexByte(u.Key, '-')]
	fix := "There is no predicted release for this PR (it did not merge into develop, or the version file could not be read), so do NOT set a Fix Version; say so in the summary."
	if predicted != "" {
		fix = fmt.Sprintf("If fixVersions is EMPTY: call getJiraProjectVersions with projectIdOrKey %q, status [\"unreleased\"] and query %q. "+
			"If exactly one version's name contains %q, call editJiraIssue to set fixVersions to that one version (by id). "+
			"If none or several match, do not set it; say so in the summary. If fixVersions is already set, leave it.", project, predicted, predicted)
	}
	return fmt.Sprintf(
		"Automated Jira update for a merged pull request. Reach Jira ONLY through the Barndoor gateway: "+
			"server_id %q, cloudId %q. Read each tool's inputSchema from search_tools (or describe_tools) before its first call and use those exact parameter names.\n\n"+
			"Pull request: %s\nTitle: %q\nMerged into: %s\nTicket: %s\n\n"+
			"1. getJiraIssue %s: note its current status and fixVersions.\n"+
			"2. Status: if it is already Done, leave it. Otherwise listJiraIssueTransitions; if a transition goes directly to the status Done, "+
			"call transitionJiraIssue with that transitionId. If none goes directly to Done, do not transition; name the current status in the summary.\n"+
			"3. Fix Version: %s\n\n"+
			"STRICT RULES FOR THIS AUTOMATED RUN:\n"+
			"- Only these writes, only on %s: transitionJiraIssue and editJiraIssue (fixVersions only). No comments, no other fields, no other tickets, no other servers.\n"+
			"- Every write returns an audit response with a pending_write_id instead of running. Do NOT confirm it: a human reviews and confirms in another tool. You have no confirm tool.\n"+
			"- Write ONLY this JSON object to the file at the PANOPTICON_STATUS_FILE environment variable:\n"+
			"  {\"status\":\"ready\",\"summary\":\"<one line: current status and fix version, and what the queued writes change>\",\"writes\":[{\"id\":\"<pending_write_id>\",\"summary\":\"<the audit summary>\"}]}\n"+
			"  When nothing needs changing, use {\"status\":\"nothing\",\"summary\":\"<why>\"}; on any error, {\"status\":\"failed\",\"summary\":\"<what went wrong>\"}.",
		jiraServerID, jiraCloudID, u.URL, u.Title, u.Base, u.Key, u.Key, fix, u.Key)
}

// jiraConfirmPrompt confirms exactly the writes the user accepted in the Jira panel.
func jiraConfirmPrompt(u JiraUpdate) string {
	var ids strings.Builder
	for _, w := range u.Writes {
		fmt.Fprintf(&ids, "- %s — %s\n", w.ID, w.Summary)
	}
	return fmt.Sprintf(
		"A human has reviewed each pending Jira write below for %s in a separate tool (panopticon) and approved every one of them by name. "+
			"Call %s once per pending_write_id below, with exactly that id and nothing else. Do not call any other tool, and do not re-run or change any write.\n\n%s\n"+
			"When done, write ONLY this JSON to the file at the PANOPTICON_STATUS_FILE environment variable: "+
			"{\"status\":\"done\",\"summary\":\"<one line: what changed>\"} if every confirm succeeded, otherwise "+
			"{\"status\":\"failed\",\"summary\":\"<which writes failed and why>\"}.",
		u.Key, barndoorConfirm, ids.String())
}

// JiraStatusFilePath is the per-PR status file of the Jira sessions (apart from the
// job-<n>-status.json a remediation session on the same PR may still be using).
func (a *App) JiraStatusFilePath(pr int) string {
	return filepath.Join(a.Dir, fmt.Sprintf("jira-%d-status.json", pr))
}

// spawnJira runs one Jira phase ("prepare" | "confirm"), the headless haiku session or
// the PANOPTICON_JIRA_CMD stub, and returns its status. The status file is authoritative,
// with the claude -p envelope as fallback. The stub sees PANOPTICON_JIRA_PHASE / _KEY /
// _PR / _PREDICTED / _WRITES (space-separated ids) and PANOPTICON_STATUS_FILE.
func (a *App) spawnJira(u JiraUpdate, phase, predicted string) (jiraStatus, error) {
	_ = os.MkdirAll(a.Dir, 0o755)
	statusFile := a.JiraStatusFilePath(u.PR)
	_ = os.Remove(statusFile)
	ids := make([]string, len(u.Writes))
	for i, w := range u.Writes {
		ids[i] = w.ID
	}
	env := append(os.Environ(),
		"PANOPTICON_STATUS_FILE="+statusFile,
		"PANOPTICON_JIRA_PHASE="+phase,
		"PANOPTICON_JIRA_KEY="+u.Key,
		"PANOPTICON_JIRA_PR="+itoa(u.PR),
		"PANOPTICON_JIRA_PREDICTED="+predicted,
		"PANOPTICON_JIRA_WRITES="+strings.Join(ids, " "))

	var c *exec.Cmd
	if stub := os.Getenv("PANOPTICON_JIRA_CMD"); stub != "" {
		c = exec.Command("bash", "-c", stub)
	} else {
		if _, err := exec.LookPath("claude"); err != nil {
			return jiraStatus{}, errors.New("claude not found on PATH (required for the Jira update)")
		}
		// --allowedTools only pre-approves; a user's own allow rules or permission mode
		// could still admit more, so each phase also denies the tool it must never use.
		prompt, tools, deny := jiraPreparePrompt(u, predicted), jiraPrepareTools, barndoorConfirm
		if phase == "confirm" {
			prompt, tools, deny = jiraConfirmPrompt(u), barndoorConfirm, barndoorExecute
		}
		c = exec.Command("claude", "-p", prompt, "--output-format", "json",
			"--allowedTools", tools, "--disallowedTools", deny, "--model", jiraModel)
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

// PrepareJira runs the prepare session for a preparing update and returns it ready
// (writes queued), done (nothing to change) or failed. now stamps PreparedAt.
func (a *App) PrepareJira(u JiraUpdate, now time.Time) JiraUpdate {
	u.Writes, u.PreparedAt = nil, ""
	st, err := a.spawnJira(u, "prepare", PredictFixVersion(a.cloneDir(), u.Base))
	switch {
	case err != nil:
		u.State, u.Summary = JiraFailed, "prepare: "+err.Error()
	case st.Status == "nothing" || (st.Status == "ready" && len(st.Writes) == 0):
		u.State, u.Summary = JiraDone, orElse(st.Summary, "nothing to change")
	case st.Status == "ready":
		for _, w := range st.Writes {
			if strings.TrimSpace(w.ID) == "" {
				u.State, u.Summary = JiraFailed, "prepare returned a write with no pending_write_id"
				return u
			}
		}
		u.State, u.Summary, u.Writes = JiraReady, st.Summary, st.Writes
		u.PreparedAt = now.UTC().Format(time.RFC3339)
	default:
		u.State, u.Summary = JiraFailed, "prepare: "+orElse(st.Summary, "status "+st.Status)
	}
	return u
}

// ConfirmJira runs the confirm session for an update the user accepted and returns it
// done or failed. Writes are cleared either way: a pending id is single-use, so a retry
// must start from a fresh prepare.
func (a *App) ConfirmJira(u JiraUpdate) JiraUpdate {
	st, err := a.spawnJira(u, "confirm", "")
	u.Writes = nil
	switch {
	case err != nil:
		u.State, u.Summary = JiraFailed, "confirm: "+err.Error()
	case st.Status == "done":
		u.State, u.Summary = JiraDone, orElse(st.Summary, "updated")
	default:
		u.State, u.Summary = JiraFailed, "confirm: "+orElse(st.Summary, "status "+st.Status)
	}
	return u
}
