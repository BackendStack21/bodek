package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func (m *Model) clearClarify() {
	m.clarify = nil
	m.clarifyBuf = ""
	m.clarifyOff = 0
}

func (m *Model) handleClarifyKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.clarify == nil {
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if cmd := m.sendClarifyAnswer(); cmd != nil {
			return m, cmd
		}
		return m, m.noticeSweep()
	case "esc":
		// The card is not dismissable (odek is waiting). ESC while a turn
		// is running arms cancel — the same two-step gate as a bare composer.
		if m.busy {
			return m, m.armConfirm(confirmCancel, "the running turn")
		}
		return m, nil
	case "backspace", "delete", "ctrl+h":
		m.backspaceClarify()
		return m, nil
	case "ctrl+w":
		if m.clarifyBuf != "" {
			m.clarifyBuf = trimLastWord(m.clarifyBuf)
			m.relayout()
		}
		return m, nil
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	case "shift+enter", "ctrl+enter", "alt+enter", "ctrl+j":
		m.appendClarify("\n")
		return m, nil
	case "pgup", "pgdown", "ctrl+u", "ctrl+d":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.syncPinnedLayout()
		return m, cmd
	case "ctrl+g":
		m.vp.GotoBottom()
		m.syncPinnedLayout()
		return m, nil
	case "alt+pgup", "alt+pgdown":
		// Page a question taller than the card (clamped in clarifyBody).
		step := max(m.clarifyQuestionRoom()-1, 1)
		if msg.String() == "alt+pgup" {
			step = -step
		}
		m.clarifyOff = max(m.clarifyOff+step, 0)
		m.refresh()
		return m, nil
	}
	if text := clarifyTyped(msg); text != "" {
		m.appendClarify(text)
	}
	return m, nil
}

// clarifyTyped returns text to insert from a keypress. Bubble Tea sends the
// spacebar as KeySpace (String is " " or "space"), not KeyRunes — a
// KeyRunes-only path mashed words together. Letters, punctuation, and
// paste still arrive as KeyRunes.
func clarifyTyped(msg tea.KeyMsg) string {
	if msg.Type == tea.KeySpace {
		return " "
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 && !msg.Alt {
		return string(msg.Runes)
	}
	if s := msg.String(); len([]rune(s)) == 1 {
		return s
	}
	return ""
}

func (m *Model) appendClarify(s string) {
	if s == "" {
		return
	}
	m.clarifyBuf += s
	m.relayout()
	m.refresh()
}

func (m *Model) backspaceClarify() {
	if m.clarifyBuf == "" {
		return
	}
	r := []rune(m.clarifyBuf)
	m.clarifyBuf = string(r[:len(r)-1])
	m.relayout()
	m.refresh()
}

func (m *Model) sendClarifyAnswer() tea.Cmd {
	if m.clarify == nil {
		return nil
	}
	answer := strings.TrimSpace(m.clarifyBuf)
	if answer == "" {
		m.pushNote("type an answer first", time.Now().Add(noticeTTL))
		m.refresh()
		return nil
	}
	id := m.clarify.ID
	m.clearClarify()
	m.setRunStatus("thinking")
	m.relayout()
	m.refresh()
	cl := m.cl
	return func() tea.Msg {
		if err := cl.SendClarify(id, answer); err != nil {
			return errMsg{err: err}
		}
		return nil
	}
}

func (m *Model) clarifyPanel() string {
	if m.height < 16 {
		return m.clarifyBody()
	}
	return m.th.acBox.Width(m.cardWidth()).Render(m.clarifyBody())
}

func (m *Model) clarifyBody() string {
	th := m.th
	if m.clarify == nil {
		return ""
	}
	budget := m.cardInner()
	question := wrapCells(sanitize(m.clarify.Question), budget)
	var pager string
	if room := m.clarifyQuestionRoom(); len(question) > room {
		// The question has no cap of its own otherwise: a long one pushed
		// View past the terminal and the header off-screen. Window it and
		// keep one row for the pager.
		show := max(room-1, 1)
		m.clarifyOff = min(m.clarifyOff, len(question)-show)
		if room >= 2 { // a one-row budget has no room for the pager
			pager = fmt.Sprintf("lines %d–%d of %d · alt+pgup/pgdn", m.clarifyOff+1, m.clarifyOff+show, len(question))
		}
		question = question[m.clarifyOff : m.clarifyOff+show]
	}
	shown := len(question)
	if pager != "" {
		shown++
	}
	answer := wrapCells("answer: "+sanitize(m.clarifyBuf)+"▏", budget)
	clippedEarlier := 0
	if capn := m.clarifyAnswerCap(shown); len(answer) > capn {
		clippedEarlier = len(answer) - capn
		answer = answer[len(answer)-capn:]
		if capn >= 2 {
			answer[0] = fmt.Sprintf("… +%d earlier lines", clippedEarlier+1)
		}
	}
	lines := []string{th.acTitle.Render("◈ question from odek")}
	for _, ln := range question {
		lines = append(lines, th.apprBody.Render(ln))
	}
	if pager != "" {
		lines = append(lines, th.acDetail.Render(truncate(pager, budget)))
	}
	for i, ln := range answer {
		if i == 0 && clippedEarlier > 0 && len(answer) >= 2 {
			lines = append(lines, th.acDim.Render(truncate(ln, budget)))
			continue
		}
		if i == 0 && strings.HasPrefix(ln, "answer: ") {
			rest := strings.TrimPrefix(ln, "answer: ")
			if strings.HasSuffix(rest, "▏") {
				rest = strings.TrimSuffix(rest, "▏")
				lines = append(lines, th.statsLabel.Render("answer: ")+th.inputText.Render(rest)+th.acSel.Render("▏"))
			} else {
				lines = append(lines, th.statsLabel.Render("answer: ")+th.inputText.Render(rest))
			}
			continue
		}
		if strings.HasSuffix(ln, "▏") {
			lines = append(lines, th.inputText.Render(strings.TrimSuffix(ln, "▏"))+th.acSel.Render("▏"))
		} else {
			lines = append(lines, th.inputText.Render(ln))
		}
	}
	// One row, as the budgets count it — a wrapped hint overflowed at 40 cols.
	lines = append(lines, th.footer.Render(truncate("enter send · ⇧⏎ newline · ^W del word", budget)))
	return strings.Join(lines, "\n")
}

// wrapCells hard-wraps s to n display columns (CJK/emoji count as two).
// Unlike wrapText, this is cell-width aware so a wide glyph cannot overflow
// the card. Always returns at least one line.
func wrapCells(s string, n int) []string {
	if n < 1 {
		n = 1
	}
	if s == "" {
		return []string{""}
	}
	return strings.Split(ansi.Wrap(s, n, ""), "\n")
}

// clarifyQuestionRoom is how many card rows the question may use while one
// answer row, the hint and the rest of the chrome still fit the terminal.
func (m *Model) clarifyQuestionRoom() int {
	used := m.clarifyChromeRows() + 1 // one answer row
	return max(m.height-used, 1)
}

// clarifyChromeRows counts every row besides the question and answer while
// the clarify card is up: header, footer, one transcript row, composer,
// status line, shelf chip, queue strip, card borders, head and hint.
func (m *Model) clarifyChromeRows() int {
	used := headerHeight + footerHeight + 1 // one transcript row stays
	used += m.ta.Height() + 2               // composer box
	if m.statusLineVisible() {
		used += 2
	}
	used += m.shelfHeight() + m.queueStripHeight()
	return used + 2 + 1 + 1 // card borders, head, hint
}

// clarifyAnswerCap is the max wrapped answer rows the card may paint. The
// buffer keeps the full text (so a long paste is not refused); only the
// tail is shown so typing stays visible and View cannot outgrow the terminal.
func (m *Model) clarifyAnswerCap(questionLines int) int {
	if questionLines < 1 {
		questionLines = 1
	}
	used := m.clarifyChromeRows() + questionLines
	room := m.height - used
	if room < 1 {
		room = 1
	}
	if room > composerMaxRows {
		room = composerMaxRows
	}
	return room
}
