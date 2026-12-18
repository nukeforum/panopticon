package tui

import (
	"errors"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"panopticon/internal/core"
)

// TestCollectorErrorCompactHeaderAndPanel: a gather failure shows only a compact
// "ERROR (e)" token in the header (never the full reason), and `e` opens a separate
// panel with the full diagnostics (the persisted last-error file); esc closes it.
func TestCollectorErrorCompactHeaderAndPanel(t *testing.T) {
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_NOTIFY", "0")
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40

	longReason := "could not resolve GitHub login: gh: No server is currently available (HTTP 503)"
	nm, _ := m.Update(collectDoneMsg{err: errors.New("boom"), reason: longReason})
	m = nm.(Model)

	if m.status != "ERROR" {
		t.Errorf("header status should be the compact token, got %q", m.status)
	}
	if m.collectErr != longReason {
		t.Errorf("collectErr should hold the full reason, got %q", m.collectErr)
	}
	out := strippedOut(m.render())
	if strings.Contains(out, "HTTP 503") {
		t.Errorf("the full error must NOT appear in the header/dashboard:\n%s", out)
	}
	if !strings.Contains(out, "collector: ERROR") {
		t.Errorf("header should show the compact ERROR token:\n%s", out)
	}
	if !strings.Contains(out, "e error") {
		t.Errorf("the tip line should offer e while the collector is failing:\n%s", out)
	}

	// A persisted diagnostic; `e` opens the panel and shows it.
	_ = os.WriteFile(a.LastErrorFile, []byte("panopticon gh gather failure\nreason : could not resolve login\n--- gh stderr ---\nHTTP 503 boom\n"), 0o644)
	nm, _ = m.Update(tea.KeyPressMsg{Text: "e"})
	m = nm.(Model)
	if !m.errOpen {
		t.Fatal("`e` should open the collector-error panel")
	}
	pv := strippedOut(m.render())
	if !strings.Contains(pv, "Collector Error") {
		t.Errorf("error panel missing its title:\n%s", pv)
	}
	if !strings.Contains(pv, "HTTP 503 boom") {
		t.Errorf("error panel should show the last-error file contents:\n%s", pv)
	}

	nm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = nm.(Model)
	if m.errOpen {
		t.Error("esc should close the collector-error panel")
	}
}

// TestCollectorOkClearsError: a successful gather clears the stored error and the
// compact token goes back to "ok".
func TestCollectorOkClearsError(t *testing.T) {
	t.Setenv("PANOPTICON_DIR", t.TempDir())
	t.Setenv("PANOPTICON_NOTIFY", "0")
	a := core.NewApp(false, false)
	a.Repo, a.RepoDisp, a.MeDisp = "acme/widgets", "acme/widgets", "tester"
	m := NewModel(a, 0, 600)
	m.width, m.height = 120, 40

	nm, _ := m.Update(collectDoneMsg{err: errors.New("boom"), reason: "temporary 503"})
	m = nm.(Model)
	nm, _ = m.Update(collectDoneMsg{rm: core.RenderModel{GeneratedAt: "t"}})
	m = nm.(Model)
	if m.status != "ok" || m.collectErr != "" {
		t.Errorf("a healthy gather should reset status/collectErr, got status=%q err=%q", m.status, m.collectErr)
	}
}
