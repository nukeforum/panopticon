package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// settingsModel builds a fresh dashboard model (no sample jobs) for settings tests.
func settingsModel(t *testing.T, color bool) Model {
	t.Helper()
	a := styleApp(t, color)
	m := NewModel(a, 0, 600)
	m.width = 100
	return m
}

// key builds a printable-character key press. In bubbletea v2 a Key carries a Code
// (rune) plus the literal Text; String() returns Text for printable runes, so this
// reproduces the v1 tea.KeyRunes single-rune press.
func key(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Text: string(r)} }

// special builds a non-printable / named key press (enter, esc, arrows, …). v2's key
// codes (tea.KeyEnter, tea.KeyDown, …) are runes, so this takes a rune code and leaves
// Text empty, matching how v2 delivers special keys (String() → "enter", "down", …).
func special(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code} }

// down moves the settings selection down n rows.
func settingsDown(m Model, n int) Model {
	for i := 0; i < n; i++ {
		mm, _ := m.Update(special(tea.KeyDown))
		m = mm.(Model)
	}
	return m
}

// TestSettingsOpenClose: `s` opens the overlay (drawn instead of the dashboard) and
// `s`/`esc` close it back to the dashboard.
func TestSettingsOpenClose(t *testing.T) {
	m := settingsModel(t, false)
	if strings.Contains(m.render(), "Runtime preferences") {
		t.Fatalf("settings overlay leaked onto the dashboard")
	}
	mm, _ := m.Update(key('s'))
	m = mm.(Model)
	if !m.settingsOpen {
		t.Fatalf("'s' did not open the settings overlay")
	}
	out := m.render()
	if !strings.Contains(out, "Settings") || !strings.Contains(out, "interval") || !strings.Contains(out, "autofix") {
		t.Errorf("settings overlay missing content: %q", out)
	}
	// Dashboard is not painted underneath.
	if strings.Contains(out, "SELF PRs") {
		t.Errorf("dashboard should not be drawn while settings is open")
	}
	// 's' closes.
	mm, _ = m.Update(key('s'))
	m = mm.(Model)
	if m.settingsOpen {
		t.Fatalf("'s' did not close the settings overlay")
	}
	// reopen + esc closes.
	mm, _ = m.Update(key('s'))
	m = mm.(Model)
	mm, _ = m.Update(special(tea.KeyEsc))
	m = mm.(Model)
	if m.settingsOpen {
		t.Fatalf("esc did not close the settings overlay")
	}
	if !strings.Contains(m.render(), "SELF PRs") {
		t.Errorf("dashboard did not return after closing settings")
	}
}

// TestSettingsCyclesEnumsAndToggles: →/← cycle enums and flip toggles, applied live.
func TestSettingsCyclesEnumsAndToggles(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = mm.(Model)

	// autofix (row setAutofix): default confirm → right → auto → right → off (wrap).
	m = settingsDown(m, setAutofix)
	if m.app.AutoFix != "confirm" {
		t.Fatalf("precondition: default autofix should be confirm, got %q", m.app.AutoFix)
	}
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.app.AutoFix != "auto" {
		t.Errorf("right on autofix confirm→auto expected, got %q", m.app.AutoFix)
	}
	mm, _ = m.Update(special(tea.KeyLeft))
	m = mm.(Model)
	if m.app.AutoFix != "confirm" {
		t.Errorf("left on autofix auto→confirm expected, got %q", m.app.AutoFix)
	}

	// beg-send: direct ↔ draft.
	m = settingsModel(t, false)
	mm, _ = m.Update(key('s'))
	m = settingsDown(mm.(Model), setBegSend)
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.app.BegSend != "draft" {
		t.Errorf("beg-send direct→draft expected, got %q", m.app.BegSend)
	}

	// color + notify toggles flip on both left and right.
	m = settingsModel(t, false)
	mm, _ = m.Update(key('s'))
	m = mm.(Model)
	col0 := m.app.Color
	m = settingsDown(m, setColor)
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.app.Color == col0 {
		t.Errorf("color toggle did not flip on right")
	}
	mm, _ = m.Update(special(tea.KeyLeft))
	m = mm.(Model)
	if m.app.Color != col0 {
		t.Errorf("color toggle did not flip back on left")
	}
	nt0 := m.app.NotifyEnabled
	m = settingsDown(m, setNotify-setColor)
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.app.NotifyEnabled == nt0 {
		t.Errorf("notifications toggle did not flip")
	}
}

// TestSettingsNumericStepsAndClamp: interval/maxjobs/padding step and clamp.
func TestSettingsNumericStepsAndClamp(t *testing.T) {
	// interval: step ±60, clamp [60,3600]; changing it resets the countdown.
	m := settingsModel(t, false)
	m.countdown = 123 // dirty the countdown to prove it resets
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setInterval)
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.interval != 660 || m.app.Interval != 660 {
		t.Errorf("interval right step expected 660, got model=%d app=%d", m.interval, m.app.Interval)
	}
	if m.countdown != 660 {
		t.Errorf("changing interval should reset countdown to the new interval, got %d", m.countdown)
	}
	// clamp low: many lefts floor at 60.
	for i := 0; i < 30; i++ {
		mm, _ = m.Update(special(tea.KeyLeft))
		m = mm.(Model)
	}
	if m.interval != 60 {
		t.Errorf("interval should clamp to 60, got %d", m.interval)
	}

	// max jobs: step ±1, clamp >=1.
	m = settingsModel(t, false)
	mm, _ = m.Update(key('s'))
	m = settingsDown(mm.(Model), setMaxJobs)
	for i := 0; i < 10; i++ {
		mm, _ = m.Update(special(tea.KeyLeft))
		m = mm.(Model)
	}
	if m.app.MaxJobs != 1 {
		t.Errorf("max jobs should clamp to 1, got %d", m.app.MaxJobs)
	}
	mm, _ = m.Update(special(tea.KeyRight))
	m = mm.(Model)
	if m.app.MaxJobs != 2 {
		t.Errorf("max jobs right step from 1 expected 2, got %d", m.app.MaxJobs)
	}

	// padding: step ±1, clamp >=0.
	m = settingsModel(t, false)
	mm, _ = m.Update(key('s'))
	m = settingsDown(mm.(Model), setPadding)
	for i := 0; i < 10; i++ {
		mm, _ = m.Update(special(tea.KeyLeft))
		m = mm.(Model)
	}
	if m.app.Padding != 0 {
		t.Errorf("padding should clamp to 0, got %d", m.app.Padding)
	}
}

// TestSettingsPersistsToConfig: a change updates the live App AND is written to
// config.json (read back from the scratch dir).
func TestSettingsPersistsToConfig(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setAutofix)
	mm, _ = m.Update(special(tea.KeyRight)) // confirm → auto
	m = mm.(Model)

	if m.app.AutoFix != "auto" {
		t.Fatalf("live app not updated: autofix=%q", m.app.AutoFix)
	}
	got := m.app.ReadFullConfig()
	if got.AutoFix != "auto" {
		t.Errorf("config.json not persisted: %+v", got)
	}
	// A fresh App reading the same scratch config sees the persisted value.
	if iv, _, _ := m.app.ReadConfig(); iv != 600 {
		t.Errorf("interval unexpectedly changed in config: %d", iv)
	}
}

// TestSettingsRepoReadOnly: the repo row does not change on ←/→/enter.
func TestSettingsRepoReadOnly(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setRepo)
	before := m.app.RepoDisp
	for _, k := range []rune{tea.KeyRight, tea.KeyLeft, tea.KeyEnter} {
		mm, _ = m.Update(special(k))
		m = mm.(Model)
	}
	if m.app.RepoDisp != before {
		t.Errorf("repo must be read-only, changed from %q to %q", before, m.app.RepoDisp)
	}
	if !strings.Contains(m.render(), "read-only") {
		t.Errorf("repo row should be marked read-only")
	}
}

// typeRunes sends each rune of s as a printable key press.
func typeRunes(m Model, s string) Model {
	for _, r := range s {
		mm, _ := m.Update(key(r))
		m = mm.(Model)
	}
	return m
}

// TestSettingsCloneEditable: the clone row opens a text editor (not a step/cycle);
// Enter saves the typed path to the live App AND config.json, Esc cancels, and an
// empty value clears the clone.
func TestSettingsCloneEditable(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setClone)

	// Enter opens the clone editor rather than mutating the value in place.
	mm, _ = m.Update(special(tea.KeyEnter))
	m = mm.(Model)
	if !m.clonePromptOpen {
		t.Fatalf("enter on the clone row should open the clone-path editor")
	}
	if !strings.Contains(m.render(), "clone path") {
		t.Errorf("clone editor prompt not rendered over settings")
	}

	// Type an absolute path and confirm; it lands on the App and persists to config.
	m = typeRunes(m, "/tmp/panopticon-clone")
	mm, _ = m.Update(special(tea.KeyEnter))
	m = mm.(Model)
	if m.clonePromptOpen {
		t.Fatalf("enter should close the clone editor")
	}
	if m.app.ClonePath != "/tmp/panopticon-clone" {
		t.Errorf("live ClonePath not set, got %q", m.app.ClonePath)
	}
	if got := m.app.ReadFullConfig(); got.ClonePath != "/tmp/panopticon-clone" {
		t.Errorf("clone not persisted to config.json, got %q", got.ClonePath)
	}
	if !strings.Contains(m.render(), "/tmp/panopticon-clone") {
		t.Errorf("settings clone row should show the new path")
	}

	// Esc cancels an edit: reopen, retype, Esc → value unchanged.
	m = settingsDown(m, 0) // still on the clone row
	mm, _ = m.Update(special(tea.KeyEnter))
	m = mm.(Model)
	m = typeRunes(m, "/tmp/should-not-stick")
	mm, _ = m.Update(special(tea.KeyEsc))
	m = mm.(Model)
	if m.clonePromptOpen {
		t.Fatalf("esc should close the clone editor")
	}
	if m.app.ClonePath != "/tmp/panopticon-clone" {
		t.Errorf("esc must not change ClonePath, got %q", m.app.ClonePath)
	}

	// Empty value clears the clone.
	mm, _ = m.Update(special(tea.KeyEnter)) // reopen (prefilled with current)
	m = mm.(Model)
	// Clear the input, then confirm.
	m.cloneInput.SetValue("")
	mm, _ = m.Update(special(tea.KeyEnter))
	m = mm.(Model)
	if m.app.ClonePath != "" {
		t.Errorf("empty value should clear ClonePath, got %q", m.app.ClonePath)
	}
	if got := m.app.ReadFullConfig(); got.ClonePath != "" {
		t.Errorf("cleared clone should persist empty, got %q", got.ClonePath)
	}
}

// TestSettingsFooterShowsSelectedDescription: the footer at the bottom of the
// settings pane renders ONLY the currently-selected setting's explanation, and
// moving the selection swaps the footer text to match — with no overflow.
func TestSettingsFooterShowsSelectedDescription(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = mm.(Model)

	// Selection starts on interval → its description ("re-gathers") is in the footer,
	// and the autofix description ("auto-remediation") is not (only the selected one).
	out0 := m.render()
	if !strings.Contains(out0, "re-gathers") {
		t.Errorf("interval description missing from footer:\n%s", out0)
	}
	if strings.Contains(out0, "auto-remediation") {
		t.Errorf("only the selected setting's description should show; autofix desc leaked at sel=interval")
	}

	// Move to autofix → the footer swaps to the autofix description.
	m = settingsDown(m, setAutofix)
	out1 := m.render()
	if !strings.Contains(out1, "auto-remediation") {
		t.Errorf("autofix description missing from footer after moving selection:\n%s", out1)
	}
	if strings.Contains(out1, "re-gathers") {
		t.Errorf("interval description should be gone once autofix is selected")
	}

	// The footer must not push any line past the budget.
	_, right, _ := m.paddingSpec()
	budget := m.width - right
	for _, ln := range strings.Split(out1, "\n") {
		if w := visibleWidth(ln); w > budget {
			t.Errorf("settings line overflows budget %d (got %d): %q", budget, w, ln)
		}
	}
}

// TestSettingsOverlayNoOverflow: the settings modal never overflows the budget.
func TestSettingsOverlayNoOverflow(t *testing.T) {
	for _, width := range []int{100, 60} {
		a := styleApp(t, true) // color on → SGR must measure as zero-width
		m := NewModel(a, 0, 600)
		m.width = width
		mm, _ := m.Update(key('s'))
		m = mm.(Model)
		out := m.render()
		if !strings.Contains(out, "Settings") {
			t.Fatalf("overlay not rendered at width %d", width)
		}
		_, right, _ := m.paddingSpec()
		budget := width - right
		for _, ln := range strings.Split(out, "\n") {
			if w := visibleWidth(ln); w > budget {
				t.Errorf("settings line overflows budget %d (got %d): %q", budget, w, ln)
			}
		}
	}
}

// TestSettingsModelCyclesAndPersists: the model row starts at "default" (claude picks),
// steps through the aliases with wraparound in both directions, and persists each
// choice to config.json so a restart keeps it.
func TestSettingsModelCyclesAndPersists(t *testing.T) {
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setModel)
	if m.app.FixModel != "" || !strings.Contains(m.render(), "default") {
		t.Fatalf("precondition: model should start unset/\"default\", got %q", m.app.FixModel)
	}
	for _, want := range []string{"fable", "opus", "sonnet", "haiku", ""} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.FixModel != want {
			t.Fatalf("right: want %q, got %q", want, m.app.FixModel)
		}
		if got := m.app.ReadFullConfig().FixModel; got != want {
			t.Errorf("model %q not persisted, config has %q", want, got)
		}
	}
	mm, _ = m.Update(special(tea.KeyLeft)) // default wraps back to haiku
	m = mm.(Model)
	if m.app.FixModel != "haiku" {
		t.Errorf("left from default should wrap to haiku, got %q", m.app.FixModel)
	}
	if !strings.Contains(m.render(), "haiku") {
		t.Errorf("settings panel should show the chosen model")
	}
}

// TestSettingsJiraApprovalCyclesAndPersists: the jira row starts at auto (the default),
// toggles between auto and approve, and persists each choice to config.json.
func TestSettingsJiraApprovalCyclesAndPersists(t *testing.T) {
	t.Setenv("PANOPTICON_JIRA_APPROVAL", "")
	m := settingsModel(t, false)
	mm, _ := m.Update(key('s'))
	m = settingsDown(mm.(Model), setJira)
	if m.app.JiraApproval != "auto" || !strings.Contains(m.render(), "auto applies it right away") {
		t.Fatalf("precondition: jira should start at auto with its description shown, got %q", m.app.JiraApproval)
	}
	for _, want := range []string{"approve", "auto", "approve"} {
		mm, _ = m.Update(special(tea.KeyRight))
		m = mm.(Model)
		if m.app.JiraApproval != want {
			t.Fatalf("right: want %q, got %q", want, m.app.JiraApproval)
		}
		if got := m.app.ReadFullConfig().JiraApproval; got != want {
			t.Errorf("jira %q not persisted, config has %q", want, got)
		}
	}
	mm, _ = m.Update(special(tea.KeyLeft))
	if m = mm.(Model); m.app.JiraApproval != "auto" {
		t.Errorf("left from approve should go back to auto, got %q", m.app.JiraApproval)
	}
}
