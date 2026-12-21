package tui

import (
	"strings"
	"testing"

	"panopticon/internal/atc"
	"panopticon/internal/core"
)

// tipFixture is a place the next key can go, set up the way a user gets there.
type tipFixture struct {
	name  string
	build func(t *testing.T) Model
	ctx   keyCtx
	want  []string // tips that must be on the line
	not   []string // tips that must not
}

// trackerAt is the accordion model with section s row-focused (-1: SECTION focus).
func trackerAt(t *testing.T, s int) Model {
	m := accordionModel(t, false)
	if s >= 0 {
		nm, _ := m.expandSection(s)
		m = nm.(Model)
	}
	return m
}

// jobsTab is a model on the Jobs tab with the mux stub, so no claude starts; its
// sessions are closed when the test ends.
func jobsTab(t *testing.T, setup func(m *Model)) Model {
	t.Helper()
	a, _ := seedMuxApp(t, "sleep 30")
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40
	if setup != nil {
		setup(&m)
	}
	(&m).switchToJobs()
	t.Cleanup(func() { m.host.shutdown(&m) })
	return m
}

func rexTracker(t *testing.T, s int, setup func(m *Model)) Model {
	t.Helper()
	a, _ := seedMuxApp(t, "sleep 30")
	m, _, _ := rexModel(t, a)
	m.cached = core.RenderModel{
		Table1:  []core.Row{{Number: 41, Title: "A", URL: "https://gh/41"}},
		Commits: []core.ListRow{{Number: 61, Title: "C", URL: "https://gh/61"}},
	}
	if setup != nil {
		setup(&m)
	}
	nm, _ := m.expandSection(s)
	return nm.(Model)
}

func atcTab(t *testing.T, setup func(m *Model)) Model {
	m := NewModel(styleApp(t, false), 0, 600)
	m.width, m.height, m.activeTab = 160, 40, tabATC
	m.atc, m.atcRead, m.atcSnap = &atc.Env{}, true, atcFixture()
	m.atcHist, m.atcHistRead = atcHistoryFixture(), true
	if setup != nil {
		setup(&m)
	}
	return m
}

func tipFixtures() []tipFixture {
	return []tipFixture{
		{name: "tracker sections", ctx: ctxSections,
			build: func(t *testing.T) Model { return trackerAt(t, -1) },
			want:  []string{"↑/↓ section", "→/enter open", "r refresh", "B beg now", "J tickets", "2 Jobs", "3 ATC", "s settings", "? help", "q quit"},
			not:   []string{"1 Tracker", "space", "h hold", "d beg drafts", "c clear merged", "e error", "PgUp/PgDn", "←/esc"}},
		{name: "tracker with drafts, pinned rows and a failing gather", ctx: ctxSections,
			build: func(t *testing.T) Model {
				m := trackerAt(t, -1)
				m.begDrafts = []core.BegDraft{{Channel: "#c", Message: "m", PRs: []int{41}}}
				m.cached.MergedClosed = []core.MCRow{{Emoji: "🔀", Number: 9, Title: "gone"}}
				m.collectErr = "boom"
				return m
			},
			want: []string{"d beg drafts", "c clear merged", "e error"}},
		{name: "tall tracker scrolls", ctx: ctxSelfRow,
			build: func(t *testing.T) Model { return tallModel(t, styleApp(t, false), 100, 20, 12) },
			want:  []string{"PgUp/PgDn scroll"}},
		{name: "SELF row", ctx: ctxSelfRow,
			build: func(t *testing.T) Model { return trackerAt(t, secSelf) },
			want:  []string{"↑/↓ row", "←/esc back", "enter/n open PR", "space flag beg", "g start job", "h hold", "? help"},
			not:   []string{"G force start", "unhold", "p push", "x clear job", "↑/↓ section", "→/enter"}},
		{name: "held SELF row", ctx: ctxSelfRow,
			build: func(t *testing.T) Model { m := trackerAt(t, secSelf); holdOnDisk(t, &m, 41); return m },
			want:  []string{"G force start", "h unhold"},
			not:   []string{"g start job"}},
		{name: "flagged SELF row", ctx: ctxSelfRow,
			build: func(t *testing.T) Model {
				m := trackerAt(t, secSelf)
				m.begs.Flags["41"] = core.BegFlag{Target: "#c"}
				return m
			},
			want: []string{"space unflag beg"}},
		{name: "SELF row whose job runs on the Jobs tab", ctx: ctxSelfRow,
			build: func(t *testing.T) Model {
				m := trackerAt(t, secSelf)
				m.jobs.Put(core.Job{Number: 41, Kind: "rebase", State: core.JobRunning})
				return m
			},
			not: []string{"g start job", "G force start", "p push", "x clear job"}},
		{name: "SELF with no rows", ctx: ctxSelfRow,
			build: func(t *testing.T) Model {
				m := trackerAt(t, -1)
				m.cached.Table1 = nil
				nm, _ := m.expandSection(secSelf)
				return nm.(Model)
			},
			want: []string{"←/esc back", "? help"},
			not:  []string{"space", "g start", "h hold", "h unhold", "enter/n", "↑/↓ row"}},
		{name: "💬 row", ctx: ctxRespRow,
			build: func(t *testing.T) Model { return trackerAt(t, secResp) },
			want:  []string{"enter/n open PR", "←/esc back"},
			not:   []string{"↑/↓ row", "space", "h hold", "p push"}},
		{name: "Rex SELF row with a running job", ctx: ctxSelfRow,
			build: func(t *testing.T) Model {
				return rexTracker(t, secSelf, func(m *Model) {
					m.jobs.Put(core.Job{Number: 41, Kind: "rebase", State: core.JobRunning, RexBlockID: "block:1", RexSession: "session:pj"})
				})
			},
			want: []string{"g focus job", "p push", "x clear job", "3 ATC"},
			not:  []string{"2 Jobs", "G force start"}},
		{name: "Rex 🔁 row with a review job", ctx: ctxCommitRow,
			build: func(t *testing.T) Model {
				return rexTracker(t, secCommits, func(m *Model) {
					m.jobs.Put(core.Job{Number: 61, Kind: "review", State: core.JobReadyReview, RexBlockID: "block:1", RexSession: "session:pj"})
				})
			},
			want: []string{"p post review", "x clear job", "enter/n open PR"}},
		{name: "Rex 🔁 row without a job", ctx: ctxCommitRow,
			build: func(t *testing.T) Model { return rexTracker(t, secCommits, nil) },
			not:   []string{"p push", "p post", "x clear job"}},
		{name: "Jobs list, empty", ctx: ctxJobsList,
			build: func(t *testing.T) Model { return jobsTab(t, nil) },
			want:  []string{"+ shell", "ctrl+q Tracker", "1 Tracker", "3 ATC", "s settings", "? help"},
			not:   []string{"q quit", "↑/↓ select", "enter/→", "p push", "x ", "X clear finished", "2 Jobs"}},
		{name: "Jobs list, a live job selected", ctx: ctxJobsList,
			build: func(t *testing.T) Model {
				return jobsTab(t, func(m *Model) {
					addMuxJob(t, m, 41, core.JobRunning)
					m.jobs.Put(core.Job{Number: 50, Kind: "ci", State: core.JobFailed, SessionID: "sid"})
				})
			},
			want: []string{"↑/↓ select", "enter/→ focus", "p push", "x kill", "X clear finished"},
			not:  []string{"re-attach", "x remove"}},
		{name: "Jobs list, a detached job selected", ctx: ctxJobsList,
			build: func(t *testing.T) Model {
				m := jobsTab(t, func(m *Model) {
					addMuxJob(t, m, 41, core.JobRunning)
					m.jobs.Put(core.Job{Number: 50, Kind: "ci", State: core.JobFailed, SessionID: "sid"})
				})
				m.muxSel = 1
				return m
			},
			want: []string{"enter/→ re-attach", "x remove"},
			not:  []string{"p push", "x kill"}},
		{name: "Jobs list, a detached job with no session id", ctx: ctxJobsList,
			build: func(t *testing.T) Model {
				return jobsTab(t, func(m *Model) {
					m.jobs.Put(core.Job{Number: 50, Kind: "ci", State: core.JobReadyReview})
				})
			},
			want: []string{"x remove"},
			not:  []string{"enter/→", "X clear finished"}},
		{name: "Jobs terminal", ctx: ctxJobsTerm,
			build: func(t *testing.T) Model {
				m := jobsTab(t, func(m *Model) { addMuxJob(t, m, 41, core.JobRunning) })
				m.muxTermFocus = true
				return m
			},
			want: []string{"any key → session", "ctrl+b list", "ctrl+q Tracker"},
			not:  []string{"? help", "+ shell", "1 Tracker", "s settings"}},
		{name: "ATC without a board", ctx: ctxATC,
			build: func(t *testing.T) Model {
				m := NewModel(styleApp(t, false), 0, 600)
				m.width, m.activeTab = 160, tabATC
				return m
			},
			want: []string{"1 Tracker", "2 Jobs", "s settings", "? help", "q quit"},
			not:  []string{"/ filter", "o dashboard", "r refresh", "l show", "↑/↓", "3 ATC"}},
		{name: "ATC board", ctx: ctxATC,
			build: func(t *testing.T) Model { return atcTab(t, nil) },
			want:  []string{"↑/↓ scroll", "/ filter events", "l show lapsed", "o dashboard", "r refresh", "q quit"},
			not:   []string{"esc clear filter", "enter keep"}},
		{name: "ATC board, filter kept, lapsed shown", ctx: ctxATC,
			build: func(t *testing.T) Model {
				return atcTab(t, func(m *Model) { m.atcFilter, m.atcLapsed = "x", true })
			},
			want: []string{"esc clear filter", "l hide lapsed"}},
		{name: "ATC typing a filter", ctx: ctxATCFilter,
			build: func(t *testing.T) Model { return atcTab(t, func(m *Model) { m.atcFiltering = true }) },
			want:  []string{"enter keep filter", "esc clear filter", "tab leave", "↑/↓ scroll"},
			not:   []string{"q quit", "/ filter", "1 Tracker", "? help", "l show"}},
		{name: "help, taller than the window", ctx: ctxHelp,
			build: func(t *testing.T) Model {
				m := trackerAt(t, -1)
				m.height, m.helpOpen = 20, true
				return m
			},
			want: []string{"↑/↓ scroll", "PgUp/PgDn page", "?/esc close"},
			not:  []string{"q quit", "s settings"}},
		{name: "help, fits the window", ctx: ctxHelp,
			build: func(t *testing.T) Model { m := trackerAt(t, -1); m.helpOpen = true; return m },
			want:  []string{"?/esc close"},
			not:   []string{"scroll", "page"}},
		{name: "settings on interval", ctx: ctxSettings,
			build: func(t *testing.T) Model { m := settingsModel(t, false); m.settingsOpen = true; return m },
			want:  []string{"↑/↓ select", "←/→ change", "s/esc close"},
			not:   []string{"? help", "q quit"}},
		{name: "settings on clone", ctx: ctxSettings,
			build: func(t *testing.T) Model {
				m := settingsModel(t, false)
				m.settingsOpen, m.settingsSel = true, setClone
				return m
			},
			want: []string{"←/→ edit"}},
		{name: "settings on the read-only repo", ctx: ctxSettings,
			build: func(t *testing.T) Model {
				m := settingsModel(t, false)
				m.settingsOpen, m.settingsSel = true, setRepo
				return m
			},
			not: []string{"←/→"}},
		{name: "clone editor", ctx: ctxClone,
			build: func(t *testing.T) Model {
				m := settingsModel(t, false)
				m.settingsOpen, m.settingsSel = true, setClone
				(&m).openClonePrompt()
				return m
			},
			want: []string{"enter save", "esc cancel"},
			not:  []string{"s/esc close", "←/→"}},
		{name: "error panel", ctx: ctxError,
			build: func(t *testing.T) Model { m := trackerAt(t, -1); m.errOpen = true; return m },
			want:  []string{"e/esc close"},
			not:   []string{"? help", "q quit"}},
		{name: "beg review, one draft", ctx: ctxBegReview,
			build: func(t *testing.T) Model {
				m := trackerAt(t, -1)
				m.begDrafts = []core.BegDraft{{Channel: "#c", Message: "m", PRs: []int{41}}}
				m.begReviewOpen = true
				return m
			},
			want: []string{"a/enter post", "x discard", "PgUp/PgDn scroll", "d/esc close"},
			not:  []string{"↑/↓ select", "? help"}},
		{name: "beg channel prompt", ctx: ctxBegPrompt,
			build: func(t *testing.T) Model {
				m := trackerAt(t, secSelf)
				(&m).toggleBeg(41)
				m.begInput.SetValue("#reviews")
				return m
			},
			want: []string{"enter flag", "esc cancel"},
			not:  []string{"q quit", "space", "? help"}},
		{name: "beg channel prompt, no channel typed", ctx: ctxBegPrompt,
			build: func(t *testing.T) Model {
				m := trackerAt(t, secSelf)
				(&m).toggleBeg(41)
				return m
			},
			want: []string{"esc cancel"},
			not:  []string{"enter flag"}},
		{name: "tickets with no provider", ctx: ctxTickets,
			build: func(t *testing.T) Model { m := trackerAt(t, -1); m.ticketsOpen = true; return m },
			want:  []string{"J/esc close"},
			not:   []string{"enter", "o open", "↑/↓"}},
	}
}

// tipLineOf is the fixture's tip line, wide enough for every tip.
func tipLineOf(m Model) string { return fitTips(m.tips(), "", 1000) }

// TestTipsPerContext: the tip line shows the keys that work where the next key goes,
// for that row's state, and none that don't.
func TestTipsPerContext(t *testing.T) {
	for _, f := range tipFixtures() {
		t.Run(f.name, func(t *testing.T) {
			m := f.build(t)
			if got := m.keyContext(); got != f.ctx {
				t.Fatalf("keyContext = %b, want %b", got, f.ctx)
			}
			line := tipLineOf(m)
			for _, w := range f.want {
				if !strings.Contains(line, w) {
					t.Errorf("tip line lacks %q: %q", w, line)
				}
			}
			for _, n := range f.not {
				if strings.Contains(line, n) {
					t.Errorf("tip line has %q, which does nothing here: %q", n, line)
				}
			}
		})
	}
}

// TestTipKeysWork: every key the tip line offers does something when pressed there: it
// changes the screen or starts a command. (The ATC dashboard's o is left to
// TestATCDashboardKey, which stubs out the process it starts.)
func TestTipKeysWork(t *testing.T) {
	for _, f := range tipFixtures() {
		t.Run(f.name, func(t *testing.T) {
			for _, b := range f.build(t).tipBindings() {
				if len(b.keys) == 0 || (b.label == "o" && b.group == grpATC) {
					continue
				}
				worked := false
				for _, k := range b.keys {
					press, ok := pressFor(k)
					if !ok {
						continue
					}
					m := f.build(t)
					before := m.render()
					nm, cmd := m.Update(press)
					after := nm.(Model)
					worked = worked || cmd != nil || after.render() != before
					after.host.shutdown(&after)
				}
				if !worked {
					t.Errorf("the tip line offers %q (%s), but none of %q does anything here", b.label, b.tipText(f.build(t)), b.keys)
				}
			}
		})
	}
}

// TestKeyContextFollowsDispatch: with several panels open at once, the tip line names
// the keys of the one Update gives the next key to.
func TestKeyContextFollowsDispatch(t *testing.T) {
	m := trackerAt(t, secSelf)
	m.activeTab, m.muxTermFocus = tabJobs, true
	m.begPromptOpen, m.ticketsOpen, m.begReviewOpen, m.errOpen, m.settingsOpen, m.clonePromptOpen, m.helpOpen =
		true, true, true, true, true, true, true
	for _, step := range []struct {
		want  keyCtx
		close func(m *Model)
	}{
		{ctxHelp, func(m *Model) { m.helpOpen = false }},
		{ctxClone, func(m *Model) { m.clonePromptOpen = false }},
		{ctxSettings, func(m *Model) { m.settingsOpen = false }},
		{ctxError, func(m *Model) { m.errOpen = false }},
		{ctxBegReview, func(m *Model) { m.begReviewOpen = false }},
		{ctxTickets, func(m *Model) { m.ticketsOpen = false }},
		{ctxBegPrompt, func(m *Model) { m.begPromptOpen = false }},
		{ctxJobsTerm, func(m *Model) { m.muxTermFocus = false }},
		{ctxJobsList, func(m *Model) { m.activeTab, m.atcFiltering = tabATC, true }},
		{ctxATCFilter, func(m *Model) { m.atcFiltering = false }},
		{ctxATC, func(m *Model) { m.activeTab = tabTracker }},
		{ctxSelfRow, func(m *Model) { m.expanded = -1 }},
		{ctxSections, nil},
	} {
		if got := m.keyContext(); got != step.want {
			t.Fatalf("keyContext = %b, want %b", got, step.want)
		}
		if step.close != nil {
			step.close(&m)
		}
	}
}

// TestFitTipsByPriority: at narrow widths whole tips are dropped, lowest priority first,
// never cut mid-word; the status gives way before the top-priority keys do.
func TestFitTipsByPriority(t *testing.T) {
	ts := []tip{
		{"↑/↓", "select", prioMove, 0},
		{"enter", "open", prioAction, 0},
		{"PgUp/PgDn", "scroll", prioScroll, 0},
		{"s", "settings", prioGlobal, 1},
		{"?", "help", prioKeep, 2},
		{"q", "quit", prioKeep, 2},
	}
	whole := map[string]bool{}
	for _, tp := range ts {
		whole[tp.String()] = true
	}
	rank := map[string]int{}
	for _, tp := range ts {
		rank[tp.String()] = tp.prio
	}
	for _, status := range []string{"", " ▲▼ rows 1–20 of 80", " a long transient message saying what the last key did to the job"} {
		for w := 8; w <= 90; w++ {
			line := fitTips(ts, status, w)
			if visibleWidth(line) > w {
				t.Fatalf("width %d status %q: line is %d wide: %q", w, status, visibleWidth(line), line)
			}
			kept, worstKept := 0, -1
			for _, part := range strings.Split(strings.TrimSpace(line), tipSep) {
				part = strings.TrimSpace(part)
				if !whole[part] {
					continue // the status, or its cut end
				}
				kept++
				worstKept = max(worstKept, rank[part])
			}
			for _, tp := range ts {
				if !strings.Contains(line, tp.String()) && tp.prio < worstKept {
					t.Errorf("width %d status %q: dropped %q (prio %d) but kept a tip of prio %d: %q", w, status, tp, tp.prio, worstKept, line)
				}
			}
			if w >= len("? help · q quit") && (!strings.Contains(line, "? help") || !strings.Contains(line, "q quit")) {
				t.Errorf("width %d status %q: help and quit must outlast the status: %q", w, status, line)
			}
			if w >= 100 && len(status) < 30 && kept != len(ts) {
				t.Errorf("width %d status %q: everything fits, got %q", w, status, line)
			}
		}
	}
	// A status cut short is cut at a word: what is kept is the status up to a space.
	const long = " a long transient message saying what the last key did to the job"
	for _, w := range []int{40, 60, 80} {
		line := fitTips(ts, long, w)
		kept, _, cut := strings.Cut(line, "…")
		if !cut || !strings.HasPrefix(long, kept+" ") || strings.TrimSpace(kept) == "" {
			t.Errorf("width %d: the status should be cut at a word: %q", w, line)
		}
	}
}

// TestTipLineNarrow: on real screens at narrow widths the tip line fits, keeps help,
// and every entry on it is whole.
func TestTipLineNarrow(t *testing.T) {
	for _, f := range tipFixtures() {
		m := f.build(t)
		whole := map[string]bool{}
		for _, tp := range m.tips() {
			whole[tp.String()] = true
		}
		for _, w := range []int{20, 34, 50, 80} {
			m.width = w
			line := strippedOut(m.tipLine(w, ""))
			if visibleWidth(line) > w {
				t.Errorf("%s at %d: tip line %d wide: %q", f.name, w, visibleWidth(line), line)
			}
			for _, part := range strings.Split(line, tipSep) {
				part = strings.TrimSpace(part)
				if part != "" && !whole[part] {
					t.Errorf("%s at %d: %q is not a whole tip: %q", f.name, w, part, line)
				}
			}
			if whole["? help"] && w >= 34 && !strings.Contains(line, "? help") {
				t.Errorf("%s at %d: help dropped: %q", f.name, w, line)
			}
		}
	}
}

// TestTipLinePinnedToTheBottom: on every screen the tip line is the last row the frame
// uses, at a fixed place whatever the screen's content.
func TestTipLinePinnedToTheBottom(t *testing.T) {
	for _, f := range tipFixtures() {
		m := f.build(t)
		m.width, m.height = 120, 30
		_, _, vpad := m.paddingSpec()
		lines := strings.Split(strippedOut(m.render()), "\n")
		if len(lines) != m.height { // height-1 rows, then the trailing newline
			t.Errorf("%s: %d rows painted for height %d", f.name, len(lines)-1, m.height)
			continue
		}
		at := m.height - 2 - vpad
		want := strippedOut(m.tipLine(120-2*m.app.Padding, ""))
		if keys := strings.TrimSpace(want); keys != "" && !strings.Contains(lines[at], lastTip(keys)) {
			t.Errorf("%s: row %d is not the tip line (%q):\n%s", f.name, at, keys, strings.Join(lines, "\n"))
		}
	}
}

// lastTip is the last entry of a tip line: the one furthest right.
func lastTip(line string) string {
	parts := strings.Split(line, tipSep)
	return strings.TrimSpace(parts[len(parts)-1])
}

// TestHelpOverlayRenderedFromTable: the help overlay lists every binding this run's host
// has, with its help text, and none it lacks: under Rex there is no Jobs tab.
func TestHelpOverlayRenderedFromTable(t *testing.T) {
	flat := func(lines []string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(strippedOut(strings.Join(lines, "\n")), "│", " ")), " ")
	}
	pty := trackerAt(t, -1)
	rex := rexTracker(t, secSelf, nil)
	for _, c := range []struct {
		name    string
		m       Model
		jobsTab bool
	}{{"pty", pty, true}, {"rex", rex, false}} {
		help := flat(c.m.helpPanel(120))
		for _, b := range bindings {
			entry := strings.Join(strings.Fields(b.label+" "+b.help), " ")
			if got := strings.Contains(help, entry); got != b.host.fits(c.jobsTab) {
				t.Errorf("%s: help lists %q = %v, want %v", c.name, entry, got, !got)
			}
		}
		for _, st := range c.m.settingList() {
			if !strings.Contains(help, strings.Join(strings.Fields(st.label+" "+st.desc), " ")) {
				t.Errorf("%s: help lacks the %q setting", c.name, st.label)
			}
		}
		titles := map[string]bool{}
		for _, ln := range c.m.helpPanel(120) {
			titles[strings.TrimSpace(strings.Trim(strippedOut(ln), "│"))] = true
		}
		for _, sec := range helpSections {
			if titles[sec.title] != sec.host.fits(c.jobsTab) {
				t.Errorf("%s: section %q shown = %v", c.name, sec.title, titles[sec.title])
			}
		}
		if !strings.Contains(help, flat(strings.Split(core.WatchKeyBlock, "\n"))) || !strings.Contains(help, flat([]string{stallLegend})) {
			t.Errorf("%s: the glyph legend (WatchKeyBlock and the stalled line) is not there verbatim", c.name)
		}
	}
}

// TestKeyReferenceListsEveryBinding: `panopticon --help` lists every binding, marking
// the ones a host lacks.
func TestKeyReferenceListsEveryBinding(t *testing.T) {
	ref := strings.Join(strings.Fields(KeyReference(80)), " ")
	for _, b := range bindings {
		if !strings.Contains(ref, strings.Join(strings.Fields(b.label+" "+b.help), " ")) {
			t.Errorf("--help lacks %q %q", b.label, b.help)
		}
	}
	for _, mark := range []string{"(Rex hosting only.)", "(Built-in hosting only.)", "Jobs tab (built-in hosting)"} {
		if !strings.Contains(ref, mark) {
			t.Errorf("--help should mark host-only keys with %q", mark)
		}
	}
	for _, ln := range strings.Split(KeyReference(80), "\n") {
		if visibleWidth(ln) > 80 {
			t.Errorf("--help line wider than 80: %q", ln)
		}
	}
}
