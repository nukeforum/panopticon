package core

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// App carries the resolved runtime context (paths, repo/login, render gating,
// notifier). It is the receiver for the collector, derive, notify and render
// methods so they share one configuration.
type App struct {
	Dir           string
	StatePath     string
	ConfigPath    string
	DebugLog      string
	LastErrorFile string

	Repo     string
	RepoDisp string
	MeDisp   string
	Interval int

	Notifier      Notifier // the notification channel (PANOPTICON_NOTIFIER; see ResolveNotifier)
	NotifierErr   error    // an unusable PANOPTICON_NOTIFIER; Notifier is then none. main refuses to start on it.
	Hyperlinks    bool
	Color         bool
	Debug         bool
	NotifyEnabled bool

	// Auto-remediation config.
	AutoFix     string // "off" | "confirm" | "auto"
	ClonePath   string // local clone of the pinned repo (from config / --clone / env)
	WorktreeDir string // isolated worktrees live here (outside the clone)
	MaxJobs     int    // global cap on concurrent remediation jobs
	FixModel    string // model for SELF job sessions and beg ("" = claude's default)
	ReviewModel string // model for re-review sessions on OTHERS PRs (default DefaultReviewModel)
	BegSend     string // beg send path: "direct" (default, posts on approval) | "draft" (hook-safe opt-in) (PANOPTICON_BEG_SEND)
	JobsPath    string // $PANOPTICON_DIR/jobs.json
	BegPath     string // $PANOPTICON_DIR/beg.json (review-beg flags)
	HoldsPath   string // $PANOPTICON_DIR/holds.json (auto-remediation holds)
	DroppedPath string // $PANOPTICON_DIR/dropped.json (pinned merged/closed rows)
	JiraPath    string // $PANOPTICON_DIR/jira.json (Jira updates for merged SELF PRs)
	QueuePath   string // $PANOPTICON_DIR/queue.json (merge-queue enqueue attempts)
	Padding     int    // outer TUI gutter (>=0; 0 disables). Default 2; PANOPTICON_PADDING / config.

	// JiraApproval is how a merged SELF PR's Jira update lands: "auto" (default: applied
	// at once, any write that does not go through falls back to approval) | "approve"
	// (every update waits for an accept in the J panel) (PANOPTICON_JIRA_APPROVAL).
	JiraApproval string

	// Workflow settings, from config.json only (see Config).
	JiraSite     string          // Atlassian site for Jira updates; "" turns them off
	BaseBranch   string          // integration branch: the merge queue's base and the Fix Version source
	VersionFiles []VersionSource // compiled config.json versionFiles, tried in order
	BegChannel   string          // beg prompt's pre-filled channel before any target is used
	ConfigErr    error           // an unusable config.json workflow setting. main refuses to start on it.

	// AutoQueue adds SELF PRs that target BaseBranch and are approved with nothing
	// blocking them to the merge queue (see mergequeue.go). Default on (PANOPTICON_AUTOQUEUE).
	AutoQueue bool

	// AutoReview dispatches re-review jobs on OTHERS PRs with commits since my last
	// review/comment (kind "review"; see EligibleJobs). Default on (PANOPTICON_AUTOREVIEW).
	AutoReview bool

	Out io.Writer // stdout sink (overridable in tests)
	Err io.Writer // stderr sink
}

// NewApp builds an App from PANOPTICON_DIR and the environment. isTTY drives the
// auto (unset) branch of the hyperlink/color gating; debugFlag is the --debug flag.
//
// Runtime-preference resolution follows a strict precedence — env var > config.json
// > built-in default. config.json is loaded first as the base (so a value last set
// in the settings screen survives a restart), then each env var, when SET, overrides
// its field. Color/Notify keep their TTY/env behavior: the config value only shifts
// the default the env gating falls back to when the env var is unset.
func NewApp(isTTY, debugFlag bool) *App {
	dir := os.Getenv("PANOPTICON_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".panopticon")
	}
	a := &App{
		Dir:           dir,
		StatePath:     filepath.Join(dir, "state.json"),
		ConfigPath:    filepath.Join(dir, "config.json"),
		DebugLog:      filepath.Join(dir, "panopticon-debug.log"),
		LastErrorFile: filepath.Join(dir, "panopticon-last-error.txt"),
		JobsPath:      filepath.Join(dir, "jobs.json"),
		BegPath:       filepath.Join(dir, "beg.json"),
		HoldsPath:     filepath.Join(dir, "holds.json"),
		DroppedPath:   filepath.Join(dir, "dropped.json"),
		JiraPath:      filepath.Join(dir, "jira.json"),
		QueuePath:     filepath.Join(dir, "queue.json"),
		Out:           os.Stdout,
		Err:           os.Stderr,
	}
	cfg := a.ReadFullConfig() // base layer (env overrides applied below)

	a.Debug = debugFlag || os.Getenv("PANOPTICON_DEBUG") == "1"
	a.Hyperlinks = gate(os.Getenv("PANOPTICON_HYPERLINKS"), isTTY)
	// notifier: PANOPTICON_NOTIFIER > auto (Rex in a Rex terminal, else the OS notifiers).
	if a.Notifier, a.NotifierErr = ResolveNotifier(os.Getenv("PANOPTICON_NOTIFIER"), InRexTerminal(isTTY), os.Stdout); a.NotifierErr != nil {
		a.Notifier = noNotifier{}
	}

	// color: env > config > TTY default.
	colorDefault := isTTY
	if cfg.Color != nil {
		colorDefault = *cfg.Color
	}
	a.Color = gate(os.Getenv("PANOPTICON_COLOR"), colorDefault)

	// notifications: env (set & non-empty; "0" disables) > config > true.
	a.NotifyEnabled = true
	if cfg.Notify != nil {
		a.NotifyEnabled = *cfg.Notify
	}
	if v := os.Getenv("PANOPTICON_NOTIFY"); v != "" {
		a.NotifyEnabled = v != "0"
	}

	// autofix: env > config > "confirm".
	a.AutoFix = "confirm"
	if n := normAutofix(cfg.AutoFix); n != "" {
		a.AutoFix = n
	}
	if v := os.Getenv("PANOPTICON_AUTOFIX"); v != "" {
		a.AutoFix = autofixMode()
	}

	a.WorktreeDir = os.Getenv("PANOPTICON_WORKTREE_DIR")
	if a.WorktreeDir == "" {
		home, _ := os.UserHomeDir()
		a.WorktreeDir = filepath.Join(home, ".panopticon", "worktrees")
	}

	// max jobs: env > config > 2.
	a.MaxJobs = 2
	if cfg.MaxJobs > 0 {
		a.MaxJobs = cfg.MaxJobs
	}
	if v := os.Getenv("PANOPTICON_MAX_JOBS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			a.MaxJobs = n
		}
	}

	// fix model: env > config > "" (claude's own default).
	a.FixModel = cfg.FixModel
	if v := os.Getenv("PANOPTICON_FIX_MODEL"); v != "" {
		a.FixModel = v
	}
	// review model: env > config > DefaultReviewModel — its own setting, not FixModel's.
	a.ReviewModel = DefaultReviewModel
	if cfg.ReviewModel != "" {
		a.ReviewModel = cfg.ReviewModel
	}
	if v := os.Getenv("PANOPTICON_REVIEW_MODEL"); v != "" {
		a.ReviewModel = v
	}

	// beg-send: env > config > "direct".
	a.BegSend = "direct"
	if n := normBegSend(cfg.BegSend); n != "" {
		a.BegSend = n
	}
	if n := normBegSend(os.Getenv("PANOPTICON_BEG_SEND")); n != "" {
		a.BegSend = n
	}

	// jira approval: env > config > "auto".
	a.JiraApproval = "auto"
	if n := normJiraApproval(cfg.JiraApproval); n != "" {
		a.JiraApproval = n
	}
	if n := normJiraApproval(os.Getenv("PANOPTICON_JIRA_APPROVAL")); n != "" {
		a.JiraApproval = n
	}

	// auto-queue: env (set & non-empty; "0" disables) > config > true.
	a.AutoQueue = true
	if cfg.AutoQueue != nil {
		a.AutoQueue = *cfg.AutoQueue
	}
	if v := os.Getenv("PANOPTICON_AUTOQUEUE"); v != "" {
		a.AutoQueue = v != "0"
	}

	// auto-review: env (set & non-empty; "0" disables) > config > true.
	a.AutoReview = true
	if cfg.AutoReview != nil {
		a.AutoReview = *cfg.AutoReview
	}
	if v := os.Getenv("PANOPTICON_AUTOREVIEW"); v != "" {
		a.AutoReview = v != "0"
	}

	// padding: env > config > 2.
	a.Padding = 2
	if cfg.Padding != nil && *cfg.Padding >= 0 {
		a.Padding = *cfg.Padding
	}
	if v := os.Getenv("PANOPTICON_PADDING"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			a.Padding = n
		}
	}

	// workflow settings: config > default.
	a.JiraSite = cfg.JiraSite
	a.BaseBranch = DefaultBaseBranch
	if cfg.BaseBranch != "" {
		a.BaseBranch = cfg.BaseBranch
	}
	a.BegChannel = cfg.BegChannel
	a.VersionFiles, a.ConfigErr = compileVersionFiles(cfg.VersionFiles)
	return a
}

// DefaultBaseBranch is the integration branch when config.json names none.
const DefaultBaseBranch = "main"

// VersionSource is a compiled VersionFile.
type VersionSource struct {
	Path string
	Re   *regexp.Regexp
}

// compileVersionFiles compiles config.json's versionFiles. Each needs a path and a
// pattern that compiles with at least one capture group (the version).
func compileVersionFiles(files []VersionFile) ([]VersionSource, error) {
	out := make([]VersionSource, 0, len(files))
	for i, f := range files {
		if f.Path == "" {
			return nil, fmt.Errorf("config.json versionFiles[%d]: no path", i)
		}
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			return nil, fmt.Errorf("config.json versionFiles[%d] (%s): bad pattern: %v", i, f.Path, err)
		}
		if re.NumSubexp() < 1 {
			return nil, fmt.Errorf("config.json versionFiles[%d] (%s): pattern has no capture group for the version", i, f.Path)
		}
		out = append(out, VersionSource{Path: f.Path, Re: re})
	}
	return out, nil
}

// autofixMode normalizes PANOPTICON_AUTOFIX (default "confirm").
func autofixMode() string {
	switch os.Getenv("PANOPTICON_AUTOFIX") {
	case "off":
		return "off"
	case "auto":
		return "auto"
	default:
		return "confirm"
	}
}

// normAutofix returns a valid autofix mode, or "" if v is not a recognized value
// (so an absent/garbage config value falls through to the built-in default).
func normAutofix(v string) string {
	switch v {
	case "off", "confirm", "auto":
		return v
	}
	return ""
}

// normBegSend returns "direct"/"draft", or "" if v is unset/unrecognized.
func normBegSend(v string) string {
	switch v {
	case "direct", "draft":
		return v
	}
	return ""
}

// normJiraApproval returns "auto"/"approve", or "" if v is unset/unrecognized.
func normJiraApproval(v string) string {
	switch v {
	case "auto", "approve":
		return v
	}
	return ""
}

func gate(env string, isTTY bool) bool {
	switch env {
	case "0":
		return false
	case "1":
		return true
	default:
		return isTTY
	}
}

// ResolveContext pins REPO/REPO_DISP and resolves the user login (cwd-independent).
func (a *App) ResolveContext(repo string) {
	a.Repo = repo
	if repo == "" {
		a.RepoDisp = "?"
	} else {
		a.RepoDisp = repo
	}
	a.MeDisp, _ = ghLogin()
}
