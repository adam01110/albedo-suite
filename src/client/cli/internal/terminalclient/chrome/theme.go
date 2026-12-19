// Package chrome provides Albedo’s terminal palette and shared screen controls.
package chrome

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"albedo/cli/internal/terminalui/presentation"

	"albedo/cli/internal/terminalui"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Styles defines the shared terminal palette. Screens compose these
// Styles and components, so the transcript, the session screen, and the
// pickers cannot drift into their own palettes.
//
// Tokens come in three kinds:
//   - ink, a brightness ramp mixed from the terminal's own colors: prose
//     keeps the terminal foreground, then Muted, Faint and Decor step down
//   - identity: You and Agent, and Busy for albedo working in tools
//   - state: Error, Warning and Success
//
// Without reported terminal colors every token falls back to a palette slot.
type Styles struct {
	// Muted is text worth reading that steps back from prose: keys,
	// metadata, section labels.
	Muted lipgloss.Style
	// Faint is text read at a glance: tool rows, timings, hints.
	Faint lipgloss.Style
	// Decor is structure seen, not read: rules, separators, markers.
	Decor lipgloss.Style
	Bold  lipgloss.Style

	You   lipgloss.Style
	Agent lipgloss.Style
	Busy  lipgloss.Style

	Error   lipgloss.Style
	Warning lipgloss.Style
	Success lipgloss.Style

	// Prompt marks where you type.
	Prompt lipgloss.Style
	// Selected is the surface under a selected row: a tint where the
	// terminal reported its colors, reverse video where it did not.
	Selected lipgloss.Style
	// Effort tiers form a cool-to-warm scale; max is violet.
	// Cursor is the text cursor and a drag selection.
	Cursor lipgloss.Style
}

var DefaultStyles = Styles{
	Muted:    lipgloss.NewStyle().Foreground(lipgloss.Color("7")),
	Faint:    lipgloss.NewStyle().Foreground(lipgloss.Color("8")),
	Decor:    lipgloss.NewStyle().Foreground(lipgloss.Color("8")),
	Bold:     lipgloss.NewStyle().Bold(true),
	You:      lipgloss.NewStyle().Foreground(lipgloss.Color("6")),
	Agent:    lipgloss.NewStyle().Foreground(lipgloss.Color("5")),
	Busy:     lipgloss.NewStyle().Foreground(lipgloss.Color("5")).Faint(true),
	Error:    lipgloss.NewStyle().Foreground(lipgloss.Color("1")),
	Warning:  lipgloss.NewStyle().Foreground(lipgloss.Color("3")),
	Success:  lipgloss.NewStyle().Foreground(lipgloss.Color("2")),
	Prompt:   lipgloss.NewStyle().Foreground(lipgloss.Color("6")),
	Selected: lipgloss.NewStyle().Reverse(true),
	Cursor:   lipgloss.NewStyle().Reverse(true),
}

func UseInk(detected Ink) {
	detected.agents = graphPalette(detected)
	CurrentInk = detected
	fg := func(hex string) lipgloss.Style { return lipgloss.NewStyle().Foreground(lipgloss.Color(hex)) }
	if detected.success != "" {
		DefaultStyles.Success = fg(detected.success)
	}
	if detected.warning != "" {
		DefaultStyles.Warning = fg(detected.warning)
	}
	if detected.failure != "" {
		DefaultStyles.Error = fg(detected.failure)
	}
	if detected.BrandFrom != "" {
		DefaultStyles.Prompt = fg(detected.BrandFrom)
	}
	DefaultStyles.Muted = fg(detected.Code)
	DefaultStyles.Faint = fg(cmp.Or(detected.hint, detected.Secondary))
	DefaultStyles.Decor = fg(detected.Decor)
	if detected.busy != "" {
		DefaultStyles.Busy = fg(detected.busy)
	}
	DefaultStyles.Selected = lipgloss.NewStyle().Background(lipgloss.Color(detected.surface))
}

func Chip(text string, emphasized bool) string {
	style, bg := DefaultStyles.Faint, CurrentInk.codeBg
	if emphasized {
		style, bg = DefaultStyles.Prompt.Bold(true), CurrentInk.surface
	}
	if bg == "" {
		return style.Render("[" + text + "]")
	}
	return style.Background(lipgloss.Color(bg)).Render(" " + text + " ")
}

// MenuSpacing gives wide popovers room around their rows and between columns.
func MenuSpacing(width int) (inset, columnGap int) {
	if width >= 64 {
		return 2, 3
	}
	return 1, 2
}

func PopoverStyle() lipgloss.Style {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(DefaultStyles.Decor.GetForeground())
}

// NewTextInput is a text input in the theme: plain text and prompt whether
// focused or not, and a reverse-video cursor that holds still, so an idle
// input never wakes the program to blink.
func NewTextInput() textinput.Model {
	ti := textinput.New()
	s := ti.Styles()
	s.Focused.Prompt, s.Focused.Text = lipgloss.NewStyle(), lipgloss.NewStyle()
	s.Blurred = s.Focused
	s.Cursor = textinput.CursorStyle{Shape: tea.CursorBlock}
	ti.SetStyles(s)
	return ti
}

// NewField is a text input that follows a label instead of a prompt.
func NewField() textinput.Model {
	input := NewTextInput()
	input.Prompt = ""
	return input
}

const (
	AnsiReset  = "\x1b[0m"
	AnsiItalic = "\x1b[3m"
	ansiGray   = "\x1b[90m"
)

// Sgr is a foreground color as an escape sequence, or fallback when the
// ramp is unknown. Bubble Tea downsamples it to the terminal's profile.
func Sgr(hex, fallback string) string { return sgrLayer(hex, fallback, false) }

func sgrLayer(hex, fallback string, background bool) string {
	if ParseHex(hex) == nil {
		return fallback
	}
	if background {
		return ansi.NewStyle().BackgroundColor(lipgloss.Color(hex)).String()
	}
	return ansi.NewStyle().ForegroundColor(lipgloss.Color(hex)).String()
}

// DecorInk is the Decor token as a raw sequence.
func DecorInk() string { return Sgr(CurrentInk.Decor, ansiGray) }

// DiffPanel supplies the base background for diff rows.
func DiffPanel() string   { return sgrLayer(CurrentInk.surface, "\x1b[48;2;37;40;50m", true) }
func DiffAdded() string   { return sgrLayer(CurrentInk.added, "\x1b[48;2;24;53;39m", true) }
func DiffRemoved() string { return sgrLayer(CurrentInk.removed, "\x1b[48;2;59;35;40m", true) }

// KeepBackground turns full resets into foreground and attribute resets, so
// a styled span inside a tinted row keeps the row's background. Lip Gloss
// spells a full reset "ESC[m"; the raw ink spells it "ESC[0m".
func KeepBackground(s string) string {
	return strings.NewReplacer(AnsiReset, "\x1b[39;22;23m", "\x1b[m", "\x1b[39;22;23m").Replace(s)
}

// gradient is the brand ramp at t in [0, 1], or nil when the terminal did
// not report the colors it is mixed from.
func gradient(t float64) color.Color {
	from, to := ParseHex(CurrentInk.BrandFrom), ParseHex(CurrentInk.BrandTo)
	if from == nil || to == nil {
		return nil
	}
	return lipgloss.Color(from.Mix(*to, min(1, max(0, t))).Hex())
}

func ParseHex(hex string) *RGB {
	var r, g, b int
	if _, err := fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b); err != nil {
		return nil
	}
	return &RGB{float64(r) / 255, float64(g) / 255, float64(b) / 255}
}

// GradientText sweeps the brand ramp across s. Without it s takes the agent
// color.
func GradientText(s string, bold bool) string {
	if gradient(0) == nil {
		return DefaultStyles.Agent.Bold(bold).Render(s)
	}
	return ramp(rampKey{text: s, bold: bold, rule: 0}, func() string {
		runes := []rune(s)
		var b strings.Builder
		st := lipgloss.NewStyle().Bold(bold)
		for i, r := range runes {
			t := float64(i) / float64(max(1, len(runes)-1))
			b.WriteString(st.Foreground(gradient(t)).Render(string(r)))
		}
		return b.String()
	})
}

// rampKey names a rendering of the brand ramp: text swept by it, or a rule
// of rule cells fading from it.
type rampKey struct {
	text string
	bold bool
	rule int
}

// ramps keeps renderings of the brand ramp. They change only with the
// detected ink, and every frame's header asks for the same few again.
var ramps struct {
	sync.Mutex

	byKey map[rampKey]string
	ink   Ink
}

func ramp(key rampKey, render func() string) string {
	ramps.Lock()
	defer ramps.Unlock()
	if ramps.byKey == nil || ramps.ink != CurrentInk || len(ramps.byKey) > 256 {
		ramps.ink, ramps.byKey = CurrentInk, map[rampKey]string{}
	}
	s, ok := ramps.byKey[key]
	if !ok {
		s = render()
		ramps.byKey[key] = s
	}
	return s
}

// BrandInk colors a mark along the brand ramp, or in the agent color.
func BrandInk(t float64) lipgloss.Style {
	if c := gradient(t); c != nil {
		return lipgloss.NewStyle().Foreground(c)
	}
	return DefaultStyles.Agent
}

func Brand(name string) string { return GradientText(Icon.Brand+" "+name, true) }

// TitleRule heads a screen: left, a rule that fades from the brand's end
// into Decor, then right. Without room for one rule cell it is left alone.
func TitleRule(width int, left, right string) string {
	if right != "" {
		right = " " + right
	}
	n := width - ansi.StringWidth(left) - ansi.StringWidth(right) - 1
	if n < 1 {
		return left
	}
	return left + " " + ramp(rampKey{text: "", bold: false, rule: n}, func() string { return fadeRule(n) }) + right
}

// fadeRule is n rule cells fading from the brand's end into Decor.
func fadeRule(n int) string {
	var rule strings.Builder
	from, to := ParseHex(CurrentInk.BrandTo), ParseHex(CurrentInk.Decor)
	for i := range n {
		t := float64(i) / float64(n)
		if from != nil && to != nil && t < 0.35 {
			rule.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(from.Mix(*to, t/0.35).Hex())).Render("─"))
			continue
		}
		rule.WriteString(DefaultStyles.Decor.Render("─"))
	}
	return rule.String()
}

// Located is the brand at a place: "✦ albedo on ~/path".
func Located(name, place string) string {
	if place == "" {
		return Brand(name)
	}
	return Brand(name) + DefaultStyles.Faint.Render(" on ") + DefaultStyles.Muted.Render(place)
}

// Hint is a key and what it does.
type Hint struct {
	Key, Does string
	// Label overrides the printed key without changing its binding.
	Label string
	// AliasFor identifies the primary key for this binding in the F1 menu.
	AliasFor string
	// Lead keeps the hint ahead of every other one, as the composer's mode
	// label (albedo-suite).
	Lead bool
}

// KeyHints lists keys in the accent and what they do in Faint. A hint
// without a key is a plain note.
func KeyHints(hints ...Hint) string {
	parts := make([]string, len(hints))
	key := hintKeyStyle()
	for i, h := range hints {
		switch {
		case h.Key == "":
			parts[i] = DefaultStyles.Faint.Render(h.Does)
		case h.Does == "":
			parts[i] = key.Render(HintKey(h.KeyLabel()))
		default:
			parts[i] = key.Render(HintKey(h.KeyLabel())) + " " + DefaultStyles.Faint.Render(h.Does)
		}
	}
	return strings.Join(parts, DefaultStyles.Decor.Render(" · "))
}

// SectionRule heads a group in a list: " ─ label count ────".
func SectionRule(label string, count, width int) string {
	head := " " + label + " "
	tail := fmt.Sprintf("%d ", count)
	rule := strings.Repeat("─", max(0, width-2-ansi.StringWidth(head+tail)))
	return DefaultStyles.Decor.Render(" ─") + DefaultStyles.Muted.Bold(true).Render(head) + DefaultStyles.Decor.Render(tail+rule)
}

// GroupHeading heads a group of sections in a list, above their rules.
func GroupHeading(label string, width int) string {
	return DefaultStyles.Bold.Render(ansi.Truncate(" "+label, width, "…"))
}

// PromptMark precedes the focused input. UseIcons sets it (albedo-suite).
var PromptMark = "› "

const PromptMarkWidth = 2

func PromptLead() string { return DefaultStyles.Prompt.Render(PromptMark) }

// SelectBar marks the selected row.
func SelectBar() string { return DefaultStyles.Agent.Render(Icon.Selection) }

// SelectedLine lays the selection surface under a styled line, reopening it
// after every reset inside the line, and fills it out to width.
func SelectedLine(line string, width int) string {
	marked := DefaultStyles.Selected.Render("\x00")
	open := marked[:strings.IndexByte(marked, 0)]
	if pad := width - ansi.StringWidth(line); pad > 0 {
		line += strings.Repeat(" ", pad)
	}
	return open + strings.NewReplacer(AnsiReset, AnsiReset+open, "\x1b[m", "\x1b[m"+open).Replace(line) + AnsiReset
}

// HomePath shortens a path under your home directory to start with ~.
func HomePath(p string) string {
	home, _ := os.UserHomeDir()
	return UnderHome(p, home)
}

// PathFolds shortens a path by folding its middle into "…" one more segment
// at a time, keeping its root and its name: ~/a/b/c, ~/…/b/c, ~/…/c.
func PathFolds(p string) []string {
	sep := string(filepath.Separator)
	parts := strings.Split(p, sep)
	folds := []string{p}
	for keep := len(parts) - 2; keep >= 1; keep-- {
		folds = append(folds, strings.Join(append([]string{parts[0], "…"}, parts[len(parts)-keep:]...), sep))
	}
	return folds
}

// UnderHome shortens p under home to start with ~.
func UnderHome(p, home string) string {
	rest, ok := strings.CutPrefix(p, home)
	if home == "" || !ok || rest != "" && rest[0] != filepath.Separator {
		return p
	}
	return "~" + rest
}

// ScpRelative is a remote path after its host's colon as scp reads it:
// one under ~ relative to the home, which itself stays ~.
func ScpRelative(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return rest
	}
	return p
}

// languageHues are our own colors for common languages, by linguist name.
// Each starts from linguist's hue, softened to a pastel and nudged so
// languages that often share a repository stay apart.
var languageHues = map[string]string{
	"Go":         "#6fd1c4",
	"Nix":        "#b9a6f5",
	"TypeScript": "#80aaf9",
	"Gleam":      "#f28fb8",
	"Erlang":     "#ef7a85",
	"Python":     "#f0c674",
	"Markdown":   "#b6e37a",
	"Rust":       "#f5a97f",
	"JavaScript": "#e9e48a",
	"Shell":      "#8fdc9a",
	"C":          "#a3b4c8",
	"Elixir":     "#d4a0d8",
	"Java":       "#dcb68a",
}

// languageLc is the contrast a language's color keeps with the background:
// file names are read, so about what content text gets.
const languageLc = 60

// LanguageStyle colors a language: our hue for it, else linguist's, adapted
// to the terminal. A language with neither steps back like other metadata.
func LanguageStyle(name, linguist string) lipgloss.Style {
	if CurrentInk.Base16() {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(base16Nearest(cmp.Or(languageHues[name], linguist))))
	}
	c := ParseHex(cmp.Or(languageHues[name], linguist))
	if c == nil {
		return DefaultStyles.Muted
	}
	if bg := ParseHex(CurrentInk.bg); bg != nil {
		*c = legible(*c, *bg, languageLc)
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(c.Hex()))
}

// identityHues tell things apart that have no meaning of their own to show:
// agents in the orchestrator view, hosts beside their paths.
var identityHues = [...]string{"#e08cf5", "#6fd1c4", "#b6e37a", "#b9a6f5", "#80aaf9", "#f5a97f"}

// HostStyle colors a host label the same way every time, legible on the
// terminal's background like a language's color.
func HostStyle(host string) lipgloss.Style {
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	if CurrentInk.Base16() {
		hues := base16Hues(CurrentInk.base16)
		return lipgloss.NewStyle().Foreground(lipgloss.Color(hues[h.Sum32()%uint32(len(hues))]))
	}
	c := ParseHex(identityHues[h.Sum32()%uint32(len(identityHues))])
	if bg := ParseHex(CurrentInk.bg); bg != nil {
		*c = legible(*c, *bg, languageLc)
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(c.Hex()))
}

// agentPalette colors the orchestrator view. Each agent keeps one identity
// hue wherever it appears; structure and quiet text follow the terminal's
// own ink like every other screen.
type agentPalette struct {
	Hues                        []RGB
	You, Mail, Faint, Decor, Hi RGB
}

var fallbackAgentColors = graphPalette(Ink{})

func AgentColors() *agentPalette {
	if CurrentInk.agents != nil {
		return CurrentInk.agents
	}
	return fallbackAgentColors
}

func graphPalette(colors Ink) *agentPalette {
	hex := func(val, fallback string) RGB {
		if c := ParseHex(val); c != nil {
			return *c
		}
		return *ParseHex(fallback)
	}
	bg := ParseHex(colors.bg)
	readable := func(value string) RGB {
		c := *ParseHex(value)
		if bg != nil {
			return legible(c, *bg, languageLc)
		}
		return c
	}
	hues := make([]RGB, len(identityHues))
	for i, hue := range identityHues {
		hues[i] = readable(hue)
	}
	return &agentPalette{
		Hues:  hues,
		You:   readable("#7fd8e6"),
		Mail:  readable("#f0c674"),
		Faint: hex(colors.Secondary, "#6a6378"),
		Decor: hex(colors.Decor, "#3a3448"),
		Hi:    readable("#ffffff"),
	}
}

// PageChrome draws the common title, section rules, and pane divider.
func PageChrome() terminalui.Chrome {
	return terminalui.Chrome{Title: TitleRule, Rule: DefaultStyles.Decor, Divider: PaneDivider()}
}

// PaneDivider separates the list and detail columns.
func PaneDivider() string { return DefaultStyles.Decor.Render(" │ ") }

// HalfPane gives previews half the terminal, excluding the divider.
func HalfPane(width int) int { return width - width/2 - ansi.StringWidth(PaneDivider()) }

// FaceInterval is the duration of one animation frame.
const FaceInterval = 500 * time.Millisecond

var connectionFrames = [][]string{
	{"(・ω・)ﾉ", "(・ω・)ﾉ ･", "(・ω・)ﾉ ･･", "(・ω・)ﾉ ･･･"},
	{"( ˘ω˘ )～", "( ˘ω˘ )～～", "( ˘ω˘ )～～～"},
	{"(っ•ᴗ•)っ", "(っ•ᴗ•)っ ･", "(っ•ᴗ•)っ ･ﾟ", "(っ•ᴗ•)っ ･ﾟ✧"},
}

// ConnectionFrame picks a stable connecting animation and returns one frame.
func ConnectionFrame(seed uint64, tick int) string {
	choice := presentation.HashString(seed, "connecting") % uint64(len(connectionFrames))
	frames := connectionFrames[choice]
	return frames[tick%len(frames)]
}

// ReachingText is what waiting on a host reads as, by its label: connecting,
// or copying albedo's kernel over (step staging), which the first visit to a
// host, and the first after albedo's python changed, waits for.
func ReachingText(label, step string) string {
	if step == "staging" {
		return "copying the kernel to " + label + "…"
	}
	return "connecting to " + label + "…"
}

// ConnectingFace is the animation for reaching a host, by its label, at
// tick: the same one for a host wherever it shows.
func ConnectingFace(host string, tick int) string {
	return ConnectionFrame(presentation.HashString(presentation.HashSeed, host), tick)
}

// AskField re-arms input for the next question, masking a secret, and reports
// the blink command that shows its cursor.
func AskField(input *textinput.Model, value string, secret bool) tea.Cmd {
	input.Reset()
	input.EchoMode = FieldEchoMode(secret)
	input.SetValue(value)
	input.Focus()
	return textinput.Blink
}

func FieldEchoMode(secret bool) textinput.EchoMode {
	if secret {
		return textinput.EchoPassword
	}
	return textinput.EchoNormal
}
