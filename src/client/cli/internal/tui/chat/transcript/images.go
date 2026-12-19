package transcript

import (
	"fmt"

	"albedo/cli/internal/terminalclient/chrome"

	"github.com/charmbracelet/x/ansi"
)

// Thumb is one terminal image placement drawn with Unicode placeholders.
type Thumb interface {
	ID() int
	// Rows draws the placement clipped to width columns.
	Rows(width int) []string
}

// ImagePreview is a history image's preview (albedo-suite): Small inline,
// Large while its entry is expanded, both nil until loaded.
type ImagePreview struct {
	Small, Large Thumb
	// Width is the text width the preview was sized for.
	Width   int
	Pending bool
	Failed  bool
}

// OpenKeys is the expanded-key set; it is copied on change, never mutated.
func (r Renderer) OpenKeys() map[string]bool { return r.open }

// renderToolImages labels a tool or user entry's images and draws their
// previews. The fold row is the same action as pastes' and comes last, so
// paste anchoring also applies to images; it is drawn only when the terminal
// shows images.
func (r Renderer) renderToolImages(entry Entry, width int) []string {
	if len(entry.Images) == 0 {
		return nil
	}
	var rows []string
	key := EntryKey(entry)
	expanded := r.open[key]
	for i, attachment := range entry.Images {
		preview, cached := r.ToolImages[attachment.Reference]
		thumb := preview.Small
		if expanded {
			thumb = preview.Large
		}
		label := fmt.Sprintf("image #%d · %d×%d", i+1, attachment.Width, attachment.Height)
		switch {
		case thumb != nil:
			label += " · " + string(attachment.MimeType)
		case preview.Failed:
			label += " · preview unavailable"
		case cached && preview.Pending:
			label += " · loading preview"
		default:
			label += " · " + string(attachment.MimeType)
		}
		rows = append(rows, MarkChrome+chrome.DefaultStyles.Faint.Render(ansi.Truncate(label, width, "…")))
		if thumb != nil {
			for _, row := range thumb.Rows(max(1, width)) {
				rows = append(rows, MarkChrome+row)
			}
		}
	}
	if r.ToolImages == nil {
		return rows
	}
	label := toggleClosed + "enlarge images · click to expand"
	if expanded {
		label = toggleOpen + "show less"
	}
	return append(rows, r.foldRow(key, ansi.Truncate(label, width, "…")))
}
