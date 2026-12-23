package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// paintCanvas gives light/obsidian themes their own full-bleed background
// without changing the user's terminal settings. Padding covers blank rows and
// gutters; embedded resets return to the canvas while explicitly colored
// answer cards remain intact.
//
// Uses a cached per-theme replacer and a single strings.Builder pass over the
// m.height screen rows instead of lipgloss full-screen wordwrap + multi-pass
// replacements.
func (m *Model) paintCanvas(body string) string {
	if m.th.canvasColor == "" || m.width <= 0 || m.height <= 0 {
		return body
	}
	if !m.canvasSGRValid {
		bg := surfaceSGR(m.th.canvas)
		fg := ""
		if bg != "" {
			// A foreground-only probe gives the default text color in the active profile.
			probe := lipgloss.NewStyle().Foreground(m.th.canvas.GetForeground()).Render(" ")
			if i := strings.IndexByte(probe, ' '); i >= 0 {
				fg = probe[:i]
			}
		}
		m.canvasFG, m.canvasBG, m.canvasSGRValid = fg, bg, true
		if bg != "" {
			base := fg + bg
			m.canvasReplacer = strings.NewReplacer(
				"\x1b[0m", "\x1b[0m"+base,
				"\x1b[m", "\x1b[m"+base,
				"\x1b[49m", bg,
				"\x1b[39m", fg,
			)
		} else {
			m.canvasReplacer = nil
		}
	}
	base := m.canvasFG + m.canvasBG
	hasColor := m.canvasBG != "" && m.canvasReplacer != nil
	if len(m.canvasPad) < m.width {
		m.canvasPad = strings.Repeat(" ", m.width)
	}
	pad := m.canvasPad[:m.width]

	var b strings.Builder
	b.Grow(len(body) + m.height*(len(base)+16) + m.width*2)

	rest := body
	row := 0
	for row < m.height {
		if row > 0 {
			b.WriteByte('\n')
		}
		if hasColor {
			b.WriteString(base)
		}
		var line string
		if rest != "" || row == 0 {
			if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
				line = rest[:nl]
				rest = rest[nl+1:]
			} else {
				line = rest
				rest = ""
			}
		}
		if line != "" {
			if isASCIIPrintable(line) {
				if len(line) > m.width {
					line = line[:m.width]
				}
				b.WriteString(line)
				if len(line) < m.width {
					b.WriteString(pad[:m.width-len(line)])
				}
			} else {
				w := ansi.StringWidth(line)
				if w > m.width {
					line = ansi.Truncate(line, m.width, "")
					w = ansi.StringWidth(line)
				}
				if hasColor && strings.IndexByte(line, 0x1b) >= 0 {
					_, _ = m.canvasReplacer.WriteString(&b, line)
				} else {
					b.WriteString(line)
				}
				if w < m.width {
					b.WriteString(pad[:m.width-w])
				}
			}
		} else {
			b.WriteString(pad)
		}
		row++
		if rest == "" {
			// Fill any remaining rows to m.height with blank canvas rows.
			for row < m.height {
				b.WriteByte('\n')
				if hasColor {
					b.WriteString(base)
				}
				b.WriteString(pad)
				row++
			}
			break
		}
	}
	if hasColor {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

// isASCIIPrintable reports whether every byte in s is a single-cell printable
// ASCII character (0x20..0x7e), so display width equals len(s) and no escapes
// or multi-byte graphemes are present.
func isASCIIPrintable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
