package wtstatus

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// facts is a clean, pushed, month-idle worktree on branch "b" with no PR:
// each case below changes only what it is about.
func facts(mod func(*Facts)) Facts {
	f := Facts{Repo: "/r", Path: "/wt/x", Branch: "b", LastActivity: now.Add(-30 * day)}
	if mod != nil {
		mod(&f)
	}
	return f
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name   string
		f      Facts
		want   State
		reason string // substring, when it matters
	}{
		{"orphan", facts(func(f *Facts) { f.Orphan, f.Branch = true, "" }), Dangling, "orphan"},
		{"missing dir, even if recent", facts(func(f *Facts) { f.Missing, f.LastActivity = true, now }), Dangling, ""},
		{"prunable", facts(func(f *Facts) { f.Prunable = true }), Dangling, ""},
		{"process beats merged", facts(func(f *Facts) {
			f.Holders, f.PRState, f.PRHeadContainsHead = []string{"1:java"}, PRMerged, true
		}), InUse, "1:java"},
		{"holders listed at most 3", facts(func(f *Facts) { f.Holders = []string{"1:a", "2:b", "3:c", "4:d"} }), InUse, "3:c"},
		{"locked", facts(func(f *Facts) { f.Locked, f.InBase = true, true }), InUse, "locked"},
		{"just inside active window", facts(func(f *Facts) {
			f.LastActivity, f.InBase = now.Add(-119*time.Minute), true
		}), InUse, "active"},
		{"just outside active window", facts(func(f *Facts) {
			f.Branch, f.LastActivity, f.InBase = "", now.Add(-121*time.Minute), true
		}), Merged, ""},
		{"dirty beats merged PR", facts(func(f *Facts) {
			f.Dirty, f.PRState, f.PRHeadContainsHead = 3, PRMerged, true
		}), WIP, "3 uncommitted"},
		// Squash merge + deleted remote branch: the local commits are on no
		// remote, but they are exactly what the PR merged.
		{"merged PR at head despite unpushed", facts(func(f *Facts) {
			f.Unpushed, f.PRState, f.PRNumber, f.PRHeadContainsHead = 4, PRMerged, 7, true
		}), Merged, "PR #7 merged"},
		{"commits after merged PR head", facts(func(f *Facts) {
			f.Unpushed, f.PRState, f.PRNumber = 2, PRMerged, 7
		}), WIP, "after merged PR #7"},
		{"detached in base", facts(func(f *Facts) { f.Branch, f.InBase = "", true }), Merged, "base"},
		{"fresh empty branch", facts(func(f *Facts) { f.InBase, f.LastActivity = true, now.Add(-3*day) }), Parked, "no commits"},
		{"empty branch past idle", facts(func(f *Facts) { f.InBase, f.LastActivity = true, now.Add(-15*day) }), Merged, ""},
		{"empty branch, activity unknown", facts(func(f *Facts) { f.InBase, f.LastActivity = true, time.Time{} }), Merged, ""},
		{"unpushed", facts(func(f *Facts) { f.Unpushed = 1 }), WIP, "1 commit(s) on no remote"},
		{"closed PR, pushed", facts(func(f *Facts) {
			f.PRState, f.PRNumber, f.LastActivity = PRClosed, 9, now.Add(-3*day)
		}), Dead, "#9 closed"},
		{"open PR however old", facts(func(f *Facts) {
			f.PRState, f.LastActivity = PROpen, now.Add(-300*day)
		}), Parked, "open"},
		{"no PR inside idle", facts(func(f *Facts) { f.LastActivity = now.Add(-13*day - 23*time.Hour) }), Parked, ""},
		{"no PR past idle", facts(func(f *Facts) { f.LastActivity = now.Add(-14*day - time.Hour) }), Dead, "idle 14d"},
		{"no PR, activity unknown", facts(func(f *Facts) { f.LastActivity = time.Time{} }), Dead, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := Classify(c.f, now, DefaultThresholds)
			if v.State != c.want {
				t.Fatalf("state = %s (%s), want %s", v.State, v.Reason, c.want)
			}
			if !strings.Contains(v.Reason, c.reason) {
				t.Errorf("reason %q does not mention %q", v.Reason, c.reason)
			}
		})
	}
}

func TestClassifyHonorsThresholds(t *testing.T) {
	f := facts(func(f *Facts) { f.LastActivity = now.Add(-3 * day) })
	if got := Classify(f, now, Thresholds{Active: time.Hour, Idle: 2 * day}).State; got != Dead {
		t.Errorf("idle 3d with Idle=2d: got %s, want dead", got)
	}
	if got := Classify(f, now, Thresholds{Active: 4 * day, Idle: 10 * day}).State; got != InUse {
		t.Errorf("idle 3d with Active=4d: got %s, want in-use", got)
	}
}

func TestParseState(t *testing.T) {
	for _, s := range States {
		if got, err := ParseState(string(s)); err != nil || got != s {
			t.Errorf("ParseState(%q) = %q, %v", s, got, err)
		}
	}
	if _, err := ParseState("stale"); err == nil || !strings.Contains(err.Error(), "in-use") {
		t.Errorf("ParseState(stale) error = %v, want one listing the states", err)
	}
}

func TestParsePorcelain(t *testing.T) {
	raw := "worktree /r\nHEAD aaa\nbranch refs/heads/develop\n\n" +
		"worktree /wt/a\nHEAD bbb\ndetached\nlocked why\n\n" +
		"worktree /wt/b\nHEAD ccc\nbranch refs/heads/x/y\nprunable gitdir file points to non-existent location\n\n" +
		"worktree /wt/bare\nbare\n"
	got := ParsePorcelain([]byte(raw))
	want := []Entry{
		{Path: "/r", Head: "aaa", Branch: "develop"},
		{Path: "/wt/a", Head: "bbb", Locked: true},
		{Path: "/wt/b", Head: "ccc", Branch: "x/y", Prunable: true},
		{Path: "/wt/bare"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if n := len(ParsePorcelain(nil)); n != 0 {
		t.Errorf("empty input: %d entries", n)
	}
}

func TestParseLsof(t *testing.T) {
	raw := "p10\ncjava\nn/wt/a\np11\nczsh\nn/Users/x\n"
	got := ParseLsof([]byte(raw))
	want := []Proc{{"10", "java", "/wt/a"}, {"11", "zsh", "/Users/x"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if len(ParseLsof([]byte(""))) != 0 {
		t.Error("empty lsof output should yield no procs")
	}
}
