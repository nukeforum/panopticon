package core

import (
	"testing"
	"time"
)

// ---- gather: capture Buildkite build URLs for failing checks ----------------

func TestParseSelfPRsCapturesFailBuildURLs(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-08-13T00:00:00Z")
	raw := []byte(`[{"number":5,"title":"t","url":"u","isDraft":false,"reviewDecision":"","mergeStateStatus":"BLOCKED","updatedAt":"2026-08-12T23:00:00Z",
	 "statusCheckRollup":[
	   {"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"unit-tests","detailsUrl":"https://buildkite.com/acme/pipe/builds/123"},
	   {"__typename":"StatusContext","state":"FAILURE","context":"legacy-ci","targetUrl":"https://buildkite.com/acme/pipe/builds/124"},
	   {"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS","name":"lint","detailsUrl":"x"}
	 ],"reviews":[],"comments":[]}]`)
	prs, err := parseSelfPRs(raw, "me", now, botLoginSet())
	if err != nil {
		t.Fatal(err)
	}
	p := prs[0]
	// BOTH the failing CheckRun (unit-tests) AND the failing StatusContext (legacy-ci,
	// state FAILURE) count — Buildkite pipelines commonly report via commit-status
	// StatusContext entries, so ignoring them would miss real CI failures.
	if len(p.Fails) != 2 || p.Fails[0] != "unit-tests" || p.Fails[1] != "legacy-ci" {
		t.Fatalf("fails wrong: %v", p.Fails)
	}
	// The CheckRun's detailsUrl and the StatusContext's targetUrl are both captured.
	if len(p.FailDetails) != 2 ||
		p.FailDetails[0].URL != "https://buildkite.com/acme/pipe/builds/123" ||
		p.FailDetails[1].URL != "https://buildkite.com/acme/pipe/builds/124" {
		t.Fatalf("failDetails/URL wrong: %+v", p.FailDetails)
	}
}

// TestParseSelfPRsStatusContextStates locks the StatusContext state classification:
// FAILURE and ERROR count as failing; SUCCESS/PENDING/EXPECTED do not (a pending
// commit status surfaces as BLOCKED, not a CI job).
func TestParseSelfPRsStatusContextStates(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-08-13T00:00:00Z")
	raw := []byte(`[{"number":9,"title":"t","url":"u","isDraft":false,"reviewDecision":"","mergeStateStatus":"BLOCKED","updatedAt":"2026-08-12T23:00:00Z",
	 "statusCheckRollup":[
	   {"__typename":"StatusContext","state":"FAILURE","context":"buildkite/unit-tests","targetUrl":"a"},
	   {"__typename":"StatusContext","state":"ERROR","context":"buildkite/android-lint","targetUrl":"b"},
	   {"__typename":"StatusContext","state":"PENDING","context":"buildkite/integration","targetUrl":"c"},
	   {"__typename":"StatusContext","state":"EXPECTED","context":"buildkite/queued","targetUrl":"d"},
	   {"__typename":"StatusContext","state":"SUCCESS","context":"buildkite/format","targetUrl":"e"}
	 ],"reviews":[],"comments":[]}]`)
	prs, err := parseSelfPRs(raw, "me", now, botLoginSet())
	if err != nil {
		t.Fatal(err)
	}
	p := prs[0]
	if len(p.Fails) != 2 || p.Fails[0] != "buildkite/unit-tests" || p.Fails[1] != "buildkite/android-lint" {
		t.Fatalf("StatusContext failing-state classification wrong: %v", p.Fails)
	}
}

func TestDeriveCIFailures(t *testing.T) {
	url := "https://buildkite.com/acme/pipe/builds/9"
	f := Facts{PRs: []PRFact{{
		Number: 42, AuthoredByMe: true, Title: "t", URL: "u", MS: "CLEAN",
		Fails: []string{"unit-tests"}, FailDetails: []CheckRef{{Name: "unit-tests", URL: url}},
	}}}
	rm := Derive(f, PriorState{}, nil)
	if len(rm.CIFailures) != 1 || rm.CIFailures[0].Number != 42 {
		t.Fatalf("CIFailures wrong: %+v", rm.CIFailures)
	}
	if len(rm.CIFailures[0].URLs) != 1 || rm.CIFailures[0].URLs[0] != url {
		t.Errorf("CIFailure URL not carried: %+v", rm.CIFailures[0])
	}
}

// ---- CI dispatch eligibility (signature debounce) --------------------------

func TestEligibleJobsCIDispatch(t *testing.T) {
	now := time.Now()
	a := newTestApp(t.TempDir())
	a.AutoFix = "confirm"
	a.MaxJobs = 2
	rm := RenderModel{CIFailures: []CIFailure{{Number: 7, Checks: []string{"b", "a"}, URLs: []string{"u"}}}}

	aOff := newTestApp(t.TempDir())
	aOff.AutoFix = "off"
	aOff.MaxJobs = 2
	if got := aOff.EligibleJobs(rm, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); got != nil {
		t.Errorf("off should dispatch nothing")
	}
	got := a.EligibleJobs(rm, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now)
	if len(got) != 1 || got[0].Kind != "ci" || got[0].FailSig != "a,b" {
		t.Fatalf("ci dispatch wrong: %+v", got)
	}
	same := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "ci", State: JobRetried, FailSig: "a,b"}}}
	if got := a.EligibleJobs(rm, same, nil, nil, nil, now); len(got) != 0 {
		t.Errorf("same failing-set should be debounced, got %+v", got)
	}
	changed := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "ci", State: JobRetried, FailSig: "a"}}}
	if got := a.EligibleJobs(rm, changed, nil, nil, nil, now); len(got) != 1 {
		t.Errorf("changed failing-set should re-dispatch, got %+v", got)
	}
	active := &JobStore{Jobs: map[string]Job{"7": {Number: 7, Kind: "ci", State: JobRunning, FailSig: "a"}}}
	if got := a.EligibleJobs(rm, active, nil, nil, nil, now); len(got) != 0 {
		t.Errorf("active job should block, got %+v", got)
	}
	both := RenderModel{DirtySelf: []int{7}, CIFailures: []CIFailure{{Number: 7, Checks: []string{"a"}}}}
	if got := a.EligibleJobs(both, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); len(got) != 1 || got[0].Kind != "rebase" {
		t.Errorf("rebase should win over ci for same PR, got %+v", got)
	}
	a1 := newTestApp(t.TempDir())
	a1.AutoFix = "confirm"
	a1.MaxJobs = 1
	cap1 := RenderModel{DirtySelf: []int{1}, CIFailures: []CIFailure{{Number: 2, Checks: []string{"a"}}}}
	if got := a1.EligibleJobs(cap1, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, now); len(got) != 1 {
		t.Errorf("MaxJobs=1 should yield 1 intent, got %+v", got)
	}
}

func TestCIOffDisablesDispatch(t *testing.T) {
	a := newTestApp(t.TempDir())
	a.AutoFix = "off"
	a.MaxJobs = 2
	rm := RenderModel{CIFailures: []CIFailure{{Number: 7, Checks: []string{"a"}}}}
	if got := a.EligibleJobs(rm, &JobStore{Jobs: map[string]Job{}}, nil, nil, nil, time.Now()); got != nil {
		t.Errorf("AUTOFIX=off must not dispatch CI, got %+v", got)
	}
}
