package core

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"panopticon/ticketing"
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
	AutoFix         string // "off" | "confirm" | "auto"
	ClonePath       string // local clone of the pinned repo (from config / --clone / env)
	WorktreeDir     string // isolated worktrees live here (outside the clone)
	MaxJobs         int    // global cap on concurrent remediation jobs
	FixModel        string // model for SELF job sessions and beg ("" = claude's default)
	ReviewModel     string // model for re-review sessions on OTHERS PRs (default DefaultReviewModel)
	BegSend         string // beg send path: "direct" (default, posts on approval) | "draft" (hook-safe opt-in) (PANOPTICON_BEG_SEND)
	JobsPath        string // $PANOPTICON_DIR/jobs.json
	BegPath         string // $PANOPTICON_DIR/beg.json (review-beg flags)
	HoldsPath       string // $PANOPTICON_DIR/holds.json (auto-remediation holds)
	DroppedPath     string // $PANOPTICON_DIR/dropped.json (pinned merged/closed rows)
	QueuePath       string // $PANOPTICON_DIR/queue.json (merge-queue enqueue attempts)
	TicketQueuePath string // $PANOPTICON_DIR/tickets-pending.json (merges the ticketing provider has yet to take)
	StalledPath     string // $PANOPTICON_DIR/stalled.json (the last gather's stall verdicts; see stalled.go)
	// StallBodies and StallRules read what the stalled PRs' blockers need (stallbodies.go);
	// nil means FetchStallBodies and FetchStallRules. Tests replace them.
	StallBodies func(prs []StallPR) (map[int]StallBodies, error)
	StallRules  func(branch string) (StallRules, error)
	Padding     int // outer TUI gutter (>=0; 0 disables). Default 2; PANOPTICON_PADDING / config.

	// Workflow settings, from config.json only (see Config).
	BaseBranch string // integration branch: the merge queue's base, handed to the ticketing provider
	BegChannel string // beg prompt's pre-filled channel before any target is used
	ConfigErr  error  // an unusable config.json workflow setting. main refuses to start on it.

	// Ticketing is config.json's ticketing object: which ticketing provider is active, the
	// side-loaded one's program, and each provider's options (see tickets.go). The active
	// choice can be changed live on the settings screen.
	Ticketing ticketing.Spec

	// AutoQueue adds SELF PRs that target BaseBranch and are approved with nothing
	// blocking them to the merge queue (see mergequeue.go). Default on (PANOPTICON_AUTOQUEUE).
	AutoQueue bool

	// AutoReview dispatches re-review jobs on OTHERS PRs with commits since my last
	// review/comment (kind "review"; see EligibleJobs). Default on (PANOPTICON_AUTOREVIEW).
	AutoReview bool

	// StallTickets keeps one ticket per stalled SELF PR in StallStore (see stalltickets.go).
	// Default off (PANOPTICON_STALL_TICKETS=1 turns it on).
	StallTickets bool
	// StallStore is where stall tickets live. main sets it (agentbus's CLI); nil means
	// none is available, and the upkeep reports that instead of running.
	StallStore StallTicketStore

	// StallBotWait and StallBotRounds bound a stalled job's review-bot verification: how
	// long the session waits for CodeRabbit's reply after asking it, and how many rounds it
	// runs before handing the finding back (config.json stallBotWait / stallBotRounds;
	// defaults DefaultStallBotWait, DefaultStallBotRounds). The contract states them.
	StallBotWait   time.Duration
	StallBotRounds int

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
		Dir:             dir,
		StatePath:       filepath.Join(dir, "state.json"),
		ConfigPath:      filepath.Join(dir, "config.json"),
		DebugLog:        filepath.Join(dir, "panopticon-debug.log"),
		LastErrorFile:   filepath.Join(dir, "panopticon-last-error.txt"),
		JobsPath:        filepath.Join(dir, "jobs.json"),
		BegPath:         filepath.Join(dir, "beg.json"),
		HoldsPath:       filepath.Join(dir, "holds.json"),
		DroppedPath:     filepath.Join(dir, "dropped.json"),
		QueuePath:       filepath.Join(dir, "queue.json"),
		TicketQueuePath: filepath.Join(dir, "tickets-pending.json"),
		StalledPath:     filepath.Join(dir, "stalled.json"),
		Out:             os.Stdout,
		Err:             os.Stderr,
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

	// stall tickets: env (set & non-empty; "0" disables) > config > false.
	a.StallTickets = false
	if cfg.StallTickets != nil {
		a.StallTickets = *cfg.StallTickets
	}
	if v := os.Getenv("PANOPTICON_STALL_TICKETS"); v != "" {
		a.StallTickets = v != "0"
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
	a.BaseBranch = DefaultBaseBranch
	if cfg.BaseBranch != "" {
		a.BaseBranch = cfg.BaseBranch
	}
	a.BegChannel = cfg.BegChannel
	if cfg.Ticketing != nil {
		a.Ticketing = *cfg.Ticketing
	}
	a.ConfigErr = a.legacyConfigErr()
	var err error
	if a.StallBotWait, a.StallBotRounds, err = stallBotConfig(cfg); err != nil && a.ConfigErr == nil {
		a.ConfigErr = err
	}
	return a
}

// DefaultBaseBranch is the integration branch when config.json names none.
const DefaultBaseBranch = "main"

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
