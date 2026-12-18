package tui

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	zone "github.com/lrstanley/bubblezone/v2"

	"panopticon/internal/core"
)

// TestMain initializes the global bubblezone manager once for the whole tui test
// package, so checkbox zones are marked/scanned deterministically regardless of
// test ordering (zone.Scan is transparent — it strips its own markers, so this
// does not change any existing test's rendered content).
func TestMain(m *testing.M) {
	zone.NewGlobal()
	os.Exit(m.Run())
}

// begStubTUI mirrors the core PANOPTICON_BEG_CMD seam: canned status per phase, with
// NO real claude/Slack. Compose echoes back the batch's input channel
// ($PANOPTICON_BEG_CHANNEL) so per-channel grouping is preserved across batches; send
// records the approved message + channel to markerDir so tests can prove the send seam
// received the accepted draft.
func begStubTUI(markerDir string) string {
	return `if [ "$PANOPTICON_BEG_PHASE" = "send" ]; then ` +
		`printf '%s' "$PANOPTICON_MESSAGE" > "` + markerDir + `/sent.txt"; ` +
		`printf '%s' "$PANOPTICON_BEG_CHANNEL" > "` + markerDir + `/sent-channel.txt"; ` +
		`printf '%s' '{"status":"sent","summary":"drafted - open Slack to send"}' > "$PANOPTICON_STATUS_FILE"; ` +
		`else ` +
		`printf '{"status":"composed","summary":"please review","channel":"%s"}' "$PANOPTICON_BEG_CHANNEL" > "$PANOPTICON_STATUS_FILE"; ` +
		`fi`
}

func begApp(t *testing.T) *core.App {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_REPO", "")
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	a.Out, a.Err = io.Discard, io.Discard
	return a
}

// flattenCmd runs a (possibly tea.Batch) cmd and returns the first concrete msg.
func flattenCmd(c tea.Cmd) tea.Msg {
	if c == nil {
		return nil
	}
	msg := c()
	if bm, ok := msg.(tea.BatchMsg); ok {
		for _, inner := range bm {
			if inner == nil {
				continue
			}
			if m := inner(); m != nil {
				return m
			}
		}
		return nil
	}
	return msg
}

// ---- toggle logic + channel prompt + zone marking -------------------------

// TestBegPromptPrefill: the channel prompt starts from the last target used, else
// config.json's begChannel, else empty.
func TestBegPromptPrefill(t *testing.T) {
	a := begApp(t)
	m := NewModel(a, 0, 600)
	(&m).toggleBeg(11)
	if got := m.begInput.Value(); got != "" {
		t.Errorf("no begChannel and no last target: prefill %q, want empty", got)
	}
	m.begPromptOpen = false
	m.app.BegChannel = "#reviews"
	(&m).toggleBeg(12)
	if got := m.begInput.Value(); got != "#reviews" {
		t.Errorf("begChannel: prefill %q, want #reviews", got)
	}
	m.begPromptOpen = false
	m.begs.LastTarget = "#team"
	(&m).toggleBeg(13)
	if got := m.begInput.Value(); got != "#team" {
		t.Errorf("last target: prefill %q, want #team (it beats begChannel)", got)
	}
}

func TestBegToggleAndZoneRender(t *testing.T) {
	a := begApp(t)
	m := NewModel(a, 0, 600)
	m.width = 120
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 11, Title: "First PR", URL: "https://gh/11", Review: "👀", Merge: "🟢"},
	}}
	m.expanded = secSelf // expand SELF so its checkbox column + zones render

	// toggle-on opens the channel prompt (does not yet write the flag).
	(&m).toggleBeg(11)
	if !m.begPromptOpen || m.begPromptFor != 11 {
		t.Fatalf("toggle-on should open the channel prompt for #11")
	}
	if _, ok := m.begs.Flags["11"]; ok {
		t.Errorf("flag must not be written until the prompt is confirmed")
	}

	// confirming the prompt stores the (normalized) flag and persists.
	(&m).setBegTarget(11, "code-review")
	if f := m.begs.Flags["11"]; f.Target != "#code-review" || f.LastBegOn != "" {
		t.Errorf("setBegTarget should store a fresh normalized flag, got %+v", f)
	}
	if a.LoadBegs().Flags["11"].Target != "#code-review" {
		t.Errorf("flag not persisted to beg.json")
	}

	// Render: the flagged checkbox shows [x] and the beg-11 zone is registered.
	out := m.render()
	if !containsStripped(out, "[x]") {
		t.Errorf("flagged checkbox [x] missing from render: %q", out)
	}
	z := waitZone(t, "beg-11")
	if z.IsZero() {
		t.Errorf("beg-11 zone not registered after View render (mouse hit-testing would fail)")
	}

	// toggle-off clears the flag entirely.
	(&m).toggleBeg(11)
	if _, ok := m.begs.Flags["11"]; ok {
		t.Errorf("toggle-off must clear the flag")
	}
	if _, ok := a.LoadBegs().Flags["11"]; ok {
		t.Errorf("toggle-off must persist the cleared flag")
	}
}

// drainBatch runs cmd (possibly a tea.Batch) and feeds every resulting concrete msg
// back through m.Update, so async compose/send commands settle synchronously in tests.
func drainBatch(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	msg := cmd()
	feed := func(mm tea.Msg) {
		if mm == nil {
			return
		}
		nm, _ := m.Update(mm)
		*m = nm.(Model)
	}
	if bm, ok := msg.(tea.BatchMsg); ok {
		for _, inner := range bm {
			if inner == nil {
				continue
			}
			feed(inner())
		}
		return
	}
	feed(msg)
}

// ---- B (manual "beg now") -> compose -> stage draft -> d review -> accept posts ----

func TestBegManualComposeReviewAccept(t *testing.T) {
	claudeMarker := installClaudeShimTUI(t)
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_BEG_CMD", begStubTUI(mdir))
	t.Setenv("PANOPTICON_TODAY", "2026-08-14") // a Friday (weekday)

	a := begApp(t)
	// Two SELF PRs flagged for the same channel, neither begged yet.
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}
	bs.Flags["41"] = core.BegFlag{Target: "#code-review"}
	if err := a.SaveBegs(bs); err != nil {
		t.Fatal(err)
	}

	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 41, Title: "b", URL: "https://gh/41", Review: "👀"},
		{Number: 37, Title: "a", URL: "https://gh/37", Review: "👀"},
	}}

	// B -> a compose command; beg must NOT create a Jobs entry (review panel is the surface).
	nm, cmd := m.Update(tea.KeyPressMsg{Code: 'B', Text: "B"})
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("B with eligible flagged PRs must dispatch a compose command")
	}
	if len(m.jobList()) != 0 {
		t.Fatalf("beg must NOT create a Jobs entry, got %+v", m.jobList())
	}
	// Run compose -> one review draft staged (both PRs, single channel).
	drainBatch(t, &m, cmd)
	if len(m.begDrafts) != 1 {
		t.Fatalf("compose should stage exactly one draft, got %+v", m.begDrafts)
	}
	d := m.begDrafts[0]
	if d.Channel != "#code-review" || d.Message != "please review" || len(d.PRs) != 2 {
		t.Fatalf("draft not staged as expected: %+v", d)
	}

	// Indicator visible in the pinned header.
	if !containsStripped(m.render(), "beg drafts: 1 ready") || !containsStripped(m.render(), "d beg drafts") {
		t.Errorf("header should show the beg-drafts indicator, and the tip line d, when a draft pends")
	}

	// d opens the review panel and lists the draft (channel + message).
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m = nm.(Model)
	if !m.begReviewOpen {
		t.Fatal("d should open the beg-review panel")
	}
	pv := strippedOut(m.render())
	if !strings.Contains(pv, "Beg Review") || !strings.Contains(pv, "#code-review") || !strings.Contains(pv, "please review") {
		t.Errorf("review panel should list the channel + composed message:\n%s", pv)
	}

	// a accepts -> posts via the send stub.
	nm, cmd = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("accept must dispatch a send command")
	}
	drainBatch(t, &m, cmd)

	// Draft cleared, panel auto-closed, indicator gone.
	if len(m.begDrafts) != 0 {
		t.Errorf("accepted draft should be cleared, got %+v", m.begDrafts)
	}
	if m.begReviewOpen {
		t.Errorf("review panel should auto-close once the last draft is sent")
	}
	if containsStripped(m.render(), "beg drafts:") {
		t.Errorf("indicator should be absent after the last draft is sent")
	}

	// The approved message + channel reached the send stub; lastBegOn stamped for BOTH PRs.
	if b, _ := os.ReadFile(filepath.Join(mdir, "sent.txt")); string(b) != "please review" {
		t.Errorf("approved message not passed to send: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(mdir, "sent-channel.txt")); strings.TrimSpace(string(b)) != "#code-review" {
		t.Errorf("send seam not invoked with the draft's channel: %q", string(b))
	}
	saved := a.LoadBegs()
	for _, n := range []int{37, 41} {
		if f := saved.Flags[strconv.Itoa(n)]; f.LastBegOn != "2026-08-14" {
			t.Errorf("lastBegOn not stamped for #%d: %+v", n, f)
		}
	}
	if _, err := os.Stat(claudeMarker); err == nil {
		t.Errorf("real claude fired during beg (stub seam bypassed)")
	}
}

// ---- clock trigger on a collect tick: grouped per channel; guards honored ----

func TestBegClockTickEligibility(t *testing.T) {
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_BEG_CMD", begStubTUI(mdir))
	t.Setenv("PANOPTICON_TODAY", "2026-08-14") // a Friday (weekday)

	a := begApp(t)
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}                          // eligible
	bs.Flags["41"] = core.BegFlag{Target: "#platform"}                             // eligible (other channel)
	bs.Flags["52"] = core.BegFlag{Target: "#code-review", LastBegOn: "2026-08-14"} // begged today -> skip
	bs.Flags["88"] = core.BegFlag{Target: "#code-review"}                          // APPROVED -> skip
	_ = a.SaveBegs(bs)

	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40

	rm := core.RenderModel{GeneratedAt: "t", Table1: []core.Row{
		{Number: 37, URL: "https://gh/37", Review: "👀"},
		{Number: 41, URL: "https://gh/41", Review: "👀"},
		{Number: 52, URL: "https://gh/52", Review: "👀"},
		{Number: 88, URL: "https://gh/88", Review: "✅"}, // approved
	}}
	// A weekday collect tick dispatches compose for the eligible PRs (grouped per channel).
	nm, cmd := m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State)})
	m = nm.(Model)
	if cmd == nil {
		t.Fatal("a weekday tick with eligible flagged PRs must dispatch compose commands")
	}
	drainBatch(t, &m, cmd)

	if len(m.begDrafts) != 2 {
		t.Fatalf("want 2 per-channel drafts (approved/begged-today excluded), got %+v", m.begDrafts)
	}
	// Sorted by channel: #code-review (37 only), #platform (41).
	if m.begDrafts[0].Channel != "#code-review" || len(m.begDrafts[0].PRs) != 1 || m.begDrafts[0].PRs[0] != 37 {
		t.Errorf("#code-review draft should cover exactly [37]: %+v", m.begDrafts[0])
	}
	if m.begDrafts[1].Channel != "#platform" || len(m.begDrafts[1].PRs) != 1 || m.begDrafts[1].PRs[0] != 41 {
		t.Errorf("#platform draft should cover exactly [41]: %+v", m.begDrafts[1])
	}

	// A SECOND tick must NOT recompose (drafts still pending -> deduped, no re-spawn).
	nm, cmd = m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State)})
	m = nm.(Model)
	drainBatch(t, &m, cmd)
	if len(m.begDrafts) != 2 {
		t.Errorf("pending drafts must not be recomposed on the next tick, got %+v", m.begDrafts)
	}
}

// ---- weekend tick refuses ----------------------------------------------------

func TestBegClockTickWeekendRefused(t *testing.T) {
	mdir := t.TempDir()
	t.Setenv("PANOPTICON_BEG_CMD", begStubTUI(mdir))
	t.Setenv("PANOPTICON_TODAY", "2026-08-15") // a Saturday

	a := begApp(t)
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}
	_ = a.SaveBegs(bs)

	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	rm := core.RenderModel{GeneratedAt: "t", Table1: []core.Row{{Number: 37, URL: "https://gh/37", Review: "👀"}}}
	nm, cmd := m.Update(collectDoneMsg{rm: rm, newStored: core.StateToPrior(rm.State)})
	m = nm.(Model)
	drainBatch(t, &m, cmd)
	if len(m.begDrafts) != 0 {
		t.Errorf("a weekend tick must not compose any beg draft, got %+v", m.begDrafts)
	}
}

// ---- review panel: move + reject discards without stamping -------------------

func TestBegReviewRejectDiscards(t *testing.T) {
	t.Setenv("PANOPTICON_TODAY", "2026-08-14")
	a := begApp(t)
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}
	bs.Flags["41"] = core.BegFlag{Target: "#platform"}
	_ = a.SaveBegs(bs)

	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	m.begDrafts = []core.BegDraft{
		{Channel: "#code-review", Message: "msg a", PRs: []int{37}},
		{Channel: "#platform", Message: "msg b", PRs: []int{41}},
	}

	// d opens the review panel.
	nm, _ := m.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m = nm.(Model)
	if !m.begReviewOpen {
		t.Fatal("d should open the review panel")
	}
	// ↓ moves to the second draft (#platform).
	nm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = nm.(Model)
	if m.begReviewSel != 1 {
		t.Fatalf("down should select draft 1, got %d", m.begReviewSel)
	}
	// x discards the selected (#platform) draft.
	nm, _ = m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = nm.(Model)
	if len(m.begDrafts) != 1 || m.begDrafts[0].Channel != "#code-review" {
		t.Fatalf("x should discard the #platform draft only, got %+v", m.begDrafts)
	}
	// Reject never stamps lastBegOn (so the PR can recompose another day).
	saved := a.LoadBegs()
	for _, n := range []int{37, 41} {
		if f := saved.Flags[strconv.Itoa(n)]; f.LastBegOn != "" {
			t.Errorf("reject must not stamp lastBegOn for #%d: %+v", n, f)
		}
	}
	// esc closes the panel (one draft still pending).
	nm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = nm.(Model)
	if m.begReviewOpen {
		t.Error("esc should close the review panel")
	}
}

// ---- indicator: present when pending, absent when none, width-safe -----------

func TestBegDraftsIndicator(t *testing.T) {
	a := begApp(t)
	m := NewModel(a, 0, 600)
	m.width, m.height = 100, 40
	m.cached = core.RenderModel{GeneratedAt: "t", Table1: []core.Row{{Number: 5, URL: "u", Review: "👀"}}}

	if containsStripped(m.render(), "beg drafts:") {
		t.Error("indicator must be absent when no drafts pend")
	}

	m.begDrafts = []core.BegDraft{{Channel: "#code-review", Message: "m", PRs: []int{5}}}
	out := m.render()
	if !containsStripped(out, "beg drafts: 1 ready") {
		t.Errorf("indicator should appear when a draft pends:\n%s", strippedOut(out))
	}
	// Width-safe: no rendered line exceeds the terminal width.
	for _, ln := range splitLines(out) {
		if w := visibleWidth(ln); w > m.width {
			t.Errorf("line overflows terminal width %d (got %d): %q", m.width, w, ln)
		}
	}
}

// ---- B guard: weekend refuses, sets an action message, dispatches nothing ---

func TestBegTriggerWeekendRefused(t *testing.T) {
	t.Setenv("PANOPTICON_TODAY", "2026-08-15") // a Saturday
	a := begApp(t)
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}
	_ = a.SaveBegs(bs)

	m := NewModel(a, 0, 600)
	m.width = 120
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 37, URL: "https://gh/37"}}}

	nm, cmd := m.Update(tea.KeyPressMsg{Code: 'B', Text: "B"})
	m = nm.(Model)
	if cmd != nil {
		t.Errorf("weekend B must not dispatch any job")
	}
	if len(m.jobList()) != 0 {
		t.Errorf("weekend B must not create a job")
	}
	if !containsStripped(m.render(), "weekend") {
		t.Errorf("weekend refusal should surface a reason in the action bar; actionMsg=%q", m.actionMsg)
	}
}

// ---- channel-prompt Esc cancels (leaves PR unflagged) ----------------------

func TestBegPromptEscLeavesUnflagged(t *testing.T) {
	a := begApp(t)
	m := NewModel(a, 0, 600)
	m.width = 120
	m.cached = core.RenderModel{Table1: []core.Row{{Number: 11, URL: "u"}}}

	(&m).toggleBeg(11)
	if !m.begPromptOpen {
		t.Fatal("prompt should be open")
	}
	nm, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = nm.(Model)
	if m.begPromptOpen {
		t.Errorf("Esc should close the prompt")
	}
	if _, ok := m.begs.Flags["11"]; ok {
		t.Errorf("Esc must leave the PR unflagged")
	}
}

// ---- layout: checkboxes do not overflow the width budget -------------------

func TestBegCheckboxNoOverflow(t *testing.T) {
	const width = 80
	const right = 2
	a := begApp(t)
	bs := a.LoadBegs()
	bs.Flags["37"] = core.BegFlag{Target: "#code-review"}                          // [x]
	bs.Flags["41"] = core.BegFlag{Target: "#code-review", LastBegOn: "2026-08-14"} // [.]
	_ = a.SaveBegs(bs)
	t.Setenv("PANOPTICON_TODAY", "2026-08-14")

	m := NewModel(a, 0, 600)
	m.width = width
	m.cached = core.RenderModel{Table1: []core.Row{
		{Number: 41, Title: "A rather long pull request title that pushes toward the right edge", URL: "https://gh/41", Review: "🔴", Merge: "💥", Flags: "❌"},
		{Number: 37, Title: "Another long-ish title here for measure", URL: "https://gh/37", Review: "✅", Merge: "🟢"},
		{Number: 99, Title: "Unflagged one", URL: "https://gh/99", Review: "👀", Merge: "🟢"},
	}}
	m.expanded = secSelf // expand SELF so the checkbox column renders

	out := m.render()
	budget := width - right
	for _, ln := range splitLines(out) {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("line overflows usable width %d (got %d): %q", budget, w, ln)
		}
	}
	// The three checkbox variants are all present.
	for _, want := range []string{"[x]", "[.]", "[ ]"} {
		if !containsStripped(out, want) {
			t.Errorf("expected checkbox variant %q in render", want)
		}
	}
}

// ---- helpers ---------------------------------------------------------------

func waitZone(t *testing.T, id string) *zone.ZoneInfo {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if z := zone.Get(id); !z.IsZero() {
			return z
		}
		time.Sleep(5 * time.Millisecond)
	}
	return zone.Get(id)
}

func containsStripped(out, sub string) bool {
	return indexStripped(out, sub) >= 0
}

func indexStripped(out, sub string) int {
	// zone.Scan already ran in View(); escRe strips SGR/OSC so plain matches work.
	stripped := escRe.ReplaceAllString(out, "")
	for i := 0; i+len(sub) <= len(stripped); i++ {
		if stripped[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}
