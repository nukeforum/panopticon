package core

import (
	"strings"
	"testing"
)

// TestDisplayWidthEmojiVS16 locks in the border-alignment fix: emoji-presentation
// sequences (base + VS16 U+FE0F) must measure as full width 2 — runewidth alone
// scores them 1, which drifted the SELF panel's right border on ✉️ rows.
func TestDisplayWidthEmojiVS16(t *testing.T) {
	cases := []struct {
		s    string
		want int
	}{
		{"✉️", 2}, // U+2709 U+FE0F — the waiting-feedback glyph that misaligned
		{"⚠️", 2}, // U+26A0 U+FE0F
		{"✅", 2},  // single-rune emoji already correct
		{"🔴", 2},
		{"ab", 2},    // plain ASCII
		{"✉️ ok", 5}, // emoji(2) + space(1) + "ok"(2)
		{"a✉️b", 4},  // 1 + 2 + 1
	}
	for _, c := range cases {
		if got := DisplayWidth(c.s); got != c.want {
			t.Errorf("DisplayWidth(%q) = %d, want %d", c.s, got, c.want)
		}
	}
}

// TestAsciiizeMultiline: newlines are preserved (so session paragraphs keep their
// line breaks) while other control chars are still stripped and tabs → two spaces.
func TestAsciiizeMultiline(t *testing.T) {
	got := AsciiizeMultiline("line one\nline\ttwo\r\nthree")
	// \r (0x0d) is a stripped control char; \n splits; \t → "  ".
	want := "line one\nline  two\nthree"
	if got != want {
		t.Errorf("AsciiizeMultiline = %q, want %q", got, want)
	}
	if n := len(strings.Split(got, "\n")); n != 3 {
		t.Errorf("expected 3 preserved lines, got %d", n)
	}
	// Plain Asciiize still collapses everything to one line (unchanged behavior).
	if strings.Contains(Asciiize("a\nb"), "\n") {
		t.Error("Asciiize must still strip newlines")
	}
}

func TestWrapWidth(t *testing.T) {
	// Short line passes through unchanged.
	if got := WrapWidth("hello world", 40); len(got) != 1 || got[0] != "hello world" {
		t.Fatalf("short line should pass through: %+v", got)
	}

	// Empty input yields a single empty line (never nil).
	if got := WrapWidth("", 10); len(got) != 1 || got[0] != "" {
		t.Fatalf("empty input should yield [\"\"], got %+v", got)
	}

	// A long line wraps: every fragment fits the width, all words survive (nothing
	// is clipped off the edge), and order is preserved.
	src := "[session] " + strings.Repeat("word ", 40)
	frags := WrapWidth(src, 20)
	if len(frags) < 2 {
		t.Fatalf("long line should wrap into multiple fragments, got %d", len(frags))
	}
	for _, f := range frags {
		if DisplayWidth(f) > 20 {
			t.Errorf("fragment exceeds width 20 (%d): %q", DisplayWidth(f), f)
		}
	}
	joined := strings.Join(frags, " ")
	if strings.Count(joined, "word") != 40 {
		t.Errorf("wrap dropped/duplicated words: want 40 'word', got %d", strings.Count(joined, "word"))
	}

	// A single word longer than the width is hard-broken so it still fits.
	long := strings.Repeat("x", 50)
	hb := WrapWidth(long, 10)
	if len(hb) < 5 {
		t.Fatalf("over-long word should hard-break into >=5 rows, got %d", len(hb))
	}
	total := 0
	for _, f := range hb {
		if DisplayWidth(f) > 10 {
			t.Errorf("hard-break fragment exceeds width 10: %q", f)
		}
		total += len(strings.TrimSpace(f))
	}
	if total != 50 {
		t.Errorf("hard-break lost characters: want 50, got %d", total)
	}
}
