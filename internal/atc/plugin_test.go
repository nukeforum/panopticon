package atc

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// plug configures plugins on a fixture, as the settings file would.
func plug(t *testing.T, e *Env, plugins ...Plugin) {
	t.Helper()
	e.Plugins = plugins
	p, err := compilePatterns(e)
	if err != nil {
		t.Fatal(err)
	}
	e.patterns = p
}

var simPlugin = Plugin{Name: "sim", Match: `\bsimtool\s+(setup|start)\b`, Command: []string{"~/bin/sim-plugin", "--strict"}}

// simFixture is a machine with the sim plugin configured, answering with answer.
func simFixture(t *testing.T, answer string) (*Env, *machine, string) {
	e, w := fixture(t)
	plug(t, e, simPlugin)
	program := filepath.Join(e.Home, "bin", "sim-plugin")
	w.plugins = map[string]string{program: answer}
	return e, w, program
}

func TestPluginIsAskedOnlyAboutCommandsItMatches(t *testing.T) {
	e, w, _ := simFixture(t, `{}`)
	for _, command := range []string{"ls", "echo simtool setup is slow | cat", "simtool logs", "grep simtool notes.txt"} {
		if reason := bash(t, e, "sess-1", command, e.Home); reason != "" {
			t.Errorf("%q is not refused: %s", command, reason)
		}
	}
	// "echo simtool setup" does match the pattern: what a pattern matches is the
	// settings' business. The three others must not start the plugin.
	if len(w.asked) != 1 {
		t.Errorf("the plugin runs once, for the one command its pattern matches: %q", w.asked)
	}
}

func TestPluginRequestSaysWhatIsBeingRun(t *testing.T) {
	e, w, _ := simFixture(t, `{}`)
	bash(t, e, "sess-2", "simtool setup --config a.yaml", "/somewhere/else")
	if len(w.asked) != 1 {
		t.Fatalf("the plugin is asked once: %q", w.asked)
	}
	var request map[string]any
	if err := json.Unmarshal([]byte(w.asked[0]), &request); err != nil {
		t.Fatalf("the request is JSON: %v", err)
	}
	want := map[string]any{"version": float64(1), "plugin": "sim", "session": "sess-2", "command": "simtool setup --config a.yaml",
		"script": "", "cwd": "/somewhere/else", "state_dir": e.Dir, "atc": e.Command}
	for key, value := range want {
		if request[key] != value {
			t.Errorf("request[%q] = %v, want %v", key, request[key], value)
		}
	}
	if len(request) != len(want) {
		t.Errorf("the request has exactly the documented keys: %v", request)
	}
}

func TestPluginSeesWhatAScriptRuns(t *testing.T) {
	e, w, _ := simFixture(t, `{"deny": "too many"}`)
	scripts := filepath.Join(e.Home, "scripts")
	write(t, filepath.Join(scripts, "all.sh"), "simtool setup --config a.yaml\nsimtool setup --config b.yaml\n")
	write(t, filepath.Join(scripts, "plain.sh"), "echo hello\n")
	if reason := bash(t, e, "sess-1", "zsh "+scripts+"/plain.sh", e.Home); reason != "" || len(w.asked) != 0 {
		t.Errorf("a script that runs nothing the plugin matches is not its business: %q %q", reason, w.asked)
	}
	if reason := bash(t, e, "sess-1", "zsh "+scripts+"/all.sh", e.Home); !strings.Contains(reason, "too many") {
		t.Fatalf("a command hidden in a script is still the plugin's to refuse: %q", reason)
	}
	var request map[string]string
	_ = json.Unmarshal([]byte(w.asked[0]), &request)
	if !strings.Contains(request["script"], "simtool setup --config b.yaml") || strings.Contains(request["command"], "simtool") {
		t.Errorf("the request carries the script's text beside the command: %v", request)
	}
}

func TestPluginRefusal(t *testing.T) {
	e, w, _ := simFixture(t, `{"deny": "that would start 12 emulators.", "resources": ["emulator-5554"]}`)
	w.devices = []string{"emulator-5554"}
	reason := bash(t, e, "sess-1", "simtool setup --config a.yaml", e.Home)
	if reason != "ATC: that would start 12 emulators." {
		t.Fatalf("the session is told the plugin's reason: %q", reason)
	}
	if log := events(t, e); !strings.Contains(log, `"event": "deny", "worktree": "plugin:sim", "session": "s1"`) {
		t.Errorf("the refusal is in the event log under the plugin's name: %s", log)
	}
	if reason := bash(t, e, "sess-2", "adb -s emulator-5554 install app.apk", e.Home); reason != "" {
		t.Errorf("a refused command takes nothing: %s", reason)
	}
}

func TestPluginResourcesAreLeasedLikeAnyOther(t *testing.T) {
	e, w, _ := simFixture(t, `{"resources": ["emulator-5554", "emulator-5556"], "what": "running a simulation"}`)
	w.devices = []string{"emulator-5554", "emulator-5556", "emulator-5558"}
	if reason := bash(t, e, "sess-1", "simtool start --config a.yaml", e.Home); reason != "" {
		t.Fatalf("free emulators are the plugin's command's to take: %s", reason)
	}
	for _, serial := range []string{"emulator-5554", "emulator-5556"} {
		if reason := bash(t, e, "sess-2", "adb -s "+serial+" install app.apk", e.Home); !strings.Contains(reason, "held by 's1'") {
			t.Errorf("%s is held by the session that ran the plugin's command: %q", serial, reason)
		}
	}
	if reason := bash(t, e, "sess-2", "adb -s emulator-5558 install app.apk", e.Home); reason != "" {
		t.Errorf("an emulator the plugin did not name is untouched: %s", reason)
	}
	// The other way round: the plugin's command is refused an emulator someone holds.
	reason := bash(t, e, "sess-3", "simtool start --config a.yaml", e.Home)
	if !strings.Contains(reason, "held by 's1'") || !strings.Contains(reason, "ticket t-") {
		t.Fatalf("a held resource refuses the plugin's command and queues it: %q", reason)
	}
	if log := events(t, e); !strings.Contains(log, `"what": "running a simulation"`) {
		t.Errorf("the refusal says what the plugin said the command does: %s", log)
	}
}

func TestPluginCanNameAWorktreeByAPathInside(t *testing.T) {
	e, w, program := simFixture(t, "")
	alpha := worktree(e, "alpha")
	w.plugins[program] = `{"resources": ["` + alpha + `/build/out.apk", "/nowhere/at/all"]}`
	if reason := bash(t, e, "sess-1", "simtool setup --config a.yaml", e.Home); reason != "" {
		t.Fatalf("allowed: %s", reason)
	}
	if reason := edit(t, e, "sess-2", alpha); !strings.Contains(reason, "held by 's1'") {
		t.Errorf("the worktree the path is in is leased: %q", reason)
	}
	if log := events(t, e); !strings.Contains(log, `"event": "plugin-error"`) || !strings.Contains(log, "/nowhere/at/all") {
		t.Errorf("a resource ATC cannot place is reported, not silently dropped: %s", log)
	}
}

func TestPluginNotesReachTheSession(t *testing.T) {
	e, w, program := simFixture(t, `{"notes": ["two of them are not needed.", "the saved setup is old."]}`)
	_, note := call(t, e, "sess-1", "Bash", map[string]any{"command": "simtool setup --config a.yaml"}, e.Home)
	if note != "two of them are not needed. the saved setup is old." {
		t.Errorf("notes come with an allowed command that takes nothing: %q", note)
	}
	w.devices = []string{"emulator-5554"}
	w.plugins[program] = `{"resources": ["emulator-5554"], "notes": ["one screen."]}`
	_, note = call(t, e, "sess-1", "Bash", map[string]any{"command": "simtool start --config a.yaml"}, e.Home)
	if !strings.Contains(note, "one screen.") {
		t.Errorf("and with one that takes a resource: %q", note)
	}
}

func TestPluginThatFailsIsIgnored(t *testing.T) {
	for name, answer := range map[string]string{"cannot run": "!", "silent": "", "not JSON": "Traceback (most recent call last):", "blank": " \n"} {
		e, w, _ := simFixture(t, answer)
		w.devices = []string{"emulator-5554"}
		if reason := bash(t, e, "sess-1", "simtool setup --config a.yaml", e.Home); reason != "" {
			t.Errorf("%s: a broken plugin must not stop a session: %s", name, reason)
		}
		if log := events(t, e); !strings.Contains(log, `"event": "plugin-error", "plugin": "sim"`) {
			t.Errorf("%s: the failure is in the event log: %s", name, log)
		}
	}
}

func TestSecondPluginIsNotAskedAfterARefusal(t *testing.T) {
	e, w := fixture(t)
	plug(t, e, Plugin{Name: "first", Match: "simtool", Command: []string{"first"}},
		Plugin{Name: "second", Match: "simtool", Command: []string{"second"}})
	w.plugins = map[string]string{"first": `{"notes": ["from the first."]}`, "second": `{"notes": ["from the second."]}`}
	_, note := call(t, e, "sess-1", "Bash", map[string]any{"command": "simtool x"}, e.Home)
	if note != "from the first. from the second." {
		t.Errorf("every matching plugin is asked, in order: %q", note)
	}
	w.plugins["first"], w.asked = `{"deny": "no."}`, nil
	if reason := bash(t, e, "sess-1", "simtool x", e.Home); reason != "ATC: no." || len(w.asked) != 1 {
		t.Errorf("the first refusal ends it: %q, asked %d", reason, len(w.asked))
	}
}

func TestPluginSettingsAreChecked(t *testing.T) {
	e, _ := fixture(t)
	for name, plugin := range map[string]Plugin{
		"no name":     {Match: "x", Command: []string{"p"}},
		"no command":  {Name: "p", Match: "x"},
		"no pattern":  {Name: "p", Command: []string{"p"}},
		"bad pattern": {Name: "p", Match: "(", Command: []string{"p"}},
	} {
		e.Plugins = []Plugin{plugin}
		if _, err := compilePatterns(e); err == nil {
			t.Errorf("%s: a plugin that could never work is an error when the settings are read", name)
		}
	}
}
