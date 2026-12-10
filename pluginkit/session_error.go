package pluginkit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
