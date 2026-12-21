package atc

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Plugins let a machine teach ATC about a tool without ATC knowing the tool. A plugin is
// a program outside this one, named in the settings with a pattern for the commands it
// wants to see. When a session's command matches, the hook runs the plugin with a
// request and acts on its answer: refuse the command, or treat it as using resources
// that then go through the same leases and queues as any other.
//
// The request is one JSON object, passed as the plugin's last argument:
//
//	{"version": 1, "plugin": "<name>", "session": "<id>", "command": "<the command>",
//	 "script": "<text of the scripts it runs, or empty>", "cwd": "<directory>",
//	 "state_dir": "<ATC's state directory>", "atc": "<how to run ATC>"}
//
// The answer is one JSON object on standard output; every key is optional:
//
//	{"deny": "<why the command must not run>",
//	 "resources": ["emulator-5554", "/path/inside/a/worktree"],
//	 "what": "<what the command does to them, for messages>",
//	 "notes": ["<something the session should be told>"]}
//
// A plugin that fails, times out or prints something else is logged and ignored: like
// the rest of the hook, plugins fail open.

// Plugin is one entry of the settings' plugins list.
type Plugin struct {
	Name string `json:"name"`
	// Match is a regular expression tried against the command and the scripts it runs.
	// The plugin is only started for a command that matches.
	Match string `json:"match"`
	// Command is the program and its arguments; the request is appended. A leading ~/ in
	// any of them is the home folder.
	Command []string `json:"command"`
	// TimeoutSeconds: how long the hook waits for the answer. 0 means 10.
	TimeoutSeconds float64 `json:"timeout_seconds"`
}

// pluginVersion is the request format's version.
const pluginVersion = 1

type pluginAnswer struct {
	Deny      string   `json:"deny"`
	Resources []string `json:"resources"`
	What      string   `json:"what"`
	Notes     []string `json:"notes"`
}

// pluginVerdict is what the plugins, taken together, said about one command.
type pluginVerdict struct {
	deny    string // the refusal, or ""
	denier  string // the plugin that refused
	targets keyed  // resources the command uses
	what    string
	notes   []string
}

func compilePlugins(plugins []Plugin) ([]*regexp.Regexp, error) {
	matches := make([]*regexp.Regexp, len(plugins))
	for i, plugin := range plugins {
		if plugin.Name == "" || len(plugin.Command) == 0 {
			return nil, fmt.Errorf("plugins[%d]: a plugin needs a name and a command", i)
		}
		match, err := regexp.Compile(plugin.Match)
		if err != nil || plugin.Match == "" {
			return nil, fmt.Errorf("plugins[%d] (%s): match: %v", i, plugin.Name, err)
		}
		matches[i] = match
	}
	return matches, nil
}

// consult asks each plugin whose pattern matches the command. The first refusal wins
// and ends the asking; otherwise the resources and notes add up.
func (e *Env) consult(session, command, cwd string) pluginVerdict {
	var verdict pluginVerdict
	if len(e.Plugins) == 0 {
		return verdict
	}
	script := ""
	if runsScript(command) != "" {
		script = e.nestedScripts(command, cwd, 2)
	}
	for i, plugin := range e.Plugins {
		if !e.patterns.plugins[i].MatchString(command) && !e.patterns.plugins[i].MatchString(script) {
			continue
		}
		answer, err := e.ask(plugin, session, command, script, cwd)
		if err != nil {
			_ = e.logEvent("plugin-error", F("plugin", plugin.Name), F("error", err.Error()))
			continue
		}
		if answer.Deny != "" {
			verdict.deny, verdict.denier = answer.Deny, plugin.Name
			return verdict
		}
		for _, resource := range answer.Resources {
			switch {
			case isDevice(resource):
				verdict.targets.set(resource, "")
			default:
				found := e.worktreeKeys(resource)
				if found.empty() {
					_ = e.logEvent("plugin-error", F("plugin", plugin.Name),
						F("error", "not an emulator serial, a simulator identifier or a path in a worktree: "+resource))
				}
				for _, key := range found.keys {
					verdict.targets.set(key, found.dirs[key])
				}
			}
		}
		if verdict.what == "" {
			verdict.what = answer.What
		}
		verdict.notes = append(verdict.notes, answer.Notes...)
	}
	return verdict
}

func (e *Env) ask(plugin Plugin, session, command, script, cwd string) (pluginAnswer, error) {
	var answer pluginAnswer
	request := encode(Dict{"version": pluginVersion, "plugin": plugin.Name, "session": session, "command": command,
		"script": script, "cwd": strings.TrimRight(cwd, "/"), "state_dir": e.Dir, "atc": e.Command}, false)
	argv := make([]string, 0, len(plugin.Command)+1)
	for _, word := range plugin.Command {
		argv = append(argv, e.expandHome(word))
	}
	seconds := plugin.TimeoutSeconds
	if seconds <= 0 {
		seconds = 10
	}
	out, err := e.Run(time.Duration(seconds*float64(time.Second)), append(argv, string(request))...)
	if err != nil {
		return answer, err
	}
	if err := json.NewDecoder(strings.NewReader(out)).Decode(&answer); err != nil {
		return answer, fmt.Errorf("answer is not a JSON object: %w", err)
	}
	return answer, nil
}
