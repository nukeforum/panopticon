package wtcli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"panopticon/internal/wtstatus"
)

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run("worktree-status", args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestBadFlags(t *testing.T) {
	if code, _, e := run("--state", "stale"); code != 2 || !strings.Contains(e, "unknown state") {
		t.Errorf("--state stale: code %d, stderr %q", code, e)
	}
	if code, _, e := run("--gc", "--gc-states", "merged,nope"); code != 2 || !strings.Contains(e, "nope") {
		t.Errorf("--gc-states nope: code %d, stderr %q", code, e)
	}
	if code, _, e := run("-h"); code != 0 || !strings.Contains(e, "dangling") {
		t.Errorf("-h: code %d, stderr %q", code, e)
	}
	if code, _, _ := run("--bogus"); code != 2 {
		t.Errorf("--bogus: code %d", code)
	}
}

func TestRepoErrorExits1(t *testing.T) {
	if code, _, e := run("--no-gh", "--repo", t.TempDir()); code != 1 || e == "" {
		t.Errorf("non-repo: code %d, stderr %q", code, e)
	}
}

// TestEndToEnd drives the CLI on a temp repo: JSON output, the state filter, the
// dry-run plan (which must change nothing), and --apply.
func TestEndToEnd(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t", "GIT_CONFIG_GLOBAL": "/dev/null",
		"HOME": root} { // HOME: no real Claude transcripts
		t.Setenv(k, v)
	}
	sh := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command(args[0], args[1:]...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	bare, repo := filepath.Join(root, "o.git"), filepath.Join(root, "repo")
	sh(root, "git", "init", "-q", "--bare", "-b", "develop", bare)
	sh(root, "git", "clone", "-q", bare, repo)
	sh(repo, "git", "commit", "-q", "--allow-empty", "-m", "base")
	sh(repo, "git", "push", "-q", "origin", "HEAD:develop")
	sh(repo, "git", "fetch", "-q")
	done, keep := filepath.Join(root, "done"), filepath.Join(root, "keep")
	sh(repo, "git", "worktree", "add", "-q", "--detach", done, "HEAD")
	sh(repo, "git", "worktree", "add", "-q", "-b", "keep", keep)
	if err := os.WriteFile(filepath.Join(keep, "unsaved"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// --active-hours 0: the worktrees were just created, so every one would be in-use.
	base := []string{"--no-gh", "--repo", repo, "--active-hours", "0"}

	code, out, e := run(append(base, "--json")...)
	if code != 0 {
		t.Fatalf("--json: code %d: %s", code, e)
	}
	var rows []wtstatus.Row
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("--json output: %v\n%s", err, out)
	}
	states := map[string]wtstatus.State{}
	for _, r := range rows {
		states[filepath.Base(r.Path)] = r.State
	}
	if states["done"] != wtstatus.Merged || states["keep"] != wtstatus.WIP || len(states) != 2 {
		t.Fatalf("states = %v", states)
	}

	if _, out, _ = run(append(base, "--state", "wip", "--json")...); strings.Contains(out, `"done"`) ||
		!strings.Contains(out, "keep") {
		t.Errorf("--state wip: %s", out)
	}
	if _, out, _ = run(append(base, "--state", "dead", "--json")...); strings.TrimSpace(out) != "[]" {
		t.Errorf("--state dead with none: %q, want []", out)
	}
	if _, out, _ = run(base...); !strings.Contains(out, "merged (1)") || !strings.Contains(out, "wip=1  merged=1") {
		t.Errorf("report:\n%s", out)
	}

	code, out, _ = run(append(base, "--gc")...)
	if code != 0 || !strings.Contains(out, "would run: git -C "+repo+" worktree remove "+done) ||
		strings.Contains(out, keep) {
		t.Errorf("dry run: code %d\n%s", code, out)
	}
	if _, err := os.Stat(done); err != nil {
		t.Fatal("dry run removed the worktree")
	}
	if strings.Contains(out, "scanned") {
		t.Errorf("no progress lines unless asked for:\n%s", out)
	}
	if _, out, _ = run(append(base, "--gc", "--progress")...); !strings.HasPrefix(out, "scanned 2 of 2 worktrees of ") ||
		!strings.Contains(out, "would run: git -C "+repo+" worktree remove "+done) {
		t.Errorf("--progress reports the scan before the plan:\n%s", out)
	}

	if code, out, e = run(append(base, "--gc", "--apply")...); code != 0 {
		t.Fatalf("--apply: code %d\n%s%s", code, out, e)
	}
	if _, err := os.Stat(done); !os.IsNotExist(err) {
		t.Error("--apply: merged worktree still present")
	}
	if _, err := os.Stat(filepath.Join(keep, "unsaved")); err != nil {
		t.Error("--apply: touched the wip worktree")
	}
}
