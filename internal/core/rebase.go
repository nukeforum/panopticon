package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"panopticon/pluginkit"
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

// fixStatus is the session status contract, shared by rebase, CI, feedback, review and
// approve/push.
//   - rebase:   resolved | nothing_to_do | needs_input | failed | pushed
//   - ci:       fixed | retried | nothing_to_do | needs_input | failed | pushed  (+ related)
//   - feedback: prepared | nothing_to_do | needs_input | failed | pushed
//   - review:   prepared | nothing_to_do | needs_input | failed | posted (→ pushed)
//   - stalled:  prepared | nothing_to_do | needs_input | failed | pushed  (+ waiting_on)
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
	// WaitingOn is who the PR waits on (stalled jobs; see WaitingOn). Stage 3's
	// decisions list will sit beside it.
	WaitingOn []WaitingOn `json:"waiting_on"`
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

// unwrapResult and cleanStatusJSON live in pluginkit, shared with plugins.
func unwrapResult(raw string) string  { return pluginkit.UnwrapResult(raw) }
func cleanStatusJSON(s string) string { return pluginkit.CleanStatusJSON(s) }

// parseStatusLenient extracts and parses a status object from arbitrary text
// (status file, or a chatty session reply): slice to the outermost braces, drop
// fences, bounded brace-balance, then Unmarshal. Requires a non-empty status.
func parseStatusLenient(s string) (fixStatus, error) {
	var st fixStatus
	if err := json.Unmarshal([]byte(cleanStatusJSON(s)), &st); err != nil {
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

// Job sessions are interactive: a person watches and steers each one. So the seed is the
// task as the user would type it (a feedback job is literally the skill invocation), and
// everything panopticon itself needs (PR context, where to work, the push policy and the
// status-file contract) goes into the appended system prompt, where it neither clutters
// the conversation nor ends up in a skill's arguments.

// SeedFor returns the first user message for a NEW job session.
func (a *App) SeedFor(j Job) string {
	switch j.Kind {
	case "feedback":
		return fmt.Sprintf("/address-pr-feedback %d", j.Number)
	case "review":
		return "review " + a.PRURL(j.Number)
	case "stalled":
		return a.stalledSeed(j)
	case "ci":
		return fmt.Sprintf("CI is failing on PR #%d (failing builds: %s). Work out whether this branch caused it. "+
			"If it did, fix it. If it's infra or flaky, retry it yourself: rerun the failed job if one of your tools can, "+
			"otherwise push an empty commit to start a new build. If the base branch already fixes it, a retry won't help: "+
			"bring the base in instead, as a change.",
			j.Number, joinOr(j.BuildURLs, "none recorded"))
	default: // rebase
		return fmt.Sprintf("Rebase PR #%d (%q) onto %q and resolve the conflicts, keeping the PR's intent.",
			j.Number, j.Branch, j.Base)
	}
}

// needsInputRule says when a job session may report "needs_input": panopticon shows that
// job as waiting on the user, so it must mean the user has to act.
const needsInputRule = `Report "needs_input" only when the user has to decide or do something before you can go on, ` +
	`and say what in "question". Never use it to wait for something that happens without the user ` +
	`(a build slot, CI, a review), or to say that nothing needs doing: keep waiting, or report the status that fits.`

// emptyCommitRetry lets a CI job retry a build on its own when no tool of the session's can
// rerun the failed job, even where it may not otherwise push.
const emptyCommitRetry = `To retry an infra or flaky failure when none of your tools can rerun the failed job, ` +
	`you may push an empty commit to the head branch (git commit --allow-empty, then a plain git push, never forced), ` +
	`whatever the push rule above says; then report "retried". `

// knownFailures points a CI job at the playbook's list of failures that aren't the PR's.
// The list stays in that file, which the user can edit: it is about one repo's builds,
// and stalled jobs read it too.
func (a *App) knownFailures() string {
	return fmt.Sprintf("Before you retry a build, run one or change code, read the section %q of %s, and only that section "+
		"(the rest is for another kind of job): it lists failures that look like the PR's fault but aren't, and what to do about each. "+
		"If one matches, do what it says instead of fixing the PR; where it and this contract differ, this contract wins. "+
		"If the file or the section is missing, go on without it. ", knownFailuresSection, a.StalledPlaybookPath())
}

// SystemPromptFor returns the panopticon contract appended to a job session's system
// prompt (claude --append-system-prompt), for new and resumed sessions alike.
func (a *App) SystemPromptFor(j Job) string {
	var b strings.Builder
	fmt.Fprintf(&b, "panopticon, the user's PR watcher, started this session for a %s job on PR #%d in %s (head %q, base %q). ",
		j.Kind, j.Number, a.Repo, j.Branch, j.Base)
	switch {
	case a.LaunchesInWorktree():
		b.WriteString("You are in the PR's own worktree, on its head branch: work here, not in another worktree or the user's primary checkout. ")
	case a.ClonePath != "":
		fmt.Fprintf(&b, "Work in an isolated worktree, set up the way this environment does it, never in the user's primary checkout (a clone is at %q). ", a.ClonePath)
	default:
		b.WriteString("Work in an isolated worktree, set up the way this environment does it, never in the user's primary checkout. ")
	}
	if j.Kind == "review" {
		// Someone else's PR: the only thing the session may publish is a review.
		b.WriteString("This PR belongs to someone else and the user reviewed or commented on it before; it has new commits since. " +
			"Never commit to or push its branch. ")
		if a.AutoFix == "auto" {
			b.WriteString("You may post your review to the PR once it is ready. ")
		} else {
			b.WriteString("Do not post your review or any comment to GitHub until the user tells you to. ")
		}
		fmt.Fprintf(&b, "Keep panopticon informed: whenever your state changes, overwrite the file named by $PANOPTICON_STATUS_FILE "+
			`with one JSON object: {"status": "prepared" | "posted" | "nothing_to_do" | "needs_input" | "failed", `+
			`"summary": "<one paragraph>", "question": "<only for needs_input>", "workspace": "<directory you worked in>", `+
			`"pushed": <true once you have posted the review>}. `+
			`Use "prepared" when your review is ready for the user to read, "posted" once it is on the PR, `+
			`"nothing_to_do" when the new commits need no review, and "needs_input" when you are waiting on the user. `)
		b.WriteString(needsInputRule)
		return b.String()
	}
	if j.Kind == "stalled" {
		a.stalledContract(&b, j)
		b.WriteString(needsInputRule)
		return b.String()
	}
	if a.AutoFix == "auto" {
		b.WriteString("You may push the head branch (git push --force-with-lease) once the change is ready. ")
	} else {
		b.WriteString("Do not push until the user tells you to. ")
	}
	statuses := `"prepared" | "pushed" | "nothing_to_do" | "needs_input" | "failed"`
	related, retried := "", ""
	if j.Kind == "ci" {
		b.WriteString(a.knownFailures())
		b.WriteString(emptyCommitRetry)
		retried = `"retried" once you have retried the failing build, `
		statuses = `"prepared" | "pushed" | "retried" | "nothing_to_do" | "needs_input" | "failed"`
		related = `, "related": <true if this branch caused the failure>`
	}
	fmt.Fprintf(&b, "Keep panopticon informed: whenever your state changes, overwrite the file named by $PANOPTICON_STATUS_FILE "+
		`with one JSON object: {"status": %s%s, "summary": "<one paragraph>", "question": "<only for needs_input>", `+
		`"workspace": "<directory you worked in>", "pushed": <true once you have pushed>}. `+
		`Use "prepared" when the change is ready for the user's review, %s"nothing_to_do" when no change is needed, `+
		`and "needs_input" when you are waiting on the user. `,
		statuses, related, retried)
	b.WriteString(needsInputRule)
	return b.String()
}

// DefaultReviewModel is the model re-review sessions start in when neither
// PANOPTICON_REVIEW_MODEL nor config.json names one.
const DefaultReviewModel = "opus"

// ModelFor is the claude --model a new job session of the given kind starts in: the
// review model for a re-review of an OTHERS PR, the fix model for every SELF kind.
func (a *App) ModelFor(kind string) string {
	if kind == "review" {
		return a.ReviewModel
	}
	return a.FixModel
}

// PushInstruction is what the `p` key types into a job's session to publish its prepared
// work: for a review job, posting the review (the branch is someone else's: never a push);
// otherwise pushing the head branch. In auto mode the contract already authorized it.
func (a *App) PushInstruction(j Job) string {
	if j.Kind == "review" {
		if a.AutoFix == "auto" {
			return "post it"
		}
		return `The review looks good — post it to the PR now, then report {"status":"posted","pushed":true}.`
	}
	if a.AutoFix == "auto" {
		return "push it"
	}
	return `The change looks good — push the head branch now with git push --force-with-lease, then report {"status":"pushed","pushed":true}.`
}

func joinOr(xs []string, def string) string {
	if len(xs) == 0 {
		return def
	}
	return strings.Join(xs, ", ")
}

// briefPrefix is out.Brief() leading a parenthetical ("exit status 1: boom; "), or "".
func briefPrefix(out pluginkit.SessionOutput) string {
	if b := out.Brief(); b != "" {
		return b + "; "
	}
	return ""
}

// writeJobError stashes a session whose status could not be parsed to a per-job
// diagnostic, job-<n>-last-error.txt (pluginkit.WriteSessionError), so the failure is
// inspectable after the fact.
func (a *App) writeJobError(number int, out pluginkit.SessionOutput, statusFile string) {
	label := fmt.Sprintf("job #%d", number)
	pluginkit.WriteSessionError(a.Dir, fmt.Sprintf("job-%d-last-error.txt", number), label, out, statusFile)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- %s STATUS PARSE FAILED (%s) ---\n%s\n--- stderr ---\n%s\n", strings.ToUpper(label), out.Exit(), out.Stdout, out.Stderr))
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
	// Each report is the session's whole current picture: its list replaces the last.
	j.WaitingOn = st.WaitingOn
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

// CancelJob marks the job cancelled (for `panopticon cancel <n>`). With no watch running
// the CLI applies it to jobs.json directly; with a watch running the CLI hands it over as
// a cancel request, and watch tears down the live session (if any) and applies this.
// Workspace teardown is delegated to the session; panopticon runs no git.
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
// one) and applies it, returning the updated job and whether applying it changed the job.
// Used by the per-tick artifact sweep so a session that reports a terminal status (e.g.
// "prepared"/"resolved" on a no-change run) flips the row live.
//
// A status file outlives the report it carries, so the sweep folds the same report every
// tick. Reporting that as a change would have the caller re-Put the job, which restamps
// UpdatedAt, and a terminal job would then never age past jobDebounce to be re-dispatched.
func (a *App) ApplyReportedStatus(j Job) (Job, bool) {
	st, ok := a.readJobStatus(j.Number)
	if !ok {
		return j, false
	}
	nj := a.applyFixOutcome(j, st)
	return nj, !reflect.DeepEqual(nj, j)
}
