package tui

import (
	"strings"
	"testing"
)

// TestPanelShortcutStrings asserts each remaining panel's context shortcut string carries
// its keys, always includes the universal `n` opener, and never leaks a global key. (The
// Jobs accordion panel — and its shortcut row — was retired in Phase 2; jobs are muxed
// sessions on the Jobs tab now.)
func TestPanelShortcutStrings(t *testing.T) {
	self := panelShortcuts(secSelf)
	if !strings.Contains(self, "space beg") || !strings.Contains(self, "n/enter open") {
		t.Errorf("SELF shortcut should carry space-beg and n/enter open: %q", self)
	}
	for _, list := range []int{secResp, secCommits} {
		if got := panelShortcuts(list); got != "n/enter open" {
			t.Errorf("list shortcut (%d) should be 'n/enter open', got %q", list, got)
		}
	}
	// No panel shortcut leaks a global key (those live on the scroll-indicator line).
	for _, s := range []int{secSelf, secResp, secCommits} {
		for _, banned := range []string{"s settings", "h help", "q quit", "r refresh", "B beg"} {
			if strings.Contains(panelShortcuts(s), banned) {
				t.Errorf("panel %d shortcut must not contain global key %q", s, banned)
			}
		}
	}
}

// TestTransientExpiresOnTicks asserts a transient auto-dismisses after transientTTLTicks
// secondMsg ticks (deterministic, tick-driven — not wall-clock).
func TestTransientExpiresOnTicks(t *testing.T) {
	m := settingsModel(t, false)
	(&m).setTransient("cleared #99")
	if m.transientTTL != transientTTLTicks {
		t.Fatalf("setTransient should arm TTL to %d, got %d", transientTTLTicks, m.transientTTL)
	}
	// One tick short of expiry the message survives.
	for i := 0; i < transientTTLTicks-1; i++ {
		mm, _ := m.Update(secondMsg{})
		m = mm.(Model)
	}
	if m.transientMsg == "" {
		t.Errorf("transient cleared too early (after %d ticks)", transientTTLTicks-1)
	}
	// The final tick clears it.
	mm, _ := m.Update(secondMsg{})
	m = mm.(Model)
	if m.transientMsg != "" {
		t.Errorf("transient must clear after %d ticks, still %q", transientTTLTicks, m.transientMsg)
	}
}
