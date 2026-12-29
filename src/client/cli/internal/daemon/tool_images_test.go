package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/testutil/testwire"
)

func TestToolImagesReadAuthenticatedBoundedResource(t *testing.T) {
	for _, failure := range []string{"", "missing", "size", "oversized"} {
		t.Run(failure, func(t *testing.T) {
			conn := controlledConnection(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/sessions/s/history/42/image-0" || r.Header.Get("Authorization") != "Bearer token" || r.Method != http.MethodGet {
					t.Errorf("wrong image request: %s %s auth %q", r.Method, r.URL, r.Header.Get("Authorization"))
				}
				if failure == "missing" {
					testwire.WriteProblem(w, http.StatusNotFound, "content_unknown", "no such image")
					return
				}
				w.Header().Set("Content-Type", "image/png")
				if failure == "oversized" {
					_, _ = w.Write(bytes.Repeat([]byte{'x'}, MaxPreviewImageBytes+1))
					return
				}
				_, _ = w.Write([]byte("png"))
			})
			size := 3
			if failure == "size" {
				size = 4
			}
			data, err := NewChatClient(conn, "s").ReadImage(t.Context(), ImageMetadata{Bytes: size, Reference: "/sessions/s/history/42/image-0"})
			if failure != "" {
				if err == nil {
					t.Fatal("invalid image resource accepted")
				}
				return
			}
			if err != nil || string(data) != "png" {
				t.Fatalf("read image: %q %v", data, err)
			}
		})
	}
}

const testImageVersion = "14513f9ac50e77dc4c0422201145218613714d5fdb0292f49aa568e14324b13c"

// The daemon versions stored images with their content hash; the read keeps it.
func TestToolImagesReadVersionedReference(t *testing.T) {
	conn := controlledConnection(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sessions/s/history/42/image-0" || r.URL.RawQuery != "v="+testImageVersion {
			t.Errorf("wrong image request: %s", r.URL)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png"))
	})
	data, err := NewChatClient(conn, "s").ReadImage(t.Context(), ImageMetadata{Bytes: 3, Reference: "/sessions/s/history/42/image-0?v=" + testImageVersion})
	if err != nil || string(data) != "png" {
		t.Fatalf("read versioned image: %q %v", data, err)
	}
}

// Images may be larger than the 1 MiB every other answer is held to.
func TestToolImagesReadPastTheJSONLimit(t *testing.T) {
	want := bytes.Repeat([]byte{'x'}, 2*responseBytes)
	conn := controlledConnection(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(want)
	})
	data, err := NewChatClient(conn, "s").ReadImage(t.Context(), ImageMetadata{Bytes: len(want), Reference: "/sessions/s/history/42/image-0"})
	if err != nil || !bytes.Equal(data, want) {
		t.Fatalf("read %d of %d bytes: %v", len(data), len(want), err)
	}
}

func TestToolImagesRejectForeignAndMalformedReferencesBeforeRequest(t *testing.T) {
	conn := controlledConnection(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected read %s", r.URL) })
	for _, ref := range []string{"https://evil.test/x", "//evil.test/x", "/sessions/other/history/e/image-0", "/sessions/s/history/../image-0", "/sessions/s/history/e/result", "/sessions/s/history/e/image-0?x=1", "/sessions/s/history/e/image-0?v=abc", "/sessions/s/history/e/image-0?v=" + testImageVersion + "&x=1", "/sessions/s/history/e/image-0?v=" + testImageVersion + "&v=" + testImageVersion, "/sessions/s/history/e/image-0#x", "/sessions/s/history/e%2ff/image-0", "/sessions/s/history/e/image-0/extra"} {
		if _, err := NewChatClient(conn, "s").ReadImage(t.Context(), ImageMetadata{Bytes: 3, Reference: ref}); err == nil {
			t.Errorf("accepted %s", ref)
		}
	}
	for _, size := range []int{0, -1, MaxPreviewImageBytes + 1} {
		if _, err := NewChatClient(conn, "s").ReadImage(t.Context(), ImageMetadata{Bytes: size, Reference: "/sessions/s/history/e/image-0"}); err == nil {
			t.Errorf("accepted size %d", size)
		}
	}
}

func TestToolImagesSurviveLiveAndReplayMetadata(t *testing.T) {
	meta := `{"mime_type":"image/png","width":120,"height":80,"original_bytes":3,"reference":{"url":"/sessions/s/history/42/image-0","field":"image-0","bytes":3}}`
	var entry protocol.HistoryEntry
	_ = json.Unmarshal([]byte(`{"id":"42","position":42,"kind":"tool","content":[{"kind":"image","image":`+meta+`},{"kind":"json","field":"result","value":"attached image"}],"tool":{"name":"python","tool_call_id":"call","progress_call_id":"progress"}}`), &entry)
	decoded, err := decodeHistoryEntries([]protocol.HistoryEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	// A live tool event is a notice; the entry it names carries the images.
	notice, _, err := decodeChatEvent(json.RawMessage(`{"type":"tool","sequence":1,"data":{"status":"failed","entry_id":"42","position":42,"tool_call_id":"call","progress_call_id":"progress"}}`))
	if err != nil {
		t.Fatal(err)
	}
	live, err := (&ChatClient{}).applyBatchNotices([]wireChatEvent{*notice}, 0, map[string]historyEntry{"42": decoded[0]})
	if err != nil || len(live) != 1 {
		t.Fatalf("resolve notice: %+v %v", live, err)
	}
	event := live[0]
	if event.ToolStatus != "failed" || event.EntryID != "42" || len(event.Images) != 1 || event.Images[0].Reference != "/sessions/s/history/42/image-0" {
		t.Fatalf("live metadata lost: %+v", event)
	}
	replay, err := historyEvents(decoded)
	if err != nil || len(replay) != 1 || len(replay[0].Images) != 1 || replay[0].Images[0] != event.Images[0] {
		t.Fatalf("replay metadata lost: %+v %v", replay, err)
	}
}
