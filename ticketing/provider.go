// Package ticketing is panopticon's plugin point for a ticketing system: what happens to
// the ticket behind one of your PRs once it merges. Panopticon knows no ticketing system
// itself. It reports merges to a Provider, shows the provider's items in its tickets
// panel (key J), passes the keys pressed there back as actions, and runs the provider's
// long work off the UI thread.
//
// A provider is either compiled in (Register, from an init function in a package the
// binary imports; the default) or side-loaded at execution time: a separate program that
// panopticon starts and talks to over stdin/stdout (Serve / Main on the plugin side, the
// exec choice on panopticon's). Both are the same Provider to panopticon, and the active
// one can be switched while watch runs (Spec.Choices).
package ticketing

import (
	"context"
	"encoding/json"
	"io"
)

// ProtocolVersion is the side-loading wire protocol's version (see rpc.go). A plugin that
// answers hello with another version is refused.
const ProtocolVersion = 1

// Env is what panopticon tells a provider when it opens it.
type Env struct {
	// StateDir is panopticon's state directory ($PANOPTICON_DIR). A provider keeps its own
	// files there, under names of its own.
	StateDir string `json:"state_dir"`
	// CloneDir is the local clone of Repo, or "" when none is configured or it is missing.
	// A changed clone reopens the provider.
	CloneDir string `json:"clone_dir"`
	// Repo is the watched repository, owner/name.
	Repo string `json:"repo"`
	// BaseBranch is the repository's integration branch (config.json baseBranch).
	BaseBranch string `json:"base_branch"`
	// Debug is panopticon's --debug.
	Debug bool `json:"debug"`
	// Options is config.json's ticketing.options.<provider name>, verbatim (nil if unset).
	Options json.RawMessage `json:"options,omitempty"`
	// Self is the command that runs this provider's Commander: append the arguments. It
	// is how a provider names itself in a hook or a script it hands to another program.
	Self []string `json:"self"`
}

// MergedPR is one of your PRs that merged.
type MergedPR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Base   string `json:"base"` // the branch it merged into
}

// Tone is how the panel colors an item's state.
type Tone string

const (
	ToneAttention Tone = "attention" // waiting on the user
	ToneOK        Tone = "ok"
	ToneError     Tone = "error"
	ToneMuted     Tone = "muted"
)

// Action is a key the user may press on an item, and what it does, for the panel's hint.
// Key is one key as Bubble Tea names it ("a", "r", "x"); enter runs an item's first
// action. The panel's own keys (↑/↓ k/j, o, J/esc/q) can't be actions.
type Action struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// Item is one row of the tickets panel.
type Item struct {
	ID    string `json:"id"`              // the provider's own, stable
	PR    int    `json:"pr"`              // the PR it is about, 0 if none
	Label string `json:"label"`           // short ticket name, e.g. "ABC-123"
	Title string `json:"title,omitempty"` // shown above the summary when selected
	State string `json:"state"`           // short state text, e.g. "ready — a to apply"
	Tone  Tone   `json:"tone,omitempty"`
	// Attention marks an item that is waiting on the user. The pinned header counts them,
	// and J opens the panel on the first one.
	Attention bool `json:"attention,omitempty"`
	// Busy marks an item whose work is running.
	Busy    bool   `json:"busy,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Note heads Details, e.g. "Applying runs exactly these writes:".
	Note    string   `json:"note,omitempty"`
	Details []string `json:"details,omitempty"`
	// Actions are the keys that do something to this item now.
	Actions []Action `json:"actions,omitempty"`
	// URL is the ticket's web page, opened in the browser by the panel's o key. Only an
	// absolute http or https URL is opened. Empty when the item has no page.
	URL string `json:"url,omitempty"`
}

// Setting is one of a provider's own rows on the settings screen. ←/→ step Value through
// Choices; panopticon calls Set with the new value.
type Setting struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Value   string   `json:"value"`
	Choices []string `json:"choices"`
	Help    string   `json:"help,omitempty"`
}

// Outcome is what a provider call asks of panopticon afterwards.
type Outcome struct {
	// Message is shown on the status line ("" for nothing).
	Message string `json:"message,omitempty"`
	// Work lists item IDs to run Work on next, each off the UI thread.
	Work []string `json:"work,omitempty"`
	// Options, when set, replaces this provider's ticketing.options entry in config.json:
	// how a changed setting persists.
	Options json.RawMessage `json:"options,omitempty"`
}

// Provider is a ticketing system.
//
// Every method but Work returns promptly, and panopticon may call them from its UI
// thread: anything slow (a network call, an agent session) belongs in Work. Work calls
// run concurrently with each other and with the other methods, so a provider guards its
// own state. A provider persists what it must keep. A Work whose context is cancelled
// (the provider was closed or switched away) leaves its item for Resume, the next time
// a provider is opened on the same state directory.
type Provider interface {
	// Name is the provider's stable identifier: its registry key, and the key of its
	// options in config.json.
	Name() string
	// Title names the provider to the user, e.g. "Jira".
	Title() string
	// Open readies the provider. It is called once, before any other method but Name and
	// Title. An error leaves the provider unusable: panopticon reports it and closes it.
	Open(env Env) error
	// Close stops the provider. Work still running sees its context cancelled.
	Close() error
	// Record takes newly merged PRs. A PR already recorded is ignored. It persists what it
	// records before returning. panopticon's poll (cron) records without running Work, so
	// whatever Record queues must also come back from the next Resume.
	Record(prs []MergedPR) (Outcome, error)
	// Resume settles what a previous run left in flight, and names the work to run again.
	Resume() (Outcome, error)
	// Work runs the work an item is waiting for. It may take minutes.
	Work(ctx context.Context, id string) (Outcome, error)
	// Act runs one of an item's Actions, pressed by the user.
	Act(id, key string) (Outcome, error)
	// Items lists every item, in the order the panel shows them.
	Items() ([]Item, error)
	// Settings lists the provider's own settings rows.
	Settings() ([]Setting, error)
	// Set changes one setting, by Setting.Key.
	Set(key, value string) (Outcome, error)
}

// Commander is implemented by a provider that has commands of its own, run as separate
// processes (Env.Self plus arguments), e.g. a hook it installs in an agent session. It
// returns the exit code.
type Commander interface {
	Command(args []string, stdin io.Reader, stdout, stderr io.Writer) int
}
