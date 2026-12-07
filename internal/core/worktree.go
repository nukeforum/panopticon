package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"panopticon/internal/wtstatus"
)

// WorktreeMap returns a branch -> worktree-path map for the given local clone by
// parsing `git -C <clone> worktree list --porcelain`. It is best-effort and NEVER
// surfaces an error: when the clone is unset, is not a directory, or git fails, it
// returns nil and the SELF rows fall back to "(no worktree)". The lookup is a cheap,
// read-only git call run once per gather tick.
func WorktreeMap(clone string) map[string]string {
	return branchPaths(worktreeEntries(clone))
}

// WorktreeLeases returns, keyed by worktree path, why each of clone's worktrees is
// leased: some process other than the one with PID self has its cwd inside it, or it is
// locked with `git worktree lock`. A job session for a PR whose worktree is leased is
// not started (EligibleJobs), since it would work in the same checkout as whoever holds
// it. procs reads the process table (wtstatus.ProcessCwds; a seam so tests need no
// lsof), and is called only when clone has worktrees: the read takes seconds. Best-effort
// like WorktreeMap: an unreadable clone yields nil.
func WorktreeLeases(clone string, procs func() []wtstatus.Proc, self string) map[string]string {
	entries := worktreeEntries(clone)
	if len(entries) == 0 {
		return nil
	}
	var others []wtstatus.Proc
	for _, p := range procs() {
		if p.PID != self {
			others = append(others, p)
		}
	}
	out := map[string]string{}
	for _, e := range entries {
		if h := wtstatus.HoldersOf(e.Path, others); len(h) > 0 {
			out[e.Path] = "process cwd: " + strings.Join(h, ", ")
		} else if e.Locked {
			out[e.Path] = "locked with git worktree lock"
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// worktreeEntries reads clone's `git worktree list --porcelain`; nil when the clone is
// unset, is not a directory, or git fails.
//
// PANOPTICON_WORKTREE_CMD is a test seam: when set, its stdout replaces the git
// invocation (the clone argument is ignored), so the parse is exercised hermetically.
func worktreeEntries(clone string) []wtstatus.Entry {
	var raw []byte
	if cmd := os.Getenv("PANOPTICON_WORKTREE_CMD"); cmd != "" {
		raw, _ = exec.Command("bash", "-c", cmd).Output()
	} else {
		if clone == "" {
			return nil
		}
		if fi, err := os.Stat(clone); err != nil || !fi.IsDir() {
			return nil
		}
		out, err := exec.Command("git", "-C", clone, "worktree", "list", "--porcelain").Output()
		if err != nil {
			return nil
		}
		raw = out
	}
	return wtstatus.ParsePorcelain(raw)
}

// parseWorktreePorcelain turns `git worktree list --porcelain` output into a
// branch -> path map (wtstatus.ParsePorcelain does the parsing).
func parseWorktreePorcelain(raw []byte) map[string]string {
	return branchPaths(wtstatus.ParsePorcelain(raw))
}

// branchPaths maps each entry's branch to its path. Detached and bare entries (no
// branch line) are skipped; no branches yields nil.
func branchPaths(entries []wtstatus.Entry) map[string]string {
	out := map[string]string{}
	for _, e := range entries {
		if e.Branch != "" {
			out[e.Branch] = e.Path
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ExpandHome rewrites a leading "~" (bare or "~/…") in path to $HOME — the inverse of
// AbbrevHome — so a user-typed "~/src/app" resolves for os.Stat / git -C. Other
// paths (including "~user" forms, which are not expanded) are returned unchanged.
func ExpandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

// AbbrevHome rewrites a leading $HOME in path to "~" for compact display. A path
// outside home (or an empty home) is returned unchanged.
func AbbrevHome(path string) string {
	if path == "" {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + path[len(home):]
	}
	return path
}
