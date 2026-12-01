package core

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// DryRunNotifyLine builds the exact string printed under PANOPTICON_NOTIFY=0 for
// a given notifier, matching the bash `[notify:dry]` output.
func DryRunNotifyLine(notifier, subtitle, message, url, grp string) string {
	switch notifier {
	case "terminal-notifier":
		return fmt.Sprintf(`    [notify:dry] terminal-notifier -title "Panopticon" -subtitle "%s" -message "%s" -open "%s" -group "panopticon-%s"`,
			subtitle, message, url, grp)
	case "osascript":
		return fmt.Sprintf(`    [notify:dry] osascript -e 'display notification "%s" with title "Panopticon" subtitle "%s"'`,
			message, subtitle)
	default:
		return fmt.Sprintf(`    [notify:dry] (no notifier) %s — %s`, subtitle, message)
	}
}

// notify fires (or dry-run prints) a single notification.
func (a *App) notify(subtitle, message, url, grp string) {
	if !a.NotifyEnabled {
		fmt.Fprintln(a.Out, DryRunNotifyLine(a.Notifier, subtitle, message, url, grp))
		return
	}
	switch a.Notifier {
	case "terminal-notifier":
		_ = exec.Command("terminal-notifier",
			"-title", "Panopticon", "-subtitle", subtitle, "-message", message,
			"-open", url, "-group", "panopticon-"+grp).Run()
	case "osascript":
		msg := strings.ReplaceAll(message, `"`, "'")
		sub := strings.ReplaceAll(subtitle, `"`, "'")
		script := fmt.Sprintf(`display notification "%s" with title "Panopticon" subtitle "%s"`, msg, sub)
		_ = exec.Command("osascript", "-e", script).Run()
	}
}

// FireNotifications iterates the derived notifications (one per changed item).
// Steady-state (empty) fires nothing.
func (a *App) FireNotifications(rm RenderModel) {
	for _, n := range rm.Notifications {
		subtitle := fmt.Sprintf("%s #%d %s", n.Emoji, n.Number, n.Message)
		a.notify(subtitle, n.Title, n.URL, strconv.Itoa(n.Number))
	}
}

// NotifyJobNeedsInput fires an OS notification for a job that just transitioned
// into needs_input — the job is blocked waiting on the user's answer, which
// otherwise surfaces only as a mux-tab badge that requires the TUI to be in
// view. Callers must debounce this to the transition edge (only when the job's
// state just became needs_input) so a session isn't re-notified every tick
// while it sits waiting.
func (a *App) NotifyJobNeedsInput(j Job) {
	subtitle := fmt.Sprintf("⏸ #%d %s job needs input", j.Number, j.Kind)
	message := j.Question
	if message == "" {
		message = "waiting on your answer"
	}
	url := fmt.Sprintf("https://github.com/%s/pull/%d", a.Repo, j.Number)
	a.notify(subtitle, message, url, "job-"+strconv.Itoa(j.Number))
}
