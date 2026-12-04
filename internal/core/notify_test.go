package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePath points PATH at a fresh directory holding an executable stub for each of bins,
// so auto-detection sees exactly those notifiers.
func fakePath(t *testing.T, bins ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, b := range bins {
		if err := os.WriteFile(filepath.Join(dir, b), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestResolveNotifierAuto(t *testing.T) {
	cases := []struct {
		name   string
		choice string
		inRex  bool
		bins   []string
		want   string
	}{
		{"rex terminal wins over OS notifiers", "", true, []string{"terminal-notifier", "osascript"}, NotifierRex},
		{"explicit auto in rex", "auto", true, nil, NotifierRex},
		{"outside rex prefers terminal-notifier", "", false, []string{"terminal-notifier", "osascript"}, NotifierTerminalNotifier},
		{"outside rex falls back to osascript", "", false, []string{"osascript"}, NotifierOsascript},
		{"outside rex with nothing installed", "", false, nil, NotifierNone},
		{"explicit rex outside rex", "rex", false, nil, NotifierRex},
		{"explicit terminal-notifier in rex", "terminal-notifier", true, nil, NotifierTerminalNotifier},
		{"explicit osascript in rex", "osascript", true, nil, NotifierOsascript},
		{"explicit none in rex", "none", true, []string{"terminal-notifier"}, NotifierNone},
		{"case and space are ignored", "  Rex ", false, nil, NotifierRex},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakePath(t, c.bins...)
			n, err := ResolveNotifier(c.choice, c.inRex, &bytes.Buffer{})
			if err != nil {
				t.Fatalf("ResolveNotifier(%q): %v", c.choice, err)
			}
			if n.Name() != c.want {
				t.Errorf("ResolveNotifier(%q, inRex=%v) = %s, want %s", c.choice, c.inRex, n.Name(), c.want)
			}
		})
	}
}

func TestResolveNotifierRejectsUnknown(t *testing.T) {
	n, err := ResolveNotifier("growl", true, &bytes.Buffer{})
	if err == nil || n != nil {
		t.Fatalf("want an error and no notifier, got %v, %v", n, err)
	}
	if !strings.Contains(err.Error(), `PANOPTICON_NOTIFIER="growl"`) {
		t.Errorf("error does not name the bad value: %v", err)
	}
}

func TestInRexTerminal(t *testing.T) {
	t.Setenv("REX_BLOCK", "block:1")
	if !InRexTerminal(true) {
		t.Error("REX_BLOCK + TTY: want in Rex")
	}
	if InRexTerminal(false) {
		t.Error("REX_BLOCK but stdout not a TTY (piped / cron): sequences would not reach Rex")
	}
	t.Setenv("REX_BLOCK", "")
	if InRexTerminal(true) {
		t.Error("no REX_BLOCK: not in Rex")
	}
}

// TestNewAppNotifier: NewApp resolves PANOPTICON_NOTIFIER, and an unknown value leaves a
// working (silent) notifier plus the error main refuses to start on.
func TestNewAppNotifier(t *testing.T) {
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("REX_BLOCK", "block:1")
	fakePath(t, "terminal-notifier")

	t.Setenv("PANOPTICON_NOTIFIER", "")
	if a := NewApp(true, false); a.NotifierErr != nil || a.Notifier.Name() != NotifierRex {
		t.Errorf("Rex TTY, auto: got %s, %v", a.Notifier.Name(), a.NotifierErr)
	}
	if a := NewApp(false, false); a.Notifier.Name() != NotifierTerminalNotifier {
		t.Errorf("non-TTY, auto: got %s", a.Notifier.Name())
	}

	t.Setenv("PANOPTICON_NOTIFIER", "bogus")
	a := NewApp(true, false)
	if a.NotifierErr == nil {
		t.Fatal("bogus PANOPTICON_NOTIFIER: want NotifierErr")
	}
	if a.Notifier == nil || a.Notifier.Name() != NotifierNone {
		t.Errorf("bogus PANOPTICON_NOTIFIER: want the none notifier, got %v", a.Notifier)
	}
}

func TestRexNotifySequence(t *testing.T) {
	got := RexNotifySequence(Notification{Subtitle: "✅ #12 approved", Message: "[ABC-1] Fix; the thing", URL: "u", Group: "12"})
	want := "\x1b]777;notify;✅ #12 approved;[ABC-1] Fix; the thing\a"
	if got != want {
		t.Errorf("sequence:\n got %q\nwant %q", got, want)
	}
}

// TestRexNotifySequenceSanitizes: text from PR titles and job questions can't end the
// OSC early (BEL, ESC \, C1 ST), smuggle another sequence in (ESC), or split the title
// (';'), and newlines don't break the single-line OSC.
func TestRexNotifySequenceSanitizes(t *testing.T) {
	got := RexNotifySequence(Notification{
		Subtitle: "#1 a;b\x07c",
		Message:  "line1\nline2\x1b]0;pwned\x07\x1b\\\u009cend\x7f",
	})
	// ';' is replaced only in the title: in the body it is just text.
	want := "\x1b]777;notify;#1 a,b c;line1 line2 ]0;pwned  \\ end \a"
	if got != want {
		t.Errorf("sequence:\n got %q\nwant %q", got, want)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]777;"), "\a")
	for _, r := range body {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			t.Errorf("control character %U survived in %q", r, got)
		}
	}
}

// TestFireNotificationsRex: with notifications on, each derived notification goes to the
// Rex terminal as its own OSC 777 sequence, and nothing is printed to Out.
func TestFireNotificationsRex(t *testing.T) {
	var tty, out bytes.Buffer
	a := &App{Out: &out, Notifier: &RexNotifier{W: &tty}, NotifyEnabled: true}
	a.FireNotifications(RenderModel{Notifications: []Notif{
		{Emoji: "🆕", Number: 5, Title: "New thing", URL: "u5", Message: "opened"},
		{Emoji: "✅", Number: 6, Title: "Other", URL: "u6", Message: "approved"},
	}})
	want := "\x1b]777;notify;🆕 #5 opened;New thing\a\x1b]777;notify;✅ #6 approved;Other\a"
	if tty.String() != want {
		t.Errorf("tty:\n got %q\nwant %q", tty.String(), want)
	}
	if out.Len() != 0 {
		t.Errorf("Out should stay empty when sending, got %q", out.String())
	}
}

// TestNotifyDisabledRexDryRuns: with notifications off, the Rex channel writes nothing to
// the terminal and the dry-run line goes to Out, as for the other channels.
func TestNotifyDisabledRexDryRuns(t *testing.T) {
	var tty, out bytes.Buffer
	a := &App{Out: &out, Notifier: &RexNotifier{W: &tty}, NotifyEnabled: false, Repo: "acme/widgets"}
	a.NotifyJobNeedsInput(Job{Number: 42, Kind: "rebase", Question: "keep it?"})
	if tty.Len() != 0 {
		t.Errorf("tty should be untouched, got %q", tty.String())
	}
	if !strings.Contains(out.String(), `rex OSC 777 title "⏸ #42 rebase job needs input" body "keep it?"`) {
		t.Errorf("dry-run line: %q", out.String())
	}
}

func TestNotifyEnqueuedRex(t *testing.T) {
	var tty bytes.Buffer
	a := &App{Out: &bytes.Buffer{}, Notifier: &RexNotifier{W: &tty}, NotifyEnabled: true}
	a.NotifyEnqueued(QueueCandidate{Number: 7, Title: "Ship it", URL: "u"}, errors.New("nope"))
	if want := "\x1b]777;notify;⚠️ #7 could not join the merge queue;Ship it\a"; tty.String() != want {
		t.Errorf("tty:\n got %q\nwant %q", tty.String(), want)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("tty gone") }

// TestNotifySendFailureIsLogged: a channel that fails doesn't stop the cycle, and with
// --debug the failure is in the debug log.
func TestNotifySendFailureIsLogged(t *testing.T) {
	dir := t.TempDir()
	a := &App{Dir: dir, DebugLog: filepath.Join(dir, "debug.log"), Out: &bytes.Buffer{},
		Notifier: &RexNotifier{W: failingWriter{}}, NotifyEnabled: true, Debug: true}
	a.FireNotifications(RenderModel{Notifications: []Notif{{Emoji: "🆕", Number: 5, Title: "T", Message: "opened"}}})
	log, err := os.ReadFile(a.DebugLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "NOTIFY FAILED (rex): 🆕 #5 opened: tty gone") {
		t.Errorf("debug log: %q", log)
	}
}
