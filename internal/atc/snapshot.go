package atc

import (
	"sort"
	"strings"
	"time"
)

// A Snapshot is the board at one moment, for display and for callers that only need to
// know what is held (the watch TUI, the job dispatcher). Taking one changes nothing: no
// state file is written and no event is logged.

// Waiter is one session standing in a line.
type Waiter struct {
	Name     string
	Ticket   string
	Reserved bool    // the resource is being kept for this session
	Waited   float64 // seconds in line
}

// BuildView is one running build.
type BuildView struct {
	Dir     string
	Name    string // the worktree's folder name
	PID     string
	Elapsed string // as ps prints it
	Lane    bool   // it runs in the module-build slot
}

// ResourceView is one worktree or emulator that is leased, reserved or waited for.
type ResourceView struct {
	Key     string
	Dir     string  // the worktree's path, when the lease recorded one
	Holder  string  // the session that last held it, or ""
	Session string  // that session's id
	Idle    float64 // seconds since the holder's last activity
	Held    bool    // the holder's lease is in force
	State   string  // "HELD", "free (lapsed)", "RESERVED for …"
	Queue   []Waiter
}

// EmulatorView is one attached emulator, with its last measured footprint.
type EmulatorView struct {
	ResourceView
	AVD         string
	FootprintMB float64
	Uptime      float64 // seconds, at the last measurement
	Due         bool    // a restart is due
	Measured    bool    // the recycler has measured it
}

// DiskView is the space on the volume that holds the home folder, and whether it is
// short enough to hold builds back.
type DiskView struct {
	FreeBytes     uint64
	TotalBytes    uint64
	CriticalBytes uint64 // the threshold; 0 when the check is off
	Critical      bool   // free space is under the threshold
	Cleaning      bool   // a clean-up is running
	Progress      string // how far that clean-up has got
	Hold          string // why no build may start now, or ""
	Trend         string // how fast free space is falling, or "" when not known
	Ledger        []LedgerRow
	LedgerAt      float64 // when the ledger was measured; 0 for never
}

// Snapshot is everything the board knows, already resolved for display.
type Snapshot struct {
	Now        float64
	Limit      int
	FreeSlots  int
	LaneSlots  int
	Builds     []BuildView
	BuildQueue []Waiter
	LaneQueue  []Waiter
	Worktrees  []ResourceView // every lease on record, held or not, sorted by key
	Emulators  []EmulatorView // attached emulators, sorted by serial
	Roster     []RosterView   // roster emulators that are not attached, in roster order
	Disk       DiskView
	Merged     []MergedWorktree // merged pull requests' worktrees waiting to be removed
}

func (b *Board) waiters(key string) []Waiter {
	queue := b.queue(key)
	out := make([]Waiter, len(queue))
	for i, entry := range queue {
		out[i] = Waiter{Name: str(entry, "name"), Ticket: str(entry, "ticket"),
			Reserved: has(entry, "offered"), Waited: b.now - num(entry, "since")}
	}
	return out
}

func (b *Board) resource(key string) ResourceView {
	view := ResourceView{Key: key, State: "free", Queue: b.waiters(key)}
	if lease := b.leases[key]; len(lease) > 0 {
		view.Holder, view.Session, view.Dir = str(lease, "name"), str(lease, "session"), str(lease, "dir")
		view.Idle = b.now - num(lease, "last_seen")
		alive := b.alive(view.Session)
		switch {
		case b.held(key) != nil:
			view.Held, view.State = true, "HELD"
		case !alive:
			view.State = "free (holder gone)"
		case b.parked(key, lease):
			view.State = "free (holder is waiting for a build slot)"
		default:
			view.State = "free (lapsed)"
		}
	}
	if !view.Held && len(view.Queue) > 0 && view.Queue[0].Reserved {
		view.State = "RESERVED for " + view.Queue[0].Name
	}
	return view
}

// Snapshot reads the board. It takes ATC's lock for the read, so it sees a consistent
// state, and gives it back without saving. The slow parts (the process table, adb) are
// read before the lock is taken: every session's hook waits on that lock, and a viewer
// that refreshes every few seconds must not make them wait on ps.
func (e *Env) Snapshot() (snap Snapshot, err error) {
	defer catch(&err)
	quiet := *e
	quiet.Quiet = true
	devices, _ := quiet.attachedDevices() // no adb, no emulators to show
	devices = append(devices, quiet.bootedSimulators()...)
	builds, err := quiet.runningBuilds(4 * time.Second)
	if err != nil {
		return snap, err
	}
	err = quiet.locked(func() error {
		b := quiet.newBoard()
		b.setRunning(builds)
		snap.Now, snap.Limit, snap.LaneSlots = b.now, quiet.buildLimit(), quiet.Builds.LaneSlots
		inLane := b.laneBuilds()
		for _, running := range b.running() {
			snap.Builds = append(snap.Builds, BuildView{Dir: running.dir, Name: pyBase(running.dir), PID: running.pid,
				Elapsed: running.elapsed, Lane: inLane.has(running.dir)})
		}
		snap.FreeSlots = b.freeSlots()
		snap.BuildQueue, snap.LaneQueue = b.waiters(BuildSlot), b.waiters(LaneSlot)

		keys := map[string]bool{}
		for key := range b.leases {
			keys[key] = true
		}
		for key := range b.queues.lines {
			keys[key] = true
		}
		delete(keys, BuildSlot)
		delete(keys, LaneSlot)
		attached := map[string]bool{}
		for _, serial := range devices {
			attached[serial] = true
			keys[serial] = true
		}
		health := quiet.loadHealth()
		for _, key := range sortedKeys(keys) {
			if !isDevice(key) {
				snap.Worktrees = append(snap.Worktrees, b.resource(key))
				continue
			}
			if !attached[key] {
				continue
			}
			view := EmulatorView{ResourceView: b.resource(key)}
			if state := health[key]; has(state, "measured") {
				view.Measured, view.AVD = true, str(state, "avd")
				view.FootprintMB, view.Uptime, view.Due = num(state, "footprint_mb"), num(state, "uptime"), truthy(state["due"])
			}
			snap.Emulators = append(snap.Emulators, view)
		}
		snap.Roster = quiet.rosterViews(attached, b.now)
		return nil
	})
	sort.SliceStable(snap.Builds, func(i, j int) bool { return snap.Builds[i].Name < snap.Builds[j].Name })
	snap.Disk, snap.Merged = e.diskDetail(), e.loadMerged()
	return snap, err
}

// HolderOf says why the worktree at path is in use, or "" when it is free: a live
// session holds a lease on it, or a build is running in it. except names sessions whose
// own leases, and their sub-agents', do not count (a job is not blocked by itself). ATC
// knows a worktree by its folder name, so that is what is matched.
func (s Snapshot) HolderOf(path string, except map[string]bool) string {
	path = strings.TrimRight(path, "/")
	key := pyBase(path)
	for _, w := range s.Worktrees {
		if w.Key == key && w.Held && !except[sessionOf(w.Session)] {
			return "in use by session " + w.Holder
		}
	}
	for _, running := range s.Builds {
		if running.Dir == path {
			return "a build is running in it (pid " + running.PID + ")"
		}
	}
	return ""
}
