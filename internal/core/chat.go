package core

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// ChatEntry is one line of a job's Q&A transcript.
type ChatEntry struct {
	Role string `json:"role"` // "session" | "user"
	Text string `json:"text"`
	TS   string `json:"ts"`
}

func (a *App) chatPath(number int) string {
	return filepath.Join(a.Dir, "chat-"+itoa(number)+".jsonl")
}

// AppendChat appends one transcript entry (chat-<n>.jsonl). The beg send path records
// the operator's approval turn here; the file survives repaint / restart.
func (a *App) AppendChat(number int, role, text string) {
	_ = os.MkdirAll(a.Dir, 0o755)
	f, err := os.OpenFile(a.chatPath(number), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(ChatEntry{Role: role, Text: text, TS: nowUTC()})
	_, _ = f.Write(append(b, '\n'))
}
