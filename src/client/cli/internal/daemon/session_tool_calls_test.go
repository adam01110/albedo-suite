package daemon

import (
	"encoding/json"
	"fmt"
	"testing"

	"albedo/cli/internal/daemon/protocol"
)

func TestSessionToolCallsDecode(t *testing.T) {
	tool := `{"type":"tool","sequence":4,"data":{"entry_id":"9","position":9,"tool_call_id":"call","progress_call_id":"progress","status":"completed"%s}}`
	var entry protocol.HistoryEntry
	_ = json.Unmarshal([]byte(`{"id":"9","position":9,"kind":"tool","content":[{"kind":"json","field":"result","value":"ok"}],"tool":{"name":"python","tool_call_id":"call","progress_call_id":"progress"}}`), &entry)
	resolved, err := decodeHistoryEntries([]protocol.HistoryEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	for extra, want := range map[string]int{`,"session_tool_calls":112`: 112, `,"session_tool_calls":null`: -1, ``: -1} {
		notice, _, err := decodeChatEvent(json.RawMessage(fmt.Sprintf(tool, extra)))
		if err != nil {
			t.Fatalf("%q: %v", extra, err)
		}
		// The count rides the notice and survives its replacement by the entry.
		events, err := (&ChatClient{}).applyBatchNotices([]wireChatEvent{*notice}, 0, map[string]historyEntry{"9": resolved[0]})
		if err != nil || len(events) != 1 || events[0].ToolName != "python" {
			t.Fatalf("%q: resolve notice: %+v %v", extra, events, err)
		}
		for _, got := range []*int{notice.SessionToolCalls, events[0].SessionToolCalls} {
			if (want < 0) != (got == nil) || got != nil && *got != want {
				t.Fatalf("%q: %v", extra, got)
			}
		}
	}
	count := int64(111)
	if got := sessionValue(protocol.Session{SessionToolCalls: &count}).SessionToolCalls; got == nil || *got != 111 {
		t.Fatalf("session: %v", got)
	}
	if got := sessionValue(protocol.Session{}).SessionToolCalls; got != nil {
		t.Fatalf("absent session count: %v", *got)
	}
}
