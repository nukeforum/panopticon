package wtstatus

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TracedNote opens the log line of a removal done here, listing by listing, to find
// out why git's own stops partway ("Directory not empty" on a folder nothing wrote to).
const TracedNote = "traced removal: "

// earlyEnd is a directory whose listing ended while it still held entries.
type earlyEnd struct {
	dir        string // relative to the root; "." is the top folder
	read, left int
	first      string // the first entry the directory then listed
}

// tracer deletes a folder the way git does (open a directory, take its entries one at
// a time, delete each before asking for the next, remove the directory at the end) and
// records each listing that ended early. Unlike git it then lists the directory again
// and carries on, so the folder is gone when it returns.
type tracer struct {
	root          string
	dirs, entries int
	early         []earlyEnd
}

// traceRemove deletes root and says what its listings did.
func traceRemove(root string) (string, error) {
	t := &tracer{root: root}
	began := time.Now()
	err := t.remove(root)
	return t.report(time.Since(began)), err
}

func (t *tracer) remove(dir string) error {
	t.dirs++
	for pass := 0; ; pass++ {
		read, err := t.empty(dir)
		if err != nil {
			return err
		}
		left, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(left) == 0 {
			break
		}
		rel, _ := filepath.Rel(t.root, dir)
		t.early = append(t.early, earlyEnd{rel, read, len(left), firstListed(dir)})
		if pass == 100 {
			return fmt.Errorf("%s still holds %d entries after %d listings", dir, len(left), pass+1)
		}
	}
	return os.Remove(dir)
}

// empty takes dir's entries from one open listing, deleting each as it comes, and
// returns how many the listing gave before it ended.
func (t *tracer) empty(dir string) (int, error) {
	f, err := os.Open(dir)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for read := 0; ; read++ {
		entries, err := f.ReadDir(1)
		if len(entries) == 0 {
			if err != nil && err != io.EOF {
				return read, err
			}
			return read, nil
		}
		t.entries++
		path := filepath.Join(dir, entries[0].Name())
		if entries[0].IsDir() {
			err = t.remove(path)
		} else if err = os.Remove(path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return read, err
		}
	}
}

// firstListed is the entry dir lists first, in the directory's own order.
func firstListed(dir string) string {
	f, err := os.Open(dir)
	if err != nil {
		return ""
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return strings.Join(names, "")
}

func (t *tracer) report(took time.Duration) string {
	size := fmt.Sprintf(" (%d folders, %d entries, %ds)", t.dirs, t.entries, int(took.Seconds()))
	if len(t.early) == 0 {
		return "every listing ended with nothing left" + size
	}
	const shown = 4
	var said []string
	for _, e := range t.early[:min(shown, len(t.early))] {
		where := e.dir
		if where == "." {
			where = TopNote
		}
		said = append(said, fmt.Sprintf("the listing of %s ended after %d entries with %d left, %s first", where, e.read, e.left, e.first))
	}
	if extra := len(t.early) - len(said); extra > 0 {
		said = append(said, fmt.Sprintf("%d more listings ended early", extra))
	}
	return strings.Join(said, "; ") + size
}

// untraceable is why git would refuse to remove the worktree at path, "" if it would
// not: the checks `git worktree remove` makes before it deletes anything. A traced
// removal deletes first and asks git afterwards, so it makes them itself.
func untraceable(path string) string {
	status, err := gitOut(path, "status", "--porcelain", "--ignore-submodules=none")
	switch {
	case err != nil:
		return err.Error()
	case strings.TrimSpace(status) != "":
		return "it has changes that are not committed"
	}
	admin, err := gitOut(path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err.Error()
	}
	if _, err := os.Lstat(filepath.Join(strings.TrimSpace(admin), "locked")); err == nil {
		return "it is locked"
	}
	index, err := gitOut(path, "ls-files", "--stage")
	if err != nil {
		return err.Error()
	}
	for _, line := range strings.Split(index, "\n") {
		if strings.HasPrefix(line, "160000 ") {
			return "it holds a submodule"
		}
	}
	return ""
}
