package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// enqueueGh installs a fake gh that appends each enqueue's id var to a log and
// succeeds (or fails, with stderr). It returns a reader for the logged node ids.
func enqueueGh(t *testing.T, fail bool) func() []string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "enqueued")
	body := `echo '{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":1}}}}'`
	if fail {
		body = `echo 'GraphQL: no merge queue for this branch' >&2; exit 1`
	}
	script := `#!/bin/bash
for a in "$@"; do case "$a" in id=*) echo "${a#id=}" >> "` + log + `" ;; esac; done
` + body + "\n"
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	return func() []string {
		b, _ := os.ReadFile(log)
		return strings.Fields(string(b))
	}
}

func queueModel(t *testing.T) Model {
	t.Helper()
	a := begApp(t)
	a.AutoQueue = true
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	return m
}

func queueRM(cands ...core.QueueCandidate) core.RenderModel {
	rm := core.RenderModel{GeneratedAt: "t", QueueReady: cands}
	for _, c := range cands {
		rm.Table1 = append(rm.Table1, core.Row{Number: c.Number, URL: c.URL})
	}
	return rm
}

func tick(t *testing.T, m Model, rm core.RenderModel) (Model, tea.Cmd) {
	t.Helper()
	nm, cmd := m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State)})
	return nm.(Model), cmd
}

// TestCollectEnqueueOnlyBaseBranch: a ready PR on another base than the configured
// base branch is not sent to the merge queue.
func TestCollectEnqueueOnlyBaseBranch(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	m.app.BaseBranch = "develop"
	m, cmd := tick(t, m, queueRM(
		core.QueueCandidate{Number: 1, NodeID: "PR_1", HeadOid: "aaa", Base: "main"},
		core.QueueCandidate{Number: 2, NodeID: "PR_2", HeadOid: "aaa", Base: "develop"}))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 || got[0] != "PR_2" {
		t.Errorf("only the develop PR should be enqueued, gh saw %v", got)
	}
}

// TestCollectEnqueuesReadyPROncePerHead: a tick sends a ready PR to the merge queue
// and logs the attempt; a later tick at the same head does not resend it, and a new
// head (a push after GitHub dropped it from the queue) does.
func TestCollectEnqueuesReadyPROncePerHead(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	c := core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch, Title: "ship it", URL: "https://gh/42"}

	m, cmd := tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 || got[0] != "PR_42" {
		t.Fatalf("first tick should enqueue #42 once, gh saw %v", got)
	}
	if at := m.app.LoadQueue().Attempts["42"]; at.HeadOid != "aaa" || at.Error != "" {
		t.Errorf("attempt not persisted: %+v", at)
	}
	if !strings.Contains(m.transientMsg, "added #42") {
		t.Errorf("transient = %q, want an added-#42 confirmation", m.transientMsg)
	}

	m, cmd = tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 {
		t.Errorf("same head must not be re-sent, gh saw %v", got)
	}

	c.HeadOid = "bbb"
	m, cmd = tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 2 {
		t.Errorf("a new head should be sent again, gh saw %v", got)
	}
}

// TestCollectEnqueueInFlightNotResent: a tick that lands while an enqueue is still in
// flight does not start a second one for the same PR.
func TestCollectEnqueueInFlightNotResent(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	c := core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch}

	m, first := tick(t, m, queueRM(c))
	m, second := tick(t, m, queueRM(c)) // first's enqueue has not returned yet
	drainBatch(t, &m, second)
	drainBatch(t, &m, first)
	if got := enqueued(); len(got) != 1 {
		t.Errorf("an in-flight enqueue must not be duplicated, gh saw %v", got)
	}
	if len(m.enqueuing) != 0 {
		t.Errorf("in-flight marker should clear when the enqueue returns: %v", m.enqueuing)
	}
}

// TestCollectEnqueueFailureLoggedAndBackedOff: a failed enqueue is surfaced, logged
// with its error, and not retried at the same head within the backoff.
func TestCollectEnqueueFailureLoggedAndBackedOff(t *testing.T) {
	enqueued := enqueueGh(t, true)
	m := queueModel(t)
	c := core.QueueCandidate{Number: 7, NodeID: "PR_7", HeadOid: "aaa", Base: core.DefaultBaseBranch}

	m, cmd := tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if at := m.app.LoadQueue().Attempts["7"]; !strings.Contains(at.Error, "no merge queue") {
		t.Errorf("failed attempt should be logged with gh's error: %+v", at)
	}
	if !strings.Contains(m.transientMsg, "#7 not added") {
		t.Errorf("transient = %q, want the failure surfaced", m.transientMsg)
	}
	m, cmd = tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 {
		t.Errorf("a failed head must back off, gh saw %v", got)
	}

	old := queueNow
	queueNow = func() time.Time { return time.Now().Add(31 * time.Minute) }
	t.Cleanup(func() { queueNow = old })
	m, cmd = tick(t, m, queueRM(c))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 2 {
		t.Errorf("a failed head should be retried after the backoff, gh saw %v", got)
	}
}

// TestCollectEnqueueSkipsHeldAndOff: a held PR is never sent, and auto-queue off
// sends nothing.
func TestCollectEnqueueSkipsHeldAndOff(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	holdOnDisk(t, &m, 42)
	m, cmd := tick(t, m, queueRM(core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch}))
	drainBatch(t, &m, cmd)

	m.app.AutoQueue = false
	m, cmd = tick(t, m, queueRM(core.QueueCandidate{Number: 43, NodeID: "PR_43", HeadOid: "aaa", Base: core.DefaultBaseBranch}))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 0 {
		t.Errorf("held PRs and auto-queue off must send nothing, gh saw %v", got)
	}
}

// TestCollectEnqueueSkipsActiveJobs: the collect path hands the live job store to
// EligibleEnqueue, so a PR whose job is running, or waiting on the user with work that
// may not be pushed, is not sent; a PR with no job is.
func TestCollectEnqueueSkipsActiveJobs(t *testing.T) {
	enqueued := enqueueGh(t, false)
	m := queueModel(t)
	m.jobs.Put(core.Job{Number: 41, Kind: "rebase", State: core.JobRunning})
	m.jobs.Put(core.Job{Number: 42, Kind: "rebase", State: core.JobNeedsInput})
	m, cmd := tick(t, m, queueRM(
		core.QueueCandidate{Number: 41, NodeID: "PR_41", HeadOid: "aaa", Base: core.DefaultBaseBranch},
		core.QueueCandidate{Number: 42, NodeID: "PR_42", HeadOid: "aaa", Base: core.DefaultBaseBranch},
		core.QueueCandidate{Number: 43, NodeID: "PR_43", HeadOid: "aaa", Base: core.DefaultBaseBranch}))
	drainBatch(t, &m, cmd)
	if got := enqueued(); len(got) != 1 || got[0] != "PR_43" {
		t.Errorf("only the PR with no job should be enqueued, gh saw %v", got)
	}
}

// TestCollectPrunesClosedPRsFromQueueLog: the attempt log drops PRs that left the
// open SELF set.
func TestCollectPrunesClosedPRsFromQueueLog(t *testing.T) {
	enqueueGh(t, false)
	m := queueModel(t)
	m.queue.Record(core.QueueCandidate{Number: 9, HeadOid: "x"}, nil, time.Now())
	_ = m.app.SaveQueue(m.queue)
	m, cmd := tick(t, m, queueRM()) // #9 merged: no longer in Table1
	drainBatch(t, &m, cmd)
	if _, ok := m.app.LoadQueue().Attempts["9"]; ok {
		t.Errorf("a merged PR's attempt should be pruned from queue.json")
	}
}

// TestSettingsAutoQueueTogglesAndPersists: the auto-queue row starts on and toggles,
// persisting each choice to config.json.
func TestSettingsAutoQueueTogglesAndPersists(t *testing.T) {
	t.Setenv("PANOPTICON_AUTOQUEUE", "")
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setAutoQueue)
	if !m.app.AutoQueue || !strings.Contains(m.render(), "to the merge queue once they are approved") {
		t.Fatalf("precondition: auto-queue should start on with its description shown")
	}
	for _, want := range []bool{false, true} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.AutoQueue != want {
			t.Fatalf("right: want %v, got %v", want, m.app.AutoQueue)
		}
		if got := m.app.ReadFullConfig().AutoQueue; got == nil || *got != want {
			t.Errorf("auto-queue %v not persisted, config has %v", want, got)
		}
	}
}
