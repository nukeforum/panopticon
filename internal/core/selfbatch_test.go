package core

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// batchGh installs a fake gh for the SELF batched path. `pr list` returns nums; each
// `api graphql` self query answers every sfN alias it was asked for (logging the alias
// count per call to a file) unless N is in missing. A PR in overflow reports
// hasNextPage on its check rollup and a passing check; its `pr view` (the fallback)
// returns a failing check. It returns readers for the per-call alias counts and the
// `pr view` call log.
func batchGh(t *testing.T, nums []int, overflow, missing map[int]bool) (batches func() []int, views func() []string) {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "graphql-calls")
	viewLog := filepath.Join(bin, "views")
	var list, over, miss []string
	for _, n := range nums {
		list = append(list, `{"number":`+strconv.Itoa(n)+`}`)
	}
	for n := range overflow {
		over = append(over, strconv.Itoa(n))
	}
	for n := range missing {
		miss = append(miss, strconv.Itoa(n))
	}
	script := `#!/bin/bash
OVER=" ` + strings.Join(over, " ") + ` "
MISS=" ` + strings.Join(miss, " ") + ` "
case "$1 $2" in
  "pr list") echo '[` + strings.Join(list, ",") + `]' ;;
  "search prs") echo '[]' ;;
  "pr view")
    echo "$3" >> "` + viewLog + `"
    echo "{\"number\":$3,\"title\":\"exact $3\",\"statusCheckRollup\":[{\"__typename\":\"CheckRun\",\"status\":\"COMPLETED\",\"conclusion\":\"FAILURE\",\"name\":\"check-101\"}],\"reviews\":[],\"comments\":[]}" ;;
  "api graphql")
    q="$*"
    ids=$(printf '%s' "$q" | grep -o 'sf[0-9]*:' | tr -d 'sf:')
    echo "$ids" | wc -w | tr -d ' ' >> "` + calls + `"
    out='{"data":{'; first=1
    for n in $ids; do
      case "$MISS" in *" $n "*) continue ;; esac
      more=false; case "$OVER" in *" $n "*) more=true ;; esac
      [ $first = 1 ] || out="$out,"; first=0
      out="$out\"sf$n\":{\"pullRequest\":{\"number\":$n,\"title\":\"pr $n\",\"url\":\"u$n\",\"headRefName\":\"h$n\",\"baseRefName\":\"b$n\",\"mergeStateStatus\":\"CLEAN\",\"updatedAt\":\"2026-08-12T23:00:00Z\",\"reviewThreads\":{\"nodes\":[]},\"commits\":{\"nodes\":[{\"commit\":{\"committedDate\":\"2026-08-10T00:00:00Z\",\"statusCheckRollup\":{\"contexts\":{\"pageInfo\":{\"hasNextPage\":$more},\"nodes\":[{\"__typename\":\"CheckRun\",\"status\":\"COMPLETED\",\"conclusion\":\"SUCCESS\",\"name\":\"ok\"}]}}}}]},\"reviews\":{\"totalCount\":0,\"nodes\":[]},\"comments\":{\"totalCount\":0,\"nodes\":[{\"author\":{\"login\":\"reviewer\",\"__typename\":\"User\"},\"createdAt\":\"2026-08-11T00:00:00Z\"}]}}}"
    done
    echo "$out}}" ;;
esac
`
	fake := filepath.Join(bin, "gh")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANOPTICON_GH", fake)
	t.Setenv("PANOPTICON_COLLECT_CMD", "")
	old := ghRetryDelays
	ghRetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { ghRetryDelays = old })
	oldLogin := ghLogin
	ghLogin = func() (string, string) { return "me", "" }
	t.Cleanup(func() { ghLogin = oldLogin })

	readLines := func(p string) []string {
		b, _ := os.ReadFile(p)
		return strings.Fields(string(b))
	}
	batches = func() []int {
		var out []int
		for _, l := range readLines(calls) {
			n, _ := strconv.Atoi(l)
			out = append(out, n)
		}
		return out
	}
	return batches, func() []string { return readLines(viewLog) }
}

func seq(from, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = from + i
	}
	return out
}

func gatherSelfApp(t *testing.T) *App {
	a := newTestApp(t.TempDir())
	a.Repo = "acme/widgets"
	return a
}

// 23 PRs → 3 batched queries of ≤selfBatchSize, no per-PR `pr view`, list order kept.
func TestGatherSelfBatchesAndKeepsOrder(t *testing.T) {
	nums := seq(100, 23)
	nums[0], nums[22] = nums[22], nums[0] // list order is not numeric
	batches, views := batchGh(t, nums, nil, nil)
	f, err := gatherSelfApp(t).Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := batches()
	sum := 0
	for _, b := range got {
		if b > selfBatchSize {
			t.Errorf("a batch asked for %d PRs (> %d)", b, selfBatchSize)
		}
		sum += b
	}
	if len(got) != 3 || sum != 23 {
		t.Errorf("want 3 batches covering 23 PRs, got %v", got)
	}
	if v := views(); len(v) != 0 {
		t.Errorf("no PR overflowed: pr view must not run, ran for %v", v)
	}
	if len(f.PRs) != 23 {
		t.Fatalf("want 23 facts, got %d", len(f.PRs))
	}
	for i, p := range f.PRs {
		if p.Number != nums[i] || p.Base != "b"+strconv.Itoa(nums[i]) || p.C != 0 {
			t.Errorf("fact %d: want #%d (base b%d, C=totalCount 0), got %+v", i, nums[i], nums[i], p)
		}
	}
}

// A PR whose check rollup overflows one page has its checks refetched exactly via `pr
// view`, so a failing check past the first 100 is not missed; its other fields (and
// every other PR) stay on the batched data.
func TestGatherSelfCheckOverflowFallsBack(t *testing.T) {
	_, views := batchGh(t, []int{7, 8}, map[int]bool{8: true}, nil)
	f, err := gatherSelfApp(t).Gather()
	if err != nil {
		t.Fatal(err)
	}
	if v := views(); len(v) != 1 || v[0] != "8" {
		t.Errorf("only the overflowing PR should be refetched, got %v", v)
	}
	if len(f.PRs) != 2 {
		t.Fatalf("the exact refetch must REPLACE the batched fact, not add one: got %d facts", len(f.PRs))
	}
	byNum := map[int]PRFact{}
	for _, p := range f.PRs {
		byNum[p.Number] = p
	}
	if p := byNum[8]; len(p.Fails) != 1 || p.Fails[0] != "check-101" {
		t.Errorf("overflow PR must use the exact pr view checks, got %+v", p)
	}
	if p := byNum[8]; p.Title != "pr 8" || p.Base != "b8" || p.LatestOthersActivityAt == nil {
		t.Errorf("overflow PR must keep the batched non-check fields, got %+v", p)
	}
	if p := byNum[7]; len(p.Fails) != 0 || p.Title != "pr 7" {
		t.Errorf("non-overflow PR must keep batched data, got %+v", p)
	}
	if f.PRs[0].Number != 7 || f.PRs[1].Number != 8 {
		t.Errorf("fallback must keep list order, got %d,%d", f.PRs[0].Number, f.PRs[1].Number)
	}
}

// A listed PR the batch returned nothing for fails the gather (never silently dropped,
// which would read as merged/closed).
func TestGatherSelfMissingPRFails(t *testing.T) {
	batchGh(t, []int{7, 8}, nil, map[int]bool{8: true})
	_, err := gatherSelfApp(t).Gather()
	if err == nil || !strings.Contains(err.Error(), "#8") {
		t.Errorf("want a gather failure naming #8, got %v", err)
	}
}

func TestGatherSelfNoOpenPRs(t *testing.T) {
	batches, _ := batchGh(t, nil, nil, nil)
	f, err := gatherSelfApp(t).Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.PRs) != 0 || len(batches()) != 0 {
		t.Errorf("no PRs: no facts and no graphql, got %d facts, batches %v", len(f.PRs), batches())
	}
}

// totalCount (not the page length) is the C/R diff signal; a missing rollup is no
// failure; a GraphQL Bot-typed author (e.g. flip-ci, which no login pattern catches)
// is not "others' activity".
func TestParseSelfDetailsCountsRollupAndBots(t *testing.T) {
	raw := []byte(`{"data":{"sf9":{"pullRequest":{"number":9,"commits":{"nodes":[{"commit":{"statusCheckRollup":null}}]},` +
		`"reviews":{"totalCount":250,"nodes":[{"author":{"login":"alice","__typename":"User"},"submittedAt":"2026-01-01T00:00:00Z"}]},` +
		`"comments":{"totalCount":140,"nodes":[{"author":{"login":"flip-ci","__typename":"Bot"},"createdAt":"2026-02-01T00:00:00Z"}]}}},` +
		`"sf10":{"pullRequest":null}}}`)
	d, err := parseSelfDetails(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d[10]; ok {
		t.Errorf("a null pullRequest must be omitted")
	}
	f := selfFact(d[9].pr, d[9].comments, d[9].reviews, "me", time.Now(), botLoginSet())
	if f.C != 140 || f.R != 250 {
		t.Errorf("want C/R from totalCount (140/250), got %d/%d", f.C, f.R)
	}
	if len(f.Fails) != 0 || d[9].moreChecks {
		t.Errorf("a null rollup is no failure and no overflow: %+v", f)
	}
	if f.LatestOthersActivityAt == nil || *f.LatestOthersActivityAt != "2026-01-01T00:00:00Z" {
		t.Errorf("the Bot-typed flip-ci comment must not count as others' activity, got %v", f.LatestOthersActivityAt)
	}
	if isBot("flip-ci", "", botLoginSet()) {
		t.Fatal("precondition: flip-ci is only detectable via __typename")
	}
}
