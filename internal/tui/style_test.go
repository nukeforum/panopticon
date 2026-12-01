package tui

import (
	"strconv"
	"strings"
	"testing"

	"panopticon/internal/core"

	zone "github.com/lrstanley/bubblezone/v2"
)

// styleApp builds a deterministic in-memory model app for the Phase B visual tests
// (no async collect, no git/claude/Slack). color toggles PANOPTICON_COLOR.
func styleApp(t *testing.T, color bool) *core.App {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_NOTIFY", "0")
	t.Setenv("PANOPTICON_REPO", "")
	if color {
		t.Setenv("PANOPTICON_COLOR", "1")
	} else {
		t.Setenv("PANOPTICON_COLOR", "0")
	}
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	return a
}

// sampleModel wires a model with a representative SELF row (changes-requested +
// conflict + failing flags), the two notify lists, and a failed job so every
// colorable state and all four panels are exercised.
func sampleModel(t *testing.T, a *core.App, width int) Model {
	t.Helper()
	m := NewModel(a, 0, 600)
	m.width = width
	m.cached = core.RenderModel{
		GeneratedAt: "2026-08-14T00:00:00Z",
		Table1: []core.Row{
			{Number: 41, Title: "Changes requested with a conflict and failing CI", URL: "https://gh/41", Review: "🔴", Merge: "💥", Flags: "🕒 ❌"},
			{Number: 37, Title: "Approved and clean", URL: "https://gh/37", Review: "✅", Merge: "🟢"},
			{Number: 22, Title: "Awaiting review", URL: "https://gh/22", Review: "👀", Merge: "🟢", Changed: true},
		},
		Responses: []core.ListRow{{Number: 41, Title: "Changes requested with a conflict and failing CI", URL: "https://gh/41"}},
		Commits:   []core.ListRow{{Number: 88, Title: "Someone elses PR got new commits", URL: "https://gh/88", New: true}},
	}
	m.jobs.Put(core.Job{Number: 41, Kind: "ci", State: core.JobFailed, Error: "could not resolve"})
	m.expanded = secSelf // expand SELF so its bordered panel + rows render
	return m
}

// TestPanelColorPresentWhenOn asserts the restyle emits panel-border and title SGR
// (and glyph tint) when PANOPTICON_COLOR is on, across a representative frame.
func TestPanelColorPresentWhenOn(t *testing.T) {
	a := styleApp(t, true)
	m := sampleModel(t, a, 100)
	out := m.render()

	if !strings.Contains(out, "\x1b[38;5;39m") {
		t.Errorf("SELF panel border color (fg 39) absent with color on")
	}
	// A box-drawing border is present.
	if !strings.Contains(out, "╭") || !strings.Contains(out, "╰") {
		t.Errorf("panel box-drawing borders absent")
	}
	// Glyph / state tint (raw SGR) is present somewhere in the frame.
	if !strings.Contains(out, "\x1b[31m") {
		t.Errorf("red state tint (SGR 31) absent — glyph/job coloring not applied")
	}
	// Sections still render.
	for _, want := range []string{"SELF PRs", "💬 Responses to your comments", "🔁 Your review may be addressed"} {
		if !containsStripped(out, want) {
			t.Errorf("section title %q missing from colored frame", want)
		}
	}
}

// TestPanelNoSGRWhenColorOff asserts that with PANOPTICON_COLOR off the frame emits
// NO SGR escapes at all (plain box-drawing borders are fine), for the same frame.
func TestPanelNoSGRWhenColorOff(t *testing.T) {
	a := styleApp(t, false)
	m := sampleModel(t, a, 100)
	out := m.render()

	if strings.Contains(out, "\x1b[") {
		t.Errorf("SGR/CSI escape present despite PANOPTICON_COLOR=0")
	}
	// Borders still drawn (plain), sections still present.
	if !strings.Contains(out, "╭") {
		t.Errorf("plain panel borders absent with color off")
	}
	for _, want := range []string{"SELF PRs", "💬 Responses to your comments"} {
		if !strings.Contains(out, want) {
			t.Errorf("section %q missing with color off", want)
		}
	}
}

// TestPanelsNoOverflow asserts that with all four panels + borders + checkboxes,
// no rendered line's visible width exceeds the outer budget, across a wide, a
// narrow, and a zero-padding configuration.
func TestPanelsNoOverflow(t *testing.T) {
	cases := []struct {
		name    string
		width   int
		padding string
	}{
		{"wide-100", 100, ""},
		{"narrow-60-nopad", 60, "0"},
		{"narrow-64", 64, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.padding != "" {
				t.Setenv("PANOPTICON_PADDING", tc.padding)
			}
			a := styleApp(t, true)
			// Flag one PR so a colored checkbox + zone marker sit inside the SELF panel.
			bs := a.LoadBegs()
			bs.Flags["41"] = core.BegFlag{Target: "#code-review"}
			_ = a.SaveBegs(bs)
			m := sampleModel(t, a, tc.width)
			out := m.render()

			// A rendered line = left gutter + content(clamped to width-left-right), so
			// its visible width must never exceed width-right (the right gutter stays
			// blank). This matches TestOuterPaddingAndNoOverflow's invariant.
			_, right, _ := m.paddingSpec()
			budget := tc.width - right
			for _, ln := range splitLines(out) {
				if w := visibleWidth(ln); w > budget {
					t.Errorf("line overflows budget %d (got %d): %q", budget, w, ln)
				}
			}
		})
	}
}

// TestPanelBordersAligned asserts every panel row (top border, content rows,
// bottom border) of the expanded panel shares one common visible width, so right
// borders line up under the runewidth model — the guarantee padTo provides for
// marker/emoji-bearing interior lines. A single wrong pad would ragged one row's
// width and fail here. (Under the accordion only the expanded SELF panel draws
// borders; the collapsed one-liners carry none.)
func TestPanelBordersAligned(t *testing.T) {
	a := styleApp(t, true)
	bs := a.LoadBegs()
	bs.Flags["41"] = core.BegFlag{Target: "#code-review"} // colored checkbox + zone marker inside SELF
	_ = a.SaveBegs(bs)
	m := sampleModel(t, a, 90)
	out := m.render()

	want := -1
	rows := 0
	for _, ln := range splitLines(out) {
		s := escRe.ReplaceAllString(ln, "")
		if !strings.ContainsAny(s, "│╭╰") {
			continue
		}
		rows++
		w := visibleWidth(ln)
		if want == -1 {
			want = w
		} else if w != want {
			t.Errorf("panel row width %d != common %d: %q", w, want, s)
		}
	}
	if rows < 6 { // expanded SELF panel: top + header + >=3 data/blank rows + bottom
		t.Fatalf("expected panel border/content rows for the expanded SELF panel, saw %d", rows)
	}
}

// TestZoneSurvivesPanelBoxing asserts every SELF PR's beg-<n> zone still resolves
// after a View render — i.e. wrapping the SELF table in a bordered panel (clampLine
// + padTo on marker-containing inner lines) did not destroy the bubblezone markers,
// so checkbox clicks still hit-test.
func TestZoneSurvivesPanelBoxing(t *testing.T) {
	a := styleApp(t, true)
	m := sampleModel(t, a, 100)
	_ = m.render() // registers zones via zone.Scan

	for _, r := range m.cached.Table1 {
		id := "beg-" + strconv.Itoa(r.Number)
		if z := waitZone(t, id); z.IsZero() {
			t.Errorf("%s zone not registered after boxed View render (checkbox click would miss)", id)
		}
	}
	_ = zone.DefaultManager // guard: TestMain initialized the global manager
}
