package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
	"panopticon/ticketing"
)

// boardProvider is the compiled-in ticketing provider these tests drive. It is
// registered for the whole test binary (the default provider for every model built
// here), so without options it is inert: no items, no settings. With {"on":true} it
// keeps items in board.json: Record queues each PR, Work makes a queued item ready (a
// apply, x dismiss), a makes it apply, and the apply's Work finishes it. With
// {"gate":true} Work first waits for boardGate (or its context).
type boardProvider struct {
	mu   sync.Mutex
	env  ticketing.Env
	opts struct {
		On   bool   `json:"on"`
		Gate bool   `json:"gate"`
		Mode string `json:"mode"`
	}
}

type boardItem struct {
	PR    int    `json:"pr"`
	Title string `json:"title"`
	Phase string `json:"phase"` // queued | ready | applying | done
}

var (
	boardGate     = make(chan struct{})
	boardMu       sync.Mutex
	boardOpens    []ticketing.Env // every Open, in order
	boardCanceled int             // Work calls that ended on a cancelled context
	boardFailRec  bool            // Record fails while set
)

func init() { ticketing.Register(func() ticketing.Provider { return &boardProvider{} }) }

func (b *boardProvider) Name() string  { return "board" }
func (b *boardProvider) Title() string { return "Board" }

func (b *boardProvider) Open(env ticketing.Env) error {
	b.env = env
	if len(env.Options) > 0 {
		if err := json.Unmarshal(env.Options, &b.opts); err != nil {
			return err
		}
	}
	if b.opts.On {
		boardMu.Lock()
		boardOpens = append(boardOpens, env)
		boardMu.Unlock()
	}
	return nil
}

func (b *boardProvider) Close() error { return nil }

func (b *boardProvider) path() string { return filepath.Join(b.env.StateDir, "board.json") }

func (b *boardProvider) load() map[string]boardItem {
	all := map[string]boardItem{}
	if raw, err := os.ReadFile(b.path()); err == nil {
		_ = json.Unmarshal(raw, &all)
	}
	return all
}

func (b *boardProvider) save(all map[string]boardItem) {
	raw, _ := json.Marshal(all)
	_ = os.WriteFile(b.path(), raw, 0o644)
}

func (b *boardProvider) Record(prs []ticketing.MergedPR) (ticketing.Outcome, error) {
	if !b.opts.On {
		return ticketing.Outcome{}, nil
	}
	boardMu.Lock()
	fail := boardFailRec
	boardMu.Unlock()
	if fail {
		return ticketing.Outcome{}, errors.New("board is down")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.load()
	var o ticketing.Outcome
	for _, pr := range prs {
		id := fmt.Sprint(pr.Number)
		if _, ok := all[id]; ok {
			continue
		}
		all[id] = boardItem{PR: pr.Number, Title: pr.Title, Phase: "queued"}
		o.Work = append(o.Work, id)
	}
	b.save(all)
	o.Message = fmt.Sprintf("%d merged PR(s) on the board", len(o.Work))
	return o, nil
}

func (b *boardProvider) Resume() (ticketing.Outcome, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var o ticketing.Outcome
	for id, it := range b.load() {
		if it.Phase == "queued" || it.Phase == "applying" {
			o.Work = append(o.Work, id)
		}
	}
	sort.Strings(o.Work)
	return o, nil
}

func (b *boardProvider) Work(ctx context.Context, id string) (ticketing.Outcome, error) {
	if b.opts.Gate {
		select {
		case <-boardGate:
		case <-ctx.Done():
			boardMu.Lock()
			boardCanceled++
			boardMu.Unlock()
			return ticketing.Outcome{}, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.load()
	it, ok := all[id]
	if !ok {
		return ticketing.Outcome{}, errors.New("no item " + id)
	}
	switch it.Phase {
	case "queued":
		it.Phase = "ready"
	case "applying":
		it.Phase = "done"
	}
	all[id] = it
	b.save(all)
	return ticketing.Outcome{Message: fmt.Sprintf("#%d %s", it.PR, it.Phase)}, nil
}

func (b *boardProvider) Act(id, key string) (ticketing.Outcome, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.load()
	it, ok := all[id]
	if !ok {
		return ticketing.Outcome{}, errors.New("no item " + id)
	}
	switch key {
	case "a":
		it.Phase = "applying"
		all[id] = it
		b.save(all)
		return ticketing.Outcome{Message: "applying #" + id, Work: []string{id}}, nil
	case "x":
		delete(all, id)
		b.save(all)
		return ticketing.Outcome{Message: "dismissed #" + id}, nil
	}
	return ticketing.Outcome{}, fmt.Errorf("no action %q", key)
}

func (b *boardProvider) Items() ([]ticketing.Item, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []ticketing.Item
	for id, it := range b.load() {
		item := ticketing.Item{ID: id, PR: it.PR, Label: "B-" + id, Title: it.Title, State: it.Phase, Summary: "summary of " + id}
		// The title picks the item's link, for the o key's tests.
		switch it.Title {
		case "unlinked":
		case "file link":
			item.URL = "file:///etc/passwd"
		default:
			item.URL = "https://board.example/browse/B-" + id
		}
		switch it.Phase {
		case "queued", "applying":
			item.Busy, item.State = true, it.Phase+"…"
		case "ready":
			item.Attention, item.Tone, item.State = true, ticketing.ToneAttention, "ready — a to apply"
			item.Note, item.Details = "Applying does:", []string{"step one for " + id}
			item.Actions = []ticketing.Action{{Key: "a", Label: "apply"}, {Key: "x", Label: "dismiss"}}
		case "done":
			item.Tone = ticketing.ToneOK
			item.Actions = []ticketing.Action{{Key: "x", Label: "dismiss"}}
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PR > out[j].PR })
	return out, nil
}

func (b *boardProvider) Settings() ([]ticketing.Setting, error) {
	if !b.opts.On {
		return nil, nil
	}
	mode := b.opts.Mode
	if mode == "" {
		mode = "auto"
	}
	return []ticketing.Setting{{Key: "mode", Label: "mode", Value: mode, Choices: []string{"auto", "approve"}, Help: "How the board lands."}}, nil
}

func (b *boardProvider) Set(key, value string) (ticketing.Outcome, error) {
	if key != "mode" {
		return ticketing.Outcome{}, fmt.Errorf("no setting %q", key)
	}
	b.opts.Mode = value
	raw, _ := json.Marshal(b.opts)
	return ticketing.Outcome{Message: "board mode " + value, Options: raw}, nil
}

// boardModel is a watch model with the board provider on (and gated, if asked).
func boardModel(t *testing.T, gate bool) Model {
	t.Helper()
	app := begApp(t)
	opts := fmt.Sprintf(`{"on":true,"gate":%v}`, gate)
	app.Ticketing = ticketing.Spec{Provider: "board", Options: map[string]json.RawMessage{"board": json.RawMessage(opts)}}
	m := NewModel(app, 0, 600)
	m.width, m.height = 120, 40
	t.Cleanup(func() { m.stopTickets() })
	return m
}

// runTicketCmds runs cmd and every ticket command it leads to, feeding each ticket
// result to Update, until none is left.
func runTicketCmds(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	queue := []tea.Cmd{cmd}
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case tea.BatchMsg:
			queue = append(queue, msg...)
		case ticketWorkDoneMsg:
			nm, next := m.Update(msg)
			*m = nm.(Model)
			queue = append(queue, next)
		}
	}
}

func pressT(t *testing.T, m Model, k tea.KeyPressMsg) (Model, tea.Cmd) {
	t.Helper()
	nm, cmd := m.Update(k)
	return nm.(Model), cmd
}

func mergedSelfTick() collectDoneMsg {
	return collectDoneMsg{rm: core.RenderModel{GeneratedAt: "t"}, mergedSelf: []core.DispRec{
		{Number: 7, Title: "ship it", URL: "https://gh/7", Disposition: "merged", Base: "develop"},
	}}
}

// TestTicketsMergeWorkAct: a merge goes to the provider, its work runs off the UI
// thread, the header counts what waits on the user, J opens the panel on it showing the
// provider's words, and enter runs the item's first action through to its work.
func TestTicketsMergeWorkAct(t *testing.T) {
	m := boardModel(t, false)
	nm, cmd := m.Update(mergedSelfTick())
	m = nm.(Model)
	if len(m.tickets.items) != 1 || !m.tickets.items[0].Busy {
		t.Fatalf("the merge should be recorded and busy: %+v", m.tickets.items)
	}
	runTicketCmds(t, &m, cmd)
	if it := m.tickets.items[0]; it.State != "ready — a to apply" || !it.Attention {
		t.Fatalf("work should leave #7 ready: %+v", it)
	}
	if !containsStripped(m.render(), "board: 1 waiting on you") {
		t.Errorf("header should count the item waiting on the user:\n%s", m.render())
	}

	m, _ = pressT(t, m, key('J'))
	out := m.render()
	for _, want := range []string{"Board — 1 waiting on you", "#7", "B-7", "ready - a to apply", "ship it",
		"summary of 7", "Applying does:", "step one for 7", "a apply · x dismiss", "#7 ready"} {
		if !containsStripped(out, want) {
			t.Errorf("panel missing %q:\n%s", want, out)
		}
	}
	m, cmd = pressT(t, m, special(tea.KeyEnter))
	if it := m.tickets.items[0]; it.State != "applying…" || !it.Busy {
		t.Fatalf("enter should run the first action (apply): %+v", it)
	}
	if !containsStripped(m.render(), "applying #7") {
		t.Errorf("the panel should show the action's message:\n%s", m.render())
	}
	runTicketCmds(t, &m, cmd)
	if it := m.tickets.items[0]; it.State != "done" || it.Attention {
		t.Errorf("the apply's work should finish #7: %+v", it)
	}
	tracker := m
	tracker.ticketsOpen = false // the header is the Tracker's, under the panel
	if out := tracker.render(); containsStripped(out, "waiting on you") || containsStripped(out, "tickets waiting") {
		t.Errorf("nothing waits on the user any more:\n%s", out)
	}
}

// TestTicketsKeysOnlyRunListedActions: a key the item does not list does nothing, and
// dismissing the last item closes the panel.
func TestTicketsKeysOnlyRunListedActions(t *testing.T) {
	m := boardModel(t, false)
	nm, cmd := m.Update(mergedSelfTick())
	m = nm.(Model)
	m, _ = pressT(t, m, key('J'))
	// Still queued: no actions yet, so neither a nor enter does anything.
	if m, c := pressT(t, m, key('a')); c != nil || m.tickets.items[0].State != "queued…" {
		t.Errorf("a on an item without that action must do nothing: %+v", m.tickets.items[0])
	}
	m, _ = pressT(t, m, special(tea.KeyEnter))
	if !containsStripped(m.render(), "nothing to do on B-7 now") {
		t.Errorf("enter with no actions should say so:\n%s", m.render())
	}
	runTicketCmds(t, &m, cmd)
	if m, c := pressT(t, m, key('z')); c != nil || len(m.tickets.items) != 1 {
		t.Errorf("an unlisted key must do nothing")
	}
	m, _ = pressT(t, m, key('x'))
	if len(m.tickets.items) != 0 || m.ticketsOpen {
		t.Errorf("dismissing the last item should empty and close the panel: open=%v items=%+v", m.ticketsOpen, m.tickets.items)
	}
}

// TestTicketsSwitchCancelsRunningWork: switching the provider off on the settings
// screen persists the choice and cancels its running work; switching back resumes it.
func TestTicketsSwitchCancelsRunningWork(t *testing.T) {
	boardMu.Lock()
	canceledBefore := boardCanceled
	boardMu.Unlock()
	m := boardModel(t, true)
	nm, cmd := m.Update(mergedSelfTick())
	m = nm.(Model)
	results := make(chan tea.Msg, 1)
	go func() { results <- cmd() }() // the one work command (tea.Batch of one is that command)

	m, _ = pressT(t, m, key('s'))
	m = settingsDown(m, setTickets)
	m, _ = pressT(t, m, special(tea.KeyLeft)) // board → off
	if m.tickets.p != nil || m.tickets.choice != ticketing.Off || m.app.ReadFullConfig().Ticketing.Provider != ticketing.Off {
		t.Fatalf("left should switch tickets off and persist it: choice %q", m.tickets.choice)
	}
	select {
	case <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("switching away did not cancel the running work")
	}
	boardMu.Lock()
	canceled := boardCanceled - canceledBefore
	boardMu.Unlock()
	if canceled != 1 {
		t.Errorf("switching away should cancel the running work once, %d cancelled", canceled)
	}

	m, cmd = pressT(t, m, special(tea.KeyRight)) // off → board: Resume re-queues #7
	if m.tickets.p == nil || m.tickets.choice != "board" {
		t.Fatalf("right should switch the board back on: %q %q", m.tickets.choice, m.tickets.err)
	}
	close(boardGate) // let the resumed work through
	t.Cleanup(func() { boardGate = make(chan struct{}) })
	runTicketCmds(t, &m, cmd)
	if it := m.tickets.items[0]; it.State != "ready — a to apply" {
		t.Errorf("the resumed work should finish: %+v", it)
	}
}

// TestTicketsDropStaleResult: a result from a provider that has since been replaced is
// dropped, even a successful one: its follow-up work must not run on the new provider.
func TestTicketsDropStaleResult(t *testing.T) {
	m := boardModel(t, false)
	old := m.tickets.gen
	m.setTransient("")
	nm, cmd := m.Update(ticketWorkDoneMsg{gen: old, o: ticketing.Outcome{Message: "fresh", Work: []string{"1"}}})
	m = nm.(Model)
	if m.transientMsg != "fresh" || cmd == nil {
		t.Fatalf("precondition: a current result is applied (%q, cmd %v)", m.transientMsg, cmd != nil)
	}
	_ = m.startTickets("board") // replaced: a new generation
	m.setTransient("")
	nm, cmd = m.Update(ticketWorkDoneMsg{gen: old, o: ticketing.Outcome{Message: "stale", Work: []string{"1"}}})
	m = nm.(Model)
	if m.transientMsg != "" || cmd != nil {
		t.Errorf("a stale result must be dropped, got message %q, follow-up work %v", m.transientMsg, cmd != nil)
	}
}

// TestTicketsStartupResumes: work a previous watch left in flight runs from Init.
func TestTicketsStartupResumes(t *testing.T) {
	m := boardModel(t, false)
	_ = os.WriteFile(filepath.Join(m.app.Dir, "board.json"), []byte(`{"9":{"pr":9,"title":"left over","phase":"queued"}}`), 0o644)
	m.stopTickets()
	m = NewModel(m.app, 0, 600)
	t.Cleanup(func() { m.stopTickets() })
	if len(m.tickets.startup) != 1 {
		t.Fatalf("Resume's work should be kept for Init, got %d", len(m.tickets.startup))
	}
	runTicketCmds(t, &m, tea.Batch(m.tickets.startup...))
	if len(m.tickets.items) != 1 || m.tickets.items[0].State != "ready — a to apply" {
		t.Errorf("the resumed work should run: %+v", m.tickets.items)
	}
}

// TestTicketsSettingsRows: the settings screen shows the tickets row and the provider's
// own rows; stepping one of those goes to the provider, and the options it hands back
// persist in config.json.
func TestTicketsSettingsRows(t *testing.T) {
	m := boardModel(t, false)
	m, _ = pressT(t, m, key('s'))
	out := m.render()
	if !containsStripped(out, "tickets") || !containsStripped(out, "board mode") {
		t.Fatalf("settings should list the tickets row and the provider's row:\n%s", out)
	}
	m = settingsDown(m, numSettings) // the first provider row
	if !containsStripped(m.render(), "How the board lands.") {
		t.Errorf("the provider row's help should show:\n%s", m.render())
	}
	m = settingsDown(m, 5) // stays on the last row
	if m.settingsSel != numSettings {
		t.Errorf("selection should stop at the last row, got %d", m.settingsSel)
	}
	m, _ = pressT(t, m, special(tea.KeyRight))
	if got := m.tickets.settings[0].Value; got != "approve" {
		t.Errorf("right should step the provider setting to approve, got %q", got)
	}
	c := m.app.ReadFullConfig()
	if c.Ticketing == nil || !strings.Contains(string(c.Ticketing.Options["board"]), `"mode":"approve"`) {
		t.Errorf("the provider's options should persist: %+v", c.Ticketing)
	}
}

// TestTicketsNotRunning: a provider that can't start says why in the panel; with tickets
// off the panel says so.
func TestTicketsNotRunning(t *testing.T) {
	app := begApp(t)
	app.Ticketing = ticketing.Spec{Provider: "nope"}
	m := NewModel(app, 0, 600)
	m.width, m.height = 120, 40
	if !strings.Contains(m.transientMsg, `no provider "nope"`) {
		t.Errorf("startup should report the failure: %q", m.transientMsg)
	}
	m, _ = pressT(t, m, key('J'))
	if out := m.render(); !containsStripped(out, "not running") || !containsStripped(out, `no provider "nope"`) {
		t.Errorf("panel should explain:\n%s", out)
	}
	m, _ = pressT(t, m, key('J'))
	m, _ = pressT(t, m, key('s'))
	if !containsStripped(m.render(), "nope  (not running — J for why)") {
		t.Errorf("the tickets row should mark the failed choice:\n%s", m.render())
	}
	app.Ticketing = ticketing.Spec{Provider: ticketing.Off}
	m = NewModel(app, 0, 600)
	m.width, m.height = 120, 40
	m, _ = pressT(t, m, key('J'))
	if !containsStripped(m.render(), "No ticketing provider is active") {
		t.Errorf("off panel:\n%s", m.render())
	}
	nm, cmd := m.Update(mergedSelfTick())
	if cmd != nil && len(nm.(Model).tickets.items) != 0 {
		t.Errorf("with tickets off a merge goes nowhere")
	}
}

// TestTicketsQueueUntilProviderStarts: a merge seen while the provider failed to start
// waits in the queue (watch saves state.json regardless), and the provider takes it when
// it next starts. With ticketing off nothing is queued.
func TestTicketsQueueUntilProviderStarts(t *testing.T) {
	app := begApp(t)
	app.Ticketing = ticketing.Spec{Provider: "nope", Options: map[string]json.RawMessage{"board": json.RawMessage(`{"on":true}`)}}
	m := NewModel(app, 0, 600)
	m.width, m.height = 120, 40
	t.Cleanup(func() { m.stopTickets() })
	nm, _ := m.Update(mergedSelfTick())
	m = nm.(Model)
	if q := app.LoadTicketQueue().PRs; len(q) != 1 || q[0].Number != 7 || !strings.Contains(m.transientMsg, "kept to try again") {
		t.Fatalf("the merge should wait in the queue: %+v, %q", q, m.transientMsg)
	}
	runTicketCmds(t, &m, (&m).switchTickets("board"))
	if len(m.tickets.items) != 1 || m.tickets.items[0].ID != "7" || m.tickets.items[0].State != "ready — a to apply" {
		t.Errorf("the provider should take the queued merge when it starts: %+v", m.tickets.items)
	}
	if q := app.LoadTicketQueue().PRs; len(q) != 0 {
		t.Errorf("the queue should be empty once taken: %+v", q)
	}

	(&m).switchTickets(ticketing.Off)
	_, _ = m.Update(mergedSelfTick())
	if q := app.LoadTicketQueue().PRs; len(q) != 0 {
		t.Errorf("with ticketing off a merge is not queued: %+v", q)
	}
}

// TestTicketsRetryFailedRecord: a merge the running provider failed to record waits in
// the queue, and a later tick, merge or not, hands it over once Record works.
func TestTicketsRetryFailedRecord(t *testing.T) {
	m := boardModel(t, false)
	setFail := func(v bool) { boardMu.Lock(); boardFailRec = v; boardMu.Unlock() }
	setFail(true)
	t.Cleanup(func() { setFail(false) })
	nm, _ := m.Update(mergedSelfTick())
	m = nm.(Model)
	if q := m.app.LoadTicketQueue().PRs; len(q) != 1 || !strings.Contains(m.tickets.err, "board is down") {
		t.Fatalf("a failed record queues the merge: %+v, err %q", q, m.tickets.err)
	}
	setFail(false)
	nm, cmd := m.Update(collectDoneMsg{rm: core.RenderModel{GeneratedAt: "t2"}})
	m = nm.(Model)
	runTicketCmds(t, &m, cmd)
	if len(m.tickets.items) != 1 || m.tickets.items[0].ID != "7" || m.tickets.err != "" {
		t.Errorf("the next tick should hand the queued merge over and clear the error: %+v, err %q", m.tickets.items, m.tickets.err)
	}
	if q := m.app.LoadTicketQueue().PRs; len(q) != 0 {
		t.Errorf("the queue should be empty: %+v", q)
	}
}

// TestTicketsCloneChangeReopens: the provider was told the clone when it opened, so a
// new clone path reopens it on the new one.
func TestTicketsCloneChangeReopens(t *testing.T) {
	m := boardModel(t, false)
	clone := t.TempDir()
	boardMu.Lock()
	before := len(boardOpens)
	boardMu.Unlock()
	m.openClonePrompt()
	m.cloneInput.SetValue(clone)
	m, _ = pressT(t, m, special(tea.KeyEnter))
	boardMu.Lock()
	defer boardMu.Unlock()
	if len(boardOpens) != before+1 || boardOpens[len(boardOpens)-1].CloneDir != clone {
		t.Errorf("a new clone should reopen the provider on it: %d opens, last %+v", len(boardOpens)-before, boardOpens[len(boardOpens)-1])
	}
}

// TestTicketsPanelSanitizesProviderText: a provider's text reaches the terminal only as
// printable ASCII, so a side-loaded program can't send it control sequences.
func TestTicketsPanelSanitizesProviderText(t *testing.T) {
	m := boardModel(t, false)
	evil := "\x1b]52;c;cGF5bG9hZA==\x07\x1b[2J"
	m.tickets.items = []ticketing.Item{{ID: "1", PR: 1, Label: "L" + evil, Title: "T" + evil, State: "S" + evil,
		Summary: "U" + evil, Note: "N" + evil, Details: []string{"D" + evil}, Actions: []ticketing.Action{{Key: "a", Label: "A" + evil}}}}
	m.ticketsOpen = true
	// The item's keys are on the tip line, which must be as clean as the panel.
	out := strings.Join(m.ticketsPanel(120), "\n") + "\n" + m.tipLine(120, "")
	if strings.Contains(out, "\x1b]52") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x07") {
		t.Errorf("provider control sequences reached the frame: %q", out)
	}
	for _, want := range []string{"L]52;c;", "T]52", "S]52", "U]52", "N]52", "D]52", "a A]52"} {
		if !containsStripped(out, want) {
			t.Errorf("sanitized text %q missing from the panel", want)
		}
	}
}

// ticketsOpenSeam points the browser seam at a script that records the URL it is given,
// and returns the file it records to.
func ticketsOpenSeam(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "url.txt")
	opener := filepath.Join(dir, "opener.sh")
	if err := os.WriteFile(opener, []byte("#!/bin/bash\nprintf '%s' \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_OPEN_CMD", opener)
	return marker
}

// mergedTitles is a tick in which SELF PRs 7, 8, … merge, titled as given.
func mergedTitles(titles ...string) collectDoneMsg {
	msg := collectDoneMsg{rm: core.RenderModel{GeneratedAt: "t"}}
	for i, title := range titles {
		n := 7 + i
		msg.mergedSelf = append(msg.mergedSelf, core.DispRec{Number: n, Title: title,
			URL: fmt.Sprintf("https://gh/%d", n), Disposition: "merged", Base: "develop"})
	}
	return msg
}

// TestTicketsOpenKey: o opens the selected item's URL in the browser, whether or not the
// item has actions, without passing the key to the provider; the panel offers it only
// for an item with a link.
func TestTicketsOpenKey(t *testing.T) {
	marker := ticketsOpenSeam(t)
	m := boardModel(t, false)
	nm, _ := m.Update(mergedSelfTick())
	m = nm.(Model)
	m, _ = pressT(t, m, key('J'))
	// Still queued: the item has no actions, and o still opens it.
	if len(m.tickets.items[0].Actions) != 0 {
		t.Fatalf("the item should have no actions yet: %+v", m.tickets.items[0])
	}
	if !containsStripped(m.render(), "o open page") {
		t.Errorf("an item with a link should offer o:\n%s", m.render())
	}
	m, cmd := pressT(t, m, key('o'))
	if cmd == nil {
		t.Fatal("o on an item with a link must return a URL-open command")
	}
	if !containsStripped(m.render(), "opening B-7") {
		t.Errorf("o should say what it opens:\n%s", m.render())
	}
	cmd()
	if b, _ := os.ReadFile(marker); string(b) != "https://board.example/browse/B-7" {
		t.Errorf("the browser got %q, want the item's URL", string(b))
	}
	if it := m.tickets.items[0]; it.State != "queued…" || !m.ticketsOpen {
		t.Errorf("o must not act on the item or close the panel: open=%v %+v", m.ticketsOpen, it)
	}
}

// TestTicketsOpenKeyRefusesMissingOrUnsafeLinks: o on an item with no link, or with a
// link that is not http(s), opens nothing and says why.
func TestTicketsOpenKeyRefusesMissingOrUnsafeLinks(t *testing.T) {
	marker := ticketsOpenSeam(t)
	m := boardModel(t, false)
	nm, _ := m.Update(mergedTitles("unlinked", "file link"))
	m = nm.(Model)
	m, _ = pressT(t, m, key('J'))
	for _, tc := range []struct{ label, why string }{
		{"B-8", "its link is not an http(s) URL"}, // "file link"; newest PR first
		{"B-7", "it has no link"},                 // "unlinked"
	} {
		it, _ := m.selectedTicket()
		if it.Label != tc.label {
			t.Fatalf("selected %s, want %s", it.Label, tc.label)
		}
		var cmd tea.Cmd
		m, cmd = pressT(t, m, key('o'))
		if cmd != nil {
			t.Errorf("%s: o must open nothing", tc.label)
		}
		if want := "can't open " + tc.label + ": " + tc.why; !containsStripped(m.render(), want) {
			t.Errorf("%s: panel should say %q:\n%s", tc.label, want, m.render())
		}
		m, _ = pressT(t, m, key('j'))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the browser must not have been started: %v", err)
	}
	for sel, label := range map[int]string{0: "B-8, file link", 1: "B-7, unlinked"} {
		m.ticketsSel = sel
		if containsStripped(m.render(), "o open page") {
			t.Errorf("%s: an item without an http(s) link must not offer o:\n%s", label, m.render())
		}
	}
}

func TestTicketURL(t *testing.T) {
	for _, tc := range []struct {
		in, want, err string
	}{
		{"https://example.atlassian.net/browse/ABC-1", "https://example.atlassian.net/browse/ABC-1", ""},
		{"http://jira.local:8080/browse/X-2?focused=1#c", "http://jira.local:8080/browse/X-2?focused=1#c", ""},
		{"", "", "it has no link"},
		{"https://x/browse/A 1", "", "its link contains spaces or control characters"},
		{"https://x/a\n; rm -rf ~", "", "its link contains spaces or control characters"},
		{"https://x/\x1b[2J", "", "its link contains spaces or control characters"},
		{"file:///etc/passwd", "", "its link is not an http(s) URL"},
		{"javascript:alert(1)", "", "its link is not an http(s) URL"},
		{"vscode://open?x", "", "its link is not an http(s) URL"},
		{"https:///no-host", "", "its link is not an http(s) URL"},
		{"/browse/ABC-1", "", "its link is not an http(s) URL"},
		{"https://[::1", "", "its link is not a URL"},
	} {
		got, err := ticketURL(tc.in)
		if tc.err == "" {
			if err != nil || got != tc.want {
				t.Errorf("ticketURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
			continue
		}
		if err == nil || err.Error() != tc.err || got != "" {
			t.Errorf("ticketURL(%q) = %q, %v; want error %q", tc.in, got, err, tc.err)
		}
	}
}
