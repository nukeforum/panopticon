//go:build atcsim

package atc

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A simulated machine, compiled only into test binaries (-tags atcsim). The equivalence
// harness writes the machine's state to the file named by $ATC_SIM before each command
// and reads back what the command did to it. It mirrors the fake machine the harness
// gives the original implementation, so both can be driven through the same sequence.

type simEmulator struct {
	Serial  string  `json:"serial"`
	PID     int     `json:"pid"`
	AVD     string  `json:"avd"`
	Started float64 `json:"started"`
	MB      int     `json:"mb"`
}

type simBuild struct {
	Dir     string  `json:"dir"`
	PID     int     `json:"pid"`
	Started float64 `json:"started"`
}

type simWorld struct {
	path      string
	Time      float64       `json:"now"`
	Budget    float64       `json:"budget"`
	Builds    []simBuild    `json:"builds"`
	Emulators []simEmulator `json:"emulators"`
	Waiters   []string      `json:"waiters"`
	Dead      []int         `json:"dead"`
	Counter   int           `json:"counter"`
	Recorded  [][]any       `json:"recorded"`
	TimedOut  bool          `json:"timed_out"`
	slept     float64
}

func init() {
	simulated = func() World {
		path := os.Getenv("ATC_SIM")
		if path == "" {
			return nil
		}
		w := &simWorld{path: path}
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, w)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "atc sim:", err)
			os.Exit(98)
		}
		w.Recorded = [][]any{}
		leaving = w.flush
		return w
	}
}

func (w *simWorld) flush() {
	data, _ := json.Marshal(w)
	_ = os.WriteFile(w.path, data, 0o644)
}

func (w *simWorld) HomeDir() string { return os.Getenv("HOME") }
func (w *simWorld) Now() float64    { return w.Time }

func (w *simWorld) Sleep(seconds float64) {
	w.Time += seconds
	w.slept += seconds
	if w.slept > w.Budget {
		w.TimedOut = true
		w.flush()
		os.Exit(97)
	}
}

func (w *simWorld) dead(pid int) bool {
	for _, d := range w.Dead {
		if d == pid {
			return true
		}
	}
	return false
}

func simElapsed(seconds float64) string {
	s := int(seconds)
	days, rest := s/86400, s%86400
	hours, rest := rest/3600, rest%3600
	text := fmt.Sprintf("%02d:%02d", rest/60, rest%60)
	if hours != 0 || days != 0 {
		text = fmt.Sprintf("%02d:%s", hours, text)
	}
	if days != 0 {
		return fmt.Sprintf("%d-%s", days, text)
	}
	return text
}

func (w *simWorld) processes(withTimes bool) string {
	type row struct {
		pid     int
		started float64
		command string
	}
	var rows []row
	builds := append([]simBuild(nil), w.Builds...)
	sort.Slice(builds, func(i, j int) bool { return builds[i].Dir < builds[j].Dir })
	for _, b := range builds {
		rows = append(rows, row{b.PID, b.Started, "/usr/bin/java -Xmx64m -jar " + b.Dir + "/gradle/wrapper/gradle-wrapper.jar assembleDebug"})
	}
	for _, emu := range w.sortedEmulators() {
		if !w.dead(emu.PID) {
			rows = append(rows, row{emu.PID, emu.Started, "/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd " + emu.AVD +
				" -port " + emu.Serial[len(emu.Serial)-4:] + " -no-snapshot-save"})
		}
	}
	waiters := append([]string(nil), w.Waiters...)
	sort.Strings(waiters)
	for _, ticket := range waiters {
		rows = append(rows, row{7000, w.Time - 30, "python3 -I /somewhere/atc.py wait " + ticket})
	}
	out := ""
	for _, r := range rows {
		if withTimes {
			out += fmt.Sprintf("%d %s %s\n", r.pid, simElapsed(w.Time-r.started), r.command)
		} else {
			out += r.command + "\n"
		}
	}
	return out
}

func (w *simWorld) sortedEmulators() []simEmulator {
	emulators := append([]simEmulator(nil), w.Emulators...)
	sort.Slice(emulators, func(i, j int) bool { return emulators[i].Serial < emulators[j].Serial })
	return emulators
}

func (w *simWorld) Stream(timeout time.Duration, line func(string), argv ...string) error {
	out, err := w.Run(timeout, argv...)
	for _, text := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		line(text)
	}
	return err
}

func (w *simWorld) Run(_ time.Duration, argv ...string) (string, error) {
	is := func(want ...string) bool {
		if len(argv) != len(want) {
			return false
		}
		for i := range want {
			if argv[i] != want[i] {
				return false
			}
		}
		return true
	}
	switch {
	case is("ps", "-axo", "pid=,etime=,command="):
		return w.processes(true), nil
	case is("ps", "-axo", "command="):
		return w.processes(false), nil
	case is("adb", "devices"):
		out := "List of devices attached\n"
		for _, emu := range w.sortedEmulators() {
			if !w.dead(emu.PID) {
				out += emu.Serial + "\tdevice\n"
			}
		}
		return out, nil
	case len(argv) > 3 && argv[0] == "adb" && argv[1] == "-s":
		for _, emu := range w.Emulators {
			if emu.Serial != argv[2] {
				continue
			}
			rest := argv[3:]
			switch {
			case len(rest) == 3 && rest[0] == "emu" && rest[1] == "avd" && rest[2] == "name":
				return emu.AVD + "\nOK\n", nil
			case len(rest) == 2 && rest[0] == "emu" && rest[1] == "kill":
				w.Dead = append(w.Dead, emu.PID)
				return "OK\n", nil
			case len(rest) == 3 && rest[0] == "shell" && rest[1] == "getprop" && rest[2] == "sys.boot_completed":
				return "1\n", nil
			}
		}
	case len(argv) > 4 && argv[0] == "top":
		for _, emu := range w.Emulators {
			if strconv.Itoa(emu.PID) == argv[4] {
				return fmt.Sprintf("Processes: 1\n\nMEM\n%dM\n", emu.MB), nil
			}
		}
	}
	return "", fmt.Errorf("unexpected command %v", argv)
}

func (w *simWorld) Start(argv []string, logPath string) error {
	// The original opens the log before launching, so the file exists afterwards.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	f.Close()
	w.Recorded = append(w.Recorded, []any{"launch", argv})
	return nil
}

func (w *simWorld) Alive(pid int) bool { return !w.dead(pid) }

// The original knew nothing of disk space; the simulated machine always has plenty.
func (w *simWorld) DiskSpace(string) (free, total uint64) { return 1 << 40, 1 << 41 }

func (w *simWorld) Signal(pid int, signal int) {
	w.Recorded = append(w.Recorded, []any{"signal", pid, signal})
	w.Dead = append(w.Dead, pid)
}

func (w *simWorld) Random(n int) []byte {
	w.Counter++
	b := make([]byte, n)
	for i, v := n-1, w.Counter; i >= 0; i, v = i-1, v>>8 {
		b[i] = byte(v)
	}
	return b
}
