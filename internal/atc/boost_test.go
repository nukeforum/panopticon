package atc

import (
	"fmt"
	"strings"
	"testing"
)

// A build that waits for a device moves up the line once the device has gone unused for
// a while. Released is not unused: the line is not jumped the moment one is given back.
func TestABuildJumpsTheLineForADeviceLongUnusedNotOneJustReleased(t *testing.T) {
	for _, device := range []string{emuA, simA} {
		t.Run(device, func(t *testing.T) {
			e, w := fixture(t)
			w.devices, w.sims = []string{emuA}, []string{simA}
			e.Builds.Limit = 1
			e.Queues.TTLSeconds = 10 * e.Devices.IdleBoostSeconds
			drive, build := "adb -s "+emuA+" shell input tap 1 2", "ANDROID_SERIAL="+emuA+" ./gradlew installDebug"
			if device == simA {
				drive, build = "xcrun simctl launch "+simA+" com.example.app", "./gradlew assembleDebug -Psim="+simA
			}
			w.builds = map[string]int{worktree(e, "busy"): 4000}
			if reason := bash(t, e, "sess-1", drive, e.Home); reason != "" {
				t.Fatal(reason)
			}
			bash(t, e, "sess-2", "./gradlew assembleDebug", worktree(e, "alpha"))
			bash(t, e, "sess-1", build, worktree(e, "beta"))
			var out strings.Builder
			if err := e.change(&out, "release", device, ""); err != nil {
				t.Fatal(err)
			}
			first := func() (name string) {
				e.locked(func() error {
					b := e.newBoard()
					line := b.queue(BuildSlot)
					if len(line) != 2 {
						t.Fatalf("the line: %v", line)
					}
					name = str(line[0], "name")
					b.save()
					return nil
				})
				return name
			}
			w.now += 60
			if got := first(); got != "s2" || strings.Contains(events(t, e), `"boosted"`) {
				t.Fatalf("%s is first a minute after the device was released:\n%s", got, events(t, e))
			}
			w.now += e.Devices.IdleBoostSeconds
			if got := first(); got != "s1" {
				t.Errorf("%s is first once it has gone unused, want s1", got)
			}
			if want := fmt.Sprintf(`"idle_minutes": %d`, int(e.Devices.IdleBoostSeconds/60)+1); !strings.Contains(events(t, e), want) {
				t.Errorf("no %s:\n%s", want, events(t, e))
			}
		})
	}
}

// The lease may be hours old while tests that took none have just run on the simulator.
func TestATestThatTookNoLeaseCountsAsUseOfTheSimulator(t *testing.T) {
	e, w := fixture(t)
	w.sims = []string{simA}
	bash(t, e, "sess-1", "xcrun simctl launch "+simA+" com.example.app", e.Home)
	w.now += 4 * 3600
	w.procs, w.folders = []string{"xcodebuild test -destination id=" + simA}, map[int]string{0: e.Home}
	look(t, e)
	w.procs = nil
	w.now += 300
	e.locked(func() error {
		if idle := e.newBoard().emulatorIdle(simA); idle != 300 {
			t.Errorf("idle for %v s, want 300", idle)
		}
		return nil
	})
}
