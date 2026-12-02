package core

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func nowUTC() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// writeLastError stashes a diagnosable record of a gather failure (always, even
// with debug off), so a failed run is diagnosable after the fact.
func (a *App) writeLastError(ts, reason, cmd, stderr string) {
	_ = os.MkdirAll(a.Dir, 0o755)
	var b strings.Builder
	fmt.Fprintf(&b, "panopticon gh gather failure @ %s\n", ts)
	fmt.Fprintf(&b, "reason : %s\n", reason)
	fmt.Fprintf(&b, "command: %s\n\n", cmd)
	fmt.Fprintf(&b, "--- gh stderr ---\n%s\n", stderr)
	_ = os.WriteFile(a.LastErrorFile, []byte(b.String()), 0o644)
	if a.Debug {
		a.appendDebug(fmt.Sprintf("--- GATHER FAILED: %s ---\n", reason))
	}
}

// debugLogMax caps the debug log. --debug dumps every gh response, ~1MB per gather
// at ~100 PRs, so an always-on debug watch grew one to 166MB. Past the cap the log
// rotates to <log>.1 (replacing the previous one), keeping at most ~2x the cap on disk.
var debugLogMax int64 = 20 << 20

func (a *App) appendDebug(s string) {
	_ = os.MkdirAll(a.Dir, 0o755)
	if fi, err := os.Stat(a.DebugLog); err == nil && fi.Size()+int64(len(s)) > debugLogMax {
		_ = os.Rename(a.DebugLog, a.DebugLog+".1")
	}
	f, err := os.OpenFile(a.DebugLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(s)
}
