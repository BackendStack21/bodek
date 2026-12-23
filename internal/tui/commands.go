package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/BackendStack21/bodek/internal/client"
)

// command is a slash command typed in the input as "/name [args]".
type command struct {
	name string
	desc string
	run  func(m *Model, args string) tea.Cmd
}

// commandOffered gates discoverability (slash popup + /help). A command
// with no gate is always offered; /copy-session-id stays hidden until a
// session actually exists — the connect-time session frame stamps an id
// before any prompt, and that placeholder must not be copied.
func commandOffered(m *Model, c command) bool {
	if c.name == "copy-session-id" {
		return m.sessionLive
	}
	return true
}

// slashCommands is the registry. Keeping it a function keeps the closures
// simple and avoids package-init ordering concerns.
func slashCommands() []command {
	return []command{
		{"help", "show available commands", func(m *Model, _ string) tea.Cmd {
			m.showHelp()
			return nil
		}},
		{"clear", "clear the conversation", func(m *Model, _ string) tea.Cmd {
			// Same gate as ^L, and idle-only: a mid-turn wipe would drop the
			// view out from under the streaming turn.
			if m.busy {
				return m.transientNoteCmd("can't clear while a turn runs — esc cancels it first")
			}
			return m.armConfirm(confirmClear, "the conversation")
		}},
		{"new", "start a fresh session (the old one stays resumable)", func(m *Model, _ string) tea.Cmd {
			// Idle-only like /clear, plus the connection-scoped state a
			// forced redial would destroy: pending approvals die with the
			// socket, and queued prompts belong to THIS conversation.
			if m.busy {
				return m.transientNoteCmd("can't start a new session while a turn runs — esc cancels it first")
			}
			if len(m.approvals) > 0 {
				return m.transientNoteCmd("answer the pending approval first — it dies with the connection")
			}
			if len(m.queue) > 0 {
				return m.transientNoteCmd("drain the prompt queue first (/queue or ctrl+q)")
			}
			return m.startFreshSession()
		}},
		{"copy", "copy the last reply to the clipboard", func(m *Model, _ string) tea.Cmd {
			return m.copyLastReply()
		}},
		{"copy-session-id", "copy this session's id — resume with --session <id>", func(m *Model, _ string) tea.Cmd {
			return m.copySessionID()
		}},
		{"export", "save the session transcript — /export [md|json]", runExport},
		{"theme", "switch the color theme — /theme [name]", runTheme},
		{"verbosity", "noise dial — /verbosity [quiet|normal|detailed]", func(m *Model, args string) tea.Cmd {
			switch strings.ToLower(strings.TrimSpace(args)) {
			case "quiet", "normal", "detailed", "verbose":
				return m.setVerbosity(verbosityFrom(args))
			case "":
				return m.cycleVerbosity()
			default:
				return m.dialNote("verbosity: pick quiet, normal, or detailed")
			}
		}},
		{"retry", "re-send the last prompt (alt+r)", func(m *Model, _ string) tea.Cmd {
			return m.retryLast()
		}},
		{"queue", "manage queued prompts — priority, delete, send now", func(m *Model, _ string) tea.Cmd {
			return m.openQueue()
		}},
		{"stats", "session metrics, speed & context gauge", func(m *Model, _ string) tea.Cmd {
			return m.openStats()
		}},
		{"sessions", "browse & resume saved sessions", func(m *Model, _ string) tea.Cmd {
			return m.openSessions()
		}},
		{"server", "cockpit — server, link, budget & session", func(m *Model, _ string) tea.Cmd {
			return m.openCockpit()
		}},
		{"runs", "headless runs & remote approvals", func(m *Model, _ string) tea.Cmd {
			return m.openRuns()
		}},
		{"run", "start a headless run — /run <prompt>", func(m *Model, args string) tea.Cmd {
			return m.startHeadlessRun(args)
		}},
		{"events", "runtime event feed", func(m *Model, _ string) tea.Cmd {
			return m.openEvents()
		}},
		{"jobs", "background jobs — status, output & stop", func(m *Model, _ string) tea.Cmd {
			return m.openJobs()
		}},
		{"plan", "structured task plan of this session", func(m *Model, _ string) tea.Cmd {
			return m.openPlan()
		}},
		{"memory", "facts, pending episodes, consolidate", func(m *Model, _ string) tea.Cmd {
			return m.openMemory()
		}},
		{"skills", "skill provenance & promote", func(m *Model, _ string) tea.Cmd {
			return m.openSkills()
		}},
		{"tools", "tool registry & MCP servers", func(m *Model, _ string) tea.Cmd {
			return m.openTools()
		}},
		{"mcp", "MCP servers — /mcp [name] jumps to one", func(m *Model, args string) tea.Cmd {
			m.mcpJump = true
			m.mcpFocus = strings.TrimSpace(args)
			return m.openTools()
		}},
		{"config", "server config, usage & connections", func(m *Model, _ string) tea.Cmd {
			return m.openConfig()
		}},
		{"model", "switch model — /model [name]", func(m *Model, args string) tea.Cmd {
			if args != "" {
				m.applyModelChoice(args)
				m.refresh()
				return m.transientNoteCmd("model set to " + m.model + " (applies next turn)")
			}
			return m.openModels()
		}},
		{"thinking", "reasoning depth — /thinking [level]", func(m *Model, args string) tea.Cmd {
			if args != "" {
				return m.setThinking(args)
			}
			return m.openThinking()
		}},
		{"cancel", "cancel the running turn", func(m *Model, _ string) tea.Cmd {
			return m.cancelRun()
		}},
		{"stop", "stop one sub-agent — /stop <SA#>", func(m *Model, args string) tea.Cmd {
			return m.stopByLabel(args)
		}},
		{"agents", "sub-agent registry — c stop · o jump (live poll)", func(m *Model, _ string) tea.Cmd {
			return m.openAgents()
		}},
		{"attach", "stage a file for the next prompt — /attach <path>", func(m *Model, args string) tea.Cmd {
			cmd := m.attachFile(args)
			m.refresh() // the outcome note (staged or why not) must paint now
			return cmd
		}},
		{"unattach", "drop staged files — /unattach [name]", func(m *Model, args string) tea.Cmd {
			cmd := m.unattachFile(args)
			m.refresh()
			return cmd
		}},
		{"quit", "exit bodek", func(m *Model, _ string) tea.Cmd {
			m.quitting = true
			m.persistLocal()
			return tea.Quit
		}},
	}
}

// commandPrefix reports the command token when the input is a line-initial
// slash command still being typed (a leading "/" with no whitespace yet).
func commandPrefix(s string) (string, bool) {
	if !strings.HasPrefix(s, "/") {
		return "", false
	}
	body := s[1:]
	if strings.ContainsAny(body, " \t\n") {
		return "", false
	}
	return body, true
}

// runCommandLine parses and dispatches a full "/name args" line.
func (m *Model) runCommandLine(text string) tea.Cmd {
	body := strings.TrimPrefix(text, "/")
	name, args := body, ""
	if i := strings.IndexAny(body, " \t"); i >= 0 {
		name, args = body[:i], strings.TrimSpace(body[i+1:])
	}
	return m.runCommand(name, args)
}

// runCommand finds and executes a command by name, resetting the input.
// An unknown name keeps the draft: it may be a prompt that starts with a
// path (/etc/hosts …) or a typo worth fixing in place.
func (m *Model) runCommand(name, args string) tea.Cmd {
	m.closeAC()
	for _, c := range slashCommands() {
		if c.name == name {
			m.ta.Reset()
			m.syncComposer()
			return c.run(m, args)
		}
	}
	m.refresh()
	return m.transientNoteCmd("unknown command: /" + name + " — try /help")
}

// runSelectedCommand executes the command highlighted in the popup. With
// no matches (a typo like /sesions), the typed line still dispatches —
// enter must always do something, and the unknown-command note teaches.
func (m *Model) runSelectedCommand() tea.Cmd {
	if len(m.ac.items) == 0 {
		if m.ac.mode == acCmd {
			if text := strings.TrimSpace(m.ta.Value()); strings.HasPrefix(text, "/") {
				return m.runCommandLine(text)
			}
		}
		m.closeAC()
		return nil
	}
	name := strings.TrimPrefix(m.ac.items[m.ac.sel].ID, "/")
	return m.runCommand(name, "")
}

// openCmdAC populates the popup with commands matching the typed prefix.
func (m *Model) openCmdAC(query string) {
	var items []client.Resource
	exact := false
	for _, c := range slashCommands() {
		if !commandOffered(m, c) {
			continue
		}
		if strings.HasPrefix(c.name, query) {
			item := client.Resource{
				ID: "/" + c.name, Type: "command", Label: "/" + c.name, Detail: c.desc,
			}
			if c.name == query {
				// An exact name leads, so /run + ⏎ never runs /runs.
				items = append([]client.Resource{item}, items...)
				exact = true
				continue
			}
			items = append(items, item)
		}
	}
	if exact && query != m.ac.query {
		m.ac.sel = 0 // typing the full name selects it
	}
	m.ac.open = true
	m.ac.loading = false
	m.ac.mode = acCmd
	m.ac.query = query
	m.ac.items = items
	m.ac.seq++ // invalidate any in-flight @-search result
	if m.ac.sel >= len(items) {
		m.ac.sel = 0
	}
	m.relayout()
	m.refresh()
}

// themeOptions lists the palettes /theme accepts (aliases included in
// canonicalTheme: light, contrast, black, dark, default).
const themeOptions = "ember-dark · ember-light · high-contrast · obsidian · classic"

// runTheme handles /theme: no argument reports the active palette and the
// options; a name switches at runtime and persists via OnThemeChange.
func runTheme(m *Model, args string) tea.Cmd {
	if args == "" {
		return m.openThemePalette()
	}
	return m.switchTheme(args)
}

// switchTheme swaps the active palette mid-run: every style rebuilds from
// the new palette, the glamour renderer is recreated and finalized
// messages re-render through resize(), and the choice persists so the
// next launch starts there (flag > BODEK_THEME > settings file).
func (m *Model) switchTheme(name string) tea.Cmd {
	canonical, ok := canonicalTheme(name)
	if !ok {
		return m.transientNoteCmd("unknown theme: " + name + " — options: " + themeOptions)
	}
	if canonical == themeName() {
		return m.transientNoteCmd(canonical + " is already the active theme")
	}
	themeOverride = canonical
	m.th = themeFrom(paletteByName(canonical))
	m.ta.FocusedStyle.CursorLine = m.th.taCursorLine
	m.ta.FocusedStyle.Text = m.th.inputText
	m.ta.BlurredStyle.Text = m.th.inputText
	m.ta.FocusedStyle.Placeholder = m.th.inputPlaceholder
	m.ta.BlurredStyle.Placeholder = m.th.inputPlaceholder
	m.logoCache = "" // the banner gradient is palette-dependent
	m.canvasSGRValid = false
	m.canvasReplacer = nil
	m.cardBGValid = false
	m.ruleWidth = 0
	m.glamWrap = -1 // palette changed — force a glamour rebuild on resize
	// Raw cards are point-in-time snapshots and never go through glamour
	// (resize skips them) — the /help card must still follow the palette, so
	// regenerate it in place, preserving transcript position.
	for i := range m.msgs {
		if m.msgs[i].help {
			card := m.buildHelpCard()
			m.msgs[i].content = card
			m.msgs[i].rendered = card
		}
	}
	m.resize(m.width, m.height)
	if m.opts.OnThemeChange != nil {
		if err := m.opts.OnThemeChange(canonical); err != nil {
			return m.transientNoteCmd("theme set to " + canonical + " — not saved: " + sanitize(err.Error()))
		}
	}
	return m.transientNoteCmd("theme set to " + canonical)
}

// showHelp appends a help card listing commands and key bindings. It is
// pre-styled to the brand palette (raw), not glamour's stock dark style.
func (m *Model) showHelp() {
	card := m.buildHelpCard()
	m.msgs = append(m.msgs, message{role: roleAsst, content: card, rendered: card, raw: true, help: true})
	m.refresh()
}

// buildHelpCard renders the /help card against the active theme. It is a
// point-in-time styled snapshot (raw), so switchTheme regenerates every help
// card in the transcript through this builder instead of leaving it on the
// previous palette.
func (m *Model) buildHelpCard() string {
	th := m.th
	// Same framed-card contract as the composer, palette, and drawer: the
	// box spans the terminal and the rule fills the inner text column.
	innerW := m.cardInner()
	rule := "\n" + th.rule.Render(strings.Repeat("─", innerW))

	var b strings.Builder
	b.WriteString(th.acTitle.Render("⬡ help"))
	b.WriteString(rule)
	b.WriteString("\n" + th.statsLabel.Render("commands"))
	const cmdW = 10 // longest name is "/thinking"
	for _, c := range slashCommands() {
		if !commandOffered(m, c) {
			continue
		}
		b.WriteString("\n" + th.tipKey.Render(padRight("/"+c.name, cmdW)) + " " + th.tipText.Render(c.desc))
	}
	b.WriteString(rule)
	b.WriteString("\n" + m.helpKeyBlock(innerW))

	card := th.acBox.Width(m.cardWidth()).Render(b.String())
	return card
}

// helpKeyW clears the widest chord in the key table (alt+↑↓).
const helpKeyW = 8

// helpColMin is the terminal width at which the key groups sit side by side;
// narrower terminals keep one column.
const helpColMin = 100

// helpColGap separates the two key columns.
const helpColGap = 4

// helpGroup is one titled section of the /help key table.
type helpGroup struct {
	title string
	rows  [][2]string
}

// helpKeyGroups is the /help key table, grouped by intent. Every binding must
// stay on the card; grouping and column placement only decide where it sits.
func helpKeyGroups() []helpGroup {
	return []helpGroup{
		{"compose", [][2]string{
			{"⏎", "send · queue mid-turn · run a /command"},
			{"⇧⏎", "newline in the input"},
			{"@", "attach files"},
			{"^P^N", "recall prompts"},
			{"alt+r", "re-send the last prompt (/retry)"},
		}},
		{"navigate", [][2]string{
			{"↑↓", "scroll the transcript"},
			{"alt+↑↓", "jump to the previous/next turn"},
			{"Pg↑↓", "page the transcript"},
			{"^G", "jump to the latest output"},
			{"^F", "fold/unfold the latest turn card"},
			{"wheel", "scroll · click a reply to copy · tool rows & turn heads"},
			{"drag", "select text — copied on release · double-click a word · triple a line"},
			{"click a link", "confirm, then ⏎ opens it in the browser · c copies it"},
		}},
		{"inspect & copy", [][2]string{
			{"alt+y", "copy the focused surface (reply, step, or reasoning)"},
			{"alt+i", "copy the inspected tool invocation"},
			{"alt+m", "mark a copy span · alt+y yanks from the mark"},
			{"^Y", "copy the latest reply"},
			{"↑↓ (inspecting)", "focus the previous/next item"},
			{"^E", "toggle details (reasoning + tool invocation/result)"},
			{"alt+f", "find in the transcript"},
		}},
		{"session", [][2]string{
			{"^R", "browse & resume sessions"},
			{"^Q", "unfold the queue strip (full manager: /queue)"},
			{"^O", "switch model"},
			{"^T", "cycle reasoning depth"},
			{"^S", "stop the running sub-agent"},
			{"^X", "arm turn cancellation from any state (y confirms)"},
			{"^L", "clear the conversation"},
			{"/server", "cockpit — server, link, budget, session"},
		}},
		{"general", [][2]string{
			{"^K", "command palette"},
			{"esc", "close overlay · cancel the running turn (y confirms)"},
			{"F1", "this help card"},
			{"^C", "quit"},
		}},
	}
}

// helpKeyBlock lays the key groups out inside innerW columns: one column
// below helpColMin, two side by side at or above it.
func (m *Model) helpKeyBlock(innerW int) string {
	th := m.th
	groups := helpKeyGroups()
	if m.termWidth() < helpColMin {
		return renderHelpGroups(th, groups, innerW)
	}
	colW := (innerW - helpColGap) / 2
	left := lipgloss.NewStyle().Width(colW).Render(
		renderHelpGroups(th, []helpGroup{groups[0], groups[1], groups[4]}, colW))
	right := renderHelpGroups(th, groups[2:4], colW)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, strings.Repeat(" ", helpColGap), right)
}

// renderHelpGroups stacks the groups in one column of w cells: a muted title
// per group, then its bindings, with a blank line between groups.
func renderHelpGroups(th theme, groups []helpGroup, w int) string {
	var lines []string
	for i, g := range groups {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, th.statsLabel.Render(g.title))
		for _, r := range g.rows {
			lines = append(lines, helpRowLines(th, r, w)...)
		}
	}
	return strings.Join(lines, "\n")
}

// helpRowLines renders one binding within w cells. Long descriptions wrap
// under the description column, so no row is cut or pushed past its column.
func helpRowLines(th theme, row [2]string, w int) []string {
	dw := w - helpKeyW - 1
	if dw < 12 {
		dw = 12
	}
	wrapped := strings.Split(lipgloss.NewStyle().Width(dw).Render(row[1]), "\n")
	out := make([]string, 0, len(wrapped))
	for i, line := range wrapped {
		line = strings.TrimRight(line, " ")
		if i == 0 {
			out = append(out, th.tipKey.Render(padRight(row[0], helpKeyW))+" "+th.tipText.Render(line))
			continue
		}
		out = append(out, strings.Repeat(" ", helpKeyW+1)+th.tipText.Render(line))
	}
	return out
}

// runExport saves the current session transcript next to the user —
// /export [md|json], markdown by default. The server renders the document;
// the write is local, owner-only, and never overwrites.
func runExport(m *Model, arg string) tea.Cmd {
	format := strings.ToLower(strings.TrimSpace(arg))
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "json" {
		return m.transientNoteCmd("unknown format '" + format + "' — usage: /export [md|json]")
	}
	if m.sessionID == "" || m.cl == nil {
		return m.transientNoteCmd("nothing to export yet — no session")
	}
	cl := m.cl
	id := m.sessionID
	token := m.tokens.Get(id)
	return func() tea.Msg {
		_, eff, err := cl.SessionDetail(id, token)
		if err != nil {
			return sessionExportedMsg{id: id, err: err}
		}
		data, err := cl.ExportSession(id, eff, format)
		if err != nil {
			return sessionExportedMsg{id: id, err: err}
		}
		path, err := writeExport(".", id, format, data)
		if err != nil {
			return sessionExportedMsg{id: id, err: err}
		}
		return sessionExportedMsg{id: id, path: path}
	}
}

// showStats opens the session dashboard as a bottom sheet — the same
// chrome /sessions and /queue use — so /stats is not a transcript card.
func (m *Model) showStats() {
	_ = m.openStats()
}

// statsBody renders the session dashboard content without a frame — the
// /stats sheet wraps it in the drawer box.
func (m *Model) statsBody() string { return m.sessionBlock(false, 0) }

// sessionBlock renders the frameless session dashboard. In cockpit mode the
// values align to valueCol (the cockpit's shared value column), and the
// sandbox row goes: the header and the server card already carry it, and a
// lone row between two rules read as padding.
func (m *Model) sessionBlock(cockpit bool, valueCol int) string {
	th := m.th
	// Same inner column as every other framed card.
	innerW := m.cardInner()

	// A labelled row: an accent-tinted glyph, a muted word, then the value.
	type row struct {
		glyph string
		style lipgloss.Style
		label string
		value string
	}
	var rows []row

	if len(m.turnStats) > 0 {
		var sumLat, peakLat float64
		var lastRate float64
		var lastKind string
		var lastCallDur int64
		var sumRate, peakRate float64
		var rateN int
		var sumTTFT, peakTTFT int64
		var ttftN int
		var sumLLM int64
		thinkN := 0
		for _, t := range m.turnStats {
			sumLat += t.latency
			if t.latency > peakLat {
				peakLat = t.latency
			}
			if t.thought {
				thinkN++
			}
			if t.tokPerSec > 0 {
				sumRate += t.tokPerSec
				rateN++
				if t.tokPerSec > peakRate {
					peakRate = t.tokPerSec
				}
				lastRate = t.tokPerSec
				lastKind = t.tokPerSecKind
				lastCallDur = t.callDurMs
			}
			if t.ttftMs > 0 {
				sumTTFT += t.ttftMs
				ttftN++
				if t.ttftMs > peakTTFT {
					peakTTFT = t.ttftMs
				}
			}
			sumLLM += t.llmDurMs
		}
		mean := sumLat / float64(len(m.turnStats))

		ctxVal := th.statsValue.Render(human(m.winCtxTok))
		if m.maxContext > 0 {
			bar, raw := m.ctxFillRatio()
			ctxVal = th.statsValue.Render(human(m.winCtxTok)+"/"+humanCtx(m.maxContext)) +
				"  " + m.gaugeColor(bar).Render(gaugeGlyph(bar)) +
				" " + th.statsDim.Render(fmt.Sprintf("%d%%", int(raw*100+0.5)))
		}

		latVal := th.statsValue.Render(fmt.Sprintf("%.1fs", mean))
		if peakLat > mean+0.05 {
			latVal += th.statsDim.Render(fmt.Sprintf("  · slowest %.1fs", peakLat))
		}

		think := m.thinking
		if think == "" {
			think = "inherit"
		}
		// Budget the (sanitized) model id so the " · think …" suffix and the
		// label gutter still fit the content column without wrapping.
		suffix := " · think " + think
		modelBudget := innerW - 11 - lipgloss.Width(suffix)
		if modelBudget < 8 {
			modelBudget = 8
		}
		modelID := truncate(collapse(orDash(m.model)), modelBudget)

		rows = []row{
			{"⌂", th.statCtx, "context", ctxVal},
			{"↳", th.statCtx, "output", th.statsValue.Render(human(m.sessOutTok))},
			{"↻", th.statsLabel, "turns", th.statsValue.Render(fmt.Sprintf("%d", len(m.turnStats)))},
			{"⚒", th.statTool, "tools", th.statsValue.Render(fmt.Sprintf("%d", m.toolTotal))},
			{"⚡", th.statTime, "latency", latVal},
			{"✳", th.statThink, "thinking", th.statsValue.Render(fmt.Sprintf("%d of %d turns", thinkN, len(m.turnStats)))},
			{"◷", th.statsLabel, "active", th.statsValue.Render(formatDuration(time.Since(m.sessionStart)))},
			{"⬡", th.statThink, "model", th.statsValue.Render(modelID) + th.statsDim.Render(" · think "+think)},
		}

		var perf []row
		if rateN > 0 {
			// Last think-step rate is the headline (WebUI chip); mean/peak
			// are session rollups so mixed generation/e2e turns stay honest.
			speedVal := th.statsValue.Render(formatTokPerSec(lastRate))
			switch lastKind {
			case client.TokPerSecGeneration:
				speedVal += th.statsDim.Render("  · generation")
			case client.TokPerSecE2E:
				speedVal += th.statsDim.Render("  · e2e")
			}
			if rateN > 1 {
				meanRate := sumRate / float64(rateN)
				if meanRate+0.05 < lastRate || meanRate > lastRate+0.05 {
					speedVal += th.statsDim.Render("  · mean " + formatTokPerSec(meanRate))
				}
			}
			if peakRate > lastRate+0.05 {
				speedVal += th.statsDim.Render("  · peak " + formatTokPerSec(peakRate))
			}
			if lastCallDur > 0 {
				speedVal += th.statsDim.Render("  · " + formatStepDur(time.Duration(lastCallDur)*time.Millisecond) + " call")
			}
			perf = append(perf, row{"↗", th.statTime, "speed", speedVal})
		}
		if ttftN > 0 {
			meanMs := sumTTFT / int64(ttftN)
			ttftVal := th.statsValue.Render(formatStepDur(time.Duration(meanMs) * time.Millisecond))
			if peakTTFT > meanMs {
				ttftVal += th.statsDim.Render("  · slowest " + formatStepDur(time.Duration(peakTTFT)*time.Millisecond))
			}
			perf = append(perf, row{"⤷", th.statTime, "ttft", ttftVal})
		}
		if sumLLM > 0 {
			perf = append(perf, row{"Σ", th.statTime, "llm", th.statsValue.Render(formatStepDur(time.Duration(sumLLM) * time.Millisecond))})
		}
		if len(perf) > 0 {
			rows = slices.Insert(rows, 5, perf...)
		}

		// Session cost from cumulative session tokens — correct across
		// reconnect/resume where turnStats would be incomplete. The server's
		// effective_prices apply when the model matches its configuration;
		// otherwise the client-side twin resolves it. Hidden unless odek has
		// both token prices configured.
		if inPrice, outPrice := m.prices(); inPrice > 0 && outPrice > 0 {
			costVal := th.statsValue.Render(formatUSD(costUSD(m.sessCtxTok, m.sessOutTok, inPrice, outPrice) + m.subCostTotal()))
			if m.limits.MaxCostUSD > 0 {
				costVal += th.statsDim.Render("  · cap " + formatUSD(m.limits.MaxCostUSD))
			}
			rows = slices.Insert(rows, 2, row{"$", th.statCtx, "cost", costVal})
		}

		// Provider cache activity across turns — only when any was reported.
		var cacheW, cacheR, cacheC int
		for _, t := range m.turnStats {
			cacheW += t.cacheWrite
			cacheR += t.cacheRead
			cacheC += t.cachedTok
		}
		if cacheW > 0 || cacheR > 0 || cacheC > 0 {
			cacheVal := th.statsValue.Render(fmt.Sprintf("%s w · %s r", human(cacheW), human(cacheR)))
			if cacheC > 0 {
				cacheVal += th.statsDim.Render(fmt.Sprintf(" · %s prefix", human(cacheC)))
			}
			rows = append(rows, row{"⛁", th.statCtx, "cache", cacheVal})
		}

		// Server link from the latest heartbeat snapshot — RTT, uptime, and
		// the live connection count. Hidden when no snapshot has arrived yet.
		if m.rtt > 0 || m.srvConns > 0 {
			link := th.statsValue.Render(fmt.Sprintf("%s rtt", formatStepDur(m.rtt)))
			if m.srvUptime > 0 {
				link += th.statsDim.Render(fmt.Sprintf(" · up %s", formatDuration(m.srvUptime)))
			}
			if m.srvConns > 0 {
				link += th.statsDim.Render(fmt.Sprintf(" · %d ws", m.srvConns))
			}
			if m.serverStream {
				link += th.statsDim.Render(" · » stream")
			}
			rows = append(rows, row{"⇄", th.statsLabel, "link", link})
		}
	}

	// The engine version lives here now — the header dropped its odek
	// segment — and it renders even before the first turn: knowing the
	// engine build is a fresh-attach question, not a session-rollup one.
	if m.odekVersion != "" {
		rows = append(rows, row{"⬢", th.statsLabel, "engine", th.statsValue.Render(m.odekVersion)})
	}
	// Live rate while a turn streams: the sealed rows below only exist
	// after done, but the cockpit is the rate's home now — the header
	// dropped its chip, so an open sheet must not go blind mid-turn.
	if m.busy && m.tokPerSec > 0 {
		live := th.statsValue.Render(formatTokPerSec(m.tokPerSec)) + th.statsDim.Render("  · live")
		rows = append(rows, row{"↗", th.statTime, "speed", live})
	}

	// Align values into a column just past the widest label.
	gutter := 0
	for _, r := range rows {
		if w := lipgloss.Width(r.glyph + " " + r.label); w > gutter {
			gutter = w
		}
	}
	gutter++ // one space before the value column
	if cockpit && gutter < valueCol {
		gutter = valueCol
	}

	var b strings.Builder
	if m.panel != panelStats {
		title := th.acTitle.Render("⬡ session")
		if id := shortID(m.sessionID); id != "" {
			title += " " + th.statsDim.Render(id)
		}
		b.WriteString(title)
		b.WriteString("\n" + th.rule.Render(strings.Repeat("─", innerW)))
	}

	if len(rows) == 0 {
		b.WriteString("\n" + th.statsDim.Render("no turns yet — ask odek something"))
	} else {
		for _, r := range rows {
			styled := r.style.Render(r.glyph) + " " + th.statsLabel.Render(r.label)
			pad := gutter - lipgloss.Width(r.glyph+" "+r.label)
			if pad < 1 {
				pad = 1
			}
			b.WriteString("\n" + styled + strings.Repeat(" ", pad) + r.value)
		}
		if cockpit {
			// No second rule and no sandbox badge: only the start time,
			// when known, trails the rows.
			if !m.sessionStart.IsZero() {
				b.WriteString("\n" + th.statsDim.Render("started "+ago(m.sessionStart)))
			}
		} else {
			idline := m.sandboxBadge()
			if !m.sessionStart.IsZero() {
				idline += th.statsDim.Render(" · started " + ago(m.sessionStart))
			}
			b.WriteString("\n" + th.rule.Render(strings.Repeat("─", innerW)))
			b.WriteString("\n" + idline)
		}
	}

	return b.String()
}
