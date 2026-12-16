package atc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The files ATC keeps: leases, queues, emulator health, the build limit and the event
// log. Records are kept as loose JSON objects, not structs: whether a field is present
// carries meaning (an entry with "offered" holds a reservation), and the Python
// implementation reads and writes the same files.

// Dict is one JSON object: a lease, a queue entry, an emulator's health.
type Dict = map[string]any

func has(d Dict, key string) bool {
	_, ok := d[key]
	return ok
}

// num reads a number, 0 when the field is missing or is not one.
func num(d Dict, key string) float64 {
	switch v := d[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

// numOr reads a number, or fallback when the field is missing.
func numOr(d Dict, key string, fallback float64) float64 {
	if !has(d, key) {
		return fallback
	}
	return num(d, key)
}

func str(d Dict, key string) string {
	s, _ := d[key].(string)
	return s
}

// truthy is Python's truth test for the values these files hold.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case int:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func readJSON(path string, into any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, into) == nil
}

// objectKeys lists a JSON object's keys in file order.
func objectKeys(data []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return keys
		}
		keys = append(keys, key)
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

func encode(v any, indent bool) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", " ")
	}
	_ = enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// writeFile replaces path in one step, so a reader never sees half a file.
func writeFile(path string, data []byte) error {
	// On a machine where ATC has never run, the state folder is not there yet.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// session is one live Claude Code session.
type session struct {
	name string
	pid  int
}

// liveSessions maps session id to the sessions whose process is still alive.
func (e *Env) liveSessions() map[string]session {
	live := map[string]session{}
	paths, _ := filepath.Glob(filepath.Join(e.sessionsDir(), "*.json"))
	for _, path := range paths {
		var record Dict
		if !readJSON(path, &record) {
			continue
		}
		pid, ok := pyInt(record["pid"])
		id := str(record, "sessionId")
		if !ok || id == "" || !e.Alive(pid) {
			continue
		}
		name := "?"
		if has(record, "name") {
			name = str(record, "name")
		}
		live[id] = session{name, pid}
	}
	return live
}

// pyInt is Python's int() for a JSON number or numeric string.
func pyInt(v any) (int, bool) {
	switch v := v.(type) {
	case float64:
		return int(v), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	}
	return 0, false
}

func (e *Env) loadLeases() map[string]Dict {
	leases := map[string]Dict{}
	if !readJSON(e.leasesPath(), &leases) || leases == nil {
		return map[string]Dict{}
	}
	return leases
}

func (e *Env) saveLeases(leases map[string]Dict) error {
	return writeFile(e.leasesPath(), encode(leases, true))
}

func (e *Env) loadHealth() map[string]Dict {
	health := map[string]Dict{}
	if !readJSON(e.healthPath(), &health) || health == nil {
		return map[string]Dict{}
	}
	return health
}

func (e *Env) saveHealth(health map[string]Dict) error {
	return writeFile(e.healthPath(), encode(health, true))
}

// buildLimit is the limit now in force.
func (e *Env) buildLimit() int {
	var config Dict
	if readJSON(e.limitPath(), &config) {
		if limit, ok := pyInt(config["build_limit"]); ok {
			return limit
		}
	}
	return e.Builds.Limit
}

func (e *Env) setBuildLimit(limit int) error {
	if limit < 1 {
		return fmt.Errorf("the build limit cannot be under 1 (%d)", limit)
	}
	return writeFile(e.limitPath(), encode(Dict{"build_limit": limit}, false))
}

// queues maps a resource to its line, remembering the order keys were first seen:
// working a line can change what the next one does.
type queues struct {
	keys  []string
	lines map[string][]Dict
}

func (q *queues) get(key string) []Dict { return q.lines[key] }

func (q *queues) set(key string, line []Dict) {
	if _, seen := q.lines[key]; !seen {
		q.keys = append(q.keys, key)
	}
	q.lines[key] = line
}

func (q *queues) order() []string { return append([]string(nil), q.keys...) }

func (e *Env) loadQueues() *queues {
	q := &queues{lines: map[string][]Dict{}}
	data, err := os.ReadFile(e.queuesPath())
	if err != nil {
		return q
	}
	lines := map[string][]Dict{}
	if json.Unmarshal(data, &lines) != nil {
		return q
	}
	for _, key := range objectKeys(data) {
		if _, seen := q.lines[key]; !seen {
			q.set(key, lines[key])
		}
	}
	return q
}

func (e *Env) saveQueues(q *queues) error {
	kept := map[string][]Dict{}
	for key, line := range q.lines {
		if len(line) > 0 {
			kept[key] = line
		}
	}
	return writeFile(e.queuesPath(), encode(kept, true))
}

// lane is the module-build lane: worktree directory -> when its build was let through,
// in the order they were.
type lane struct {
	dirs []string
	at   map[string]float64
}

func (l *lane) has(dir string) bool {
	_, ok := l.at[dir]
	return ok
}

func (l *lane) set(dir string, t float64) {
	if !l.has(dir) {
		l.dirs = append(l.dirs, dir)
	}
	l.at[dir] = t
}

func (l *lane) remove(dir string) {
	if !l.has(dir) {
		return
	}
	delete(l.at, dir)
	for i, d := range l.dirs {
		if d == dir {
			l.dirs = append(l.dirs[:i:i], l.dirs[i+1:]...)
			break
		}
	}
}

func (e *Env) loadLane() *lane {
	l := &lane{at: map[string]float64{}}
	data, err := os.ReadFile(e.lanePath())
	if err != nil {
		return l
	}
	at := map[string]float64{}
	if json.Unmarshal(data, &at) != nil {
		return l
	}
	for _, dir := range objectKeys(data) {
		l.set(dir, at[dir])
	}
	return l
}

func (e *Env) saveLane(l *lane) error {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, dir := range l.dirs {
		if i > 0 {
			buf.WriteString(", ")
		}
		buf.Write(encode(dir, false))
		buf.WriteString(": ")
		buf.Write(encode(l.at[dir], false))
	}
	buf.WriteByte('}')
	return writeFile(e.lanePath(), buf.Bytes())
}

func (e *Env) loadGrants() []Dict {
	var grants []Dict
	readJSON(e.grantsPath(), &grants)
	return grants
}

func (e *Env) saveGrants(grants []Dict) error {
	if grants == nil {
		grants = []Dict{}
	}
	return writeFile(e.grantsPath(), encode(grants, false))
}

// field is one name and value of an event, in the order it is logged.
type field struct {
	name  string
	value any
}

// F builds a field.
func F(name string, value any) field { return field{name, value} }

// logEvent appends one line to the event log. The spacing is the original's, which the
// tools that follow the log match on.
func (e *Env) logEvent(event string, fields ...field) error {
	if e.Quiet {
		return nil
	}
	// An event can be the first thing ATC ever writes: a refusal made before the board
	// is opened, on a machine whose state folder does not exist yet.
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return err
	}
	record := append([]field{F("t", e.stamp("2006-01-02T15:04:05")), F("event", event)}, fields...)
	return appendLine(e.eventsPath(), pyObject(record))
}

// pyObject is a JSON object with its fields in the order given and spaced the way the
// original's json.dumps spaced them ("a": 1, "b": 2), so its log files read the same.
func pyObject(fields []field) []byte {
	var line bytes.Buffer
	line.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			line.WriteString(", ")
		}
		line.Write(encode(f.name, false))
		line.WriteString(": ")
		line.Write(encode(f.value, false))
	}
	line.WriteByte('}')
	return line.Bytes()
}

// stamp formats the present moment in local time.
func (e *Env) stamp(layout string) string {
	return localTime(e.Now()).Format(layout)
}

func localTime(seconds float64) time.Time {
	whole := math.Floor(seconds)
	return time.Unix(int64(whole), int64((seconds-whole)*1e9)).Local()
}

// clock is a time of day for a message.
func clock(seconds float64) string { return localTime(seconds).Format("15:04") }

// minutes is a whole number of minutes for a message.
func minutes(seconds float64) string {
	return strconv.Itoa(int(math.Floor(seconds/60))) + "m"
}

// tenths is a number rounded to one decimal place, written with the decimal even when
// it is whole (74.0), as the original wrote it.
type tenths float64

func (t tenths) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatFloat(float64(t), 'f', 1, 64)), nil
}

// round1 rounds to one decimal place the way the original's round(x, 1) does.
func round1(x float64) tenths {
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 1, 64), 64)
	return tenths(rounded)
}

// locked runs fn holding the state lock, which every reader-modifier of the state takes.
func (e *Env) locked(fn func() error) error {
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(e.lockPath(), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if e.lockBy.IsZero() {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
		return fn()
	}
	for syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		if time.Now().After(e.lockBy) {
			return slowError{"ATC's state was in use by other sessions for too long"}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fn()
}
