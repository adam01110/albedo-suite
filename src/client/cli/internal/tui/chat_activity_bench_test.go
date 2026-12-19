package tui

import (
	"strings"
	"testing"

	"albedo/cli/internal/tui/chat/transcript"
)

func BenchmarkActivityRowsLargeResults(b *testing.B) {
	m := ChatModel{History: transcript.NewBoundedHistory(500, 4<<20)}
	for range activityLimit {
		m.History.Append(transcript.Entry{Kind: transcript.EntryTool, ToolName: "python", ToolTitle: "inspect fixture", ToolResult: `{"status":"ok","output":"` + strings.Repeat("x", 64<<10) + `"}`})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = m.activityRows()
	}
}
