package core

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
)

// NewSessionID returns a random RFC-4122 v4 UUID string for a fresh claude session.
// `claude --session-id` requires a valid UUID; generating it here (crypto/rand-backed,
// no external dependency) means the job's SessionID is known at creation — no fragile
// extractSessionID for new jobs — so a later run can `--resume <uuid>` it.
func NewSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// PRURL is the GitHub URL of the job's PR in the watched repo.
func (a *App) PRURL(number int) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", a.Repo, number)
}

// worktreeBin returns the `worktree` CLI when job sessions should launch through it: it is
// on PATH and a clone is configured (the CLI resolves the repo from its cwd, the clone).
func (a *App) worktreeBin() string {
	if a.cloneDir() == "" || a.Repo == "" {
		return ""
	}
	bin, err := exec.LookPath("worktree")
	if err != nil {
		return ""
	}
	return bin
}

// LaunchesInWorktree reports whether a new job session starts inside the PR's worktree
// (via `worktree -r <PR URL>`) rather than setting up its own workspace.
func (a *App) LaunchesInWorktree() bool { return a.worktreeBin() != "" }

// claudeCommand builds the interactive `claude <args...>` for a job session. When the
// `worktree` CLI is available (worktreeBin) it runs `worktree -r <PR URL> -- <args...>`
// from the clone instead: the CLI resolves the PR to its head branch, finds (or creates)
// that branch's worktree, and execs claude there — the same path a human uses, and
// deterministic, so a later `--resume` lands in the same directory. Otherwise plain
// claude (cwd from workDir).
func (a *App) claudeCommand(j Job, args ...string) *exec.Cmd {
	if bin := a.worktreeBin(); bin != "" {
		c := exec.Command(bin, append([]string{"-r", a.PRURL(j.Number), "--"}, args...)...)
		c.Dir = a.cloneDir()
		return c
	}
	c := exec.Command("claude", args...)
	c.Dir = a.workDir(j)
	return c
}

// worktreeEnv is the extra env for a claudeCommand-built session.
func (a *App) worktreeEnv() []string {
	if a.ClonePath == "" {
		return nil
	}
	return []string{"WORKTREE_REPO=" + a.ClonePath}
}

// MuxCommandNew builds a NEW interactive `claude` session (NO -p/--print) with a
// GENERATED session id (--session-id <uuid>) and an initial seed prompt as the positional
// argument, so the session id is fixed at creation and a later run can `--resume` it. It
// starts via `worktree -r <PR URL>` when available (see claudeCommand); otherwise cwd is
// resolved by workDir (existing workspace → clone hint → inherit). It carries the
// full job env — including PANOPTICON_STATUS_FILE — so the watched session can report a
// status artifact. The PANOPTICON_MUX_CMD stub seam replaces claude with `bash -c <stub>`
// in tests, so a job session never spawns a real claude.
func (a *App) MuxCommandNew(j Job, seed string) *exec.Cmd {
	var c *exec.Cmd
	if stub := os.Getenv("PANOPTICON_MUX_CMD"); stub != "" {
		c = exec.Command("bash", "-c", stub)
		c.Dir = a.workDir(j)
	} else {
		args := append(modelArgs(j.Model), "--session-id", j.SessionID, "--append-system-prompt", a.SystemPromptFor(j), seed)
		c = a.claudeCommand(j, args...)
	}
	c.Env = append(append(os.Environ(), a.worktreeEnv()...),
		"PANOPTICON_STATUS_FILE="+a.StatusFilePath(j.Number),
		"PANOPTICON_BASE="+j.Base,
		"PANOPTICON_HEAD="+j.Branch,
		"PANOPTICON_PR_NUMBER="+itoa(j.Number),
		"PANOPTICON_CLONE="+a.ClonePath,
		"PANOPTICON_JOB_KIND="+j.Kind,
		"PANOPTICON_SESSION_ID="+j.SessionID,
		"PANOPTICON_SEED="+seed)
	return c
}

// MuxCommandResume builds a RESUME interactive `claude` session (NO -p/--print):
// `claude --resume <sessionId>` re-attaches a DETACHED job's prior on-disk session so
// the operator can steer or push it in-TUI (the counterpart to MuxCommandNew, which
// Phase 3 had removed). cwd is resolved by workDir (existing workspace → clone hint →
// inherit) and it carries the full job env — including PANOPTICON_STATUS_FILE — so the
// resumed session can keep reporting a status artifact. No PANOPTICON_SEED is set (the
// session is resumed, not seeded). The PANOPTICON_MUX_CMD stub seam replaces claude with
// `bash -c <stub>` in tests, so a re-attach never spawns a real claude. The caller must
// guard an empty SessionID (nothing to resume) before calling this.
func (a *App) MuxCommandResume(j Job) *exec.Cmd {
	var c *exec.Cmd
	if stub := os.Getenv("PANOPTICON_MUX_CMD"); stub != "" {
		c = exec.Command("bash", "-c", stub)
		c.Dir = a.workDir(j)
	} else {
		c = a.resumeCommand(j)
	}
	c.Env = append(append(os.Environ(), a.worktreeEnv()...),
		"PANOPTICON_STATUS_FILE="+a.StatusFilePath(j.Number),
		"PANOPTICON_BASE="+j.Base,
		"PANOPTICON_HEAD="+j.Branch,
		"PANOPTICON_PR_NUMBER="+itoa(j.Number),
		"PANOPTICON_CLONE="+a.ClonePath,
		"PANOPTICON_JOB_KIND="+j.Kind,
		"PANOPTICON_SESSION_ID="+j.SessionID)
	return c
}

// resumeCommand builds the `claude --resume <id>` for a detached job. `--resume` must run
// in the session's own directory: a still-existing workspace the session reported wins
// (plain claude there); otherwise the same `worktree -r <PR URL>` route the job was
// started with resolves back to that worktree.
func (a *App) resumeCommand(j Job) *exec.Cmd {
	// No --append-system-prompt: the one the session started with is stored with it, and
	// a resume keeps it (a new one passed here would be ignored).
	args := append(modelArgs(j.Model), "--resume", j.SessionID)
	if isDir(j.Workspace) {
		c := exec.Command("claude", args...)
		c.Dir = j.Workspace
		return c
	}
	return a.claudeCommand(j, args...)
}

// modelArgs is the `--model <m>` prefix for a job session's claude, or none for "" (so
// claude picks its own default).
func modelArgs(model string) []string {
	if model == "" {
		return nil
	}
	return []string{"--model", model}
}

// MuxShellCommand builds a scratch interactive shell for a mux side-panel pane: the
// user's $SHELL (falling back to /bin/sh), cwd at the clone (or inherited when unset),
// carrying the ambient environment. The same PANOPTICON_MUX_CMD seam applies — with it
// set, tests get a `bash -c <stub>` fake that emits canned ANSI instead of a real shell,
// so a scratch pane never spawns an interactive login shell in CI.
func (a *App) MuxShellCommand() *exec.Cmd {
	var c *exec.Cmd
	if stub := os.Getenv("PANOPTICON_MUX_CMD"); stub != "" {
		c = exec.Command("bash", "-c", stub)
	} else {
		sh := os.Getenv("SHELL")
		if sh == "" {
			sh = "/bin/sh"
		}
		c = exec.Command(sh)
	}
	if a.ClonePath != "" {
		c.Dir = a.ClonePath
	}
	c.Env = os.Environ()
	return c
}
