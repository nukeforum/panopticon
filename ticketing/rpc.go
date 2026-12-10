package ticketing

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// The side-loading protocol. Panopticon starts the plugin program and writes requests to
// its stdin, one JSON object per line; the plugin writes one response per request to its
// stdout, also one per line, in any order. The plugin's stderr goes to
// $PANOPTICON_DIR/ticketing-exec.log.
//
//	request:  {"id": 7, "method": "work", "params": {"id": "43548"}}
//	response: {"id": 7, "result": {"message": "…"}}  or  {"id": 7, "error": "…"}
//	cancel:   {"method": "cancel", "params": {"id": 7}}  (no response)
//
// Methods are the Provider's, lower-case, plus hello, asked first, whose result is
// {"protocol": ProtocolVersion, "name": "…", "title": "…"}. Requests run concurrently. When
// stdin closes, the plugin cancels whatever is still running, closes the provider and
// exits.

type wireRequest struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type wireResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type helloResult struct {
	Protocol int    `json:"protocol"`
	Name     string `json:"name"`
	Title    string `json:"title"`
}

type idParams struct {
	ID string `json:"id"`
}

type actParams struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type setParams struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type cancelParams struct {
	ID int64 `json:"id"`
}

// maxLine bounds one protocol line (an Items list with long summaries is the largest).
const maxLine = 16 << 20

// ---- the plugin side ---------------------------------------------------------------------

// Main is a side-loaded plugin program's main: with no arguments it serves p on
// stdin/stdout; with arguments it runs p's Commander (the command panopticon hands out as
// Env.Self). It returns the exit code.
func Main(p Provider) int {
	if len(os.Args) > 1 {
		c, ok := p.(Commander)
		if !ok {
			fmt.Fprintf(os.Stderr, "%s: no commands\n", p.Name())
			return 2
		}
		return c.Command(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	if err := Serve(p, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", p.Name(), err)
		return 1
	}
	return 0
}

// Serve answers protocol requests from r on w until r ends, then cancels any request
// still running, waits for it, and closes p (if it was opened and not closed). hello,
// open and close are handled in order; any other method is refused unless p is open.
func Serve(p Provider, r io.Reader, w io.Writer) error {
	var (
		writeMu  sync.Mutex
		mu       sync.Mutex
		inflight = map[int64]context.CancelFunc{}
		wg       sync.WaitGroup
		opened   bool
		closed   bool
	)
	enc := json.NewEncoder(w)
	reply := func(id int64, result any, err error) {
		resp := wireResponse{ID: id}
		if err != nil {
			resp.Error = err.Error()
		} else if b, merr := json.Marshal(result); merr != nil {
			resp.Error = "encoding the result: " + merr.Error()
		} else {
			resp.Result = b
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(resp)
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var req wireRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue // not a request; there is no id to answer
		}
		if req.Method == "cancel" {
			var c cancelParams
			_ = json.Unmarshal(req.Params, &c)
			mu.Lock()
			if cancel := inflight[c.ID]; cancel != nil {
				cancel()
			}
			mu.Unlock()
			continue
		}
		// hello, open and close run in order, here: a request sent after open is handled
		// after open has returned, and only if it succeeded (the Provider contract: Open
		// comes before any other method). Close cancels the Work still running.
		switch req.Method {
		case "hello", "open":
			if opened && req.Method == "open" {
				reply(req.ID, nil, errors.New("open: already open"))
				continue
			}
			result, err := dispatch(context.Background(), p, req)
			opened = opened || (req.Method == "open" && err == nil)
			reply(req.ID, result, err)
			continue
		case "close":
			mu.Lock()
			for _, cancel := range inflight {
				cancel()
			}
			mu.Unlock()
			result, err := dispatch(context.Background(), p, req)
			closed = true
			reply(req.ID, result, err)
			continue
		}
		if !opened || closed {
			reply(req.ID, nil, fmt.Errorf("%s: the provider is not open", req.Method))
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		mu.Lock()
		inflight[req.ID] = cancel
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				mu.Lock()
				delete(inflight, req.ID)
				mu.Unlock()
				cancel()
			}()
			result, err := dispatch(ctx, p, req)
			reply(req.ID, result, err)
		}()
	}
	mu.Lock()
	for _, cancel := range inflight {
		cancel()
	}
	mu.Unlock()
	wg.Wait()
	if opened && !closed {
		_ = p.Close()
	}
	return sc.Err()
}

func dispatch(ctx context.Context, p Provider, req wireRequest) (any, error) {
	decode := func(v any) error {
		if err := json.Unmarshal(req.Params, v); err != nil {
			return fmt.Errorf("%s: bad params: %v", req.Method, err)
		}
		return nil
	}
	switch req.Method {
	case "hello":
		return helloResult{Protocol: ProtocolVersion, Name: p.Name(), Title: p.Title()}, nil
	case "open":
		var env Env
		if err := decode(&env); err != nil {
			return nil, err
		}
		return struct{}{}, p.Open(env)
	case "close":
		return struct{}{}, p.Close()
	case "record":
		var prs []MergedPR
		if err := decode(&prs); err != nil {
			return nil, err
		}
		return p.Record(prs)
	case "resume":
		return p.Resume()
	case "work":
		var a idParams
		if err := decode(&a); err != nil {
			return nil, err
		}
		return p.Work(ctx, a.ID)
	case "act":
		var a actParams
		if err := decode(&a); err != nil {
			return nil, err
		}
		return p.Act(a.ID, a.Key)
	case "items":
		return p.Items()
	case "settings":
		return p.Settings()
	case "set":
		var a setParams
		if err := decode(&a); err != nil {
			return nil, err
		}
		return p.Set(a.Key, a.Value)
	}
	return nil, fmt.Errorf("unknown method %q", req.Method)
}

// ---- the panopticon side -----------------------------------------------------------------

// callTimeout bounds every call but work: those must return promptly (see Provider).
var callTimeout = 15 * time.Second

// closeGrace is how long Close waits for the plugin to exit before killing it.
var closeGrace = 5 * time.Second

// rpcProvider is a Provider served by a plugin over a pair of pipes.
type rpcProvider struct {
	name, title string

	w       io.WriteCloser
	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan wireResponse
	dead    error // why the connection ended; set once

	done chan struct{} // closed when the reader ends
	stop func() error  // ends the plugin (close its stdin, wait, kill)
}

// startExec starts argv as a plugin, its stderr appended to logPath, and says hello.
func startExec(argv []string, logPath string) (*rpcProvider, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("ticketing: plugin log: %w", err)
	}
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("ticketing: starting %s: %w", argv[0], err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); logFile.Close() }()
	stop := func() error {
		_ = stdin.Close()
		select {
		case err := <-exited:
			return err
		case <-time.After(closeGrace):
			_ = cmd.Process.Kill()
			return <-exited
		}
	}
	p, err := connect(stdout, stdin, stop)
	if err != nil {
		return nil, fmt.Errorf("ticketing: %s: %w", argv[0], err)
	}
	return p, nil
}

// connect speaks the protocol over r/w, says hello, and returns the provider. stop ends
// the other side; it is called by Close, or here if hello fails.
func connect(r io.Reader, w io.WriteCloser, stop func() error) (*rpcProvider, error) {
	p := &rpcProvider{w: w, pending: map[int64]chan wireResponse{}, done: make(chan struct{}), stop: stop}
	go p.read(r)
	var h helloResult
	if err := p.call(context.Background(), "hello", nil, &h); err != nil {
		_ = stop()
		return nil, fmt.Errorf("hello: %w", err)
	}
	if h.Protocol != ProtocolVersion {
		_ = stop()
		return nil, fmt.Errorf("speaks protocol %d, panopticon speaks %d", h.Protocol, ProtocolVersion)
	}
	if h.Name == "" {
		_ = stop()
		return nil, errors.New("hello named no provider")
	}
	p.name, p.title = h.Name, h.Title
	if p.title == "" {
		p.title = h.Name
	}
	return p, nil
}

func (p *rpcProvider) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var resp wireResponse
		if json.Unmarshal(sc.Bytes(), &resp) != nil {
			continue
		}
		p.mu.Lock()
		ch := p.pending[resp.ID]
		delete(p.pending, resp.ID)
		p.mu.Unlock()
		if ch != nil {
			ch <- resp
		}
	}
	err := sc.Err()
	if err == nil {
		err = errors.New("the plugin exited")
	}
	p.mu.Lock()
	p.dead = err
	for id, ch := range p.pending {
		ch <- wireResponse{ID: id, Error: "ticketing plugin: " + err.Error()}
		delete(p.pending, id)
	}
	p.mu.Unlock()
	close(p.done)
}

func (p *rpcProvider) send(req wireRequest) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.w.Write(append(b, '\n'))
	return err
}

// call sends one request and waits for its response, or for ctx (then it tells the
// plugin to cancel the request).
func (p *rpcProvider) call(ctx context.Context, method string, params, result any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	ch := make(chan wireResponse, 1)
	p.mu.Lock()
	if p.dead != nil {
		p.mu.Unlock()
		return fmt.Errorf("ticketing plugin: %w", p.dead)
	}
	p.nextID++
	id := p.nextID
	p.pending[id] = ch
	p.mu.Unlock()
	if err := p.send(wireRequest{ID: id, Method: method, Params: raw}); err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return fmt.Errorf("ticketing plugin: %w", err)
	}
	select {
	case resp := <-ch:
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		if result != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		_ = p.send(wireRequest{Method: "cancel", Params: json.RawMessage(fmt.Sprintf(`{"id":%d}`, id))})
		return ctx.Err()
	}
}

// quick is call with callTimeout.
func (p *rpcProvider) quick(method string, params, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return p.call(ctx, method, params, result)
}

func (p *rpcProvider) Name() string  { return p.name }
func (p *rpcProvider) Title() string { return p.title }

func (p *rpcProvider) Open(env Env) error { return p.quick("open", env, nil) }

// Close asks the plugin to close, then ends it.
func (p *rpcProvider) Close() error {
	err := p.quick("close", nil, nil)
	if serr := p.stop(); err == nil && serr != nil {
		var exit *exec.ExitError
		if !errors.As(serr, &exit) {
			err = serr
		}
	}
	<-p.done
	return err
}

func (p *rpcProvider) Record(prs []MergedPR) (Outcome, error) {
	var o Outcome
	if prs == nil {
		prs = []MergedPR{}
	}
	return o, p.quick("record", prs, &o)
}

func (p *rpcProvider) Resume() (Outcome, error) {
	var o Outcome
	return o, p.quick("resume", nil, &o)
}

func (p *rpcProvider) Work(ctx context.Context, id string) (Outcome, error) {
	var o Outcome
	return o, p.call(ctx, "work", idParams{ID: id}, &o)
}

func (p *rpcProvider) Act(id, key string) (Outcome, error) {
	var o Outcome
	return o, p.quick("act", actParams{ID: id, Key: key}, &o)
}

func (p *rpcProvider) Items() ([]Item, error) {
	var items []Item
	return items, p.quick("items", nil, &items)
}

func (p *rpcProvider) Settings() ([]Setting, error) {
	var s []Setting
	return s, p.quick("settings", nil, &s)
}

func (p *rpcProvider) Set(key, value string) (Outcome, error) {
	var o Outcome
	return o, p.quick("set", setParams{Key: key, Value: value}, &o)
}
