package atc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"panopticon/internal/wtstatus"
)

// Continuous clean-up. The disk fills with things that can be made again: build output
// in worktrees nobody is building in, build-cache entries nothing has read, worktrees
// left by subagents that have finished, copies of the same APK, caches of tool versions
// no longer used. Left alone they are found only when builds stop for lack of space,
// and then removed in one long clean-up. The service instead removes each once it has
// sat unused long enough, and sooner the less space is free (Reclaim, in the settings).
//
// Nothing here deletes work. Build output goes only where git ignores it and tracks
// nothing inside; a subagent's worktree only when all of it is in the base branch.

// reclaimState is what the sweeps remember between runs, so that a worktree examined
// once is not examined again until something in it has changed.
type reclaimState struct {
	// Trimmed: worktree -> when its build output was last removed (or found absent).
	Trimmed map[string]float64 `json:"trimmed,omitempty"`
	// Kept: subagent worktree -> when it was examined and found not finished.
	Kept map[string]float64 `json:"kept,omitempty"`
	// Files: run file -> what it was when last read, to hash each copy once.
	Files map[string]runFile `json:"files,omitempty"`
	// Caches: when the tool caches were last checked.
	Caches float64 `json:"caches,omitempty"`
}

type runFile struct {
	Size   int64   `json:"size"`
	Mtime  float64 `json:"mtime"`
	Sum    string  `json:"sum"`
	Shared bool    `json:"shared,omitempty"` // already shares storage with another copy
}

func (e *Env) loadReclaim() *reclaimState {
	st := &reclaimState{}
	readJSON(e.reclaimPath(), st)
	if st.Trimmed == nil {
		st.Trimmed = map[string]float64{}
	}
	if st.Kept == nil {
		st.Kept = map[string]float64{}
	}
	if st.Files == nil {
		st.Files = map[string]runFile{}
	}
	return st
}

const day = 86400.0

// The most a sweep takes on, so one sweep stays short; the next carries on.
const (
	trimPerSweep     = 8
	subagentPerSweep = 15
)

// reclaimIdleDays is how long something must have sat idle to go, with this much free:
// the tier with the lowest BelowGB that the free space is under. ok is false with more
// free than every tier asks for.
func (e *Env) reclaimIdleDays(freeBytes uint64) (days float64, ok bool) {
	freeGB, below := float64(freeBytes)/gigabyte, 0.0
	for _, tier := range e.Disk.Reclaim.Tiers {
		if freeGB < tier.BelowGB && (!ok || tier.BelowGB < below) {
			days, below, ok = tier.IdleDays, tier.BelowGB, true
		}
	}
	return days, ok
}

// worktreeDirs lists the folders under the worktree roots, the run directory excepted.
func (e *Env) worktreeDirs() []string {
	var dirs []string
	for _, root := range e.Workspaces.Roots {
		parents, _ := filepath.Glob(strings.TrimRight(e.expandHome(root), "/"))
		for _, parent := range parents {
			entries, _ := os.ReadDir(parent)
			for _, entry := range entries {
				if entry.IsDir() && entry.Name() != e.Devices.RunDirectory && !strings.HasPrefix(entry.Name(), ".") {
					dirs = append(dirs, filepath.Join(parent, entry.Name()))
				}
			}
		}
	}
	sort.Strings(dirs)
	return dirs
}

// adminDir is where git keeps a checkout's own state (its index and HEAD), or "" for a
// folder that is not a checkout.
func adminDir(path string) string {
	dotGit := filepath.Join(path, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return dotGit
	}
	data, err := os.ReadFile(dotGit)
	if err != nil || !strings.HasPrefix(string(data), "gitdir: ") {
		return ""
	}
	dir := strings.TrimSpace(strings.TrimPrefix(string(data), "gitdir: "))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	return dir
}

func mtime(path string) float64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return float64(info.ModTime().UnixNano()) / 1e9
}

// lastActivity is when a checkout was last worked or built in, as far as can be told
// without reading it all: its holder's last move on the board, git's own files, and
// the build folders at its top. checkout is false for a folder that is not one.
func (e *Env) lastActivity(path string, snap Snapshot) (last float64, checkout bool) {
	admin := adminDir(path)
	if admin == "" {
		return 0, false
	}
	seen := []string{filepath.Join(admin, "index"), filepath.Join(admin, "HEAD"), filepath.Join(admin, "logs", "HEAD")}
	for _, name := range e.Disk.Reclaim.BuildOutput {
		top := filepath.Join(path, name)
		seen = append(seen, top)
		entries, _ := os.ReadDir(top)
		for _, entry := range entries {
			seen = append(seen, filepath.Join(top, entry.Name()))
		}
	}
	for _, file := range seen {
		if at := mtime(file); at > last {
			last = at
		}
	}
	key := pyBase(path)
	for _, w := range snap.Worktrees {
		if w.Key == key && w.Holder != "" && snap.Now-w.Idle > last {
			last = snap.Now - w.Idle
		}
	}
	return last, true
}

// processDirs is the working directory of every process, to leave alone a folder
// something is running in.
func (e *Env) processDirs() []string {
	out, _ := e.Run(30*time.Second, "lsof", "-d", "cwd", "-Fn")
	var dirs []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "n/") {
			dirs = append(dirs, line[1:])
		}
	}
	return dirs
}

func inside(dirs []string, path string) bool {
	for _, dir := range dirs {
		if dir == path || strings.HasPrefix(dir, path+"/") {
			return true
		}
	}
	return false
}

// git runs git in dir and returns what it printed; "" when it failed.
func git(dir string, stdin string, args ...string) string {
	cmd := exec.Command("git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, _ := cmd.Output()
	return string(out)
}

// buildOutput lists the build folders in a checkout that are safe to delete: named as
// build output and ignored by git. A folder that holds a tracked file is not reported
// as ignored by check-ignore, whatever the ignore rules say, so it is never among them.
func (e *Env) buildOutput(path string) []string {
	names := map[string]bool{}
	for _, name := range e.Disk.Reclaim.BuildOutput {
		names[name] = true
	}
	var found []string
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" {
			return filepath.SkipDir
		}
		if names[d.Name()] && p != path {
			found = append(found, p)
			return filepath.SkipDir
		}
		return nil
	})
	if len(found) == 0 {
		return nil
	}
	ignored := map[string]bool{}
	for _, line := range strings.Split(git(path, strings.Join(found, "\n")+"\n", "check-ignore", "--stdin"), "\n") {
		if line != "" {
			ignored[line] = true
		}
	}
	var safe []string
	for _, dir := range found {
		if ignored[dir] {
			safe = append(safe, dir)
		}
	}
	return safe
}

// ReclaimSweep is the service's step: one pass over everything in Reclaim. Each thing
// removed is logged and printed.
func (e *Env) ReclaimSweep(out io.Writer) error {
	if e.Disk.Reclaim.Seconds <= 0 || e.cleaning() != 0 {
		return nil // off, or the full clean-up is at work: stay out of its way
	}
	snap, err := e.Snapshot()
	if err != nil {
		return err
	}
	st := e.loadReclaim()
	steps := []func(io.Writer, Snapshot, *reclaimState) error{e.reclaimBuildOutput, e.reclaimBuildCache,
		e.reclaimSubagents, e.reclaimRunFiles, e.reclaimCaches, e.reclaimLeases}
	for _, step := range steps {
		if err := step(out, snap, st); err != nil {
			return err
		}
	}
	return writeFile(e.reclaimPath(), encode(st, true))
}

// reclaimBuildOutput deletes the build output of checkouts idle past the tier's days,
// longest idle first.
func (e *Env) reclaimBuildOutput(out io.Writer, snap Snapshot, st *reclaimState) error {
	days, ok := e.reclaimIdleDays(snap.Disk.FreeBytes)
	if !ok || len(e.Disk.Reclaim.BuildOutput) == 0 {
		return nil
	}
	type candidate struct {
		path string
		last float64
	}
	var due []candidate
	for _, path := range e.worktreeDirs() {
		last, checkout := e.lastActivity(path, snap)
		if !checkout || snap.Now-last < days*day || snap.claimed(path) != "" {
			continue
		}
		if at, done := st.Trimmed[path]; done && at >= last {
			continue // nothing has been built in it since its output was last removed
		}
		due = append(due, candidate{path, last})
	}
	for path := range st.Trimmed {
		if _, err := os.Stat(path); err != nil {
			delete(st.Trimmed, path)
		}
	}
	if len(due) == 0 {
		return nil
	}
	sort.Slice(due, func(i, j int) bool { return due[i].last < due[j].last })
	if len(due) > trimPerSweep {
		due = due[:trimPerSweep]
	}
	running := e.processDirs()
	for _, c := range due {
		if inside(running, c.path) {
			continue
		}
		folders := e.buildOutput(c.path)
		for _, dir := range folders {
			if err := os.RemoveAll(dir); err != nil {
				return fmt.Errorf("removing %s: %w", dir, err)
			}
		}
		// Deleting them changed the folders lastActivity reads: remember from now.
		st.Trimmed[c.path] = e.Now()
		if len(folders) == 0 {
			continue
		}
		idle := int((snap.Now - c.last) / day)
		free, _ := e.DiskSpace(e.Home)
		if err := e.logEvent("reclaim-build-output", F("worktree", pyBase(c.path)), F("folders", len(folders)),
			F("idle_days", idle), F("free_gb", round1(float64(free)/gigabyte))); err != nil {
			return err
		}
		fmt.Fprintf(out, "RECLAIM removed the build output of %s (idle %d days, %d folders)\n", pyBase(c.path), idle, len(folders))
	}
	return nil
}

// reclaimBuildCache deletes build-cache entries not used for the tier's days.
func (e *Env) reclaimBuildCache(out io.Writer, snap Snapshot, _ *reclaimState) error {
	days, ok := e.reclaimIdleDays(snap.Disk.FreeBytes)
	dir := e.expandHome(e.Disk.Reclaim.BuildCache)
	if !ok || dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // no cache here
	}
	removed, bytes := 0, int64(0)
	for _, entry := range entries {
		info, err := entry.Info()
		// Gradle's own lock and bookkeeping are not entries.
		if err != nil || !info.Mode().IsRegular() || strings.HasSuffix(entry.Name(), ".lock") || strings.HasSuffix(entry.Name(), ".properties") {
			continue
		}
		if snap.Now-float64(info.ModTime().Unix()) < days*day {
			continue
		}
		if os.Remove(filepath.Join(dir, entry.Name())) == nil {
			removed, bytes = removed+1, bytes+info.Size()
		}
	}
	if removed == 0 {
		return nil
	}
	if err := e.logEvent("reclaim-build-cache", F("entries", removed), F("idle_days", days),
		F("freed_gb", round1(float64(bytes)/gigabyte))); err != nil {
		return err
	}
	fmt.Fprintf(out, "RECLAIM removed %d build-cache entries unused for %g days (%.1f GB)\n", removed, days, float64(bytes)/gigabyte)
	return nil
}

// reclaimSubagents removes the worktrees of subagents that have finished: nobody holds
// one, nothing has touched it for the idle period, and all its work is in the base
// branch. One with work of its own is left, and looked at again only once it changes.
func (e *Env) reclaimSubagents(out io.Writer, snap Snapshot, st *reclaimState) error {
	pattern := e.Disk.Reclaim.Subagents
	if pattern == "" {
		return nil
	}
	var due []string
	for _, path := range e.worktreeDirs() {
		if ok, _ := filepath.Match(pattern, pyBase(path)); !ok {
			continue
		}
		last, checkout := e.lastActivity(path, snap)
		// Under wtstatus's own idea of "in use" it would only be examined and kept.
		if !checkout || snap.Now-last < wtstatus.DefaultThresholds.Active.Seconds()+60 || snap.claimed(path) != "" {
			continue
		}
		if at, kept := st.Kept[path]; kept && at >= last {
			continue
		}
		due = append(due, path)
	}
	for path := range st.Kept {
		if _, err := os.Stat(path); err != nil {
			delete(st.Kept, path)
		}
	}
	if len(due) == 0 {
		return nil
	}
	if len(due) > subagentPerSweep {
		due = due[:subagentPerSweep]
	}
	remove := e.finisher()
	for _, path := range due {
		common := strings.TrimSpace(git(path, "", "rev-parse", "--path-format=absolute", "--git-common-dir"))
		if common == "" {
			st.Kept[path] = e.Now()
			continue
		}
		switch outcome, why := remove(filepath.Dir(common), path); outcome {
		case mergedRemoved:
			if err := e.logEvent("cleanup-subagent", F("worktree", pyBase(path))); err != nil {
				return err
			}
			fmt.Fprintf(out, "CLEANUP removed the finished subagent worktree %s\n", pyBase(path))
		case mergedPartial:
			fmt.Fprintf(out, "CLEANUP could not finish removing %s: %s\n", pyBase(path), why)
		default:
			st.Kept[path] = e.Now() // in use, or it holds work of its own
		}
	}
	return nil
}

// reclaimLeases forgets the leases of worktrees whose folder is gone. A lease is otherwise
// taken off the record only by `release`, so every worktree that was removed, by this
// service or by hand, would stay on the board for good. A lapsed lease is kept while its
// folder stands, because it is the record of when the worktree was last used. One that
// is held or has a line is left: its session may be about to create the folder.
func (e *Env) reclaimLeases(out io.Writer, _ Snapshot, _ *reclaimState) (err error) {
	defer catch(&err)
	return e.locked(func() error {
		b := e.newBoard()
		var gone []string
		for key, lease := range b.leases {
			dir := str(lease, "dir")
			if dir == "" || key == BuildSlot || key == LaneSlot || isDevice(key) || b.held(key) != nil || len(b.queue(key)) > 0 {
				continue
			}
			if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
				gone = append(gone, key)
			}
		}
		if len(gone) == 0 {
			return nil
		}
		sort.Strings(gone)
		for _, key := range gone {
			delete(b.leases, key)
			b.log("lease-forgotten", F("worktree", key), F("why", "its folder is gone"))
		}
		fmt.Fprintf(out, "CLEANUP forgot %d lease(s) whose folder is gone: %s\n", len(gone), strings.Join(gone, ", "))
		b.save()
		return nil
	})
}

// reclaimRunFiles looks after the large files copied into the device run directory:
// one older than RunFileDays goes, unless its device is in use, and identical copies
// are made to share their storage.
func (e *Env) reclaimRunFiles(out io.Writer, snap Snapshot, st *reclaimState) error {
	pattern := e.Disk.Reclaim.RunFiles
	if pattern == "" || e.Devices.RunDirectory == "" {
		return nil
	}
	held := map[string]bool{}
	for _, emu := range snap.Emulators {
		held[emu.Key] = emu.Held
	}
	type file struct {
		path string
		info fs.FileInfo
	}
	var kept []file
	removed, bytes, seen := 0, int64(0), map[string]bool{}
	for _, root := range e.Workspaces.Roots {
		parents, _ := filepath.Glob(strings.TrimRight(e.expandHome(root), "/"))
		for _, parent := range parents {
			run := filepath.Join(parent, e.Devices.RunDirectory)
			_ = filepath.WalkDir(run, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				if ok, _ := filepath.Match(pattern, d.Name()); !ok {
					return nil
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				rel, _ := filepath.Rel(run, p)
				device := strings.Split(rel, string(filepath.Separator))[0]
				old := e.Disk.Reclaim.RunFileDays > 0 && snap.Now-float64(info.ModTime().Unix()) >= e.Disk.Reclaim.RunFileDays*day
				if old && !held[device] && os.Remove(p) == nil {
					removed, bytes = removed+1, bytes+info.Size()
					return nil
				}
				seen[p] = true
				kept = append(kept, file{p, info})
				return nil
			})
		}
	}
	for path := range st.Files {
		if !seen[path] {
			delete(st.Files, path)
		}
	}
	if removed > 0 {
		if err := e.logEvent("reclaim-run-files", F("files", removed), F("freed_gb", round1(float64(bytes)/gigabyte))); err != nil {
			return err
		}
		fmt.Fprintf(out, "RECLAIM removed %d run files older than %g days (%.1f GB)\n", removed, e.Disk.Reclaim.RunFileDays, float64(bytes)/gigabyte)
	}

	// Identical copies: the first seen of each content is the original, and every
	// other is replaced by a copy-on-write clone of it, which takes no room of its own.
	bySize := map[int64]int{}
	for _, f := range kept {
		bySize[f.info.Size()]++
	}
	original := map[string]string{}
	shared, saved := 0, int64(0)
	for _, f := range kept {
		if bySize[f.info.Size()] < 2 {
			continue // nothing else is this size, so nothing else has this content
		}
		at := float64(f.info.ModTime().UnixNano()) / 1e9
		known, ok := st.Files[f.path]
		if !ok || known.Size != f.info.Size() || known.Mtime != at {
			sum, err := fileSum(f.path)
			if err != nil {
				continue
			}
			known = runFile{Size: f.info.Size(), Mtime: at, Sum: sum}
		}
		first, dup := original[known.Sum]
		if !dup {
			original[known.Sum] = f.path
		} else if !known.Shared {
			if e.cloneOver(first, f.path) {
				known.Shared = true
				known.Mtime = mtime(f.path)
				shared, saved = shared+1, saved+f.info.Size()
			}
		}
		st.Files[f.path] = known
	}
	if shared > 0 {
		if err := e.logEvent("reclaim-run-files-shared", F("files", shared), F("freed_gb", round1(float64(saved)/gigabyte))); err != nil {
			return err
		}
		fmt.Fprintf(out, "RECLAIM made %d identical run files share their storage (%.1f GB)\n", shared, float64(saved)/gigabyte)
	}
	return nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// cloneOver replaces dst with a copy-on-write clone of src, keeping dst's times. On a
// file system that cannot clone, cp fails and dst is left as it was.
func (e *Env) cloneOver(src, dst string) bool {
	info, err := os.Stat(dst)
	if err != nil {
		return false
	}
	tmp := dst + ".atc-clone"
	defer os.Remove(tmp)
	if _, err := e.Check(time.Minute, "cp", "-c", src, tmp); err != nil {
		return false
	}
	if clone, err := os.Stat(tmp); err != nil || clone.Size() != info.Size() {
		return false
	}
	if os.Chtimes(tmp, info.ModTime(), info.ModTime()) != nil {
		return false
	}
	return os.Rename(tmp, dst) == nil
}

var wrapperVersion = regexp.MustCompile(`(?m)^distributionUrl=.*gradle-([0-9.]+)-`)

// wrapperVersions is every Gradle version a checkout under the roots, or the clone one
// belongs to, asks its wrapper for.
func (e *Env) wrapperVersions() map[string]bool {
	versions, clones := map[string]bool{}, map[string]bool{}
	read := func(dir string) {
		data, err := os.ReadFile(filepath.Join(dir, "gradle", "wrapper", "gradle-wrapper.properties"))
		if err != nil {
			return
		}
		if m := wrapperVersion.FindSubmatch(data); m != nil {
			versions[string(m[1])] = true
		}
	}
	for _, dir := range e.worktreeDirs() {
		read(dir)
		// <clone>/.git/worktrees/<name>: the clone is three levels up.
		if admin := adminDir(dir); filepath.Base(filepath.Dir(admin)) == "worktrees" {
			clones[filepath.Dir(filepath.Dir(filepath.Dir(admin)))] = true
		}
	}
	for clone := range clones {
		read(clone)
	}
	return versions
}

// usedSince reports whether anything under root has changed since cutoff. It stops at
// the first such file, so a folder in use is cheap to check.
func usedSince(root string, cutoff float64) bool {
	used := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && mtime(p) >= cutoff {
			used = true
			return filepath.SkipAll
		}
		return nil
	})
	return used
}

var digits = regexp.MustCompile(`\d+`)

// versionKey makes names sort by the numbers in them (2026.2.2 before 2026.10.1).
func versionKey(name string) string {
	return digits.ReplaceAllStringFunc(name, func(n string) string {
		value, _ := strconv.Atoi(n)
		return fmt.Sprintf("%08d", value)
	})
}

// reclaimCaches removes the caches of tool versions that are no longer used.
func (e *Env) reclaimCaches(out io.Writer, snap Snapshot, st *reclaimState) error {
	r := e.Disk.Reclaim
	if len(r.Caches) == 0 || r.CacheSeconds <= 0 || snap.Now-st.Caches < r.CacheSeconds {
		return nil
	}
	st.Caches = snap.Now
	var wrappers map[string]bool
	for _, rule := range r.Caches {
		folders, _ := filepath.Glob(e.expandHome(rule.Glob))
		sort.Slice(folders, func(i, j int) bool { return versionKey(folders[i]) < versionKey(folders[j]) })
		if rule.KeepNewest > 0 {
			if len(folders) <= rule.KeepNewest {
				continue
			}
			folders = folders[:len(folders)-rule.KeepNewest]
		}
		cutoff := snap.Now - rule.IdleDays*day
		for _, folder := range folders {
			name := filepath.Base(folder)
			if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
				continue
			}
			if rule.GradleWrapper {
				if wrappers == nil {
					wrappers = e.wrapperVersions()
				}
				if wrappers[name] {
					continue
				}
			}
			if rule.Activity != "" && usedSince(e.expandHome(strings.ReplaceAll(rule.Activity, "{name}", name)), cutoff) {
				continue
			}
			if usedSince(folder, cutoff) {
				continue
			}
			if err := os.RemoveAll(folder); err != nil {
				return fmt.Errorf("removing %s: %w", folder, err)
			}
			if err := e.logEvent("reclaim-cache", F("rule", rule.Name), F("folder", folder)); err != nil {
				return err
			}
			fmt.Fprintf(out, "RECLAIM removed %s (%s, unused for %g days)\n", folder, rule.Name, rule.IdleDays)
		}
	}
	return nil
}
