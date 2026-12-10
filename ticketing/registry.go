package ticketing

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

var (
	registryMu sync.Mutex
	registry   = map[string]func() Provider{}
)

// Register makes a compiled-in provider available under its Name. Call it from an init
// function; a second provider with the same name panics, as does one named like a choice
// (Off, Exec).
func Register(factory func() Provider) {
	name := factory().Name()
	registryMu.Lock()
	defer registryMu.Unlock()
	if name == "" || name == Off || name == Exec {
		panic(fmt.Sprintf("ticketing: a provider can't be named %q", name))
	}
	if _, dup := registry[name]; dup {
		panic("ticketing: provider registered twice: " + name)
	}
	registry[name] = factory
}

// Registered lists the compiled-in providers' names, sorted.
func Registered() []string {
	registryMu.Lock()
	defer registryMu.Unlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func lookup(name string) (func() Provider, bool) {
	registryMu.Lock()
	defer registryMu.Unlock()
	f, ok := registry[name]
	return f, ok
}

// The choices that are not a compiled-in provider's name.
const (
	Off  = "off"  // no ticketing provider
	Exec = "exec" // the side-loaded program, Spec.Exec
)

// Spec is config.json's ticketing object.
type Spec struct {
	// Provider is the active choice: Off, a compiled-in provider's name, or Exec. Unset
	// means the default (Default).
	Provider string `json:"provider,omitempty"`
	// Exec is the side-loaded provider's program and arguments. A leading ~/ in any of
	// them is the home folder.
	Exec []string `json:"exec,omitempty"`
	// Options holds each provider's own configuration, by provider name, verbatim.
	Options map[string]json.RawMessage `json:"options,omitempty"`
}

// Choices are the values the active choice may take, in the order the settings screen
// steps through them: Off, each compiled-in provider, then Exec if a program is set.
func (s Spec) Choices() []string {
	out := append([]string{Off}, Registered()...)
	if len(s.Exec) > 0 {
		out = append(out, Exec)
	}
	return out
}

// Default is the choice an unset Provider means: compile time wins, so the first
// compiled-in provider; else the side-loaded one, if a program is set; else Off.
func (s Spec) Default() string {
	if r := Registered(); len(r) > 0 {
		return r[0]
	}
	if len(s.Exec) > 0 {
		return Exec
	}
	return Off
}

// Active is the choice in effect: Provider, or Default when it is unset. A Provider that
// names no available choice is returned as it is, for Start to refuse with a reason.
func (s Spec) Active() string {
	if s.Provider == "" {
		return s.Default()
	}
	return s.Provider
}

// Start creates, opens and returns the provider for choice (nil for Off). env is filled
// in with the provider's Options and Self. selfPath is the panopticon binary: a
// compiled-in provider's Commander runs as `selfPath __ticketing <name> <args>`
// (RunCommand). A provider that fails to open is closed and its error returned.
func Start(choice string, spec Spec, env Env, selfPath string) (Provider, error) {
	var p Provider
	switch choice {
	case Off:
		return nil, nil
	case Exec:
		if len(spec.Exec) == 0 {
			return nil, fmt.Errorf("ticketing: the exec choice needs ticketing.exec in config.json")
		}
		argv := expandHomeAll(spec.Exec)
		rp, err := startExec(argv, filepath.Join(env.StateDir, "ticketing-exec.log"))
		if err != nil {
			return nil, err
		}
		p, env.Self = rp, argv
	default:
		factory, ok := lookup(choice)
		if !ok {
			return nil, fmt.Errorf("ticketing: no provider %q in this build (choices: %s)", choice, strings.Join(spec.Choices(), ", "))
		}
		p = factory()
		env.Self = []string{selfPath, HiddenCommand, choice}
	}
	env.Options = spec.Options[p.Name()]
	if err := p.Open(env); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("%s: %w", p.Title(), err)
	}
	return p, nil
}

// HiddenCommand is panopticon's hidden mode that runs a compiled-in provider's Commander.
const HiddenCommand = "__ticketing"

// RunCommand runs the Commander of the compiled-in provider name with args: the body of
// `panopticon __ticketing <name> <args>`.
func RunCommand(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	factory, ok := lookup(name)
	if !ok {
		fmt.Fprintf(stderr, "panopticon: no ticketing provider %q in this build\n", name)
		return 2
	}
	c, ok := factory().(Commander)
	if !ok {
		fmt.Fprintf(stderr, "panopticon: ticketing provider %q has no commands\n", name)
		return 2
	}
	return c.Command(args, stdin, stdout, stderr)
}

func expandHomeAll(argv []string) []string {
	home, _ := os.UserHomeDir()
	out := make([]string, len(argv))
	for i, a := range argv {
		if strings.HasPrefix(a, "~/") && home != "" {
			a = filepath.Join(home, a[2:])
		}
		out[i] = a
	}
	return out
}
