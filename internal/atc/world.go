package atc

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// World is the machine as ATC sees it: the clock, the processes it asks questions of,
// and the ones it signals or starts. It is an interface so the rules can be run against
// a simulated machine and checked step by step against the original implementation.
type World interface {
	HomeDir() string
	// Now is seconds since the epoch.
	Now() float64
	Sleep(seconds float64)
	// Run returns what a command printed. A command that could not be started, or that
	// outlived timeout, is an error; one that exited non-zero is an exitError, with what
	// it printed. Env.Run drops that one and Env.Check keeps it.
	Run(timeout time.Duration, argv ...string) (string, error)
	// Stream runs a command like Run, passing each line it prints (stdout and stderr)
	// to line as it appears, for a command that runs long enough to want watching.
	Stream(timeout time.Duration, line func(string), argv ...string) error
	// Start launches a long-lived process detached from this one, its output appended to logPath.
	Start(argv []string, logPath string) error
	Alive(pid int) bool
	Signal(pid int, signal int)
	// Random returns n bytes for a ticket.
	Random(n int) []byte
	// DiskSpace is the free and total bytes on the volume holding path; zeros when unknown.
	DiskSpace(path string) (free, total uint64)
}

// realWorld is the machine itself.
type realWorld struct{}

// NewWorld is the machine itself, or the simulated one a test harness has asked for.
func NewWorld() World {
	if simulated != nil {
		if world := simulated(); world != nil {
			return world
		}
	}
	return realWorld{}
}

// simulated is set by builds tagged atcsim; see world_sim.go.
var simulated func() World

// leaving is called before the process exits, so a simulated world can record what happened.
var leaving = func() {}

func (realWorld) HomeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

func (realWorld) Now() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func (realWorld) Sleep(seconds float64) {
	time.Sleep(time.Duration(seconds * float64(time.Second)))
}

// slowError is ATC running out of time: a command that did not answer, or the state lock
// not coming free. The hook refuses a build on one and lets anything else through.
type slowError struct{ what string }

func (s slowError) Error() string { return s.what }

func (realWorld) Run(timeout time.Duration, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	if ctx.Err() != nil {
		// Name the command: under load it is ps or adb that runs out of time, and the
		// event log should say which.
		return "", slowError{fmt.Sprintf("%s did not answer within %s", strings.Join(argv, " "), timeout)}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exitError{strings.Join(argv, " "), exit.ExitCode(), strings.TrimSpace(string(exit.Stderr))}
	}
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// exitError is a command that ran and exited with a status other than 0.
type exitError struct {
	command string
	status  int
	said    string // what it wrote to stderr
}

func (x exitError) Error() string {
	text := fmt.Sprintf("%s exited with status %d", x.command, x.status)
	if x.said != "" {
		text += ": " + x.said
	}
	return text
}

// Run returns what a command printed, whatever status it exited with: for a command
// whose output is the answer (ps, adb devices) or whose failure changes nothing.
func (e *Env) Run(timeout time.Duration, argv ...string) (string, error) {
	out, err := e.World.Run(timeout, argv...)
	if errors.As(err, &exitError{}) {
		return out, nil
	}
	return out, err
}

// Check runs a command that has to succeed for what follows to be true: one that exits
// non-zero is an error too.
func (e *Env) Check(timeout time.Duration, argv ...string) (string, error) {
	return e.World.Run(timeout, argv...)
}

func (realWorld) Stream(timeout time.Duration, line func(string), argv ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	read, write := io.Pipe()
	cmd.Stdout, cmd.Stderr = write, write
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		lines := bufio.NewScanner(read)
		lines.Buffer(make([]byte, 64<<10), 1<<20)
		for lines.Scan() {
			line(lines.Text())
		}
		_, _ = io.Copy(io.Discard, read) // a line too long to scan must not block the command
	}()
	err := cmd.Wait()
	write.Close()
	<-done
	if ctx.Err() != nil {
		return fmt.Errorf("%s did not finish within %s", strings.Join(argv, " "), timeout)
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return err
	}
	return nil
}

func (realWorld) Start(argv []string, logPath string) error {
	log, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (realWorld) Alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	// EPERM means the process exists and belongs to someone else. The original treated
	// that as gone (any OSError), and sessions are always this user's.
	return err == nil
}

func (realWorld) Signal(pid int, signal int) {
	_ = syscall.Kill(pid, syscall.Signal(signal))
}

func (realWorld) Random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func (realWorld) DiskSpace(path string) (free, total uint64) {
	var stat syscall.Statfs_t
	if syscall.Statfs(path, &stat) != nil {
		return 0, 0
	}
	return stat.Bavail * uint64(stat.Bsize), stat.Blocks * uint64(stat.Bsize)
}
