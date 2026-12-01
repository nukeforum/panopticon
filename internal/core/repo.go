package core

import (
	"os"
	"os/exec"
	"strings"
)

// ValidRepo mirrors valid_repo: a non-empty owner/name with both halves present,
// and never the literal "?".
func ValidRepo(r string) bool {
	if r == "" || r == "?" {
		return false
	}
	i := strings.Index(r, "/")
	if i <= 0 { // must have a non-empty owner before the first slash
		return false
	}
	if strings.LastIndex(r, "/") >= len(r)-1 { // must have a non-empty name after the last slash
		return false
	}
	return true
}

// ghRepoView returns `gh repo view --json nameWithOwner --jq .nameWithOwner`
// for the current directory, or "" on failure. Overridable for tests.
var ghRepoView = func() string {
	out, err := exec.Command(ghBin(), "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ghLogin returns `gh api user --jq .login`, or "?" on failure. The second return
// is a diagnostic — gh's stderr (e.g. a GitHub "HTTP 503" body) or the error text —
// surfaced only on failure so the last-error file explains WHY login resolution
// failed rather than just reporting that it did. Empty on success.
var ghLogin = func() (string, string) {
	out, err := exec.Command(ghBin(), "api", "user", "--jq", ".login").Output()
	if err != nil {
		diag := err.Error()
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			diag = strings.TrimSpace(string(ee.Stderr))
		}
		return "?", diag
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "?", "gh api user returned an empty login (no error)"
	}
	return s, ""
}

// ResolveRepoStart: --repo arg > PANOPTICON_REPO > `gh repo view` (cwd).
func ResolveRepoStart(arg string) string {
	if arg != "" {
		return arg
	}
	if v := os.Getenv("PANOPTICON_REPO"); v != "" {
		return v
	}
	return ghRepoView()
}

// ResolveRepoPinned: --repo arg > PANOPTICON_REPO > config.json .repo. Never cwd.
func ResolveRepoPinned(arg, configRepo string) string {
	if arg != "" {
		return arg
	}
	if v := os.Getenv("PANOPTICON_REPO"); v != "" {
		return v
	}
	return configRepo
}
