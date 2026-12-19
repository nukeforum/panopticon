package wtstatus

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Row is a worktree's facts with its verdict.
type Row struct {
	Facts
	Verdict
}

// Step is one unit of cleanup. Remove steps delete a worktree (and its branch,
// if any); a prune step runs `git worktree prune` in Repo.
type Step struct {
	Repo   string
	Path   string // "" for a prune step
	Branch string
	State  State
}

// Cmds is the git commands the step runs, in order.
func (s Step) Cmds() [][]string {
	if s.Path == "" {
		return [][]string{{"git", "-C", s.Repo, "worktree", "prune"}}
	}
	c := [][]string{{"git", "-C", s.Repo, "worktree", "remove", s.Path}}
	// merged: its content is in base. dead: every commit is on a remote
	// (Unpushed == 0 is part of the dead rule), so the branch is recoverable.
	if s.Branch != "" {
		c = append(c, []string{"git", "-C", s.Repo, "branch", "-D", s.Branch})
	}
	return c
}

// Removable is the default set of states GC acts on.
var Removable = []State{Merged, Dead, Dangling}

// Plan returns the cleanup for rows in the given states. Orphan directories
// are never deleted (only reported), and in-use, wip and parked worktrees are
// never touched whatever states says.
func Plan(rows []Row, states []State) []Step {
	want := map[State]bool{}
	for _, s := range states {
		if s == Merged || s == Dead || s == Dangling {
			want[s] = true
		}
	}
	var steps []Step
	prune := map[string]bool{}
	for _, r := range rows {
		if !want[r.State] {
			continue
		}
		if r.State == Dangling {
			if !r.Orphan {
				prune[r.Repo] = true
			}
			continue
		}
		steps = append(steps, Step{Repo: r.Repo, Path: r.Path, Branch: r.Branch, State: r.State})
	}
	repos := make([]string, 0, len(prune))
	for r := range prune {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	for _, r := range repos {
		steps = append(steps, Step{Repo: r, State: Dangling})
	}
	return steps
}

// Recheck reports, just before a removal, why the worktree is no longer safe to
// remove ("" when it still is). The scan can be minutes old by then.
type Recheck func(Step) string

// LiveRecheck re-reads the signals that can change in minutes: processes with
// their cwd inside (process table refreshed at most every refresh), and git or
// Claude activity within th.Active. Uncommitted changes need no recheck:
// `git worktree remove` refuses a dirty worktree by itself.
func (s *Scanner) LiveRecheck(th Thresholds, refresh time.Duration, now func() time.Time) Recheck {
	var readAt time.Time
	var subagents map[string]time.Time
	commons := map[string]map[string]string{} // repo -> admin dirs
	return func(st Step) string {
		if st.Path == "" {
			return ""
		}
		// lsof and the subagent-transcript glob each cost about a second on a
		// busy machine: share one read across the steps of a refresh window.
		if now().Sub(readAt) > refresh {
			s.Procs, subagents, readAt = s.ReadProcs(), s.subagentTranscripts(), now()
		}
		for _, p := range s.Procs {
			if p.Cwd == st.Path || strings.HasPrefix(p.Cwd, st.Path+"/") {
				return "process cwd: " + p.PID + ":" + p.Command
			}
		}
		admins, ok := commons[st.Repo]
		if !ok {
			if c, err := gitOut(st.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
				admins = adminDirs(strings.TrimSpace(c))
			}
			commons[st.Repo] = admins
		}
		last := latest(adminActivity(admins[st.Path]), s.transcript(st.Path),
			subagents[filepath.Base(st.Path)])
		if !last.IsZero() && now().Sub(last) < th.Active {
			return fmt.Sprintf("became active %.0fm ago", now().Sub(last).Minutes())
		}
		return ""
	}
}

// FinishedNote marks, in Apply's log, a removal that git abandoned and Apply finished.
const FinishedNote = "finished after git stopped partway"

// WrittenNote, NothingWrittenNote and StoppedNote open what Apply's log says of a removal
// git abandoned. Git gives up at the first directory it has emptied and still cannot
// remove. A file something else wrote meanwhile is one way that happens, and its name
// points at who wrote it; the directory git stopped at, and what it still holds, shows
// the others.
const (
	WrittenNote        = "written during the removal: "
	NothingWrittenNote = "nothing was written during the removal"
	StoppedNote        = "git stopped at "
	TopNote            = "the top folder"
)

// abandoned describes the folder a removal that began at began left behind: the files
// written since, the first few by name, and the directory git stopped at with what is
// still in it.
//
// The directory is found by its modification time. Deleting an entry is a write to its
// directory, so the ones git was working in are newer than began: the one it stopped at
// and that one's parents, every finished one being gone. The deepest is where it stopped.
// When none below the top is newer, git stopped in the top folder itself, and that is
// described instead.
func abandoned(root string, began time.Time) string {
	const shown = 5
	var names, unreadable []string
	more, stopped, depth := 0, "", -1
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(root, p)
		if err != nil {
			if d != nil && d.IsDir() {
				unreadable = append(unreadable, rel)
			}
			return nil // gone meanwhile otherwise: nothing to say of it
		}
		fi, err := d.Info()
		if err != nil || fi.ModTime().Before(began) {
			return nil
		}
		switch at := strings.Count(rel, string(filepath.Separator)); {
		case d.IsDir():
			if at > depth && rel != "." {
				stopped, depth = rel, at
			}
		case len(names) == shown:
			more++
		default:
			names = append(names, rel)
		}
		return nil
	})
	said := NothingWrittenNote
	switch {
	case more > 0:
		said = fmt.Sprintf("%s%s and %d more", WrittenNote, strings.Join(names, ", "), more)
	case len(names) > 0:
		said = WrittenNote + strings.Join(names, ", ")
	}
	switch {
	case stopped != "":
		said += "; " + StoppedNote + stopped + ", " + holding(filepath.Join(root, stopped), began)
	default:
		// No directory below the top was changed: git stopped on an entry of the top
		// folder without deleting anything inside it, or never came to those left.
		said += "; " + StoppedNote + TopNote + " " + top(root, began) + holding(root, began)
	}
	if len(unreadable) > 0 {
		said += "; unreadable: " + strings.Join(unreadable[:min(shown, len(unreadable))], ", ")
	}
	return said
}

// top says how long git had been deleting, counts what is left in the top folder, and
// names the entry the folder lists first: git deletes in listing order and stops at
// its first failure, so that entry is the one it stopped on, or the first it never
// came to if its listing ended early.
func top(root string, began time.Time) string {
	said := fmt.Sprintf("after %ds, ", int(time.Since(began).Seconds()))
	entries, err := os.ReadDir(root)
	if err != nil {
		return said
	}
	dirs := 0
	for _, e := range entries {
		if e.IsDir() {
			dirs++
		}
	}
	said += fmt.Sprintf("with %d folder(s) and %d file(s) left, ", dirs, len(entries)-dirs)
	if f, err := os.Open(root); err == nil {
		defer f.Close()
		if names, _ := f.Readdirnames(1); len(names) == 1 {
			said += "listing " + names[0] + " first, "
		}
	}
	return said
}

// holding lists what a directory holds, the first few entries with their type and
// permissions and whether each is newer than began.
func holding(dir string, began time.Time) string {
	const shown = 5
	entries, err := os.ReadDir(dir)
	switch {
	case err != nil:
		return "which cannot be read: " + err.Error()
	case len(entries) == 0:
		return "which is empty now"
	}
	var held []string
	for _, e := range entries[:min(shown, len(entries))] {
		what := e.Name()
		if fi, err := e.Info(); err == nil {
			what += " (" + fi.Mode().String()
			if !fi.ModTime().Before(began) {
				what += ", new"
			}
			what += ")"
		}
		held = append(held, what)
	}
	if extra := len(entries) - len(held); extra > 0 {
		return fmt.Sprintf("which holds %s and %d more", strings.Join(held, ", "), extra)
	}
	return "which holds " + strings.Join(held, ", ")
}

// ErrCheckout is RemoveLeftover's refusal: the folder is, or is again, a checkout.
var ErrCheckout = errors.New("it is a checkout again")

// RemoveLeftover deletes the folder a failed `git worktree remove` left behind. Git
// checks that a worktree is clean, drops it as a worktree, and only then deletes its
// files; on a large worktree the last part can fail ("Directory not empty"), and git
// can then not be asked again because it no longer knows the worktree. What is left is
// files git had already agreed to delete. A folder that has a .git entry, or that repo
// still lists as a worktree, is refused with ErrCheckout: git never got that far, or
// someone has put the folder to use since.
func RemoveLeftover(repo, path string) error {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
		return ErrCheckout
	}
	list, err := gitOut(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(list, "\n") {
		if line == "worktree "+path {
			return ErrCheckout
		}
	}
	return os.RemoveAll(path)
}

// Applier runs clean-up steps. Run runs one command and returns its combined output;
// nil runs it for real.
type Applier struct {
	Run func(argv []string) ([]byte, error)
	// Trace deletes a worktree's folder here, recording what each directory listing
	// gave (TracedNote), before git is asked to remove the worktree. It is for finding
	// out why git's own deletion stops partway; git's checks are made first, and a
	// worktree git would refuse is left to git.
	Trace bool
}

// Apply runs steps with the real git.
func Apply(steps []Step, recheck Recheck, log io.Writer) (skipped, failed int) {
	return Applier{}.Apply(steps, recheck, log)
}

// Apply runs steps in order, logging each command to log. A step whose recheck
// objects is skipped, and a failed `worktree remove` skips that step's branch
// deletion, unless git had already dropped the worktree: the removal is then finished
// with RemoveLeftover and the branch goes as usual. It returns how many steps were
// skipped or failed.
func (a Applier) Apply(steps []Step, recheck Recheck, log io.Writer) (skipped, failed int) {
	run := a.Run
	if run == nil {
		run = func(c []string) ([]byte, error) { return exec.Command(c[0], c[1:]...).CombinedOutput() }
	}
	for i, st := range steps {
		if recheck != nil {
			if why := recheck(st); why != "" {
				fmt.Fprintf(log, "[%d/%d] skip %s: %s\n", i+1, len(steps), st.Path, why)
				skipped++
				continue
			}
		}
		// Only a folder that was a checkout when its removal began can be a leftover.
		checkout := false
		if st.Path != "" {
			_, err := os.Lstat(filepath.Join(st.Path, ".git"))
			checkout = err == nil
		}
		if a.Trace && checkout {
			if why := untraceable(st.Path); why != "" {
				fmt.Fprintf(log, "[%d/%d] not traced: %s\n", i+1, len(steps), why)
			} else {
				said, err := traceRemove(st.Path)
				fmt.Fprintf(log, "[%d/%d] %s%s\n", i+1, len(steps), TracedNote, said)
				if err != nil {
					// The worktree was clean and is partly gone: finish it, as after git.
					fmt.Fprintf(log, "  the traced removal stopped: %v\n", err)
					if err := os.RemoveAll(st.Path); err != nil {
						fmt.Fprintf(log, "  FAILED: the rest could not be deleted: %v\n", err)
						failed++
						continue
					}
				}
			}
		}
		for n, c := range st.Cmds() {
			fmt.Fprintf(log, "[%d/%d] %s\n", i+1, len(steps), strings.Join(c, " "))
			began := time.Now()
			out, err := run(c)
			if err == nil {
				continue
			}
			said := fmt.Sprintf("%v: %s", err, strings.TrimSpace(string(out)))
			if n == 0 && checkout {
				if _, err := os.Lstat(filepath.Join(st.Path, ".git")); err != nil {
					// Git got as far as deleting: say what got in its way before it goes.
					said += "; " + abandoned(st.Path, began)
				}
				switch left := RemoveLeftover(st.Repo, st.Path); {
				case left == nil:
					fmt.Fprintf(log, "  %s (%s)\n", FinishedNote, said)
					continue
				case !errors.Is(left, ErrCheckout):
					said += "; the rest could not be deleted: " + left.Error()
				}
			}
			fmt.Fprintf(log, "  FAILED: %s\n", said)
			failed++
			break
		}
	}
	return skipped, failed
}
