package transcript

import "testing"

// The revision counter is what invalidates the tool-image selection cache.
func TestToolImagesHistoryRevision(t *testing.T) {
	h := NewBoundedHistory(1, 1024*1024)
	changed := func(name string, mutate func()) {
		t.Helper()
		before := h.revision
		mutate()
		if h.revision <= before {
			t.Fatalf("%s did not advance revision", name)
		}
	}
	changed("append", func() { h.Append(Entry{ID: "a"}) })
	changed("replace", func() { h.Replace(Entry{ID: "a", Text: "new"}) })
	changed("prepend", func() { h.Prepend([]Entry{{ID: "b"}}) })
	changed("trim", h.Trim)
	changed("clear", h.Clear)
	changed("append live", func() { h.Append(Entry{MessageID: "live"}) })
	changed("retire live", func() { h.RetireLive(nil, true) })
	before := h.revision
	h.Replace(Entry{ID: "missing"})
	h.Prepend(nil)
	h.Trim()
	h.RetireLive(nil, true)
	if h.revision != before {
		t.Fatal("no-op invalidated selection")
	}
}
