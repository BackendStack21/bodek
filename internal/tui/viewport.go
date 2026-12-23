package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// transcriptVP is bodek's lightweight line-backed transcript viewport.
//
// Unlike bubbles/viewport.Model, it never runs full-transcript ReplaceAll,
// full-transcript ANSI width scans (findLongestLineWidth), or full-buffer
// string joins on streaming flushes: finalized prefix lines live in a shared
// slice and only the streaming tail slice swaps per 80ms/250ms tick.
type transcriptVP struct {
	Width   int
	Height  int
	YOffset int

	prefix []string
	tail   []string
}

func newTranscriptVP(w, h int) transcriptVP {
	return transcriptVP{Width: w, Height: h}
}

// SetContent replaces the viewport with lines split from s.
func (v *transcriptVP) SetContent(s string) {
	v.prefix = nil
	if s == "" {
		v.tail = nil
	} else {
		v.tail = strings.Split(s, "\n")
	}
	v.clampOffset()
}

// SetSplitLines updates the viewport from a cached prefix line slice and a
// small tail slice in O(1) without copying or flattening the prefix.
func (v *transcriptVP) SetSplitLines(prefix, tail []string) {
	v.prefix = prefix
	v.tail = tail
	v.clampOffset()
}

func (v *transcriptVP) TotalLineCount() int {
	return len(v.prefix) + len(v.tail)
}

func (v *transcriptVP) LineAt(i int) string {
	if i < 0 {
		return ""
	}
	if i < len(v.prefix) {
		return v.prefix[i]
	}
	j := i - len(v.prefix)
	if j < len(v.tail) {
		return v.tail[j]
	}
	return ""
}

// AllLines returns a flat slice of every line in the viewport. When tail is
// empty it returns prefix directly with zero allocation.
func (v *transcriptVP) AllLines() []string {
	switch {
	case len(v.tail) == 0:
		return v.prefix
	case len(v.prefix) == 0:
		return v.tail
	}
	out := make([]string, 0, len(v.prefix)+len(v.tail))
	out = append(out, v.prefix...)
	out = append(out, v.tail...)
	return out
}

func (v *transcriptVP) maxYOffset() int {
	return max(0, v.TotalLineCount()-max(0, v.Height))
}

func (v *transcriptVP) clampOffset() {
	if v.YOffset < 0 {
		v.YOffset = 0
	}
	if mx := v.maxYOffset(); v.YOffset > mx {
		v.YOffset = mx
	}
}

func (v *transcriptVP) SetYOffset(n int) {
	v.YOffset = n
	v.clampOffset()
}

func (v *transcriptVP) AtTop() bool {
	return v.YOffset <= 0
}

func (v *transcriptVP) AtBottom() bool {
	return v.YOffset >= v.maxYOffset()
}

func (v *transcriptVP) GotoTop() {
	v.YOffset = 0
}

func (v *transcriptVP) GotoBottom() {
	v.YOffset = v.maxYOffset()
}

func (v *transcriptVP) ScrollUp(n int) {
	if n <= 0 {
		return
	}
	v.SetYOffset(v.YOffset - n)
}

func (v *transcriptVP) ScrollDown(n int) {
	if n <= 0 {
		return
	}
	v.SetYOffset(v.YOffset + n)
}

func (v *transcriptVP) ScrollPercent() float64 {
	total := v.TotalLineCount()
	h := max(0, v.Height)
	if h == 0 || h >= total {
		return 1.0
	}
	p := float64(v.YOffset) / float64(total-h)
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// Update handles standard viewport paging keys and mouse wheel events.
func (v transcriptVP) Update(msg tea.Msg) (transcriptVP, tea.Cmd) {
	switch m := msg.(type) {
	case tea.KeyMsg:
		switch m.String() {
		case "pgdown", "f", " ":
			v.ScrollDown(max(1, v.Height))
		case "pgup", "b":
			v.ScrollUp(max(1, v.Height))
		case "ctrl+d", "d":
			v.ScrollDown(max(1, v.Height/2))
		case "ctrl+u", "u":
			v.ScrollUp(max(1, v.Height/2))
		case "down", "j":
			v.ScrollDown(1)
		case "up", "k":
			v.ScrollUp(1)
		}
	case tea.MouseMsg:
		switch m.Button {
		case tea.MouseButtonWheelUp:
			v.ScrollUp(3)
		case tea.MouseButtonWheelDown:
			v.ScrollDown(3)
		}
	}
	return v, nil
}

// View renders only the Height visible lines starting at YOffset, padded with
// blank lines when content is shorter than Height so View height stays fixed.
func (v transcriptVP) View() string {
	if v.Height <= 0 {
		return ""
	}
	total := v.TotalLineCount()
	start := min(max(v.YOffset, 0), max(0, total-v.Height))
	end := min(start+v.Height, total)
	var b strings.Builder
	// Estimate capacity from visible rows only.
	capEst := v.Height
	for i := start; i < end; i++ {
		capEst += len(v.LineAt(i))
	}
	b.Grow(capEst)
	for row := 0; row < v.Height; row++ {
		if row > 0 {
			b.WriteByte('\n')
		}
		if idx := start + row; idx < end {
			b.WriteString(v.LineAt(idx))
		}
	}
	return b.String()
}
