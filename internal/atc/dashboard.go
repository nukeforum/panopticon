package atc

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The dashboard: a read-only web page over the board, served on 127.0.0.1. It never
// writes ATC's state and never logs an ATC event: it works on a quiet copy of the Env
// (see Env.Quiet), takes no lock and never saves a board.
//
// The snapshot is computed on demand and cached: at most one recompute every
// dashCacheSeconds however many clients poll. `ps` and `adb devices` are the cost.
//
// One goroutine records a line every dashSampleSeconds in the dashboard's own history
// file, whether or not a browser is open: nothing in ATC logs a lease lapsing or a build
// ending, so idle time can only be measured by watching. A second measures each
// emulator's host memory every dashMemorySeconds (one `top` run per emulator, so never
// per request) and the next sample carries it.

//go:embed dashboard/index.html
var dashboardPage []byte

// The logo: the browser tab's icon, and the mark beside the page's heading.
//
//go:embed dashboard/favicon.svg
var dashboardLogo []byte

const (
	dashHost           = "127.0.0.1"
	dashPortsTried     = 50
	dashCacheSeconds   = 5
	dashEventCount     = 100
	dashTuneWindow     = 2 * 60 * 60
	dashSampleSeconds  = 30
	dashHistorySeconds = 24 * 60 * 60
	dashGapSeconds     = 180 // observations further apart than this are not joined into one stretch
	dashMaxBuckets     = 48
	dashMemorySeconds  = 120
	dashRestartCount   = 20
	dashTrimEvery      = 120 // samples between trims of the history file: about hourly

	psProbe    = "ps (running builds)"
	adbProbe   = "adb devices"
	tunerProbe = "ps (tuner)"
)

var dashBucketChoices = []int{300, 600, 900, 1800, 3600}

// The tuner is the original's tune.py, or this program's `atc serve`.
var (
	tunePyRE   = regexp.MustCompile(`tune.py`) // the pattern the original gave pgrep, dot and all
	atcServeRE = regexp.MustCompile(`atc serve\b`)
)

// probed is the last good answer of a probe.
type probed struct {
	value any
	when  float64
}

type dashboard struct {
	e       *Env // a quiet copy: working out a queue logs nothing
	say     func(line string)
	history *sampleHistory
	memory  memoryProbe
	loops   sync.WaitGroup // the sampler and the memory probe

	mu       sync.Mutex // concurrent polls wait for the one recompute, they do not start their own
	last     map[string]probed
	fresh    map[string]bool // probe -> whether its latest run answered itself
	snapshot Dict
	body     []byte
	checked  float64
	good     bool
}

func (e *Env) newDashboard(say func(line string)) *dashboard {
	quiet := *e
	quiet.Quiet = true
	d := &dashboard{e: &quiet, say: say, last: map[string]probed{}, fresh: map[string]bool{}, body: []byte("{}")}
	d.history = &sampleHistory{path: quiet.samplesPath(), now: quiet.Now}
	if err := d.history.load(); err != nil {
		say("sample history: " + err.Error())
	}
	return d
}

// probe runs an expensive question, keeping the last good answer when it fails under
// load. known is false when there is no answer at all.
func (d *dashboard) probe(name string, ask func() (any, error), warnings *[]string) (value any, known bool) {
	value, err := ask()
	if err == nil {
		d.last[name], d.fresh[name] = probed{value, d.e.Now()}, true
		return value, true
	}
	d.fresh[name] = false
	if earlier, ok := d.last[name]; ok {
		*warnings = append(*warnings, fmt.Sprintf("%s failed (%v); showing the result from %ds ago", name, err, int(d.e.Now()-earlier.when)))
		return earlier.value, true
	}
	*warnings = append(*warnings, fmt.Sprintf("%s failed (%v); no earlier result to show", name, err))
	return nil, false
}

// attempt runs one part of the snapshot that the rest can do without: a bad line in a
// log must not take the board down.
func (d *dashboard) attempt(what string, warnings *[]string, part func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			d.say(fmt.Sprintf("%s failed: %v", what, panicError(r)))
			*warnings = append(*warnings, fmt.Sprintf("%s failed (%v)", what, panicError(r)))
			ok = false
		}
	}()
	part()
	return true
}

func panicError(r any) error {
	if f, ok := r.(failure); ok {
		return f.err
	}
	if err, ok := r.(error); ok {
		return err
	}
	return fmt.Errorf("%v", r)
}

// tunerPIDs are the processes running the build-limit tuner.
func (e *Env) tunerPIDs() ([]string, error) {
	listing, err := e.Run(4*time.Second, "ps", "-axo", "pid=,command=")
	if err != nil {
		return nil, err
	}
	pids := []string{}
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		command := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
		python := tunePyRE.MatchString(command) && strings.Contains(strings.ToLower(command), "python")
		if python || atcServeRE.MatchString(command) {
			pids = append(pids, fields[0])
		}
	}
	return pids, nil
}

// reading is one measurement of an emulator's host memory.
type reading struct {
	mb     int
	t      float64
	uptime float64
	avd    string
}

// memoryProbe is this dashboard's own emulator memory measurements, taken off the request path.
type memoryProbe struct {
	mu      sync.Mutex
	latest  map[string]reading
	pending map[string]reading // a measurement not yet written to a sample
}

func (m *memoryProbe) measure(e *Env) (err error) {
	defer catch(&err)
	found, procs := map[string]reading{}, e.emulatorProcesses()
	serials := make([]string, 0, len(procs))
	for serial := range procs {
		serials = append(serials, serial)
	}
	sort.Strings(serials)
	for _, serial := range serials {
		proc := procs[serial]
		found[serial] = reading{mb: int(e.footprintMB(proc.pid)), t: e.Now(), uptime: proc.uptime, avd: proc.avd}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latest, m.pending = found, found
	return nil
}

func (m *memoryProbe) take() map[string]reading {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pending
	m.pending = nil
	return pending
}

func (m *memoryProbe) current() map[string]reading {
	m.mu.Lock()
	defer m.mu.Unlock()
	latest := make(map[string]reading, len(m.latest))
	for serial, r := range m.latest {
		latest[serial] = r
	}
	return latest
}

// state is the JSON the page polls.
func (d *dashboard) state() []byte {
	body, _ := d.refresh()
	return body
}

// refresh returns the JSON body, and the snapshot if it was rebuilt without error
// within the cache window, else nil.
func (d *dashboard) refresh() ([]byte, Dict) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.e.Now()-d.checked >= dashCacheSeconds {
		snapshot, body, err := d.build()
		if err == nil {
			d.snapshot, d.body, d.good = snapshot, body, true
		} else {
			d.say("snapshot failed: " + err.Error())
			// Keep serving the last good board; its old generated_at makes the page show it as stale.
			stale := Dict{"generated_at": nil}
			if d.snapshot != nil {
				stale = make(Dict, len(d.snapshot)+1)
				for key, value := range d.snapshot {
					stale[key] = value
				}
			}
			stale["error"] = err.Error()
			d.body, _ = encodeBody(stale)
			d.good = false
		}
		d.checked = d.e.Now()
	}
	if !d.good {
		return d.body, nil
	}
	return d.body, d.snapshot
}

func (d *dashboard) build() (snapshot Dict, body []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = panicError(r)
		}
	}()
	snapshot = d.compute()
	body, err = encodeBody(snapshot)
	return snapshot, body, err
}

func encodeBody(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("{}"), err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// sampleOf is one history line from a fresh snapshot; a part whose probe did not answer
// is left out, not guessed.
func sampleOf(snapshot Dict) []field {
	sample := []field{F("t", round1(snapshot["generated_at"].(float64)))}
	header, probes := snapshot["header"].(Dict), snapshot["probes"].(Dict)
	if probes["builds"] == true && header["builds_running"] != nil {
		sample = append(sample, F("limit", header["build_limit"]), F("builds", header["builds_running"]),
			F("free", header["free_slots"]), F("queued", header["build_queue"]),
			F("lane", header["lane_running"]), F("lane_free", header["lane_free"]), F("lane_q", header["lane_queue"]))
	}
	if probes["adb"] == true {
		states := []field{}
		for _, view := range snapshot["emulators"].([]Dict) {
			if view["attached"] == true {
				states = append(states, F(view["key"].(string), view["state"]))
			}
		}
		sample = append(sample, F("emu", states))
	}
	return sample
}

// sampleOnce appends one sample if there is a snapshot newer than last, reusing the
// cached snapshot so the probes are not run twice. It returns the time of the snapshot
// last recorded.
func (d *dashboard) sampleOnce(last float64) (float64, error) {
	_, snapshot := d.refresh()
	if snapshot == nil {
		return last, nil
	}
	generated := snapshot["generated_at"].(float64)
	if generated <= last {
		return last, nil
	}
	sample := sampleOf(snapshot)
	if memory := d.memory.take(); len(memory) > 0 {
		serials := make([]string, 0, len(memory))
		for serial := range memory {
			serials = append(serials, serial)
		}
		sort.Strings(serials)
		sizes := []field{}
		for _, serial := range serials {
			sizes = append(sizes, F(serial, memory[serial].mb))
		}
		sample = append(sample, F("mem", sizes))
	}
	return generated, d.history.add(sample)
}

// every runs step, then waits, until done is closed. A step that fails is reported and
// tried again next time.
func (d *dashboard) every(seconds float64, what string, done <-chan struct{}, step func() error) {
	defer d.loops.Done()
	for {
		if err := guarded(step); err != nil {
			d.say(what + " failed: " + err.Error())
		}
		d.e.Sleep(seconds)
		select {
		case <-done:
			return
		default:
		}
	}
}

// serve answers requests on listener, with the sampler and the memory probe running
// beside it until done is closed (never, outside tests).
func (d *dashboard) serve(listener net.Listener, done <-chan struct{}) error {
	d.loops.Add(2)
	// A failed pass keeps the last readings; their age shows.
	go d.every(dashMemorySeconds, "memory probe", done, func() error { return d.memory.measure(d.e) })
	last := 0.0
	go d.every(dashSampleSeconds, "sampler", done, func() (err error) {
		last, err = d.sampleOnce(last)
		return err
	})
	return (&http.Server{Handler: d}).Serve(listener)
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, contentType string, body []byte) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		if status != http.StatusOK { // a poll every few seconds would bury the log
			client, _, _ := net.SplitHostPort(r.RemoteAddr)
			d.say(fmt.Sprintf("%s %q -> %d", client, r.Method+" "+r.RequestURI+" "+r.Proto, status))
		}
	}
	if r.Method != http.MethodGet {
		reply(http.StatusNotImplemented, "text/plain", []byte("unsupported method"))
		return
	}
	host := r.Host
	if at := strings.LastIndexByte(host, ':'); at >= 0 {
		host = host[:at]
	}
	if host != dashHost && host != "localhost" { // a page on another origin rebinding DNS to us
		reply(http.StatusForbidden, "text/plain", []byte("forbidden"))
		return
	}
	switch path, _, _ := strings.Cut(r.RequestURI, "?"); path {
	case "/api/state":
		reply(http.StatusOK, "application/json", d.state())
	case "/", "/index.html":
		reply(http.StatusOK, "text/html; charset=utf-8", dashboardPage)
	case "/favicon.svg":
		reply(http.StatusOK, "image/svg+xml", dashboardLogo)
	default:
		reply(http.StatusNotFound, "text/plain", []byte("not found"))
	}
}

func portInUse(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", dashHost, port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// listenDashboard takes the first free port of the dashPortsTried from first. An
// address is not reused: a second dashboard must move on, not share a port with the first.
func listenDashboard(first int) (net.Listener, int, error) {
	config := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var failed error
		if err := c.Control(func(fd uintptr) {
			failed = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return failed
	}}
	for port := first; port < first+dashPortsTried; port++ {
		if portInUse(port) {
			continue
		}
		listener, err := config.Listen(context.Background(), "tcp4", fmt.Sprintf("%s:%d", dashHost, port))
		if err != nil {
			continue
		}
		return listener, port, nil
	}
	return nil, 0, errors.New("no free port")
}

// ServeDashboard serves the dashboard on 127.0.0.1 until the process is stopped. Port 0
// is the configured one; when a port is taken, the ones after it are tried.
func (e *Env) ServeDashboard(out io.Writer, port int) error {
	if port == 0 {
		port = e.Dashboard.Port
	}
	var mu sync.Mutex
	say := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(out, e.stamp("2006-01-02 15:04:05"), line)
	}
	listener, port, err := listenDashboard(port)
	if err != nil {
		return err
	}
	d := e.newDashboard(say)
	say(fmt.Sprintf("listening on http://%s:%d/ pid %d", dashHost, port, os.Getpid()))
	if err := writeFile(e.dashboardPath(), encode(dashboardRecord{PID: os.Getpid(), Port: port}, true)); err != nil {
		say("cannot record where the dashboard is: " + err.Error()) // it still serves; only StartDashboard cannot find it
	}
	return d.serve(listener, nil)
}

// dashboardRecord is where the running dashboard is, for whoever wants to open it.
type dashboardRecord struct {
	PID  int `json:"pid"`
	Port int `json:"port"`
}

func (e *Env) dashboardPath() string { return e.path("dashboard.json") }

// DashboardURL is the running dashboard's address, or "" when none is running: the one
// on record must still be alive and still be listening.
func (e *Env) DashboardURL() string {
	var record dashboardRecord
	if !readJSON(e.dashboardPath(), &record) || record.PID <= 0 || record.Port <= 0 {
		return ""
	}
	if !e.Alive(record.PID) || !portInUse(record.Port) {
		return ""
	}
	return fmt.Sprintf("http://%s:%d/", dashHost, record.Port)
}

// StartDashboard makes sure a dashboard is running: it starts one, detached from this
// process and logging to dashboard.out, unless one already is. started says which. The
// new one takes a moment to listen; DashboardURL answers once it does.
func (e *Env) StartDashboard() (started bool, err error) {
	if e.DashboardURL() != "" {
		return false, nil
	}
	binary, err := os.Executable()
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(e.Dir, 0o755); err != nil {
		return false, err
	}
	return true, e.Start([]string{binary, "atc", "dashboard"}, e.path("dashboard.out"))
}
