package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A present-but-corrupt store must stop every entry point before anything reads it as
// empty or overwrites it (state.json-as-empty = notification flood + lost merged/closed).
func TestCorruptStoreRefusesAndIsPreserved(t *testing.T) {
	for _, name := range []string{"state.json", "config.json", "jobs.json", "beg.json", "holds.json", "dropped.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PANOPTICON_DIR", dir)
			t.Setenv("PANOPTICON_COLLECT_CMD", "echo SHOULD-NOT-RUN; exit 1")
			p := filepath.Join(dir, name)
			garbage := []byte("{\"truncated\": ")
			if err := os.WriteFile(p, garbage, 0o644); err != nil {
				t.Fatal(err)
			}
			for verb, run := range map[string]func(a *App) int{
				"poll":   func(a *App) int { return a.RunPoll([]string{"--repo", "acme/widgets"}) },
				"start":  func(a *App) int { return a.RunStart([]string{"--repo", "acme/widgets"}) },
				"jobs":   func(a *App) int { return a.RunJobsList(nil) },
				"cancel": func(a *App) int { return a.RunCancel([]string{"5"}) },
			} {
				a := newTestApp(dir)
				var errb bytes.Buffer
				a.Err = &errb
				if code := run(a); code != 1 {
					t.Errorf("%s must refuse a corrupt %s, code=%d", verb, name, code)
				}
				if !strings.Contains(errb.String(), p) || !strings.Contains(errb.String(), "corrupt") {
					t.Errorf("%s: refusal must name the corrupt file: %q", verb, errb.String())
				}
			}
			if b, _ := os.ReadFile(p); !bytes.Equal(b, garbage) {
				t.Errorf("the corrupt %s must be left untouched, now %q", name, b)
			}
			// The refusal released the lock: a later writer is not blocked by it.
			if l, err := newTestApp(dir).TryLock("watch"); err != nil {
				t.Errorf("a refused LockFor must release the lock: %v", err)
			} else {
				l.Release()
			}
		})
	}
}

func TestCheckStoresAcceptsAbsentAndValid(t *testing.T) {
	a := newTestApp(t.TempDir())
	if err := a.CheckStores(); err != nil {
		t.Errorf("a fresh dir (no files) is a first run, not corruption: %v", err)
	}
	if err := a.SaveJobs(&JobStore{Jobs: map[string]Job{"5": {Number: 5}}}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(a.StatePath, []byte(`{"5":{"title":"x"}}`), 0o644)
	if err := a.CheckStores(); err != nil {
		t.Errorf("valid files must pass: %v", err)
	}
}

// Past debugLogMax the debug log rotates to .1 instead of growing without bound.
func TestDebugLogRotates(t *testing.T) {
	old := debugLogMax
	debugLogMax = 100
	t.Cleanup(func() { debugLogMax = old })
	a := newTestApp(t.TempDir())
	a.appendDebug(strings.Repeat("a", 60))
	a.appendDebug(strings.Repeat("b", 30)) // 90: still under the cap
	a.appendDebug(strings.Repeat("c", 30)) // would be 120: rotate first
	cur, _ := os.ReadFile(a.DebugLog)
	prev, _ := os.ReadFile(a.DebugLog + ".1")
	if string(cur) != strings.Repeat("c", 30) {
		t.Errorf("after rotation the live log holds only the new write, got %d bytes", len(cur))
	}
	if string(prev) != strings.Repeat("a", 60)+strings.Repeat("b", 30) {
		t.Errorf("the rotated log must keep the previous content, got %q", prev)
	}
	a.appendDebug(strings.Repeat("d", 90)) // rotates again: .1 is replaced, not accumulated
	prev, _ = os.ReadFile(a.DebugLog + ".1")
	if string(prev) != strings.Repeat("c", 30) {
		t.Errorf("a second rotation replaces .1, got %q", prev)
	}
}

// A list that comes back full may be truncated; the gather must fail rather than let
// PRs past the cap vanish (reading as merged/closed). The list calls ask for the cap.
func TestGatherFailsWhenListHitsCap(t *testing.T) {
	for _, tc := range []struct {
		name, fullCall string
	}{{"self list", "pr list"}, {"others search", "search prs"}} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			argLog := filepath.Join(bin, "args")
			var full []string
			for i := 1; i <= prListLimit; i++ {
				full = append(full, `{"number":`+strconv.Itoa(i)+`,"author":{"login":"x"}}`)
			}
			fullJSON := filepath.Join(bin, "full.json")
			_ = os.WriteFile(fullJSON, []byte("["+strings.Join(full, ",")+"]"), 0o644)
			script := `#!/bin/bash
echo "$*" >> "` + argLog + `"
if [ "$1 $2" = "` + tc.fullCall + `" ]; then cat "` + fullJSON + `"; exit 0; fi
case "$1 $2" in
  "pr list") echo '[]' ;;
  "search prs") echo '[]' ;;
  *) echo '{"data":{}}' ;;
esac
`
			fake := filepath.Join(bin, "gh")
			_ = os.WriteFile(fake, []byte(script), 0o755)
			t.Setenv("PANOPTICON_GH", fake)
			t.Setenv("PANOPTICON_COLLECT_CMD", "")
			oldLogin := ghLogin
			ghLogin = func() (string, string) { return "me", "" }
			t.Cleanup(func() { ghLogin = oldLogin })
			if tc.fullCall == "pr list" {
				oldD := ghRetryDelays
				ghRetryDelays = []time.Duration{0, 0}
				t.Cleanup(func() { ghRetryDelays = oldD })
			}

			_, err := gatherSelfApp(t).Gather()
			if err == nil || !strings.Contains(err.Error(), "list cap") {
				t.Errorf("a full list must fail the gather, got %v", err)
			}
			args, _ := os.ReadFile(argLog)
			if !strings.Contains(string(args), "--limit "+strconv.Itoa(prListLimit)) {
				t.Errorf("list calls must ask for the cap, got:\n%s", args)
			}
		})
	}
	if checkListCap(prListLimit-1, "x") != nil {
		t.Errorf("one under the cap is a complete list")
	}
}
