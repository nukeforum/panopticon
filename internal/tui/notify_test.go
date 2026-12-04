package tui

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// lockedBuffer is a bytes.Buffer safe to write from the program's flush goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type fireNotifMsg struct{}

// notifyingModel calls the app's notifier from Update, as the real model does when a
// gather lands, and quits once the program has handled the notifier's raw output.
type notifyingModel struct{ app *core.App }

func (m notifyingModel) Init() tea.Cmd { return func() tea.Msg { return fireNotifMsg{} } }

func (m notifyingModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg.(type) {
	case fireNotifMsg:
		m.app.NotifyJobNeedsInput(core.Job{Number: 9, Kind: "ci", Question: "retry?"})
	case tea.RawMsg:
		return m, tea.Quit
	}
	return m, nil
}

func (m notifyingModel) View() tea.View { return tea.NewView("") }

// TestRexNotifierThroughProgram: under watch, the Rex notifier's OSC 777 reaches the
// terminal through the program's own output, and calling it from Update does not
// deadlock on the program's unbuffered message channel.
func TestRexNotifierThroughProgram(t *testing.T) {
	var out lockedBuffer
	rn := &core.RexNotifier{}
	a := &core.App{Out: &bytes.Buffer{}, Notifier: rn, NotifyEnabled: true, Repo: "acme/widgets"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := tea.NewProgram(notifyingModel{a}, tea.WithContext(ctx), tea.WithInput(nil),
		tea.WithOutput(&out), tea.WithoutSignals())
	rn.W = programOutput{p}
	if _, err := p.Run(); err != nil {
		t.Fatalf("program did not finish (deadlocked notifier?): %v", err)
	}
	want := core.RexNotifySequence(core.Notification{Subtitle: "⏸ #9 ci job needs input", Message: "retry?"})
	if !strings.Contains(out.String(), want) {
		t.Errorf("terminal output lacks %q:\n%q", want, out.String())
	}
}
