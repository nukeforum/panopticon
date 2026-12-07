package wtstatus

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Entry is one record of `git worktree list --porcelain`.
type Entry struct {
	Path     string
	Head     string
	Branch   string // short name; "" when detached or bare
	Locked   bool
	Prunable bool
}

// ParsePorcelain parses `git worktree list --porcelain` output. Records are a
// "worktree <path>" line, attribute lines, and a blank separator.
func ParsePorcelain(raw []byte) []Entry {
	var out []Entry
	for _, line := range strings.Split(string(raw), "\n") {
		key, val, _ := strings.Cut(line, " ")
		if key == "worktree" {
			out = append(out, Entry{Path: val})
			continue
		}
		if len(out) == 0 || line == "" {
			continue
		}
		e := &out[len(out)-1]
		switch key {
		case "HEAD":
			e.Head = val
		case "branch":
			e.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "locked":
			e.Locked = true
		case "prunable":
			e.Prunable = true
		}
	}
	return out
}

// Proc is a running process and its current working directory.
type Proc struct {
	PID, Command, Cwd string
}

// ParseLsof parses `lsof -a -d cwd -Fpcn` field output.
func ParseLsof(raw []byte) []Proc {
	var out []Proc
	var pid, cmd string
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid = line[1:]
		case 'c':
			cmd = line[1:]
		case 'n':
			out = append(out, Proc{pid, cmd, line[1:]})
		}
	}
	return out
}

// ProcessCwds lists every process lsof can see, with its cwd. An lsof failure
// yields what it printed before failing (often everything: lsof exits non-zero
// when some processes are unreadable).
func ProcessCwds() []Proc {
	out, _ := exec.Command("lsof", "-a", "-d", "cwd", "-Fpcn").Output()
	return ParseLsof(out)
}

// HoldersOf returns "pid:command" for each of procs whose cwd is path or inside it.
func HoldersOf(path string, procs []Proc) []string {
	var out []string
	for _, pr := range procs {
		if pr.Cwd == path || strings.HasPrefix(pr.Cwd, path+"/") {
			out = append(out, pr.PID+":"+pr.Command)
		}
	}
	return out
}

// PR is the subset of `gh pr list --json` this package reads.
type PR struct {
	HeadRefName string    `json:"headRefName"`
	HeadRefOid  string    `json:"headRefOid"`
	State       string    `json:"state"`
	Number      int       `json:"number"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Scanner gathers Facts. Its fields are the seams tests replace.
type Scanner struct {
	// ClaudeProjects is Claude Code's transcript root (~/.claude/projects).
	ClaudeProjects string
	// Procs is the process table, read once per scan.
	Procs []Proc
	// ReadProcs re-reads the process table (LiveRecheck uses it during GC).
	ReadProcs func() []Proc
	// PRs resolves branch -> newest PR for the repo at the given path. Nil skips
	// PR lookups (then squash-merged branches whose remote was deleted read as wip).
	PRs func(repo string, branches []string) map[string]PR
	// Parallel bounds concurrent per-worktree git calls.
	Parallel int
	// Progress, when set, is told after each worktree of a repo is examined; calls
	// do not overlap.
	Progress func(repo string, done, total int)
}

// NewScanner returns a Scanner reading the live process table and Claude
// transcripts, with gh PR lookups when useGh is set.
func NewScanner(useGh bool) *Scanner {
	home, _ := os.UserHomeDir()
	s := &Scanner{
		ClaudeProjects: filepath.Join(home, ".claude", "projects"),
		Procs:          ProcessCwds(),
		ReadProcs:      ProcessCwds,
		Parallel:       8,
	}
	if useGh {
		s.PRs = GhPRs
	}
	return s
}

// Repo returns facts for every linked worktree of the repo containing dir. The
// primary worktree is never included. When only is non-empty, just the
// worktrees at those paths are examined (the cheap path panopticon uses for its
// SELF rows).
func (s *Scanner) Repo(dir string, only map[string]bool) ([]Facts, error) {
	raw, err := gitOut(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	entries := ParsePorcelain([]byte(raw))
	if len(entries) == 0 {
		return nil, fmt.Errorf("git -C %s worktree list: no worktrees", dir)
	}
	primary := entries[0].Path
	common, err := gitOut(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	base := baseRef(dir)
	admins := adminDirs(strings.TrimSpace(common))
	subagents := s.subagentTranscripts()

	var linked []Entry
	for _, e := range entries[1:] {
		if len(only) == 0 || only[e.Path] {
			linked = append(linked, e)
		}
	}
	var prs map[string]PR
	if s.PRs != nil {
		var branches []string
		for _, e := range linked {
			if e.Branch != "" {
				branches = append(branches, e.Branch)
			}
		}
		prs = s.PRs(primary, branches)
	}

	out := make([]Facts, len(linked))
	var mu sync.Mutex
	done := 0
	parallel(len(linked), s.Parallel, func(i int) {
		out[i] = s.one(primary, base, linked[i], admins, subagents, prs)
		if s.Progress != nil {
			mu.Lock()
			done++
			s.Progress(primary, done, len(linked))
			mu.Unlock()
		}
	})
	return out, nil
}

func (s *Scanner) one(repo, base string, e Entry, admins map[string]string,
	subagents map[string]time.Time, prs map[string]PR) Facts {
	p := e.Path
	f := Facts{Repo: repo, Path: p, Branch: e.Branch, Head: e.Head,
		Locked: e.Locked, Prunable: e.Prunable}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		f.Missing = true
	}
	f.Holders = HoldersOf(p, s.Procs)
	f.LastActivity = latest(adminActivity(admins[p]), s.transcript(p), subagents[filepath.Base(p)])
	if f.Missing || f.Prunable {
		return f
	}
	if st, err := gitOut(p, "status", "--porcelain"); err == nil {
		f.Dirty = countLines(st)
	}
	if n, err := gitOut(p, "rev-list", "--count", "HEAD", "--not", "--remotes"); err == nil {
		f.Unpushed, _ = strconv.Atoi(strings.TrimSpace(n))
	}
	if base != "" {
		f.InBase = isAncestor(p, "HEAD", base)
	}
	if pr, ok := prs[e.Branch]; ok && e.Branch != "" {
		f.PRState, f.PRNumber = pr.State, pr.Number
		f.PRHeadContainsHead = isAncestor(p, "HEAD", pr.HeadRefOid)
	}
	return f
}

// Orphans returns a Facts for each directory under root that is not in known
// (the registered worktree paths of every scanned repo).
func Orphans(root string, known map[string]bool) []Facts {
	ents, _ := os.ReadDir(root)
	var out []Facts
	for _, d := range ents {
		p := filepath.Join(root, d.Name())
		if !d.IsDir() || known[p] {
			continue
		}
		f := Facts{Path: p, Orphan: true}
		if fi, err := os.Stat(p); err == nil {
			f.LastActivity = fi.ModTime()
		}
		out = append(out, f)
	}
	return out
}

// DiscoverRepos returns the primary worktree of cwd's repo (if any) plus every
// repo that owns a worktree directly under root, read from each worktree's
// .git file ("gitdir: <repo>/.git/worktrees/<name>").
func DiscoverRepos(cwd, root string) []string {
	set := map[string]bool{}
	if c, err := gitOut(cwd, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		set[filepath.Dir(strings.TrimSpace(c))] = true
	}
	ents, _ := os.ReadDir(root)
	for _, d := range ents {
		b, err := os.ReadFile(filepath.Join(root, d.Name(), ".git"))
		if err != nil {
			continue
		}
		_, gd, ok := strings.Cut(string(b), "gitdir:")
		if !ok {
			continue
		}
		admin := filepath.Clean(strings.TrimSpace(gd))
		if filepath.Base(filepath.Dir(admin)) != "worktrees" {
			continue
		}
		common := filepath.Dir(filepath.Dir(admin)) // <repo>/.git
		if fi, err := os.Stat(common); err == nil && fi.IsDir() {
			set[filepath.Dir(common)] = true
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// GhPRs looks up the newest PR (any author) for each branch with gh, run in
// repo. It returns what it found; gh being absent or failing yields fewer PRs,
// never an error, and those branches classify on git facts alone.
func GhPRs(repo string, branches []string) map[string]PR {
	want := map[string]bool{}
	for _, b := range branches {
		want[b] = true
	}
	found := map[string]PR{}
	if len(want) == 0 {
		return found
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return found
	}
	var mu sync.Mutex
	keep := func(prs []PR) {
		mu.Lock()
		defer mu.Unlock()
		for _, pr := range prs {
			if old, ok := found[pr.HeadRefName]; want[pr.HeadRefName] && (!ok || pr.UpdatedAt.After(old.UpdatedAt)) {
				found[pr.HeadRefName] = pr
			}
		}
	}
	list := func(args ...string) []PR {
		cmd := exec.Command("gh", append([]string{"pr", "list", "--state", "all",
			"--json", "headRefName,headRefOid,state,number,updatedAt"}, args...)...)
		cmd.Dir = repo
		out, err := cmd.Output()
		var prs []PR
		if err == nil {
			_ = json.Unmarshal(out, &prs)
		}
		return prs
	}
	// Two bulk lists cover most branches; per-branch lookups pick up the rest
	// (older PRs, other authors).
	keep(list("--author", "@me", "--limit", "1000"))
	keep(list("--limit", "1000"))
	var missing []string
	for b := range want {
		if _, ok := found[b]; !ok {
			missing = append(missing, b)
		}
	}
	parallel(len(missing), 8, func(i int) { keep(list("--head", missing[i], "--limit", "5")) })
	return found
}

// --- signals ---------------------------------------------------------------

// adminDirs maps worktree path -> its admin dir under <common>/worktrees, read
// from each admin dir's gitdir file (which points at <worktree>/.git).
func adminDirs(common string) map[string]string {
	out := map[string]string{}
	files, _ := filepath.Glob(filepath.Join(common, "worktrees", "*", "gitdir"))
	for _, gd := range files {
		if b, err := os.ReadFile(gd); err == nil {
			out[filepath.Dir(strings.TrimSpace(string(b)))] = filepath.Dir(gd)
		}
	}
	return out
}

// adminActivity is the last git write in a worktree's admin dir: its index,
// HEAD or HEAD reflog.
func adminActivity(admin string) time.Time {
	if admin == "" {
		return time.Time{}
	}
	var ts []time.Time
	for _, n := range []string{"index", "HEAD", "logs/HEAD"} {
		ts = append(ts, mtime(filepath.Join(admin, n)))
	}
	return latest(ts...)
}

// transcript is the newest Claude Code transcript for a session rooted at p.
// Claude names the project dir after the path with "/" and "." as "-".
func (s *Scanner) transcript(p string) time.Time {
	dir := strings.NewReplacer("/", "-", ".", "-").Replace(p)
	files, _ := filepath.Glob(filepath.Join(s.ClaudeProjects, dir, "*.jsonl"))
	var ts []time.Time
	for _, f := range files {
		ts = append(ts, mtime(f))
	}
	return latest(ts...)
}

// subagentTranscripts maps agent-<id> -> its newest transcript write. A
// subagent never changes its process's cwd, so lsof can't see it working in
// ~/.claude/worktrees/<repo>/agent-<id>; its transcript, named after the same
// id, is the only sign it is still running.
func (s *Scanner) subagentTranscripts() map[string]time.Time {
	out := map[string]time.Time{}
	files, _ := filepath.Glob(filepath.Join(s.ClaudeProjects, "*", "*", "subagents", "agent-*.jsonl"))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		out[id] = latest(out[id], mtime(f))
	}
	return out
}

// --- helpers ---------------------------------------------------------------

// gitOut runs git in dir. --no-optional-locks keeps `git status` from
// refreshing the index, which would bump the very mtime read as activity.
func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git -C %s %s: %v: %s", dir, strings.Join(args, " "), err,
			strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func isAncestor(dir, a, b string) bool {
	return exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", a, b).Run() == nil
}

func baseRef(dir string) string {
	for _, ref := range []string{"origin/develop", "origin/main", "origin/master", "develop", "main"} {
		if _, err := gitOut(dir, "rev-parse", "--verify", "-q", ref); err == nil {
			return ref
		}
	}
	return ""
}

func mtime(p string) time.Time {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func latest(ts ...time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

func countLines(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if l != "" {
			n++
		}
	}
	return n
}

// parallel runs fn(0..n-1) with at most limit in flight.
func parallel(n, limit int, fn func(int)) {
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}
