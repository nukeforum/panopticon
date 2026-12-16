package tui

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
	"panopticon/ticketing"
)

// tickets.go is watch's side of the ticketing provider (package ticketing,
// ../core/tickets.go): it starts the active provider, reports each merged SELF PR to it,
// runs the work it asks for off the UI thread, and draws its items in the full-screen
// tickets panel (J), passing the keys pressed there back as actions. It knows nothing of
// any ticketing system: every word in the panel comes from the provider.

// ticketsState is the model's hold on the provider. It is replaced whole when the
// provider is switched (the settings screen's tickets row) or restarted (a changed
// clone).
type ticketsState struct {
	choice   string             // the active choice (ticketing.Spec.Choices)
	p        ticketing.Provider // nil when off, or when it failed to start
	err      string             // why p is nil though a provider was chosen, or the last call's failure
	gen      int                // bumped by each start: work from an older provider is dropped
	cancel   context.CancelFunc // cancels the provider's running work
	ctx      context.Context
	items    []ticketing.Item
	settings []ticketing.Setting
	startup  []tea.Cmd // the work the first start asked for, run by Init
}

// ticketWorkDoneMsg carries a finished Work back to Update.
type ticketWorkDoneMsg struct {
	gen int
	id  string
	o   ticketing.Outcome
	err error
}

// startTickets stops the current provider and starts the one for choice, settles what a
// previous run left with Resume, and returns the work to run.
func (m *Model) startTickets(choice string) []tea.Cmd {
	m.stopTickets()
	gen := m.tickets.gen + 1
	m.tickets = ticketsState{choice: choice, gen: gen}
	p, err := m.app.StartTicketing(choice)
	if err != nil {
		m.tickets.err = err.Error()
		return nil
	}
	if p == nil {
		return nil
	}
	m.tickets.p = p
	m.tickets.ctx, m.tickets.cancel = context.WithCancel(context.Background())
	o, err := p.Resume()
	if err != nil {
		m.tickets.err = p.Title() + ": " + err.Error()
	}
	cmds := m.ticketOutcome(o)
	// Merges an earlier poll or watch could not hand over are waiting in the queue.
	cmds = append(cmds, m.recordTickets(nil)...)
	m.refreshTickets()
	return cmds
}

// stopTickets cancels the provider's running work and closes it.
func (m *Model) stopTickets() {
	if m.tickets.cancel != nil {
		m.tickets.cancel()
	}
	if m.tickets.p != nil {
		_ = m.tickets.p.Close()
	}
	m.tickets.p, m.tickets.cancel = nil, nil
}

// refreshTickets re-reads the provider's items and settings rows.
func (m *Model) refreshTickets() {
	p := m.tickets.p
	if p == nil {
		m.tickets.items, m.tickets.settings = nil, nil
		return
	}
	items, err := p.Items()
	if err != nil {
		m.tickets.err = p.Title() + ": " + err.Error()
		return
	}
	settings, err := p.Settings()
	if err != nil {
		m.tickets.err = p.Title() + ": " + err.Error()
		return
	}
	m.tickets.items, m.tickets.settings, m.tickets.err = items, settings, ""
	m.clampTicketSel()
}

// ticketOutcome does what an Outcome asks: show its message, persist its options, and
// start its work.
func (m *Model) ticketOutcome(o ticketing.Outcome) []tea.Cmd {
	if o.Message != "" {
		m.setTransient(o.Message)
	}
	if o.Options != nil && m.tickets.p != nil {
		m.app.SetTicketingOptions(m.tickets.p.Name(), o.Options)
		if err := m.app.SaveTicketing(); err != nil {
			m.setTransient("could not save the ticketing settings: " + err.Error())
		}
	}
	var cmds []tea.Cmd
	for _, id := range o.Work {
		cmds = append(cmds, m.ticketWorkCmd(id))
	}
	return cmds
}

// ticketWorkCmd runs one item's work off the UI thread.
func (m Model) ticketWorkCmd(id string) tea.Cmd {
	p, ctx, gen := m.tickets.p, m.tickets.ctx, m.tickets.gen
	if p == nil {
		return nil
	}
	return func() tea.Msg {
		o, err := p.Work(ctx, id)
		return ticketWorkDoneMsg{gen: gen, id: id, o: o, err: err}
	}
}

// applyTicketWorkDone folds a finished Work in, unless its provider has since been
// stopped.
func (m *Model) applyTicketWorkDone(msg ticketWorkDoneMsg) []tea.Cmd {
	if msg.gen != m.tickets.gen || m.tickets.p == nil {
		return nil
	}
	var cmds []tea.Cmd
	if msg.err != nil {
		if !errors.Is(msg.err, context.Canceled) {
			m.setTransient(fmt.Sprintf("%s: %s", m.tickets.p.Title(), msg.err))
		}
	} else {
		cmds = m.ticketOutcome(msg.o)
	}
	m.refreshTickets()
	return cmds
}

// recordMerged reports the SELF PRs that merged this tick to the provider. While a
// provider runs, each tick also retries merges its Record failed on before; one that did
// not start gets them when it next starts.
func (m *Model) recordMerged(merged []core.DispRec) []tea.Cmd {
	if len(merged) == 0 && m.tickets.p == nil {
		return nil
	}
	return m.recordTickets(core.TicketPRs(merged))
}

// recordTickets hands prs and the queued merges to the provider (core.RecordTickets).
// When it is not running because it failed to start, or its Record fails, they wait in
// the queue for its next start, and the status line says so.
func (m *Model) recordTickets(prs []ticketing.MergedPR) []tea.Cmd {
	var startErr error
	if m.tickets.p == nil && m.tickets.err != "" {
		startErr = errors.New(m.tickets.err)
	}
	res, err := m.app.RecordTickets(m.tickets.p, startErr, prs)
	if err != nil {
		m.tickets.err = err.Error()
		m.setTransient(fmt.Sprintf("merged PR(s) lost to ticketing: %s", err))
		return nil
	}
	if res.Queued > 0 {
		if m.tickets.p != nil {
			m.tickets.err = res.Why.Error()
		}
		if len(prs) > 0 { // a retry that fails again says nothing new
			m.setTransient(fmt.Sprintf("ticketing: %s — %d merged PR(s) kept to try again (J)", res.Why, res.Queued))
		}
		return nil
	}
	cmds := m.ticketOutcome(res.Outcome)
	m.refreshTickets()
	return cmds
}

// ticketsAttention counts the items waiting on the user.
func (m Model) ticketsAttention() int {
	n := 0
	for _, it := range m.tickets.items {
		if it.Attention {
			n++
		}
	}
	return n
}

// ticketsTitle names the provider for the header and the panel.
func (m Model) ticketsTitle() string {
	if m.tickets.p != nil {
		return m.tickets.p.Title()
	}
	return "Tickets"
}

func (m *Model) clampTicketSel() {
	if n := len(m.tickets.items); m.ticketsSel >= n {
		m.ticketsSel = n - 1
	}
	if m.ticketsSel < 0 {
		m.ticketsSel = 0
	}
}

// selectFirstAttention points the panel at the first item waiting on the user, else
// keeps the current selection in range.
func (m *Model) selectFirstAttention() {
	for i, it := range m.tickets.items {
		if it.Attention {
			m.ticketsSel = i
			return
		}
	}
	m.clampTicketSel()
}

func (m Model) selectedTicket() (ticketing.Item, bool) {
	if m.ticketsSel < 0 || m.ticketsSel >= len(m.tickets.items) {
		return ticketing.Item{}, false
	}
	return m.tickets.items[m.ticketsSel], true
}

// handleTicketsKey routes keys while the tickets panel is open: ↑/↓ (k/j) select, J/esc/q
// close, ctrl+c quits, o opens the selected item's URL in the browser; enter runs the
// selected item's first action, and any other key the item lists as an action runs that
// action. The outcome shows on the panel's status line.
func (m Model) handleTicketsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "ctrl+c":
		return m, tea.Quit
	case "J", "esc", "q":
		m.ticketsOpen = false
		return m, nil
	case "up", "k":
		if m.ticketsSel > 0 {
			m.ticketsSel--
		}
		return m, nil
	case "down", "j":
		if m.ticketsSel < len(m.tickets.items)-1 {
			m.ticketsSel++
		}
		return m, nil
	}
	it, ok := m.selectedTicket()
	if !ok || m.tickets.p == nil {
		return m, nil
	}
	if key == "o" {
		u, err := ticketURL(it.URL)
		if err != nil {
			(&m).setTransient(fmt.Sprintf("can't open %s: %s", core.Asciiize(it.Label), err))
			return m, nil
		}
		(&m).setTransient(fmt.Sprintf("opening %s…", core.Asciiize(it.Label)))
		return m, openURLCmd(u)
	}
	if key == "enter" {
		if len(it.Actions) == 0 {
			(&m).setTransient(fmt.Sprintf("nothing to do on %s now — it is %s", it.Label, it.State))
			return m, nil
		}
		key = it.Actions[0].Key
	}
	if !hasAction(it, key) {
		return m, nil
	}
	o, err := m.tickets.p.Act(it.ID, key)
	if err != nil {
		(&m).setTransient(fmt.Sprintf("%s: %s", m.tickets.p.Title(), err))
		return m, nil
	}
	cmds := (&m).ticketOutcome(o)
	(&m).refreshTickets()
	if len(m.tickets.items) == 0 {
		m.ticketsOpen = false
	}
	return m, tea.Batch(cmds...)
}

// ticketURL checks an item's URL before the o key hands it to the browser. A
// side-loaded provider is another program, so only an absolute http(s) URL with a host
// and no whitespace or control characters is opened: never a file, an app scheme, or
// text that a shell or the opener would read as more than one argument.
func ticketURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("it has no link")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", errors.New("its link contains spaces or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("its link is not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("its link is not an http(s) URL")
	}
	return u.String(), nil
}

func hasAction(it ticketing.Item, key string) bool {
	for _, a := range it.Actions {
		if a.Key == key {
			return true
		}
	}
	return false
}

// toneStyle is the SGR for an item state's tone.
func toneStyle(t ticketing.Tone) string {
	switch t {
	case ticketing.ToneAttention:
		return "1;178"
	case ticketing.ToneOK:
		return "32"
	case ticketing.ToneError:
		return "31"
	}
	return "2"
}

// ticketsPanel renders the full-screen tickets panel: every item (the selected one
// cursored) and, below, the selected item's title, summary and details, with a status
// line for the last key's outcome. Every word from the provider is Asciiize'd: a
// side-loaded one is another program, and its text must not reach the terminal as
// control sequences.
func (m Model) ticketsPanel(budget int) []string {
	color := m.app.Color
	innerW := budget - 4
	if innerW < 10 {
		innerW = 10
	}
	title := m.ticketsTitle()
	var inner []string
	switch {
	case m.tickets.p == nil && m.tickets.err != "":
		inner = append(inner, sgr(color, "1;31", "The ticketing provider is not running"))
		inner = append(inner, core.WrapWidth(core.Asciiize(m.tickets.err), innerW)...)
		inner = append(inner, "", sgr(color, "2", "Fix its configuration, or pick another on the settings screen (s). J/esc/q close"))
		return renderPanel(color, title, jobsTitleStyle, jobsBorderStyle, inner, innerW)
	case m.tickets.p == nil:
		inner = append(inner, sgr(color, "1", "No ticketing provider is active"))
		inner = append(inner, helpPara("Merged PRs update no tickets. Pick a provider on the settings screen (s), row \"tickets\"; config.json's ticketing object configures it.", innerW)...)
		inner = append(inner, "", sgr(color, "2", "J/esc/q close"))
		return renderPanel(color, title, jobsTitleStyle, jobsBorderStyle, inner, innerW)
	}
	inner = append(inner,
		sgr(color, "1", fmt.Sprintf("%s — %d waiting on you", title, m.ticketsAttention())),
		sgr(color, "2", "↑/↓ select · enter or an item's keys act on it · o opens its page · J/esc/q close"))
	if m.tickets.err != "" {
		inner = append(inner, sgr(color, "31", "! "+core.Asciiize(m.tickets.err)))
	}
	// The dashboard's transient line is hidden under this full-screen panel, so the
	// outcome of a key press (or of finished work) is shown here instead.
	if m.transientMsg != "" {
		inner = append(inner, sgr(color, "1;36", "» "+core.Asciiize(m.transientMsg)))
	}
	inner = append(inner, "")
	if len(m.tickets.items) == 0 {
		inner = append(inner, "  (none — merged SELF PRs show up here)")
	}
	for i, it := range m.tickets.items {
		cursor, label := "  ", fmt.Sprintf("#%d  %-10s ", it.PR, core.Asciiize(it.Label))
		if i == m.ticketsSel {
			cursor, label = sgr(color, "1;36", "> "), sgr(color, "1", label)
		}
		inner = append(inner, cursor+label+sgr(color, toneStyle(it.Tone), core.Asciiize(it.State)))
	}
	if it, ok := m.selectedTicket(); ok {
		if it.Title != "" {
			inner = append(inner, "", sgr(color, "1", core.Asciiize(it.Title)))
		}
		for _, ln := range core.WrapWidth(core.Asciiize(it.Summary), innerW-2) {
			inner = append(inner, "  "+ln)
		}
		if it.Note != "" || len(it.Details) > 0 {
			inner = append(inner, "")
			if it.Note != "" {
				inner = append(inner, sgr(color, "1", core.Asciiize(it.Note)))
			}
			for _, d := range it.Details {
				for k, ln := range core.WrapWidth(core.Asciiize(d), innerW-4) {
					prefix := "  • "
					if k > 0 {
						prefix = "    "
					}
					inner = append(inner, prefix+ln)
				}
			}
		}
		var hints []string
		for _, a := range it.Actions {
			hints = append(hints, core.Asciiize(a.Key+" "+a.Label))
		}
		if _, err := ticketURL(it.URL); err == nil {
			hints = append(hints, "o open in browser")
		}
		if len(hints) > 0 {
			inner = append(inner, "", sgr(color, "2", strings.Join(hints, " · ")))
		}
	}
	return renderPanel(color, title, jobsTitleStyle, jobsBorderStyle, inner, innerW)
}
