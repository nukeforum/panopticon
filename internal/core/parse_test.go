package core

import "testing"

// ---- unit: parseStatusLenient / parseFixOutput tolerance --------------------
// These parse helpers back the beg session status channel and the per-job artifact
// sweep (readJobStatus); the headless remediation path that also used them was
// removed in Phase 3.

func TestParseStatusLenientTolerance(t *testing.T) {
	// prose-wrapped (the exact 'T' failure: result began with "The rebase…")
	if st, err := parseStatusLenient(`The rebase went fine. {"status":"resolved","summary":"ok"} Done.`); err != nil || st.Status != "resolved" {
		t.Errorf("prose-wrapped: st=%+v err=%v", st, err)
	}
	// fenced
	if st, err := parseStatusLenient("```json\n{\"status\":\"fixed\",\"related\":true}\n```"); err != nil || st.Status != "fixed" || !st.Related {
		t.Errorf("fenced: st=%+v err=%v", st, err)
	}
	// dropped trailing brace -> balanceClose repairs
	if st, err := parseStatusLenient(`{"status":"retried","summary":"x"`); err != nil || st.Status != "retried" {
		t.Errorf("balance-repair: st=%+v err=%v", st, err)
	}
	// garbage
	if _, err := parseStatusLenient("no json at all here"); err == nil {
		t.Errorf("garbage should error")
	}
}

func TestParseFixOutputEnvelopeProse(t *testing.T) {
	// claude -p envelope whose .result is prose + the JSON object (the 'T' case).
	env := `{"session_id":"sess-9","result":"The rebase is complete. {\"status\":\"resolved\",\"summary\":\"ok\"}"}`
	st, sid, err := parseFixOutput(env)
	if err != nil || st.Status != "resolved" || sid != "sess-9" {
		t.Fatalf("envelope prose: st=%+v sid=%q err=%v", st, sid, err)
	}
}
