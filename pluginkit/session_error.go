package pluginkit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// WriteSessionError stashes a session whose status could not be parsed to dir/file: the
// status file as written and the session's full stdout. label names the session in the
// record ("job #12", "jira #12").
func WriteSessionError(dir, file, label, raw, statusFile string) {
	_ = os.MkdirAll(dir, 0o755)
	sf := "<none>"
	if b, e := os.ReadFile(statusFile); e == nil {
		sf = string(b)
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "panopticon %s session-status parse failure @ %s\n\n", label, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&buf, "--- status file (%s) ---\n%s\n\n", statusFile, sf)
	fmt.Fprintf(&buf, "--- raw session stdout (untruncated) ---\n%s\n", raw)
	_ = os.WriteFile(filepath.Join(dir, file), []byte(buf.String()), 0o644)
}
