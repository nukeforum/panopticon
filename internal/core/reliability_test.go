package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// flakyGh installs a fake gh that fails its first `failures` invocations with the
// given stderr (exit 1), then prints okOut. It returns a func reporting how many
// times gh was invoked. Retry sleeps are zeroed for the test.
func flakyGh(t *testing.T, failures int, stderr, okOut string) func() int {
	t.Helper()
	bin := t.TempDir()
	count := filepath.Join(bin, "count")
	stderrFile := filepath.Join(bin, "stderr")
	okFile := filepath.Join(bin, "ok")
	_ = os.WriteFile(stderrFile, []byte(stderr), 0o644)
	_ = os.WriteFile(okFile, []byte(okOut), 0o644)
	script := `#!/bin/bash
n=$(( $(cat "` + count + `" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "` + count + `"
if [ "$n" -le ` + strconv.Itoa(failures) + ` ]; then cat "` + stderrFile + `" >&2; exit 1; fi
cat "` + okFile + `"
`
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	old := ghRetryDelays
	ghRetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { ghRetryDelays = old })
	return func() int {
		b, _ := os.ReadFile(count)
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		return n
	}
}

// The exact stderr from the 2026-12-01 failure that aborted a whole gather.
const resetStderr = `Post "https://api.github.com/graphql": read tcp 192.0.2.10:58608->198.51.100.6:443: read: connection reset by peer`

func TestExecGhRetriesTransientFailure(t *testing.T) {
	calls := flakyGh(t, 1, resetStderr, "ok\n")
	out, _, err := execGh("pr", "view", "1")
	if err != nil {
		t.Fatalf("a single connection reset must be retried, got err=%v", err)
	}
	if string(out) != "ok\n" || calls() != 2 {
		t.Errorf("want success on attempt 2, got out=%q calls=%d", out, calls())
	}
}

// The exact stderr from the 2026-12-10 failure: GitHub answered `gh api user --jq .login`
// with a body that was not JSON, and the gather aborted on "could not resolve login".
const nonJSONStderr = `invalid character 'o' in literal null (expecting 'u')`

func TestExecGhRetriesNonJSONResponse(t *testing.T) {
	for _, stderr := range []string{nonJSONStderr, "no healthy upstream", "unexpected end of JSON input"} {
		calls := flakyGh(t, 1, stderr, "me\n")
		if out, _, err := execGh("api", "user", "--jq", ".login"); err != nil || string(out) != "me\n" || calls() != 2 {
			t.Errorf("%q must be retried: out=%q err=%v calls=%d", stderr, out, err, calls())
		}
	}
}

// TestGhRepoViewRetries: start's repo lookup rides out a blip like every other gh call.
func TestGhRepoViewRetries(t *testing.T) {
	calls := flakyGh(t, 1, resetStderr, "acme/widgets\n")
	if got := ghRepoView(); got != "acme/widgets" || calls() != 2 {
		t.Errorf("ghRepoView = %q after %d calls, want acme/widgets on the retry", got, calls())
	}
}

func TestExecGhGivesUpAfterMaxRetries(t *testing.T) {
	calls := flakyGh(t, 99, "HTTP 502: Bad Gateway", "ok\n")
	_, se, err := execGh("pr", "view", "1")
	if err == nil {
		t.Fatal("a persistent failure must still be reported")
	}
	if want := 1 + len(ghRetryDelays); calls() != want {
		t.Errorf("want %d attempts, got %d", want, calls())
	}
	if !strings.Contains(se, "502") {
		t.Errorf("final stderr should be surfaced, got %q", se)
	}
}

func TestExecGhDoesNotRetryDeterministicFailure(t *testing.T) {
	calls := flakyGh(t, 99, "GraphQL: Could not resolve to a PullRequest with the number of 1.", "ok\n")
	if _, _, err := execGh("pr", "view", "1"); err == nil {
		t.Fatal("expected failure")
	}
	if calls() != 1 {
		t.Errorf("a non-transient failure must fail fast (1 call), got %d", calls())
	}
}

func TestTransientGhFailureClassification(t *testing.T) {
	for _, s := range []string{resetStderr, "HTTP 503: Service Unavailable", "net/http: TLS handshake timeout",
		"dial tcp: lookup api.github.com: no such host", "Something went wrong while executing your query."} {
		if !transientGhFailure(s) {
			t.Errorf("should be transient: %q", s)
		}
	}
	for _, s := range []string{"", "HTTP 401: Bad credentials", "To get started with GitHub CLI, please run:  gh auth login",
		"GraphQL: Could not resolve to a PullRequest"} {
		if transientGhFailure(s) {
			t.Errorf("should NOT be transient: %q", s)
		}
	}
}

// One batched self query hitting a connection reset must not abort the whole gather.
func TestGatherSurvivesTransientBatchFailure(t *testing.T) {
	bin := t.TempDir()
	flag := filepath.Join(bin, "failed-once")
	script := `#!/bin/bash
case "$1 $2" in
  "pr list") echo '[{"number":5}]' ;;
  "search prs") echo '[]' ;;
  "api graphql")
    if [ ! -e "` + flag + `" ]; then touch "` + flag + `"; echo '` + resetStderr + `' >&2; exit 1; fi
    echo '{"data":{"sf5":{"pullRequest":{"number":5,"title":"self","url":"u5","headRefName":"feat","baseRefName":"develop","isDraft":false,"reviewDecision":"","mergeStateStatus":"DIRTY","updatedAt":"2026-08-12T23:00:00Z","reviewThreads":{"nodes":[]},"commits":{"nodes":[]},"reviews":{"totalCount":0,"nodes":[]},"comments":{"totalCount":0,"nodes":[]}}}}}' ;;
esac
`
	fake := filepath.Join(bin, "gh")
	_ = os.WriteFile(fake, []byte(script), 0o755)
	t.Setenv("PANOPTICON_GH", fake)
	t.Setenv("PANOPTICON_COLLECT_CMD", "")
	old := ghRetryDelays
	ghRetryDelays = []time.Duration{0, 0}
	defer func() { ghRetryDelays = old }()
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	defer func() { ghLogin = oldLogin }()

	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	facts, err := a.Gather()
	if err != nil {
		t.Fatalf("gather must survive one transient batch failure: %v", err)
	}
	if len(facts.PRs) != 1 || facts.PRs[0].Branch != "feat" || facts.PRs[0].Base != "develop" {
		t.Errorf("want PR 5 with head feat / base develop, got %+v", facts.PRs)
	}
}

// ---- disposition carry-forward --------------------------------------------

func TestDeriveCarriesForwardUnresolvedDroppedPR(t *testing.T) {
	f := Facts{PRs: []PRFact{{Number: 70, AuthoredByMe: true, Title: "kept", URL: "u70"}}}
	stored := PriorState{"70": {}, "98": {RD: "APPROVED", MS: "CLEAN"}, "99": {}}
	mc := []DispRec{{Number: 99, Title: "gone", URL: "u99", Disposition: "merged"}}
	rm := Derive(f, stored, mc)
	if _, ok := rm.State["99"]; ok {
		t.Errorf("resolved (merged) PR 99 should be pruned")
	}
	got, ok := rm.State["98"]
	if !ok {
		t.Fatalf("PR 98 left the live set with no disposition: its state must be kept so the lookup retries")
	}
	if p := StateToPrior(map[string]interface{}{"98": got})["98"]; p.RD != "APPROVED" || p.MS != "CLEAN" {
		t.Errorf("carried state should be the stored record, got %+v", p)
	}
	for _, n := range rm.Notifications {
		if n.Number == 98 {
			t.Errorf("an unresolved PR must not notify: %+v", n)
		}
	}
}

func TestDeriveNoDroppedPRsKeepsOnlyLive(t *testing.T) {
	f := Facts{PRs: []PRFact{{Number: 70, AuthoredByMe: true}}}
	rm := Derive(f, PriorState{}, nil)
	if len(rm.State) != 1 {
		t.Errorf("empty prior state: want only the live PR, got %v", rm.State)
	}
}

func dispositionGh(t *testing.T, stdout string, exit int) {
	t.Helper()
	bin := t.TempDir()
	fake := filepath.Join(bin, "gh")
	script := "#!/bin/bash\necho '" + stdout + "'\nexit " + strconv.Itoa(exit) + "\n"
	_ = os.WriteFile(fake, []byte(script), 0o755)
	t.Setenv("PANOPTICON_GH", fake)
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
}

func TestComputeMergedClosedStillOpenIsUnresolved(t *testing.T) {
	dispositionGh(t, `{"state":"OPEN","mergedAt":null,"title":"t","url":"u"}`, 0)
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	if mc := a.ComputeMergedClosed(nil, PriorState{"42": {}}); len(mc) != 0 {
		t.Errorf("a still-OPEN PR must not be reported closed, got %+v", mc)
	}
}

func TestComputeMergedClosedLookupFailureIsUnresolved(t *testing.T) {
	dispositionGh(t, "", 1)
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	if mc := a.ComputeMergedClosed(nil, PriorState{"42": {}}); len(mc) != 0 {
		t.Errorf("a failed lookup must yield no record, got %+v", mc)
	}
}

func TestComputeMergedClosedResolvesMergedAndClosed(t *testing.T) {
	dispositionGh(t, `{"state":"MERGED","mergedAt":"2026-12-01T00:00:00Z","title":"t","url":"u"}`, 0)
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	if mc := a.ComputeMergedClosed(nil, PriorState{"42": {}}); len(mc) != 1 || mc[0].Disposition != "merged" {
		t.Errorf("want merged, got %+v", mc)
	}
	dispositionGh(t, `{"state":"CLOSED","mergedAt":null,"title":"t","url":"u"}`, 0)
	if mc := a.ComputeMergedClosed(nil, PriorState{"42": {}}); len(mc) != 1 || mc[0].Disposition != "closed" {
		t.Errorf("want closed, got %+v", mc)
	}
}

// ---- branch/base reach the job prompt --------------------------------------

func TestParseSelfPRsCarriesBase(t *testing.T) {
	raw := []byte(`[{"number":5,"headRefName":"feat","baseRefName":"release/1.2","statusCheckRollup":[],"reviews":[],"comments":[]}]`)
	prs, err := parseSelfPRs(raw, "me", time.Now(), botLoginSet())
	if err != nil || len(prs) != 1 || prs[0].Branch != "feat" || prs[0].Base != "release/1.2" {
		t.Fatalf("want head feat / base release/1.2, got %+v err=%v", prs, err)
	}
	rm := Derive(Facts{PRs: prs}, PriorState{}, nil)
	if len(rm.Table1) != 1 || rm.Table1[0].Base != "release/1.2" {
		t.Errorf("Table1 row must carry the base, got %+v", rm.Table1)
	}
}

func TestPromptNamesHeadAndBase(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	for _, kind := range []string{"rebase", "ci", "feedback"} {
		p := a.SystemPromptFor(Job{Number: 5, Kind: kind, Branch: "feat", Base: "develop"})
		if !strings.Contains(p, `head "feat", base "develop"`) {
			t.Errorf("%s system prompt must name head/base: %s", kind, p)
		}
	}
	if s := a.SeedFor(Job{Number: 5, Kind: "rebase", Branch: "feat", Base: "develop"}); !strings.Contains(s, `"feat"`) || !strings.Contains(s, `"develop"`) {
		t.Errorf("the rebase seed names the branches it rebases: %s", s)
	}
}

// ---- directory lock ---------------------------------------------------------

func TestTryLockExcludesSecondHolder(t *testing.T) {
	a := newTestApp(t.TempDir())
	l, err := a.TryLock("watch")
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	_, err = a.TryLock("poll")
	var le *LockedError
	if !errors.As(err, &le) {
		t.Fatalf("second lock must fail with LockedError, got %v", err)
	}
	if le.Mode != "watch" || le.PID != os.Getpid() {
		t.Errorf("holder should be reported, got %+v", le)
	}
	l.Release()
	l2, err := a.TryLock("poll")
	if err != nil {
		t.Fatalf("lock must be re-acquirable after release: %v", err)
	}
	l2.Release()
	(*DirLock)(nil).Release() // nil-safe
}

func TestPollRefusesWhileLocked(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_COLLECT_CMD", "echo SHOULD-NOT-RUN; exit 1")
	holder := newTestApp(dir)
	l, err := holder.TryLock("watch")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	a := NewApp(false, false)
	var errb bytes.Buffer
	a.Out, a.Err = &bytes.Buffer{}, &errb
	if code := a.RunPoll([]string{"--repo", "acme/widgets"}); code != 1 {
		t.Errorf("poll must refuse while another panopticon holds the lock, code=%d", code)
	}
	if !strings.Contains(errb.String(), "watch, pid") {
		t.Errorf("refusal should name the holder: %q", errb.String())
	}
}

func shrinkCancelTimers(t *testing.T) {
	ack, lk, every := cancelAckTimeout, cancelLockTimeout, cancelPollEvery
	cancelAckTimeout, cancelLockTimeout, cancelPollEvery = 300*time.Millisecond, 300*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { cancelAckTimeout, cancelLockTimeout, cancelPollEvery = ack, lk, every })
}

// With a watch holding the lock, cancel must NOT edit jobs.json (watch would clobber it)
// but hand watch a request, and succeed once watch applies it.
func TestCancelHandsOffToRunningWatch(t *testing.T) {
	shrinkCancelTimers(t)
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadJobs()
	s.Put(Job{Number: 6, Kind: "rebase", State: JobRunning})
	_ = a.SaveJobs(s)

	watch := newTestApp(dir)
	l, err := watch.TryLock("watch")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	done := make(chan struct{})
	go func() { // a stand-in watch tick: apply the request
		defer close(done)
		for i := 0; i < 200; i++ {
			if reqs := watch.PendingCancelRequests(); len(reqs) == 1 && reqs[0] == 6 {
				watch.ClearCancelRequest(6)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	if code := a.RunCancel([]string{"6"}); code != 0 {
		t.Errorf("cancel via watch should succeed once applied, code=%d err=%s", code, a.Err)
	}
	<-done
	if j, _ := a.LoadJobs().Get(6); j.State != JobRunning {
		t.Errorf("CLI must not write jobs.json while watch owns it, got %s", j.State)
	}
}

func TestCancelReportsUnappliedRequest(t *testing.T) {
	shrinkCancelTimers(t)
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadJobs()
	s.Put(Job{Number: 6, Kind: "rebase", State: JobRunning})
	_ = a.SaveJobs(s)
	l, err := newTestApp(dir).TryLock("watch")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if code := a.RunCancel([]string{"6"}); code != 1 {
		t.Errorf("an unacknowledged request must not report success, code=%d", code)
	}
	if !a.CancelRequestPending(6) {
		t.Errorf("the request should stay queued for watch's next tick")
	}
}

func TestCancelWaitsOutShortLivedHolderThenTimesOut(t *testing.T) {
	shrinkCancelTimers(t)
	dir := t.TempDir()
	a := newTestApp(dir)
	s := a.LoadJobs()
	s.Put(Job{Number: 6, Kind: "rebase", State: JobRunning})
	_ = a.SaveJobs(s)
	l, err := newTestApp(dir).TryLock("poll")
	if err != nil {
		t.Fatal(err)
	}
	if code := a.RunCancel([]string{"6"}); code != 1 {
		t.Errorf("cancel should time out behind a stuck poll, code=%d", code)
	}
	l.Release()
	if code := a.RunCancel([]string{"6"}); code != 0 {
		t.Errorf("cancel with no holder should apply directly, code=%d", code)
	}
	if j, _ := a.LoadJobs().Get(6); j.State != JobCancelled {
		t.Errorf("direct cancel must persist, got %s", j.State)
	}
	if a.CancelRequestPending(6) {
		t.Errorf("direct cancel must not leave a request behind")
	}
}

// A merged PR's record names its head branch and last commit: the merged-worktree
// clean-up needs both to know which worktree is finished.
func TestComputeMergedClosedCarriesTheHeadBranchAndCommit(t *testing.T) {
	bin := t.TempDir()
	fake := filepath.Join(bin, "gh")
	// Answers only when asked for the head fields, so a lookup that omits them fails.
	script := `#!/bin/bash
case "$*" in
  *headRefName*headRefOid*) echo '{"state":"MERGED","mergedAt":"2026-12-01T00:00:00Z","title":"t","url":"u","baseRefName":"develop","headRefName":"feature","headRefOid":"abc123"}' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	t.Setenv("PANOPTICON_DISPOSITION_CMD", "")
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	mc := a.ComputeMergedClosed(nil, PriorState{"42": {}})
	if len(mc) != 1 || mc[0].Branch != "feature" || mc[0].Head != "abc123" || mc[0].Base != "develop" {
		t.Errorf("want branch feature at abc123 into develop, got %+v", mc)
	}
}
