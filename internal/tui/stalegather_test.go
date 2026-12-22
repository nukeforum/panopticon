package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// slowGather makes collects run a gather that dates itself when it starts, as the native
// one does, and returns prs only once release is called.
func slowGather(t *testing.T, prs string) (started func() bool, release func()) {
	t.Helper()
	dir := t.TempDir()
	facts := filepath.Join(dir, "prs")
	if err := os.WriteFile(facts, []byte(prs), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_COLLECT_CMD", fmt.Sprintf(`cd '%s'; at=$(date -u +%%Y-%%m-%%dT%%H:%%M:%%SZ); : > started
while [ ! -e release ]; do sleep 0.02; done
printf '{"generatedAt":"%%s","prs":%%s}' "$at" "$(cat prs)"`, dir))
	return func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil },
		func() {
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
}

// nextSecond waits until job times (whole seconds) are past the current one.
func nextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1050 * time.Millisecond)))
}

// TestCollectOlderThanJobEndStartsNothing is android#44921: a collect read GitHub, then
// the PR's job pushed, ended and was cleared, then the collect finished. It must start no
// job of any kind on that PR (a PR with no job before gets one, and g still starts one);
// the next collect, which started after the job ended, does.
func TestCollectOlderThanJobEndStartsNothing(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.AutoReview, a.MaxJobs = "auto", true, 20
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	recent, old := ago(time.Minute), ago(3*time.Hour)
	started, release := slowGather(t, `[
		{"number":1,"authoredByMe":true,"title":"t","ms":"DIRTY","headOid":"bee0247"},
		{"number":2,"authoredByMe":true,"title":"t","fails":["build"]},
		{"number":3,"authoredByMe":true,"title":"t","rd":"CHANGES_REQUESTED","latestOthersActivityAt":"`+recent+`"},
		{"number":4,"title":"t","lastCommitAt":"`+recent+`","myLastActivityAt":"`+old+`"},
		{"number":5,"authoredByMe":true,"title":"t"},
		{"number":6,"authoredByMe":true,"title":"t","ms":"DIRTY"},
		{"number":7,"authoredByMe":true,"title":"t","ms":"DIRTY"}]`)
	kinds := map[int]string{1: "rebase", 2: "ci", 3: "feedback", 4: "review", 5: "stalled", 6: "rebase"} // #7: no job
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	defer func() {
		for _, s := range m.muxSessions {
			s.close()
		}
	}()
	for n, k := range kinds {
		m.jobs.Put(core.Job{Number: n, Kind: k, State: core.JobRunning, StartedAt: ago(time.Hour), FailSig: "build", StallKey: "k1"})
	}
	update := func(msg tea.Msg) {
		nm, _ := m.Update(msg)
		m = nm.(Model)
	}
	// #5's stall candidate: a real one takes a stall history, which is not the point here.
	deliver := func(msg tea.Msg) {
		done, ok := msg.(collectDoneMsg)
		if !ok || done.err != nil {
			t.Fatalf("collect failed: %+v", msg)
		}
		done.rm.StalledSelf = []core.StalledCandidate{{Number: 5, Key: "k2"}}
		update(done)
	}

	first := make(chan tea.Msg, 1)
	cmd := m.collectCmd()
	go func() { first <- cmd() }()
	waitUntil(t, "the gather to start", started)

	for n := range kinds {
		if err := os.WriteFile(a.StatusFilePath(n), []byte(`{"status":"pushed","pushed":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	update(secondMsg{}) // the sweep folds the reports …
	update(secondMsg{}) // … and clears the checked-off jobs
	if len(m.jobs.Jobs) != 0 {
		t.Fatalf("precondition: the pushed jobs should be cleared: %+v", m.jobs.Jobs)
	}
	nextSecond() // the collect ends well after the jobs did
	release()
	deliver(<-first)

	for n, k := range kinds {
		if j, ok := m.jobs.Get(n); ok {
			t.Errorf("#%d: a %s job started from data older than the last job's end", n, j.Kind)
		} else if k == "rebase" && m.rowStatuses()[n].Next != "" {
			t.Errorf("#%d: the row promises %q", n, m.rowStatuses()[n].Next)
		}
	}
	if !hasJob(m, 7) {
		t.Errorf("#7 had no job before: it should get one from the same collect")
	}
	nm, _ := m.manualStartJob(6, false)
	m = nm.(Model)
	if j, _ := m.jobs.Get(6); j.State != core.JobRunning {
		t.Errorf("a manual start must not wait for the next collect: %+v", j)
	}

	deliver(m.collectCmd()())
	for n, k := range kinds {
		if j, _ := m.jobs.Get(n); j.Kind != k || j.State != core.JobRunning {
			t.Errorf("#%d: the next collect should start a %s job, got %+v", n, k, j)
		}
	}
}

// TestCollectAfterRestartDispatches: a job that ended with the previous watch does not
// hold its PR off the new one's first collect.
func TestCollectAfterRestartDispatches(t *testing.T) {
	a, _ := seedMuxApp(t, "sleep 30")
	a.AutoFix, a.MaxJobs = "auto", 2
	s := a.LoadJobs()
	s.Put(core.Job{Number: 1, Kind: "rebase", State: core.JobPushed})
	s.ClearCheckedOff(nil)
	if err := a.SaveJobs(s); err != nil {
		t.Fatal(err)
	}
	nextSecond()
	_, release := slowGather(t, `[{"number":1,"authoredByMe":true,"title":"t","ms":"DIRTY"}]`)
	release()
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	nm, _ := m.Update(m.collectCmd()())
	m = nm.(Model)
	for _, s := range m.muxSessions {
		defer s.close()
	}
	if j, _ := m.jobs.Get(1); j.State != core.JobRunning {
		t.Errorf("the first collect after a restart should start the rebase: %+v", j)
	}
}

// TestCollectOlderThanJobEndEnqueuesNothing: such a collect does not send the PR to the
// merge queue either; one that started after the job ended does.
func TestCollectOlderThanJobEndEnqueuesNothing(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	rm := queueRM(core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch})
	m.jobs.Put(core.Job{Number: 42, Kind: "feedback", State: core.JobPushed})
	(&m).sweepArtifacts()
	for _, c := range []struct {
		start time.Duration
		want  int
	}{{-30 * time.Second, 0}, {5 * time.Second, 1}} {
		rm.GeneratedAt = time.Now().Add(c.start).UTC().Format(time.RFC3339)
		var cmd tea.Cmd
		m, cmd = tick(t, m, rm)
		drainBatch(t, &m, cmd)
		if got := enqueued(); len(got) != c.want {
			t.Errorf("collect started %v from the job's end: gh saw %v, want %d", c.start, got, c.want)
		}
	}
}
