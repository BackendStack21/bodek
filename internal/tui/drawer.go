package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/BackendStack21/bodek/internal/client"
)

// ── the drawer ──────────────────────────────────────────────────────────────
//
// One tabbed frame hosts every management surface, so integrations scale as
// tabs instead of modalities. ]/[ cycle, digits jump, esc closes — the same
// grammar across every tab. The models picker (^O) stays its own overlay.

// tabBar renders the drawer's tab strip: the active tab in accent, the rest
// muted, with digit shortcuts taught inline. When all 10 tabs exceed maxw,
// renders a sliding window of neighboring tabs around the active tab
// ("‹ 3 agents · 4 jobs · 5 events ›  4/10") instead of collapsing everything
// to a bare position readout.
func (m *Model) tabBar(maxw int) string {
	s, _ := m.tabBarFit(maxw)
	return s
}

// tabBarFit renders the tab strip within maxw (0 = unconstrained, <0 = no
// room) and reports whether the active tab's name is rendered inline.
func (m *Model) tabBarFit(maxw int) (string, bool) {
	if maxw < 0 {
		return "", false
	}
	tabs := drawerTabs()
	rendered := make([]string, len(tabs))
	widths := make([]int, len(tabs))
	activeIdx := 0
	for i, t := range tabs {
		shot := fmt.Sprintf("%d", i+1)
		if i == 9 {
			shot = "0"
		}
		label := fmt.Sprintf("%s %s", shot, t.name)
		if t.mode == m.panel {
			rendered[i] = m.th.acSel.Render(label)
			activeIdx = i
		} else {
			rendered[i] = m.th.acDetail.Render(label)
		}
		widths[i] = lipgloss.Width(label)
	}
	sep := m.th.footerSep.Render(" · ")
	const sepW = 3
	full := "  " + strings.Join(rendered, sep)
	if maxw == 0 || lipgloss.Width(full) <= maxw {
		return full, true
	}
	// Sliding window around activeIdx with ‹ / › overflow arrows and pos readout.
	posStr := fmt.Sprintf("  %d/%d", activeIdx+1, len(tabs))
	budget := maxw - 2 - len(posStr) - 4 // leading "  ", posStr, and up to "‹ " + " ›"
	if budget < widths[activeIdx] {
		compact := fmt.Sprintf("tab %d/%d", activeIdx+1, len(tabs))
		if len(compact)+2 <= maxw {
			return "  " + m.th.acDetail.Render(compact), false
		}
		short := fmt.Sprintf(" %d/%d", activeIdx+1, len(tabs))
		if len(short) <= maxw {
			return m.th.acDetail.Render(short), false
		}
		return "", false
	}
	lo, hi := activeIdx, activeIdx
	used := widths[activeIdx]
	for {
		expanded := false
		if hi+1 < len(tabs) && used+sepW+widths[hi+1] <= budget {
			hi++
			used += sepW + widths[hi]
			expanded = true
		}
		if lo-1 >= 0 && used+sepW+widths[lo-1] <= budget {
			lo--
			used += sepW + widths[lo]
			expanded = true
		}
		if !expanded {
			break
		}
	}
	var b strings.Builder
	b.WriteString("  ")
	if lo > 0 {
		b.WriteString(m.th.acDim.Render("‹ "))
	}
	b.WriteString(strings.Join(rendered[lo:hi+1], sep))
	if hi < len(tabs)-1 {
		b.WriteString(m.th.acDim.Render(" ›"))
	}
	b.WriteString(m.th.acDim.Render(posStr))
	return b.String(), true
}

// runPollEvery is the runs-tab refresh cadence while visible (spec: poll
// headless runs every 3s).
const runPollEvery = 3 * time.Second

// runsTickMsg re-arms the runs-tab poll.
type runsTickMsg struct{ seq int }

// runsMsg carries a runs fetch.
type runsMsg struct {
	runs []client.Run
	err  error
}

// eventsMsg carries an events fetch; seq stamps the eventsTabSeq it was
// armed under so a late landing cannot clobber a newer filter state.
type eventsMsg struct {
	events []client.RuntimeEvent
	err    error
	seq    int
}

// runActionMsg reports a run cancel / approval-answer outcome.
type runActionMsg struct{ err error }

// runStartedMsg reports a headless run started via /run or the palette.
type runStartedMsg struct {
	run client.Run
	err error
}

// startHeadlessRun submits a headless REST run (fresh session — it never
// races the interactive conversation) and opens the runs tab on success.
func (m *Model) startHeadlessRun(prompt string) tea.Cmd {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return m.transientNoteCmd("/run needs a prompt — type one or use the palette with a draft")
	}
	cl := m.cl
	thinking := thinkingWire(m.thinking)
	// The run is a fresh session, so the interactive one has not switched
	// yet: keep the pending choice for its next turn, as the header says.
	model := m.pendModel
	return func() tea.Msg {
		run, err := cl.StartRun(prompt, client.RunOpts{Model: model, Thinking: thinking})
		return runStartedMsg{run: run, err: err}
	}
}

func (m *Model) handleRunStarted(msg runStartedMsg) tea.Cmd {
	if msg.err != nil {
		return m.transientNoteCmd("headless run failed: " + msg.err.Error())
	}
	note := m.transientNoteCmd("headless run started · " + shortID(msg.run.ID))
	m.refresh()
	return tea.Batch(note, m.openRuns())
}

// ── agents tab ──────────────────────────────────────────────────────────────

// openAgents opens the sub-agent registry tab (GET /api/subagents snapshot).
func (m *Model) openAgents() tea.Cmd {
	m.panel = panelAgents
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelMsg = "loading sub-agents…"
	m.relayout()
	m.refresh()
	if m.cl == nil {
		return nil // no connection: nothing to fetch, nothing to poll
	}
	return tea.Batch(m.fetchAgents(), m.armAgentsPoll())
}

// fetchAgents refetches the registry snapshot; r re-runs it while open.
func (m *Model) fetchAgents() tea.Cmd {
	if m.cl == nil {
		return nil
	}
	cl := m.cl
	return func() tea.Msg {
		entries, err := cl.Subagents("")
		return mgmtMsg{tab: panelAgents, sag: entries, err: err}
	}
}

const agentsPollEvery = 3 * time.Second

// kickAgentsFetch refreshes the open agents tab immediately on a wire
// subagent_state frame — the same push-beats-poll pattern kickJobsFetch
// uses for bg_job frames. The 3s chain stays as the fallback.
func (m *Model) kickAgentsFetch() tea.Cmd {
	if m.panel != panelAgents || m.cl == nil {
		return nil
	}
	return m.fetchAgents()
}

// agentsTickMsg re-arms the agents-tab poll (runsTickMsg pattern) — the
// registry is a live view while visible, not a stale snapshot.
type agentsTickMsg struct{ seq int }

// armAgentsPoll schedules the next registry refresh while the tab is visible.
func (m *Model) armAgentsPoll() tea.Cmd {
	m.agentsSeq++
	seq := m.agentsSeq
	return tea.Tick(agentsPollEvery, func(time.Time) tea.Msg {
		return agentsTickMsg{seq: seq}
	})
}

// handleAgentsTick refetches the snapshot only for the newest generation on
// the visible tab — stale ticks and closed tabs drop silently.
func (m *Model) handleAgentsTick(msg agentsTickMsg) tea.Cmd {
	if msg.seq != m.agentsSeq || m.panel != panelAgents {
		return nil
	}
	return m.fetchAgents()
}

// stopSelectedAgent arms the two-step stop gate on the highlighted registry
// row — the same confirmStopAgent the transcript's /stop uses, resolved
// through the cross-turn live registry.
func (m *Model) stopSelectedAgent() tea.Cmd {
	if m.panelSel >= len(m.agentsReg) {
		return m.transientNoteCmd("no sub-agent selected")
	}
	e := m.agentsReg[m.panelSel]
	if e.Phase == "finished" {
		return m.transientNoteCmd("sub-agent already finished")
	}
	label := truncate(collapse(e.Goal), 24)
	if label == "" {
		label = shortID(e.TaskID)
	}
	return m.armStopAgent(e.TaskID, label)
}

// jumpToAgentStep closes the drawer onto the transcript step that owns the
// selected task, expanded — the registry jumps to the thing it describes.
func (m *Model) jumpToAgentStep() tea.Cmd {
	if m.panelSel >= len(m.agentsReg) {
		return nil
	}
	taskID := m.agentsReg[m.panelSel].TaskID
	for i := range m.msgs {
		for j := range m.msgs[i].steps {
			if m.msgs[i].steps[j].card(taskID) == nil {
				continue
			}
			if a := m.msgs[i].steps[j].card(taskID); a != nil {
				m.msgs[i].steps[j].setAgentFocus(a.idx)
			}
			m.msgs[i].steps[j].expanded = true
			clearStepBlockCache(&m.msgs[i].steps[j])
			m.invalidateMsgBlock(i) // the cached prefix embeds this block
			m.panel = panelNone
			m.relayout()
			m.scrollToMessage(i)
			m.refresh()
			return nil
		}
	}
	return m.transientNoteCmd("no transcript card for this task (resumed or foreign run)")
}

// drawerTab is one tab of the management drawer.
type drawerTab struct {
	name string
	mode panelMode
	open func(m *Model) tea.Cmd
}

var staticDrawerTabs = []drawerTab{
	{"sessions", panelSessions, func(m *Model) tea.Cmd { return m.openSessions() }},
	{"runs", panelRuns, func(m *Model) tea.Cmd { return m.openRuns() }},
	{"agents", panelAgents, func(m *Model) tea.Cmd { return m.openAgents() }},
	{"jobs", panelJobs, func(m *Model) tea.Cmd { return m.openJobs() }},
	{"events", panelEvents, func(m *Model) tea.Cmd { return m.openEvents() }},
	{"plan", panelPlan, func(m *Model) tea.Cmd { return m.openPlan() }},
	{"memory", panelMemory, func(m *Model) tea.Cmd { return m.openMemory() }},
	{"skills", panelSkills, func(m *Model) tea.Cmd { return m.openSkills() }},
	{"tools", panelTools, func(m *Model) tea.Cmd { return m.openTools() }},
	{"config", panelConfig, func(m *Model) tea.Cmd { return m.openConfig() }},
}

// drawerTabs lists the drawer's tabs in display order. Every management
// surface is a tab: the same ]/[ cycle, digit jump, strip, and r/⏎ refresh
// grammar governs every tab.
func drawerTabs() []drawerTab {
	return staticDrawerTabs
}

// drawerPanel reports whether the active panel is a drawer tab.
func drawerPanel(p panelMode) bool {
	switch p {
	case panelSessions, panelRuns, panelAgents, panelJobs, panelEvents,
		panelPlan, panelMemory, panelSkills, panelTools, panelConfig:
		return true
	}
	return false
}

// switchDrawerTab moves the drawer to another tab, preserving nothing — each
// tab owns its state and fetches fresh on open.
func (m *Model) switchDrawerTab(mode panelMode) tea.Cmd {
	m.confirm = confirmNone // a gate never survives a tab change
	m.clearPanelEdit()      // nor does a panel edit or friction gate
	m.panelDetail = false   // nor does an open detail view
	m.detailScroll = 0
	m.mcpJump = false // nor does the /mcp one-shot focus
	m.mcpFocus = ""
	for _, t := range drawerTabs() {
		if t.mode == mode {
			return t.open(m)
		}
	}
	return nil
}

// cycleDrawerTab steps through the tabs (dir ±1).
func (m *Model) cycleDrawerTab(dir int) tea.Cmd {
	tabs := drawerTabs()
	for i, t := range tabs {
		if t.mode == m.panel {
			next := (i + dir + len(tabs)) % len(tabs)
			return m.switchDrawerTab(tabs[next].mode)
		}
	}
	return nil
}

// ── runs tab ────────────────────────────────────────────────────────────────

func (m *Model) openRuns() tea.Cmd {
	m.panel = panelRuns
	m.panelSel = 0
	m.runs = nil // a stale list would mis-anchor the first poll and target old rows
	m.clearPanelEdit()
	m.panelMsg = "loading runs…"
	m.relayout()
	m.refresh()
	return m.fetchRuns()
}

// runsSeq guards against a stale poll tick after the tab closed.
func (m *Model) armRunPoll() tea.Cmd {
	seq := m.runsSeq + 1
	m.runsSeq = seq
	return tea.Tick(runPollEvery, func(time.Time) tea.Msg {
		return runsTickMsg{seq: seq}
	})
}

func (m *Model) fetchRuns() tea.Cmd {
	cl := m.cl
	return func() tea.Msg {
		runs, err := cl.Runs()
		return runsMsg{runs: runs, err: err}
	}
}

func (m *Model) handleRunsMsg(msg runsMsg) {
	if msg.err != nil {
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	// Anchor the selection by run id: a/D/t/c act on the highlighted run,
	// so a poll that inserts or reaps rows must not slide it onto another.
	prevID := ""
	if m.panelSel < len(m.runs) {
		prevID = m.runs[m.panelSel].ID
	}
	m.runs = msg.runs
	for i, r := range m.runs {
		if prevID != "" && r.ID == prevID {
			m.panelSel = i
			break
		}
	}
	if m.panelSel >= len(m.runs) {
		m.panelSel = max(len(m.runs)-1, 0)
	}
	if len(m.runs) == 0 {
		m.panelMsg = "no headless runs — start one from the palette or /run"
	} else {
		m.panelMsg = ""
	}
	if m.panelEdit == panelEditRunApprove && m.findRunApproval(m.runApprRunID, m.runApprID) == nil {
		m.clearPanelEdit()
		m.panelMsg = "approval no longer pending"
	}
}

func (m *Model) handleRunsTick(msg runsTickMsg) tea.Cmd {
	if m.panel != panelRuns || msg.seq != m.runsSeq {
		return nil // tab closed or superseded
	}
	// The fetch's runsMsg re-arms the next tick — exactly one armed tick
	// exists per cycle, and closing the tab drains the chain.
	return m.fetchRuns()
}

// selectedRun returns the highlighted run, if any.
func (m *Model) selectedRun() *client.Run {
	if m.panel == panelRuns && m.panelSel < len(m.runs) {
		return &m.runs[m.panelSel]
	}
	return nil
}

// runApprovalsMsg carries a dedicated pending-approvals refresh for one run.
type runApprovalsMsg struct {
	runID   string
	pending []client.RunApproval
	err     error
}

// refreshSelectedRunApprovals re-reads the highlighted run's pending
// approvals through GET /api/runs/{id}/approvals — the light refresh while
// a run sits in waiting_approval (no run detail, no event tail).
func (m *Model) refreshSelectedRunApprovals() tea.Cmd {
	r := m.selectedRun()
	if r == nil {
		return nil
	}
	cl := m.cl
	id := r.ID
	return func() tea.Msg {
		pending, err := cl.RunApprovals(id)
		return runApprovalsMsg{runID: id, pending: pending, err: err}
	}
}

func (m *Model) handleRunApprovals(msg runApprovalsMsg) tea.Cmd {
	if msg.err != nil {
		return m.transientNoteCmd("approvals refresh failed: " + msg.err.Error())
	}
	for i := range m.runs {
		if m.runs[i].ID == msg.runID {
			m.runs[i].PendingApprovals = msg.pending
			break
		}
	}
	if m.panelEdit == panelEditRunApprove && m.findRunApproval(m.runApprRunID, m.runApprID) == nil {
		m.clearPanelEdit()
		m.panelMsg = "approval no longer pending"
	}
	m.refresh()
	if n := len(msg.pending); n > 0 {
		note := fmt.Sprintf("%d pending approval", n)
		if n > 1 {
			note += "s"
		}
		return m.transientNoteCmd(note + " · " + shortID(msg.runID))
	}
	return m.transientNoteCmd("no pending approvals · " + shortID(msg.runID))
}

// cancelSelectedRun aborts the highlighted headless run.
func (m *Model) cancelSelectedRun() tea.Cmd {
	r := m.selectedRun()
	if r == nil || r.Terminal() {
		return nil
	}
	cl := m.cl
	id := r.ID
	return func() tea.Msg {
		return runActionMsg{err: cl.CancelRun(id)}
	}
}

// answerSelectedRunApproval answers the highlighted run's first pending
// approval (a second answer re-fetches the queue — the poll refreshes it).
// Friction-gated approvals enter the typed confirmation editor instead of
// approving on a single keypress.
func (m *Model) answerSelectedRunApproval(action string) tea.Cmd {
	r := m.selectedRun()
	if r == nil || len(r.PendingApprovals) == 0 {
		return nil
	}
	ap := r.PendingApprovals[0]
	if action == "trust" && (!ap.AllowTrust || ap.Friction) {
		return nil
	}
	if action == "approve" && ap.Friction {
		m.panelEdit = panelEditRunApprove
		m.panelDraft = ""
		m.runApprRunID = r.ID
		m.runApprID = ap.ID
		m.refresh()
		return nil
	}
	cl := m.cl
	runID, apID := r.ID, ap.ID
	return func() tea.Msg {
		return runActionMsg{err: cl.AnswerRunApproval(runID, apID, action)}
	}
}

// findRunApproval looks up a specific pending approval by (runID, apID).
func (m *Model) findRunApproval(runID, apID string) *client.RunApproval {
	for i := range m.runs {
		if m.runs[i].ID != runID {
			continue
		}
		for j := range m.runs[i].PendingApprovals {
			if m.runs[i].PendingApprovals[j].ID == apID {
				return &m.runs[i].PendingApprovals[j]
			}
		}
		return nil
	}
	return nil
}

// confirmRunApprove submits a friction-gated headless-run approval once the
// operator types the literal confirmation word.
func (m *Model) confirmRunApprove() tea.Cmd {
	if strings.TrimSpace(m.panelDraft) != frictionWord {
		m.panelDraft = "" // mistyped word resets — retyping is the point
		m.refresh()
		return nil
	}
	runID, apID := m.runApprRunID, m.runApprID
	m.clearPanelEdit()
	if m.findRunApproval(runID, apID) == nil {
		m.panelMsg = "approval no longer pending"
		m.refresh()
		return nil
	}
	m.refresh()
	cl := m.cl
	return func() tea.Msg {
		return runActionMsg{err: cl.AnswerRunApproval(runID, apID, "approve")}
	}
}

// runApprovalPreview renders the selected run's head pending approval (or the
// exact approval locked by an active friction gate) so the operator always
// sees the risk, command, description, and friction gate before deciding.
func (m *Model) runApprovalPreview(w int) string {
	var ap *client.RunApproval
	if m.panelEdit == panelEditRunApprove {
		ap = m.findRunApproval(m.runApprRunID, m.runApprID)
	}
	if ap == nil {
		r := m.selectedRun()
		if r == nil || len(r.PendingApprovals) == 0 {
			return ""
		}
		ap = &r.PendingApprovals[0]
	}
	th := m.th
	head := "⚠ pending approval"
	if risk := collapse(ap.Risk); risk != "" {
		head += " · " + risk
	}
	if ap.Friction {
		head += " · friction (type 'approve')"
	}
	line1 := th.badgeDanger.Render(truncate(head, w))
	cmd := strings.ReplaceAll(visibleInvocation(ap.Command), "\n", `\n`)
	if desc := collapse(ap.Description); desc != "" {
		if cmd != "" {
			cmd += " — " + desc
		} else {
			cmd = desc
		}
	}
	if cmd == "" {
		return line1
	}
	return line1 + "\n" + th.acItem.Render(truncate("  "+cmd, w))
}

func (m *Model) handleRunAction(msg runActionMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "run action failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	return m.fetchRuns()
}

// runStatusGlyph renders a run's status at a glance.
func runStatusGlyph(r client.Run) string {
	switch r.Status {
	case "running":
		return "▶"
	case "waiting_approval":
		return "◷"
	case "completed":
		return "✓"
	case "failed":
		return "✗"
	case "cancelled":
		return "⊘"
	}
	return "·"
}

func (m *Model) runRows(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.runs))
	for i, r := range m.runs {
		meta := fmt.Sprintf("  %s · %s", shortID(r.ID), collapse(r.Status))
		if !r.StartedAt.IsZero() {
			if r.EndedAt.IsZero() {
				meta += " · " + formatDuration(time.Since(r.StartedAt))
			} else {
				meta += " · " + formatDuration(r.EndedAt.Sub(r.StartedAt))
			}
		}
		if r.InputTokens > 0 || r.OutputTokens > 0 {
			meta += fmt.Sprintf(" · ⇥%s ↦%s", human(int(r.InputTokens)), human(int(r.OutputTokens)))
		}
		if n := len(r.PendingApprovals); n > 0 {
			meta += " · ⚠ " + plural(n, "approval", "approvals")
		}
		label := runStatusGlyph(r) + "  " + orDash(collapse(r.Model))
		if r.Result != "" {
			label += "  —  " + truncate(collapse(r.Result), 30)
		} else if r.Error != "" {
			label += "  —  " + truncate(collapse(r.Error), 30)
		}
		budget := w - 2
		label = truncate(label, budget-lipgloss.Width(meta))
		rows = append(rows, m.renderRunStatus(i, label)+th.acDetail.Render(meta))
	}
	return rows
}

// renderRunStatus styles a run row with selection state.
func (m *Model) renderRunStatus(i int, label string) string {
	if i == m.panelSel {
		return m.th.acSel.Render("› " + label)
	}
	return m.th.acItem.Render("  " + label)
}

// ── events tab ──────────────────────────────────────────────────────────────

// eventsPollEvery is the events-tab refresh cadence while visible — the
// ring is live server-side, so the view must not be a frozen slice.
const eventsPollEvery = 3 * time.Second

// eventsTickMsg re-arms the events-tab poll (runsTickMsg pattern).
type eventsTickMsg struct{ seq int }

// armEventsPoll schedules the next events refresh while the tab is visible.
func (m *Model) armEventsPoll() tea.Cmd {
	m.eventsTabSeq++
	seq := m.eventsTabSeq
	return tea.Tick(eventsPollEvery, func(time.Time) tea.Msg {
		return eventsTickMsg{seq: seq}
	})
}

// handleEventsTick refetches the ring only for the newest generation on the
// visible tab — stale ticks and closed tabs drop silently.
func (m *Model) handleEventsTick(msg eventsTickMsg) tea.Cmd {
	if msg.seq != m.eventsTabSeq || m.panel != panelEvents {
		return nil
	}
	if m.cl == nil {
		return nil // no connection: nothing to poll
	}
	return m.fetchEvents()
}

func (m *Model) openEvents() tea.Cmd {
	m.panel = panelEvents
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelMsg = "loading events…"
	m.eventsTabSeq++ // in-flight fetches from a previous view state are stale
	m.relayout()
	m.refresh()
	if m.cl == nil {
		return nil // no connection: nothing to fetch, nothing to poll
	}
	// The fetch stays the single returned cmd so exec()-style tests keep
	// working; the first eventsMsg arms the poll chain (see Update).
	return m.fetchEvents()
}

func (m *Model) fetchEvents() tea.Cmd {
	cl := m.cl
	rid, sid := "", ""
	if m.evRunFilter != "" {
		rid = m.evRunFilter // drill-in wins: one run's trail
	} else if m.evSessionFilter {
		sid = m.sessionID
	}
	seq := m.eventsTabSeq // stamp: a late landing must not clobber a newer filter state
	return func() tea.Msg {
		evs, err := cl.RuntimeEvents(100, rid, sid)
		return eventsMsg{events: evs, err: err, seq: seq}
	}
}

// toggleEventFilter flips the this-session filter (clearing any run
// drill-in — filters are exclusive) and refetches.
func (m *Model) toggleEventFilter() tea.Cmd {
	m.evSessionFilter = !m.evSessionFilter
	if m.evSessionFilter {
		m.evRunFilter = ""
	}
	m.eventsTabSeq++ // the in-flight unfiltered poll must not clobber the new filter
	return m.fetchEvents()
}

// clearEventFilters drops every events filter and refetches the whole ring.
func (m *Model) clearEventFilters() tea.Cmd {
	m.evRunFilter = ""
	m.evSessionFilter = false
	m.eventsTabSeq++
	return m.fetchEvents()
}

// drillIntoRunEvents opens the events tab scoped to the highlighted run —
// its execution trail from the runtime-event ring.
func (m *Model) drillIntoRunEvents() tea.Cmd {
	r := m.selectedRun()
	if r == nil {
		return nil
	}
	m.evRunFilter = r.ID
	m.evSessionFilter = false
	return m.openEvents()
}

func (m *Model) handleEventsMsg(msg eventsMsg) {
	if msg.seq != 0 && msg.seq != m.eventsTabSeq {
		return // a fetch armed before a filter change / reopen — stale
	}
	if msg.err != nil {
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	m.feed = msg.events
	m.panelSel = max(0, min(m.panelSel, len(m.feed)-1)) // shrink clamps the selection
	if len(m.feed) == 0 {
		m.panelMsg = "no runtime events yet — every WS prompt and REST run feeds this ring"
	} else {
		m.panelMsg = ""
	}
}

func (m *Model) eventRows(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.feed))
	// Newest last (server order is oldest-first) so the ring reads like a log
	// tail; the selection windows around whatever the user picks.
	for i, ev := range m.feed {
		ts := ""
		if !ev.Timestamp.IsZero() {
			ts = ev.Timestamp.Format("15:04:05")
		}
		label := ts + "  " + collapse(ev.Type)
		if ev.Tool != "" {
			label += " · " + collapse(ev.Tool)
		}
		if ev.Iteration > 0 {
			label += fmt.Sprintf(" · iter %d", ev.Iteration)
		}
		detail := ""
		if ev.SessionID != "" {
			detail = "  " + shortID(ev.SessionID)
		}
		row := truncate(label, w-2-lipgloss.Width(detail))
		if i == m.panelSel {
			rows = append(rows, th.acSel.Render("› "+row)+th.acDetail.Render(detail))
			continue
		}
		rows = append(rows, th.acItem.Render("  "+row)+th.acDetail.Render(detail))
	}
	return rows
}
