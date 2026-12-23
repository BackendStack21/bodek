package tui

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
)

// ── design tokens ──────────────────────────────────────────────────────────
//
// bodek speaks EMBER — the same design language as odek's WebUI — mapped to
// the terminal: electric amber over blue-charcoal, hairline structure, and
// semantic color reserved for meaning (risk, failure, budget pressure).
// "steel" is EMBER's cool blue-grey (the --line hue family) and plays the
// machine voice: tool names, keys, metrics.

// palette is one named theme's color set. Themes differ only in these values;
// every style is derived mechanically, so adding a theme is a struct literal.
type palette struct {
	accent   lipgloss.Color // primary brand — amber
	accentHi lipgloss.Color // gradient top / highlights
	accentLo lipgloss.Color // gradient bottom / user-turn warmth
	steel    lipgloss.Color // machine elements (tool names, keys, metrics)

	green  lipgloss.Color
	yellow lipgloss.Color
	red    lipgloss.Color

	text     lipgloss.Color // answers, values — the only full-brightness body
	muted    lipgloss.Color // labels, secondary text
	faint    lipgloss.Color // chrome only — too dim for body text
	bodyText lipgloss.Color // machinery output (tool results, reasoning)
	hairline lipgloss.Color // rules, borders, tree glyphs

	// surface tints the answer card — EMBER's layered-surface language
	// (bg-2 "cards, bubbles, inputs"). Empty = no surface (high-contrast
	// stays pure text-on-terminal). Backgrounds are copy-safe: selections
	// carry the text, never the SGR fill.
	surface lipgloss.Color
	canvas  lipgloss.Color // optional full-screen background; light mode must not inherit a dark terminal

	grad [2][3]int // banner gradient endpoints (hi → lo)
}

var (
	// emberDark is the default: EMBER's dark tokens on a transparent
	// terminal background.
	emberDark = palette{
		accent:   "#FFB224",
		accentHi: "#FFC95E",
		accentLo: "#FF8A3D",
		steel:    "#98AAC8",
		green:    "#34D399",
		// Lemon, not amber: warnings must not read as brand accent.
		yellow:   "#FDE047",
		red:      "#F87171",
		text:     "#E7E9EE",
		muted:    "#A8B0C0",
		faint:    "#7F899C",
		bodyText: "#A2ACBE",
		hairline: "#2E3242",
		// bg-1, not the WebUI's bg-2 card token: the TUI's "page base" is
		// the terminal's own background — often neutral gray — where bg-2
		// reads loudly blue. One step down keeps the card a quiet recessed
		// panel on any dark terminal.
		surface: "#0B0D12",
		grad:    [2][3]int{{0xFF, 0xC9, 0x5E}, {0xFF, 0x8A, 0x3D}},
	}

	// emberLight mirrors the WebUI light theme (parchment base, deeper amber
	// for contrast on light terminals).
	emberLight = palette{
		canvas:   "#FAF8F2",
		accent:   "#8F5E00",
		accentHi: "#7A5000",
		accentLo: "#8F5E00",
		steel:    "#536B8B",
		green:    "#08754F",
		yellow:   "#B54708", // burnt orange — distinct from the olive-amber accent
		red:      "#C22B2B",
		text:     "#22252C",
		muted:    "#5A5F6D",
		faint:    "#6D6A61",
		bodyText: "#4A4E59",
		hairline: "#CFC9BD",
		surface:  "#EFECE5",
		grad:     [2][3]int{{0x7A, 0x50, 0x00}, {0x8F, 0x5E, 0x00}},
	}

	// emberHighContrast is pure neutrals plus amber, for low-vision and
	// washed-out displays.
	emberHighContrast = palette{
		accent:   "#FFD24A",
		accentHi: "#FFE08A",
		accentLo: "#FFB224",
		steel:    "#B8C4E0",
		green:    "#4ADE80",
		yellow:   "#FF9F43", // orange — the accent already owns yellow here
		red:      "#FF6B6B",
		text:     "#FFFFFF",
		muted:    "#C0C0C0",
		faint:    "#909090",
		bodyText: "#C8C8C8",
		hairline: "#707070",
		grad:     [2][3]int{{0xFF, 0xE0, 0x8A}, {0xFF, 0xB2, 0x24}},
	}

	// obsidian is a true-black theme for OLED panels and dark rooms: it
	// paints its own #000 canvas (any terminal background becomes pure
	// black), graphite cards, neutral zinc greys, and one champagne accent.
	obsidian = palette{
		canvas:   "#000000",
		accent:   "#E2C08D",
		accentHi: "#F3DDB3",
		accentLo: "#C9A06A",
		steel:    "#9BA3B4",
		green:    "#4ADE80",
		// Lemon, not gold: warnings must not read as the champagne accent.
		yellow:   "#FDE047",
		red:      "#F87171",
		text:     "#F4F4F5",
		muted:    "#A1A1AA",
		faint:    "#7E7E88", // WCAG AA >= 4.8:1 on #0E0E11 and >= 5.2:1 on #000000
		bodyText: "#B4B4BD",
		hairline: "#232328",
		surface:  "#0E0E11",
		grad:     [2][3]int{{0xF3, 0xDD, 0xB3}, {0xC9, 0xA0, 0x6A}},
	}

	// classic is the pre-EMBER Charm-inspired palette, kept for muscle memory
	// (BODEK_THEME=classic).
	classic = palette{
		accent:   "#A78BFA",
		accentHi: "#A78BFA",
		accentLo: "#F472B6",
		steel:    "#67E8F9",
		green:    "#34D399",
		yellow:   "#FBBF24",
		red:      "#F87171",
		text:     "#E5E7EB",
		muted:    "#9CA3AF",
		faint:    "#828B9C", // WCAG AA >= 4.6:1 on dark surfaces
		bodyText: "#8B93A3",
		hairline: "#3B3B4F",
		surface:  "#16161E",
		grad:     [2][3]int{{0xA7, 0x8B, 0xFA}, {0xF4, 0x72, 0xB6}},
	}
)

// motionEnabled gates every animation (spinner, gauge flash). NO_MOTION=1
// freezes the UI to static glyphs — a calm-terminal guarantee, not a
// reduced-functionality mode.
var motionEnabled = os.Getenv("NO_MOTION") != "1"

// themeOverride, when non-empty, replaces the BODEK_THEME env as the active
// palette: set at startup from --theme / the settings file and at runtime
// by /theme. Package-level on purpose — like motionEnabled, a bodek process
// renders exactly one transcript, and glamour's answer styling resolves the
// active palette through themeName().
var themeOverride string

// themeName resolves the configured palette: the runtime/startup override
// first, then BODEK_THEME, then the default.
func themeName() string {
	if themeOverride != "" {
		return themeOverride
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BODEK_THEME"))) {
	case "classic":
		return "classic"
	case "ember-light", "light":
		return "ember-light"
	case "high-contrast", "contrast":
		return "high-contrast"
	case "obsidian", "black":
		return "obsidian"
	default:
		return "ember-dark"
	}
}

// canonicalTheme maps a user-supplied theme name (including the aliases
// BODEK_THEME accepts) to its canonical palette name; ok is false for
// unknown names, so /theme can reject them instead of silently defaulting.
func canonicalTheme(name string) (canonical string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ember-dark", "dark", "default":
		return "ember-dark", true
	case "classic":
		return "classic", true
	case "ember-light", "light":
		return "ember-light", true
	case "high-contrast", "contrast":
		return "high-contrast", true
	case "obsidian", "black":
		return "obsidian", true
	default:
		return "", false
	}
}

func paletteByName(name string) palette {
	switch name {
	case "classic":
		return classic
	case "ember-light":
		return emberLight
	case "high-contrast":
		return emberHighContrast
	case "obsidian":
		return obsidian
	default:
		return emberDark
	}
}

// answerGlamourStyle brands the markdown renderer for answer bodies.
// Glamour's stock "dark" preset paints every paragraph ANSI-252 gray —
// fine on a bare terminal, but it reads dimmed on the answer card's
// surface. The document text instead takes the palette's full-brightness
// body color; the light theme builds on glamour's light preset so code
// blocks and highlights stay tuned for a light background. The document's
// block prefix/suffix newlines are stripped: vertical framing belongs to
// the card's symmetric padding alone.
func strPtr(s string) *string { return &s }

// answerGlamourStyle brands the markdown renderer for answer bodies so
// headings, links, inline code, and rules harmonize with the active EMBER
// palette instead of Glamour's stock ANSI-63 blue H1 pill and clash-cyan.
func answerGlamourStyle() ansi.StyleConfig {
	name := themeName()
	cfg := styles.DarkStyleConfig
	if name == "ember-light" {
		cfg = styles.LightStyleConfig
	}
	p := paletteByName(name)
	cfg.Document.Color = strPtr(string(p.text))
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""
	cfg.H1.BackgroundColor = nil
	cfg.H1.Color = strPtr(string(p.accentHi))
	cfg.H2.Color = strPtr(string(p.accent))
	cfg.H3.Color = strPtr(string(p.text))
	cfg.Link.Color = strPtr(string(p.steel))
	cfg.LinkText.Color = strPtr(string(p.steel))
	cfg.Code.Color = strPtr(string(p.steel))
	cfg.Code.BackgroundColor = nil
	cfg.HorizontalRule.Color = strPtr(string(p.hairline))
	return cfg
}

// surfaceSGR extracts the background escape a style actually paints, by
// rendering a probe cell and reading it back. Deriving the sequence from
// the style itself (instead of formatting the hex) keeps it consistent
// with lipgloss's active color profile; "" when the style paints none.
func surfaceSGR(st lipgloss.Style) string {
	out := st.Render(" ")
	i := strings.Index(out, "\x1b[48")
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(out[i:], 'm')
	if j < 0 {
		return ""
	}
	return out[i : i+j+1]
}

// weaveSurface re-asserts the card background after every embedded SGR
// reset in glamour output. Glamour resets styling after each span and
// paints its margin fillers with parent styles, so span gaps and margin
// spaces otherwise fall back to the terminal's own background — the card
// breaks up into padding-only blue with the text sitting on bare
// terminal. Re-asserting after each reset keeps the surface continuous
// under every span, whatever block produced it.
func weaveSurface(s, bgSeq string) string {
	if bgSeq == "" {
		return s
	}
	return strings.ReplaceAll(s, "\x1b[0m", "\x1b[0m"+bgSeq)
}

// Layout — fixed heights for the chrome around the scrollable transcript.
const (
	headerHeight = 2 // cockpit bar + hairline rule
	inputHeight  = 3 // composer at rest: 1 row + top/bottom border (grows with content)
	footerHeight = 1 // status bar
)

// theme holds every reusable style. Built once and shared by the model.
type theme struct {
	canvasColor      lipgloss.Color
	canvas           lipgloss.Style
	inputText        lipgloss.Style
	inputPlaceholder lipgloss.Style
	logo             lipgloss.Style
	headerMeta       lipgloss.Style
	headerKey        lipgloss.Style
	rule             lipgloss.Style

	userLabel  lipgloss.Style
	userBar    lipgloss.Style
	answerCard lipgloss.Style
	asstLabel  lipgloss.Style
	asstWork   lipgloss.Style
	sysBar     lipgloss.Style

	stepName lipgloss.Style
	stepArg  lipgloss.Style
	stepRun  lipgloss.Style
	stepDone lipgloss.Style
	stepErr  lipgloss.Style
	stepRes  lipgloss.Style
	stepTree lipgloss.Style

	spinner lipgloss.Style

	taCursorLine lipgloss.Style
	inputBox     lipgloss.Style

	noticeStyle lipgloss.Style
	thinkStyle  lipgloss.Style

	apprBox    lipgloss.Style
	apprBoxHi  lipgloss.Style // high-risk approvals escalate the border to red
	apprHead   lipgloss.Style
	apprBody   lipgloss.Style
	apprKey    lipgloss.Style
	apprCode   lipgloss.Style
	apprUrgent lipgloss.Style

	statusReady lipgloss.Style
	statusBusy  lipgloss.Style

	// header/status badges (sandbox state, connectivity)
	badgeOK     lipgloss.Style
	badgeWarn   lipgloss.Style
	badgeDanger lipgloss.Style

	toolIcon lipgloss.Style
	scroll   lipgloss.Style

	// per-turn stat line + session dashboard + context gauge
	statLine  lipgloss.Style
	statSep   lipgloss.Style
	statTime  lipgloss.Style
	statCtx   lipgloss.Style
	statTool  lipgloss.Style
	statThink lipgloss.Style
	statGlyph lipgloss.Style

	gaugeOK   lipgloss.Style
	gaugeWarn lipgloss.Style
	gaugeHot  lipgloss.Style

	statsLabel lipgloss.Style
	statsValue lipgloss.Style
	statsDim   lipgloss.Style

	opChip       lipgloss.Style
	untrustedTag lipgloss.Style

	footer       lipgloss.Style
	footerKey    lipgloss.Style
	footerSep    lipgloss.Style
	footerDanger lipgloss.Style

	tipKey  lipgloss.Style
	tipText lipgloss.Style

	acBox    lipgloss.Style
	acTitle  lipgloss.Style
	acItem   lipgloss.Style
	acSel    lipgloss.Style
	acDim    lipgloss.Style
	acDetail lipgloss.Style
	acIcon   lipgloss.Style

	// typed renderer tints (+/- diff lines)
	diffAdd lipgloss.Style
	diffDel lipgloss.Style

	grad [2][3]int // banner gradient endpoints for this theme
}

// newTheme builds the configured theme.
func newTheme() theme {
	return themeFrom(paletteByName(themeName()))
}

// themeFrom derives every style from one palette — the single mapping from
// EMBER tokens to component styles.
func themeFrom(p palette) theme {
	return theme{
		grad:             p.grad,
		canvasColor:      p.canvas,
		canvas:           chooseCanvasStyle(p.canvas, p.text),
		inputText:        lipgloss.NewStyle().Foreground(p.text),
		inputPlaceholder: lipgloss.NewStyle().Foreground(p.muted),

		logo:       lipgloss.NewStyle().Bold(true).Foreground(p.accent),
		headerMeta: lipgloss.NewStyle().Foreground(p.muted),
		headerKey:  lipgloss.NewStyle().Foreground(p.steel),
		rule:       lipgloss.NewStyle().Foreground(p.hairline),

		// The user speaks in amber-warm; odek answers in neutral bright —
		// the accent belongs to the human, the answer owns the brightness.
		// No left-border bars anywhere in the transcript: text copied out of
		// the terminal must be paste-clean. Turn structure reads through the
		// head row, indentation, and the brightness hierarchy — the answer
		// is the only full-brightness block, work items sit dimmer.
		userLabel: lipgloss.NewStyle().Foreground(p.accentLo).Bold(true),
		userBar:   lipgloss.NewStyle().Foreground(p.text),
		// The assistant's FINAL RESPONSE renders as one raised card — the
		// deliverable of the turn, visually separated from the reasoning and
		// tool work above it. Backgrounds never enter selections, so copied
		// answers stay paste-clean. An empty surface (high-contrast) stays
		// unset rather than Color("") — nil is the no-surface signal.
		answerCard: surfaceStyle(p.surface),
		asstLabel:  lipgloss.NewStyle().Foreground(p.muted).Bold(true),
		asstWork:   lipgloss.NewStyle().PaddingLeft(2),
		sysBar:     lipgloss.NewStyle().Foreground(p.red).PaddingLeft(1),

		stepName: lipgloss.NewStyle().Foreground(p.steel),
		stepArg:  lipgloss.NewStyle().Foreground(p.muted),
		stepRun:  lipgloss.NewStyle().Foreground(p.yellow),
		stepDone: lipgloss.NewStyle().Foreground(p.green),
		stepErr:  lipgloss.NewStyle().Foreground(p.red).Bold(true),
		stepRes:  lipgloss.NewStyle().Foreground(p.bodyText),
		stepTree: lipgloss.NewStyle().Foreground(p.hairline),

		spinner: lipgloss.NewStyle().Foreground(p.accent),

		taCursorLine: lipgloss.NewStyle(),
		inputBox:     lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.hairline).Padding(0, 1),

		noticeStyle: lipgloss.NewStyle().Foreground(p.bodyText).Italic(true),
		thinkStyle:  lipgloss.NewStyle().Foreground(p.bodyText).Italic(true),

		apprBox:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.yellow).Padding(0, 1),
		apprBoxHi:  lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.red).Padding(0, 1),
		apprHead:   lipgloss.NewStyle().Foreground(p.yellow).Bold(true),
		apprBody:   lipgloss.NewStyle().Foreground(p.text),
		apprKey:    lipgloss.NewStyle().Foreground(p.green).Bold(true),
		apprCode:   codeValueStyle(p.surface, p.text),
		apprUrgent: lipgloss.NewStyle().Foreground(p.red).Bold(true),

		statusReady: lipgloss.NewStyle().Foreground(p.green),
		statusBusy:  lipgloss.NewStyle().Foreground(p.yellow),

		badgeOK:     lipgloss.NewStyle().Foreground(p.green),
		badgeWarn:   lipgloss.NewStyle().Foreground(p.yellow),
		badgeDanger: lipgloss.NewStyle().Foreground(p.red),

		toolIcon: lipgloss.NewStyle().Foreground(p.steel),
		scroll:   lipgloss.NewStyle().Foreground(p.faint),

		// Per-turn stat line: glyphs carry the hue, numbers recede in faint so
		// the row sits quietly beneath the prose.
		statLine:  lipgloss.NewStyle().Foreground(p.faint),
		statSep:   lipgloss.NewStyle().Foreground(p.hairline),
		statTime:  lipgloss.NewStyle().Foreground(p.accent),
		statCtx:   lipgloss.NewStyle().Foreground(p.steel),
		statTool:  lipgloss.NewStyle().Foreground(p.steel),
		statThink: lipgloss.NewStyle().Foreground(p.accent),
		statGlyph: lipgloss.NewStyle().Foreground(p.faint),

		gaugeOK:   lipgloss.NewStyle().Foreground(p.green),
		gaugeWarn: lipgloss.NewStyle().Foreground(p.yellow),
		gaugeHot:  lipgloss.NewStyle().Foreground(p.red),

		statsLabel: lipgloss.NewStyle().Foreground(p.muted),
		statsValue: lipgloss.NewStyle().Foreground(p.text),
		statsDim:   lipgloss.NewStyle().Foreground(p.muted).Italic(true),

		opChip:       lipgloss.NewStyle().Foreground(p.steel),
		untrustedTag: lipgloss.NewStyle().Foreground(p.yellow),

		footer:       lipgloss.NewStyle().Foreground(p.faint),
		footerKey:    lipgloss.NewStyle().Foreground(p.muted).Bold(true),
		footerSep:    lipgloss.NewStyle().Foreground(p.hairline),
		footerDanger: lipgloss.NewStyle().Foreground(p.red),

		tipKey:  lipgloss.NewStyle().Foreground(p.steel).Bold(true),
		tipText: lipgloss.NewStyle().Foreground(p.muted),

		acBox:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.accent).Padding(0, 1),
		acTitle:  lipgloss.NewStyle().Foreground(p.accent).Bold(true),
		acItem:   lipgloss.NewStyle().Foreground(p.text),
		acSel:    lipgloss.NewStyle().Foreground(p.accentHi).Bold(true),
		acDim:    lipgloss.NewStyle().Foreground(p.faint).Italic(true),
		acDetail: lipgloss.NewStyle().Foreground(p.muted),
		acIcon:   lipgloss.NewStyle().Foreground(p.steel),

		diffAdd: lipgloss.NewStyle().Foreground(p.green),
		diffDel: lipgloss.NewStyle().Foreground(p.red),
	}
}

// codeValueStyle paints an approval's command or resource value as code: the
// input text color on the card surface, so it reads as typed input rather
// than prose. An empty surface (high-contrast) leaves the background unset.
func codeValueStyle(bg, fg lipgloss.Color) lipgloss.Style {
	st := lipgloss.NewStyle().Foreground(fg)
	if bg != "" {
		st = st.Background(bg)
	}
	return st
}

// surfaceStyle builds the answer card style; empty means no surface. The
// padding is symmetric — one line above and below, one column each side —
// because glamour's document newlines are stripped in answerGlamourStyle;
// the frame belongs to the card alone.
func surfaceStyle(c lipgloss.Color) lipgloss.Style {
	st := lipgloss.NewStyle().Padding(1, 1)
	if c != "" {
		st = st.Background(c)
	}
	return st
}

// chooseCanvasStyle paints a full-screen background only when the palette
// explicitly provides one. Without a canvas color this intentionally returns
// a raw style so light-only backgrounds never leak into dark themes.
func chooseCanvasStyle(canvasColor, textColor lipgloss.Color) lipgloss.Style {
	st := lipgloss.NewStyle().Padding(1, 1)
	if canvasColor != "" {
		st = st.Background(canvasColor)
	}
	return st.Foreground(textColor)
}

// gradient colors a string left-to-right by interpolating between two RGB
// endpoints — used for the banner. Whitespace is passed through untouched.
func gradient(s string, from, to [3]int) string {
	runes := []rune(s)
	n := len(runes)
	var b strings.Builder
	for i, r := range runes {
		if r == ' ' {
			b.WriteRune(r)
			continue
		}
		t := 0.0
		if n > 1 {
			t = float64(i) / float64(n-1)
		}
		cr := int(float64(from[0]) + float64(to[0]-from[0])*t)
		cg := int(float64(from[1]) + float64(to[1]-from[1])*t)
		cb := int(float64(from[2]) + float64(to[2]-from[2])*t)
		col := lipgloss.Color(fmt.Sprintf("#%02X%02X%02X", cr, cg, cb))
		b.WriteString(lipgloss.NewStyle().Foreground(col).Render(string(r)))
	}
	return b.String()
}
