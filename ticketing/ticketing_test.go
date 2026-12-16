package ticketing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider is a small working provider: Record keeps PRs as items and queues them,
// Work finishes them (or waits on a gate, or for cancellation), Act "x" dismisses.
type fakeProvider struct {
	name string

	mu       sync.Mutex
	env      Env
	opened   int
	closed   int
	openErr  error
	items    map[string]Item
	order    []string
	setting  string
	gate     chan struct{} // when set, Work waits for it (or ctx)
	workSeen chan string   // when set, Work reports the id it started
	ctxErr   error         // the last Work's context error
	openWait time.Duration // Open takes this long
	unopened int           // calls to Items while not open: the Provider contract forbids them
}

func newFake(name string) *fakeProvider {
	return &fakeProvider{name: name, items: map[string]Item{}, setting: "auto"}
}

func (f *fakeProvider) Name() string  { return f.name }
func (f *fakeProvider) Title() string { return "Fake " + f.name }

func (f *fakeProvider) Open(env Env) error {
	time.Sleep(f.openWait)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened++
	f.env = env
	return f.openErr
}

func (f *fakeProvider) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *fakeProvider) Record(prs []MergedPR) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var o Outcome
	for _, pr := range prs {
		id := fmt.Sprint(pr.Number)
		if _, ok := f.items[id]; ok {
			continue
		}
		f.items[id] = Item{ID: id, PR: pr.Number, Label: pr.Title, State: "working", Busy: true, URL: "https://tickets.example/" + id}
		f.order = append(f.order, id)
		o.Work = append(o.Work, id)
	}
	if len(prs) > 0 && strings.Contains(prs[0].Title, "boom") {
		return Outcome{}, errors.New("record failed")
	}
	o.Message = fmt.Sprintf("%d recorded", len(o.Work))
	return o, nil
}

func (f *fakeProvider) Resume() (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var o Outcome
	for _, id := range f.order {
		if f.items[id].Busy {
			o.Work = append(o.Work, id)
		}
	}
	return o, nil
}

func (f *fakeProvider) Work(ctx context.Context, id string) (Outcome, error) {
	f.mu.Lock()
	gate, seen := f.gate, f.workSeen
	f.mu.Unlock()
	if seen != nil {
		seen <- id
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			f.mu.Lock()
			f.ctxErr = ctx.Err()
			f.mu.Unlock()
			return Outcome{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	it, ok := f.items[id]
	if !ok {
		return Outcome{}, fmt.Errorf("no item %s", id)
	}
	it.Busy, it.State, it.Attention = false, "ready", true
	it.Actions = []Action{{Key: "x", Label: "dismiss"}}
	f.items[id] = it
	return Outcome{Message: id + " ready"}, nil
}

func (f *fakeProvider) Act(id, key string) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key != "x" {
		return Outcome{}, fmt.Errorf("no action %q", key)
	}
	delete(f.items, id)
	for i, o := range f.order {
		if o == id {
			f.order = append(f.order[:i], f.order[i+1:]...)
			break
		}
	}
	return Outcome{Message: "dismissed " + id}, nil
}

func (f *fakeProvider) Items() ([]Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opened == 0 || f.openErr != nil || f.closed > 0 {
		f.unopened++
	}
	out := make([]Item, 0, len(f.order))
	for _, id := range f.order {
		out = append(out, f.items[id])
	}
	return out, nil
}

func (f *fakeProvider) Settings() ([]Setting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []Setting{{Key: "mode", Label: "mode", Value: f.setting, Choices: []string{"auto", "approve"}}}, nil
}

func (f *fakeProvider) Set(key, value string) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key != "mode" {
		return Outcome{}, fmt.Errorf("no setting %q", key)
	}
	f.setting = value
	return Outcome{Options: json.RawMessage(fmt.Sprintf(`{"mode":%q}`, value))}, nil
}

func (f *fakeProvider) Command(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	in, _ := io.ReadAll(stdin)
	fmt.Fprintf(stdout, "%s:%s:%s", f.name, strings.Join(args, ","), in)
	return 3
}

// withRegistry runs a test against its own registry of factories.
func withRegistry(t *testing.T, providers ...*fakeProvider) {
	t.Helper()
	registryMu.Lock()
	saved := registry
	registry = map[string]func() Provider{}
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		registry = saved
		registryMu.Unlock()
	})
	for _, p := range providers {
		p := p
		Register(func() Provider { return p })
	}
}

func TestRegisterRefusesDuplicatesAndReservedNames(t *testing.T) {
	withRegistry(t, newFake("a"))
	for _, name := range []string{"a", Off, Exec, ""} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("registering %q should panic", name)
				}
			}()
			Register(func() Provider { return newFake(name) })
		}()
	}
}

// TestSpecChoices: Off, then the compiled-in providers sorted, then exec only when a
// program is set; the default prefers compile time, then exec, then off.
func TestSpecChoices(t *testing.T) {
	withRegistry(t)
	none := Spec{}
	if got := none.Choices(); !reflect.DeepEqual(got, []string{Off}) || none.Default() != Off || none.Active() != Off {
		t.Errorf("empty: choices %v default %q active %q", got, none.Default(), none.Active())
	}
	side := Spec{Exec: []string{"/bin/plugin"}}
	if got := side.Choices(); !reflect.DeepEqual(got, []string{Off, Exec}) || side.Default() != Exec {
		t.Errorf("exec only: choices %v default %q", got, side.Default())
	}
	withRegistry(t, newFake("zeta"), newFake("alpha"))
	if got := side.Choices(); !reflect.DeepEqual(got, []string{Off, "alpha", "zeta", Exec}) || side.Default() != "alpha" {
		t.Errorf("both: choices %v default %q", got, side.Default())
	}
	if s := (Spec{Provider: Off, Exec: []string{"x"}}); s.Active() != Off {
		t.Errorf("an explicit off should win over the default, got %q", s.Active())
	}
	if s := (Spec{Provider: "gone"}); s.Active() != "gone" {
		t.Errorf("an unknown provider is passed through for Start to refuse, got %q", s.Active())
	}
}

// TestStartCompiledIn: Start hands a compiled-in provider its options and a Self that
// re-runs panopticon's hidden command; off starts nothing; an unknown name and a failed
// Open are errors, and a failed Open closes the provider.
func TestStartCompiledIn(t *testing.T) {
	jira := newFake("jira")
	withRegistry(t, jira)
	spec := Spec{Options: map[string]json.RawMessage{"jira": json.RawMessage(`{"site":"s"}`), "other": json.RawMessage(`1`)}}
	p, err := Start("jira", spec, Env{StateDir: "/state"}, "/bin/panopticon")
	if err != nil || p != Provider(jira) {
		t.Fatalf("Start = %v, %v", p, err)
	}
	if string(jira.env.Options) != `{"site":"s"}` || jira.env.StateDir != "/state" ||
		!reflect.DeepEqual(jira.env.Self, []string{"/bin/panopticon", HiddenCommand, "jira"}) {
		t.Errorf("env = %+v", jira.env)
	}
	if p, err := Start(Off, spec, Env{}, "x"); p != nil || err != nil {
		t.Errorf("off: %v, %v", p, err)
	}
	if _, err := Start("nope", spec, Env{}, "x"); err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Errorf("unknown: %v", err)
	}
	if _, err := Start(Exec, Spec{}, Env{}, "x"); err == nil {
		t.Error("exec with no program should fail")
	}
	broken := newFake("broken")
	broken.openErr = errors.New("no site configured")
	withRegistry(t, broken)
	if _, err := Start("broken", Spec{}, Env{}, "x"); err == nil || !strings.Contains(err.Error(), "Fake broken: no site configured") {
		t.Errorf("failed open: %v", err)
	}
	if broken.closed != 1 {
		t.Errorf("a provider that fails to open should be closed, closed %d times", broken.closed)
	}
}

func TestRunCommand(t *testing.T) {
	withRegistry(t, newFake("jira"))
	var out, errb bytes.Buffer
	if code := RunCommand("jira", []string{"guard", "x"}, strings.NewReader("IN"), &out, &errb); code != 3 || out.String() != "jira:guard,x:IN" {
		t.Errorf("RunCommand = %d %q", code, out.String())
	}
	if code := RunCommand("nope", nil, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "no ticketing provider") {
		t.Errorf("unknown: %d %q", code, errb.String())
	}
}

// pipePair serves p over in-memory pipes and returns the client side.
func pipePair(t *testing.T, p Provider) (*rpcProvider, chan error) {
	t.Helper()
	toPlugin, pluginIn := io.Pipe()
	fromPlugin, pluginOut := io.Pipe()
	served := make(chan error, 1)
	go func() {
		err := Serve(p, toPlugin, pluginOut)
		pluginOut.Close()
		served <- err
	}()
	stop := func() error { return pluginIn.Close() }
	c, err := connect(fromPlugin, pluginIn, stop)
	if err != nil {
		t.Fatal(err)
	}
	return c, served
}

// TestRPCRoundTrip: every Provider method crosses the pipe and comes back the same,
// errors included; Close closes the provider and ends Serve.
func TestRPCRoundTrip(t *testing.T) {
	f := newFake("jira")
	c, served := pipePair(t, f)
	if c.Name() != "jira" || c.Title() != "Fake jira" {
		t.Errorf("hello: %q %q", c.Name(), c.Title())
	}
	env := Env{StateDir: "/s", CloneDir: "/c", Repo: "o/r", BaseBranch: "main", Debug: true,
		Options: json.RawMessage(`{"a":1}`), Self: []string{"/p", "x"}}
	if err := c.Open(env); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.env, env) {
		t.Errorf("env crossed as %+v", f.env)
	}
	o, err := c.Record([]MergedPR{{Number: 7, Title: "t", URL: "u", Base: "main"}})
	if err != nil || !reflect.DeepEqual(o.Work, []string{"7"}) || o.Message != "1 recorded" {
		t.Errorf("Record = %+v, %v", o, err)
	}
	if o, err := c.Resume(); err != nil || !reflect.DeepEqual(o.Work, []string{"7"}) {
		t.Errorf("Resume = %+v, %v", o, err)
	}
	if o, err := c.Work(context.Background(), "7"); err != nil || o.Message != "7 ready" {
		t.Errorf("Work = %+v, %v", o, err)
	}
	items, err := c.Items()
	want := []Item{{ID: "7", PR: 7, Label: "t", State: "ready", Attention: true, Actions: []Action{{Key: "x", Label: "dismiss"}},
		URL: "https://tickets.example/7"}}
	if err != nil || !reflect.DeepEqual(items, want) {
		t.Errorf("Items = %+v, %v", items, err)
	}
	if _, err := c.Act("7", "q"); err == nil || err.Error() != `no action "q"` {
		t.Errorf("an Act error should cross as-is: %v", err)
	}
	if o, err := c.Act("7", "x"); err != nil || o.Message != "dismissed 7" {
		t.Errorf("Act = %+v, %v", o, err)
	}
	if s, err := c.Settings(); err != nil || len(s) != 1 || s[0].Value != "auto" {
		t.Errorf("Settings = %+v, %v", s, err)
	}
	if o, err := c.Set("mode", "approve"); err != nil || string(o.Options) != `{"mode":"approve"}` {
		t.Errorf("Set = %+v, %v", o, err)
	}
	if _, err := c.Record(nil); err != nil {
		t.Errorf("Record(nil): %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve: %v", err)
	}
	if f.closed != 1 {
		t.Errorf("provider closed %d times, want 1", f.closed)
	}
}

// TestRPCWorkRunsConcurrentlyAndCancels: a slow Work does not hold up other calls, and
// cancelling its context cancels the plugin's.
func TestRPCWorkRunsConcurrentlyAndCancels(t *testing.T) {
	f := newFake("jira")
	f.gate, f.workSeen = make(chan struct{}), make(chan string, 1)
	c, _ := pipePair(t, f)
	_ = c.Open(Env{})
	_, _ = c.Record([]MergedPR{{Number: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.Work(ctx, "1"); done <- err }()
	<-f.workSeen
	if items, err := c.Items(); err != nil || len(items) != 1 || !items[0].Busy {
		t.Errorf("Items during Work = %+v, %v", items, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Work returned %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		got := f.ctxErr
		f.mu.Unlock()
		if got != nil || time.Now().After(deadline) {
			if !errors.Is(got, context.Canceled) {
				t.Errorf("the plugin's Work context should be cancelled, got %v", got)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = c.Close()
}

// TestServeCancelsAndClosesOnEOF: when panopticon goes away without Close, the plugin
// cancels running work and closes its provider.
func TestServeCancelsAndClosesOnEOF(t *testing.T) {
	f := newFake("jira")
	f.gate, f.workSeen = make(chan struct{}), make(chan string, 1)
	c, served := pipePair(t, f)
	_ = c.Open(Env{})
	_, _ = c.Record([]MergedPR{{Number: 1}})
	go func() { _, _ = c.Work(context.Background(), "1") }()
	<-f.workSeen
	_ = c.stop() // close the plugin's stdin
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not end on EOF")
	}
	if !errors.Is(f.ctxErr, context.Canceled) || f.closed != 1 {
		t.Errorf("on EOF: work ctx %v, closed %d", f.ctxErr, f.closed)
	}
}

// serveLines runs Serve on requests and returns its replies by ID.
func serveLines(t *testing.T, p Provider, requests ...string) map[int64]wireResponse {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(p, strings.NewReader(strings.Join(requests, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	replies := map[int64]wireResponse{}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var r wireResponse
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		replies[r.ID] = r
	}
	return replies
}

// TestServeRunsOpenFirst: a request sent right behind open is handled once open has
// returned, as the Provider contract has it, even when open is slow.
func TestServeRunsOpenFirst(t *testing.T) {
	f := newFake("jira")
	f.openWait = 50 * time.Millisecond
	r := serveLines(t, f, `{"id":1,"method":"hello"}`, `{"id":2,"method":"open","params":{}}`, `{"id":3,"method":"items"}`)
	if r[2].Error != "" || r[3].Error != "" || f.unopened != 0 {
		t.Errorf("items must wait for open: replies %+v, calls before open %d", r, f.unopened)
	}
}

// TestServeRefusesUnopened: before a successful open, after a failed one, and after
// close, every method but hello is answered with an error and never reaches the
// provider; a second open is refused.
func TestServeRefusesUnopened(t *testing.T) {
	f := newFake("jira")
	r := serveLines(t, f, `{"id":1,"method":"items"}`, `{"id":2,"method":"open","params":{}}`, `{"id":3,"method":"open","params":{}}`,
		`{"id":4,"method":"close"}`, `{"id":5,"method":"items"}`)
	for _, id := range []int64{1, 5} {
		if !strings.Contains(r[id].Error, "not open") {
			t.Errorf("request %d: want a not-open error, got %+v", id, r[id])
		}
	}
	if r[2].Error != "" || !strings.Contains(r[3].Error, "already open") || f.opened != 1 || f.closed != 1 {
		t.Errorf("open once, close once: replies %+v, opened %d, closed %d", r, f.opened, f.closed)
	}

	failed := newFake("jira")
	failed.openErr = errors.New("no site")
	r = serveLines(t, failed, `{"id":1,"method":"open","params":{}}`, `{"id":2,"method":"items"}`, `{"id":3,"method":"record","params":[]}`)
	if r[1].Error != "no site" || !strings.Contains(r[2].Error, "not open") || !strings.Contains(r[3].Error, "not open") {
		t.Errorf("after a failed open: %+v", r)
	}
	if f.unopened != 0 || failed.unopened != 0 || failed.closed != 0 {
		t.Errorf("an unopened provider was called: %d, %d; closed %d", f.unopened, failed.unopened, failed.closed)
	}
}

// TestServeCloseCancelsWork: close cancels the Work still running, without waiting for
// the program's stdin to end.
func TestServeCloseCancelsWork(t *testing.T) {
	f := newFake("jira")
	f.gate, f.workSeen = make(chan struct{}), make(chan string, 1)
	in, inW := io.Pipe()
	outR, out := io.Pipe()
	go func() { _ = Serve(f, in, out); out.Close() }()
	defer inW.Close()
	send := func(line string) {
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	dec := json.NewDecoder(outR)
	send(`{"id":1,"method":"open","params":{}}`)
	var r wireResponse
	_ = dec.Decode(&r)
	send(`{"id":2,"method":"record","params":[{"number":1}]}`)
	_ = dec.Decode(&r)
	send(`{"id":3,"method":"work","params":{"id":"1"}}`)
	<-f.workSeen
	send(`{"id":4,"method":"close"}`)
	got := map[int64]wireResponse{}
	done := make(chan struct{})
	go func() {
		// A fresh value per reply: Decode keeps the fields a reply leaves out, so a
		// reused one would give close's reply the work's error when work answers first.
		for len(got) < 2 {
			var r wireResponse
			if dec.Decode(&r) != nil {
				break
			}
			got[r.ID] = r
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("close did not end the running work")
	}
	if !strings.Contains(got[3].Error, "context canceled") || got[4].Error != "" {
		t.Errorf("work must end cancelled and close succeed: %+v", got)
	}
}

// TestRPCDeadPlugin: when the plugin goes away, the waiting call and every later one fail
// with a reason instead of hanging.
func TestRPCDeadPlugin(t *testing.T) {
	toPlugin, pluginIn := io.Pipe()
	fromPlugin, pluginOut := io.Pipe()
	go func() {
		// Answer hello, then die on the next request.
		dec := json.NewDecoder(toPlugin)
		var req wireRequest
		_ = dec.Decode(&req)
		_ = json.NewEncoder(pluginOut).Encode(wireResponse{ID: req.ID, Result: json.RawMessage(`{"protocol":1,"name":"x"}`)})
		_ = dec.Decode(&req)
		pluginOut.Close()
	}()
	c, err := connect(fromPlugin, pluginIn, func() error { return pluginIn.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if c.Title() != "x" {
		t.Errorf("title should default to the name, got %q", c.Title())
	}
	if _, err := c.Items(); err == nil || !strings.Contains(err.Error(), "plugin exited") {
		t.Errorf("call to a dying plugin: %v", err)
	}
	if _, err := c.Items(); err == nil || !strings.Contains(err.Error(), "plugin exited") {
		t.Errorf("call after it died: %v", err)
	}
}

// TestRPCRefusesOtherProtocol: a plugin speaking another protocol version is refused.
func TestRPCRefusesOtherProtocol(t *testing.T) {
	toPlugin, pluginIn := io.Pipe()
	fromPlugin, pluginOut := io.Pipe()
	go func() {
		var req wireRequest
		_ = json.NewDecoder(toPlugin).Decode(&req)
		_ = json.NewEncoder(pluginOut).Encode(wireResponse{ID: req.ID, Result: json.RawMessage(`{"protocol":99,"name":"x"}`)})
	}()
	stopped := false
	_, err := connect(fromPlugin, pluginIn, func() error { stopped = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "protocol 99") || !stopped {
		t.Errorf("protocol mismatch: err %v, stopped %v", err, stopped)
	}
}

// TestRPCQuickCallTimesOut: a quick call to a plugin that never answers gives up.
func TestRPCQuickCallTimesOut(t *testing.T) {
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	toPlugin, pluginIn := io.Pipe()
	fromPlugin, pluginOut := io.Pipe()
	go func() {
		dec := json.NewDecoder(toPlugin)
		var req wireRequest
		_ = dec.Decode(&req)
		_ = json.NewEncoder(pluginOut).Encode(wireResponse{ID: req.ID, Result: json.RawMessage(`{"protocol":1,"name":"x"}`)})
		for dec.Decode(&req) == nil { // swallow everything else
		}
	}()
	c, err := connect(fromPlugin, pluginIn, func() error { return pluginIn.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Items(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("unanswered quick call: %v", err)
	}
}

// The test binary doubles as a side-loaded plugin: with TICKETING_TEST_PLUGIN set it runs
// Main on a fake provider instead of the tests.
func TestMain(m *testing.M) {
	if os.Getenv("TICKETING_TEST_PLUGIN") != "" {
		fmt.Fprintln(os.Stderr, "plugin started") // goes to ticketing-exec.log
		os.Exit(Main(newFake("sideloaded")))
	}
	os.Exit(m.Run())
}

// TestStartExec: the exec choice starts the program, speaks the protocol to it, hands it
// its options and a Self that is its own argv, logs its stderr, and Close ends it.
func TestStartExec(t *testing.T) {
	withRegistry(t)
	t.Setenv("TICKETING_TEST_PLUGIN", "1")
	dir := t.TempDir()
	argv := []string{os.Args[0]} // TestMain turns it into the plugin before any test flag is read
	spec := Spec{Exec: argv, Options: map[string]json.RawMessage{"sideloaded": json.RawMessage(`{"k":"v"}`)}}
	p, err := Start(Exec, spec, Env{StateDir: dir}, "/bin/panopticon")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name() != "sideloaded" || p.Title() != "Fake sideloaded" {
		t.Errorf("hello: %q %q", p.Name(), p.Title())
	}
	if o, err := p.Record([]MergedPR{{Number: 9, Title: "nine"}}); err != nil || len(o.Work) != 1 {
		t.Errorf("Record = %+v, %v", o, err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ticketing-exec.log")); !strings.Contains(string(b), "plugin started") {
		t.Errorf("plugin stderr not logged: %q", b)
	}
	// Self: the plugin's Commander runs from its own argv with the args appended.
	out, err := runSelf(argv, "guard")
	if err != nil || out != "sideloaded:guard:" {
		t.Errorf("Self command printed %q (%v)", out, err)
	}
}

func runSelf(argv []string, args ...string) (string, error) {
	cmd := osexec.Command(argv[0], append(argv[1:], args...)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	var exit *osexec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		err = nil // the fake exits 3 on purpose
	}
	return out.String(), err
}
