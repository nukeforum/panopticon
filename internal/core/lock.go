package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DirLock is the single-writer guard for PANOPTICON_DIR. watch, poll and start each
// read-modify-write state.json / jobs.json / beg.json / dropped.json, and watch keeps
// its own in-memory copies it rewrites wholesale — so two writers at once
// lose updates, double-fire notifications, and (two watches) double-dispatch job
// sessions. The lock is an flock(2) on panopticon.lock: the kernel drops it when the
// holding process exits, however it exits, so there is no stale-lock cleanup.
// holds.json is the exception: it has writers outside the lock holder, and its own lock
// (holds.lock, see SetHolds).
type DirLock struct {
	f *os.File
}

// LockedError reports that another panopticon process holds the directory lock.
type LockedError struct {
	Mode string // "watch" | "poll" | "start" | "cancel" ("" if the holder line was unreadable)
	PID  int
}

func (e *LockedError) Error() string {
	if e.Mode == "" {
		return "another panopticon process holds the state-directory lock"
	}
	return fmt.Sprintf("another panopticon is running (%s, pid %d)", e.Mode, e.PID)
}

func (a *App) lockPath() string { return filepath.Join(a.Dir, "panopticon.lock") }

// TryLock takes the directory lock without blocking, recording mode + pid in the lock
// file so a contender can say who holds it. It returns a *LockedError when held.
func (a *App) TryLock(mode string) (*DirLock, error) {
	if err := os.MkdirAll(a.Dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(a.lockPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			b, _ := os.ReadFile(a.lockPath())
			le := &LockedError{}
			if fs := strings.Fields(string(b)); len(fs) == 2 {
				le.Mode = fs[0]
				le.PID, _ = strconv.Atoi(fs[1])
			}
			return nil, le
		}
		return nil, err
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(fmt.Sprintf("%s %d\n", mode, os.Getpid())), 0)
	}
	return &DirLock{f: f}, nil
}

// Release drops the lock. Safe on a nil lock.
func (l *DirLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// LockFor takes the lock for a state-writing mode and validates the persisted files
// (CheckStores), or reports on a.Err why it can't (ok=false) so the caller exits
// non-zero instead of racing the other process or overwriting a corrupt file.
func (a *App) LockFor(mode string) (lock *DirLock, ok bool) {
	lock, err := a.TryLock(mode)
	if err != nil {
		fmt.Fprintf(a.Err, "panopticon %s: %s — only one panopticon may write %s at a time\n", mode, err.Error(), a.Dir)
		return nil, false
	}
	if err := a.CheckStores(); err != nil {
		lock.Release()
		fmt.Fprintf(a.Err, "panopticon %s: %s\n", mode, err.Error())
		return nil, false
	}
	return lock, true
}

// ---- cancel requests (CLI → running watch) ---------------------------------
//
// While a watch holds the lock it is the only writer of jobs.json, so `panopticon
// cancel` cannot edit the file (watch would overwrite it from memory on its next
// save). Instead it drops a request file that watch applies on its next 1s tick —
// which also lets watch tear down the live session, something the CLI cannot do.

var cancelReqRe = regexp.MustCompile(`^cancel-(-?\d+)\.request$`)

func (a *App) cancelRequestPath(n int) string {
	return filepath.Join(a.Dir, fmt.Sprintf("cancel-%d.request", n))
}

// RequestCancel asks the running watch to cancel PR n's job.
func (a *App) RequestCancel(n int) error {
	return os.WriteFile(a.cancelRequestPath(n), []byte(nowUTC()+"\n"), 0o644)
}

// CancelRequestPending reports whether PR n's request is still unapplied.
func (a *App) CancelRequestPending(n int) bool {
	_, err := os.Stat(a.cancelRequestPath(n))
	return err == nil
}

// PendingCancelRequests lists PR numbers with an unapplied cancel request, ascending.
func (a *App) PendingCancelRequests() []int {
	ents, err := os.ReadDir(a.Dir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range ents {
		if m := cancelReqRe.FindStringSubmatch(e.Name()); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				out = append(out, n)
			}
		}
	}
	sort.Ints(out)
	return out
}

// ClearCancelRequest marks PR n's request applied (the CLI waits on this).
func (a *App) ClearCancelRequest(n int) {
	_ = os.Remove(a.cancelRequestPath(n))
}

// Timing knobs for `cancel` (vars so tests can shrink them).
var (
	cancelAckTimeout  = 5 * time.Second  // wait for a watch to apply a request
	cancelLockTimeout = 30 * time.Second // wait for a short-lived poll/start to finish
	cancelPollEvery   = 100 * time.Millisecond
)
