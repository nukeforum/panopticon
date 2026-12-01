package core

import (
	"strings"

	"github.com/mattn/go-runewidth"
)

// DisplayWidth returns the terminal display width of s (double-width emoji count
// as 2), ignoring any content — callers strip escapes first where needed.
//
// runewidth undercounts emoji-presentation sequences — a base char followed by
// VS16 (U+FE0F), e.g. "✉️"/"⚠️" — as width 1, but terminals (Warp) render them as
// full-width emoji (2). We promote any VS16-terminated base that runewidth scored
// as 1 up to 2, so panel padding and right borders align with what the terminal
// actually draws.
func DisplayWidth(s string) int {
	w := 0
	var prev rune
	for _, r := range s {
		if r == 0xFE0F { // VS16 → emoji presentation; force the base up to width 2
			if runewidth.RuneWidth(prev) == 1 {
				w++
			}
			prev = 0
			continue
		}
		w += runewidth.RuneWidth(r)
		prev = r
	}
	return w
}

var asciiReplacer = strings.NewReplacer(
	"—", "-", // em dash
	"–", "-", // en dash
	"’", "'", // right single quote
	"‘", "'", // left single quote
	"“", `"`, // left double quote
	"”", `"`, // right double quote
)

// Asciiize normalizes common typographic punctuation to ASCII and strips any
// remaining non-printable-ASCII bytes, matching the bash asciiize.
func Asciiize(s string) string {
	s = asciiReplacer.Replace(s)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c <= 0x7e {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// AsciiizeMultiline is Asciiize but PRESERVES newlines (so multi-paragraph session
// output keeps its line breaks instead of collapsing into one wall of text) and
// expands tabs to two spaces. Each line is Asciiize'd independently.
func AsciiizeMultiline(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = Asciiize(strings.ReplaceAll(ln, "\t", "  "))
	}
	return strings.Join(lines, "\n")
}

// Trunc truncates s to a display width of n columns, ending in ".." when it
// overflows. Uses display width so double-width runes don't under-count.
func Trunc(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if DisplayWidth(s) <= n {
		return s
	}
	limit := n - 2
	if limit < 0 {
		limit = 0
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if w+rw > limit {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + ".."
}

// PadRight pads s with spaces to a display width of n (no-op if already >= n).
func PadRight(s string, n int) string {
	w := DisplayWidth(s)
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}

// Hr returns n dashes.
func Hr(n int) string { return strings.Repeat("-", n) }

// WrapWidth word-wraps s to a display width of w columns, hard-breaking any single
// word longer than w so no fragment ever exceeds the budget. Width is measured with
// DisplayWidth (runewidth) to match the rest of the frame's budgeting. Returns at
// least one line (empty input → [""]). Runs of whitespace are collapsed to a single
// space, which is fine for the transcript lines this serves.
func WrapWidth(s string, w int) []string {
	if w < 1 {
		w = 1
	}
	if DisplayWidth(s) <= w {
		return []string{s}
	}
	var out []string
	var b strings.Builder
	cw := 0
	flush := func() {
		out = append(out, b.String())
		b.Reset()
		cw = 0
	}
	for _, word := range strings.Fields(s) {
		// Hard-break a word that cannot fit on a line by itself.
		for DisplayWidth(word) > w {
			space := w - cw
			if cw > 0 {
				space-- // account for the separating space
			}
			if space < 1 {
				flush()
				continue
			}
			head, rest := takeWidth(word, space)
			if cw > 0 {
				b.WriteByte(' ')
				cw++
			}
			b.WriteString(head)
			cw += DisplayWidth(head)
			flush()
			word = rest
		}
		ww := DisplayWidth(word)
		if ww == 0 {
			continue
		}
		need := ww
		if cw > 0 {
			need++ // separating space
		}
		if cw+need > w {
			flush()
		}
		if cw > 0 {
			b.WriteByte(' ')
			cw++
		}
		b.WriteString(word)
		cw += ww
	}
	if b.Len() > 0 || len(out) == 0 {
		flush()
	}
	return out
}

// takeWidth splits s into the longest prefix whose display width is <= w and the
// remainder. It always consumes at least the first rune (so callers make progress
// even when w is smaller than a single rune's width).
func takeWidth(s string, w int) (string, string) {
	acc := 0
	for i, r := range s {
		rw := runewidth.RuneWidth(r)
		if i > 0 && acc+rw > w {
			return s[:i], s[i:]
		}
		acc += rw
	}
	return s, ""
}
