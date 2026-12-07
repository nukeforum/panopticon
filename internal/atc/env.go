// Package atc is air traffic control for concurrent Claude Code sessions on one machine.
// A PreToolUse hook gives each worktree and each emulator one owning session at a time,
// limits how many builds run at once, and queues a refused request behind a ticket; a
// Stop hook keeps a queued session from ending its turn with nothing set to wake it.
//
// It is a port of the Python script that first did this job and reads and writes the
// same state files, so the two can be swapped under running sessions.
package atc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Settings are one machine's choices. Every field has a default (DefaultSettings); the
// file is atc.json in the state directory, or $ATC_CONFIG.
type Settings struct {
	Workspaces struct {
		// Roots are folders whose children are worktrees. `*` stands for one path segment.
		Roots []string `json:"roots"`
		// LeaseSeconds: a lease lapses after this long without a mutation by its holder,
		// unless the holder still has a build running in the worktree.
		LeaseSeconds float64 `json:"lease_seconds"`
	} `json:"workspaces"`
	// Queues: a denied request joins a FIFO queue for that resource. When the resource
	// frees, it is reserved for the head of the queue for OfferSeconds; nobody else can
	// take it in that window. A queue entry needs a heartbeat (a retry, or a running
	// `wait <ticket>`) at least every TTLSeconds.
	Queues struct {
		TTLSeconds        float64 `json:"ttl_seconds"`
		OfferSeconds      float64 `json:"offer_seconds"`
		HolderNoteSeconds float64 `json:"holder_note_seconds"`
	} `json:"queues"`
	Builds struct {
		// Limit applies when none has been set with `limit` or by the tuner.
		Limit int `json:"limit"`
		// CommandPattern is matched against the base name of a command word.
		CommandPattern string `json:"command_pattern"`
		// LaneSlots are kept for builds confined to named modules outside HeavyModules, on
		// top of the limit, so they do not sit behind builds that compile everything.
		LaneSlots    int      `json:"lane_slots"`
		HeavyModules []string `json:"heavy_modules"`
		// GrantPendingSeconds: a granted build counts against the limit for this long
		// before its process shows up.
		GrantPendingSeconds float64 `json:"grant_pending_seconds"`
	} `json:"builds"`
	Devices struct {
		// RunDirectory names a folder, under a worktree root, that holds one run directory
		// per device, named by serial. "" for none.
		RunDirectory string `json:"run_directory"`
		// ToolPatterns are regular expressions for commands, other than adb and Gradle
		// installs, that drive a device.
		ToolPatterns []string `json:"tool_patterns"`
		// ParkedLeaseSeconds: a session waiting in line for a build slot cannot be about
		// to use its emulator. While it waits, an emulator it holds lapses after this long
		// idle, so it does not sit unused while other sessions need one.
		ParkedLeaseSeconds float64 `json:"parked_lease_seconds"`
		// ClaimSeconds: a turn at an emulator is taken when it comes up, not held in
		// reserve. The session at the head of the line has this long to start using it;
		// if it does not, or is still waiting for a build slot, it moves down BumpPlaces
		// and is dropped after MaxMisses unclaimed turns.
		ClaimSeconds float64 `json:"claim_seconds"`
		BumpPlaces   int     `json:"bump_places"`
		MaxMisses    int     `json:"max_misses"`
		// IdleBoostSeconds: a queued build that is for an emulator idle this long moves
		// ahead of the builds that are not waiting on one. No waiting build is overtaken
		// more than BoostMaxOvertakes times, and an emulator earns one boost per idle spell.
		IdleBoostSeconds  float64 `json:"idle_boost_seconds"`
		BoostMaxOvertakes int     `json:"boost_max_overtakes"`
	} `json:"devices"`
	Recycle struct {
		FootprintMB   float64 `json:"footprint_mb"`
		UptimeSeconds float64 `json:"uptime_seconds"`
		// QuietSeconds: a free emulator is restarted only once nobody has touched it for this long.
		QuietSeconds float64 `json:"quiet_seconds"`
		// RestartSeconds: how long a restart may take before sessions stop being told to wait for it.
		RestartSeconds float64 `json:"restart_seconds"`
		NoteSeconds    float64 `json:"note_seconds"`
		SweepSeconds   float64 `json:"sweep_seconds"`
	} `json:"recycle"`
	Tuner struct {
		Window      int     `json:"window"`
		IdleToRaise float64 `json:"idle_to_raise"`
		MaxLimit    int     `json:"max_limit"`
	} `json:"tuner"`
	Dashboard struct {
		Port int `json:"port"`
	} `json:"dashboard"`
	Disk struct {
		// CriticalGB: with less free space than this on the home volume, the user is
		// warned and no new build starts until a clean-up has run. 0 turns the check off.
		CriticalGB float64 `json:"critical_gb"`
		// CheckSeconds: how often the service looks.
		CheckSeconds float64 `json:"check_seconds"`
		// Cleanup: the clean-up, as steps run in order. A step whose command starts with
		// "panopticon" runs this binary.
		Cleanup []CleanupStep `json:"cleanup"`
		// CleanupMerged: remove the worktree of a pull request that has merged, once
		// nothing uses it, instead of leaving it for the next full clean-up.
		CleanupMerged bool `json:"cleanup_merged"`
		// MergedSeconds: how often the service tries the merged worktrees still waiting.
		MergedSeconds float64 `json:"merged_seconds"`
	} `json:"disk"`
}

// CleanupStep is one part of the disk clean-up: Preview prints what would be removed
// and removes nothing; Apply removes it.
type CleanupStep struct {
	Name    string   `json:"name"`
	Preview []string `json:"preview"`
	Apply   []string `json:"apply"`
}

// DefaultSettings are the values the Python original had built in, except where those
// were particular to one machine (worktree roots, heavy modules, device tools).
func DefaultSettings() Settings {
	var s Settings
	s.Workspaces.Roots = []string{"~/.claude/worktrees/*"}
	s.Workspaces.LeaseSeconds = 30 * 60
	s.Queues.TTLSeconds = 20 * 60
	s.Queues.OfferSeconds = 10 * 60
	s.Queues.HolderNoteSeconds = 10 * 60
	s.Builds.Limit = 4
	s.Builds.CommandPattern = `^(gradlew|gradle|build\w*\.sh)$`
	s.Builds.LaneSlots = 1
	s.Builds.GrantPendingSeconds = 60
	s.Devices.ParkedLeaseSeconds = 5 * 60
	s.Devices.ClaimSeconds = 2 * 60
	s.Devices.BumpPlaces = 2
	s.Devices.MaxMisses = 3
	s.Devices.IdleBoostSeconds = 10 * 60
	s.Devices.BoostMaxOvertakes = 2
	s.Recycle.FootprintMB = 16 * 1024
	s.Recycle.UptimeSeconds = 24 * 3600
	s.Recycle.QuietSeconds = 10 * 60
	s.Recycle.RestartSeconds = 10 * 60
	s.Recycle.NoteSeconds = 30 * 60
	s.Recycle.SweepSeconds = 5 * 60
	s.Tuner.Window = 5
	s.Tuner.IdleToRaise = 30
	s.Tuner.MaxLimit = 10
	s.Dashboard.Port = 8765
	s.Disk.CriticalGB = 20
	s.Disk.CheckSeconds = 60
	s.Disk.CleanupMerged = true
	s.Disk.MergedSeconds = 300
	s.Disk.Cleanup = []CleanupStep{{
		Name:    "worktrees whose work is merged, dead or dangling",
		Preview: []string{"panopticon", "worktrees", "--gc", "--progress"},
		Apply:   []string{"panopticon", "worktrees", "--gc", "--apply", "--progress"},
	}}
	return s
}

// LoadSettings overlays the file at path, if there is one, on the defaults. A key the
// program does not know is an error, so a misspelling cannot silently do nothing.
func LoadSettings(path string) (Settings, error) {
	s := DefaultSettings()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// The queue names of the two build lines.
const (
	BuildSlot = "build-slot"
	LaneSlot  = "build-slot-module"
)

// BuildQueues are the lines a build can wait in.
var BuildQueues = []string{BuildSlot, LaneSlot}

// Env is everything the logic needs from outside itself: the settings, where state is
// kept, and the machine (World).
type Env struct {
	Settings
	World
	Home string
	// Dir holds the state files. It is apart from the code so an upgrade never touches it.
	Dir string
	// Command is what sessions are told to run.
	Command string
	// Quiet drops event-log writes. A read-only viewer sets it: working out a queue's
	// state logs expiries and bumps, and only the process that saves them may log them.
	Quiet bool

	// removeMerged judges one merged worktree and removes it if that is safe; a seam,
	// so tests of the sweep need no git.
	removeMerged func(MergedWorktree) (mergedOutcome, string)

	patterns *patterns
}

// NewEnv reads the settings for the state directory ($ATC_DIR, or ~/.claude/atc).
func NewEnv(world World) (*Env, error) {
	home := world.HomeDir()
	dir := os.Getenv("ATC_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".claude", "atc")
	}
	config := os.Getenv("ATC_CONFIG")
	if config == "" {
		config = filepath.Join(dir, "atc.json")
	}
	settings, err := LoadSettings(config)
	if err != nil {
		return nil, err
	}
	e := &Env{Settings: settings, World: world, Home: home, Dir: dir, Command: "panopticon atc"}
	e.removeMerged = gitRemover{now: func() time.Time { return localTime(e.Now()) }}.remove
	if e.patterns, err = compilePatterns(e); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Env) path(name string) string { return filepath.Join(e.Dir, name) }

// The state files.
func (e *Env) leasesPath() string  { return e.path("leases.json") }
func (e *Env) lockPath() string    { return e.path("lock") }
func (e *Env) eventsPath() string  { return e.path("events.jsonl") }
func (e *Env) queuesPath() string  { return e.path("queues.json") }
func (e *Env) grantsPath() string  { return e.path("build-grants.json") }
func (e *Env) lanePath() string    { return e.path("module-builds.json") }
func (e *Env) healthPath() string  { return e.path("emulator-health.json") }
func (e *Env) diskPath() string    { return e.path("disk.json") }
func (e *Env) cleanupPath() string { return e.path("cleanup.json") }
func (e *Env) mergedPath() string  { return e.path("merged.json") }
func (e *Env) tunePath() string    { return e.path("tune.log") }
func (e *Env) sessionsDir() string { return filepath.Join(e.Home, ".claude", "sessions") }

// limitPath holds the build limit now in force, written by `limit` and by the tuner.
func (e *Env) limitPath() string { return e.path("config.json") }

// expandHome is Python's os.path.expanduser for the forms a config or command uses.
func (e *Env) expandHome(path string) string {
	if path == "~" {
		return e.Home
	}
	if strings.HasPrefix(path, "~/") {
		return e.Home + path[1:]
	}
	return path
}

func (e *Env) heavy(module string) bool {
	for _, name := range e.Builds.HeavyModules {
		if name == module {
			return true
		}
	}
	return false
}

// Open is ATC on this machine, with its settings read.
func Open() (*Env, error) { return NewEnv(NewWorld()) }

// Installed reports whether ATC is in use on this machine: its hook has recorded at
// least one lease. Where it is not, the board is empty and says nothing about who is
// working where.
func (e *Env) Installed() bool {
	_, err := os.Stat(e.leasesPath())
	return err == nil
}
