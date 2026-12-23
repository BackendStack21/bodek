package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/BackendStack21/bodek/internal/client"
)

// panelMode selects the full-area overlay shown in place of the transcript.
type panelMode int

const (
	panelNone panelMode = iota
	panelSessions
	panelModels
	panelThinking
	panelRuns
	panelEvents
	panelPlan
	panelMemory
	panelSkills
	panelTools
	panelConfig
	panelAgents
	panelJobs
	panelQueue
	panelStats
)

// panelEditMode is the text-entry submode a panel can capture: `/` search in
// the sessions panel, `r` rename.
type panelEditMode int

const (
	panelEditNone panelEditMode = iota
	panelEditSearch
	panelEditRename
)

// confirmKind arms a destructive action: pressing d/x arms it, y confirms,
// any other key disarms. Row deletes never fire on a single keypress —
// the same anti-fatigue discipline as the shutdown death-gate, scaled to
// row scope.
type confirmKind int

const (
	confirmNone confirmKind = iota
	confirmSessionDelete
	confirmFactDelete
	confirmClear
	confirmCancel
	confirmStopAgent
	confirmStopJob
	confirmQueueDelete
	confirmQuit
	confirmEpisodePromote
	confirmEpisodeDiscard
)

// handleConfirmKey resolves an armed delete: y fires it against the
// highlighted row; everything else disarms.
func (m *Model) handleConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	kind := m.confirm
	m.confirm = confirmNone
	m.panelMsg = ""
	switch msg.String() {
	case "y", "Y":
		switch kind {
		case confirmSessionDelete:
			return m, m.deleteSelected()
		case confirmFactDelete:
			return m, m.memDeleteSelected()
		case confirmEpisodePromote:
			return m, m.memPromoteSelected()
		case confirmEpisodeDiscard:
			return m, m.memDiscardSelected()
		case confirmClear:
			// Arming is idle-only, but a wake or remote turn can start
			// while the gate sits armed: wiping it would drop its card and
			// any approval odek is waiting on.
			if m.busy {
				return m, m.transientNoteCmd("a turn started — clear when it ends")
			}
			return m, tea.Batch(m.clearConversation(), m.transientNoteCmd("conversation cleared"))
		case confirmCancel:
			// cancelRun self-guards: if the run settled while the gate sat
			// armed, it degrades to the "nothing to cancel" note.
			return m, m.cancelRun()
		case confirmStopAgent:
			// stopAgent self-guards: a card that settled while the gate sat
			// armed degrades to a notice — the terminal state still comes
			// from subagent_state, never from the ack.
			return m, m.stopAgent(m.stopTarget)
		case confirmStopJob:
			// fireJobStop self-guards: the armed id is captured and cleared
			// here, so a job that finished while the gate sat armed just
			// reports its terminal state from the server.
			return m, m.fireJobStop()
		case confirmQueueDelete:
			// queueDeleteAt self-guards: a queue that drained while the
			// gate sat armed turns this into a no-op.
			m.queueDeleteAt(m.panelSel)
			return m, nil
		case confirmQuit:
			m.quitting = true
			m.persistLocal()
			return m, tea.Quit
		}
	case "ctrl+c":
		// A second ^C is the muscle-memory confirm for the quit gate —
		// for every other armed action it disarms like any key.
		if kind == confirmQuit {
			m.quitting = true
			m.persistLocal()
			return m, tea.Quit
		}
	}
	m.refresh()
	return m.typeThrough(msg)
}

// typeThrough lets the key that dismissed a gate (a confirm, the open-link
// window) still type: the gate eats exactly one decision key, and a
// disarmed printable rune falls through to the composer, so the reflex
// "esc, keep typing" never loses a character. Panel contexts keep silent
// disarm — their keys are navigation, not typing.
// Only plain typing qualifies: Alt chords (approval decisions), pastes
// and key sentinels ("shift+enter"…) must never splice in as text, and
// a live approval card keeps its keys — the gate ate this one.
func (m *Model) typeThrough(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.panel != panelNone || msg.Type != tea.KeyRunes || len(msg.Runes) == 0 ||
		msg.Alt || msg.Paste || isKeySentinel(msg.String()) || m.curApproval() != nil {
		return m, nil
	}
	if m.clarify != nil {
		return m.handleClarifyKey(msg) // the answer buffer, not the hidden composer
	}
	m.ta.InsertString(string(msg.Runes))
	m.syncComposer()
	return m, nil
}

// armConfirm arms a destructive action and shows the gate: row deletes in
// the panel, or the conversation clear in the composer footer.
func (m *Model) armConfirm(kind confirmKind, what string) tea.Cmd {
	m.confirm = kind
	verb := "delete "
	switch kind {
	case confirmClear:
		verb = "clear "
	case confirmCancel:
		verb = "cancel "
	case confirmStopAgent, confirmStopJob:
		verb = "stop "
	case confirmEpisodePromote:
		verb = "promote "
	case confirmEpisodeDiscard:
		verb = "discard "
	case confirmQuit:
		verb = "quit "
	}
	m.panelMsg = verb + what + "?  y confirm · any other key cancels"
	m.refresh()
	return nil
}

// sessPageSize is the sessions-panel page size (server caps limit at 200).
const sessPageSize = 50

// ── async results ────────────────────────────────────────────────────────────

type sessionsMsg struct {
	items []client.Session
	err   error
}

// sessionsPageMsg carries one server-side search/pagination result. append is
// true for "load more" fetches, false for fresh queries.
type sessionsPageMsg struct {
	page   client.SessionsPage
	append bool
	err    error
}

type modelsMsg struct {
	items []client.ModelInfo
	err   error
}

type limitsMsg struct {
	resp client.LimitsResponse
	err  error
}

type sessionDetailMsg struct {
	sess  client.Session
	token string
	err   error
	gen   int // resumeGen when the fetch was issued
}

type sessionDeletedMsg struct {
	id  string
	err error
}

// sessionUpdatedMsg reports a pin/unpin outcome (pinned is the new state).
type sessionUpdatedMsg struct {
	id     string
	pinned bool
	err    error
}

// sessionRenamedMsg reports a rename outcome.
type sessionRenamedMsg struct {
	id   string
	name string
	err  error
}

// sessionExportedMsg reports where an exported transcript was written.
type sessionExportedMsg struct {
	id   string
	path string
	err  error
}

// sessionSwitchMsg reports a failed session_switch (adopt without prompting).
type sessionSwitchMsg struct{ err error }

type cancelDoneMsg struct{ err error }

// ── opening panels ───────────────────────────────────────────────────────────

// clearPanelEdit resets any open panel text-entry submode and its locked
// target ids so edit state can never leak across panel or tab switches.
func (m *Model) clearPanelEdit() {
	m.panelEdit = panelEditNone
	m.panelDraft = ""
	m.runApprRunID = ""
	m.runApprID = ""
}

func (m *Model) openSessions() tea.Cmd {
	m.panel = panelSessions
	m.panelSel = 0
	m.sessQuery = ""
	m.clearPanelEdit()
	m.panelMsg = "loading sessions…"
	m.relayout()
	m.refresh()
	return m.fetchSessionsPage("", 0, false)
}

// fetchSessionsPage runs one server-side session search. Query is scoped per
// call (the search box edits panelDraft until enter applies it).
func (m *Model) fetchSessionsPage(query string, offset int, appendMode bool) tea.Cmd {
	cl := m.cl
	return func() tea.Msg {
		page, err := cl.SearchSessions(query, sessPageSize, offset)
		return sessionsPageMsg{page: page, append: appendMode, err: err}
	}
}

func (m *Model) openModels() tea.Cmd {
	m.panel = panelModels
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelMsg = "loading models…"
	m.relayout()
	m.refresh()
	return m.fetchModels()
}

func (m *Model) openThinking() tea.Cmd {
	m.panel = panelThinking
	m.panelSel = 0
	m.panelMsg = ""
	m.clearPanelEdit()
	m.panelDetail = false
	for i, e := range m.thinkingEntries() {
		if e.current {
			m.panelSel = i
			break
		}
	}
	m.relayout()
	m.refresh()
	return nil
}

func (m *Model) openStats() tea.Cmd {
	m.panel = panelStats
	m.panelSel = 0
	m.panelMsg = ""
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.relayout()
	m.refresh()
	return nil
}

func (m *Model) closePanel() {
	m.panel = panelNone
	m.panelMsg = ""
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.confirm = confirmNone
	m.relayout()
	m.refresh()
}

// ── key handling ─────────────────────────────────────────────────────────────

func (m *Model) handlePanelKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Text-entry submodes capture everything except quit.
	if m.panelEdit != panelEditNone {
		return m.handlePanelEditKey(msg)
	}
	// Detail submode: scrolling, folding, and the in-place promote; the
	// drawer tab keys (] [ and digits) fall through and switch tabs, which
	// resets the detail via the open* constructors.
	if m.panelDetail && mgmtPanel(m.panel) {
		switch msg.String() {
		case "ctrl+c":
			return m, m.armConfirm(confirmQuit, "bodek")
		case "esc", "q":
			m.closeDetail()
			return m, nil
		case "up", "ctrl+p", "k":
			if m.detailScroll > 0 {
				m.detailScroll--
			}
			return m, nil
		case "down", "ctrl+n", "j":
			if m.detailScroll < m.detailMaxScroll() {
				m.detailScroll++
			}
			return m, nil
		case "pgup", "ctrl+u":
			step := max(m.panelHeight()-5, 1)
			m.detailScroll = max(m.detailScroll-step, 0)
			return m, nil
		case "pgdown", "ctrl+d":
			step := max(m.panelHeight()-5, 1)
			m.detailScroll = min(m.detailScroll+step, m.detailMaxScroll())
			return m, nil
		case "home":
			m.detailScroll = 0
			return m, nil
		case "end", "ctrl+g":
			m.detailScroll = m.detailMaxScroll()
			return m, nil
		case "p":
			if m.panel == panelSkills {
				return m, m.skillPromote(false)
			}
			if m.panel == panelMemory {
				return m, m.armEpisodePromote()
			}
			return m, nil
		case "P":
			if m.panel == panelSkills {
				return m, m.skillPromote(true)
			}
			return m, nil
		case "f", "F":
			if m.panel == panelJobs {
				// 0 cursor = ring end: refetching would duplicate the head.
				if m.jobsOutCursor == 0 {
					return m, nil
				}
				return m, m.fetchJobOutput(m.jobsOutCursor)
			}
			return m, nil
		}
		// Everything else is swallowed by the detail view — except the
		// drawer navigation keys, which fall through to switch tabs.
		s := msg.String()
		drawerNav := s == "]" || s == "[" || s == "left" || s == "right" ||
			(len(s) == 1 && s[0] >= '1' && s[0] <= '9') || s == "0"
		if !drawerNav {
			return m, nil
		}
	}
	// Drawer-level keys: tab cycling and digit jumps work on every drawer tab.
	if drawerPanel(m.panel) {
		tabs := drawerTabs()
		switch msg.String() {
		case "]", "right":
			return m, m.cycleDrawerTab(1)
		case "[", "left":
			return m, m.cycleDrawerTab(-1)
		}
		if d := msg.String(); len(d) == 1 && d[0] >= '1' && d[0] <= '9' {
			if idx := int(d[0] - '1'); idx < len(tabs) {
				return m, m.switchDrawerTab(tabs[idx].mode)
			}
		} else if d := msg.String(); d == "0" && len(tabs) > 9 {
			// The tenth tab teaches "0" — the strip renders it, not "10".
			return m, m.switchDrawerTab(tabs[9].mode)
		}
	}
	switch msg.String() {
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	case "esc", "ctrl+r", "ctrl+o", "q":
		m.closePanel()
		return m, nil
	case "up", "ctrl+p", "k":
		if m.panelSel > 0 {
			m.panelSel--
		}
		return m, nil
	case "down", "ctrl+n", "j":
		if m.panelSel < m.panelLen()-1 {
			m.panelSel++
		}
		return m, nil
	case "pgup", "ctrl+u":
		if n := m.panelLen(); n > 0 {
			step := max(m.panelHeight()-4, 1)
			m.panelSel = max(m.panelSel-step, 0)
		}
		return m, nil
	case "pgdown", "ctrl+d":
		if n := m.panelLen(); n > 0 {
			step := max(m.panelHeight()-4, 1)
			m.panelSel = min(m.panelSel+step, n-1)
		}
		return m, nil
	case "home":
		m.panelSel = 0
		return m, nil
	case "end", "ctrl+g":
		if n := m.panelLen(); n > 0 {
			m.panelSel = n - 1
		}
		return m, nil
	case "h", "left":
		// The queue sends head-first, so ←/h raises the prompt's priority.
		if m.panel == panelQueue {
			m.queueMove(m.panelSel, -1)
		}
		return m, nil
	case "l", "right":
		if m.panel == panelQueue {
			m.queueMove(m.panelSel, 1)
		}
		return m, nil
	case "enter":
		return m, m.panelSelect()
	case "a":
		if m.panel == panelRuns {
			return m, m.answerSelectedRunApproval("approve")
		}
		if m.panel == panelMemory {
			m.panelEdit = panelEditFact
			m.memTarget = "user"
			m.panelDraft = ""
			m.refresh()
		}
		return m, nil
	case "A":
		if m.panel == panelRuns {
			return m, m.answerSelectedRunApproval("approve")
		}
		if m.panel == panelMemory {
			m.panelEdit = panelEditFact
			m.memTarget = "env"
			m.panelDraft = ""
			m.refresh()
		}
		return m, nil
	case "d", "x":
		if m.panel == panelRuns && msg.String() == "d" {
			return m, m.answerSelectedRunApproval("deny")
		}
		if m.panel == panelEvents {
			// No deletes here — x doubles as the filter-clear key.
			return m, m.clearEventFilters()
		}
		if m.panel == panelQueue {
			if m.panelSel < len(m.queue) {
				return m, m.armConfirm(confirmQueueDelete, "queued prompt")
			}
			return m, nil
		}
		if m.panel == panelSessions {
			if msg.String() == "x" && m.sessQuery != "" {
				// One-key search clear (matches /events filter clear).
				m.sessQuery = ""
				m.panelSel = 0
				m.panelMsg = "loading sessions…"
				return m, m.fetchSessionsPage("", 0, false)
			}
			if m.panelSel < len(m.sessions) {
				return m, m.armConfirm(confirmSessionDelete, "session "+shortID(m.sessions[m.panelSel].ID))
			}
			return m, nil
		}
		if m.panel == panelMemory {
			if r := m.memSelected(); r != nil && r.kind != "episode" {
				return m, m.armConfirm(confirmFactDelete, r.kind+" fact")
			}
			if r := m.memSelected(); r != nil && r.kind == "episode" {
				return m, m.armConfirm(confirmEpisodeDiscard, "pending episode")
			}
			return m, nil
		}
		if m.panel == panelConfig {
			return m, m.cfgKickSelected()
		}
	case "D":
		if m.panel == panelRuns {
			return m, m.answerSelectedRunApproval("deny")
		}
	case "t", "T":
		if m.panel == panelRuns {
			return m, m.answerSelectedRunApproval("trust")
		}
	case "c":
		if m.panel == panelRuns {
			return m, m.cancelSelectedRun()
		}
		if m.panel == panelMemory {
			return m, m.memConsolidate("user")
		}
		if m.panel == panelAgents {
			return m, m.stopSelectedAgent()
		}
	case "f", "F":
		if m.panel == panelEvents {
			return m, m.toggleEventFilter()
		}
		// jobs detail handles its own paging above (detail submode).
	case "/":
		if m.panel == panelSessions {
			m.panelEdit = panelEditSearch
			m.panelDraft = m.sessQuery
			m.refresh()
		}
		return m, nil
	case "p":
		if m.panel == panelSessions {
			return m, m.togglePinSelected()
		}
		if m.panel == panelRuns {
			return m, m.refreshSelectedRunApprovals()
		}
		if m.panel == panelMemory {
			return m, m.armEpisodePromote()
		}
		if m.panel == panelSkills {
			return m, m.skillPromote(false)
		}
	case "P":
		if m.panel == panelSkills {
			return m, m.skillPromote(true)
		}
	case "s", "S":
		if m.panel == panelConfig {
			return m, m.startShutdownConfirm()
		}
		if m.panel == panelJobs {
			return m, m.stopSelectedJob()
		}
	case "e":
		if m.panel == panelSessions {
			return m, m.exportSelected("md")
		}
		if m.panel == panelRuns {
			// Drill into the highlighted run's event trail.
			return m, m.drillIntoRunEvents()
		}
		if m.panel == panelQueue {
			return m, m.queueEditAt(m.panelSel)
		}
	case "E":
		if m.panel == panelSessions {
			return m, m.exportSelected("json")
		}
		if m.panel == panelMemory {
			return m, m.memConsolidate("env")
		}
	case "o":
		if m.panel == panelAgents {
			// Jump to the delegating transcript step, expanded.
			return m, m.jumpToAgentStep()
		}
	case "r":
		if m.panel == panelSessions {
			if m.panelSel < len(m.sessions) {
				m.panelEdit = panelEditRename
				m.panelDraft = collapse(m.sessions[m.panelSel].Task)
				m.refresh()
			}
			return m, nil
		}
		if drawerPanel(m.panel) {
			m.panelMsg = "refreshing…"
			m.refresh()
			switch m.panel {
			case panelRuns:
				return m, m.fetchRuns()
			case panelEvents:
				return m, m.fetchEvents()
			default:
				return m, m.switchDrawerTab(m.panel)
			}
		}
		return m, nil
	case "n":
		if m.panel == panelSessions && m.sessHasMore {
			m.panelMsg = "loading more…"
			m.refresh()
			return m, m.fetchSessionsPage(m.sessQuery, len(m.sessions), true)
		}
		return m, nil
	}
	return m, nil
}

// armEpisodePromote arms the two-step promote gate for a pending episode
// (shared by list view and detail view so neither can bypass the gate).
// Promotion turns a tainted episode into trusted context replayed into future
// sessions, so the gate names what the human is vouching for. Hash-less rows
// (episode file unreadable server-side) never reach the gate.
func (m *Model) armEpisodePromote() tea.Cmd {
	r := m.memSelected()
	if r == nil || r.kind != "episode" {
		return nil
	}
	if r.summarySHA256 == "" {
		m.panelMsg = "cannot promote: episode text unreadable"
		m.refresh()
		return nil
	}
	return m.armConfirm(confirmEpisodePromote, fmt.Sprintf(
		"episode (%d chars · sources: %s · hash %s)",
		utf8.RuneCountInString(r.text), strings.Join(r.sources, ", "), shortHash(r.summarySHA256)))
}

// handlePanelEditKey edits the in-panel text draft (search query or rename).
// Enter applies it; esc abandons the edit keeping any applied state.
func (m *Model) handlePanelEditKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	case "esc":
		m.clearPanelEdit()
		m.refresh()
		return m, nil
	case "enter":
		// Typed confirmation gates manage their own lifecycle: a mistyped
		// word holds the gate open (retyping is the point), not exiting.
		if m.panelEdit == panelEditShutdown {
			return m, m.confirmShutdown()
		}
		if m.panelEdit == panelEditRunApprove {
			return m, m.confirmRunApprove()
		}
		mode, draft := m.panelEdit, m.panelDraft
		m.panelEdit = panelEditNone
		m.panelDraft = ""
		switch mode {
		case panelEditSearch:
			m.sessQuery = strings.TrimSpace(draft)
			m.panelSel = 0
			m.panelMsg = "searching…"
			m.refresh()
			return m, m.fetchSessionsPage(m.sessQuery, 0, false)
		case panelEditRename:
			return m, m.renameSelected(strings.TrimSpace(draft))
		case panelEditFact:
			return m, m.memFactDraft(draft)
		case panelEditShutdown:
			return m, m.confirmShutdown()
		}
		return m, nil
	case "backspace", "ctrl+h":
		if r := []rune(m.panelDraft); len(r) > 0 {
			m.panelDraft = string(r[:len(r)-1])
		}
		return m, nil
	case "ctrl+w":
		if m.panelDraft != "" {
			m.panelDraft = trimLastWord(m.panelDraft)
		}
		return m, nil
	case "ctrl+u":
		m.panelDraft = ""
		return m, nil
	case "space":
		m.panelDraft += " "
		return m, nil
	default:
		// Accept typed runes and pastes, minus sentinels and control characters.
		if msg.Type == tea.KeyRunes && !msg.Alt && !isKeySentinel(msg.String()) {
			if q := strings.Map(dropControl, string(msg.Runes)); q != "" {
				m.panelDraft += q
			}
		}
		return m, nil
	}
}

func (m *Model) panelLen() int {
	switch m.panel {
	case panelSessions:
		return len(m.sessions)
	case panelModels:
		return len(m.models)
	case panelThinking:
		return len(thinkingLevels) + 1
	case panelRuns:
		return len(m.runs)
	case panelEvents:
		return len(m.feed)
	case panelPlan:
		return len(m.plan.Steps)
	case panelMemory:
		return len(m.memRows)
	case panelSkills:
		return len(m.skills)
	case panelTools:
		return len(m.toolRows)
	case panelConfig:
		return len(m.cfgRows)
	case panelAgents:
		return len(m.agentsReg)
	case panelJobs:
		return len(m.jobs)
	case panelQueue:
		return len(m.queue)
	}
	return 0
}

// modelEntry is one row of the model picker from GET /api/models.
type modelEntry struct {
	id      string
	label   string
	detail  string
	current bool
}

// modelEntries maps the /api/models catalog into picker rows, each annotated
// with description and advertised context window.
func (m *Model) modelEntries() []modelEntry {
	out := make([]modelEntry, 0, len(m.models))
	for _, md := range m.models {
		id := collapse(md.ID)
		e := modelEntry{id: id, label: id, current: md.Current}
		if md.MaxContext > 0 {
			e.detail = fmt.Sprintf("%s ctx", humanCtx(md.MaxContext))
		}
		if md.Description != "" {
			e.detail = strings.TrimSpace(collapse(md.Description) + "  " + e.detail)
		}
		out = append(out, e)
	}
	return out
}

// applyModelChoice records a locally chosen model (slash, picker, palette).
// The id is collapsed: catalog rows and pasted names arrive untrusted.
func (m *Model) applyModelChoice(id string) {
	id = collapse(id)
	m.pendModel = id
	if id != m.model {
		m.maxContextWire = 0
	}
	m.model = id
	m.resolveMaxContext()
}

func (m *Model) panelSelect() tea.Cmd {
	switch m.panel {
	case panelQueue:
		// ⏎ sends the selected prompt now — the "this one next" verb.
		return m.queueSendSelected()
	case panelSessions:
		if m.panelSel < len(m.sessions) {
			return m.resumeSession(m.sessions[m.panelSel].ID)
		}
	case panelPlan:
		if m.planStepAt(m.panelSel) != nil {
			m.panelDetail = true // readable step text through sanitize() — house grammar
			m.detailScroll = 0
			m.relayout() // the detail sheet is taller; the viewport must follow
			m.refresh()
		}
		return nil
	case panelModels:
		entries := m.modelEntries()
		if m.panelSel < len(entries) {
			m.applyModelChoice(entries[m.panelSel].id)
			note := m.transientNoteCmd("model set to " + m.model + " (applies next turn)")
			m.closePanel()
			return note
		}
	case panelThinking:
		entries := m.thinkingEntries()
		if m.panelSel < len(entries) {
			cmd := m.setThinking(entries[m.panelSel].id)
			m.closePanel()
			return cmd
		}
	case panelRuns:
		// Enter refreshes the highlighted run's detail (result tail and the
		// pending-approval queue).
		if r := m.selectedRun(); r != nil {
			m.panelMsg = "refreshing…"
			m.refresh()
			return m.fetchRuns()
		}
	case panelEvents:
		return m.fetchEvents()
	case panelAgents:
		if m.panelSel < len(m.agentsReg) {
			m.panelDetail = true // readable goal text through sanitize() — house grammar
			m.detailScroll = 0
			m.relayout() // the detail sheet is taller; the viewport must follow
			m.refresh()
		}
		return nil
	case panelJobs:
		if m.panelDetail || m.panelLen() == 0 {
			return nil
		}
		return m.openJobDetail()
	case panelMemory, panelSkills, panelTools, panelConfig:
		// Enter expands the selected row into its detail view — the
		// promote/delete gates assume the human can read what they gate.
		if m.panelLen() == 0 {
			return nil
		}
		m.panelDetail = true
		m.detailScroll = 0
		m.relayout() // the detail sheet is taller; the viewport must follow
		m.refresh()
		return nil
	}
	return nil
}

func (m *Model) resumeSession(id string) tea.Cmd {
	m.panelMsg = "loading session…"
	m.refresh()
	// An explicit pick supersedes a startup resume still in flight: its
	// late reply must not replace the session the operator chose.
	m.resumeGen++
	cl, gen := m.cl, m.resumeGen
	token := m.tokens.Get(id)
	return func() tea.Msg {
		sess, eff, err := cl.SessionDetail(id, token)
		return sessionDetailMsg{sess: sess, token: eff, err: err, gen: gen}
	}
}

func (m *Model) deleteSelected() tea.Cmd {
	if m.panelSel >= len(m.sessions) {
		return nil
	}
	s := m.sessions[m.panelSel]
	cl := m.cl
	token := m.tokens.Get(s.ID)
	return func() tea.Msg {
		// Resolve the token (some legacy sessions mint one on first access),
		// then delete.
		_, eff, err := cl.SessionDetail(s.ID, token)
		if err != nil {
			return sessionDeletedMsg{id: s.ID, err: err}
		}
		return sessionDeletedMsg{id: s.ID, err: cl.DeleteSession(s.ID, eff)}
	}
}

// togglePinSelected pins/unpins the highlighted session (POST {pinned}).
func (m *Model) togglePinSelected() tea.Cmd {
	if m.panelSel >= len(m.sessions) {
		return nil
	}
	s := m.sessions[m.panelSel]
	cl := m.cl
	token := m.tokens.Get(s.ID)
	id, next := s.ID, !s.Pinned
	return func() tea.Msg {
		_, eff, err := cl.SessionDetail(id, token)
		if err != nil {
			return sessionUpdatedMsg{id: id, err: err}
		}
		return sessionUpdatedMsg{id: id, pinned: next, err: cl.UpdateSession(id, eff, nil, &next)}
	}
}

// renameSelected applies a new label to the highlighted session (POST {name}).
func (m *Model) renameSelected(name string) tea.Cmd {
	if m.panelSel >= len(m.sessions) || name == "" {
		return nil
	}
	s := m.sessions[m.panelSel]
	cl := m.cl
	token := m.tokens.Get(s.ID)
	id := s.ID
	return func() tea.Msg {
		_, eff, err := cl.SessionDetail(id, token)
		if err != nil {
			return sessionRenamedMsg{id: id, err: err}
		}
		return sessionRenamedMsg{id: id, name: name, err: cl.UpdateSession(id, eff, &name, nil)}
	}
}

// exportSelected downloads the highlighted session's transcript and writes it
// next to the user (markdown by default, raw JSON with shift-E).
func (m *Model) exportSelected(format string) tea.Cmd {
	if m.panelSel >= len(m.sessions) {
		return nil
	}
	s := m.sessions[m.panelSel]
	cl := m.cl
	token := m.tokens.Get(s.ID)
	id := s.ID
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

// writeExport writes the transcript next to the user, never silently
// overwriting: an existing file gets a -1, -2… suffix. 0600 — transcripts
// can carry sensitive tool output, matching the tokens store standard.
func writeExport(dir, id, format string, data []byte) (string, error) {
	base := fmt.Sprintf("bodek-%s-%s", fileSafeID(id), time.Now().Format("20060102-150405"))
	for i := 0; i < 1000; i++ { // O_EXCL: never a racing truncating overwrite
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("-%d", i)
		}
		path := filepath.Join(dir, base+suffix+"."+format)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, werr := f.Write(data); werr != nil {
			_ = f.Close() // the write error is the one that matters
			return "", werr
		}
		return path, f.Close()
	}
	return "", fmt.Errorf("no free export name for %s", base)
}

// clearCancelling drops the cancelling latch after a cancel that did not
// take (API failure, or the server reporting idle). The turn stays open
// when it was already open — only the status label is restored.
func (m *Model) clearCancelling() {
	if m.status != "cancelling" {
		return
	}
	if m.curApproval() != nil {
		m.status = "approval required"
	} else if m.busy {
		m.status = "thinking"
	} else {
		m.status = "ready"
	}
}

// cancelRun aborts the in-flight prompt: the WebSocket cancel first (the
// server answers with a cancelled event and the run's trailing error turns
// into a clean cancel marker), with the REST endpoint as fallback when the
// socket write itself fails. Queued prompts belong to the user, not the
// cancelled turn: hand them back to the input for editing instead of firing
// them into a cancelled session.
func (m *Model) cancelRun() tea.Cmd {
	if !m.busy || m.sessionID == "" {
		cmd := m.transientNoteCmd("nothing to cancel")
		m.refresh()
		return cmd
	}
	var note tea.Cmd
	if len(m.queue) > 0 {
		draft := strings.Join(m.queue, "\n")
		if cur := m.ta.Value(); cur != "" {
			draft = cur + "\n" + draft
		}
		m.ta.SetValue(draft)
		m.ta.CursorEnd()
		m.queue = nil
		m.qfocus, m.qsel = false, 0
		// The textarea content just changed out from under the user — say why.
		note = m.transientNoteCmd("queued prompts returned to the input")
	}
	m.status = "cancelling"
	m.refresh()
	cl := m.cl
	sid, tok := m.sessionID, m.authToken
	return tea.Batch(note, func() tea.Msg {
		if err := cl.SendCancel(sid, tok); err == nil {
			return nil // the cancelled event settles the turn
		}
		return cancelDoneMsg{err: cl.Cancel(sid, tok)}
	})
}

// adoptSession switches the live connection to a session (restores the
// server-side memory buffer) without sending a prompt. The server replies
// with the standard session event, which re-syncs local state.
func (m *Model) adoptSession() tea.Cmd {
	if m.sessionID == "" || m.cl == nil {
		return nil
	}
	cl := m.cl
	sid, tok := m.sessionID, m.authToken
	return func() tea.Msg {
		if err := cl.SessionSwitch(sid, tok); err != nil {
			return sessionSwitchMsg{err: err}
		}
		return nil
	}
}

// ── async result handling ────────────────────────────────────────────────────

func (m *Model) handleSessionsMsg(msg sessionsMsg) {
	if msg.err != nil {
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	prevID := m.selectedSessionID()
	m.sessions = msg.items
	m.panelSel = 0
	if m.keepSessionDeleteArmed(prevID) {
		return // the "delete …?" prompt stays visible for the still-armed gate
	}
	if len(m.sessions) == 0 {
		m.panelMsg = "no saved sessions yet"
	} else {
		m.panelMsg = ""
	}
}

// selectedSessionID is the highlighted session row's id, or "".
func (m *Model) selectedSessionID() string {
	if m.panelSel >= 0 && m.panelSel < len(m.sessions) {
		return m.sessions[m.panelSel].ID
	}
	return ""
}

// keepSessionDeleteArmed reports whether an armed session delete still
// targets prevID after a list replacement. A late list or search page can
// re-rank rows under the gate; y must never delete a session the operator
// did not confirm, so a moved target disarms it.
func (m *Model) keepSessionDeleteArmed(prevID string) bool {
	if m.confirm != confirmSessionDelete {
		return false
	}
	if prevID != "" && m.selectedSessionID() == prevID {
		return true
	}
	m.confirm = confirmNone
	return false
}

// handleSessionsPageMsg applies a search/pagination envelope: replace on
// fresh queries, append on "load more". A full page means more may follow.
func (m *Model) handleSessionsPageMsg(msg sessionsPageMsg) {
	if msg.err != nil {
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	prevID := m.selectedSessionID()
	if msg.append {
		m.sessions = append(m.sessions, msg.page.Sessions...)
	} else {
		m.sessions = msg.page.Sessions
		if m.panelSel >= len(m.sessions) {
			m.panelSel = 0
		}
	}
	m.sessHasMore = msg.page.Count >= msg.page.Limit && msg.page.Count > 0
	switch {
	case m.keepSessionDeleteArmed(prevID):
		// the "delete …?" prompt stays visible for the still-armed gate
	case len(m.sessions) == 0:
		if m.sessQuery != "" {
			m.panelMsg = "no matches for “" + m.sessQuery + "”"
		} else {
			m.panelMsg = "no saved sessions yet"
		}
	default:
		m.panelMsg = ""
	}
}

func (m *Model) handleModelsMsg(msg modelsMsg) {
	if msg.err != nil {
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	m.models = msg.items
	m.panelSel = 0
	m.resolveMaxContext() // now that the budget is known, the header gauge can show
	if len(m.models) == 0 {
		m.panelMsg = "no models advertised"
	} else {
		m.panelMsg = ""
	}
}

// handleLimitsMsg stores the server's budget limits and token prices. Errors
// are swallowed: odek never hard-codes prices, so when they are unknown the
// cost display simply stays hidden rather than reporting $0.
func (m *Model) handleLimitsMsg(msg limitsMsg) {
	if msg.err != nil {
		return
	}
	m.limits = msg.resp.Limits
	m.serverModel = msg.resp.Model
	m.effectivePrx = msg.resp.EffectivePrices
}

func (m *Model) handleSessionDetail(msg sessionDetailMsg) tea.Cmd {
	if msg.gen != m.resumeGen {
		return nil // fetched before /new: the operator abandoned that session
	}
	m.resumeInFlight = false // every outcome releases the held queue
	if msg.err != nil {
		if m.panel != panelNone {
			m.panelMsg = "error: " + msg.err.Error()
		}
		return tea.Batch(m.transientNoteCmd("resume failed — /new or ^R"), m.sendQueued())
	}
	// The running turn's remaining frames would stream into whatever
	// replayed message sits at curIdx — never swap transcripts under it.
	if m.busy {
		if m.panel != panelNone {
			m.panelMsg = "a turn is running — ^X to cancel, then retry" // replaces "loading session…"
			m.refresh()
		}
		return m.transientNoteCmd("a turn is running — finish or cancel it (^X) before resuming")
	}
	// Replay the saved transcript into the local view, then adopt the session
	// on the connection (session_switch restores the server-side memory
	// buffer; the reply's session event re-syncs state).
	m.sessionID = msg.sess.ID
	m.sessionLive = true // an adopted session is live: its id is copyable
	m.authToken = msg.token
	m.tokens.Set(msg.sess.ID, msg.token)
	if msg.sess.Model != "" {
		m.model = collapse(msg.sess.Model)
		m.maxContextWire = 0
		m.resolveMaxContext()
	}
	m.sandbox = msg.sess.Sandbox
	// Resuming a session swaps in a fresh transcript, so the session-scoped
	// telemetry must reset too — otherwise /stats, the header gauge, and the
	// footer would report the previous session's (monotonically accumulating)
	// turns, tools, tokens, and age. The next done event repopulates them.
	m.turnStats = nil
	m.toolTotal = 0
	m.sessionStart = time.Time{}
	m.sessCtxTok = 0
	m.sessOutTok = 0
	m.subCosts = nil
	m.winCtxTok = 0
	m.runCtxCum = 0
	m.maxContextWire = 0
	m.lastLatency = 0
	m.resetCallMetrics()
	m.msgs = m.msgs[:0]
	m.curIdx = -1
	m.focusIdx = -1
	m.inspect = nil // hit targets belong to the replaced transcript
	m.find = findState{}
	m.copyMark = copySpan{}
	// Approvals and clarify belong to the replaced conversation.
	m.approvals = nil
	m.apprDeadlines = nil
	m.apprBells = nil
	m.resetApprovalInput()
	m.clearClarify()
	m.resetMsgBlocks()
	// The plan surface is session-scoped knowledge: drop it and refetch for
	// the resumed session. Neither live path covers a resume — the replayed
	// transcript bypasses the WS trigger, and the adopt's session event
	// carries the already-swapped id (no switch delta → no reset).
	m.resetPlanState()
	m.resetJobsState() // jobs are session-scoped; the next snapshot re-baselines
	m.replayTranscript(msg.sess.Messages)
	if t := msg.sess.Task; t != "" {
		m.rememberSession(t)
	} else {
		m.rememberSession("")
	}
	note := m.transientNoteCmd("resumed session " + shortID(msg.sess.ID))
	m.closePanel()
	return tea.Batch(note, m.adoptSession(), m.fetchPlan())
}

// handleSessionUpdated applies a pin/unpin outcome to the list in place.
func (m *Model) handleSessionUpdated(msg sessionUpdatedMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "pin failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	for i := range m.sessions {
		if m.sessions[i].ID == msg.id {
			m.sessions[i].Pinned = msg.pinned
			break
		}
	}
	m.refresh()
	return nil
}

// handleSessionRenamed applies a rename outcome to the list in place.
func (m *Model) handleSessionRenamed(msg sessionRenamedMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "rename failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	for i := range m.sessions {
		if m.sessions[i].ID == msg.id {
			m.sessions[i].Task = msg.name
			break
		}
	}
	m.refresh()
	return nil
}

// handleSessionExported reports where the transcript landed.
func (m *Model) handleSessionExported(msg sessionExportedMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "export failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	cmd := m.transientNoteCmd("exported " + msg.path)
	m.refresh()
	return cmd
}

// handleSessionSwitch surfaces a failed adopt; success stays quiet (the
// session event reply speaks for itself).
func (m *Model) handleSessionSwitch(msg sessionSwitchMsg) tea.Cmd {
	if msg.err != nil {
		cmd := m.transientNoteCmd("session switch failed: " + msg.err.Error())
		m.refresh()
		return cmd
	}
	return nil
}

// replayTranscript rebuilds a saved transcript turn by turn so a resumed
// session renders identically to a live one: a user message opens a turn,
// and everything up to the next user message accumulates into a single
// assistant message — reasoning blocks, reply segments, tool calls/results
// interleaved in arrival order, mirroring live event ingestion. System
// messages are dropped; blank assistant messages (no reply, reasoning, or
// steps) are skipped.
// replayPrompt is the user turn as the operator typed it. odek stores the
// prompt with attachments and @-resources inlined (wrapped in untrusted
// markers) in Content and the typed text in PrincipalPrompt; older records
// carry only Content.
func replayPrompt(mm client.SessionMessage) string {
	if mm.PrincipalPrompt == nil {
		return mm.Content
	}
	if strings.TrimSpace(*mm.PrincipalPrompt) == "" && strings.TrimSpace(mm.Content) != "" {
		return "(attached files)" // an attachment-only prompt typed no text
	}
	return *mm.PrincipalPrompt
}

func (m *Model) replayTranscript(msgs []client.SessionMessage) {
	var cur *message // current turn's assistant message, not yet flushed
	stepByCallID := map[string]int{}

	// flush closes the current assistant message like finalize() does and
	// flushes it into the transcript.
	flush := func() {
		if cur == nil {
			return
		}
		m.closeTurn(cur)
		if strings.TrimSpace(cur.content) != "" || len(cur.items) > 0 {
			m.msgs = append(m.msgs, *cur)
		}
		cur = nil
		stepByCallID = map[string]int{}
	}

	for _, mm := range msgs {
		// Persisted transcripts are attacker-influenced (agent output, and the
		// session file itself); strip terminal control sequences before display.
		switch mm.Role {
		case "user":
			flush()
			m.msgs = append(m.msgs, message{role: roleUser, content: sanitize(replayPrompt(mm))})
		case "assistant":
			if cur == nil {
				cur = &message{role: roleAsst}
			}
			if rc := sanitize(mm.ReasoningContent); strings.TrimSpace(rc) != "" {
				// Full text, like live turns — the rendered excerpt is capped
				// at render time, expandAll unfolds the whole block.
				cur.items = append(cur.items, turnItem{thinking: true, text: rc})
			}
			if c := sanitize(mm.Content); strings.TrimSpace(c) != "" {
				switch {
				case mm.Superseded:
					// A draft odek replaced by re-asking: folded, like the
					// live answer_superseded path.
					sealThinking(cur)
					cur.items = append(cur.items, turnItem{draft: true, draftReason: collapse(mm.SupersededReason), text: c, stepIdx: -1})
				default:
					if rest, ok := stripVerifyMarker(c); ok {
						c = rest
						cur.unverified = true
					}
					// One reply segment per persisted assistant record — the
					// same think→reply pairing live turns build from tokens.
					appendReply(cur, c)
				}
			}
			for _, tc := range mm.ToolCalls {
				name := collapse(tc.Function.Name)
				callArgs, argsOmitted := retainToolArgs(tc.Function.Arguments)
				cur.steps = append(cur.steps, step{
					name:        name,
					arg:         argPreview(tc.Function.Arguments),
					callArgs:    callArgs,
					argsOmitted: argsOmitted,
					subagent:    isSubagent(name),
				})
				stepByCallID[tc.ID] = len(cur.steps) - 1
				cur.items = append(cur.items, turnItem{stepIdx: len(cur.steps) - 1})
			}
		case "tool":
			if cur == nil {
				continue // a tool result with no assistant message to attach to
			}
			// Persisted results are wrapped in odek's prompt-injection frame;
			// live tool_result events carry the raw output — strip it so both
			// render identically. resultPreview sanitizes the unwrapped output.
			rawResult := stripToolResultFrame(mm.Content)
			// Match by tool_call_id first; fall back to the live tool_result
			// behavior of scanning backwards by name for an unfinished step.
			idx, ok := stepByCallID[mm.ToolCallID]
			if ok && cur.steps[idx].done {
				ok = false
			}
			if !ok {
				for j := len(cur.steps) - 1; j >= 0; j-- {
					if cur.steps[j].name == collapse(mm.Name) && !cur.steps[j].done {
						idx, ok = j, true
						break
					}
				}
			}
			if !ok {
				continue
			}
			result := toolResultPreview(cur.steps[idx].name, rawResult)
			cur.steps[idx].done = true
			cur.steps[idx].result = result
			cur.steps[idx].isErr = looksLikeError(result) || hasFailedExit(rawResult)
		}
	}
	flush()
}

func (m *Model) handleSessionDeleted(msg sessionDeletedMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "delete failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	m.tokens.Delete(msg.id)
	prevID := m.selectedSessionID()
	for i := range m.sessions {
		if m.sessions[i].ID != msg.id {
			continue
		}
		m.sessions = append(m.sessions[:i], m.sessions[i+1:]...)
		if i < m.panelSel {
			m.panelSel-- // the selected row shifted up with the removal
		}
		break
	}
	m.panelSel = clampSel(m.panelSel, len(m.sessions))
	if armed := m.confirm == confirmSessionDelete; armed && !m.keepSessionDeleteArmed(prevID) {
		m.panelMsg = "" // a re-armed gate on the removed row must not slide onto its neighbour
	}
	if len(m.sessions) == 0 {
		m.panelMsg = "no saved sessions yet"
	}
	m.refresh()
	return nil
}

// ── rendering ────────────────────────────────────────────────────────────────

// renderPanel draws the active overlay sized to fill the transcript area.
func (m *Model) renderPanel(w, h int) string {
	th := m.th
	var title string
	var rows []string

	switch m.panel {
	case panelSessions:
		title = "⟳ sessions"
		rows = m.sessionRows(w - 6)
	case panelModels:
		title = "✦ choose a model"
		rows = m.modelRows(w - 6)
	case panelThinking:
		title = "✳ choose reasoning depth"
		rows = m.thinkingRows(w - 6)
	case panelRuns:
		title = "▶ headless runs"
		rows = m.runRows(w - 6)
	case panelEvents:
		title = "☰ events"
		if m.evRunFilter != "" {
			title += th.acDetail.Render("  ·  run " + shortID(m.evRunFilter))
		} else if m.evSessionFilter {
			title += th.acDetail.Render("  ·  this session")
		}
		rows = m.eventRows(w - 6)
	case panelPlan:
		title = m.planTitle()
		rows = m.planRows(w - 6)
	case panelMemory:
		title = "❖ memory"
		rows = m.memRowsRender(w - 6)
	case panelSkills:
		title = "✦ skills"
		rows = m.skillRowsRender(w - 6)
	case panelTools:
		title = "⚒ tools"
		rows = m.toolRowsRender(w - 6)
	case panelConfig:
		title = "⚙ config"
		rows = m.cfgRowsRender(w - 6)
	case panelAgents:
		title = "◈ agents"
		rows = m.agentRowsRender(w - 6)
	case panelJobs:
		title = "◍ jobs"
		rows = m.jobRowsRender(w - 6)
	case panelQueue:
		title = "≡ queue"
		rows = m.queuePanelRows(w - 6)
	case panelStats:
		title = "⬡ stats"
		if id := shortID(m.sessionID); id != "" {
			title += th.acDetail.Render("  ·  " + id)
		}
	}

	inner := max(1, boxInner(w))
	header := th.acTitle.Render(title)
	if drawerPanel(m.panel) {
		// When the tab bar shows the active tab name inline (full or sliding
		// window), drop the redundant tab name from the left title and keep
		// only the glyph + any contextual badge so the active tab is never
		// repeated twice on one header line.
		iconOnly := title
		if sp := strings.IndexByte(title, ' '); sp > 0 && m.panel != panelPlan && m.panel != panelEvents {
			iconOnly = title[:sp]
		}
		if tabsStr, inline := m.tabBarFit(inner - lipgloss.Width(iconOnly)); inline {
			header = th.acTitle.Render(iconOnly) + tabsStr
		} else if compact, _ := m.tabBarFit(inner - lipgloss.Width(title)); compact != "" {
			header += compact
		}
	}
	if m.panel == panelSessions && m.sessQuery != "" {
		header += th.acDetail.Render("  /" + m.sessQuery)
	}
	header = ansi.Truncate(header, inner, "…")
	body := header
	if m.panelEdit != panelEditNone {
		// The live draft line doubles as the panel's status while editing.
		prompt := "search"
		switch m.panelEdit {
		case panelEditRename:
			prompt = "rename"
		case panelEditFact:
			prompt = "add " + m.memTarget + " fact"
		case panelEditShutdown:
			prompt = "shutdown"
		case panelEditRunApprove:
			prompt = "type 'approve'"
		}
		body += "\n" + th.acSel.Render(truncate(prompt+": "+collapse(m.panelDraft)+"▏", boxInner(w)))
	}
	if m.panel == panelRuns {
		if preview := m.runApprovalPreview(boxInner(w)); preview != "" {
			body += "\n" + preview
		}
	}
	if m.panelMsg != "" && (h-2-lineCount(body)) > 0 {
		body += "\n" + th.acDim.Render(truncate(collapse(m.panelMsg), boxInner(w))) // may quote server bodies
	}
	if m.panel == panelStats {
		// lipgloss Height is a minimum, never a clip: window the sheet so
		// View cannot outgrow the terminal and push the header off.
		lines := strings.Split(m.statsBody(), "\n")
		visible := max(h-2-lipgloss.Height(body), 1)
		if len(lines) > visible {
			more := len(lines) - visible + 1
			marker := truncate(fmt.Sprintf("  … +%d rows · /stats in a taller terminal", more), boxInner(w))
			lines = append(lines[:visible-1], th.acDim.Render(marker))
		}
		body += "\n" + strings.Join(lines, "\n")
		return th.acBox.Width(boxWidth(w)).Height(h - 2).Render(body)
	}
	if m.panelDetail && mgmtPanel(m.panel) {
		// Detail view replaces the list: window the wrapped block by the
		// scroll offset, clamped so the final line stays reachable.
		lines := m.mgmtDetailLines(w - 8)
		visible := h - 5 // border(2) + title(1) + breathing room
		if visible < 1 {
			visible = 1
		}
		if m.detailScroll > max(len(lines)-visible, 0) {
			m.detailScroll = max(len(lines)-visible, 0)
		}
		win := lines
		if len(lines) > visible {
			win = lines[m.detailScroll : m.detailScroll+visible]
			pos := fmt.Sprintf("  lines %d–%d/%d", m.detailScroll+1, m.detailScroll+visible, len(lines))
			if lipgloss.Width(header)+len(pos) <= boxInner(w) {
				body = header + th.acDim.Render(pos) + strings.TrimPrefix(body, header)
			}
		}
		body += "\n" + strings.Join(win, "\n")
	} else if len(rows) > 0 {
		// Window the rows around the selection to fit the remaining height
		// inside the box so the drawer never overflows the terminal.
		visible := h - 2 - lineCount(body)
		if visible > 0 {
			sel := m.panelSel
			if m.panel == panelSkills {
				sel = m.skillSelRow() // description lines shift visual rows
			}
			if len(rows) > visible {
				pos := fmt.Sprintf("  %d/%d", min(m.panelSel+1, max(m.panelLen(), 1)), max(m.panelLen(), len(rows)))
				if lipgloss.Width(header)+len(pos) <= boxInner(w) {
					body = header + th.acDim.Render(pos) + strings.TrimPrefix(body, header)
				}
			}
			body += "\n" + strings.Join(windowRows(rows, sel, visible), "\n")
		}
	}

	// acBox is exactly the rounded brand box this panel used to hand-build.
	return th.acBox.Width(boxWidth(w)).Height(h - 2).Render(body)
}

// drawerRow renders a uniform single-line drawer item: styled › chevron on
// selection, label capped safely above a minimum floor, and metadata capped
// to <=45% width and right-aligned so narrow terminals never collapse labels.
func (m *Model) drawerRow(sel bool, label, meta string, w int) string {
	th := m.th
	if w < 1 {
		return ""
	}
	if w < 3 {
		lab := truncate(label, w)
		if sel {
			return th.acSel.Render(lab)
		}
		return th.acItem.Render(lab)
	}
	metaW := 0
	metaStr := ""
	if meta != "" && w >= 16 {
		maxMeta := max(w*45/100, 8)
		if w-2-maxMeta < 12 {
			maxMeta = max(w-14, 0)
		}
		if maxMeta > 0 {
			metaStr = truncate(meta, maxMeta)
			metaW = lipgloss.Width(metaStr) + 2
		}
	}
	labelBudget := max(w-2-metaW, 1)
	lab := truncate(label, labelBudget)
	prefix, styledLab := "  ", th.acItem.Render(lab)
	if sel {
		prefix, styledLab = th.acSel.Render("› "), th.acSel.Render(lab)
	}
	if metaStr == "" {
		return prefix + styledLab
	}
	gap := max(w-2-lipgloss.Width(lab)-lipgloss.Width(metaStr), 2)
	return prefix + styledLab + strings.Repeat(" ", gap) + th.acDetail.Render(metaStr)
}

func (m *Model) sessionRows(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.sessions))
	for i, s := range m.sessions {
		task := s.Task
		if task == "" {
			task = "(untitled)"
		}
		meta := fmt.Sprintf("  %s · %d turns · %s", shortID(s.ID), s.Turns, ago(s.UpdatedAt))
		if s.InputTokens > 0 || s.OutputTokens > 0 {
			meta += fmt.Sprintf(" · ⇥%s ↦%s", human(int(s.InputTokens)), human(int(s.OutputTokens)))
		}
		if s.Pinned {
			task = "★ " + task
		}
		metaText := strings.TrimSpace(meta)
		if i == m.panelSel && m.confirm == confirmSessionDelete {
			budget := max(w-2-lipgloss.Width(meta), 8)
			task = truncate(collapse(task), budget)
			rows = append(rows, th.badgeDanger.Render("⚠ ")+th.badgeDanger.Render(task)+th.acDetail.Render(meta))
			continue
		}
		rows = append(rows, m.drawerRow(i == m.panelSel, collapse(task), metaText, w))
	}
	return rows
}

func (m *Model) modelRows(w int) []string {
	th := m.th
	entries := m.modelEntries()
	rows := make([]string, 0, len(entries))
	for i, e := range entries {
		label := e.label
		detail := ""
		if e.detail != "" {
			detail = "  " + e.detail
		}
		if e.current {
			detail += "  (current)"
		}
		label = truncate(label, w-2-lipgloss.Width(detail))
		prefix, lab := "  ", th.acItem.Render(label)
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(label)
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

func (m *Model) thinkingRows(w int) []string {
	th := m.th
	entries := m.thinkingEntries()
	rows := make([]string, 0, len(entries))
	for i, e := range entries {
		detail := ""
		if e.detail != "" {
			detail = "  " + e.detail
		}
		if e.current {
			detail += "  (current)"
		}
		label := truncate(e.label, w-2-lipgloss.Width(detail))
		prefix, lab := "  ", th.acItem.Render(label)
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(label)
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

// windowRows returns at most n rows centered on sel.
func windowRows(rows []string, sel, n int) []string {
	if len(rows) <= n {
		return rows
	}
	start := sel - n/2
	if start < 0 {
		start = 0
	}
	if start+n > len(rows) {
		start = len(rows) - n
	}
	return rows[start : start+n]
}

// shortID trims a session ID for display.
func shortID(id string) string {
	// Ids come off the wire: strip escapes and cut on a rune boundary.
	id = collapse(id)
	if r := []rune(id); len(r) > 17 {
		return string(r[:17]) + "…"
	}
	return id
}

// fileSafeID maps a wire id to a filename fragment: anything outside
// [A-Za-z0-9._-] becomes '_', so a hostile id cannot add path separators.
func fileSafeID(id string) string {
	return strings.Map(func(r rune) rune {
		if validSessionID(string(r)) {
			return r
		}
		return '_'
	}, shortID(id))
}

// shortHash trims a hex hash to its first 12 characters.
func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// ago renders a coarse relative time.
func ago(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
