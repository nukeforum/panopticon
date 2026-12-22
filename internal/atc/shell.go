package atc

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Reading shell commands: which simple commands a command line runs, and what a script
// it names contains. This is pattern matching, not a shell parser; the patterns are the
// original's, and where Go's regexp lacks a feature the original used (backreferences,
// lookahead) the match is written out by hand to give the same answer.

var (
	segmentRE         = regexp.MustCompile(`[;&|\n(]+`)
	envPrefixRE       = regexp.MustCompile(`^(?:\w+=(?:"[^"]*"|'[^']*'|\S*)\s+)+`)
	wrapperArgumentRE = regexp.MustCompile(`^(\d+(\.\d+)?[smhd]?|\w+=\S*)$`)
	quotedRE          = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'[^']*'`)
	runsItsArgumentRE = regexp.MustCompile(`(?:\s-\w*c|\beval)\s*$`)
	heredocOpenRE     = regexp.MustCompile(`^<<-?\s*`)
	cdRE              = regexp.MustCompile(`\bcd\s+(\S+)`)
)

// wrappers are commands that run the command that follows them.
var wrappers = map[string]bool{
	"sh": true, "zsh": true, "bash": true, "time": true, "nohup": true, "exec": true, "command": true,
	"caffeinate": true, "eval": true, "timeout": true, "gtimeout": true, "nice": true, "env": true, "stdbuf": true,
}

// opensCommand are the shell words a command can follow on the same line: a brace group
// or function body, the end of a function's `()`, and the keywords of a compound command.
var opensCommand = map[string]bool{
	"{": true, "}": true, ")": true, "){": true, "!": true,
	"if": true, "then": true, "elif": true, "else": true, "while": true, "until": true, "do": true,
}

// commandWords is the words of the command in one segment of a command line, without
// its env assignments and without what opens a group, a function body or a branch: the
// command follows those, with env assignments of its own (`gw() { A=b ./gradlew "$@"; }`).
func commandWords(segment string) []string {
	words := strings.Fields(envPrefixRE.ReplaceAllString(pyStrip(segment), ""))
	for len(words) > 0 && opensCommand[words[0]] {
		words = strings.Fields(envPrefixRE.ReplaceAllString(strings.Join(words[1:], " "), ""))
	}
	return words
}

// shells are the wrappers that take a script to run.
var shells = map[string]bool{"sh": true, "zsh": true, "bash": true}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// pyStrip is Python's str.strip(): Go's TrimSpace also trims U+0085 and U+00A0, which
// is the same set Python trims, so it only names the intent.
func pyStrip(s string) string { return strings.TrimSpace(s) }

// stripHeredocs drops heredoc bodies: text written to a file is not a command being run.
//
// The original is the regular expression  <<-?\s*(['"]?)(\w+)\1.*?\n\s*\2\b  with `.`
// matching newlines, replaced by nothing.
func stripHeredocs(command string) string {
	var out strings.Builder
	for i := 0; i < len(command); {
		if end := heredocEnd(command, i); end > i {
			i = end
			continue
		}
		out.WriteByte(command[i])
		i++
	}
	return out.String()
}

// heredocEnd returns where a heredoc starting at i ends, or -1 if none starts there.
func heredocEnd(s string, i int) int {
	open := heredocOpenRE.FindString(s[i:])
	if open == "" {
		return -1
	}
	// \s* is greedy but may give characters back; only the tag's start matters, and a tag
	// cannot start on whitespace, so the greedy position is the only one that can match.
	try := func(from int, quote byte) int {
		tagEnd := from
		for tagEnd < len(s) && isWord(s[tagEnd]) {
			tagEnd++
		}
		// \w+ gives characters back until the rest matches: longest tag first.
		for end := tagEnd; end > from; end-- {
			after := end
			if quote != 0 {
				if after >= len(s) || s[after] != quote {
					continue
				}
				after++
			}
			if close := heredocClose(s, after, s[from:end]); close >= 0 {
				return close
			}
		}
		return -1
	}
	from := i + len(open)
	if from < len(s) && (s[from] == '\'' || s[from] == '"') {
		if end := try(from+1, s[from]); end >= 0 {
			return end
		}
	}
	return try(from, 0)
}

// heredocClose finds the first  \n\s*TAG\b  at or after from and returns its end.
func heredocClose(s string, from int, tag string) int {
	for at := from; ; {
		newline := strings.IndexByte(s[at:], '\n')
		if newline < 0 {
			return -1
		}
		at += newline
		// \s* may stop anywhere in the run of whitespace, so try the tag after each prefix.
		for p := at + 1; ; p++ {
			if strings.HasPrefix(s[p:], tag) {
				end := p + len(tag)
				if end == len(s) || !isWord(s[end]) {
					return end
				}
			}
			if p >= len(s) || !isSpace(s[p]) {
				break
			}
		}
		at++
	}
}

// maskQuoted blanks the command separators inside quoted text: a `|` in a grep pattern
// starts no command. Text a shell will run is left alone: the argument of `sh -c` /
// `eval`, and anything holding a command substitution.
func maskQuoted(command string) string {
	var out strings.Builder
	last := 0
	for _, m := range quotedRE.FindAllStringIndex(command, -1) {
		text := command[m[0]:m[1]]
		out.WriteString(command[last:m[0]])
		if strings.Contains(text, "$(") || strings.Contains(text, "`") || runsItsArgumentRE.MatchString(command[:m[0]]) {
			out.WriteString(text)
		} else {
			out.WriteString(segmentRE.ReplaceAllStringFunc(text, func(s string) string { return strings.Repeat(" ", len(s)) }))
		}
		last = m[1]
	}
	out.WriteString(command[last:])
	return out.String()
}

// simpleCommand is the command word of one simple command and the words after it.
type simpleCommand struct {
	word string
	args []string
}

// firstWords is the command word of each simple command in command, with env
// assignments and wrappers skipped.
func firstWords(command string) []simpleCommand {
	var found []simpleCommand
	for _, segment := range segmentRE.Split(maskQuoted(command), -1) {
		words := commandWords(segment)
		// A shell told only to read a script (-n) runs nothing in it.
		if len(words) > 1 && shells[words[0]] && words[1] == "-n" {
			continue
		}
		wrapped := false
		for len(words) > 0 && (wrappers[words[0]] || strings.HasPrefix(words[0], "-") ||
			(wrapped && wrapperArgumentRE.MatchString(words[0]))) {
			wrapped = wrapped || wrappers[words[0]]
			words = words[1:]
		}
		if len(words) > 0 {
			found = append(found, simpleCommand{strings.Trim(words[0], `"'`), words[1:]})
		}
	}
	return found
}

// assignment is one NAME=value found in a command.
type assignment struct{ name, value string }

// assignments finds every match of  (?:^|[\s;&(])(\w+)=(["']?)([^\s;"'&|]+)\2  as the
// original's findall does: left to right, not overlapping.
func assignments(command string) []assignment {
	var found []assignment
	for i := 0; i < len(command); {
		at := i
		if i > 0 || len(command) == 0 {
			// Not at the start of the text: one separator character must come first.
			if !(isSpace(command[i]) || strings.IndexByte(";&(", command[i]) >= 0) {
				i++
				continue
			}
			at = i + 1
		}
		if end, a, ok := assignmentAt(command, at); ok {
			found = append(found, a)
			i = end
			continue
		}
		if i == 0 && len(command) > 0 && (isSpace(command[0]) || strings.IndexByte(";&(", command[0]) >= 0) {
			// At the very start the separator alternative is tried after ^ fails.
			if end, a, ok := assignmentAt(command, 1); ok {
				found = append(found, a)
				i = end
				continue
			}
		}
		i++
	}
	return found
}

// assignmentAt matches  (\w+)=(["']?)([^\s;"'&|]+)\2  at position at.
func assignmentAt(s string, at int) (end int, a assignment, ok bool) {
	nameEnd := at
	for nameEnd < len(s) && isWord(s[nameEnd]) {
		nameEnd++
	}
	if nameEnd == at || nameEnd >= len(s) || s[nameEnd] != '=' {
		return 0, a, false
	}
	valueStart := nameEnd + 1
	var quote byte
	if valueStart < len(s) && (s[valueStart] == '"' || s[valueStart] == '\'') {
		quote = s[valueStart]
		valueStart++
	}
	valueEnd := valueStart
	for valueEnd < len(s) && !isSpace(s[valueEnd]) && strings.IndexByte(`;"'&|`, s[valueEnd]) < 0 {
		valueEnd++
	}
	if valueEnd == valueStart {
		// A quote with nothing usable after it; without the quote the value would have to
		// start on that quote character, which it cannot.
		return 0, a, false
	}
	if quote != 0 {
		// The closing quote must follow the whole value: a shorter value would be followed
		// by a value character, never by the quote.
		if valueEnd >= len(s) || s[valueEnd] != quote {
			return 0, a, false
		}
		return valueEnd + 1, assignment{s[at:nameEnd], s[valueStart:valueEnd]}, true
	}
	return valueEnd, assignment{s[at:nameEnd], s[valueStart:valueEnd]}, true
}

var (
	adbFunctionRE = regexp.MustCompile(`(\w+)\s*\(\)\s*\{([^}]*\badb\s[^}]*)\}`)
	adbVariableRE = regexp.MustCompile(`(?:^|[\s;&(])(\w+)=(?:"((?:[^"\s]*/)?adb(?:\s[^"\n]*)?)"|'((?:[^'\s]*/)?adb(?:\s[^'\n]*)?)'|([^\s;&|"']*/adb|adb)(?:$|[\s;&|]))`)
	allArgumentRE = regexp.MustCompile(`"\$[@*]"|\$[@*]`)
	mentionsAdbRE = regexp.MustCompile(`\badb\s`)
)

// adbCommands is command with its adb invocations in plain sight, for adbRE to find. A
// session that works on one device names it once, in a function or a variable, and then
// runs `a install app.apk` or `$A install app.apk`: such a call is written out. And a
// quoted text that only mentions adb (a message, a search pattern) loses the word; text a
// shell will run keeps it, as in maskQuoted. So does one over several lines, since an
// apostrophe in a comment would otherwise hide the commands up to the next one.
func adbCommands(command string) string {
	if !strings.Contains(command, "adb") {
		return command
	}
	full := command
	for _, m := range adbVariableRE.FindAllStringSubmatch(command, -1) {
		name, value := m[1], m[2]+m[3]+m[4]
		use := regexp.MustCompile(`"\$` + name + `"|"\$\{` + name + `\}"|\$\{` + name + `\}|\$` + name + `\b`)
		full = use.ReplaceAllLiteralString(full, value)
	}
	calls := ""
	for _, m := range adbFunctionRE.FindAllStringSubmatch(full, -1) {
		name, body := m[1], m[2]
		if !allArgumentRE.MatchString(body) {
			continue // what it does is all in its body
		}
		call := regexp.MustCompile(`(?:^|[;&|\n({]|\b(?:do|then|else|if|elif|while|until)\s|!\s)[ \t]*` + name + `[ \t]+([^;&|\n]*)`)
		for _, c := range call.FindAllStringSubmatch(full, -1) {
			calls += "\n" + allArgumentRE.ReplaceAllLiteralString(body, c[1])
		}
	}
	var out strings.Builder
	last := 0
	for _, m := range quotedRE.FindAllStringIndex(full, -1) {
		text := full[m[0]:m[1]]
		out.WriteString(full[last:m[0]])
		if !strings.Contains(text, "\n") && !strings.Contains(text, "$(") && !strings.Contains(text, "`") && !runsItsArgumentRE.MatchString(full[:m[0]]) {
			text = mentionsAdbRE.ReplaceAllString(text, "")
		}
		out.WriteString(text)
		last = m[1]
	}
	out.WriteString(full[last:])
	return out.String() + calls
}

// scriptText is the contents of the script word names, if it can be found: wrappers
// hide what a command runs.
func (e *Env) scriptText(word, command, cwd string) string {
	for _, a := range assignments(command) {
		word = strings.ReplaceAll(word, "${"+a.name+"}", a.value)
		word = strings.ReplaceAll(word, "$"+a.name, a.value)
	}
	word = e.expandHome(strings.Trim(word, `"'`))
	var candidates []string
	if filepath.IsAbs(word) {
		candidates = []string{word}
	} else {
		candidates = append(candidates, pyJoin(cwd, word))
		for _, m := range cdRE.FindAllStringSubmatch(command, -1) {
			candidates = append(candidates, pyJoin(e.expandHome(strings.Trim(m[1], `"'`)), word))
		}
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || info.Size() > 256*1024 {
			continue
		}
		data, err := os.ReadFile(candidate)
		if err != nil {
			continue
		}
		// The original read the file as text: undecodable bytes dropped, line endings made \n.
		text := strings.ToValidUTF8(string(data), "")
		return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	}
	return ""
}

// pyJoin is Python's os.path.join for two parts: no cleaning, and an absolute second
// part replaces the first.
func pyJoin(base, name string) string {
	if strings.HasPrefix(name, "/") {
		return name
	}
	if base == "" || strings.HasSuffix(base, "/") {
		return base + name
	}
	return base + "/" + name
}

// runsScript is the first .sh script some simple command in command executes (not merely
// names), or "".
func runsScript(command string) string {
	for _, segment := range segmentRE.Split(command, -1) {
		words := commandWords(segment)
		if len(words) > 0 {
			switch words[0] {
			case "sh", "zsh", "bash", "source", ".":
				words = words[1:]
			}
		}
		if len(words) > 0 && strings.HasSuffix(words[0], ".sh") {
			return words[0]
		}
	}
	return ""
}
