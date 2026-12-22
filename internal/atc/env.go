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

	"panopticon/internal/wtstatus"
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
		// GrantGapSeconds: a granted build still counts for this long after its process
		// has gone, since its command may start another build.
		GrantGapSeconds float64 `json:"grant_gap_seconds"`
		// WatchSeconds is how often the service looks for builds that have ended, to
		// record how long each ran (builds.go). 0 for never.
		WatchSeconds float64 `json:"watch_seconds"`
		// HookDeadlineSeconds: a build the hook cannot judge within this long of starting
		// is refused. Claude Code runs a command whose hook has not answered by the hook's
		// own timeout, so this must be shorter than that. 0 for no deadline.
		HookDeadlineSeconds float64 `json:"hook_deadline_seconds"`
		// ToolPatterns are regular expressions for the names of tools, other than the
		// shell, whose call starts a build (one an MCP server offers, say). Each is matched
		// against the whole name. A call to one takes a build slot as a build command
		// does; the hook has to be registered for those tools to be asked at all.
		ToolPatterns []string `json:"tool_patterns"`
		// Xcode: builds run through xcodebuild, which share the slots with Gradle's
		// (xcode.go). BuildPatterns are matched from the start of an invocation written as
		// `<command> <arguments>`, after a launcher (xcrun, bundle exec) is taken off; one
		// that also matches a SkipPattern only asks a question or fetches, and is not a
		// build. ProcessPattern matches the program name of a running build. With no
		// BuildPatterns none of it is looked for.
		Xcode struct {
			BuildPatterns  []string `json:"build_patterns"`
			SkipPatterns   []string `json:"skip_patterns"`
			ProcessPattern string   `json:"process_pattern"`
		} `json:"xcode"`
	} `json:"builds"`
	Devices struct {
		// RunDirectory names a folder, under a worktree root, that holds one run directory
		// per device, named by serial. "" for none.
		RunDirectory string `json:"run_directory"`
		// ToolPatterns are regular expressions for commands, other than adb and Gradle
		// installs, that drive a device.
		ToolPatterns []string `json:"tool_patterns"`
		// Roster is the emulators the machine is meant to have running. The service
		// starts one that has been gone for RosterGraceSeconds (see roster.go).
		Roster []RosterEntry `json:"roster"`
		// MaxEmulators: how many emulators the machine runs at once, whoever started
		// them. Over it, the free one unused longest is shut down, and no roster emulator
		// is started (see retire.go). 0 for no limit.
		MaxEmulators int `json:"max_emulators"`
		// RosterGraceSeconds: how long a roster emulator may be gone before it is started,
		// so that someone restarting it by hand is not raced.
		RosterGraceSeconds float64 `json:"roster_grace_seconds"`
		// ParkedLeaseSeconds: a session waiting in line for a build slot cannot be about
		// to use its emulator. While it waits, an emulator it holds lapses after this long
		// idle, so it does not sit unused while other sessions need one. An emulator the
		// waiting build's command named is the exception: it is kept for that build.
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
		IdleBoostSeconds float64 `json:"idle_boost_seconds"`
		// IdleSeconds: an emulator nobody has held or used for this long is shut down, to
		// give its memory back. One on the roster is started again when a command names
		// it, or when no running emulator is free. 0: never shut down for being idle.
		IdleSeconds       float64 `json:"idle_seconds"`
		BoostMaxOvertakes int     `json:"boost_max_overtakes"`
		// SimulatorList is the command that lists the booted simulators, one a line with
		// its identifier and `(Booted)`. A simulator is leased like an emulator, by its
		// identifier (xcode.go). Empty, or a command that does not answer: none are listed.
		SimulatorList []string `json:"simulator_list"`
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
		// TraceRemoval: delete a finished worktree's folder here, recording what each
		// directory listing gave, before git is asked to remove the worktree. For
		// finding out why git's own deletion stops partway; off unless asked for.
		TraceRemoval bool `json:"trace_removal"`
		// MergedSeconds: how often the service tries the merged worktrees still waiting.
		MergedSeconds float64 `json:"merged_seconds"`
		// Reclaim: what the service deletes by itself, all of it regenerable (reclaim.go).
		Reclaim Reclaim `json:"reclaim"`
		// SampleSeconds: how often free space is recorded, for the rate it is falling at.
		SampleSeconds float64 `json:"sample_seconds"`
		// WarnGB: with less free space than this the user and the sessions are told, once;
		// nothing is held. FallGB: the same when free space has fallen by more than this
		// within FallSeconds, going by the recorded samples. 0 turns either off.
		WarnGB      float64 `json:"warn_gb"`
		FallGB      float64 `json:"fall_gb"`
		FallSeconds float64 `json:"fall_seconds"`
		// Ledger: the folders whose size is measured for the ledger, at most every
		// LedgerSeconds, while no build runs or once it is well past due. 0 turns it off.
		Ledger        []string `json:"ledger"`
		LedgerSeconds float64  `json:"ledger_seconds"`
	} `json:"disk"`
	Agents struct {
		// Separate: a sub-agent holds leases and places in line of its own, so two
		// sub-agents of one session exclude each other as two sessions do (owner.go). It
		// needs the stop hook registered for SubagentStop as well as Stop; without that a
		// finished sub-agent keeps what it held until the lease lapses.
		Separate bool `json:"separate"`
		// IdleSeconds: a sub-agent that has not used what it holds for this long gives
		// way to another sub-agent of its session, unless it has a build running there. A
		// session whose hooks were read before SubagentStop was registered never reports
		// a sub-agent finishing; this bounds how long its successor waits.
		IdleSeconds float64 `json:"idle_seconds"`
	} `json:"agents"`
	// Pressure: what the service does when the machine runs short of something a probe
	// measures (pressure.go). With no probes it does nothing.
	Pressure struct {
		// Seconds: how often the probes are run. At most one thing is stopped each time.
		Seconds float64         `json:"seconds"`
		Probes  []PressureProbe `json:"probes"`
		// Emulators: shut down an emulator nobody holds or waits for, after the shed commands.
		Emulators bool `json:"emulators"`
		// Simulators: shut down a booted simulator nobody holds, waits for or has used
		// lately, after the emulators. Off unless set: ATC cannot see every use of one.
		Simulators bool `json:"simulators"`
		// AnnounceSeconds: how long a warning must have lasted before the other sessions
		// are told of it. Critical is told at once, and nothing else waits for this.
		AnnounceSeconds float64 `json:"announce_seconds"`
		// Shed: commands that stop idle things, tried in order before the emulators.
		Shed []ShedStep `json:"shed"`
		// LimitDrop: how far under the limit in force the build limit may be lowered when
		// nothing idle is left, one step every LimitSeconds. 0: never lowered.
		LimitDrop    int     `json:"limit_drop"`
		LimitSeconds float64 `json:"limit_seconds"`
		// CalmSeconds: how long every probe must have been normal before the build limit
		// is put back and the roster and the tuner carry on.
		CalmSeconds float64 `json:"calm_seconds"`
	} `json:"pressure"`
	// Announce is a command that tells the other sessions something (a message bus, a
	// chat tool); the message is added as its last argument. Empty: nobody is told.
	Announce []string `json:"announce"`
	// Plugins teach the hook about tools it does not know (plugin.go).
	Plugins []Plugin `json:"plugins"`
}

// Reclaim is the continuous clean-up: things that can be rebuilt or downloaded again,
// deleted once they have sat unused long enough.
type Reclaim struct {
	// Seconds: how often the service looks. 0 turns all of it off.
	Seconds float64 `json:"seconds"`
	// Tiers: the less free space, the sooner an idle worktree loses its build output
	// and the build cache its unused entries. With more free than every tier's
	// BelowGB, neither is touched.
	Tiers []ReclaimTier `json:"tiers"`
	// BuildOutput: the folder names that hold build output. Only one that git
	// ignores, with nothing tracked inside, is deleted. Empty turns it off.
	BuildOutput []string `json:"build_output"`
	// BuildCache: a folder of cache entries, one file each, whose modification time
	// is its last use (Gradle's local build cache). "" turns it off.
	BuildCache string `json:"build_cache"`
	// Subagents: the folder-name pattern of worktrees made for subagents. One whose
	// work is all in the base branch is removed once it is idle. "" turns it off.
	Subagents string `json:"subagents"`
	// RunFiles: the file-name pattern of large files copied into the device run
	// directory (APKs). Identical copies are made to share their storage, and one
	// older than RunFileDays is deleted unless its device is in use. "" turns it off.
	RunFiles    string  `json:"run_files"`
	RunFileDays float64 `json:"run_file_days"`
	// Caches: folders kept one per version of a tool; checked every CacheSeconds.
	Caches       []CacheRule `json:"caches"`
	CacheSeconds float64     `json:"cache_seconds"`
}

// ReclaimTier: with less than BelowGB free, what has been idle IdleDays goes.
type ReclaimTier struct {
	BelowGB  float64 `json:"below_gb"`
	IdleDays float64 `json:"idle_days"`
}

// CacheRule is a set of folders, one per version of a tool. A folder goes when nothing
// in it (or in Activity, with {name} standing for the folder's name) has changed for
// IdleDays, it is not among the KeepNewest newest by name, and, with GradleWrapper, no
// worktree's Gradle wrapper asks for that version.
type CacheRule struct {
	Name          string  `json:"name"`
	Glob          string  `json:"glob"`
	KeepNewest    int     `json:"keep_newest"`
	IdleDays      float64 `json:"idle_days"`
	GradleWrapper bool    `json:"gradle_wrapper"`
	Activity      string  `json:"activity"`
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
	s.Agents.IdleSeconds = 5 * 60
	s.Queues.TTLSeconds = 20 * 60
	s.Queues.OfferSeconds = 10 * 60
	s.Queues.HolderNoteSeconds = 10 * 60
	s.Builds.Limit = 4
	s.Builds.CommandPattern = `^(gradlew|gradle|build\w*\.sh)$`
	s.Builds.LaneSlots = 1
	s.Builds.GrantPendingSeconds = 60
	s.Builds.GrantGapSeconds = 30
	s.Builds.WatchSeconds = 10
	s.Builds.HookDeadlineSeconds = 20
	s.Builds.Xcode.BuildPatterns = []string{`xcodebuild\b`, `tuist\s+(?:build|test|cache)\b`, `swift\s+(?:build|test|run)\b`, `fastlane\s+\w`}
	s.Builds.Xcode.SkipPatterns = []string{
		`xcodebuild\b.*\s-(?:version|find|find-executable|find-library|list|showsdks|showBuildSettings|showdestinations|showTestPlans|help|usage|license` +
			`|checkFirstLaunchStatus|runFirstLaunch|downloadPlatform|downloadAllPlatforms|importPlatform|resolvePackageDependencies` +
			`|exportArchive|exportLocalizations|importLocalizations|create-xcframework)(?:\s|$)`,
		`fastlane\s+(?:match|cert|sigh|pem|pilot|deliver|supply|produce|precheck|frameit|lanes|list|actions?|env|init|docs|help` +
			`|new_action|add_plugin|install_plugins|update_plugins|update_fastlane|search_plugins|enable_auto_complete)(?:\s|$)`,
	}
	s.Builds.Xcode.ProcessPattern = `^(?:xcodebuild|swift-build)$`
	s.Devices.SimulatorList = []string{"xcrun", "simctl", "list", "devices", "booted"}
	s.Devices.ParkedLeaseSeconds = 5 * 60
	s.Devices.RosterGraceSeconds = 2 * 60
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
	s.Disk.SampleSeconds = 300
	s.Disk.FallSeconds = 3600
	s.Pressure.Seconds = 60
	s.Pressure.Emulators = true
	s.Pressure.LimitDrop = 1
	s.Pressure.LimitSeconds = 10 * 60
	s.Pressure.CalmSeconds = 30 * 60
	s.Disk.LedgerSeconds = 24 * 3600
	s.Disk.Ledger = []string{"~/.gradle/caches/build-cache-1", "~/.gradle", "~/.android/avd", "~/Library/Caches", "~/.npm",
		"~/Library/Developer/Xcode/DerivedData"}
	s.Disk.Reclaim = Reclaim{
		Seconds:      900,
		Tiers:        []ReclaimTier{{BelowGB: 400, IdleDays: 7}, {BelowGB: 200, IdleDays: 3}, {BelowGB: 100, IdleDays: 1}},
		BuildOutput:  []string{"build", ".gradle"},
		BuildCache:   "~/.gradle/caches/build-cache-1",
		Subagents:    "agent-*",
		RunFiles:     "*.apk",
		RunFileDays:  2,
		CacheSeconds: 24 * 3600,
		Caches: []CacheRule{
			{Name: "Gradle version caches", Glob: "~/.gradle/caches/[0-9]*.[0-9]*", IdleDays: 30, GradleWrapper: true,
				Activity: "~/.gradle/daemon/{name}"},
			{Name: "Android Studio caches", Glob: "~/Library/Caches/Google/AndroidStudio*", KeepNewest: 1, IdleDays: 30},
			// Xcode's build output: a folder per project, and the caches its builds share.
			{Name: "Xcode build output", Glob: "~/Library/Developer/Xcode/DerivedData/*", IdleDays: 7},
		},
	}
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
	// began is when the hook process started, if it says; lockBy, when set, is when
	// locked gives up waiting for the state lock.
	began, lockBy time.Time

	// removeMerged judges one merged worktree and removes it if that is safe; a seam,
	// so tests of the sweep need no git.
	removeMerged func(MergedWorktree) (mergedOutcome, string)
	// finisher returns, for one sweep, what judges a worktree that has no pull
	// request to go by and removes it if all its work is in the base branch.
	finisher func() func(repo, path string) (mergedOutcome, string)

	patterns *patterns
}

// NewEnv reads the settings for the state directory ($ATC_DIR, or ~/.claude/atc).
// Settings that cannot be used are an error, and an event (settings-error): the hook
// lets every call through while they stand, and that should not go unseen.
func NewEnv(world World) (*Env, error) {
	home := world.HomeDir()
	dir := os.Getenv("ATC_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".claude", "atc")
	}
	// What was last logged is kept, so that the same trouble is logged once and not by
	// every hook call.
	said := filepath.Join(dir, "settings-error")
	e, err := newEnv(world, home, dir)
	if err == nil {
		_ = os.Remove(said)
		return e, nil
	}
	if last, _ := os.ReadFile(said); string(last) != err.Error() {
		teller := &Env{Settings: DefaultSettings(), World: world, Home: home, Dir: dir}
		if teller.logEvent("settings-error", F("error", err.Error())) == nil {
			_ = writeFile(said, []byte(err.Error()))
		}
	}
	return nil, err
}

func newEnv(world World, home, dir string) (*Env, error) {
	config := os.Getenv("ATC_CONFIG")
	if config == "" {
		config = filepath.Join(dir, "atc.json")
	}
	settings, err := LoadSettings(config)
	if err != nil {
		return nil, err
	}
	e := &Env{Settings: settings, World: world, Home: home, Dir: dir, Command: "panopticon atc"}
	now := func() time.Time { return localTime(e.Now()) }
	applier := wtstatus.Applier{Trace: settings.Disk.TraceRemoval}
	e.removeMerged = gitRemover{now: now, applier: applier}.remove
	e.finisher = func() func(string, string) (mergedOutcome, string) {
		// One read of the process table serves the whole sweep.
		return gitRemover{now: now, scanner: wtstatus.NewScanner(false), applier: applier}.removeFinished
	}
	if e.patterns, err = compilePatterns(e); err != nil {
		return nil, err
	}
	if err = checkRoster(e.Devices.Roster); err != nil {
		return nil, err
	}
	if err = checkPressure(&e.Settings); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Env) path(name string) string { return filepath.Join(e.Dir, name) }

// The state files.
func (e *Env) leasesPath() string      { return e.path("leases.json") }
func (e *Env) lockPath() string        { return e.path("lock") }
func (e *Env) eventsPath() string      { return e.path("events.jsonl") }
func (e *Env) queuesPath() string      { return e.path("queues.json") }
func (e *Env) grantsPath() string      { return e.path("build-grants.json") }
func (e *Env) lanePath() string        { return e.path("module-builds.json") }
func (e *Env) healthPath() string      { return e.path("emulator-health.json") }
func (e *Env) diskPath() string        { return e.path("disk.json") }
func (e *Env) cleanupPath() string     { return e.path("cleanup.json") }
func (e *Env) mergedPath() string      { return e.path("merged.json") }
func (e *Env) reclaimPath() string     { return e.path("reclaim.json") }
func (e *Env) diskSamplesPath() string { return e.path("disk-samples.jsonl") }
func (e *Env) ledgerPath() string      { return e.path("disk-ledger.jsonl") }
func (e *Env) tunePath() string        { return e.path("tune.log") }
func (e *Env) sessionsDir() string     { return filepath.Join(e.Home, ".claude", "sessions") }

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
