package tui

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chat/transcript"
)

func TestActivityCountBeyondVisibleRows(t *testing.T) {
	m := activityChat(t)
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventUser, Source: "chat", Text: "work"})
	for i := range 20 {
		activityFinish(&m, strconv.Itoa(i), "same label", `{"status":"ok"}`)
	}
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTurnCompleted})
	if text := activityText(m); !strings.Contains(text, "activity · 20") {
		t.Fatal(text)
	}
	// Later chat and mail turns keep adding to the session counter.
	for i, source := range []daemon.InputSource{"chat", "mail"} {
		activityEvent(&m, daemon.StreamEvent{Type: daemon.EventUser, Source: source, Text: "more"})
		activityFinish(&m, fmt.Sprint("next", source), "same label", `{"status":"ok"}`)
		activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTurnCompleted})
		if text, want := activityText(m), fmt.Sprint("activity · ", 21+i); !strings.Contains(text, want) {
			t.Fatalf("%s turn: %s", source, text)
		}
	}
	// A snapshot reset rebuilds the count from replayed history.
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventReset})
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTool, EntryID: "replayed", ToolName: "python", ToolResult: `{"status":"ok"}`, Replayed: true})
	if got := m.activityCount(); got != 1 {
		t.Fatalf("reset count: %d", got)
	}
}

func TestActivityCountFollowsDaemonSessionTotal(t *testing.T) {
	m := activityChat(t)
	// Re-entry loads one page of three calls from a session of 111.
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventReset, Snapshot: &daemon.Session{SessionToolCalls: new(111)}})
	for i := range 3 {
		activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTool, EntryID: fmt.Sprint("page", i), ToolName: "python", Replayed: true})
	}
	if got := m.activityCount(); got != 111 {
		t.Fatalf("snapshot count: %d", got)
	}
	m.loadingOlder = true
	m, _ = m.Update(ChatOlderLoadedMsg{SessionID: m.SessionID, Generation: m.Generation, Page: &daemon.HistoryPage{Events: []daemon.StreamEvent{
		{Type: daemon.EventTool, EntryID: "older", ToolName: "python", Replayed: true},
	}}})
	if got := m.activityCount(); got != 111 {
		t.Fatalf("older page recounted: %d", got)
	}
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTool, EntryID: "live", ToolName: "python", SessionToolCalls: new(112)})
	// A settled turn has no working phase to add.
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTurnCompleted})
	if got := m.activityCount(); got != 112 {
		t.Fatalf("live count: %d", got)
	}
	// A live call whose count could not be read still adds itself.
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTool, EntryID: "unread", ToolName: "python"})
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTurnCompleted})
	if got := m.activityCount(); got != 113 {
		t.Fatalf("unread count: %d", got)
	}
	// A daemon without the count falls back to loaded history.
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventReset, Snapshot: &daemon.Session{}})
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTool, EntryID: "fallback", ToolName: "python", Replayed: true})
	if got := m.activityCount(); got != 1 {
		t.Fatalf("fallback count: %d", got)
	}
}

func TestActivityCountRetentionAndFooter(t *testing.T) {
	m := activityChat(t)
	m.History = transcript.NewBoundedHistory(10, 2*1024*1024)
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventUser, Source: "chat", Text: "work"})
	for i := range 30 {
		activityFinish(&m, strconv.Itoa(i), "same label", `{"status":"ok"}`)
	}
	if got := m.activityCount(); got != 31 { // Includes the current working phase.
		t.Fatalf("live count: %d", got)
	}
	activityFinish(&m, "extra", "same label", `{"status":"ok"}`)
	if text := activityText(m); !strings.Contains(text, "activity · 32") {
		t.Fatalf("evicted history dropped count: %s", text)
	}
	activityEvent(&m, daemon.StreamEvent{Type: daemon.EventTurnCompleted})
	if got := m.activityCount(); got != 31 {
		t.Fatalf("settled count: %d", got)
	}
	m.SetSize(60, 12)
	if text := strings.Join(m.glanceCounts(), " "); !strings.Contains(text, "activity 31") {
		t.Fatal(text)
	}
}
