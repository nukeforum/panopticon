package atc

import (
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The services under launchd: `panopticon atc serve` started at login and restarted if
// it dies, so the tuner, the recycler and the disk monitor outlive a reboot.

// ServiceLabel names the launchd job.
const ServiceLabel = "com.panopticon.atc"

func (e *Env) servicePlistPath() string {
	return filepath.Join(e.Home, "Library", "LaunchAgents", ServiceLabel+".plist")
}

func (e *Env) serviceLogPath() string { return e.path("serve.log") }

// servicePlist is the launchd job for binary. launchd starts jobs with a bare PATH, and
// the services call adb, so the caller's PATH is carried over, along with ATC's own
// location settings when they are set.
//
// The recycler restarts emulators, which then run as this job's children and inherit
// how launchd treats it. So the job is Interactive (a Background job's emulator runs at
// background priority and takes minutes to boot), and its process group is abandoned
// when the job stops (or stopping the services would kill every emulator they restarted).
func (e *Env) servicePlist(binary string) string {
	text := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	env := ""
	for _, name := range []string{"PATH", "ATC_DIR", "ATC_CONFIG", "ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if value := os.Getenv(name); value != "" {
			env += fmt.Sprintf("\t\t<key>%s</key>\n\t\t<string>%s</string>\n", name, text(value))
		}
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>atc</string>
		<string>serve</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
%s	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, ServiceLabel, text(binary), env, text(e.serviceLogPath()), text(e.serviceLogPath()))
}

// Service installs, removes or reports the launchd job. It returns the exit status.
func (e *Env) Service(out io.Writer, action string) (int, error) {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	path := e.servicePlistPath()
	switch action {
	case "install":
		binary, err := os.Executable()
		if err != nil {
			return 1, err
		}
		if err := writeFile(path, []byte(e.servicePlist(binary))); err != nil {
			return 1, err
		}
		// Replace a job already loaded from an older plist; it is not an error if none is.
		_, _ = e.Run(30*time.Second, "launchctl", "bootout", domain+"/"+ServiceLabel)
		if _, err := e.Check(30*time.Second, "launchctl", "bootstrap", domain, path); err != nil {
			return 1, err
		}
		fmt.Fprintf(out, "Installed %s\nIt runs `%s atc serve` now and at every login; its output goes to %s\n", path, binary, e.serviceLogPath())
		return e.Service(out, "status")
	case "uninstall":
		_, _ = e.Run(30*time.Second, "launchctl", "bootout", domain+"/"+ServiceLabel)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return 1, err
		}
		fmt.Fprintf(out, "Removed %s; the services are stopped.\n", path)
		return 0, nil
	case "status", "":
		if _, err := os.Stat(path); err != nil {
			fmt.Fprintf(out, "The ATC services are not installed (`%s service install`).\n", e.Command)
			return 1, nil
		}
		listing, _ := e.Run(30*time.Second, "launchctl", "print", domain+"/"+ServiceLabel)
		for _, line := range strings.Split(listing, "\n") {
			if field := strings.TrimSpace(line); strings.HasPrefix(field, "state = ") || strings.HasPrefix(field, "pid = ") {
				fmt.Fprintln(out, field)
				status := 0
				if strings.HasPrefix(field, "state = ") && field != "state = running" {
					status = 1
				}
				if strings.HasPrefix(field, "state = ") {
					return status, nil
				}
			}
		}
		fmt.Fprintf(out, "%s is installed but launchd has not loaded it.\n", path)
		return 1, nil
	}
	return 1, fmt.Errorf("service: expected install, uninstall or status, not %q", action)
}
