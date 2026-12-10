// Package pluginkit holds the helpers panopticon shares with its plugins: reading a
// headless claude session's reply, and writing a file atomically.
package pluginkit

import (
	"encoding/json"
	"regexp"
	"strings"
)

// UnwrapResult returns the envelope's .result string (a claude -p wrapper) when
// present and the top-level object is NOT itself the status object; else raw.
func UnwrapResult(raw string) string {
	var env map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &env) != nil {
		return raw
	}
	if _, hasStatus := env["status"]; hasStatus {
		return raw // top-level object already looks like the contract
	}
	if res, ok := env["result"]; ok {
		var s string
		if json.Unmarshal(res, &s) == nil {
			return s
		}
	}
	return raw
}

// CleanStatusJSON is the lenient extraction step shared by every status parser: slice
// to the outermost braces, drop fences, then a bounded brace-balance if still invalid.
func CleanStatusJSON(s string) string {
	p := sliceObj(stripFences(strings.TrimSpace(s)))
	if !json.Valid([]byte(p)) {
		p = balanceClose(p)
	}
	return p
}

// sliceObj keeps the substring from the first '{' to the last '}'.
func sliceObj(s string) string {
	i := strings.IndexByte(s, '{')
	if i < 0 {
		return s
	}
	j := strings.LastIndexByte(s, '}')
	if j < i {
		return s[i:]
	}
	return s[i : j+1]
}

var fenceLine = regexp.MustCompile("(?m)^[ \t]*```.*$")

// stripFences removes markdown code-fence lines (```/```json).
func stripFences(s string) string { return fenceLine.ReplaceAllString(s, "") }

// balanceClose appends up to 8 missing }/] closers when the only defect is
// unclosed containers at EOF (respecting string/escape state); it refuses (returns
// s unchanged) on unmatched/mismatched closers or an unterminated string.
func balanceClose(s string) string {
	var stack []byte
	instr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if instr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				instr = false
			}
			continue
		}
		switch c {
		case '"':
			instr = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) == 0 {
				return s
			}
			top := stack[len(stack)-1]
			if (c == '}' && top == '{') || (c == ']' && top == '[') {
				stack = stack[:len(stack)-1]
			} else {
				return s
			}
		}
	}
	if instr || len(stack) == 0 || len(stack) > 8 {
		return s
	}
	var b strings.Builder
	b.WriteString(s)
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == '{' {
			b.WriteByte('}')
		} else {
			b.WriteByte(']')
		}
	}
	return b.String()
}
