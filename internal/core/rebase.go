package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// cloneDir returns the optional local-clone hint if it is an existing directory,
// used only as the session's cwd (a hint — panopticon does not run git in it).
func (a *App) cloneDir() string {
	if a.ClonePath == "" {
		return ""
	}
	if fi, err := os.Stat(a.ClonePath); err == nil && fi.IsDir() {
		return a.ClonePath
	}
	return ""
}

// workDir picks the directory to spawn a session process in: the job's reported
// workspace if it STILL EXISTS on disk (a delegated worktree can be torn down
// between turns), else the optional clone hint, else "" (inherit panopticon's
// own cwd and let the resumed session re-establish its workspace, per the
// delegation model). Guarding on existence avoids an exec `chdir … no such file
// or directory` crash when the worktree the session created is already gone.
func (a *App) workDir(j Job) string {
	if j.Workspace != "" {
		if fi, err := os.Stat(j.Workspace); err == nil && fi.IsDir() {
			return j.Workspace
		}
	}
	return a.cloneDir()
}

func isDir(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// fixStatus is the session status contract, shared by rebase, CI, feedback and
// approve/push.
//   - rebase:   resolved | nothing_to_do | needs_input | failed | pushed
//   - ci:       fixed | retried | nothing_to_do | needs_input | failed | pushed  (+ related)
//   - feedback: prepared | nothing_to_do | needs_input | failed | pushed
//
// Pushed is a redundant, low-ambiguity escape hatch for the "status" enum: a
// session resumed mid-conversation (e.g. the operator typing "looks good, push
// it" straight into the muxed PTY rather than using the `p` action) can drift
// to a plain-English status word — "done" — that the *original* dispatch
// prompt never taught it, days/turns after that prompt's exact wording faded
// from context. Off-enum words like "done"/"complete" are deliberately
// ambiguous (see readyReviewSynonyms) since they usually mean "prepared, not
// yet pushed" — but that reading was wrong here: the session HAD already
// pushed. Pushed:true is a single boolean the session is likely to set
// correctly even when it forgets the precise "status" literal, and it takes
// priority over any such ambiguous word (see NormalizeStatus).
type fixStatus struct {
	Status    string `json:"status"`
	Summary   string `json:"summary"`
	Question  string `json:"question"`
	Diff      string `json:"diff"`      // unified diff text or a path the session wrote
	Workspace string `json:"workspace"` // where the session set up its isolated work
	Related   bool   `json:"related"`   // CI only
	Channel   string `json:"channel"`   // beg only: resolved target channel (#name or id)
	Pushed    bool   `json:"pushed"`    // true once the branch has been pushed to its remote
}

// sliceObj keeps the substring from the first '{' to the last '}'.
func sliceObj(s string) string {
	i := strings.IndexByte(s, '{')
	if i < 0 {
		return s
	}
	j := strings.LastIndexByte(s, '}')
	if j < i {
		return s[i:]
	}
	return s[i : j+1]
}

var fenceLine = regexp.MustCompile("(?m)^[ \t]*```.*$")

// stripFences removes markdown code-fence lines (```/```json).
func stripFences(s string) string { return fenceLine.ReplaceAllString(s, "") }

// balanceClose appends up to 8 missing }/] closers when the only defect is
// unclosed containers at EOF (respecting string/escape state); it refuses (returns
// s unchanged) on unmatched/mismatched closers or an unterminated string.
func balanceClose(s string) string {
	var stack []byte
	instr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if instr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				instr = false
			}
			continue
		}
		switch c {
		case '"':
			instr = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) == 0 {
				return s
			}
			top := stack[len(stack)-1]
			if (c == '}' && top == '{') || (c == ']' && top == '[') {
				stack = stack[:len(stack)-1]
			} else {
				return s
			}
		}
	}
	if instr || len(stack) == 0 || len(stack) > 8 {
		return s
	}
	var b strings.Builder
	b.WriteString(s)
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == '{' {
			b.WriteByte('}')
		} else {
			b.WriteByte(']')
		}
	}
	return b.String()
}

// extractSessionID returns the session_id from a claude -p envelope, or "".
func extractSessionID(raw string) string {
	var env map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &env) != nil {
		return ""
	}
	if sidRaw, ok := env["session_id"]; ok {
		var sid string
		if json.Unmarshal(sidRaw, &sid) == nil {
			return sid
		}
	}
	return ""
}

// unwrapResult returns the envelope's .result string (a claude -p wrapper) when
// present and the top-level object is NOT itself the status object; else raw.
func unwrapResult(raw string) string {
	var env map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &env) != nil {
		return raw
	}
	if _, hasStatus := env["status"]; hasStatus {
		return raw // top-level object already looks like the contract
	}
	if res, ok := env["result"]; ok {
		var s string
		if json.Unmarshal(res, &s) == nil {
			return s
		}
	}
	return raw
}

// parseStatusLenient extracts and parses a status object from arbitrary text
// (status file, or a chatty session reply): slice to the outermost braces, drop
// fences, bounded brace-balance, then Unmarshal. Requires a non-empty status.
func parseStatusLenient(s string) (fixStatus, error) {
	p := sliceObj(stripFences(strings.TrimSpace(s)))
	if !json.Valid([]byte(p)) {
		p = balanceClose(p)
	}
	var st fixStatus
	if err := json.Unmarshal([]byte(p), &st); err != nil {
		return fixStatus{}, fmt.Errorf("unparseable status: %v", err)
	}
	if st.Status == "" {
		return fixStatus{}, errors.New("status object missing \"status\"")
	}
	return st, nil
}

// parseFixOutput is the tolerant stdout fallback: unwrap the envelope (capturing
// session_id), then leniently extract the status object from .result / raw.
func parseFixOutput(raw string) (fixStatus, string, error) {
	sid := extractSessionID(raw)
	st, err := parseStatusLenient(unwrapResult(raw))
	return st, sid, err
}

// pushClause tells the interactive watched session whether it may push autonomously
// (auto) or must prepare-and-stop for the operator (confirm/off). This is remapped for
// the Phase-2 model where a job IS an interactive muxed session: in confirm/off mode the
// session prepares the change and WAITS for the operator to steer or push it (with `p`)
// in the watched session — there is no unattended auto-push (the accepted regression).
func (a *App) pushClause() string {
	if a.AutoFix == "auto" {
		return "You are authorized to push the head branch autonomously with --force-with-lease when the change is ready, then report {\"status\":\"pushed\",...}."
	}
	return "Do NOT push on your own. Prepare the change and STOP before pushing: report the prepared change (status \"prepared\"/\"ready\") and WAIT for the operator to steer or push it in this watched session."
}

func (a *App) cloneHint() string {
	if a.ClonePath != "" {
		return fmt.Sprintf(" A local clone may exist at %q (optional hint).", a.ClonePath)
	}
	return ""
}

// promptFor builds the delegated-workspace task prompt for a job. panopticon hands
// the session the goal + context and trusts it to set up its own isolated
// workspace (via the local dev conventions / worktree tooling) and run git itself.
func (a *App) promptFor(j Job) string {
	setup := "Set up an isolated workspace the way this local environment does — use the local dev conventions / worktree tooling; do NOT modify the user's primary working checkout."
	if a.LaunchesInWorktree() {
		setup = "You have been started in this PR's own worktree (your current working directory, on the PR's head branch) — do the work there; do NOT create another worktree or modify the user's primary working checkout."
	}
	report := `When done, write ONLY your final JSON status object — {"status":"<state>","summary":"<one paragraph>","diff":"<unified diff or a path you wrote>","workspace":"<where you worked>","question":"<only if needs_input>","pushed":<true|false>%s} — to the file at the path in the PANOPTICON_STATUS_FILE environment variable. Set "pushed":true whenever you have pushed the branch to its remote, and re-write this file EVERY time that becomes true — including later in this same conversation, e.g. if the operator asks you to push after your initial report. "pushed":true is authoritative over "status" even if by then you phrase status as something other than the literal word "pushed". If you find there is NOTHING TO DO (e.g. no conflict to resolve, the failure is already fixed on the branch, or all the feedback is already addressed), make no changes and report status "nothing_to_do" with a summary of why. It is fine to also explain your work in your normal reply.`
	if j.Kind == "ci" {
		report = fmt.Sprintf(report, `,"related":<true|false>`)
		return fmt.Sprintf(
			"You are triaging a failing CI pipeline for pull request #%d in repo %s (head %q, base %q). "+
				"Failing Buildkite build(s): %s. %s "+
				"Use the buildkite MCP tools (mcp__buildkite__get_build / read_logs / get_failed_executions) to fetch the "+
				"build and logs. Decide whether the failure is caused by this branch's changes or is infra/flaky/unrelated. "+
				"If RELATED: fix it in your workspace (validate with the build where feasible); status \"fixed\" (related:true). %s "+
				"If UNRELATED: write a concise triage summary and retry the pipeline via mcp__buildkite__retry_job (or "+
				"create_build); status \"retried\" (related:false), never push. "+
				"You may ask a clarifying question at any point with status \"needs_input\".%s %s",
			j.Number, a.Repo, j.Branch, j.Base, joinOr(j.BuildURLs, "(none provided)"),
			setup, a.pushClause(), a.cloneHint(), report)
	}
	if j.Kind == "feedback" {
		report = fmt.Sprintf(report, "")
		return fmt.Sprintf(
			"Address the open code-review feedback on pull request #%d in repo %s (head %q, base %q) by running the "+
				"skill: /address-pr-feedback %d. "+
				"STRICT OVERRIDES FOR THIS AUTOMATED RUN (they take precedence over the skill's interactive steps): "+
				"(1) %s "+
				"(2) Source and assess the PR's open review feedback, then implement the clear, low-risk changes to "+
				"address it IN YOUR WORKSPACE; validate with the module build where feasible. "+
				"(3) Do NOT wait for interactive plan approval — proceed autonomously. If a finding is ambiguous or "+
				"needs a product decision, STOP and report status \"needs_input\" with a \"question\"; the user steers. "+
				"(4) Do NOT reply to reviewers or post any GitHub comments — the user reviews and approves in panopticon first. "+
				"(5) %s "+
				"When the changes are prepared, report status \"prepared\".%s %s",
			j.Number, a.Repo, j.Branch, j.Base, j.Number,
			setup, a.pushClause(), a.cloneHint(), report)
	}
	report = fmt.Sprintf(report, "")
	return fmt.Sprintf(
		"You are resolving a merge conflict for pull request #%d in repo %s (head %q, base %q). %s "+
			"In that workspace, rebase the head branch onto the base and resolve every conflict faithfully, preserving the "+
			"PR's intent; validate with the module build where feasible. %s "+
			"You may ask a clarifying question with status \"needs_input\".%s %s",
		j.Number, a.Repo, j.Branch, j.Base, setup, a.pushClause(), a.cloneHint(), report)
}

func joinOr(xs []string, def string) string {
	if len(xs) == 0 {
		return def
	}
	return strings.Join(xs, ", ")
}

// writeJobError stashes the raw session stdout + status-file contents to a
// per-job diagnostic so a parse failure is inspectable after the fact.
func (a *App) writeJobError(number int, raw, statusFile string) {
	_ = os.MkdirAll(a.Dir, 0o755)
	sf := "<none>"
	if b, e := os.ReadFile(statusFile); e == nil {
		sf = string(b)
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "panopticon job #%d session-status parse failure @ %s\n\n", number, nowUTC())
	fmt.Fprintf(&buf, "--- status file (%s) ---\n%s\n\n", statusFile, sf)
	fmt.Fprintf(&buf, "--- raw session stdout (untruncated) ---\n%s\n", raw)
	_ = os.WriteFile(filepath.Join(a.Dir, fmt.Sprintf("job-%d-last-error.txt", number)), []byte(buf.String()), 0o644)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- JOB #%d STATUS PARSE FAILED ---\n%s\n", number, raw))
	}
}

// readyReviewSynonyms are session statuses that mean "work prepared, awaiting
// review" — normalized to JobReadyReview so an off-enum word never hard-fails.
var readyReviewSynonyms = map[string]bool{
	"resolved": true, "fixed": true, "prepared": true, "done": true,
	"complete": true, "completed": true, "ready": true, "ok": true,
	"success": true, "succeeded": true,
	// beg compose phase: the message is drafted and awaiting the user's TUI approval.
	"composed": true, "drafted": true,
}

// NormalizeStatus maps a (possibly off-enum) session status to a job state,
// forgivingly: known terminal/interim states pass through; Pushed:true (see
// fixStatus) outranks an ambiguous status word — including a ready-review
// synonym like "done" that would otherwise read as "prepared, not pushed"; a
// remaining ready-review synonym collapses to ready_review; an unknown status
// with a question is needs_input, with any work (summary/diff/workspace) is
// ready_review, and only an explicit "failed" or genuinely empty output
// becomes failed. An explicit "failed"/"retried"/a real needs_input question
// still win over Pushed — those are unambiguous terminal/blocking signals in
// their own right, not the kind of word Pushed exists to disambiguate.
func NormalizeStatus(st fixStatus) JobState {
	switch strings.ToLower(strings.TrimSpace(st.Status)) {
	case "pushed", "sent", "posted":
		return JobPushed
	case "retried":
		return JobRetried
	case "nothing_to_do", "nothing-to-do", "noop", "no-op", "no_op", "nothing", "no_changes", "no-changes", "no_change":
		if st.Pushed {
			return JobPushed
		}
		return JobNoop
	case "failed":
		return JobFailed
	case "needs_input", "needs-input", "question", "input":
		if st.Question != "" {
			return JobNeedsInput
		}
	default:
		if st.Pushed {
			return JobPushed
		}
		if readyReviewSynonyms[strings.ToLower(strings.TrimSpace(st.Status))] {
			return JobReadyReview
		}
	}
	// Off-enum / recovered: prefer the human-actionable interpretation.
	if st.Pushed {
		return JobPushed
	}
	if st.Question != "" {
		return JobNeedsInput
	}
	if st.Summary != "" || st.Diff != "" || st.Workspace != "" {
		return JobReadyReview
	}
	return JobFailed
}

// applyFixOutcome maps a (normalized) session status onto the job. panopticon runs
// no git — the diff/workspace are agent-reported; push happens inside the session.
func (a *App) applyFixOutcome(j Job, st fixStatus) Job {
	if st.Diff != "" {
		j.Diff = st.Diff
	}
	if st.Workspace != "" {
		j.Workspace = st.Workspace
	}
	switch NormalizeStatus(st) {
	case JobReadyReview:
		j.Summary = st.Summary
		j.Question = ""
		if strings.EqualFold(strings.TrimSpace(st.Status), "fixed") || st.Related {
			j.Related = true
		}
		if a.Debug && !readyReviewSynonyms[strings.ToLower(strings.TrimSpace(st.Status))] {
			a.appendDebug(fmt.Sprintf("--- job #%d: off-enum status %q treated as ready_review ---\n", j.Number, st.Status))
		}
		j.State = JobReadyReview
		return j
	case JobPushed:
		if st.Summary != "" {
			j.Summary = st.Summary
		}
		j.Question = ""
		j.State = JobPushed
		return j
	case JobRetried:
		j.Summary = st.Summary
		j.Question = ""
		j.Related = st.Related
		j.State = JobRetried
		return j
	case JobNoop:
		j.Summary = st.Summary
		j.Question = ""
		j.State = JobNoop
		return j
	case JobNeedsInput:
		j.Summary = st.Summary
		j.Question = st.Question
		j.State = JobNeedsInput
		return j
	default:
		msg := st.Summary
		if msg == "" {
			msg = "session produced no usable status/output"
		}
		return a.failJob(j, "session reported failure: "+msg)
	}
}

// CancelJob marks the job cancelled (for the `panopticon cancel <n>` CLI). A live
// interactive muxed session, when present, is torn down in the TUI mux layer (its `x`
// action closes the PTY); the CLI runs in a separate process and only updates the
// persisted record. Workspace teardown is delegated to the session; panopticon runs no git.
func (a *App) CancelJob(j Job) Job {
	j.State = JobCancelled
	return j
}

func (a *App) failJob(j Job, msg string) Job {
	j.State = JobFailed
	j.Error = msg
	return j
}

// StatusFilePath is the per-job status-file path a watched muxed session writes its
// final JSON status object to; the per-tick artifact sweep reads it.
func (a *App) StatusFilePath(number int) string {
	return filepath.Join(a.Dir, fmt.Sprintf("job-%d-status.json", number))
}

// RemoveStatusFile deletes the per-job status file so a fresh session for the same PR
// never inherits the previous session's report (the file is keyed by PR number).
func (a *App) RemoveStatusFile(number int) {
	_ = os.Remove(a.StatusFilePath(number))
}

// readJobStatus reads + tolerantly parses the per-job status file, if present.
func (a *App) readJobStatus(number int) (fixStatus, bool) {
	b, err := os.ReadFile(a.StatusFilePath(number))
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return fixStatus{}, false
	}
	st, perr := parseStatusLenient(string(b))
	if perr != nil {
		return fixStatus{}, false
	}
	return st, true
}

// ApplyReportedStatus reads the job's status file (if the watched muxed session wrote
// one) and applies it, returning the updated job and whether a status was present. Used
// by the per-tick artifact sweep so a session that reports a terminal status (e.g.
// "prepared"/"resolved" on a no-change run) flips the row live.
func (a *App) ApplyReportedStatus(j Job) (Job, bool) {
	if st, ok := a.readJobStatus(j.Number); ok {
		return a.applyFixOutcome(j, st), true
	}
	return j, false
}
