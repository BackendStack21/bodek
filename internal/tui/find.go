package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// findState is the transcript search bar. alt+f opens it; typed runes filter
// matches live across message text, reasoning/reply segments, and tool steps;
// ⏎ / ^N / alt+↓ jumps to the next match, ^P / alt+↑ to the previous; esc
// closes. All printable runes (including n/N) type into the query.
type findState struct {
	open    bool
	query   []rune
	matches []int // message indices holding a match, transcript order
	sel     int   // focused match index in matches
	jumped  bool  // true once the user has jumped to matches[sel]
}

// openFind shows the find bar and reserves its row.
func (m *Model) openFind() {
	m.closeAC()
	m.find = findState{open: true}
	m.relayout()
	m.refresh()
}

// closeFind hides the find bar and drops the query.
func (m *Model) closeFind() {
	if !m.find.open {
		return
	}
	m.find = findState{}
	m.relayout()
	m.refresh()
}

// handleFindKey routes the keyboard while the find bar is open.
func (m *Model) handleFindKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	case "esc", "alt+f":
		m.closeFind()
		return m, nil
	case "enter", "ctrl+n", "alt+down":
		m.findGoto(1)
		return m, nil
	case "ctrl+p", "alt+up":
		m.findGoto(-1)
		return m, nil
	case "backspace", "ctrl+h":
		if n := len(m.find.query); n > 0 {
			m.find.query = m.find.query[:n-1]
			m.findRescan()
		}
		return m, nil
	case "ctrl+w":
		if n := len(m.find.query); n > 0 {
			m.find.query = []rune(trimLastWord(string(m.find.query)))
			m.findRescan()
		}
		return m, nil
	case "ctrl+u":
		if len(m.find.query) > 0 {
			m.find.query = nil
			m.findRescan()
		}
		return m, nil
	case "ctrl+l":
		// The clear-confirm chord stays live while searching: arming hands
		// the keyboard to the confirm gate — y fires (the wipe also resets
		// and closes this bar), any other key disarms back into the query.
		if !m.busy {
			return m, m.armConfirm(confirmClear, "the conversation")
		}
		return m, nil
	}
	if msg.Type == tea.KeySpace {
		// Bubble Tea delivers the spacebar as KeySpace, not KeyRunes.
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}}
	}
	if msg.Type == tea.KeyRunes && !msg.Alt && len(msg.Runes) > 0 {
		// Enhanced-key sentinels ride KeyRunes; their literal text is not input.
		if s := msg.String(); newlineChord(s) || s == "shift+delete" || isKeySentinel(s) {
			return m, nil
		}
		// Strip pasted newlines/controls so a pasted query never silently
		// fails to match single-line prose.
		added := false
		for _, r := range msg.Runes {
			if r == '\r' || r == '\n' {
				continue
			}
			if !isControl(r) && !isInvisible(r) {
				m.find.query = append(m.find.query, r)
				added = true
			}
		}
		if added {
			m.findRescan()
		}
		return m, nil
	}
	// Scrolling stays live while searching — the same passthrough the
	// approval panel grants, so the bar is never a scroll dead-end.
	switch msg.String() {
	case "up", "down", "pgup", "pgdown", "ctrl+d":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.syncPinnedLayout()
		return m, cmd
	case "ctrl+g":
		m.vp.GotoBottom()
		m.syncPinnedLayout()
		return m, nil
	}
	return m, nil // swallow everything else while the bar is open
}

// findRescan recomputes matches for the query over the whole transcript.
func (m *Model) findRescan() {
	q := strings.ToLower(string(m.find.query))
	m.find.matches = nil
	m.find.sel = 0
	m.find.jumped = false
	if q == "" {
		return
	}
	for i := range m.msgs {
		if findMsgMatch(m.msgs[i], q) {
			m.find.matches = append(m.find.matches, i)
		}
	}
}

// findMsgMatch reports whether a message's visible text contains q. Raw cards
// (help/stats — snapshot blobs with embedded ANSI) are skipped: their bytes
// are not user prose.
func findMsgMatch(msg message, q string) bool {
	if msg.raw {
		return false
	}
	if strings.Contains(strings.ToLower(paintedContent(&msg)), q) {
		return true
	}
	hold := heldFrom(&msg) // a held candidate answer is not on screen yet
	for j, it := range msg.items {
		if (it.thinking || it.reply && j < hold || it.draft) && strings.Contains(strings.ToLower(it.text), q) {
			return true
		}
	}
	for _, s := range msg.steps {
		if strings.Contains(strings.ToLower(s.name+" "+s.arg+" "+s.callArgs+" "+s.result), q) {
			return true
		}
		for _, l := range s.logs {
			if strings.Contains(strings.ToLower(l), q) {
				return true
			}
		}
	}
	return false
}

// revealFindHit expands the step or reasoning block that actually holds the
// query so a calm-default jump does not land on a collapsed card roof.
func (m *Model) revealFindHit(msgIdx int) {
	if msgIdx < 0 || msgIdx >= len(m.msgs) {
		return
	}
	q := strings.ToLower(string(m.find.query))
	if q == "" {
		return
	}
	msg := &m.msgs[msgIdx]
	for i := range msg.items {
		if msg.items[i].foldable() && strings.Contains(strings.ToLower(msg.items[i].text), q) {
			msg.items[i].open = true
		}
	}
	for i := range msg.steps {
		s := &msg.steps[i]
		blob := strings.ToLower(s.name + " " + s.arg + " " + s.callArgs + " " + s.result + " " + strings.Join(s.logs, " "))
		if strings.Contains(blob, q) {
			s.expanded = true
			clearStepBlockCache(s)
		}
	}
	m.invalidateMsgBlock(msgIdx)
}

// findGoto jumps the viewport to the next (+1) or previous (-1) match,
// keeping sel pointed at the currently focused match so reversing direction
// lands cleanly on the prior hit.
func (m *Model) findGoto(dir int) {
	n := len(m.find.matches)
	if n == 0 {
		return
	}
	if !m.find.jumped {
		if dir < 0 {
			m.find.sel = n - 1
		} else {
			m.find.sel = 0
		}
		m.find.jumped = true
	} else {
		m.find.sel = ((m.find.sel+dir)%n + n) % n
	}
	idx := m.find.matches[m.find.sel]
	if idx >= 0 && idx < len(m.msgs) {
		m.revealFindHit(idx)
		if m.msgs[idx].role == roleAsst {
			m.focusIdx = idx // the jumped-to reply becomes the alt+y copy target
		}
	}
	// Refresh first so revealed hidden blocks update msgLineIndex / viewport lines.
	m.refresh()
	line := m.findHitLine(idx)
	if line > 0 {
		line-- // land with one line of context above the hit
	}
	m.vp.SetYOffset(line)
	m.syncPinnedLayout()
}

// findHitLine locates the first rendered line inside message idx containing
// the query, falling back to the message's start line.
func (m *Model) findHitLine(msgIdx int) int {
	start := m.msgLine(msgIdx)
	q := strings.ToLower(string(m.find.query))
	if q == "" {
		return start
	}
	end := m.vp.TotalLineCount()
	for _, r := range m.msgLineIndex {
		if r.msgIdx > msgIdx {
			end = r.line
			break
		}
	}
	for ln := start; ln < end; ln++ {
		if strings.Contains(strings.ToLower(ansi.Strip(m.vp.LineAt(ln))), q) {
			return ln
		}
	}
	return start
}

// msgLine maps a message index to its first content line, 0 when unknown.
func (m *Model) msgLine(idx int) int {
	for _, r := range m.msgLineIndex {
		if r.msgIdx == idx {
			return r.line
		}
	}
	return 0
}

// highlightFindBlock highlights case-insensitive occurrences of query on the
// currently visible viewport rows (Height rows only — never the full buffer).
func highlightFindBlock(block, query string) string {
	q := strings.ToLower(query)
	if q == "" {
		return block
	}
	rows := strings.Split(block, "\n")
	changed := false
	for i, row := range rows {
		plainRow := ansi.Strip(row)
		b0, b1, ok := foldMatchSpan(plainRow, q)
		if !ok {
			continue
		}
		c0 := ansi.StringWidth(plainRow[:b0])
		c1 := c0 + ansi.StringWidth(plainRow[b0:b1])
		if c1 > c0 {
			rows[i] = highlightCells(row, c0, c1)
			changed = true
		}
	}
	if !changed {
		return block
	}
	return strings.Join(rows, "\n")
}

// foldMatchSpan locates the first case-insensitive match of already-lowered q
// in s and returns its exact byte span [b0, b1) in s, safely handling runes
// whose UTF-8 byte length changes under strings.ToLower (e.g. 'İ', 'K').
func foldMatchSpan(s, q string) (int, int, bool) {
	lower := strings.ToLower(s)
	idx := strings.Index(lower, q)
	if idx < 0 {
		return 0, 0, false
	}
	if len(lower) == len(s) {
		return idx, idx + len(q), true
	}
	var b strings.Builder
	b.Grow(len(lower))
	origStart := make([]int, 0, len(lower))
	origEnd := make([]int, 0, len(lower))
	for off, r := range s {
		rEnd := off + len(string(r))
		folded := strings.ToLower(string(r))
		b.WriteString(folded)
		for range len(folded) {
			origStart = append(origStart, off)
			origEnd = append(origEnd, rEnd)
		}
	}
	foldedStr := b.String()
	idx = strings.Index(foldedStr, q)
	if idx < 0 || idx+len(q) > len(origStart) {
		return 0, 0, false
	}
	return origStart[idx], origEnd[idx+len(q)-1], true
}

// trimLastWord removes trailing spaces and the last whitespace-delimited word.
func trimLastWord(s string) string {
	r := []rune(s)
	i := len(r)
	for i > 0 && r[i-1] == ' ' {
		i--
	}
	for i > 0 && r[i-1] != ' ' {
		i--
	}
	return string(r[:i])
}

// findBar renders the one-row search strip above the input box. The query
// gets whatever the fixed chrome leaves; the assembled row is then
// hard-clamped — a wrapped bar costs a second line and breaks the
// inputAreaHeight contract.
func (m *Model) findBar() string {
	th := m.th
	suffix := " · ⏎/^N next · ^P prev · esc close"
	count := "type to search"
	if len(m.find.query) > 0 {
		if n := len(m.find.matches); n == 0 {
			count = th.footerDanger.Render("no matches")
		} else if m.find.jumped {
			count = fmt.Sprintf("match %d/%d", m.find.sel+1, n)
		} else {
			count = plural(n, "match", "matches")
		}
	}
	head := "  " + th.footerKey.Render("find") + th.footer.Render(" ")
	tail := th.footer.Render(count + suffix)
	budget := m.width - lipgloss.Width(head) - lipgloss.Width(tail) - 6 // the '…▏ · ' decorations
	if budget < 1 {
		budget = 1
	}
	q := strings.ReplaceAll(sanitize(string(m.find.query)), "\n", " ") // pasted runes can carry escapes/newlines
	q = strings.ReplaceAll(q, "\t", "    ")
	if lipgloss.Width(q) > budget {
		q = truncate(q, budget)
	}
	mid := th.acSel.Render(q+"▏") + th.footer.Render(" · ")
	if q == "" {
		mid = th.acSel.Render("▏") + th.footer.Render(" ")
	}
	row := head + mid + tail
	if w := lipgloss.Width(row); w > m.width {
		row = ansi.Truncate(row, m.width, "")
	}
	return row
}
