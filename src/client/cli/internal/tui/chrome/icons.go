package chrome

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Icons are the marks screens draw beside rows, calls, hosts and agents
// (albedo-suite). Each is one terminal cell wide, because the layouts
// around them count it as one. Box drawing, bars and ellipses are
// structure, not icons, and stay fixed.
type Icons struct {
	Brand     string `json:"brand"`
	Prompt    string `json:"prompt"`
	Selection string `json:"selection"`

	NewSession string `json:"newSession"`
	Settings   string `json:"settings"`
	Archive    string `json:"archive"`
	Accounts   string `json:"accounts"`

	Item         string `json:"item"`
	ItemSelected string `json:"itemSelected"`
	ItemActive   string `json:"itemActive"`
	ItemEditing  string `json:"itemEditing"`
	ItemPinned   string `json:"itemPinned"`
	ItemMoved    string `json:"itemMoved"`

	CallSucceeded string `json:"callSucceeded"`
	CallFailed    string `json:"callFailed"`
	CallPending   string `json:"callPending"`

	HostConnected  string `json:"hostConnected"`
	HostConnecting string `json:"hostConnecting"`
	HostLost       string `json:"hostLost"`
	Bookmark       string `json:"bookmark"`
	Branch         string `json:"branch"`

	AgentYou     string `json:"agentYou"`
	AgentRunning string `json:"agentRunning"`
	AgentPulse   string `json:"agentPulse"`
	AgentDone    string `json:"agentDone"`
	AgentIdle    string `json:"agentIdle"`
	AgentPeer    string `json:"agentPeer"`

	KeyUp    string `json:"keyUp"`
	KeyDown  string `json:"keyDown"`
	KeyLeft  string `json:"keyLeft"`
	KeyRight string `json:"keyRight"`
}

// DefaultIcons are upstream's marks.
var DefaultIcons = Icons{
	Brand: "✦", Prompt: "›", Selection: "▌",
	NewSession: "✦", Settings: "◇", Archive: "▤", Accounts: "◇",
	Item: "·", ItemSelected: "◆", ItemActive: "●", ItemEditing: "✎", ItemPinned: "★", ItemMoved: "↗",
	CallSucceeded: "✓", CallFailed: "✗", CallPending: "·",
	HostConnected: "●", HostConnecting: "◌", HostLost: "○", Bookmark: "⚑", Branch: "⎇",
	AgentYou: "◆", AgentRunning: "●", AgentPulse: "◉", AgentDone: "✓", AgentIdle: "○", AgentPeer: "◇",
	KeyUp: "↑", KeyDown: "↓", KeyLeft: "←", KeyRight: "→",
}

// Icon is the set in use.
var Icon = DefaultIcons

// UseIcons draws every screen with icons.
func UseIcons(icons Icons) {
	Icon = icons
	PromptMark = icons.Prompt + " "
	arrowKeys = strings.NewReplacer("↑", icons.KeyUp, "↓", icons.KeyDown, "←", icons.KeyLeft, "→", icons.KeyRight)
}

// arrowKeys respells the arrows screens name keys with, such as "shift+↑↓".
// Screens keep matching hints by upstream's spelling; only the drawn key
// changes.
var arrowKeys = strings.NewReplacer()

// HintKey is a hint's key as drawn.
func HintKey(key string) string { return arrowKeys.Replace(key) }

// overrideFile is the file the environment variable names, else name in the
// config directory's albedo folder, or empty without a config directory.
// explicit reports that the environment chose it, so it must exist.
func overrideFile(env, name string) (path string, explicit bool) {
	if path = os.Getenv(env); path != "" {
		return path, true
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "albedo", name), false
	}
	return "", false
}

// loadIcons reads $ALBEDO_ICONS_FILE, else the config directory's
// albedo/icons.json when it exists, over the defaults.
func loadIcons() error {
	path, explicit := overrideFile("ALBEDO_ICONS_FILE", "icons.json")
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: operator-chosen icons file
	if !explicit && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Albedo icons %s: %w", path, err)
	}
	icons, err := parseIcons(data)
	if err != nil {
		return fmt.Errorf("parse Albedo icons %s: %w", path, err)
	}
	UseIcons(icons)
	return nil
}

// parseIcons overrides the defaults with a JSON object of named icons.
// Unknown names are refused so a misspelt one does not pass silently.
func parseIcons(data []byte) (Icons, error) {
	icons := DefaultIcons
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&icons); err != nil {
		return icons, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return icons, errors.New("expected one JSON object")
	}
	v, t := reflect.ValueOf(icons), reflect.TypeOf(icons)
	for i := range t.NumField() {
		value := v.Field(i).String()
		if ansi.Strip(value) != value || ansi.StringWidth(value) != 1 {
			return icons, fmt.Errorf("%s must be one terminal cell wide, got %q", t.Field(i).Tag.Get("json"), value)
		}
	}
	return icons, nil
}
