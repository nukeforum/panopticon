package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Mux backends. The in-process PTY multiplexer ("pty") is what standalone panopticon has
// always used. "rex" hosts job sessions as Rex blocks instead, so Rex owns the PTY,
// rendering, focus and lifetime. "auto" (PANOPTICON_MUX_BACKEND unset) means rex when
// panopticon is running in a Rex pane, else pty; the TUI resolves it.
const (
	BackendPTY  = "pty"
	BackendRex  = "rex"
	BackendAuto = "auto"
)

// ResolveMuxBackend reads PANOPTICON_MUX_BACKEND: unset/empty or "auto" is BackendAuto.
// An unrecognised value is an error rather than a silent fallback, so a typo can't
// quietly leave jobs on the wrong backend.
func ResolveMuxBackend() (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("PANOPTICON_MUX_BACKEND"))); v {
	case "", BackendAuto:
		return BackendAuto, nil
	case BackendPTY, BackendRex:
		return v, nil
	default:
		return "", fmt.Errorf("PANOPTICON_MUX_BACKEND=%q: want %q, %q or %q", v, BackendPTY, BackendRex, BackendAuto)
	}
}

// RexMux drives the `rex` CLI to host job sessions as Rex blocks. It holds no state: a
// block is identified solely by the ID Launch returned, which the caller persists on the
// Job. Session scopes every call (-s) when set; empty means the caller's own Rex session.
type RexMux struct {
	Bin     string // path to the rex binary
	Session string // optional Rex session to host blocks in
}

// NewRexMux resolves the rex binary: PANOPTICON_REX_BIN (test seam / override), else PATH.
func NewRexMux() (*RexMux, error) {
	bin := os.Getenv("PANOPTICON_REX_BIN")
	if bin == "" {
		p, err := exec.LookPath("rex")
		if err != nil {
			return nil, fmt.Errorf("no rex on PATH (set PANOPTICON_REX_BIN): %w", err)
		}
		bin = p
	}
	return &RexMux{Bin: bin, Session: os.Getenv("PANOPTICON_REX_SESSION")}, nil
}

// envDelta returns the entries of c.Env that the ambient environment does not already
// carry. Rex starts blocks from the login shell's environment, not ours, so exactly these
// (PANOPTICON_STATUS_FILE, PANOPTICON_SESSION_ID, WORKTREE_REPO, …) must be re-injected.
func envDelta(c *exec.Cmd) []string {
	base := make(map[string]bool)
	for _, e := range os.Environ() {
		base[e] = true
	}
	var out []string
	for _, e := range c.Env {
		if !base[e] {
			out = append(out, e)
		}
	}
	return out
}

// RunArgs builds the `rex run` argv that starts c as a background, labelled block in a
// new tab. The command runs directly (--shell=none) behind `env K=V…` so the job env
// arrives intact and the seed prompt is a single argv word, never re-parsed by a shell.
func (r *RexMux) RunArgs(label string, c *exec.Cmd) []string {
	args := []string{"run", "--json", "--focus=false", "--shell=none", "--label", label}
	if r.Session != "" {
		args = append(args, "-s", r.Session)
	}
	if c.Dir != "" {
		args = append(args, "-c", c.Dir)
	}
	args = append(args, "--", "env")
	args = append(args, envDelta(c)...)
	return append(args, c.Args...)
}

func (r *RexMux) run(args ...string) ([]byte, error) {
	out, err := exec.Command(r.Bin, args...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return out, fmt.Errorf("rex %s: %w: %s", args[0], err, strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("rex %s: %w", args[0], err)
	}
	return out, nil
}

// Launch starts c as a Rex block in a new tab, without taking focus, and returns its
// block ID.
func (r *RexMux) Launch(label string, c *exec.Cmd) (string, error) {
	out, err := r.run(r.RunArgs(label, c)...)
	if err != nil {
		return "", err
	}
	var res struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", fmt.Errorf("rex run: unparseable result %q: %w", out, err)
	}
	if len(res.BlockIDs) == 0 {
		return "", fmt.Errorf("rex run: result has no block_ids: %s", out)
	}
	return res.BlockIDs[0], nil
}

// Close closes the block and ends its program. Closing a block that is already gone is an
// error from rex and is returned as such; callers that mean "make sure it's gone" should
// check Alive first.
func (r *RexMux) Close(blockID string) error {
	_, err := r.run(r.sessionArgs("block", "close", blockID)...)
	return err
}

// Focus focuses the block within its Rex session. It does not switch which session a Rex
// app is showing; the user still has to be viewing (or switch to) the hosting session.
func (r *RexMux) Focus(blockID string) error {
	_, err := r.run(r.sessionArgs("focus", blockID)...)
	return err
}

// Whoami reports the session and block Rex resolves for this process (from REX_BLOCK).
// Rex reports only IDs that exist, so a stale REX_BLOCK shows up as a mismatch.
func (r *RexMux) Whoami() (sessionID, blockID string, err error) {
	out, err := r.run("whoami", "--json")
	if err != nil {
		return "", "", err
	}
	var w struct {
		SessionID string `json:"session_id"`
		BlockID   string `json:"block_id"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		return "", "", fmt.Errorf("rex whoami: unparseable result: %w", err)
	}
	return w.SessionID, w.BlockID, nil
}

// EnsureSession points r at the Rex session labelled label, creating it when no session
// has that label, and returns its session ID. Every later call is scoped to it (-s).
func (r *RexMux) EnsureSession(label string) (string, error) {
	all, err := r.sessions()
	if err != nil {
		return "", err
	}
	for _, s := range all {
		if s.Label == label {
			r.Session = s.SessionID
			return s.SessionID, nil
		}
	}
	out, err := r.run("new", label, "--json")
	if err != nil {
		return "", err
	}
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.SessionID == "" {
		return "", fmt.Errorf("rex new: no session_id in %q", out)
	}
	r.Session = created.SessionID
	return created.SessionID, nil
}

// Alive reports whether blockID is still listed by Rex (re-attach / de-dup check).
func (r *RexMux) Alive(blockID string) (bool, error) {
	out, err := r.run(r.sessionArgs("block", "ls", "--json")...)
	if err != nil {
		return false, err
	}
	var res struct {
		Blocks []struct {
			BlockID string `json:"block_id"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return false, fmt.Errorf("rex block ls: unparseable result: %w", err)
	}
	for _, b := range res.Blocks {
		if b.BlockID == blockID {
			return true, nil
		}
	}
	return false, nil
}

// In returns r scoped to session, or r itself when session is empty (a record that
// predates RexSession).
func (r *RexMux) In(session string) *RexMux {
	if session == "" {
		return r
	}
	c := *r
	c.Session = session
	return &c
}

// rexSessionInfo is one entry of `rex ls --json`.
type rexSessionInfo struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

func (r *RexMux) sessions() ([]rexSessionInfo, error) {
	out, err := r.run("ls", "--json")
	if err != nil {
		return nil, err
	}
	var ls struct {
		Sessions []rexSessionInfo `json:"sessions"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("rex ls: unparseable result: %w", err)
	}
	return ls.Sessions, nil
}

// BlockAlive reports whether blockID still exists in session (empty: r's own session).
// A session that no longer exists holds no blocks, so that is "not alive", not an error.
func (r *RexMux) BlockAlive(session, blockID string) (bool, error) {
	s := r.In(session)
	if s.Session != "" {
		all, err := s.sessions()
		if err != nil {
			return false, err
		}
		found := false
		for _, x := range all {
			if x.SessionID == s.Session || x.Label == s.Session {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return s.Alive(blockID)
}

// sessionArgs appends -s when a Rex session is configured.
func (r *RexMux) sessionArgs(args ...string) []string {
	if r.Session != "" {
		args = append(args, "-s", r.Session)
	}
	return args
}

// Push types a one-line instruction into the block and submits it. Newlines are folded to
// spaces: rex sends an embedded LF literally, which a raw-mode TUI would not treat as a
// submit. Verified against cat/raw tty only — NOT yet against a live claude session
// (Enter timing, paste handling), so treat the first real use as the real test.
func (r *RexMux) Push(blockID, text string) error {
	text = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(text)
	// Every flag must precede "--": after it, rex takes "-s …" as more TEXT and refuses.
	if _, err := r.run(append(r.sessionArgs("send", "-b", blockID), "--", text)...); err != nil {
		return err
	}
	_, err := r.run(r.sessionArgs("send-key", "-b", blockID, "enter")...)
	return err
}

// RexExit is a block whose program exited (as opposed to a block we closed, which Rex
// reports with no child_exited event).
type RexExit struct {
	BlockID  string
	ExitCode int
}

// ParseRexExit extracts a child_exited from one `rex events --json` line. ok is false for
// every other event, including malformed lines.
func ParseRexExit(line []byte) (RexExit, bool) {
	var ev struct {
		Payload struct {
			Event struct {
				Type    string `json:"type"`
				Payload struct {
					BlockID string `json:"block_id"`
					Name    string `json:"name"`
					Payload struct {
						ExitCode int `json:"exit_code"`
					} `json:"payload"`
				} `json:"payload"`
			} `json:"event"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return RexExit{}, false
	}
	e := ev.Payload.Event
	if e.Type != "block_event" || e.Payload.Name != "child_exited" || e.Payload.BlockID == "" {
		return RexExit{}, false
	}
	return RexExit{BlockID: e.Payload.BlockID, ExitCode: e.Payload.Payload.ExitCode}, true
}

// WatchExits streams `rex events --json` for the configured session and calls onExit for
// each program exit until ctx is cancelled or rex ends. It needs a session: events does
// not default to the caller's own. It returns ctx.Err() on cancellation, otherwise the
// reason the stream ended (a closed stream is never reported as success).
func (r *RexMux) WatchExits(ctx context.Context, onExit func(RexExit)) error {
	if r.Session == "" {
		return fmt.Errorf("rex events needs a session (set PANOPTICON_REX_SESSION)")
	}
	cmd := exec.CommandContext(ctx, r.Bin, "events", "-s", r.Session, "--json")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if x, ok := ParseRexExit(sc.Bytes()); ok {
			onExit(x)
		}
	}
	scanErr := sc.Err()
	waitErr := cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case scanErr != nil:
		return scanErr
	case waitErr != nil:
		return waitErr
	}
	return fmt.Errorf("rex events stream ended")
}
