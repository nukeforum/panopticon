package atc

import (
	"path/filepath"
	"strings"
	"testing"
)

const drives = "adb -s $D shell input tap 1 2\n"

func TestAScriptThatDrivesAnEmulatorTakesItsLease(t *testing.T) {
	cases := map[string]struct {
		files   map[string]string
		command string
	}{
		"python, the serial inside it": {map[string]string{"drive.py": "S = 'emulator-5556'\nsubprocess.run(['adb', '-s', S, 'shell', 'input', 'tap', '1', '2'])\n"},
			"python3 -I ~/w/drive.py out"},
		"python, through a helper of its own": {map[string]string{"drive.py": "S = 'emulator-5556'\ndef adb(*a): return run(['adb', '-s', S, *a])\nadb('shell', 'input', 'tap', '1', '2')\n"},
			"cd ~/w && python3 drive.py"},
		"shell, the serial inside it": {map[string]string{"all.sh": "D=emulator-5556\n" + drives}, "bash ~/w/all.sh"},
		"shell, the serial in a file it reads": {map[string]string{"all.sh": ". ~/w/lib.sh\n" + drives, "lib.sh": "D=emulator-5556\n"},
			"bash ~/w/all.sh"},
		"the serial an argument":                        {map[string]string{"rep.sh": "D=$1\n" + drives}, "bash ~/w/rep.sh emulator-5556 dev"},
		"an argument, not the one it is for by default": {map[string]string{"rep.sh": "D=${1:-emulator-5558}\n" + drives}, "bash ~/w/rep.sh emulator-5556"},
		"the serial in the environment":                 {map[string]string{"rep.sh": "D=${DEV:-emulator-5558}\n" + drives}, "DEV=emulator-5556 bash ~/w/rep.sh"},
		"only its default":                              {map[string]string{"rep.sh": "D=${1:-emulator-5556}\n" + drives}, "bash ~/w/rep.sh"},
		"in a function, the folder a variable":          {map[string]string{"rep.sh": "D=$1\n" + drives}, "W=~/w; r(){ bash $W/rep.sh emulator-5556 </dev/null; }; r"},
		"an argument in a variable":                     {map[string]string{"rep.sh": "D=$1\n" + drives}, "A=emulator-5558; S=emulator-5556; bash ~/w/rep.sh $S"},
		"with others only mentioned":                    {map[string]string{"rep.sh": "# D=emulator-5558\nD=emulator-5556 # not emulator-5562\necho emulator-5560\n" + drives}, "bash ~/w/rep.sh"},
		"written by the same command": {nil,
			"cat > ~/w/new.py <<'E'\nS='emulator-5556'\nrun(['adb','-s',S,'shell','input','tap'])\nE\npython3 ~/w/new.py"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e, w := fixture(t)
			w.devices = []string{emuA, emuB}
			for file, text := range c.files {
				write(t, filepath.Join(e.Home, "w", file), text)
			}
			if reason := bash(t, e, "sess-1", c.command, e.Home); reason != "" {
				t.Fatalf("refused: %s", reason)
			}
			leases := e.loadLeases()
			if len(leases) != 1 || str(leases[emuA], "session") != "sess-1" {
				t.Fatalf("leases: %v, want only %s", leases, emuA)
			}
			if reason := bash(t, e, "sess-2", c.command, e.Home); !strings.Contains(reason, "held by 's1'") {
				t.Errorf("another session's run of it is not refused: %q", reason)
			}
		})
	}
}

func TestAScriptThatOnlyLooksOrIsOnlyReadTakesNoLease(t *testing.T) {
	e, w := fixture(t)
	w.devices = []string{emuA}
	file := func(name, text string) { write(t, filepath.Join(e.Home, "w", name), text) }
	file("look.sh", "adb -s emulator-5556 logcat -d\nadb -s emulator-5556 exec-out screencap -p > x.png\n")
	file("look.py", "run(['adb', '-s', 'emulator-5556', 'logcat', '-d'])\n")
	file("notes.py", "# for emulator-5556\nprint('hello')\n")
	file("drive.sh", "D=emulator-5556\n"+drives)
	file("nameless.sh", "adb shell input tap 1 2\n")
	file("several.sh", "A=emulator-5556\nB=emulator-5558\n"+drives)
	file("tool.py", "# such as emulator-5556\nrun(['adb', '-s', serial, 'install', 'a.apk'])\n")
	for _, command := range []string{"bash ~/w/several.sh", "python3 ~/w/tool.py", "bash ~/w/look.sh", "python3 ~/w/look.py", "python3 ~/w/notes.py", "cat ~/w/drive.sh",
		"bash -n ~/w/drive.sh", "python3 -c 'print(1)' ~/w/drive.sh", "python3 ~/w/missing.py", "bash ~/w/nameless.sh", "python3"} {
		if reason := bash(t, e, "sess-1", command, e.Home); reason != "" || len(e.loadLeases()) != 0 {
			t.Errorf("%s: refused %q, leases %v", command, reason, e.loadLeases())
		}
	}
}

// driving is a machine where session 1 runs a script on emulator-5556 for a long time.
func driving(t *testing.T) (*Env, *machine) {
	t.Helper()
	e, w := fixture(t)
	w.devices = []string{emuA}
	write(t, filepath.Join(e.Home, "w", "drive.py"), "S='emulator-5556'\nrun(['adb','-s',S,'shell','input','tap'])\n")
	if reason := bash(t, e, "sess-1", "python3 ~/w/drive.py", e.Home); reason != "" {
		t.Fatal(reason)
	}
	return e, w
}

// scriptLooks lets seconds go by with the service looking for running scripts.
func scriptLooks(t *testing.T, e *Env, w *machine, seconds float64) {
	t.Helper()
	for until := w.now + seconds; w.now < until; {
		w.now += e.Builds.WatchSeconds
		if err := e.ScriptWatch(); err != nil {
			t.Fatal(err)
		}
	}
}

func holds(e *Env, key string) (held bool) {
	e.locked(func() error { held = e.newBoard().held(key) != nil; return nil })
	return held
}

func TestALeaseLastsAsLongAsTheScriptItWasTakenForRuns(t *testing.T) {
	e, w := driving(t)
	w.procs = []string{"/opt/Python -I " + e.Home + "/w/drive.py"}
	scriptLooks(t, e, w, 2*e.Workspaces.LeaseSeconds)
	if !holds(e, emuA) {
		t.Fatal("the lease lapsed while the script was driving the emulator")
	}
	// Another command of the holder's does not make it forget the script.
	bash(t, e, "sess-1", "adb -s "+emuA+" shell input tap 1 2", e.Home)
	scriptLooks(t, e, w, 2*e.Workspaces.LeaseSeconds)
	if !holds(e, emuA) {
		t.Fatal("the lease lapsed after another command of its holder's")
	}
	w.procs = nil
	scriptLooks(t, e, w, e.Workspaces.LeaseSeconds+60)
	if holds(e, emuA) {
		t.Error("the lease outlived the script")
	}
	if has(e.loadLeases()[emuA], "script") {
		t.Error("the script is remembered after it has gone")
	}
}

func TestOnlyTheScriptItselfKeepsTheLease(t *testing.T) {
	for _, line := range []string{
		"tail -f /w/drive.py",
		"/bin/zsh -c python3 /w/drive.py",
		"python3 /w/drive.py " + emuB,
		"python3 /w/other.py " + emuA,
		"bash /w/wait.sh " + emuA,
		"panopticon atc wait " + emuA,
		"python3",
	} {
		e, w := driving(t)
		w.procs = []string{line}
		scriptLooks(t, e, w, e.Workspaces.LeaseSeconds+60)
		if holds(e, emuA) {
			t.Errorf("%q kept the lease", line)
		}
	}
}

func TestABusyMachineDoesNotEndTheWatch(t *testing.T) {
	e, w := driving(t)
	w.slow = true
	scriptLooks(t, e, w, 120)
	w.slow, w.procs = false, []string{"python3 /w/drive.py"}
	scriptLooks(t, e, w, 10)
	// Nor does a look that falls between two starts of it.
	w.procs = nil
	scriptLooks(t, e, w, 30)
	w.procs = []string{"python3 /w/drive.py"}
	scriptLooks(t, e, w, 2*e.Workspaces.LeaseSeconds)
	if !holds(e, emuA) || !has(e.loadLeases()[emuA], "script") {
		t.Errorf("lost: %v", e.loadLeases()[emuA])
	}
}

func TestAFinishedSubAgentKeepsTheEmulatorItsScriptIsDriving(t *testing.T) {
	for _, running := range []bool{true, false} {
		e, w := driving(t)
		owner := "sess-1/a1"
		leases := e.loadLeases()
		leases[emuA]["session"] = owner
		if err := e.saveLeases(leases); err != nil {
			t.Fatal(err)
		}
		if running {
			w.procs = []string{"python3 /w/drive.py"}
		}
		scriptLooks(t, e, w, 120)
		e.locked(func() error { b := e.newBoard(); b.handBack(owner); b.save(); return nil })
		want := map[bool]string{true: owner, false: "sess-1"}[running]
		if got := str(e.loadLeases()[emuA], "session"); got != want {
			t.Errorf("script running %v: held by %q, want %q", running, got, want)
		}
	}
}

func TestABuildInAFunctionWrittenWithoutSpacesIsABuild(t *testing.T) {
	e, _ := fixture(t)
	if build, _ := e.runsGradle("gw(){ ./gradlew \"$@\"; }; gw assembleDebug", e.Home+"/"); !build {
		t.Error("not seen as a build")
	}
}
