package tui

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/BackendStack21/bodek/internal/client"
)

// handleACKey navigates/accepts/dismisses the completion popup (@ files and
// sessions, or / commands) while it has keyboard capture.
func (m *Model) handleACKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// The newline family routes through one helper before the binding
	// switch so no consumer can drift from the chord set. On the AC popup
	// the chord inserts a newline only — accepting the completion is
	// Enter's job (main's behavior).
	if newlineChord(msg.String()) {
		return m, tea.Batch(m.insertNewline(), m.syncAC())
	}
	switch msg.String() {
	case "up", "ctrl+p":
		if m.ac.sel > 0 {
			m.ac.sel--
			m.refresh()
		}
		return m, nil
	case "down", "ctrl+n":
		if m.ac.sel < len(m.ac.items)-1 {
			m.ac.sel++
			m.refresh()
		}
		return m, nil
	case "tab":
		m.acceptCompletion()
		return m, nil
	case "enter":
		// A fully-typed command executes; a reference is inserted.
		if m.ac.mode == acCmd {
			return m, m.runSelectedCommand()
		}
		m.acceptCompletion()
		return m, nil
	case "esc":
		m.closeAC()
		return m, nil
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	}
	// Any other key is plain input: forward it to the textarea, then
	// re-evaluate the popup against the new value — typing narrows the
	// filter, backspace widens it, a space ends command completion.
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	m.syncComposer()
	return m, tea.Batch(cmd, m.syncAC(), m.schedulePersist())
}

// newlineChord is the single source of truth for the composer newline
// family: every surface that accepts Enter must treat these chords as a
// newline, never a submit. Keep all consumers in sync through this helper.
func newlineChord(s string) bool {
	switch s {
	case "shift+enter", "ctrl+enter", "alt+enter", "ctrl+j":
		return true
	}
	return false
}

// isKeySentinel reports whether s is one of the KeyRunes sentinels the
// input decoder synthesizes for enhanced chords; their rune text is a name,
// never something the user typed.
func isKeySentinel(s string) bool {
	return newlineChord(s) || s == "shift+delete" || s == "alt+unmapped-chord"
}

// insertNewline drops a line break at the caret and refits the composer.
func (m *Model) insertNewline() tea.Cmd {
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.syncComposer()
	return cmd
}

// clearComposer wipes the whole multi-line draft — the ctrl+u / shift+delete
// whole-line kill. History recall (histDraft) is untouched, so ↑ after a
// clear still recalls the previous prompt.
func (m *Model) clearComposer() tea.Cmd {
	var cmd tea.Cmd
	m.ta.Reset()
	m.histNav = false
	m.histDraft = ""
	m.syncComposer()
	m.closeAC()
	return tea.Batch(cmd, m.schedulePersist())
}

// FilterShiftEnter rewrites terminal CSI that Bubble Tea v1 does not map:
// Shift+Enter, disambiguated Esc, and modifyOtherKeys / kitty CSI-u
// chords (so ^C, ^K, and esc still reach the model after we ask xterm.js
// to encode Shift+Enter).
func FilterShiftEnter(_ tea.Model, msg tea.Msg) tea.Msg {
	switch km := msg.(type) {
	case tea.KeyMsg:
		if cleaned, changed := stripLeakedMouseReports(km); changed {
			if len(cleaned.Runes) == 0 {
				return nil
			}
			return cleaned
		}
		return km
	case tea.MouseMsg, tea.WindowSizeMsg, spinner.TickMsg, eventBatchMsg, renderFlushMsg, tailClockFlushMsg:
		return msg
	}
	b := csiBytes(msg)
	if len(b) == 0 {
		return msg
	}
	s := string(b)
	if km, ok := parseEnhancedKey(s); ok {
		return km
	}
	// A well-formed enhanced-key chord that failed to decode (unknown key
	// code) surfaces as an Alt sentinel so it can never type into the
	// composer; handleKey turns it into a transient diagnostic note.
	if unmappedChord(s) {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("unmapped-chord"), Alt: true}
	}
	if shiftEnterCSI(s) {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("shift+enter")}
	}
	if disambiguatedEsc(s) {
		return tea.KeyMsg{Type: tea.KeyEscape}
	}
	return msg
}

// Some terminal stacks split an SGR mouse report after ESC — a fast wheel
// burst splits mid-report and after the head's digits, so what reaches the
// model are tails like ";1;1M" or "64;5;13M", plain or carrying the Alt bit
// from the consumed ESC head. Bubble Tea delivers those as text, which would
// otherwise land in the composer. Remove only complete mouse-shaped tails
// from non-paste rune messages; adjacent typed text and deliberate pasted
// text remain intact (the unbracketed forms must cover the whole message,
// so typed text with a similar shape is never rewritten).
var (
	bracketedMouseReportRe = regexp.MustCompile(`\[<\d{1,3};\d{1,5};\d{1,5}[Mm]`)
	bareMouseReportRe      = regexp.MustCompile(`\A(?:\d{0,3};\d{1,5};\d{1,5}[Mm])+\z`)
)

func stripLeakedMouseReports(msg tea.KeyMsg) (tea.KeyMsg, bool) {
	// Minimum bare mouse report tail ";1;1M" is 5 runes — skip regex work on
	// every single-rune keystroke.
	if msg.Type != tea.KeyRunes || msg.Paste || len(msg.Runes) < 5 {
		return msg, false
	}
	// Bracketed forms are never typed mid-text; strip them wherever they
	// appear. What remains must be entirely bare report tails — a fragment
	// sharing space with anything else (typed text) is left alone.
	before := string(msg.Runes)
	rest := bracketedMouseReportRe.ReplaceAllString(before, "")
	if rest == before {
		// Nothing bracketed: the whole message must be bare tails to strip.
		if rest == "" || !bareMouseReportRe.MatchString(rest) {
			return msg, false
		}
		rest = ""
	} else if rest != "" && bareMouseReportRe.MatchString(rest) {
		rest = "" // bracketed tails plus bare remainder — all report
	}
	msg.Runes = []rune(rest)
	return msg, true
}

// csiBytes extracts a CSI payload from a raw []byte or a named []byte
// type (Bubble Tea's unexported unknownCSISequenceMsg).
func csiBytes(msg tea.Msg) []byte {
	v := reflect.ValueOf(msg)
	if v.Kind() != reflect.Slice || v.Type().Elem().Kind() != reflect.Uint8 {
		return nil
	}
	b := make([]byte, v.Len())
	reflect.Copy(reflect.ValueOf(b), v)
	return b
}

// kitty/xterm Shift+Enter: CSI 13;2 u (optional event type), CSI 27;2;13 ~
// or CSI 13;2 ~.
var shiftEnterCSIRe = regexp.MustCompile(`^\x1b\[(?:13;2(?:;\d+)*u|27;2;13[~u]|13;2~)$`)

func shiftEnterCSI(s string) bool {
	return shiftEnterCSIRe.MatchString(s)
}

// Kitty disambiguate encodes bare Esc as CSI 27 u so it is not a lone
// 0x1b prefix. Map it back before Update, or esc closes nothing.
var disambiguatedEscRe = regexp.MustCompile(`^\x1b\[27(?:;1(?:;27)?)?u$`)

func disambiguatedEsc(s string) bool {
	return disambiguatedEscRe.MatchString(s)
}

// unmappedChord reports whether s is a well-formed modifyOtherKeys or kitty
// CSI-u chord whose key code keyMsgFromCode could not decode. Key
// release/repeat reports never qualify — they are not keystrokes.
func unmappedChord(s string) bool {
	if _, ok := parseEnhancedKey(s); ok {
		return false
	}
	if m := kittyCSIuRe.FindStringSubmatch(s); m != nil && m[3] != "2" && m[3] != "3" {
		return true
	}
	return modifyOtherKeysRe.MatchString(s)
}

var (
	// xterm modifyOtherKeys=2: CSI 27 ; modifier ; key ~ (some hosts use u)
	modifyOtherKeysRe = regexp.MustCompile(`^\x1b\[27;(\d+);(\d+)[~u]$`)
	// kitty CSI-u: CSI key ; modifier [; event] u. The event field is
	// captured so key release/repeat reports (2/3) can be rejected — only
	// presses (1 or absent) are keys.
	kittyCSIuRe = regexp.MustCompile(`^\x1b\[(\d+)(?:;(\d+)(?:;([123]))?)?u$`)
)

// parseEnhancedKey decodes xterm modifyOtherKeys and kitty CSI-u. Codium /
// Cursor encode Ctrl+C as CSI once those modes are on — without this the
// quit chord never becomes a KeyMsg.
func parseEnhancedKey(s string) (tea.KeyMsg, bool) {
	if m := modifyOtherKeysRe.FindStringSubmatch(s); m != nil {
		return keyMsgFromCode(atoi(m[2]), atoi(m[1]))
	}
	if m := kittyCSIuRe.FindStringSubmatch(s); m != nil {
		if m[3] == "2" || m[3] == "3" {
			return tea.KeyMsg{}, false // release/repeat — never a fresh keypress
		}
		mod := 1
		if m[2] != "" {
			mod = atoi(m[2])
		}
		return keyMsgFromCode(atoi(m[1]), mod)
	}
	return tea.KeyMsg{}, false
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func keyMsgFromCode(key, mod int) (tea.KeyMsg, bool) {
	bits := mod - 1
	if bits < 0 {
		bits = 0
	}
	shift, alt, ctrl := bits&1 != 0, bits&2 != 0, bits&4 != 0
	switch key {
	case 13:
		if shift {
			return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("shift+enter")}, true
		}
		if ctrl {
			// Enhanced-key terminals make Ctrl+Enter distinguishable from
			// plain Enter; keep it a newline chord so it never submits.
			return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ctrl+enter")}, true
		}
		if alt {
			return tea.KeyMsg{Type: tea.KeyEnter, Alt: true}, true
		}
		return tea.KeyMsg{Type: tea.KeyEnter}, true
	case 27:
		return tea.KeyMsg{Type: tea.KeyEscape}, true
	case 3:
		// Delete uses its legacy CSI-~ code in kitty CSI-u and
		// modifyOtherKeys. Shift+Delete (enhanced-key terminals only — a
		// degraded terminal sends plain Delete, which stays single-char)
		// is an alias of ctrl+u, the whole-draft clear. A rune sentinel
		// like shift+enter so no capture surface mistakes it for typed
		// text. Key code 51 is the digit '3', never Delete.
		// ...Key code 3's C0 meaning (ETX → ctrl+c) stays: hosts encode
		// ctrl+c here, and plain CSI 3u already reads as ctrl+c — only
		// the explicit shift form becomes the sentinel.
		if shift && !ctrl && !alt {
			return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("shift+delete")}, true
		}
		return tea.KeyMsg{Type: tea.KeyType(key)}, true
	case 9:
		if shift {
			return tea.KeyMsg{Type: tea.KeyShiftTab}, true
		}
		return tea.KeyMsg{Type: tea.KeyTab}, true
	case 'c', 'C':
		if ctrl {
			return tea.KeyMsg{Type: tea.KeyCtrlC}, true
		}
	}
	// C0 codes 1–26 (except tab/enter above) are ctrl+a … ctrl+z.
	if key >= 1 && key <= 26 {
		return tea.KeyMsg{Type: tea.KeyType(key)}, true
	}
	if key >= 'a' && key <= 'z' && ctrl {
		return tea.KeyMsg{Type: tea.KeyType(key - 96)}, true
	}
	if key >= 'A' && key <= 'Z' && ctrl {
		return tea.KeyMsg{Type: tea.KeyType(key - 64)}, true
	}
	if key >= 32 && key < 127 && alt && !ctrl {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{rune(key)}, Alt: true}, true
	}
	// Shift+printable (modifyOtherKeys level 2 / kitty CSI-u): without this
	// branch the chord is dropped entirely. Only letters can be safely
	// uppercased — the shifted glyph of digits/punctuation is
	// keyboard-layout-dependent, so those fall through to the unmapped
	// sentinel (a visible note) rather than a silently wrong character.
	if key >= 'a' && key <= 'z' && shift && !ctrl && !alt {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{rune(key - 'a' + 'A')}}, true
	}
	if key >= 'A' && key <= 'Z' && shift && !ctrl && !alt {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{rune(key)}}, true
	}
	// Unmodified CSI-u printable (some hosts encode plain keys too): pass
	// the rune through so typing never silently dies on a conforming host.
	if key >= 32 && key < 127 && !shift && !ctrl && !alt {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{rune(key)}}, true
	}
	return tea.KeyMsg{}, false
}

// EnableShiftEnterKeys asks the terminal to encode modified Enter.
// Kitty/Ghostty: disambiguate (flag 1). xterm.js (Cursor/VS Code):
// modifyOtherKeys=2 — level 1 leaves Shift+Enter as CR. FilterShiftEnter
// maps the resulting CSI back to KeyMsgs so ^K and esc keep working.
func EnableShiftEnterKeys() {
	writeEnhancedKeys("\x1b[>1u\x1b[>4;2m")
}

func enableShiftEnterCmd() tea.Msg {
	EnableShiftEnterKeys()
	return nil
}

// RestoreEnhancedKeys pops kitty keyboard flags and turns off
// modifyOtherKeys. Called on startup (clear leftovers) and shutdown.
func RestoreEnhancedKeys() {
	writeEnhancedKeys("\x1b[<u\x1b[>4;0m")
}

func writeEnhancedKeys(seq string) {
	if fi, err := os.Stdout.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return
	}
	_, _ = os.Stdout.WriteString(seq)
}

// ── composer auto-fit ───────────────────────────────────────────────────────

// Composer growth bounds: the box rests at one row, grows with its
// content, and never eats the screen (syncComposer).
const (
	composerMinRows = 1
	composerMaxRows = 12
)

// composerRows counts the wrapped rows the composer needs for its content:
// each logical line contributes ceil(cell width / box width) rows, so both
// multi-line prompts and a single very long line grow the box.
func (m *Model) composerRows() int {
	usable := m.ta.Width()
	rows := 0
	for _, ln := range strings.Split(m.ta.Value(), "\n") {
		if w := ansi.StringWidth(ln); usable > 0 && w > usable {
			rows += (w + usable - 1) / usable
		} else {
			rows++
		}
	}
	return rows
}

// desiredComposerHeight is the content-driven box height, clamped to the
// growth bounds and by what the terminal can spare around the fixed chrome
// (header, footer, status line, and one row of margin).
func (m *Model) desiredComposerHeight() int {
	rows := m.composerRows()
	if rows < composerMinRows {
		rows = composerMinRows
	}
	capRows := composerMaxRows
	if room := m.height - headerHeight - footerHeight - 6; room < capRows {
		capRows = max(composerMinRows, room)
	}
	return min(rows, capRows)
}

// syncComposer resizes the composer to fit its content and re-flows the
// layout. Every composer mutation site calls it; when the terminal itself
// runs out of rows, the degradation ladder in relayout still wins.
func (m *Model) syncComposer() {
	// Composer stays live during approval so a follow-up draft can grow.
	if h := m.desiredComposerHeight(); m.ta.Height() != h {
		m.ta.SetHeight(h)
		m.relayout()
	}
}

// acMode selects what the completion popup is completing.
type acMode int

const (
	acRef acMode = iota // @-references (files/sessions), searched server-side
	acCmd               // slash commands, filtered locally
)

// autocomplete holds the completion popup state (shared by @ and / modes).
type autocomplete struct {
	open    bool
	loading bool
	mode    acMode
	query   string
	items   []client.Resource
	sel     int
	seq     int // request sequence, to drop stale responses
}

const maxACRows = 8

// acRowLimit bounds the @ / / autocomplete popup rows to fit the terminal
// while leaving at least one transcript row visible (mirroring palRowLimit).
func (m *Model) acRowLimit() int {
	rows := maxACRows
	reserved := headerHeight + footerHeight + m.ta.Height() + 2 + 1
	if m.statusLineVisible() {
		reserved += 2
	}
	if m.curApproval() != nil && !m.pal.open {
		reserved += lineCount(m.approvalPanel())
	}
	if m.clarify != nil && !m.pal.open {
		reserved += lineCount(m.clarifyPanel())
	}
	reserved += m.shelfHeight() + m.queueStripHeight()
	if available := m.height - reserved - 3; available < rows {
		rows = available
	}
	return max(1, rows)
}

// acHeight is the rendered height of the autocomplete popup (border + title + visible rows).
func (m *Model) acHeight() int {
	n := len(m.ac.items)
	if lim := m.acRowLimit(); n > lim {
		n = lim
	}
	if n == 0 {
		n = 1
	}
	return n + 3
}

// acResultMsg carries the result of an async resource search.
type acResultMsg struct {
	seq   int
	items []client.Resource
}

func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.ta.Value())
	if text == "" {
		// Enter with an empty input is the manual retry while disconnected —
		// a character key can never carry this job without hijacking typing.
		if m.disconn && m.opts.Reconnect != nil {
			if m.status == "server shut down" {
				// The note and footer both promise a fresh instance here —
				// ⏎ respawns via the reconnect hook, it does not redial.
				m.status = "starting fresh instance…"
				note := m.transientNoteCmd("starting a fresh instance…")
				m.refresh()
				return tea.Batch(m.scheduleReconnect(0), note)
			}
			m.status = "reconnecting…"
			note := m.transientNoteCmd("retrying connection…")
			m.refresh()
			return tea.Batch(m.scheduleReconnect(0), note)
		}
		// A failed turn leaves the prompt preserved server-side and
		// lastPrompt set client-side — ⏎ is the one-key resend, the same
		// promise the error card and the footer hint make.
		if m.status == "error" && !m.busy && m.lastPrompt != "" {
			return m.retryLast()
		}
		return nil
	}
	// Slash commands run locally and are allowed even mid-turn (e.g. /cancel).
	if strings.HasPrefix(text, "/") {
		return m.runCommandLine(text)
	}
	if m.disconn {
		// Keep the draft — swallowing it silently reads as a lost message.
		// Alert tier: it dwells past a glance away but still autocloses,
		// and is re-posted (deduped) on every enter while disconnected.
		// Retry is ⏎ on an empty input — the hint spells that out.
		const warn = "disconnected — your draft is kept · clear the input, then ⏎ to retry"
		if n := len(m.notices); n == 0 || m.notices[n-1] != warn {
			m.addNote(warn)
		}
		m.refresh()
		return m.noticeSweep()
	}
	if m.busy || m.resumeInFlight {
		if m.status == "cancelling" {
			// cancelRun handed the queue back to the input so it would
			// not fire into the cancelled session. Re-queueing here
			// would sendQueued it on the trailing done anyway.
			m.refresh()
			return m.transientNoteCmd("cancelling — draft stays in the input")
		}
		// Queue mid-turn prompts instead of dropping them; the queue drains
		// automatically when the running turn ends. Acknowledge the hold —
		// the input clearing silently reads as a lost message (same
		// rationale as the disconnected-draft warning below).
		m.queue = append(m.queue, text)
		m.ta.Reset()
		m.syncComposer()
		m.closeAC()
		m.persistLocal()
		m.refresh()
		m.vp.GotoBottom() // Enter means "show me the latest", even mid-turn
		m.teach(hintQueue, "tip: ^Q manages the queue · /queue opens the full panel")
		if !m.busy {
			return m.transientNoteCmd("queued — it sends once the session resumes")
		}
		return m.transientNoteCmd("queued — it sends when the turn ends")
	}
	if note := m.promptTooLarge(text); note != nil {
		return note // the draft and the staged files stay for a trim
	}
	m.ta.Reset()
	m.syncComposer()
	m.closeAC()
	return m.sendPrompt(text)
}

// promptTooLarge preflights the prompt frame against odek's inbound cap
// and returns the explaining note when odek would refuse it. Sending
// anyway would drop the connection, the staged files and the queue drain.
func (m *Model) promptTooLarge(text string) tea.Cmd {
	// Fast path: JSON grows a byte by at most 6x (\u00XX), so a prompt
	// that small cannot reach the cap — skip encoding it on every drain.
	raw := len(text)
	for _, a := range m.attachments {
		raw += len(a.Name) + len(a.Content)
	}
	if raw*6+4096 < client.MaxFrameBytes {
		return nil
	}
	opts := m.promptOpts()
	err := client.CheckPromptSize(text, opts)
	if !errors.Is(err, client.ErrFrameTooLarge) {
		return nil
	}
	hint := " · /unattach drops files"
	opts.Attachments = nil
	if errors.Is(client.CheckPromptSize(text, opts), client.ErrFrameTooLarge) {
		hint = " · the text alone is too long — shorten it"
	}
	return m.transientNoteCmd("not sent: " + err.Error() + hint)
}

// queueSendKey identifies what the queue head would send: its text plus
// the staged files' count and size.
func (m *Model) queueSendKey() string {
	n := 0
	for _, a := range m.attachments {
		n += len(a.Name) + len(a.Content)
	}
	return fmt.Sprintf("%d/%d\x00%s", len(m.attachments), n, m.queue[0])
}

// promptOpts are the wire options the next prompt carries.
func (m *Model) promptOpts() client.PromptOpts {
	return client.PromptOpts{
		Thinking:    thinkingWire(m.thinking),
		Model:       m.pendModel,
		SessionID:   m.sessionID,
		AuthToken:   m.authToken,
		Attachments: m.attachments,
	}
}

// sendPrompt appends the user/assistant pair to the transcript, records the
// prompt in the history ring, and dispatches it to the server.
func (m *Model) sendPrompt(text string) tea.Cmd {
	if note := m.promptTooLarge(text); note != nil {
		return note // nothing committed: no transcript card, no busy state
	}
	m.lastEvent = time.Now() // a fresh turn must not inherit the idle gap as a stale age
	m.lastPrompt = text
	m.recordHistory(text)
	shown := sanitize(text) // pasted payloads can carry escapes — same rule as resumed transcripts
	if n := len(m.attachments); n > 0 {
		shown = fmt.Sprintf("%s  📎×%d", shown, n)
	}
	m.msgs = append(m.msgs, message{role: roleUser, content: shown, sentAt: time.Now()})
	m.msgs = append(m.msgs, message{role: roleAsst, streaming: true, paintLive: !m.engineRevises()})
	m.curIdx = len(m.msgs) - 1
	// No composer reset here: submit already cleared it, and a queue
	// drain / retry must keep whatever the user is typing meanwhile.
	m.busy = true
	// The id stays a placeholder until a session frame confirms it — but
	// odek does not re-emit a session frame per turn, so only a
	// still-unconfirmed id (re)arms the gate; a confirmed one must keep
	// copying across later prompts. Evaluated before sessionLive flips:
	// the first prompt finds it false and arms; later prompts of an
	// already-confirmed session do not.
	armSessionConfirm := !m.sessionLive || m.awaitSessionConfirm
	m.sessionLive = true // the first prompt creates the session
	m.awaitSessionConfirm = armSessionConfirm
	m.cancelAck = false     // a fresh run's errors are real errors again
	m.failBellFired = false // a fresh local turn re-arms the failure BEL
	m.skillSuggest = nil    // the suggestion's window closed with the turn
	m.wakeArmed = false     // a local send is never a wake turn
	m.status = "thinking"
	m.runStart = time.Now()
	if m.sessionStart.IsZero() {
		m.sessionStart = m.runStart
	}
	m.resetCallMetrics() // previous turn's rate must not show as this think-step
	m.relayout()         // the busy status line claims a row above the input
	m.refresh()
	// First real prompt: decode the header instruments once — the ctx
	// gauge and the connection lamp are otherwise unexplained jargon.
	m.teach(hintCtx, "tip: ctx = context window in use · ● idle ◉ running")
	// Submitting is an explicit "show me the latest" signal — jump to the
	// bottom even when the reader was up in the scrollback (refresh alone
	// only sticks when already at the bottom).
	m.vp.GotoBottom()

	opts := m.promptOpts()
	// Attachments are per-prompt by contract; the next send starts clean.
	m.attachments = nil
	m.attachPaths = nil
	m.persistLocal()
	m.pendModel = "" // applied
	cl := m.cl
	// The 1s strip poll arms on the first wire event (planFollowup),
	// matching wake/remote turns. Returning it here would Batch a Tick
	// into submit — tests (and tea.Exec-style helpers) would then block
	// on the timer instead of sending the prompt.
	m.planLiveKick = true
	send := func() tea.Msg {
		if err := cl.SendPrompt(text, opts); err != nil {
			return errMsg{err}
		}
		return nil
	}
	if m.plain {
		// Linear mode: the prompt joins the scrollback log above the chrome.
		return tea.Batch(send, tea.Println(plainPromptLine(text)))
	}
	return send
}

// sendQueued pops the oldest queued prompt and sends it when the model is
// idle and connected; otherwise it is a no-op (nil cmd).
func (m *Model) sendQueued() tea.Cmd {
	if m.busy || m.disconn || m.resumeInFlight || len(m.queue) == 0 {
		return nil
	}
	// The drain runs after every idle event (pongs included): re-encode and
	// re-note a refused head only once it or the staged files change.
	key := m.queueSendKey()
	if key == m.qRefused {
		return nil
	}
	if note := m.promptTooLarge(m.queue[0]); note != nil {
		m.qRefused = key
		return note // stays queued until it or its staged files shrink
	}
	m.qRefused = ""
	text := m.queue[0]
	m.queue = m.queue[1:]
	m.qsel = clampSel(m.qsel, len(m.queue))
	if m.panel == panelQueue {
		// The drain races the open panel too: rows shifted up by one, so
		// keep the highlight on the same prompt.
		if m.panelSel > 0 {
			m.panelSel--
		}
		m.panelSel = clampSel(m.panelSel, len(m.queue))
	}
	m.qarm = -1 // the head just drained — never mis-aim the armed confirm
	if m.confirm == confirmQueueDelete {
		m.confirm = confirmNone // the armed row may have just been sent
		m.panelMsg = ""
	}
	if len(m.queue) == 0 {
		m.qfocus = false
	}
	return m.sendPrompt(text)
}

// retryLast re-sends the most recent prompt: immediately when idle, queued
// when a turn is running — the same path a mid-turn typed prompt takes.
func (m *Model) retryLast() tea.Cmd {
	if m.lastPrompt == "" {
		return m.transientNoteCmd("nothing to retry yet — send a prompt first")
	}
	if m.busy || m.resumeInFlight {
		if m.status == "cancelling" {
			return m.transientNoteCmd("cancelling — retry stays off the queue")
		}
		m.queue = append(m.queue, m.lastPrompt)
		m.persistLocal()
		return m.transientNoteCmd("retry queued — it sends when the turn ends")
	}
	return m.sendPrompt(m.lastPrompt)
}

// maxHistory bounds the in-memory prompt history ring.
const maxHistory = 100

// recordHistory appends a submitted prompt to the history ring (deduping
// consecutive repeats) and resets any active history navigation.
func (m *Model) recordHistory(text string) {
	m.histNav = false
	m.histDraft = ""
	if n := len(m.history); n > 0 && m.history[n-1] == text {
		return
	}
	m.history = append(m.history, text)
	if len(m.history) > maxHistory {
		m.history = m.history[len(m.history)-maxHistory:]
	}
	m.persistLocal()
}

// historyPrev steps back through the prompt history, stashing the current
// input on the first step. Returns false when there is nothing to recall, so
// the caller can fall back to scrolling. At the oldest entry the key is
// consumed without moving.
func (m *Model) historyPrev() bool {
	if len(m.history) == 0 {
		return false
	}
	switch {
	case !m.histNav:
		m.histDraft = m.ta.Value()
		m.histIdx = len(m.history) - 1
		m.histNav = true
	case m.histIdx > 0:
		m.histIdx--
	}
	m.ta.SetValue(m.history[m.histIdx])
	m.ta.CursorEnd()
	m.syncComposer()
	return true
}

// historyNext steps forward through the history; past the newest entry it
// restores the stashed draft and leaves navigation mode.
func (m *Model) historyNext() {
	if !m.histNav {
		return
	}
	if m.histIdx < len(m.history)-1 {
		m.histIdx++
		m.ta.SetValue(m.history[m.histIdx])
	} else {
		m.histNav = false
		m.ta.SetValue(m.histDraft)
		m.histDraft = ""
	}
	m.ta.CursorEnd()
	m.syncComposer()
}

// ── @-reference autocomplete ────────────────────────────────────────────────

// refRe matches a trailing @-reference token at the end of the input.
var refRe = regexp.MustCompile(`(^|\s)@([^\s@]*)$`)

// activeRef returns the query of the trailing @-token, if the cursor is in one.
func activeRef(s string) (string, bool) {
	mm := refRe.FindStringSubmatch(s)
	if mm == nil {
		return "", false
	}
	return mm[2], true
}

// refStart returns the byte index of the '@' that begins the trailing token.
func refStart(s string) (int, bool) {
	loc := refRe.FindStringSubmatchIndex(s)
	if loc == nil {
		return 0, false
	}
	return loc[4] - 1, true // group 2 start, minus the '@'
}

// composerCaretByte returns the byte offset of the textarea caret within
// m.ta.Value(), supporting multi-line prompts and mid-sentence @-references.
func (m *Model) composerCaretByte() int {
	val := m.ta.Value()
	if val == "" {
		return 0
	}
	targetLine := m.ta.Line()
	li := m.ta.LineInfo()
	// Walk lines to find the start byte offset of targetLine.
	off := 0
	curLine := 0
	for curLine < targetLine && off < len(val) {
		nl := strings.IndexByte(val[off:], '\n')
		if nl < 0 {
			return len(val)
		}
		off += nl + 1
		curLine++
	}
	// Advance by logical-line rune offset (StartColumn + ColumnOffset).
	lineEnd := len(val)
	if nl := strings.IndexByte(val[off:], '\n'); nl >= 0 {
		lineEnd = off + nl
	}
	runes := []rune(val[off:lineEnd])
	col := min(max(li.StartColumn+li.ColumnOffset, 0), len(runes))
	return off + len(string(runes[:col]))
}

// syncAC re-evaluates the input and drives the completion popup — slash
// commands (filtered locally) or @-references (searched server-side).
func (m *Model) syncAC() tea.Cmd {
	val := m.ta.Value()

	// Line-initial slash command completion.
	if name, ok := commandPrefix(val); ok {
		if m.ac.open && m.ac.mode == acCmd && m.ac.query == name {
			return nil
		}
		m.openCmdAC(name)
		return nil
	}

	prefix := val[:m.composerCaretByte()]
	q, ok := activeRef(prefix)
	if !ok {
		if m.ac.open {
			m.closeAC()
		}
		return nil
	}
	if m.ac.open && m.ac.mode == acRef && q == m.ac.query {
		return nil // nothing changed
	}
	m.ac.open = true
	m.ac.loading = true
	m.ac.mode = acRef
	m.ac.query = q
	m.ac.sel = 0
	m.ac.seq++
	seq := m.ac.seq
	m.relayout()
	m.refresh()

	cl := m.cl
	return func() tea.Msg {
		// @ is for file attachments only; sessions are reached via /sessions
		// (or ^R). Over-fetch, then keep just files (windowed by acPopup).
		items, err := cl.Resources(q, 12)
		if err != nil {
			return acResultMsg{seq: seq, items: nil}
		}
		files := make([]client.Resource, 0, len(items))
		for _, it := range items {
			if it.Type == "file" {
				files = append(files, it)
			}
		}
		if len(files) > 6 {
			files = files[:6]
		}
		return acResultMsg{seq: seq, items: files}
	}
}

// acceptCompletion inserts the highlighted item into the input at the caret.
func (m *Model) acceptCompletion() {
	if len(m.ac.items) == 0 {
		m.closeAC()
		return
	}
	item := m.ac.items[m.ac.sel]
	id := collapse(item.ID)
	if m.ac.mode == acCmd {
		m.ta.SetValue(id + " ")
		m.ta.CursorEnd()
		m.closeAC()
		return
	}
	val := m.ta.Value()
	caret := m.composerCaretByte()
	prefix := val[:caret]
	if idx, ok := refStart(prefix); ok {
		m.ta.SetValue(val[:idx] + id + " " + val[caret:])
		m.ta.CursorEnd()
	}
	m.closeAC()
}

// closeAC dismisses the completion popup and restores the layout.
func (m *Model) closeAC() {
	if !m.ac.open && m.ac.items == nil {
		return
	}
	m.ac = autocomplete{seq: m.ac.seq}
	m.relayout()
	m.refresh()
}

// dismissChrome closes the topmost composer-level overlay that ESC should
// fold before it reaches cancel-turn: a skill chip, ^E details, an opened
// reasoning block or step, or a trailing help card. Dedicated routers
// (palette, drawer, find, @, queue, stats, approval) run first.
func (m *Model) dismissChrome() (bool, tea.Cmd) {
	if m.skillSuggest != nil {
		return true, m.answerSuggestion("skip")
	}
	if m.expandAll {
		m.expandAll = false
		m.invalidateAllMsgBlocks()
		for i := range m.msgs {
			for j := range m.msgs[i].steps {
				clearStepBlockCache(&m.msgs[i].steps[j])
			}
		}
		m.refresh()
		return true, nil
	}
	for i := len(m.msgs) - 1; i >= 0; i-- {
		for j := len(m.msgs[i].items) - 1; j >= 0; j-- {
			if m.msgs[i].items[j].foldable() && m.msgs[i].items[j].open {
				m.msgs[i].items[j].open = false
				m.invalidateMsgBlock(i)
				m.refresh()
				return true, nil
			}
		}
	}
	for i := len(m.msgs) - 1; i >= 0; i-- {
		for j := len(m.msgs[i].steps) - 1; j >= 0; j-- {
			if m.msgs[i].steps[j].clearAgentFocus() {
				clearStepBlockCache(&m.msgs[i].steps[j])
				m.invalidateMsgBlock(i)
				m.refresh()
				return true, nil
			}
		}
	}
	for i := len(m.msgs) - 1; i >= 0; i-- {
		for j := len(m.msgs[i].steps) - 1; j >= 0; j-- {
			if m.msgs[i].steps[j].expanded {
				m.msgs[i].steps[j].expanded = false
				clearStepBlockCache(&m.msgs[i].steps[j])
				m.invalidateMsgBlock(i)
				m.refresh()
				return true, nil
			}
		}
	}
	if n := len(m.msgs); n > 0 && isEphemeralCard(m.msgs[n-1]) {
		m.msgs = m.msgs[:n-1]
		m.resetMsgBlocks()
		m.refresh()
		return true, nil
	}
	return false, nil
}

// isEphemeralCard reports a local help card that ESC should pop.
func isEphemeralCard(msg message) bool {
	if !msg.raw {
		return false
	}
	return strings.Contains(msg.content, "⬡ help")
}
