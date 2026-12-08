package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/testwire"

	tea "charm.land/bubbletea/v2"
)

func pastedLog(label string, count int) string {
	lines := make([]string, count)
	for i := range lines {
		lines[i] = fmt.Sprintf("%s line %d", label, i)
	}
	return strings.Join(lines, "\n")
}

// Long pastes collapse into markers, one backspace removes a whole marker and
// its paste, and the submission carries each kept paste beside the marker
// that places it, which the daemon expands for the model.
func TestPasteMarkersTravelWithTheirPastes(t *testing.T) {
	var mu sync.Mutex
	var admitted map[string]any
	conn := commandTestConnection(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/sessions/test/inputs/") {
			testwire.WriteProblem(w, http.StatusNotFound, "not_found", r.URL.Path)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(body, &admitted)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(testwire.Input("test", strings.TrimPrefix(r.URL.Path, "/sessions/test/inputs/"), "message", "pending"))
	})
	m := NewChatModel(&daemon.Session{ID: "test", Workspace: "/work"}, daemon.NewChatClient(conn, "test"))
	t.Cleanup(m.Close)
	m.SetSize(100, 40)
	typeText := func(s string) {
		for _, r := range s {
			m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	logs := pastedLog("log", 30)
	// The suite's composer starts in NORMAL, so typing needs INSERT first.
	typeText("i")
	typeText("first ")
	m, _ = m.Update(tea.PasteMsg{Content: logs})
	m, _ = m.Update(tea.PasteMsg{Content: pastedLog("dropped", 12)})
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	typeText(" end")

	var cmds []tea.Cmd
	m.submitPrompt(m.TextArea.Value(), &cmds)
	var sent *ChatTurnSentMsg
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		if msg, ok := cmd().(ChatTurnSentMsg); ok {
			sent = &msg
		}
	}
	if sent == nil || sent.Err != nil {
		t.Fatalf("the submission failed: %+v", sent)
	}
	mu.Lock()
	defer mu.Unlock()
	text, _ := admitted["text"].(string)
	var pastes []string
	raw, _ := admitted["pastes"].([]any)
	for _, paste := range raw {
		value, _ := paste.(string)
		pastes = append(pastes, value)
	}
	if text != "first [Paste #1, +30 lines] end" || !slices.Equal(pastes, []string{logs}) {
		t.Fatalf("admitted %q with pastes %d; want the first paste in place and the removed one gone", text, len(pastes))
	}
}
