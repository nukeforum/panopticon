package core

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readyFact is a SELF PR that is ready for the merge queue; each case below breaks
// exactly one condition.
func readyFact(n int) PRFact {
	return PRFact{
		Number: n, AuthoredByMe: true, Title: "pr", URL: "https://gh/pr", Base: "develop",
		RD: "APPROVED", MS: "CLEAN", NodeID: "PR_node", HeadOid: "abc123",
	}
}

func TestQueueReadyStates(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(*PRFact)
		ready bool
	}{
		{"approved clean PR", func(*PRFact) {}, true},
		{"any base branch (EligibleEnqueue picks the base)", func(p *PRFact) { p.Base = "jdoe/ABC-1-base" }, true},
		{"draft", func(p *PRFact) { p.IsDraft = true }, false},
		{"changes requested", func(p *PRFact) { p.RD = "CHANGES_REQUESTED" }, false},
		{"review required", func(p *PRFact) { p.RD = "REVIEW_REQUIRED" }, false},
		{"no review decision", func(p *PRFact) { p.RD = "" }, false},
		{"blocked", func(p *PRFact) { p.MS = "BLOCKED" }, false},
		{"merge conflict", func(p *PRFact) { p.MS = "DIRTY" }, false},
		{"unstable", func(p *PRFact) { p.MS = "UNSTABLE" }, false},
		{"merge state unknown", func(p *PRFact) { p.MS = "UNKNOWN" }, false},
		{"merge state empty", func(p *PRFact) { p.MS = "" }, false},
		{"a failing check", func(p *PRFact) { p.Fails = []string{"lint"} }, false},
		{"already queued", func(p *PRFact) { p.InMergeQueue = true }, false},
		{"no node id", func(p *PRFact) { p.NodeID = "" }, false},
		{"no head oid", func(p *PRFact) { p.HeadOid = "" }, false},
		{"not mine", func(p *PRFact) { p.AuthoredByMe = false }, false},
	}
	for _, c := range cases {
		p := readyFact(1)
		c.mut(&p)
		if got := queueReady(p); got != c.ready {
			t.Errorf("%s: queueReady = %v, want %v", c.name, got, c.ready)
		}
	}
}

// TestDeriveQueueReady: Derive lists exactly the ready SELF PRs (desc), judged on the
// LIVE merge state: a PR whose live state is UNKNOWN is not ready even though Derive
// carries its stored CLEAN forward for display.
func TestDeriveQueueReady(t *testing.T) {
	ready5, ready9, blocked7, unknown3 := readyFact(5), readyFact(9), readyFact(7), readyFact(3)
	ready9.HeadOid, ready9.Title, ready9.URL = "def456", "nine", "https://gh/9"
	blocked7.MS = "BLOCKED"
	unknown3.MS = "UNKNOWN"
	other := PRFact{Number: 8, Title: "theirs"}
	stored := PriorState{"3": {AuthoredByMe: true, MS: "CLEAN", RD: "APPROVED"}}

	rm := Derive(Facts{PRs: []PRFact{ready5, blocked7, ready9, unknown3, other}}, stored, nil)

	if len(rm.QueueReady) != 2 {
		t.Fatalf("QueueReady = %+v, want #9 and #5", rm.QueueReady)
	}
	want0 := QueueCandidate{Number: 9, NodeID: "PR_node", HeadOid: "def456", Base: "develop", Title: "nine", URL: "https://gh/9"}
	if rm.QueueReady[0] != want0 || rm.QueueReady[1].Number != 5 {
		t.Errorf("QueueReady = %+v, want [%+v, #5]", rm.QueueReady, want0)
	}
	for _, r := range rm.Table1 {
		if r.Number == 3 && r.Merge != "🟢" {
			t.Errorf("precondition: #3 should still display its stored CLEAN, got %q", r.Merge)
		}
	}
}

// TestEligibleEnqueueBaseBranch: only PRs that target the configured base branch go to
// the merge queue.
func TestEligibleEnqueueBaseBranch(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	rm := RenderModel{QueueReady: []QueueCandidate{
		{Number: 1, NodeID: "id", HeadOid: "h", Base: "develop"},
		{Number: 2, NodeID: "id", HeadOid: "h", Base: "main"},
		{Number: 3, NodeID: "id", HeadOid: "h", Base: "jdoe/ABC-1-base"}, // stacked on a feature branch
		{Number: 4, NodeID: "id", HeadOid: "h", Base: ""},
	}}
	a := newTestApp(t.TempDir())
	a.AutoQueue = true
	for base, want := range map[string][]int{"develop": {1}, "main": {2}, "trunk": nil} {
		a.BaseBranch = base
		var nums []int
		for _, g := range a.EligibleEnqueue(rm, &QueueStore{Attempts: map[string]QueueAttempt{}}, noJobs(), nil, now) {
			nums = append(nums, g.Number)
		}
		if !equalInts(nums, want) {
			t.Errorf("base %s: eligible = %v, want %v", base, nums, want)
		}
	}
}

func TestEligibleEnqueue(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c := func(n int, head string) QueueCandidate {
		return QueueCandidate{Number: n, NodeID: "id", HeadOid: head, Base: "develop"}
	}
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	rm := RenderModel{QueueReady: []QueueCandidate{
		c(1, "new"),     // never tried
		c(2, "same"),    // added at this head
		c(3, "pushed"),  // added at an older head, since pushed again
		c(4, "fail"),    // failed just now
		c(5, "fail"),    // failed past the backoff
		c(6, "garbled"), // failed, unreadable time
		c(7, "held"),    // explicitly held
		c(8, "edge"),    // failed exactly at the backoff
	}}
	s := &QueueStore{Attempts: map[string]QueueAttempt{
		"2": {HeadOid: "same", At: ago(48 * time.Hour)},
		"3": {HeadOid: "old", At: ago(time.Minute)},
		"4": {HeadOid: "fail", At: ago(time.Minute), Error: "boom"},
		"5": {HeadOid: "fail", At: ago(enqueueRetryBackoff + time.Minute), Error: "boom"},
		"6": {HeadOid: "garbled", At: "not-a-time", Error: "boom"},
		"8": {HeadOid: "edge", At: ago(enqueueRetryBackoff), Error: "boom"},
	}}
	a := newTestApp(t.TempDir())
	a.AutoQueue = true

	got := a.EligibleEnqueue(rm, s, noJobs(), map[int]bool{7: true}, now)
	var nums []int
	for _, g := range got {
		nums = append(nums, g.Number)
	}
	if want := []int{1, 3, 5, 8}; !equalInts(nums, want) {
		t.Errorf("eligible = %v, want %v", nums, want)
	}

	a.AutoQueue = false
	if got := a.EligibleEnqueue(rm, s, noJobs(), nil, now); got != nil {
		t.Errorf("auto-queue off must enqueue nothing, got %+v", got)
	}
	a.AutoQueue = true
	if got := a.EligibleEnqueue(RenderModel{}, s, noJobs(), nil, now); got != nil {
		t.Errorf("no ready PRs must enqueue nothing, got %+v", got)
	}
}

// noJobs is an empty job store: no job keeps any PR out of the merge queue.
func noJobs() *JobStore { return &JobStore{Jobs: map[string]Job{}} }

// TestEligibleEnqueueActiveJob: a PR whose job is still active is not auto-queued. A
// running / queued / pushing job is about to move the head, and one waiting on the user
// (needs_input, ready_review) may hold commits in the worktree that are not pushed: the
// head judged ready is not the one to merge. A terminal job does not keep the PR out, a
// job on another PR does not either, and a hold still does with no job at all.
func TestEligibleEnqueueActiveJob(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 5, 0, 0, time.UTC)
	rm := RenderModel{QueueReady: []QueueCandidate{
		{Number: 1, NodeID: "id", HeadOid: "h", Base: "develop"},
		{Number: 2, NodeID: "id", HeadOid: "h", Base: "develop"},
	}}
	a := newTestApp(t.TempDir())
	a.AutoQueue = true
	cases := []struct {
		name string
		jobs map[string]Job // keyed by PR
		held map[int]bool
		want []int
	}{
		{"no job", nil, nil, []int{1, 2}},
		{"running", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobRunning}}, nil, []int{2}},
		{"queued", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobQueued}}, nil, []int{2}},
		{"pushing", map[string]Job{"1": {Number: 1, Kind: "feedback", State: JobPushing}}, nil, []int{2}},
		{"needs_input", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobNeedsInput}}, nil, []int{2}},
		{"ready_review", map[string]Job{"1": {Number: 1, Kind: "ci", State: JobReadyReview}}, nil, []int{2}},
		{"failed", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobFailed}}, nil, []int{1, 2}},
		{"pushed", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobPushed}}, nil, []int{1, 2}},
		{"noop", map[string]Job{"1": {Number: 1, Kind: "feedback", State: JobNoop}}, nil, []int{1, 2}},
		{"retried", map[string]Job{"1": {Number: 1, Kind: "ci", State: JobRetried}}, nil, []int{1, 2}},
		{"cancelled", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobCancelled}}, nil, []int{1, 2}},
		{"another PR's running job", map[string]Job{"9": {Number: 9, Kind: "rebase", State: JobRunning}}, nil, []int{1, 2}},
		{"held, no job", nil, map[int]bool{2: true}, []int{1}},
		{"held and running on another PR", map[string]Job{"1": {Number: 1, Kind: "rebase", State: JobRunning}}, map[int]bool{2: true}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			js := noJobs()
			for k, j := range c.jobs {
				js.Jobs[k] = j
			}
			var nums []int
			for _, g := range a.EligibleEnqueue(rm, &QueueStore{Attempts: map[string]QueueAttempt{}}, js, c.held, now) {
				nums = append(nums, g.Number)
			}
			if !equalInts(nums, c.want) {
				t.Errorf("eligible = %v, want %v", nums, c.want)
			}
		})
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestQueueStoreRecordPruneRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	if s := a.LoadQueue(); len(s.Attempts) != 0 {
		t.Fatalf("absent queue.json should load empty, got %+v", s.Attempts)
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := a.LoadQueue()
	s.Record(QueueCandidate{Number: 4, HeadOid: "a"}, nil, now)
	s.Record(QueueCandidate{Number: 6, HeadOid: "b"}, errors.New("no merge queue"), now)
	if err := a.SaveQueue(s); err != nil {
		t.Fatal(err)
	}
	got := a.LoadQueue()
	if got.Attempts["4"] != (QueueAttempt{HeadOid: "a", At: "2026-12-04T12:00:00Z"}) {
		t.Errorf("success attempt = %+v", got.Attempts["4"])
	}
	if got.Attempts["6"].Error != "no merge queue" {
		t.Errorf("failed attempt lost its error: %+v", got.Attempts["6"])
	}

	if got.Prune(map[int]bool{4: true, 6: true}) {
		t.Errorf("prune with every PR open must change nothing")
	}
	got.Attempts["junk"] = QueueAttempt{}
	if !got.Prune(map[int]bool{4: true}) {
		t.Fatalf("prune should report dropping #6 and the junk key")
	}
	if _, ok := got.Attempts["4"]; !ok || len(got.Attempts) != 1 {
		t.Errorf("prune should keep only open #4, got %+v", got.Attempts)
	}
	if !got.Prune(map[int]bool{}) || len(got.Attempts) != 0 {
		t.Errorf("prune with nothing open should empty the log, got %+v", got.Attempts)
	}
}

func TestCheckStoresRejectsCorruptQueue(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(dir)
	if err := os.WriteFile(a.QueuePath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var ce *CorruptStoreError
	if err := a.CheckStores(); !errors.As(err, &ce) || ce.Path != a.QueuePath {
		t.Errorf("a corrupt queue.json must fail CheckStores, got %v", err)
	}
}

// fakeEnqueueGh installs a gh that logs its argv (one arg per line) and either
// succeeds or fails with stderr.
func fakeEnqueueGh(t *testing.T, fail bool) (argv func() []string) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "argv")
	body := `echo '{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}}}'`
	if fail {
		body = `echo 'GraphQL: Pull request is not in a state to be enqueued (enqueuePullRequest)' >&2; exit 1`
	}
	script := "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"" + log + "\"\n" + body + "\n"
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	old := ghRetryDelays
	ghRetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { ghRetryDelays = old })
	return func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
}

func TestEnqueuePRRunsMutationPinnedToHead(t *testing.T) {
	argv := fakeEnqueueGh(t, false)
	a := newTestApp(t.TempDir())
	if err := a.EnqueuePR(QueueCandidate{Number: 5, NodeID: "PR_kwDO5", HeadOid: "abc123"}); err != nil {
		t.Fatalf("EnqueuePR: %v", err)
	}
	got := argv()
	want := []string{"api", "graphql", "-f", "query=" + enqueueMutation, "-f", "id=PR_kwDO5", "-f", "oid=abc123"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("gh argv = %q\nwant      %q", got, want)
	}
	if !strings.Contains(enqueueMutation, "enqueuePullRequest") || !strings.Contains(enqueueMutation, "expectedHeadOid:$oid") {
		t.Errorf("mutation must enqueue pinned to the expected head: %s", enqueueMutation)
	}
}

func TestEnqueuePRFailureCarriesGhMessage(t *testing.T) {
	fakeEnqueueGh(t, true)
	a := newTestApp(t.TempDir())
	err := a.EnqueuePR(QueueCandidate{Number: 5, NodeID: "PR_kwDO5", HeadOid: "abc123"})
	if err == nil || !strings.Contains(err.Error(), "not in a state to be enqueued") {
		t.Errorf("EnqueuePR error = %v, want gh's message", err)
	}
}

// TestSelfGatherCarriesQueueFields: the batched SELF query asks for the merge-queue
// fields, and the parse carries them onto the fact.
func TestSelfGatherCarriesQueueFields(t *testing.T) {
	q := buildSelfGraphQL("acme", "widgets", []int{5})
	if !strings.Contains(q, " id headRefOid isInMergeQueue ") {
		t.Errorf("self query must request id, headRefOid and isInMergeQueue: %s", q)
	}
	raw := []byte(`{"data":{"sf5":{"pullRequest":{"number":5,"baseRefName":"develop","reviewDecision":"APPROVED","mergeStateStatus":"CLEAN",` +
		`"id":"PR_kwDO5","headRefOid":"abc123","isInMergeQueue":true,` +
		`"commits":{"nodes":[]},"reviews":{"totalCount":0,"nodes":[]},"comments":{"totalCount":0,"nodes":[]}}}}}`)
	d, err := parseSelfDetails(raw)
	if err != nil {
		t.Fatal(err)
	}
	f := selfFact(d[5].pr, 0, 0, "me", time.Now(), botLoginSet())
	if f.NodeID != "PR_kwDO5" || f.HeadOid != "abc123" || !f.InMergeQueue {
		t.Errorf("fact lost the merge-queue fields: id=%q head=%q inQueue=%v", f.NodeID, f.HeadOid, f.InMergeQueue)
	}
}

// TestNewAppAutoQueuePrecedence: auto-queue follows env > config.json > on, and
// round-trips config.json.
func TestNewAppAutoQueuePrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_AUTOQUEUE", "")
	if a := NewApp(false, false); !a.AutoQueue {
		t.Errorf("auto-queue should default on")
	}
	off := false
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoQueue: &off})
	if a := NewApp(false, false); a.AutoQueue {
		t.Errorf("config off should win over the default")
	}
	t.Setenv("PANOPTICON_AUTOQUEUE", "1")
	if a := NewApp(false, false); !a.AutoQueue {
		t.Errorf("env should win over config")
	}
	on := true
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoQueue: &on})
	t.Setenv("PANOPTICON_AUTOQUEUE", "0")
	if a := NewApp(false, false); a.AutoQueue {
		t.Errorf("PANOPTICON_AUTOQUEUE=0 should turn it off over config")
	}
}
