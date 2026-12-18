package pluginkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// SessionOutput is what a headless session left behind.
type SessionOutput struct {
	Stdout string
	Stderr string
	Err    error // how it ended: nil, an *exec.ExitError, or why it could not start
}

// RunSession runs cmd to the end and keeps its stdout and stderr apart, along with how it
// ended. cmd's Stdout and Stderr must be unset.
func RunSession(cmd *exec.Cmd) SessionOutput {
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	return SessionOutput{Stdout: out.String(), Stderr: errOut.String(), Err: err}
}

// ClaudeStartWait is how long a claude session waits for claude to come back when it
// cannot start: a headless one (see RunSessionRetry), or a watch job session, which is
// launched again (internal/tui relaunch.go). A reinstall has been seen to take it away
// for up to 12 seconds.
const ClaudeStartWait = time.Minute

// startRetryEvery is how long RunSessionRetry waits between tries; tests shorten it.
var startRetryEvery = time.Second

// RunSessionRetry is RunSession for a session whose program can be away for a moment. If
// the command from build cannot start because its program is missing or is not yet a
// whole executable (NotStarted), it builds and runs a new one every second until wait has
// passed or ctx is done, and returns the last try. Claude Code's npm autoupdate reinstalls
// claude in place, even at the same version: for several seconds claude is not on PATH,
// and then for a moment it is only partly written. build is called once per try, because
// an exec.Cmd runs only once.
func RunSessionRetry(ctx context.Context, wait time.Duration, build func() *exec.Cmd) SessionOutput {
	deadline := time.Now().Add(wait)
	for {
		out := RunSession(build())
		if !NotStarted(out.Err) || time.Now().Add(startRetryEvery).After(deadline) {
			return out
		}
		select {
		case <-ctx.Done():
			return out
		case <-time.After(startRetryEvery):
		}
	}
}

// NotStarted reports whether err, from running a command, says its program could not be
// started because it is missing or is not (yet) an executable. It is false for a program
// that ran, whatever its exit, and for a missing working directory, which waiting does
// not fix.
func NotStarted(err error) bool {
	if err == nil {
		return false
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Op == "chdir" {
		return false
	}
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENOEXEC) || errors.Is(err, syscall.ETXTBSY)
}

// Exit is how the session ended, for a record.
func (o SessionOutput) Exit() string {
	if o.Err == nil {
		return "exit status 0"
	}
	return o.Err.Error()
}

// Brief is a one-line account of a session that failed or complained (its exit, and the
// first line of its stderr), or "" for a quiet one that exited 0: for a failure summary.
func (o SessionOutput) Brief() string {
	var parts []string
	if o.Err != nil {
		parts = append(parts, o.Err.Error())
	}
	if line, _, _ := strings.Cut(strings.TrimSpace(o.Stderr), "\n"); line != "" {
		if r := []rune(line); len(r) > 120 {
			line = string(r[:120]) + "…"
		}
		parts = append(parts, line)
	}
	return strings.Join(parts, ": ")
}

// WriteSessionError stashes a session whose status could not be parsed to dir/file: how
// it ended, the status file as written, and the session's full stdout and stderr. label
// names the session in the record ("job #12", "jira #12").
func WriteSessionError(dir, file, label string, out SessionOutput, statusFile string) {
	_ = os.MkdirAll(dir, 0o755)
	sf := "<none>"
	if b, e := os.ReadFile(statusFile); e == nil {
		sf = string(b)
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "panopticon %s session-status parse failure @ %s\n\n", label, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&buf, "--- session ended: %s ---\n\n", out.Exit())
	fmt.Fprintf(&buf, "--- status file (%s) ---\n%s\n\n", statusFile, sf)
	fmt.Fprintf(&buf, "--- raw session stdout (untruncated) ---\n%s\n\n", out.Stdout)
	fmt.Fprintf(&buf, "--- raw session stderr (untruncated) ---\n%s\n", out.Stderr)
	_ = os.WriteFile(filepath.Join(dir, file), []byte(buf.String()), 0o644)
}
