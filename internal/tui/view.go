package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/BackendStack21/bodek/internal/client"
)

// View composes the full screen: header, scrollable transcript (plus the
// drawer sheet when a tab is open), the busy status line, the approval
// card above a live composer, and footer.
func (m *Model) View() string {
	if !m.ready {
		return "\n  starting bodek…"
	}
	if m.plain {
		return m.plainView()
	}
	return m.paintCanvas(m.linkOverlay(m.screenSelection(m.compose())))
}

// compose lays out the screen without the selection and link-window layers
// (a screen-space selection reads its text back from this).
func (m *Model) compose() string {
	body := m.transcriptView()
	if m.panel != panelNone && m.drawerFullBleed() {
		body = m.renderPanel(m.width, max(1, m.drawerAvail()))
	} else if m.panel != panelNone {
		body += "\n" + m.renderPanel(m.width, m.drawerSheetHeight())
	} else if m.popover {
		body = m.popoverView(m.width, m.vp.Height)
	}
	parts := []string{m.header(), body}
	if sl := m.statusLine(); sl != "" {
		parts = append(parts, sl)
	}
	if s := m.queueStripView(); s != "" {
		parts = append(parts, s)
	}
	parts = append(parts, m.inputArea(), m.footer())
	return strings.Join(parts, "\n")
}

// plainView composes linear mode's bottom chrome: status line, capped
// panel/popover, input, footer. The transcript itself lives in the
// terminal's scrollback, printed line-by-line as events arrive (plain.go).
func (m *Model) plainView() string {
	var parts []string
	if sl := m.statusLine(); sl != "" {
		parts = append(parts, sl)
	}
	if m.panel != panelNone {
		parts = append(parts, m.renderPanel(m.width, plainPanelMax))
	} else if m.popover {
		parts = append(parts, m.popoverView(m.width, plainPanelMax))
	}
	if s := m.queueStripView(); s != "" {
		parts = append(parts, s)
	}
	parts = append(parts, m.inputArea(), m.footer())
	return strings.Join(parts, "\n")
}

// ── header ────────────────────────────────────────────────────────────────
func (m *Model) header() string {
	th := m.th
	// The logo gradient is width-independent, so render it once and cache it
	// instead of re-interpolating every frame.
	if m.logoCache == "" {
		m.logoCache = th.logo.Render(gradient("⬡ bodek", th.grad[0], th.grad[1]))
	}
	logoBare := m.logoCache
	logo := logoBare
	// bodek's own version rides next to the logo; bare numbers get a v prefix
	// to match the "odek vX.Y.Z" segment. Dropped first under width pressure
	// so model name and context gauge survive on 80–110 col terminals.
	if v := m.bodekVersion; v != "" {
		if v[0] >= '0' && v[0] <= '9' {
			v = "v" + v
		}
		logo += " " + th.headerMeta.Render(v)
	}

	modelName := collapse(m.model)
	if modelName == "" {
		modelName = "default"
	}
	if m.serverStream {
		modelName = "» " + modelName
	}

	sep := th.headerMeta.Render(" · ")
	head := logo + "  "
	tail := ""
	if label := thinkingHeaderLabel(m.thinking); label != "" {
		tail += sep + th.headerMeta.Render("✳ "+label)
	}
	if inst := m.headerInstruments(); inst != "" {
		tail += sep + th.headerKey.Render(truncate(inst, 28))
	}
	tail += sep + m.sandboxBadge()
	if inPrice, outPrice := m.prices(); inPrice > 0 && outPrice > 0 {
		tail += sep + th.headerKey.Render(formatUSD(costUSD(m.sessCtxTok, m.sessOutTok, inPrice, outPrice)+m.subCostTotal()))
	}
	status := m.statusBadge()
	buildRight := func(gauge string) string {
		right := gauge
		if status != "" { // connection lamp; turn progress rides the status line
			if right != "" {
				right += "  " + status
			} else {
				right = status
			}
		}
		return right
	}

	rightEmptyW := lipgloss.Width(buildRight(""))
	tailW := lipgloss.Width(tail)
	// Shed bodekVersion before squeezing the model name below 12 chars.
	if m.width-lipgloss.Width(head)-tailW-rightEmptyW-1 < 12 {
		head = logoBare + "  "
	}
	headW := lipgloss.Width(head)
	budget := m.width - headW - tailW - rightEmptyW - 1
	if budget < 4 {
		budget = 4
	}
	left := head + th.headerKey.Render(truncate(modelName, budget)) + tail
	leftW := lipgloss.Width(left)

	// Shed gauge detail under width pressure: full gauge → compact glyph+percent
	// → no gauge at all. The final gap clamp only prevents a negative pad.
	right := buildRight(m.ctxGauge(false))
	rightW := lipgloss.Width(right)
	gap := m.width - leftW - rightW
	if gap < 1 {
		right = buildRight(m.ctxGauge(true))
		rightW = lipgloss.Width(right)
		gap = m.width - leftW - rightW
	}
	if gap < 1 {
		right = buildRight("")
		rightW = rightEmptyW
		gap = m.width - leftW - rightW
	}
	if gap < 1 {
		gap = 1
	}
	bar := left + strings.Repeat(" ", gap) + right
	if m.width > 0 && leftW+gap+rightW > m.width {
		bar = m.compactHeader(modelName, status)
	}
	return bar + "\n" + m.rule()
}

// compactHeader reserves safety and connection state before secondary metadata.
// Cropping the completed wide header could hide the connection lamp entirely.
func (m *Model) compactHeader(modelName, status string) string {
	width := max(1, m.width)
	safety := m.sandboxBadge()
	if width < 32 {
		safety = m.th.badgeWarn.Render("▲")
		if m.sandbox {
			safety = m.th.badgeOK.Render("◆") // never reuse ● (reserved for connection lamp)
		}
	}
	right := safety + "  " + status
	rightW := lipgloss.Width(right)
	if gauge := m.ctxGauge(true); gauge != "" && rightW+lipgloss.Width(gauge)+25 <= width {
		right = gauge + "  " + right
		rightW = lipgloss.Width(right)
	}
	if rightW >= width {
		return ansi.Truncate(status, width, "")
	}
	leftBudget := width - rightW - 1
	brand := m.th.logo.Render("⬡ bodek")
	brandW := lipgloss.Width(brand)
	left := brand
	if leftBudget >= brandW+5 {
		left += "  " + m.th.headerKey.Render(truncate(modelName, leftBudget-brandW-2))
	} else {
		left = ansi.Truncate(brand, leftBudget, "")
	}
	return left + strings.Repeat(" ", max(1, width-lipgloss.Width(left)-rightW)) + right
}

// ctxGauge renders the context-window usage indicator for the header right
// cluster: a pressure-tinted fill glyph, a percentage, and (when not compact)
// the used/max fraction. Usage is the parent conversation window
// (windowTokens on odek ≥ v2.3; a delta of pre-v2.3 cumulative
// contextTokens otherwise) — never session spend, which only grows, and
// never charged sub-agent tokens. Returns "" when the model's budget is
// unknown so the header silently keeps its prior shape rather than guessing.
func (m *Model) ctxGauge(compact bool) string {
	if m.maxContext <= 0 {
		return ""
	}
	bar, raw := m.ctxFillRatio()
	pct := fmt.Sprintf("%d%%", int(raw*100+0.5))
	// Color carries state, dim carries magnitude: bar and percent share the
	// pressure tint, raw token counts recede. The "ctx" label anchors the
	// WebUI's documented `ctx ▓▓▓░░ 40%` idiom. The bar saturates at full;
	// the percent stays honest when the observed window exceeds the
	// advertised limit (a stale catalog / last-resort max).
	g := m.th.headerMeta.Render("ctx ") +
		m.gaugeColor(bar).Render(gaugeGlyph(bar)+" "+pct)
	if !compact {
		// used via human(); max via humanCtx() for a tidy whole-k budget.
		g += " " + m.th.headerMeta.Render(human(m.winCtxTok)+"/"+humanCtx(m.maxContext))
	}
	return g
}

// ctxFillRatio is used/max for the header and /stats gauge. Negative
// accounting clamps to 0. The bar saturates at full; the raw ratio is
// left unclamped so an observed window past the advertised limit reads
// as over 100% instead of a contradictory "100%" next to a larger used
// count.
func (m *Model) ctxFillRatio() (bar, raw float64) {
	if m.maxContext <= 0 {
		return 0, 0
	}
	raw = float64(m.winCtxTok) / float64(m.maxContext)
	if raw < 0 {
		return 0, 0
	}
	bar = raw
	if bar > 1 {
		bar = 1
	}
	return bar, raw
}

// gaugeColor tints the fill glyph by context pressure: green under 75%, amber
// to 90%, red above.
func (m *Model) gaugeColor(ratio float64) lipgloss.Style {
	switch {
	case ratio >= 0.90:
		return m.th.gaugeHot
	case ratio >= 0.75:
		return m.th.gaugeWarn
	default:
		return m.th.gaugeOK
	}
}

// sandboxBadge renders the agent's isolation state with the monochrome glyph
// vocabulary (width-stable, unlike emoji): a green ◆ when sandboxed, an amber ▲
// when it has host access. Never a dot — dots are the connection lamp's
// vocabulary (◉ ● ◌ ○), and two green dots in one header read as one signal.
// Shared by the header and the /stats card so the two never drift.
func (m *Model) sandboxBadge() string {
	if m.sandbox {
		return m.th.badgeOK.Render("◆ sandboxed")
	}
	return m.th.badgeWarn.Render("▲ host access")
}

// gaugeGlyph mirrors the gaugeColor bands (0.75 / 0.90) so fill and hue tell
// the same story: open while comfortable, half when warm, full when hot.
// gaugeGlyph renders the context gauge as a five-cell fill bar with
// eighth-block sub-cell precision — the WebUI's documented `ctx ▓▓▓░░ 40%`
// idiom, sharpened: full cells are █, the leading edge rounds to the nearest
// eighth block (▏▎▍▌▋▊▉), the remainder stays ░.
func gaugeGlyph(r float64) string {
	if r < 0 {
		r = 0
	}
	if r > 1 {
		r = 1
	}
	const cells = 5
	v := r * cells
	full := int(v)
	bar := strings.Repeat("█", full)
	if full < cells {
		// eighths rounds the leading cell's fill to the nearest eighth;
		// 0x2588 is █ and each codepoint down to 0x258F (▏) is one eighth
		// lighter. A rounding to 8 lands back on █; a rounding to 0 stays
		// ░ — the cell always renders, five cells total.
		eighths := int((v-float64(full))*8 + 0.5)
		if eighths > 0 {
			bar += string(rune(0x2590 - eighths))
		} else {
			bar += "░"
		}
		bar += strings.Repeat("░", cells-full-1)
	}
	return bar
}

// rule returns the full-width header hairline. It is structure, not brand:
// a quiet hairline keeps amber reserved for the wordmark and focus, and one
// SGR span replaces a per-cell gradient on every frame.
func (m *Model) rule() string {
	w := max(m.width, 1)
	if m.ruleWidth != w || m.ruleCache == "" {
		m.ruleCache = m.th.rule.Render(strings.Repeat("─", w))
		m.ruleWidth = w
	}
	return m.ruleCache
}

// statusBadge is the header's session-state lamp. Turn progress lives on
// the status line above the input; this glyph is connection only. A busy
// turn must still show it — an empty corner was read as a dropped socket.
func (m *Model) statusBadge() string {
	th := m.th
	switch {
	case m.disconn:
		if strings.HasPrefix(m.status, "reconnecting") {
			return th.statusBusy.Render(lampReconnect)
		}
		return th.badgeDanger.Render(lampDown)
	case m.curApproval() != nil:
		return th.statusBusy.Render(lampApproval)
	case m.busy:
		return th.statusReady.Render(lampLive)
	case m.status == "error":
		return th.badgeDanger.Render(lampError)
	default:
		return th.statusReady.Render(lampReady)
	}
}

// statusLine renders the in-flight progress indicator — spinner, a
// context-aware label for the running tool (or the thinking/composing phase),
// and the elapsed timer — on its own row directly above the input box. That
// is right below the user's last message, where the eyes already are after
// submitting a prompt; the header's top-right badge was too far away. Returns
// "" when the row is hidden so it costs no height.
func (m *Model) statusLine() string {
	if !m.statusLineVisible() {
		return ""
	}
	th := m.th
	// a dropped socket is exactly when the reader needs this row —
	// instead of hiding, the status line owns the reconnect state in-place.
	if m.disconn {
		label := "◌ disconnected · ⏎ retry"
		if strings.HasPrefix(m.status, "reconnecting") {
			label = fmt.Sprintf("◌ reconnecting · backoff %ds", int(reconnectBackoff(m.reconnAttempt).Seconds()))
		} else if m.ta.Value() != "" {
			label = "◌ disconnected · alt+r retry"
		}
		row := "  " + th.badgeDanger.Render(label)
		if w := lipgloss.Width(row); w > m.width {
			row = ansi.Truncate(row, max(1, m.width-1), "") + "…"
		}
		return "\n" + row
	}
	var label string
	switch {
	case m.verifying:
		label = "verifying answer"
	case m.lastTool != "":
		// Context-aware message derived from the running tool + its args.
		label = toolProgress(m.lastTool, m.lastArg)
	case m.status == "responding":
		label = "composing"
	default: // thinking / pre-tool — the intent rail owns the words
		label = "reasoning"
	}
	el := ""
	if e := m.elapsed(); e != "" {
		el = th.headerMeta.Render(" · " + e)
	}
	q := ""
	strip := ""
	if s := m.planStripLabel(); s != "" {
		strip = th.acDetail.Render("   ▸ " + s)
	}
	row := "  " + th.spinner.Render(m.sp.View()) + " " + th.statusBusy.Render(label) + el + q + strip
	if w := lipgloss.Width(row); w > m.width {
		row = ansi.Truncate(row, max(1, m.width-1), "") + "…" // shear with a marker, not silently
	}
	return "\n" + row
}

// statusLineVisible reports whether the status line occupies a row, keeping
// View and inputAreaHeight in agreement. While an approval card is up the
// header badge carries the busy state and the row stays hidden; a dropped
// socket instead KEEPS the row — it renders the reconnect state in-place.
func (m *Model) statusLineVisible() bool {
	return (m.busy || m.disconn) && m.curApproval() == nil
}

// ── transcript ──────────────────────────────────────────────────────────
// streamRenderInterval is the coalescing window for high-frequency streaming
// events (tokens, thinking): instead of rebuilding the viewport — which
// re-runs glamour on the streaming tail — per event, they share one rebuild.
const streamRenderInterval = 80 * time.Millisecond

// tailClockInterval coalesces live step duration ticks in the transcript.
// The status-line spinner animates outside the viewport; this lane only
// refreshes running step clocks without rebuilding on every spinner frame.
const tailClockInterval = 250 * time.Millisecond

// reduceMotionClockInterval is the calmer cadence for --reduce-motion:
// transcript clock repaints (head counter, step timers) drop to one per
// 2s so live numbers barely move.
const reduceMotionClockInterval = 2 * time.Second

// tailClockTick resolves the transcript clock lane's interval for the
// current motion mode.
func (m *Model) tailClockTick() time.Duration {
	if m.reduceMotion {
		return reduceMotionClockInterval
	}
	return tailClockInterval
}

// renderFlushMsg fires streamRenderInterval after the first coalesced
// streaming event; a stale seq means a newer flush superseded it.
type renderFlushMsg struct {
	seq int
}

// tailClockFlushMsg fires tailClockInterval after the first coalesced live
// step-clock tick; a stale seq means a newer flush superseded it.
type tailClockFlushMsg struct {
	seq int
}

// queueRender schedules the coalesced streaming-render flush, or returns nil
// when one is already pending (all events since then share that flush).
func (m *Model) queueRender() tea.Cmd {
	if m.renderPending {
		return nil
	}
	m.renderPending = true
	m.renderSeq++
	seq := m.renderSeq
	return tea.Tick(streamRenderInterval, func(time.Time) tea.Msg {
		return renderFlushMsg{seq: seq}
	})
}

// rearmRenderFlush schedules the coalesced flush when renderPending is
// already set but the Tick that armed it was discarded — ingestWireBatch
// drops intermediate handleEvent cmds, so the first fragment's queueRender
// Tick would otherwise never fire.
func (m *Model) rearmRenderFlush() tea.Cmd {
	if !m.renderPending {
		return nil
	}
	seq := m.renderSeq
	return tea.Tick(streamRenderInterval, func(time.Time) tea.Msg {
		return renderFlushMsg{seq: seq}
	})
}

// queueTailClock schedules a coalesced transcript refresh for live step
// clocks while a turn runs.
func (m *Model) queueTailClock() tea.Cmd {
	if !m.busy || m.tailClockPending {
		return nil
	}
	m.tailClockPending = true
	m.tailClockSeq++
	seq := m.tailClockSeq
	return tea.Tick(m.tailClockTick(), func(time.Time) tea.Msg {
		return tailClockFlushMsg{seq: seq}
	})
}

// hasLiveStepClock reports whether the transcript carries a live clock to
// tick — the streaming turn-head elapsed counter (even while odek thinks
// in silence, with no running steps) or a running step's timer.
func (m *Model) hasLiveStepClock() bool {
	i := m.cur()
	if i < 0 || !m.msgs[i].streaming {
		return false
	}
	return true
}

// refreshStreamingReplies glamour-renders open reply segments on the
// coalesced flush so markdown layout stabilizes before the turn seals.
// Segments whose text has not grown since their last render are skipped.
func (m *Model) refreshStreamingReplies() {
	i := m.cur()
	if i < 0 || !m.msgs[i].streaming {
		return
	}
	for j := range m.msgs[i].items {
		it := &m.msgs[i].items[j]
		if it.reply && strings.TrimSpace(it.text) != "" {
			if it.rendered != "" && it.renderedLen == len(it.text) {
				continue
			}
			it.rendered = m.render(it.text)
			it.renderedLen = len(it.text)
		}
	}
}

// refresh rebuilds the viewport content and scrolls to the latest output only
// when the reader is already at the bottom — a run in progress must not yank
// them away from scrollback they are reading.
func (m *Model) refresh() {
	if !m.ready {
		return
	}
	stick := m.vp.AtBottom()
	prefix, tail := m.conversationLines()
	// Fast O(1) skip when the transcript is identical (idle chrome keystrokes,
	// palette/panel navigation, approval countdown ticks).
	if len(m.msgs) > 0 && len(tail) == 0 && m.vpTailEmpty && m.vpPrefixGen == m.convPrefixGen && m.vpContent == "" {
		if (m.pinnedNotice() != "") != m.lastPinnedNotice {
			m.relayout()
			if stick {
				m.vp.GotoBottom()
			}
		}
		return
	}
	m.vpContent, m.vpLines = "", nil
	m.vp.SetSplitLines(prefix, tail)
	m.vpPrefixGen = m.convPrefixGen
	m.vpTailEmpty = len(tail) == 0
	m.reconcileSelection()
	if stick {
		m.vp.GotoBottom()
	}
	if (m.pinnedNotice() != "") != m.lastPinnedNotice {
		m.relayout()
		if stick {
			m.vp.GotoBottom()
		}
	}
}

func (m *Model) conversation() string {
	prefix, tail := m.conversationLines()
	if len(m.msgs) == 0 {
		return strings.Join(tail, "\n")
	}
	if len(tail) == 0 {
		return m.convPrefix
	}
	if len(prefix) == 0 {
		return strings.Join(tail, "\n")
	}
	return m.convPrefix + "\n" + strings.Join(tail, "\n")
}

// conversationLines returns the transcript as (cached prefix lines, streaming
// tail lines) so transcriptVP never copies or re-scans finalized turns on
// streaming flushes.
func (m *Model) conversationLines() (prefix, tailLines []string) {
	if len(m.msgs) == 0 {
		m.stepLineIndex = nil
		m.turnLineIndex = nil
		m.replyLineIndex = nil
		m.msgLineIndex = nil
		return nil, strings.Split(m.home(), "\n")
	}
	tail := len(m.msgs)
	if i := m.cur(); i >= 0 {
		tail = i
	}
	// Hot path: prefix cached, no streaming tail, no notices — zero copies!
	if m.convCount == tail && tail == len(m.msgs) && len(m.notices) == 0 {
		m.msgLineIndex = m.convPrefixMsgs
		m.stepLineIndex = m.convPrefixRefs
		m.turnLineIndex = m.convPrefixTurn
		m.replyLineIndex = m.convPrefixReplies
		return m.convPrefixSlice, nil
	}
	var refs []stepRef
	var turns []stepRef
	var replies []stepRef
	var msgsIdx []stepRef
	collectTurn := func(i, line int) {
		if m.msgs[i].role == roleAsst && !m.msgs[i].raw {
			turns = append(turns, stepRef{msgIdx: i, stepIdx: -1, line: line})
		}
		msgsIdx = append(msgsIdx, stepRef{msgIdx: i, stepIdx: -1, line: line})
	}
	absorbRefs := func(r []stepRef) {
		for _, ref := range r {
			if ref.stepIdx == replyCardIdx {
				replies = append(replies, ref)
			} else {
				refs = append(refs, ref)
			}
		}
	}
	lineOffset := 0
	if m.convCount == tail {
		refs = append(refs, m.convPrefixRefs...)
		turns = append(turns, m.convPrefixTurn...)
		replies = append(replies, m.convPrefixReplies...)
		msgsIdx = append(msgsIdx, m.convPrefixMsgs...)
		if len(m.convPrefixSlice) > 0 {
			lineOffset = m.convPrefixLines + 1
		}
	} else {
		blocks := make([]string, 0, tail)
		for i := 0; i < tail; i++ {
			collectTurn(i, lineOffset)
			c, r := m.msgBlockAt(i, lineOffset)
			blocks = append(blocks, c)
			absorbRefs(r)
			lineOffset += lineCount(c) + 1
		}
		m.convPrefix = strings.Join(blocks, turnSep)
		if m.convPrefix == "" {
			m.convPrefixSlice = nil
			m.convPrefixLines = 0
		} else {
			m.convPrefixSlice = strings.Split(m.convPrefix, "\n")
			m.convPrefixLines = len(m.convPrefixSlice)
		}
		m.convPrefixGen++
		m.convPrefixRefs = refs[:len(refs):len(refs)]
		m.convPrefixTurn = turns[:len(turns):len(turns)]
		m.convPrefixReplies = replies[:len(replies):len(replies)]
		m.convPrefixMsgs = msgsIdx[:len(msgsIdx):len(msgsIdx)]
		m.convCount = tail
		if len(m.convPrefixSlice) > 0 {
			lineOffset = m.convPrefixLines + 1
		}
	}
	var tailBlocks []string
	for i := tail; i < len(m.msgs); i++ {
		if emptyStreamingTurn(m.msgs[i]) {
			continue
		}
		collectTurn(i, lineOffset)
		s, r := m.renderMessage(m.msgs[i], i, lineOffset)
		c := m.clampLines(s)
		tailBlocks = append(tailBlocks, c)
		absorbRefs(r)
		lineOffset += lineCount(c) + 1
	}
	if len(m.notices) > 0 && m.vp.AtBottom() {
		if notes := m.renderNotices(); notes != "" {
			tailBlocks = append(tailBlocks, m.clampLines(notes))
		}
	}
	m.msgLineIndex = msgsIdx
	m.stepLineIndex = refs
	m.turnLineIndex = turns
	m.replyLineIndex = replies
	if len(tailBlocks) == 0 {
		return m.convPrefixSlice, nil
	}
	joinedTail := strings.Join(tailBlocks, turnSep)
	if len(m.convPrefixSlice) > 0 {
		// turnSep between prefix and first tail block adds one blank line.
		tailLines = append([]string{""}, strings.Split(joinedTail, "\n")...)
	} else {
		tailLines = strings.Split(joinedTail, "\n")
	}
	return m.convPrefixSlice, tailLines
}

// turnSep is one blank row between transcript cards — the same gap
// stackTurn puts after ❯ you / ⬡ odek so every section sits evenly.
const turnSep = "\n\n"

// turnHeadGap is the number of rows the assistant identity occupies
// before the body: the ⬡ odek line plus the blank separator.
const turnHeadGap = 2

// stackTurn joins a head with its body parts using turnSep so user
// prompts, assistant work, and sealed stats share one rhythm.
func stackTurn(head string, parts ...string) string {
	var b strings.Builder
	b.WriteString(head)
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		b.WriteString(turnSep)
		b.WriteString(p)
	}
	return b.String()
}

// emptyStreamingTurn reports whether a message is an in-flight assistant
// turn without any visible content yet — no tokens, steps, or revealed
// reasoning (the rail hides in the calm default).
func emptyStreamingTurn(msg message) bool {
	if msg.role != roleAsst || !msg.streaming {
		return false
	}
	if strings.TrimSpace(msg.content) != "" || strings.TrimSpace(msg.thinking) != "" || len(msg.steps) > 0 {
		return false
	}
	for _, it := range msg.items {
		if !it.thinking || strings.TrimSpace(it.text) != "" {
			return false
		}
	}
	return true
}

// heldFrom is the timeline index where a live turn's candidate answer
// starts: the reply segments streamed since the last tool step, exactly the
// range answer_superseded folds. odek can still re-ask the model for them
// (completion check, verification retry), so they paint only once they are
// final — a step lands after them (they were a progress note), they arrived
// as bulk text or verification passed (committed), or the turn seals. A
// reply is never shown, folded, and re-streamed. len(items) when nothing
// is held, including on engines that never supersede (paintLive).
func heldFrom(msg *message) int {
	if !msg.streaming || msg.paintLive {
		return len(msg.items)
	}
	return max(candidateStart(msg), msg.committed)
}

// paintedContent is msg.content without the held candidate answer — what
// the transcript shows, and so what copy hands out.
func paintedContent(msg *message) string {
	hold := heldFrom(msg)
	if hold >= len(msg.items) {
		return msg.content
	}
	return joinReplies(msg.items[:hold])
}

func (m *Model) renderMessage(msg message, msgIdx, lineOffset int) (string, []stepRef) {
	th := m.th
	// Pre-styled cards (e.g. /stats) render verbatim — no label, no bar, and
	// never re-rendered through glamour.
	if msg.raw {
		return msg.content, nil
	}
	switch msg.role {
	case roleUser:
		label := th.userLabel.Render("❯ you")
		if !msg.sentAt.IsZero() {
			label += th.acDetail.Render(" · " + ago(msg.sentAt))
		}
		// Indent user prompt body by 2 spaces (paste-clean, no border bar)
		// so ❯ you / ⬡ odek stand cleanly in column 0.
		body := msg.content
		if w := m.vp.Width - 2; w > 0 {
			body = ansi.Wrap(body, w, "")
		}
		lines := strings.Split(body, "\n")
		for i, ln := range lines {
			if ln != "" {
				lines[i] = "  " + th.userBar.Render(ln)
			}
		}
		return stackTurn(label, strings.Join(lines, "\n")), nil

	case roleNote:
		return th.sysBar.Width(m.cardSpan()).Render(msg.content), nil

	default: // assistant
		// The head is identity (and a coding receipt when one exists).
		// Sealed telemetry sits under the reply so a long stat row does
		// not crowd "⬡ odek".
		label := th.asstLabel.Render("⬡ odek")
		if msg.systemWake {
			// Server-initiated wake (background-job completion): the marker
			// is the card's identity.
			label += th.asstLabel.Render(" · wake")
		}
		if msg.failed {
			// (F4) a failed run marks the head — the flag is model-owned
			// state, never wire text — and persists through finalization.
			label += " " + th.badgeDanger.Render(lampError)
		}
		if msg.unverified {
			// odek's verification rejected the shipped answer: the chip
			// replaces the marker odek prepends, so the prose stays clean.
			label += " " + th.badgeDanger.Render("✗ unverified")
		}
		rec := formatReceipt(m.receiptFor(msgIdx, msg))
		tallyShown := false
		if msg.collapsed && !msg.streaming {
			// (A2) Sealed-turn tally on a folded head: 'N tools · M agents · Ts' in
			// the right margin. The folded summary already carries the receipt,
			// so keep the head clear for the tally.
			if tal := foldTally(msg); tal != "" {
				room := m.vp.Width - lipgloss.Width(label) - 1
				if lipgloss.Width(tal) <= room {
					label += strings.Repeat(" ", room-lipgloss.Width(tal)+1) + th.statsDim.Render(tal)
					tallyShown = true
				}
			}
		}
		if !tallyShown && rec != "" {
			room := m.vp.Width - lipgloss.Width(label) - 4
			if room > 8 {
				label += "  " + th.statsDim.Render(truncate(rec, room))
			}
		}
		if msg.collapsed {
			summary := th.statsDim.Render(m.collapseSummary(msg))
			start := lineOffset + turnHeadGap
			foot := m.turnStatFoot(msg)
			if tallyShown && !m.expandAll {
				foot = ""
			}
			return stackTurn(label, summary, foot), []stepRef{replyRefAt(msgIdx, start, lineCount(summary))}
		}
		// Live turn clock: a streaming head carries the run's elapsed
		// counter at the right edge — the calm default hides the rail and
		// step bodies, so the head is the one live clock in the transcript.
		// Finalized turns drop it; the sealed telemetry row sits under the reply.
		if msg.streaming {
			if e := m.elapsed(); e != "" {
				if w := m.vp.Width - lipgloss.Width(label) - lipgloss.Width(e); w > 0 {
					label += strings.Repeat(" ", w) + th.statTime.Render(e)
				}
			}
		}
		// Resolve the markdown body for messages without timeline replies
		// (hand-built or resumed transcripts): finalized turns show the
		// cached glamour render.
		content := msg.content
		if !msg.streaming && msg.rendered != "" {
			content = msg.rendered
		}
		// Compose the turn body from the chronological timeline: reasoning
		// blocks, tool steps, and reply segments interleaved in arrival
		// order — each think→reply pair renders independently.
		items := msg.items
		if len(items) == 0 {
			// Messages without a timeline (hand-built) fall back to the old
			// fixed order: thinking, steps, then the reply as one card.
			if strings.TrimSpace(msg.thinking) != "" {
				items = append(items, turnItem{thinking: true, text: msg.thinking})
			}
			for i := range msg.steps {
				items = append(items, turnItem{stepIdx: i})
			}
		}
		hold := heldFrom(&msg)
		var lines []string // turn-body rows below the label, in render order
		var refs []stepRef
		prevCard := false    // previous emitted block was an answer card
		var replied []string // reply texts emitted from the timeline
		// addBlock stacks one rendered block onto the body. Work stays
		// tightly packed under the previous work item; any block touching a
		// card is separated by a blank row so each raised card reads as its
		// own unit. The body starts after the head + one blank (turnHeadGap)
		// so ⬡ odek sits the same distance from its first child as messages
		// sit from each other. Returns the row the block starts at.
		addBlock := func(block string, card bool) int {
			if len(lines) > 0 && (card || prevCard) {
				lines = append(lines, "")
			}
			start := lineOffset + turnHeadGap + len(lines)
			lines = append(lines, strings.Split(strings.TrimRight(block, "\n"), "\n")...)
			prevCard = card
			return start
		}
		for it := 0; it < len(items); it++ {
			if items[it].thinking {
				t := strings.TrimSpace(items[it].text)
				if t == "" {
					continue
				}
				// Calm default: reasoning previews paint only on demand — ^E
				// (details) or a deliberate open (click / inspect + Enter). The
				// transcript holds still while odek thinks.
				if !items[it].open && !m.expandAll {
					if m.inspect != nil && m.inspect.msgIdx == msgIdx && m.inspect.itemIdx == it && m.inspect.stepIdx < 0 {
						addBlock(th.asstWork.Render(th.acSel.Render("› reasoning · Enter expand")), false)
					}
					continue
				}
				// Intent rail body: an opened live block holds completed
				// sentences so a fast stream cannot ticker the excerpt; ^E
				// renders the full text.
				var body string
				switch {
				case m.expandAll || items[it].open && !msg.streaming:
					body = t
				case msg.streaming && items[it].dur == 0:
					body = thinkingExcerptLive(t)
				default:
					body = thinkingExcerpt(t)
				}
				focused := m.inspect != nil && m.inspect.msgIdx == msgIdx && m.inspect.itemIdx == it && m.inspect.stepIdx < 0
				addBlock(th.asstWork.Render(m.renderIntentRail(body, it, msg, focused)), false)
				continue
			}
			if items[it].draft {
				if strings.TrimSpace(items[it].text) != "" {
					addBlock(th.asstWork.Render(m.renderDraft(items[it], it, msgIdx)), false)
				}
				continue
			}
			if items[it].reply {
				t := items[it].text
				// Every reply counts — blank and held ones too — so the
				// residual check below matches msg.content exactly and
				// never repaints the blob (held text included) as a card.
				replied = append(replied, t)
				if strings.TrimSpace(t) == "" {
					continue
				}
				if it >= hold {
					continue // candidate answer: paints once final (heldFrom)
				}
				body := items[it].rendered
				if body == "" {
					body = rawReplyBody(t)
				}
				card, n := m.answerCardBody(body)
				start := addBlock(card, true)
				refs = append(refs, replyRefAt(msgIdx, start, n))
				continue
			}
			if items[it].stepIdx < 0 || items[it].stepIdx >= len(msg.steps) {
				continue
			}
			// Parallel unfinished steps render as a swarm band that
			// dissolves once a single leftover remains.
			if run, ok := nextSwarm(items, msg.steps, it, msg.streaming); ok {
				addBlock(th.asstWork.Render(th.statTool.Render(swarmLabel(run, time.Now()))), false)
				for k := run.start; k <= run.end; k++ {
					idx := items[k].stepIdx
					block, stepRefs, _ := m.renderStep(msg.steps[idx], msg.streaming, msgIdx, idx, 0)
					start := addBlock(th.asstWork.Render(block), false)
					refs = append(refs, offsetStepRefs(stepRefs, start)...)
				}
				it = run.end
				continue
			}
			idx := items[it].stepIdx
			block, stepRefs, _ := m.renderStep(msg.steps[idx], msg.streaming, msgIdx, idx, 0)
			start := addBlock(th.asstWork.Render(block), false)
			refs = append(refs, offsetStepRefs(stepRefs, start)...)
		}
		// Residual prose: hand-built messages carry their reply only in
		// msg.content (or msg.rendered) — render it as one trailing card.
		// Live and replayed turns keep the blob in sync with the timeline
		// (appendReply), so the per-cycle cards already carry everything.
		trail := content
		if len(replied) > 0 && msg.content == strings.Join(replied, "\n\n") {
			trail = ""
		}
		if strings.TrimSpace(trail) != "" {
			card, n := m.answerCardBody(trail)
			start := addBlock(card, true)
			refs = append(refs, replyRefAt(msgIdx, start, n))
		}
		if !msg.streaming {
			if rec := swarmVerdict(&msg); rec != "" {
				addBlock(th.asstWork.Render(th.statsDim.Render(rec)), false)
			}
		}
		if foot := m.turnStatFoot(msg); foot != "" {
			addBlock(foot, true) // same blank as a card — even section rhythm
		}
		return stackTurn(label, strings.Join(lines, "\n")), refs
	}
}

// renderDraft paints a superseded draft as one folded row; opening it
// (Enter while inspecting, ^E) shows the draft text dimmed beneath, so the
// replacement answer stays the only card.
func (m *Model) renderDraft(it turnItem, itemIdx, msgIdx int) string {
	th := m.th
	label := "⋯ draft revised · " + draftReasonLabel(it.draftReason)
	sel := m.inspect != nil && m.inspect.msgIdx == msgIdx && m.inspect.itemIdx == itemIdx && m.inspect.stepIdx < 0
	head := th.statsDim.Render(label)
	if sel {
		head = th.acSel.Render("› " + label)
	}
	if !it.open && !m.expandAll {
		if sel {
			head += th.acSel.Render(" · Enter expand")
		}
		return head
	}
	body := ansi.Wrap(strings.TrimSpace(it.text), max(m.cardInner()-5, 8), "")
	rail := th.stepTree.Render("┊  ")
	if sel {
		rail = th.acSel.Render("┃  ")
	}
	var out []string
	out = append(out, head)
	for _, ln := range strings.Split(body, "\n") {
		out = append(out, rail+th.thinkStyle.Render(ln))
	}
	return strings.Join(out, "\n")
}

// rawReplyMargin matches glamour's document margin, so a reply segment
// painted before its first render flush sits in the same column the
// rendered card will — the text never jumps sideways when markdown lands.
const rawReplyMargin = "  "

// rawReplyBody indents a not-yet-rendered reply to glamour's margin.
func rawReplyBody(t string) string {
	lines := strings.Split(t, "\n")
	for i, ln := range lines {
		if ln != "" {
			lines[i] = rawReplyMargin + ln
		}
	}
	return strings.Join(lines, "\n")
}

// answerCardBody styles one reply segment as its raised card — the
// deliverable of a think→reply cycle, visually distinct from the dimmed,
// indented work around it. Glamour wraps at vp-6, so the card's padding
// still fits; high-contrast skips the surface entirely. Returns the styled
// card and its line count.
func (m *Model) answerCardBody(body string) (string, int) {
	// lipgloss GetBackground returns NoColor{}, never nil, so the empty
	// surface (high-contrast) is detected by value — profile-independent,
	// unlike the rendered SGR, which is also empty in low-color profiles.
	if _, none := m.th.answerCard.GetBackground().(lipgloss.NoColor); none {
		return body, lineCount(body)
	}
	// Glamour resets styling after each span; without re-asserting the
	// surface after every reset, the text would sit on the terminal's own
	// background instead of the card.
	if !m.cardBGValid {
		m.cardBG = surfaceSGR(m.th.answerCard)
		m.cardBGValid = true
	}
	card := m.th.answerCard.Width(m.cardSpan())
	styled := card.Render(weaveSurface(body, m.cardBG))
	return styled, lineCount(styled)
}

// collapseSummary describes what a folded turn card hides, so the collapsed
// form stays informative: steps, reasoning, and a reply preview.
func (m *Model) collapseSummary(msg message) string {
	if rec := formatReceipt(scanReceipt(msg)); rec != "" {
		return "⋯ " + rec
	}
	if rec := swarmVerdict(&msg); rec != "" {
		return "⋯ " + rec
	}
	parts := []string{"⋯ collapsed"}
	if n := len(msg.steps); n > 0 {
		plural := "steps"
		if n == 1 {
			plural = "step"
		}
		// Compact dot tally (· per step, ✗ failed) rides the numeric count —
		// the count stays for screen readers / copy, the dots for scanning.
		parts = append(parts, fmt.Sprintf("%d tool %s · %s", n, plural, stepTally(msg)))
	}
	if strings.TrimSpace(msg.thinking) != "" {
		parts = append(parts, "reasoning")
	}
	if c := strings.TrimSpace(msg.content); c != "" {
		parts = append(parts, "reply: "+truncate(collapse(c), 60))
	}
	return strings.Join(parts, " · ")
}

// stepTallyMax caps the collapsed dot tally's width: 23 glyphs plus the
// ellipsis head that stands for the steps cut off the front.
const stepTallyMax = 24

// stepTally renders the collapsed-turn dot tally — one glyph per step, ✗ for
// failed steps, · otherwise. Model-owned constants, sanitized like every
// other rendered string; long turns keep the tail and lead with ….
func stepTally(msg message) string {
	n := len(msg.steps)
	if n == 0 {
		return ""
	}
	var b strings.Builder
	steps := msg.steps
	if n > stepTallyMax {
		b.WriteString("…")
		steps = steps[n-(stepTallyMax-1):]
	}
	for i := range steps {
		if steps[i].isErr {
			b.WriteString("✗")
		} else {
			b.WriteString("·")
		}
	}
	return sanitize(b.String())
}

// foldTally builds the sealed-turn head tally 'N tools · M agents · T':
// N counts the chronological tool steps on items[], M the sub-agent
// children across steps, and T the sealed duration — the sum of per-step
// durs (parallel steps make wall time under-report the work). '<1s' when
// the total is under a second; empty pieces stay off the string, and a
// zero-step turn yields no tool segment at all.
func foldTally(msg message) string {
	n := 0
	for _, it := range msg.items {
		if it.isStep() {
			n++
		}
	}
	if n == 0 {
		return "" // a reply-only turn keeps a quiet head
	}
	agents := 0
	var total time.Duration
	for i := range msg.steps {
		agents += len(msg.steps[i].agents)
		total += msg.steps[i].dur
	}
	parts := []string{plural(n, "tool", "tools")}
	if agents > 0 {
		plural := "agents"
		if agents == 1 {
			plural = "agent"
		}
		parts = append(parts, fmt.Sprintf("%d %s", agents, plural))
	}
	d := "<1s"
	if total >= time.Second {
		d = formatDuration(total)
	}
	if total > 0 {
		parts = append(parts, d) // resumed history (all durs 0) shows none
	}
	return strings.Join(parts, " · ")
}

// outputRowAccent reports whether the new-output row carries its busy
// accent (scroll style). Reduced motion keeps the steady dim render —
// color pulses are exactly what the mode strips.
func (m *Model) outputRowAccent() bool {
	return m.busy && !m.reduceMotion
}

// renderIntentRail paints a reasoning block as a whispered plan: a continuous
// left rail on every wrapped line, the excerpt (or full text when opened),
// and a meta line (highlighted when focused in inspect mode).
func (m *Model) renderIntentRail(body string, itemIdx int, msg message, focused bool) string {
	th := m.th
	w := max(m.vp.Width-6, 8)
	var it turnItem
	if itemIdx >= 0 && itemIdx < len(msg.items) {
		it = msg.items[itemIdx]
	}
	rail := th.stepTree.Render("┊  ")
	if focused {
		rail = th.acSel.Render("┃  ")
	}
	var lines []string
	for _, ln := range strings.Split(body, "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		for _, seg := range strings.Split(ansi.Wrap(ln, w, ""), "\n") {
			lines = append(lines, rail+th.thinkStyle.Render(seg))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	meta := "thinking"
	if d := thinkingDur(it, msg.streaming); d > 0 {
		meta += " · " + formatStepDur(d)
	}
	if n := thinkingBeats(msg); n > 1 {
		meta += fmt.Sprintf(" · beat %d/%d", thinkingBeatIndex(msg, itemIdx), n)
	}
	if focused {
		lines = append(lines, th.acSel.Render("› "+meta))
	} else {
		lines = append(lines, th.statsDim.Render(meta))
	}
	return strings.Join(lines, "\n")
}

// lineCount returns the number of newline-terminated lines in a rendered block.
func lineCount(s string) int {
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "\n") {
		return strings.Count(s, "\n")
	}
	return strings.Count(s, "\n") + 1
}

// clampLines hard-clamps every line of a rendered block to the viewport
// width. Renderers wrap to their own budgets; this is the backstop that
// keeps a logical line from ever physically wrapping, so lineCount stays
// the source of truth for the click/scroll hit-test indices below the block.
// Per-line truncate — never pad — so the line count is strictly preserved.
func (m *Model) clampLines(s string) string {
	maxW := m.vp.Width
	if s == "" || maxW < 1 {
		return s
	}
	// Zero-allocation scan: only allocate a builder if a line actually needs
	// tab expansion or width truncation. Since valid UTF-8 display width is
	// always <= byte length, short lines without tabs skip lipgloss.Width.
	var b strings.Builder
	modified := false
	pos := 0
	for pos <= len(s) {
		end := strings.IndexByte(s[pos:], '\n')
		var ln string
		if end < 0 {
			ln = s[pos:]
		} else {
			ln = s[pos : pos+end]
		}
		out := ln
		changed := false
		if strings.IndexByte(out, '\t') >= 0 {
			out = strings.ReplaceAll(out, "\t", "    ")
			changed = true
		}
		if len(out) > maxW {
			if isASCIIPrintable(out) {
				out = out[:maxW]
				changed = true
			} else if lipgloss.Width(out) > maxW {
				out = ansi.Truncate(out, maxW, "")
				changed = true
			}
		}
		if changed && !modified {
			b.Grow(len(s))
			b.WriteString(s[:pos])
			modified = true
		}
		if modified {
			b.WriteString(out)
			if end >= 0 {
				b.WriteByte('\n')
			}
		}
		if end < 0 {
			break
		}
		pos += end + 1
	}
	if !modified {
		return s
	}
	return b.String()
}

// turnStatFoot is the right-aligned sealed telemetry row under a finalized
// assistant reply. Empty while the turn is still streaming.
func (m *Model) turnStatFoot(msg message) string {
	if msg.stats == nil || msg.streaming {
		return ""
	}
	if m.expandAll {
		return m.alignTurnStat(m.statLine(*msg.stats))
	}
	ts := *msg.stats
	outcome := "✓ done"
	if msg.unverified {
		outcome = "✗ unverified"
	}
	if msg.failed {
		outcome = "✗ failed"
	}
	var restParts []string
	if ts.wall > 0 {
		restParts = append(restParts, formatDuration(ts.wall))
	} else if ts.latency > 0 {
		restParts = append(restParts, fmt.Sprintf("%.1fs", ts.latency))
	}
	if ts.toolCount > 0 {
		restParts = append(restParts, plural(ts.toolCount, "tool", "tools"))
	}
	if inPrice, outPrice := m.prices(); inPrice > 0 && outPrice > 0 {
		restParts = append(restParts, formatUSD(costUSD(ts.ctxTok, ts.outTok, inPrice, outPrice)))
	}
	if msg.failed || msg.unverified {
		line := m.th.badgeDanger.Render(outcome)
		if len(restParts) > 0 {
			line += m.th.statsDim.Render(" · " + strings.Join(restParts, " · "))
		}
		return m.alignTurnStat(ansi.Truncate(line, max(1, m.vp.Width-2), "…"))
	}
	parts := append([]string{outcome}, restParts...)
	return m.alignTurnStat(m.th.statsDim.Render(truncate(strings.Join(parts, " · "), m.vp.Width-2)))
}

func (m *Model) alignTurnStat(line string) string {
	return strings.Repeat(" ", max(0, m.vp.Width-lipgloss.Width(line))) + line
}

// statSeg is one telemetry segment of the turn foot; drop orders which
// segments shed first under width pressure (higher goes sooner).
type statSeg struct {
	text string
	drop int
}

// statSegments builds the per-turn telemetry: latency, tokens, tok/s,
// tools, cache activity, cost, thinking marker. Segments self-suppress when
// empty.
func (m *Model) statSegments(ts turnStats) []statSeg {
	th := m.th
	var segs []statSeg
	add := func(text string, drop int) {
		if text != "" {
			segs = append(segs, statSeg{text, drop})
		}
	}

	// latency — always present
	add(th.statTime.Render("⚡")+th.statLine.Render(" "+fmt.Sprintf("%.1fs", ts.latency)), 0)
	// wall-clock lives on the /stats card — the head stays quiet
	// context + output tokens — always present
	add(th.statCtx.Render("⌂")+th.statLine.Render(" "+human(ts.ctxTok)), 0)
	add(th.statCtx.Render("↳")+th.statLine.Render(" "+human(ts.outTok)), 0)
	// last think-step tok/s — this-call fields only; omitted when unknown
	if s := formatTokPerSec(ts.tokPerSec); s != "" {
		add(th.statTime.Render("↗")+th.statLine.Render(" "+s), 2)
	}
	// tools — count plus the deduped glyph cluster
	if ts.toolCount > 0 {
		tools := th.statTool.Render("⚒") + th.statLine.Render(" "+fmt.Sprintf("%d", ts.toolCount))
		if len(ts.toolGlyphs) > 0 {
			tools += th.statGlyph.Render(" " + strings.Join(ts.toolGlyphs, ""))
		}
		add(tools, 1)
	}
	// provider cache activity as one total — the breakdown lives on the
	// stats card; the head reports scale, not bookkeeping.
	if total := ts.cacheWrite + ts.cacheRead + ts.cachedTok; total > 0 {
		add(th.statCtx.Render("⛁")+th.statLine.Render(" "+human(total)), 2)
	}
	// turn cost — only when odek has token prices configured (both must be
	// non-zero, mirroring odek's own cost-enforcement gate)
	if inPrice, outPrice := m.prices(); inPrice > 0 && outPrice > 0 {
		add(th.statCtx.Render("$")+th.statLine.Render(" "+formatUSD(costUSD(ts.ctxTok, ts.outTok, inPrice, outPrice))), 2)
	}
	// thinking marker — no value
	if ts.thought {
		add(th.statThink.Render("✳"), 2)
	}
	return segs
}

// joinStatSegs assembles segments with separators, dropping droppable
// segments in priority order until the line fits limit columns, then
// clamping. Pure layout helper for the turn foot and any statline use.
func (m *Model) joinStatSegs(segs []statSeg, limit int) string {
	th := m.th
	sep := th.statSep.Render(" · ")
	render := func(keep []statSeg) string {
		parts := make([]string, len(keep))
		for i, s := range keep {
			parts[i] = s.text
		}
		return strings.Join(parts, sep)
	}

	line := render(segs)
	// Under width pressure, drop droppable segments in priority order: tools
	// (1), then cost/cache/thinking (2), then wall-clock (3). drop==0 stays.
	for _, maxDrop := range []int{1, 2, 3} {
		if limit > 0 && lipgloss.Width(line) <= limit {
			break
		}
		kept := segs[:0:0]
		for _, s := range segs {
			if s.drop == 0 || s.drop > maxDrop {
				kept = append(kept, s)
			}
		}
		line = render(kept)
	}
	// Final guarantee: the non-droppable essentials can still exceed a tiny
	// viewport, so clamp ANSI-safely (a no-op when the line already fits).
	if limit > 0 && lipgloss.Width(line) > limit {
		line = lipgloss.NewStyle().MaxWidth(limit).Render(line)
	}
	return line
}

// statLine renders the telemetry row for a finalized turn.
func (m *Model) statLine(ts turnStats) string {
	return m.joinStatSegs(m.statSegments(ts), m.vp.Width-2)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func offsetStepRefs(refs []stepRef, start int) []stepRef {
	out := make([]stepRef, len(refs))
	for i, r := range refs {
		r.line += start
		if r.end != 0 {
			r.end += start
		}
		out[i] = r
	}
	return out
}

// replyRefAt builds an answer-card hit box covering n rendered lines
// starting at start (inclusive).
func replyRefAt(msgIdx, start, n int) stepRef {
	if n < 1 {
		n = 1
	}
	return stepRef{msgIdx: msgIdx, stepIdx: replyCardIdx, line: start, end: start + n - 1}
}

// renderStep renders one tool step: live progress + clock while it runs,
// and the invocation plus retained result on expand.
// Sub-agent steps always paint a chip strip; a focused chip opens the
// mini-card. Returns the block, hit refs (head + chips), and line count.
func (m *Model) renderStep(s step, streaming bool, msgIdx, stepIdx, startLine int) (string, []stepRef, int) {
	th := m.th
	detailBudget := max(m.vp.Width-8, 4)
	expanded := s.expanded || m.expandAll
	if msgIdx >= 0 && stepIdx >= 0 && msgIdx < len(m.msgs) && stepIdx < len(m.msgs[msgIdx].steps) {
		st := &m.msgs[msgIdx].steps[stepIdx]
		if stepBlockCacheValid(s, st, m, expanded) {
			refs := offsetStepRefs(st.blockRefs, startLine)
			return st.blockCache, refs, lineCount(st.blockCache)
		}
	}
	// One status-bearing glyph per row: a clean finish shows the tool's own
	// icon, a failure replaces it with ✗ (shape, not only color), and live
	// and pending share a static ▸ — the status line is the only spinner,
	// so a fast tool swarm cannot strobe the transcript.
	glyph := toolGlyph(s.name)
	var icon string
	switch {
	case s.done && s.isErr:
		glyph = "✗"
		icon = th.stepErr.Render(glyph)
	case s.done:
		icon = th.toolIcon.Render(glyph)
	default:
		glyph = "▸"
		icon = th.stepRun.Render(glyph)
	}
	chevGlyph := "▶"
	if expanded {
		chevGlyph = "▼"
	}
	focused := m.inspect != nil && m.inspect.msgIdx == msgIdx && m.inspect.stepIdx == stepIdx
	chevron := th.acDetail.Render(chevGlyph)
	if focused {
		chevron = th.acSel.Render(chevGlyph)
	}
	right := ""
	live := !s.done && streaming
	if s.done {
		right = stepHeadSuffixFor(s.name, s.arg, s.result, s.isErr, th)
		// The sealed duration keeps the live clock's slot — “how long did
		// this tool take” survives completion instead of vanishing with
		// the running timer. Resumed history (dur 0) shows none.
		if s.dur > 0 {
			d := th.statTime.Render(formatStepDur(s.dur))
			if right != "" {
				right += th.statsDim.Render(" · ") + d
			} else {
				right = d
			}
		}
	} else if live && !s.started.IsZero() {
		if d := time.Since(s.started); d >= 50*time.Millisecond {
			right = th.statTime.Render(formatStepDur(d))
		}
	}
	rightW := lipgloss.Width(right)
	pre := chevron + " " + icon + " "
	chips := s.agentChips()
	nameBudget := max(m.vp.Width-4-rightW-lipgloss.Width(pre)-8, 4)
	var left string
	if live {
		prog := toolProgress(s.name, s.arg)
		left = pre + th.statusBusy.Render(truncate(prog, max(m.vp.Width-4-rightW-lipgloss.Width(pre)-2, 4)))
		if s.subagent {
			if r := agentRollup(&s); r != "" {
				left += th.stepArg.Render(" · " + r)
			}
		}
	} else {
		left = pre + th.stepName.Render(truncate(s.name, nameBudget))
		if s.subagent && len(chips) == 0 {
			left += th.stepArg.Render(" · sub-agent")
		}
		if s.subagent {
			if r := agentRollup(&s); r != "" {
				left += th.stepArg.Render(" · " + r)
			}
		}
		budget := max(m.vp.Width-4-rightW-2, 4)
		if s.arg != "" && len(chips) == 0 {
			left += th.stepArg.Render("  " + truncate(s.arg, budget-lipgloss.Width(chevron+" "+glyph+" "+s.name)-2))
		}
	}
	gap := max(m.vp.Width-4-lipgloss.Width(left)-rightW, 1)
	head := left + strings.Repeat(" ", gap) + right
	lines := []string{head}
	refs := []stepRef{{msgIdx: msgIdx, stepIdx: stepIdx, line: startLine}}

	inner := max(m.cardInner()-2, 8)
	if len(chips) > 0 {
		chipLines, chipRefs := m.renderChipStrip(chips, s.focusedIdx(), inner, msgIdx, stepIdx, startLine+len(lines))
		lines = append(lines, chipLines...)
		refs = append(refs, chipRefs...)
	}

	focus := s.focusedIdx()
	showAll := expanded && focus < 0
	showFocus := focus >= 0
	if s.subagent && (showFocus || showAll || expanded) {
		var details []string
		sectionBreak := 0
		firstSection, nextSection := "agent / result", "invocation"
		if showAll || (expanded && m.expandAll) {
			invocation := invocationDetailLines(s, detailBudget, th)
			focusedParent := m.inspectChrome() && m.inspect.msgIdx == msgIdx && m.inspect.stepIdx == stepIdx
			if focusedParent {
				details = append(details, invocation...)
				sectionBreak = len(details)
				firstSection, nextSection = "invocation", "agent / result"
			}
			for _, a := range s.agents {
				details = append(details, m.agentCardDetails(a, &s, true, detailBudget)...)
			}
			for _, ln := range s.pendingAgentLines() {
				details = append(details, th.stepArg.Render(truncate(ln, detailBudget)))
			}
			if !m.expandAll && focus < 0 {
				for _, lg := range s.logs {
					if strings.TrimSpace(lg) != "" {
						details = append(details, th.stepRes.Render(truncate(sanitize(lg), detailBudget)))
					}
				}
			}
			if s.resultCard != nil {
				details = append(details, agentResultLines(m, s.resultCard, detailBudget)...)
			} else if s.result != "" {
				details = append(details, stepDetail(s.name, s.result, m.vp.Width, th)...)
			}
			if !focusedParent {
				sectionBreak = len(details)
				details = append(details, invocation...)
			}
		} else if showFocus {
			if a := s.cardByIdx(focus); a != nil {
				details = append(details, m.agentCardDetails(a, &s, expanded, detailBudget)...)
				if expanded && s.resultCard != nil && lastFinishedAgent(&s, a) {
					details = append(details, agentResultLines(m, s.resultCard, detailBudget)...)
				}
			} else if focus < len(s.manifest) {
				details = append(details, th.stepArg.Render(truncate(pendingChipLine(focus, s.manifest[focus]), detailBudget)))
			}
		}
		for i, d := range m.toolDetailPage(&s, details, detailBudget, sectionBreak, firstSection, nextSection) {
			conn := "    "
			if i == 0 {
				conn = "  ⎿ "
			}
			lines = append(lines, th.stepTree.Render(conn)+
				lipgloss.NewStyle().MaxWidth(detailBudget).Render(d))
		}
	} else if expanded {
		details := invocationDetailLines(s, detailBudget, th)
		invocationRows := len(details)
		if len(details) > 0 && s.done {
			details = append(details, th.stepArg.Render("result"))
		}
		if s.resultCard != nil {
			details = append(details, agentResultLines(m, s.resultCard, detailBudget)...)
		} else {
			details = append(details, stepDetail(s.name, s.result, m.vp.Width, th)...)
		}
		for i, d := range m.toolDetailPage(&s, details, detailBudget, invocationRows, "invocation", "result") {
			conn := "    "
			if i == 0 {
				conn = "  ⎿ "
			}
			lines = append(lines, th.stepTree.Render(conn)+
				lipgloss.NewStyle().MaxWidth(detailBudget).Render(d))
		}
	}
	if msgIdx >= 0 && msgIdx < len(m.msgs) && stepIdx >= 0 && stepIdx < len(m.msgs[msgIdx].steps) {
		m.msgs[msgIdx].steps[stepIdx].detailOffset = s.detailOffset
	}
	// Calm default: finished steps render head-only — the result body
	// waits behind ^E or a deliberate per-step expand.
	block := strings.Join(lines, "\n")
	if msgIdx >= 0 && stepIdx >= 0 && msgIdx < len(m.msgs) && stepIdx < len(m.msgs[msgIdx].steps) && s.done && !live {
		st := &m.msgs[msgIdx].steps[stepIdx]
		if st.name == s.name && st.done == s.done && st.result == s.result && st.agentSel == s.agentSel {
			st.blockCache = block
			st.blockRefs = refs
			st.blockWidth = m.vp.Width
			st.blockDetailRows = m.toolDetailRows()
			st.blockExpanded = expanded
			st.blockExpandAll = m.expandAll
		}
	}
	return block, refs, len(lines)
}

func lastFinishedAgent(s *step, a *agentCard) bool {
	if a == nil || !a.finished() {
		return false
	}
	for i := len(s.agents) - 1; i >= 0; i-- {
		if s.agents[i].finished() {
			return s.agents[i] == a
		}
	}
	return false
}

func pendingChipLine(idx int, slot taskSlot) string {
	line := fmt.Sprintf("◌ SA%d · pending", idx+1)
	if slot.goal != "" {
		line += " · " + sanitize(slot.goal)
	}
	return line
}

func (m *Model) agentCardDetails(a *agentCard, s *step, expanded bool, budget int) []string {
	th := m.th
	ident := agentIdentityLine(a)
	style := th.stepRes
	if a.failed() {
		style = th.stepErr
	}
	out := []string{style.Render(truncate(ident, budget))}
	if beat := agentBeatLine(a); beat != "" {
		out = append(out, th.stepArg.Render(truncate(beat, budget)))
	}
	if !expanded {
		return out
	}
	for _, art := range a.artifacts {
		al := "⎘ " + sanitize(art.ID)
		if art.Path != "" {
			al += " · " + sanitize(art.Path)
		}
		if art.Bytes > 0 {
			al += fmt.Sprintf(" (%s)", human(int(art.Bytes)))
		}
		out = append(out, th.stepArg.Render(truncate(collapse(al), budget)))
	}
	mine, unscoped := scopedLogs(s.logs, a.idx)
	for _, lg := range append(mine, unscoped...) {
		out = append(out, th.stepRes.Render(truncate(sanitize(lg), budget)))
	}
	return out
}

func (m *Model) renderChipStrip(chips []agentChip, focus, width, msgIdx, stepIdx, startLine int) ([]string, []stepRef) {
	th := m.th
	rows := packChipRows(chips, width)
	var lines []string
	var refs []stepRef
	// asstWork pads 2; the strip itself indents 2 — mouse X is viewport-absolute.
	const xBase = 4
	for _, row := range rows {
		var b strings.Builder
		x := 0
		for i, c := range row {
			if i > 0 {
				b.WriteString("   ")
				x += 3
			}
			cell := truncateChip(c, width-x)
			txt := cell.text()
			w := lipgloss.Width(txt)
			styled := th.stepArg.Render(txt)
			if c.dim {
				styled = th.statsDim.Render(txt) // lost card: muted ✗, distinct from a hard failure
			} else if c.failed {
				styled = th.stepErr.Render(txt)
			} else if !c.pending && c.glyph == "✓" {
				styled = th.stepDone.Render(txt)
			}
			if focus == c.idx {
				styled = th.acSel.Render(txt)
			}
			b.WriteString(styled)
			refs = append(refs, stepRef{
				msgIdx: msgIdx, stepIdx: stepIdx, line: startLine + len(lines),
				agentIdx: c.idx, x0: xBase + x, x1: xBase + x + w,
			})
			x += w
		}
		lines = append(lines, "  "+b.String())
	}
	return lines, refs
}

// resultExcerpt turns sanitized tool output into a compact, blank-stripped
// preview: up to maxResultLines meaningful lines, with a "+N more lines"
// footer when the output runs longer.
func resultExcerpt(result string) []string {
	const maxResultLines = 5
	var out []string
	for _, ln := range strings.Split(result, "\n") {
		if c := collapse(ln); c != "" {
			out = append(out, c)
		}
	}
	if len(out) <= maxResultLines {
		return out
	}
	trimmed := append([]string{}, out[:maxResultLines]...)
	return append(trimmed, fmt.Sprintf("… +%d more lines", len(out)-maxResultLines))
}

func (m *Model) renderNotices() string {
	th := m.th
	now := time.Now()
	// (F5) one visible line: the latest unexpired notice wins and older ones
	// fold into a count — a notice burst must not stack rows over the tail.
	latest := -1
	older := 0
	for i := range m.notices {
		if exp := m.noticeExp[i]; !exp.IsZero() && !now.Before(exp) {
			continue // expired transient, pending the next sweep
		}
		older++
		latest = i
	}
	if latest < 0 {
		return ""
	}
	// Alert-tier notices (errors, disconnects) outrank transients: a newer
	// benign transient never buries a still-live alert — scan back for the
	// latest unexpired alert when the newest entry is transient-tier.
	if latest >= len(m.noticeAlert) || !m.noticeAlert[latest] {
		for i := latest - 1; i >= 0 && i < len(m.noticeAlert); i-- {
			if exp := m.noticeExp[i]; !exp.IsZero() && !now.Before(exp) {
				continue
			}
			if m.noticeAlert[i] {
				latest = i
				break
			}
		}
	}
	line := th.noticeStyle.Render("· " + m.notices[latest])
	if older > 1 {
		line += th.acDetail.Render(fmt.Sprintf("  ⓘ %d notes", older-1))
	}
	return line
}

// pinnedNotice returns the active notice row for fixed chrome whenever the
// reader is scrolled up in history, so turn-jump, mark, queue, and job-exit
// notices are never hidden off-screen below the viewport.
func (m *Model) pinnedNotice() string {
	if len(m.notices) == 0 || m.vp.AtBottom() || len(m.msgs) == 0 {
		return ""
	}
	n := m.renderNotices()
	if n == "" {
		return ""
	}
	return "  " + ansi.Truncate(n, max(1, m.width-2), "…")
}

// ── input / approval area ─────────────────────────────────────────────────
func (m *Model) inputArea() string {
	if m.inspectChrome() {
		label := "reasoning"
		if m.inspect.stepIdx >= 0 {
			s := m.msgs[m.inspect.msgIdx].steps[m.inspect.stepIdx]
			label = sanitize(s.name)
			if s.arg != "" {
				label += " · " + sanitize(s.arg)
			}
		}
		return m.th.footer.Render(truncate("  inspect "+label+" · ↑↓ move · ⏎ toggle · Esc draft", m.width))
	}
	boxStyle := m.th.inputBox
	if m.panel == panelNone && !m.popover && !m.pal.open && !m.find.open && m.curApproval() == nil && m.clarify == nil && !m.qfocus {
		boxStyle = boxStyle.BorderForeground(m.th.scroll.GetForeground())
	}
	box := boxStyle.Width(m.cardWidth()).Render(m.ta.View())
	var above []string
	if m.curApproval() != nil && !m.pal.open {
		above = append(above, m.approvalPanel())
	}
	if m.clarify != nil && !m.pal.open {
		above = append(above, m.clarifyPanel())
	}
	if m.pal.open {
		above = append(above, m.palPopup())
	} else if m.find.open {
		above = append(above, m.findBar())
	} else if m.ac.open {
		above = append(above, m.acPopup())
	}
	if pn := m.pinnedNotice(); pn != "" {
		above = append(above, pn)
	}
	if s := m.shelfView(); s != "" {
		above = append(above, s)
	}
	if len(above) == 0 {
		return box
	}
	return strings.Join(above, "\n") + "\n" + box
}

// acPopup renders the @-reference or / command completion box, windowed to
// acRowLimit so typing / never overflows short terminals.
func (m *Model) acPopup() string {
	th := m.th
	innerW := m.cardInner()

	label, hint := "@ attach file", "  ↑↓ select · ⇥ insert · esc cancel"
	if m.ac.mode == acCmd {
		label, hint = "commands", "  ↑↓ select · ⇥ complete · ⏎ run · esc cancel"
	}
	countStr := ""
	if n := len(m.ac.items); n > 0 {
		countStr = fmt.Sprintf("  %d/%d", m.ac.sel+1, n)
	}
	title := th.acTitle.Render(label)
	if lipgloss.Width(label)+lipgloss.Width(hint)+len(countStr) <= innerW {
		title += th.acDim.Render(hint + countStr)
	} else if countStr != "" && lipgloss.Width(label)+len(countStr) <= innerW {
		title += th.acDim.Render(countStr)
	}

	var rows []string
	switch {
	case m.ac.loading && len(m.ac.items) == 0:
		rows = append(rows, th.acDim.Render(m.sp.View()+" searching…"))
	case len(m.ac.items) == 0:
		noun := "files"
		if m.ac.mode == acCmd {
			noun = "commands"
		}
		rows = append(rows, th.acDim.Render("no matching "+noun))
	default:
		lim := m.acRowLimit()
		start := 0
		items := m.ac.items
		if len(items) > lim {
			start = m.ac.sel - lim/2
			if start < 0 {
				start = 0
			}
			if start+lim > len(items) {
				start = len(items) - lim
			}
			items = items[start : start+lim]
		}
		for i, it := range items {
			// Truncate in plain text first so styled rows never wrap.
			budget := innerW - 4 // prefix(2) + icon(1) + space(1)
			lab := truncate(collapse(it.Label), budget)
			rest := budget - lipgloss.Width(lab)
			det := ""
			if it.Detail != "" && rest > 6 {
				det = th.acDetail.Render(truncate("  "+collapse(it.Detail), rest))
			}
			icon := th.acIcon.Render(resourceGlyph(it.Type))
			prefix, lbl := "  ", th.acItem.Render(lab)
			if start+i == m.ac.sel {
				prefix, lbl = th.acSel.Render("› "), th.acSel.Render(lab)
			}
			rows = append(rows, prefix+icon+" "+lbl+det)
		}
	}
	body := title + "\n" + strings.Join(rows, "\n")
	return th.acBox.Width(m.cardWidth()).Render(body)
}

func (m *Model) approvalPanel() string {
	if m.height < 16 {
		// Compact terminals spend their rows on the command and controls.
		return m.approvalBody()
	}
	box := m.th.apprBox
	if a := m.curApproval(); a != nil && a.Risk == "high" {
		box = m.th.apprBoxHi
	}
	return box.Width(m.cardWidth()).Render(m.approvalBody())
}

// approvalBody builds the panel's inner content: head, the command (one
// collapsed line, or the full wrapped text once expanded via tab), the
// optional description, the selectable options, and the key hints.
// inputAreaHeight counts these lines, so every line must be pre-wrapped to
// fit the box — lipgloss would otherwise reflow them and break layout math.
func (m *Model) approvalBody() string {
	th := m.th
	a := m.curApproval()
	if a == nil {
		return ""
	}
	head := th.apprHead.Render("⚠ approval required")
	if a.Risk == "high" {
		head += th.apprBody.Render(" · ") + th.badgeDanger.Render("HIGH RISK")
	}
	// The queue count lives in the footer alone ("N more queued") — the
	// card head does not repeat it.
	if a.IsOperation {
		head += th.apprBody.Render(" · ") + th.opChip.Render("⚙ operation")
	}
	if a.Untrusted {
		head += th.apprBody.Render(" · ") + th.untrustedTag.Render("⚠ untrusted")
	}
	if secs := m.apprSecondsLeft(); secs > 0 {
		label := fmt.Sprintf("expires in %ds", secs)
		head += th.apprBody.Render(" · ")
		if secs <= approvalUrgentSecs {
			head += th.apprUrgent.Render(label)
		} else {
			head += th.apprBody.Render(label)
		}
	}

	target := a.Command

	budget := max(1, m.cardInner())
	lines := []string{ansi.Truncate(head, budget, "…")}
	action := "Action: " + approvalRiskLabel(a.Risk)
	targetLabel := "Command"
	if a.IsOperation {
		targetLabel = "Resource"
	}
	command := targetLabel + ": " + visibleInvocation(target)
	if target == "" {
		command = targetLabel + " not supplied by odek"
	}
	// A reason that only repeats the tool name or the Action text adds
	// nothing, so its row is dropped.
	reason := ""
	if a.Description != "" {
		if shown := visibleInvocation(a.Description); !approvalReasonRepeats(shown, a.Name, approvalRiskLabel(a.Risk)) {
			reason = shown
		}
	}
	hasCmd := target != ""
	var body []apprLine
	if m.apprExpanded {
		appendWrapped := func(line string, code bool) {
			for _, seg := range strings.Split(ansi.Hardwrap(line, budget, true), "\n") {
				body = append(body, apprLine{text: seg, code: code})
			}
		}
		appendWrapped(command, hasCmd)
		appendWrapped(action, false)
		appendWrapped("Working directory: not supplied by odek", false)
		if reason != "" {
			appendWrapped("Reason: "+reason, false)
		}
		if a.AllowTrust && !a.Friction {
			appendWrapped("Trust: allow "+approvalRiskLabel(a.Risk)+" until this connection ends", false)
		}
	} else {
		preview := strings.ReplaceAll(command, "\n", "↵")
		body = append(body, apprLine{text: truncate(collapse(preview), budget), code: hasCmd})
		body = append(body, apprLine{text: truncate(action, budget)})
		if reason != "" {
			body = append(body, apprLine{text: truncate("Reason: "+collapse(reason), budget)})
		}
	}
	// The in-card action row always takes one more row, so the body gives
	// that row back to keep the card inside the terminal.
	limit := max(1, min(8, m.height-m.desiredComposerHeight()-headerHeight-footerHeight-9))
	if a.Friction {
		limit = max(1, limit-2)
	}
	offset := max(0, min(m.apprOffset, max(0, len(body)-limit)))
	if !m.apprExpanded {
		offset = 0
	}
	m.apprOffset = offset
	end := min(len(body), offset+limit)
	for _, line := range body[offset:end] {
		lines = append(lines, m.renderApprLine(line, budget))
	}
	if len(body) > limit && m.apprExpanded {
		lines = append(lines, th.noticeStyle.Render(ansi.Truncate(fmt.Sprintf("%d–%d/%d · Alt+PgUp/PgDn", offset+1, end, len(body)), budget, "")))
	}
	if a.Friction {
		lines = append(lines, ansi.Truncate(m.frictionHint(), budget, "…"))
		if m.apprEditing {
			typed := strings.NewReplacer("\n", "↵", "\t", "⇥").Replace(sanitize(m.apprTyped))
			lines = append(lines, th.apprKey.Render(ansi.Truncate(typed+"▏", budget, "")))
		}
	}
	lines = append(lines, m.approvalActionRow(a, budget))
	return strings.Join(lines, "\n")
}

// apprLine is one body row of the approval card. When code is set, the
// value after a "Command: " or "Resource: " label paints as code.
type apprLine struct {
	text string
	code bool
}

// renderApprLine paints one pre-wrapped body row, clamped to the card width.
func (m *Model) renderApprLine(l apprLine, budget int) string {
	th := m.th
	text := ansi.Truncate(l.text, budget, "")
	if !l.code {
		return th.apprBody.Render(text)
	}
	for _, label := range []string{"Command: ", "Resource: "} {
		if rest, ok := strings.CutPrefix(text, label); ok {
			return th.apprBody.Render(label) + th.apprCode.Render(rest)
		}
	}
	return th.apprCode.Render(text)
}

// approvalReasonRepeats reports whether a reason only restates the tool name
// or the Action text, compared case-insensitively.
func approvalReasonRepeats(reason, name, action string) bool {
	r := strings.TrimSpace(reason)
	return strings.EqualFold(r, strings.TrimSpace(name)) || strings.EqualFold(r, action)
}

// approvalActionRow lists the decisions at the foot of the card, mirroring the
// footer keys. Trust is dropped first when the row is too wide for the card;
// allow-once and deny always stay. Friction cards show the typed-confirmation
// path, since a bare 'a' only opens the editor there.
func (m *Model) approvalActionRow(a *client.Event, budget int) string {
	th := m.th
	type hint struct{ key, text string }
	var hints []hint
	hasDraft := m.ta.Value() != ""
	switch {
	case a.Friction && m.apprEditing:
		hints = []hint{{"type approve + ⏎", ""}, {"Alt+D", "deny"}}
	case a.Friction:
		if hasDraft {
			hints = []hint{{"Alt+A", "confirm → type approve"}, {"Alt+D", "deny"}}
		} else {
			hints = []hint{{"a", "confirm → type approve"}, {"d", "deny"}}
		}
	default:
		if hasDraft {
			hints = []hint{{"Alt+A", "allow once"}, {"Alt+D", "deny"}}
			if a.AllowTrust {
				hints = append(hints, hint{"Alt+T", "trust class"})
			}
		} else {
			hints = []hint{{"a", "allow once"}, {"d", "deny"}}
			if a.AllowTrust {
				hints = append(hints, hint{"t", "trust class"})
			}
		}
	}
	render := func(hs []hint) string {
		parts := make([]string, 0, len(hs))
		for _, h := range hs {
			part := th.footerKey.Render(h.key)
			if h.text != "" {
				part += th.footer.Render(" " + h.text)
			}
			parts = append(parts, part)
		}
		return strings.Join(parts, th.footer.Render(" · "))
	}
	row := render(hints)
	if len(hints) > 2 && lipgloss.Width(row) > budget {
		row = render(hints[:2])
	}
	return ansi.Truncate(row, budget, "…")
}

// ── footer ────────────────────────────────────────────────────────────────
func (m *Model) hintPair(k, desc string) string {
	if desc == "" {
		return m.th.footerKey.Render(k)
	}
	return m.th.footerKey.Render(k) + m.th.footer.Render(" "+desc)
}

func (m *Model) footer() string {
	return m.footerContent()
}

func (m *Model) footerContent() string {
	th := m.th
	// The quit gate outranks every context — ^C can arm it from panels,
	// overlays, approvals, and the composer alike, so the gate must show
	// wherever that keypress landed.
	if m.confirm == confirmQuit {
		return m.panelFooter(
			th.footerDanger.Render("quit bodek?"),
			th.footerKey.Render("y")+th.footerDanger.Render(" quit"),
			th.footer.Render("any other key cancels"),
		)
	}
	if m.confirm == confirmStopJob {
		return m.panelFooter(
			th.footerDanger.Render("stop this background job?"),
			th.footerKey.Render("y")+th.footerDanger.Render(" stop"),
			th.footer.Render("any other key cancels"),
		)
	}
	if m.confirm == confirmQueueDelete {
		return m.panelFooter(
			th.footerDanger.Render("delete this queued prompt?"),
			th.footerKey.Render("y")+th.footerDanger.Render(" delete"),
			th.footer.Render("any other key cancels"),
		)
	}
	if l := m.link; l != nil {
		if m.linkCopies(l) {
			return m.panelFooter(m.hintPair("⏎", "copy link"), m.hintPair("esc", "cancel"))
		}
		return m.panelFooter(m.hintPair("⏎", "open"), m.hintPair("c", "copy"), m.hintPair("esc", "cancel"))
	}
	if m.pal.open {
		action := "run"
		if m.pal.mode == palModeThemes {
			action = "apply"
		}
		return m.panelFooter(m.hintPair("↑↓", "select"), m.hintPair("⏎", action), m.hintPair("esc", "close"))
	}
	if m.popover {
		return m.panelFooter(m.hintPair("↑↓", "scroll"), m.hintPair("r", "refresh"), m.hintPair("esc", "close"))
	}
	if m.clarify != nil {
		return m.panelFooter(m.hintPair("⏎", "send answer"), m.hintPair("⇧⏎", "newline"), m.hintPair("Pg↑↓", "scroll"))
	}
	if a := m.curApproval(); a != nil {
		if a.Friction && m.apprEditing {
			return m.panelFooter(m.hintPair("approve + ⏎", ""), m.hintPair("Alt+D", "deny"), m.hintPair("esc", "compose"))
		}
		hasDraft := m.ta.Value() != ""
		if m.width < 56 {
			if m.width < 35 {
				if hasDraft {
					return ansi.Truncate("  Alt+A once · Alt+D deny · Tab", max(1, m.width), "")
				}
				return ansi.Truncate("  a once · d deny · Tab", max(1, m.width), "")
			}
			if a.AllowTrust && !a.Friction {
				if hasDraft {
					return ansi.Truncate("  Alt+A once · Alt+D deny · Alt+T trust · Tab", max(1, m.width), "")
				}
				return ansi.Truncate("  a once · d deny · t trust class · Tab", max(1, m.width), "")
			}
			if hasDraft {
				return ansi.Truncate("  Alt+A allow · Alt+D deny · Tab details", max(1, m.width), "")
			}
			return ansi.Truncate("  a allow once · d deny · Tab details", max(1, m.width), "")
		}
		var hints []string
		if hasDraft {
			hints = []string{m.hintPair("Alt+A", "allow once"), m.hintPair("Alt+D", "deny")}
			if a.AllowTrust && !a.Friction {
				hints = append(hints, m.hintPair("Alt+T", "trust class"))
			}
		} else {
			hints = []string{m.hintPair("a", "allow once"), m.hintPair("d", "deny")}
			if a.AllowTrust && !a.Friction {
				hints = append(hints, m.hintPair("t", "trust class"))
			}
		}
		if len(m.approvals) > 1 {
			hints = append(hints, th.footer.Render(fmt.Sprintf("%d queued", len(m.approvals)-1)))
		}
		hints = append(hints, m.hintPair("Tab", "details"))
		return m.panelFooter(hints...)
	}
	if m.disconn {
		if m.status == "server shut down" {
			return ansi.Truncate("  "+th.footer.Render("server shut down · ")+
				th.footerKey.Render("⏎")+th.footer.Render(" fresh instance · ^C to quit"), max(1, m.width), "")
		}
		hints := []string{th.footer.Render("connection closed")}
		if m.opts.Reconnect != nil {
			if m.ta.Value() == "" {
				hints = append(hints, th.footerKey.Render("⏎")+th.footer.Render(" retry"))
			} else {
				hints = append(hints, th.footerKey.Render("alt+r")+th.footer.Render(" retry"))
			}
		}
		hints = append(hints, th.footer.Render("^C to quit"))
		return ansi.Truncate("  "+strings.Join(hints, th.footerSep.Render(" · ")), max(1, m.width), "")
	}
	if m.panel == panelSessions {
		if m.panelEdit == panelEditSearch {
			return m.panelFooter(
				th.footer.Render("type to search (server-side)"),
				th.footerKey.Render("⏎")+th.footer.Render(" apply"),
				th.footerKey.Render("esc")+th.footer.Render(" keep current"),
			)
		}
		if m.panelEdit == panelEditRename {
			return m.panelFooter(
				th.footer.Render("type the new label"),
				th.footerKey.Render("⏎")+th.footer.Render(" rename"),
				th.footerKey.Render("esc")+th.footer.Render(" cancel"),
			)
		}
		if m.confirm == confirmSessionDelete {
			return m.panelFooter(
				th.footerDanger.Render("delete this session?"),
				th.footerKey.Render("y")+th.footerDanger.Render(" delete"),
				th.footer.Render("any other key cancels"),
			)
		}
		hints := []string{
			th.footer.Render("↑↓ select"),
			th.footer.Render("⏎ resume"),
			th.footerKey.Render("/") + th.footer.Render(" search"),
			th.footerKey.Render("p") + th.footer.Render(" pin"),
			th.footerKey.Render("r") + th.footer.Render(" rename"),
			th.footerKey.Render("e") + th.footer.Render(" export md"),
			th.footerKey.Render("E") + th.footer.Render(" json"),
			th.footerDanger.Render("d delete → y confirm"), // two-step by design
		}
		if m.sessHasMore {
			hints = append(hints, th.footerKey.Render("n")+th.footer.Render(" more"))
		}
		hints = append(hints, th.footer.Render("esc close"))
		return m.panelFooter(hints...)
	}
	if m.panel == panelModels {
		return m.panelFooter(
			th.footer.Render("↑↓ select"),
			th.footer.Render("⏎ use"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelThinking {
		return m.panelFooter(
			th.footer.Render("↑↓ select"),
			th.footer.Render("⏎ use"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelRuns {
		if m.panelEdit == panelEditRunApprove {
			return m.panelFooter(
				th.footerDanger.Render("friction approval"),
				th.footer.Render("type 'approve' + ⏎"),
				th.footer.Render("esc cancel"),
			)
		}
		return m.panelFooter(
			th.footer.Render("↑↓ select · ]/[ tabs"),
			th.footerKey.Render("A")+th.footer.Render("pprove"),
			th.footerKey.Render("D")+th.footer.Render("eny"),
			th.footerKey.Render("T")+th.footer.Render("rust"),
			th.footerKey.Render("c")+th.footer.Render(" cancel"),
			th.footerKey.Render("e")+th.footer.Render(" events"),
			th.footerKey.Render("p")+th.footer.Render(" approvals"),
			th.footerKey.Render("r")+th.footer.Render(" refresh"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelAgents {
		if m.confirm == confirmStopAgent {
			return m.panelFooter(
				th.footerDanger.Render("stop this sub-agent?"),
				th.footerKey.Render("y")+th.footerDanger.Render(" stop"),
				th.footer.Render("any other key cancels"),
			)
		}
		if m.panelDetail {
			return m.panelFooter(
				th.footer.Render("↑↓ scroll"),
				th.footer.Render("esc back"),
			)
		}
		return m.panelFooter(
			th.footer.Render("↑↓ select · ⏎ detail · ]/[ tabs"),
			th.footerKey.Render("c")+th.footer.Render(" stop → y confirm"),
			th.footerKey.Render("o")+th.footer.Render(" open in transcript"),
			th.footerKey.Render("r")+th.footer.Render(" refresh · 3s poll"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelEvents {
		filter := "all"
		if m.evRunFilter != "" {
			filter = "run " + shortID(m.evRunFilter)
		} else if m.evSessionFilter {
			filter = "this session"
		}
		return m.panelFooter(
			th.footerKey.Render("f")+th.footer.Render(" filter: "+filter+" · ]/[ tabs"),
			th.footerKey.Render("x")+th.footer.Render(" clear filter"),
			th.footerKey.Render("r")+th.footer.Render(" refresh"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelMemory {
		if m.confirm == confirmFactDelete {
			return m.panelFooter(
				th.footerDanger.Render("delete this fact?"),
				th.footerKey.Render("y")+th.footerDanger.Render(" delete"),
				th.footer.Render("any other key cancels"),
			)
		}
		if m.confirm == confirmEpisodePromote {
			return m.panelFooter(
				th.footerDanger.Render("promote this tainted episode into recallable context?"),
				th.footerKey.Render("y")+th.footerDanger.Render(" promote"),
				th.footer.Render("any other key cancels"),
			)
		}
		if m.confirm == confirmEpisodeDiscard {
			return m.panelFooter(
				th.footerDanger.Render("discard this pending episode?"),
				th.footerKey.Render("y")+th.footerDanger.Render(" discard"),
				th.footer.Render("any other key cancels"),
			)
		}
		if m.panelDetail {
			return m.panelFooter(
				th.footer.Render("↑↓ scroll"),
				th.footerKey.Render("p")+th.footer.Render(" promote episode"),
				th.footer.Render("esc back"),
			)
		}
		return m.panelFooter(
			th.footer.Render("⏎ detail"),
			th.footerKey.Render("a")+th.footer.Render(" add user"),
			th.footerKey.Render("A")+th.footer.Render(" add env"),
			th.footerKey.Render("d")+th.footer.Render(" delete fact → y confirm"),
			th.footerKey.Render("p")+th.footer.Render(" promote episode"),
			th.footerKey.Render("c")+th.footer.Render(" consolidate user"),
			th.footerKey.Render("E")+th.footer.Render(" env"),
			th.footer.Render("]/[ tabs · esc close"),
		)
	}
	if m.panel == panelStats {
		return m.panelFooter(
			th.footer.Render("session metrics"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelJobs {
		if m.panelDetail {
			return m.panelFooter(
				m.hintPair("↑↓", "scroll"),
				m.hintPair("f", "more output"),
				m.hintPair("esc", "back"),
			)
		}
		return m.panelFooter(
			m.hintPair("↑↓", "select"),
			m.hintPair("⏎", "output"),
			m.hintPair("s", "stop"),
			m.hintPair("r", "refresh"),
			th.footer.Render("]/[ tabs"),
			m.hintPair("esc", "close"),
		)
	}
	if m.panel == panelPlan {
		if m.panelDetail {
			return m.panelFooter(m.hintPair("↑↓", "scroll"), m.hintPair("esc", "back"))
		}
		return m.panelFooter(
			m.hintPair("↑↓", "select"),
			m.hintPair("⏎", "detail"),
			m.hintPair("r", "refresh"),
			th.footer.Render("]/[ tabs"),
			m.hintPair("esc", "close"),
		)
	}
	if m.panel == panelQueue {
		return m.panelFooter(
			m.hintPair("↑↓", "select"),
			m.hintPair("←→", "priority"),
			m.hintPair("⏎", "send"),
			m.hintPair("e", "edit"),
			m.hintPair("d", "delete"),
			m.hintPair("esc", "close"),
		)
	}
	if m.panel == panelSkills {
		if m.panelDetail {
			return m.panelFooter(
				th.footer.Render("↑↓ scroll"),
				th.footerKey.Render("p")+th.footer.Render(" promote"),
				th.footerKey.Render("P")+th.footer.Render(" force-promote"),
				th.footer.Render("esc back"),
			)
		}
		return m.panelFooter(
			th.footer.Render("↑↓ select · ⏎ detail · ]/[ tabs"),
			th.footerKey.Render("p")+th.footer.Render(" promote"),
			th.footerKey.Render("P")+th.footer.Render(" force-promote"),
			th.footer.Render("esc close"),
		)
	}
	if m.panel == panelTools {
		if m.panelDetail {
			return m.panelFooter(th.footer.Render("↑↓ scroll · esc back"))
		}
		return m.panelFooter(
			th.footer.Render("↑↓ browse · ⏎ detail · ]/[ tabs · esc close"),
		)
	}
	if m.panel == panelConfig {
		if m.panelEdit == panelEditShutdown {
			return m.panelFooter(
				th.footerDanger.Render("this stops odek serve"),
				th.footerKey.Render("shutdown")+th.footer.Render(" + ⏎"),
				th.footerKey.Render("esc")+th.footer.Render(" cancels"),
			)
		}
		if m.panelDetail {
			return m.panelFooter(th.footer.Render("↑↓ scroll · esc back"))
		}
		return m.panelFooter(
			th.footer.Render("↑↓ browse · ⏎ detail · ]/[ tabs"),
			th.footerKey.Render("d")+th.footer.Render(" kick connection"),
			th.footerKey.Render("S")+th.footerDanger.Render(" shutdown server"),
			th.footerKey.Render("r")+th.footer.Render(" refresh"),
			th.footer.Render("esc close"),
		)
	}
	// The conversation-clear gate rides the composer footer — it is armed
	// outside any panel and must be visible where ^L was pressed.
	if m.confirm == confirmClear || m.confirm == confirmCancel {
		headline := "clear the conversation?"
		action := "clear"
		if m.confirm == confirmCancel {
			headline = "cancel the running turn?"
			action = "cancel"
		}
		return m.panelFooter(
			th.footerDanger.Render(headline),
			th.footerKey.Render("y")+th.footerDanger.Render(" "+action),
			th.footer.Render("any other key cancels"),
		)
	}
	if m.confirm == confirmStopAgent && m.panel == panelNone {
		// ^S arms from the composer — the gate must render where it captured
		// the keyboard, not only inside the agents panel.
		return m.panelFooter(
			th.footerDanger.Render(strings.SplitN(sanitize(m.panelMsg), "?  ", 2)[0]+"?"),
			th.footerKey.Render("y")+th.footerDanger.Render(" stop"),
			th.footer.Render("any other key cancels"),
		)
	}
	if m.qfocus {
		return m.panelFooter(
			m.hintPair("↑↓", "select"),
			m.hintPair("←→", "move"),
			m.hintPair("e", "edit"),
			m.hintPair("d", "delete"),
			m.hintPair("esc", "done"),
		)
	}
	if m.validInspect() {
		if m.inspect.stepIdx >= 0 {
			if m.width < 56 {
				if m.msgs[m.inspect.msgIdx].steps[m.inspect.stepIdx].expanded || m.expandAll {
					return ansi.Truncate("  Alt+I copy · PgUp/Dn page · Esc", max(1, m.width), "")
				}
				return ansi.Truncate("  Alt+I copy · Enter open · Esc", max(1, m.width), "")
			}
			return m.panelFooter(m.hintPair("↑↓", "next"), m.hintPair("⏎", "expand"), m.hintPair("Pg↑↓", "page"), m.hintPair("Alt+I", "copy call"), m.hintPair("esc", "compose"))
		}
		return m.panelFooter(m.hintPair("↑↓", "next"), m.hintPair("⏎", "expand"), m.hintPair("esc", "compose"))
	}
	// The status bar carries no static key cheatsheet (the welcome splash and
	// /help cover that) — only the live run state: a cancel hint while busy on
	// the left, and latency / scroll position on the right.
	var lefts []string
	if m.busy {
		lefts = append(lefts, th.footerKey.Render("^X")+th.footer.Render(" stop"))
	} else if m.status == "error" && m.ta.Value() == "" && m.lastPrompt != "" {
		// A failed turn with an empty input: ⏎ resends the preserved
		// prompt — the same contract the error card states. Hidden while a
		// draft exists so typing is never hijacked by the hint.
		lefts = append(lefts, th.footerKey.Render("⏎")+th.footer.Render(" retry last prompt"))
	}
	// Persistent expandAll indicator — while the global toggle holds every
	// step open, per-step toggles look dead unless the chrome says why.
	if m.expandAll {
		lefts = append(lefts, th.footerKey.Render("▼")+th.footer.Render(" details"))
	}
	// Click / ^Y / alt+y copy ack — footer only, so it stays visible
	// when the reader is up in history.
	if m.copyFlashing() {
		lefts = append(lefts, th.badgeOK.Render("✓")+th.footer.Render(" Copied"))
	}
	// Segments join after the mode name — an idle composer shows the bare
	// name, never a dangling separator.
	left := m.modePrefix()
	if len(lefts) > 0 {
		left += th.footerSep.Render(" · ") + strings.Join(lefts, th.footerSep.Render(" · "))
	}

	var segs []string
	if m.lastLatency > 0 {
		seg := th.statTime.Render("⚡") + th.footer.Render(fmt.Sprintf(" %.1fs", m.lastLatency))
		if n := len(m.turnStats); n > 0 {
			seg += th.footerSep.Render(" · ") + th.statCtx.Render("↳") +
				th.footer.Render(" "+human(m.turnStats[n-1].outTok))
		}
		segs = append(segs, seg)
	}
	if !m.vp.AtBottom() {
		// (F3) One steady row: the indicator never inserts/removes a segment —
		// accent while a run streams fresh output, a dim placeholder otherwise,
		// so the layout never reflows on the toggle.
		seg := ""
		if m.outputRowAccent() {
			seg = th.scroll.Render("↓ new output") + th.footerSep.Render(" · ")
		} else {
			seg = th.footer.Render("↓ new output") + th.footerSep.Render(" · ")
		}
		seg += th.footerKey.Render("PgUp") + th.footer.Render(" more") +
			th.footerSep.Render(" · ") +
			th.footerKey.Render("^G") + th.footer.Render(" latest") +
			th.footerSep.Render(" · ") +
			th.scroll.Render(fmt.Sprintf("↕ %d%%", int(m.vp.ScrollPercent()*100)))
		segs = append(segs, seg)
	}
	// The persistent teaching pair: help and the palette, always one chord away.
	segs = append(segs, th.footerKey.Render("F1")+th.footer.Render(" help · ")+
		th.footerKey.Render("^K")+th.footer.Render(" commands"))
	right := strings.Join(segs, th.footerSep.Render("  ·  ")) + "  "
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		// Keep actionable state instead of letting a long hint rail wrap and
		// steal a transcript row in split-pane terminals.
		right = th.footerKey.Render("F1") + th.footer.Render(" help")
		if !m.vp.AtBottom() {
			right = th.footerKey.Render("^G") + th.footer.Render(" latest")
		}
		left = m.modePrefix()
		if m.busy {
			left = "  " + th.footerKey.Render("^X") + th.footer.Render(" stop")
		}
		if m.expandAll {
			left += th.footerSep.Render(" · ") + th.footer.Render("▼ details")
		}
		if m.copyFlashing() {
			left = "  " + th.badgeOK.Render("✓ Copied")
		}
		budget := max(0, m.width-lipgloss.Width(right)-1)
		left = ansi.Truncate(left, budget, "")
		gap = max(1, m.width-lipgloss.Width(left)-lipgloss.Width(right))
	}
	return ansi.Truncate(left+strings.Repeat(" ", gap)+right, max(1, m.width), "")
}

// panelFooter joins pre-styled hint segments for an open panel (pre-styled so
// destructive hints can carry the danger tint).
func (m *Model) panelFooter(hints ...string) string {
	sep := m.th.footerSep.Render(" · ")
	prefix := m.modePrefix() + sep
	full := prefix + strings.Join(hints, sep)
	if lipgloss.Width(full) <= m.width {
		return full
	}
	if len(hints) == 0 {
		return ansi.Truncate(prefix, max(1, m.width), "")
	}
	// Keep the exit/confirmation instruction visible; fit primary actions
	// before secondary ones. All existing shortcuts remain available.
	last := hints[len(hints)-1]
	out := ""
	for _, hint := range hints[:len(hints)-1] {
		next := hint
		if out != "" {
			next = out + sep + hint
		}
		if lipgloss.Width(prefix+next+sep+last) > m.width {
			continue
		}
		out = next
	}
	if out != "" {
		out += sep
	}
	return ansi.Truncate(prefix+out+last, max(1, m.width), "")
}

// ── small helpers ─────────────────────────────────────────────────────────
// plural renders a count with its noun inflected: plural(1, "match",
// "matches"), plural(3, "approval", "approvals"). Every "%d <noun>" surface
// goes through this so a single hit can never read as "1 matches" again.
func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// wrapText hard-wraps s to n columns by runes, keeping existing line breaks.
// It always returns at least one line, so an empty input still claims its row.
func wrapText(s string, n int) []string {
	if n < 1 {
		n = 1
	}
	var out []string
	for _, ln := range strings.Split(s, "\n") {
		r := []rune(ln)
		if len(r) == 0 {
			out = append(out, "")
			continue
		}
		for len(r) > n {
			out = append(out, string(r[:n]))
			r = r[n:]
		}
		out = append(out, string(r))
	}
	return out
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// formatTokPerSec renders a this-call generation rate. Empty when unknown
// so callers can omit the chip rather than invent a number.
func formatTokPerSec(rate float64) string {
	if rate < 0.05 {
		return ""
	}
	return fmt.Sprintf("%.1f tok/s", rate)
}

// human formats a token count compactly (e.g. 1234 → "1.2k").
func human(n int) string {
	trim := func(s string) string {
		// 420.0k reads as noise — whole values drop the decimal.
		return strings.Replace(strings.Replace(s, ".0k", "k", 1), ".0M", "M", 1)
	}
	switch {
	case n >= 999_500: // promote to M once one-decimal k rounding would reach 1000.0k
		return trim(fmt.Sprintf("%.1fM", float64(n)/1_000_000))
	case n >= 1_000:
		return trim(fmt.Sprintf("%.1fk", float64(n)/1_000))
	default:
		return fmt.Sprintf("%d", n)
	}
}

// costUSD estimates the dollar cost of inTok input and outTok output tokens
// at per-million prices.
func costUSD(inTok, outTok int, inPrice, outPrice float64) float64 {
	return (float64(inTok)*inPrice + float64(outTok)*outPrice) / 1e6
}

// formatUSD renders a dollar amount compactly: cents at $1+, up to four
// decimals below (trailing zeros trimmed, two-decimal floor) so small
// per-turn costs stay visible instead of rounding to $0.00.
func formatUSD(v float64) string {
	if v >= 1 {
		return fmt.Sprintf("$%.2f", v)
	}
	if v <= 0 {
		return "$0"
	}
	s := strings.TrimRight(fmt.Sprintf("%.4f", v), "0")
	if i := strings.IndexByte(s, '.'); len(s)-i < 3 {
		s += strings.Repeat("0", 3-(len(s)-i))
	}
	return "$" + s
}

// humanCtx formats a context-window count to whole-k with no trailing ".0", so
// the gauge fraction stays tidy and aligned (e.g. 48200 → "48k", 128000 →
// "128k", 1_500_000 → "1.5M").
func humanCtx(n int) string {
	switch {
	case n >= 999_500: // promote to M once whole-k rounding would reach 1000k
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%dk", (n+500)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
