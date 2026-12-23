package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// botWaitSnippet is the playbook's loop that waits for a bot's reply on a thread, as a
// session would run it: its placeholders filled in.
func botWaitSnippet(t *testing.T, thread string, minutes int) string {
	t.Helper()
	const open, end = "\n  ```zsh\n", "\n  ```\n"
	if n := strings.Count(string(defaultStalledPlaybook), open); n != 1 {
		t.Fatalf("%d zsh blocks in the playbook, want 1", n)
	}
	_, after, _ := strings.Cut(string(defaultStalledPlaybook), open)
	s, _, ok := strings.Cut(after, end)
	if !ok {
		t.Fatal("the playbook's zsh block has no end")
	}
	for from, to := range map[string]string{"<thread id>": thread, "<minutes>": strconv.Itoa(minutes)} {
		if n := strings.Count(s, from); n != 1 {
			t.Fatalf("%d %q in the snippet, want 1:\n%s", n, from, s)
		}
		s = strings.Replace(s, from, to, 1)
	}
	return s
}

// fakeBotWaitGH answers call N with $FAKE/N.json (the last one again once they run out),
// or fails as gh does when that is empty. Like GitHub it sends a comment's body only if
// the query asks for it, and like gh it applies --jq and prints strings raw.
const fakeBotWaitGH = `#!/bin/sh
echo call >>"$FAKE/calls"
n=$(($(wc -l <"$FAKE/calls")))
while [ ! -e "$FAKE/$n.json" ]; do n=$((n - 1)); done
filter=. query= id=
while [ $# -gt 0 ]; do
  case $1 in
    --jq) filter=$2; shift ;;
    query=*) query=$1 ;;
    id=*) id=$1 ;;
  esac
  shift
done
[ "$id" = id=THREAD_1 ] || { echo "gh: wrong thread: $id" >&2; exit 1; }
[ -s "$FAKE/$n.json" ] || { echo "gh: HTTP 502" >&2; exit 1; }
case $query in
  *body*) jq -r "$filter" "$FAKE/$n.json" ;;
  *) jq 'del(.data.node.comments.nodes[]?.body)' "$FAKE/$n.json" | jq -r "$filter" ;;
esac
`

// TestPlaybookBotWait runs the playbook's wait loop under zsh, the sessions' shell. A
// loop a session wrote itself waited the full hour although the bot had replied: zsh's
// echo broke the JSON of a multi-line comment, and the loop hid jq's error.
func TestPlaybookBotWait(t *testing.T) {
	for _, tool := range []string{"zsh", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s: %v", tool, err)
		}
	}
	thread := func(resolved bool, login string) string {
		return fmt.Sprintf(`{"data":{"node":{"isResolved":%t,"comments":{"nodes":[{"author":{"login":%q},"body":"First line.\n\n- second\tline"}]}}}}`, resolved, login)
	}
	const minutes = 5
	cases := []struct {
		name    string
		answers []string // gh's, call by call; "" fails
		calls   int
		slept   int // seconds
		out     string
		err     string // in stderr, with a non-zero exit; "" wants success and no stderr
	}{
		{"bot replied already", []string{thread(false, "coderabbitai")}, 1, 0, "last: coderabbitai\n", ""},
		{"bot replies later", []string{thread(false, "octocat"), thread(false, "octocat"), thread(false, "coderabbitai")}, 3, 120, "last: coderabbitai\n", ""},
		{"thread resolved", []string{thread(false, "octocat"), thread(true, "octocat")}, 2, 60, "last: resolved\n", ""},
		{"no reply", []string{thread(false, "octocat")}, minutes + 1, minutes * 60, "last: octocat\n", ""},
		{"gh fails", []string{thread(false, "octocat"), "", thread(false, "coderabbitai")}, 2, 60, "the query failed: this says nothing about a reply\n", "gh: HTTP 502"},
		{"id of something else", []string{`{"data":{"node":{}}}`}, 1, 0, "the query failed: this says nothing about a reply\n", "no thread or author"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, text string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write("gh", fakeBotWaitGH)
			write("sleep", "#!/bin/sh\necho \"$1\" >>\"$FAKE/slept\"\n")
			write("calls", "")
			write("slept", "")
			for i, a := range c.answers {
				write(fmt.Sprintf("%d.json", i+1), a)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "zsh", "-f", "-c", botWaitSnippet(t, "THREAD_1", minutes))
			cmd.Env = append(os.Environ(), "FAKE="+dir, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.WaitDelay = time.Second
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if ctx.Err() != nil {
				t.Fatal("the loop doesn't end")
			}

			if (err != nil) != (c.err != "") || !strings.Contains(stderr.String(), c.err) || c.err == "" && stderr.Len() > 0 {
				t.Errorf("exit %v, stderr %q; want the error %q", err, stderr.String(), c.err)
			}
			if stdout.String() != c.out {
				t.Errorf("printed %q, want %q", stdout.String(), c.out)
			}
			read := func(name string) []string {
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return strings.Fields(string(b))
			}
			slept := 0
			for _, s := range read("slept") {
				n, err := strconv.Atoi(s)
				if err != nil {
					t.Fatal(err)
				}
				slept += n
			}
			if calls := len(read("calls")); calls != c.calls || slept != c.slept {
				t.Errorf("asked gh %d times and slept %ds, want %d and %ds", calls, slept, c.calls, c.slept)
			}
		})
	}
}
