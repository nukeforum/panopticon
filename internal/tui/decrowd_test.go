package tui

import (
	"testing"
)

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
