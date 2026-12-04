package core

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Notification is one desktop notification as a channel delivers it. FireNotifications,
// NotifyJobNeedsInput and NotifyEnqueued build these from derived Notifs and job/queue
// events.
type Notification struct {
	Subtitle string // the headline, e.g. "✅ #12 approved"
	Message  string // the detail: the PR title or the job's question
	URL      string // what clicking opens, on channels that support it
	Group    string // collapse key ("12", "job-12", "queue-12"), on channels that support it
}

// Notifier is a notification channel. PANOPTICON_NOTIFIER picks one; see
// ResolveNotifier.
type Notifier interface {
	// Name is the channel's PANOPTICON_NOTIFIER value ("none" for no channel).
	Name() string
	// Send delivers n.
	Send(n Notification) error
	// DryRun is the line printed instead of sending when notifications are off
	// (PANOPTICON_NOTIFY=0).
	DryRun(n Notification) string
}

// Notifier channel names, as PANOPTICON_NOTIFIER takes them.
const (
	NotifierAuto             = "auto"
	NotifierRex              = "rex"
	NotifierTerminalNotifier = "terminal-notifier"
	NotifierOsascript        = "osascript"
	NotifierNone             = "none"
)

// ResolveNotifier picks the channel PANOPTICON_NOTIFIER names. Unset/empty or "auto"
// means Rex when inRex (panopticon's stdout is a Rex terminal), else terminal-notifier,
// else osascript, else none. Naming a channel uses it unconditionally. An unknown value
// is an error rather than a silent fallback, so a typo can't quietly lose notifications.
// tty is where the rex channel writes its escape sequences.
func ResolveNotifier(choice string, inRex bool, tty io.Writer) (Notifier, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "", NotifierAuto:
		switch {
		case inRex:
			return &RexNotifier{W: tty}, nil
		case onPath("terminal-notifier"):
			return terminalNotifier{}, nil
		case onPath("osascript"):
			return osascriptNotifier{}, nil
		default:
			return noNotifier{}, nil
		}
	case NotifierRex:
		return &RexNotifier{W: tty}, nil
	case NotifierTerminalNotifier:
		return terminalNotifier{}, nil
	case NotifierOsascript:
		return osascriptNotifier{}, nil
	case NotifierNone:
		return noNotifier{}, nil
	default:
		return nil, fmt.Errorf("PANOPTICON_NOTIFIER=%q: want %s, %s, %s, %s or %s", choice,
			NotifierAuto, NotifierRex, NotifierTerminalNotifier, NotifierOsascript, NotifierNone)
	}
}

// InRexTerminal reports whether stdout is a Rex terminal: REX_BLOCK is set (Rex sets it
// in every pane) and stdout is a TTY, so escape sequences written there reach Rex.
func InRexTerminal(isTTY bool) bool { return isTTY && os.Getenv("REX_BLOCK") != "" }

func onPath(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

// terminalNotifier posts through the terminal-notifier CLI: clicking opens n.URL, and
// a newer notification with the same group replaces the older one.
type terminalNotifier struct{}

func (terminalNotifier) Name() string { return NotifierTerminalNotifier }

func (terminalNotifier) Send(n Notification) error {
	return exec.Command("terminal-notifier",
		"-title", "Panopticon", "-subtitle", n.Subtitle, "-message", n.Message,
		"-open", n.URL, "-group", "panopticon-"+n.Group).Run()
}

func (terminalNotifier) DryRun(n Notification) string {
	return fmt.Sprintf(`    [notify:dry] terminal-notifier -title "Panopticon" -subtitle "%s" -message "%s" -open "%s" -group "panopticon-%s"`,
		n.Subtitle, n.Message, n.URL, n.Group)
}

// osascriptNotifier posts through AppleScript's `display notification`. It has no URL
// or group.
type osascriptNotifier struct{}

func (osascriptNotifier) Name() string { return NotifierOsascript }

func (osascriptNotifier) Send(n Notification) error {
	msg := strings.ReplaceAll(n.Message, `"`, "'")
	sub := strings.ReplaceAll(n.Subtitle, `"`, "'")
	script := fmt.Sprintf(`display notification "%s" with title "Panopticon" subtitle "%s"`, msg, sub)
	return exec.Command("osascript", "-e", script).Run()
}

func (osascriptNotifier) DryRun(n Notification) string {
	return fmt.Sprintf(`    [notify:dry] osascript -e 'display notification "%s" with title "Panopticon" subtitle "%s"'`,
		n.Message, n.Subtitle)
}

// RexNotifier sends notifications through Rex's terminal notifications: it writes an
// OSC 777 desktop-notification sequence to the Rex terminal panopticon runs in, and Rex
// posts it as a native notification from that pane, under the user's Rex notification
// settings (Rex 1.0+; earlier servers ignore the sequence). OSC 777 carries only a
// title and a body, so n.URL and n.Group are not sent.
//
// W is the terminal. Under the watch TUI it must hand the bytes to the Bubble Tea
// program's output (see tui.RunWatch), which writes them between frames, never into
// the middle of one.
type RexNotifier struct {
	W io.Writer
}

func (*RexNotifier) Name() string { return NotifierRex }

func (r *RexNotifier) Send(n Notification) error {
	_, err := io.WriteString(r.W, RexNotifySequence(n))
	return err
}

func (*RexNotifier) DryRun(n Notification) string {
	return fmt.Sprintf(`    [notify:dry] rex OSC 777 title "%s" body "%s"`, osc777Title(n.Subtitle), oscText(n.Message))
}

// RexNotifySequence is the OSC 777 sequence RexNotifier writes for n: ESC ] 777 ;
// notify ; <title> ; <body> BEL, with n.Subtitle as the title and n.Message as the body.
func RexNotifySequence(n Notification) string {
	return "\x1b]777;notify;" + osc777Title(n.Subtitle) + ";" + oscText(n.Message) + "\a"
}

// oscText makes s safe inside an OSC string: control characters (C0, DEL, C1), which
// would end the sequence early or be read as one of their own, become spaces.
func oscText(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

// osc777Title is oscText that also replaces ';', which in OSC 777 ends the title.
func osc777Title(s string) string { return strings.ReplaceAll(oscText(s), ";", ",") }

// noNotifier is the absence of a channel: Send does nothing.
type noNotifier struct{}

func (noNotifier) Name() string            { return NotifierNone }
func (noNotifier) Send(Notification) error { return nil }
func (noNotifier) DryRun(n Notification) string {
	return fmt.Sprintf(`    [notify:dry] (no notifier) %s — %s`, n.Subtitle, n.Message)
}

// notify sends (or, with notifications off, dry-run prints) one notification. A failed
// send is not fatal to the cycle that raised it; it goes to the debug log.
func (a *App) notify(n Notification) {
	if !a.NotifyEnabled {
		fmt.Fprintln(a.Out, a.Notifier.DryRun(n))
		return
	}
	if err := a.Notifier.Send(n); err != nil && a.Debug {
		a.appendDebug(fmt.Sprintf("--- NOTIFY FAILED (%s): %s: %v ---\n", a.Notifier.Name(), n.Subtitle, err))
	}
}

// FireNotifications iterates the derived notifications (one per changed item).
// Steady-state (empty) fires nothing.
func (a *App) FireNotifications(rm RenderModel) {
	for _, n := range rm.Notifications {
		a.notify(Notification{
			Subtitle: fmt.Sprintf("%s #%d %s", n.Emoji, n.Number, n.Message),
			Message:  n.Title,
			URL:      n.URL,
			Group:    strconv.Itoa(n.Number),
		})
	}
}

// NotifyJobNeedsInput fires an OS notification for a job that just transitioned
// into needs_input — the job is blocked waiting on the user's answer, which
// otherwise surfaces only as a mux-tab badge that requires the TUI to be in
// view. Callers must debounce this to the transition edge (only when the job's
// state just became needs_input) so a session isn't re-notified every tick
// while it sits waiting.
func (a *App) NotifyJobNeedsInput(j Job) {
	message := j.Question
	if message == "" {
		message = "waiting on your answer"
	}
	a.notify(Notification{
		Subtitle: fmt.Sprintf("⏸ #%d %s job needs input", j.Number, j.Kind),
		Message:  message,
		URL:      fmt.Sprintf("https://github.com/%s/pull/%d", a.Repo, j.Number),
		Group:    "job-" + strconv.Itoa(j.Number),
	})
}
