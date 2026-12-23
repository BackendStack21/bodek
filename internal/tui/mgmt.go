package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/BackendStack21/bodek/internal/client"
)

// ── management tabs: memory · skills · tools · config ───────────────────────
//
// The remaining REST surface lands as drawer tabs with the same grammar as
// sessions/runs/events. Each tab is rows + a small action set; provenance and
// trust gates render as badges, never bare colors.

// mgmtMsg carries one management fetch. tab routes it.
type mgmtMsg struct {
	tab  panelMode
	mem  client.MemoryView
	skl  []client.Skill
	tls  []client.Tool
	mcpN int
	mcp  []client.MCPServer
	cfg  map[string]any
	usr  client.Usage
	con  []client.Connection
	sag  []client.SubagentEntry
	err  error
}

// memRow is one selectable memory row.
type memRow struct {
	kind          string // "user" | "env" | "episode"
	text          string
	sessionID     string   // episodes: promote target
	summarySHA256 string   // episodes: raw-text hash ("" = unreadable, cannot promote)
	sources       []string // episodes: taint sources
}

// toolRow is one selectable tools/config row.
type toolRow struct {
	kind string // "tool" | "mcp"
	text string
	dim  string
	id   string            // mcp: server name
	srv  *client.MCPServer // mcp: full record for the detail view
}

// cfgRow is one config/usage/connection row.
type cfgRow struct {
	kind string // "cfg" | "usage" | "conn"
	k    string
	v    string
	id   string // conn: kickable id
	raw  string // cfg: pretty JSON when v is the "·" marker (detail view)
}

// mgmtActionMsg reports a mutation outcome (delete/promote/consolidate/
// add/kick); success refetches the tab.
type mgmtActionMsg struct {
	tab panelMode
	err error
}

// panelEditMode for the memory add-fact editor.
const panelEditFact panelEditMode = 3

// panelEditShutdown is the typed death-gate for POST /api/shutdown — the
// literal word "shutdown", exactly like the approval friction gate: killing
// the server (possibly the one bodek spawned and rides) must never be one
// accidental keypress away.
const panelEditShutdown panelEditMode = 4

// panelEditRunApprove is the typed friction gate for headless-run approvals
// in /runs when ap.Friction is set — mirrors the interactive approval gate.
const panelEditRunApprove panelEditMode = 5

// shutdownDoneMsg reports the shutdown request outcome.
type shutdownDoneMsg struct{ err error }

// startShutdownConfirm opens the typed confirmation on the config tab.
func (m *Model) startShutdownConfirm() tea.Cmd {
	m.panelEdit = panelEditShutdown
	m.panelDraft = ""
	m.refresh()
	return nil
}

// confirmShutdown fires the request once the typed word matches.
func (m *Model) confirmShutdown() tea.Cmd {
	if strings.TrimSpace(m.panelDraft) != "shutdown" {
		m.panelDraft = "" // a mistyped word resets — retyping is the point
		m.refresh()
		return nil
	}
	m.panelEdit = panelEditNone
	m.panelDraft = ""
	m.shutdownReq = true // the socket drop that follows is expected
	m.refresh()
	cl := m.cl
	return func() tea.Msg { return shutdownDoneMsg{err: cl.Shutdown()} }
}

func (m *Model) openMemory() tea.Cmd {
	m.panel = panelMemory
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.panelMsg = "loading memory…"
	m.relayout()
	m.refresh()
	cl := m.cl
	if cl == nil {
		return nil
	}
	return func() tea.Msg {
		mem, err := cl.Memory()
		return mgmtMsg{tab: panelMemory, mem: mem, err: err}
	}
}

// kickMemoryFetch refreshes the open memory tab on a memory_event wire
// frame (kick pattern, jobs-tab) so facts written mid-session appear.
func (m *Model) kickMemoryFetch() tea.Cmd {
	if m.panel != panelMemory || m.cl == nil {
		return nil
	}
	cl := m.cl
	return func() tea.Msg {
		mem, err := cl.Memory()
		return mgmtMsg{tab: panelMemory, mem: mem, err: err}
	}
}

func (m *Model) openSkills() tea.Cmd {
	m.panel = panelSkills
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.panelMsg = "loading skills…"
	m.relayout()
	m.refresh()
	cl := m.cl
	return func() tea.Msg {
		skl, err := cl.Skills()
		return mgmtMsg{tab: panelSkills, skl: skl, err: err}
	}
}

func (m *Model) openTools() tea.Cmd {
	m.panel = panelTools
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.panelMsg = "loading tools…"
	m.relayout()
	m.refresh()
	cl := m.cl
	return func() tea.Msg {
		tls, n, err := cl.Tools()
		msg := mgmtMsg{tab: panelTools, tls: tls, mcpN: n, err: err}
		msg.mcp, _ = cl.MCPServers()
		return msg
	}
}

func (m *Model) openConfig() tea.Cmd {
	m.panel = panelConfig
	m.panelSel = 0
	m.clearPanelEdit()
	m.panelDetail = false
	m.detailScroll = 0
	m.panelMsg = "loading config…"
	m.relayout()
	m.refresh()
	cl := m.cl
	return func() tea.Msg {
		cfg, err := cl.ConfigView()
		msg := mgmtMsg{tab: panelConfig, cfg: cfg, err: err}
		msg.usr, _ = cl.Usage()
		msg.con, _ = cl.Connections()
		return msg
	}
}

func (m *Model) handleMgmtMsg(msg mgmtMsg) {
	if m.panel != msg.tab {
		return
	}
	if msg.err != nil {
		// A failed fetch consumes the one-shot /mcp focus like a
		// successful one — it must not leak into the next Tools load.
		m.mcpJump = false
		m.mcpFocus = ""
		m.panelMsg = "error: " + msg.err.Error()
		return
	}
	switch msg.tab {
	case panelMemory:
		// Anchor the selection by identity across rebuilds: a fact inserted
		// above the selection must not silently swap the open detail.
		var sel string
		var prev memRow
		if m.panelSel >= 0 && m.panelSel < len(m.memRows) {
			prev = m.memRows[m.panelSel]
			sel = prev.text
		}
		m.memView = msg.mem
		m.memRows = buildMemRows(msg.mem)
		m.pendingMemReload = false // a fresh listing supersedes any stale-row failure
		m.panelSel = anchorRow(m.panelSel, m.memRows, sel)
		armed := m.confirm == confirmFactDelete || m.confirm == confirmEpisodePromote ||
			m.confirm == confirmEpisodeDiscard
		if armed {
			// The gate acts on the row at confirm time: re-find the exact
			// confirmed row (the same text can exist under user and env, or
			// as two episodes), and disarm when it is gone — y must never
			// act on a row the operator did not confirm.
			armed = false
			for i, r := range m.memRows {
				if sameMemRow(r, prev) {
					m.panelSel, armed = i, true
					break
				}
			}
			if !armed {
				m.confirm = confirmNone
			}
		}
		switch {
		case armed:
			// keep the visible "delete …?" prompt for the still-armed gate
		case len(m.memRows) == 0:
			m.panelMsg = "no facts or pending episodes"
		default:
			m.panelMsg = ""
		}
	case panelSkills:
		m.skills = msg.skl
		if len(msg.skl) == 0 {
			m.panelMsg = "no skills discovered"
		} else {
			m.panelMsg = ""
		}
	case panelTools:
		m.toolRows = buildToolRows(msg.tls, msg.mcp)
		if len(m.toolRows) == 0 {
			m.panelMsg = "no tools registered"
		} else {
			m.panelMsg = fmt.Sprintf("%d built-ins · %d MCP servers", len(msg.tls), msg.mcpN)
		}
		// One-shot /mcp focus: land on the first MCP row (bare) or the
		// named server (case-insensitive). Consumed exactly once.
		notFound := false
		if m.mcpJump {
			m.mcpJump = false
			focus := m.mcpFocus
			m.mcpFocus = ""
			if focus != "" {
				for i, r := range m.toolRows {
					if r.kind == "mcp" && strings.EqualFold(r.id, focus) {
						m.panelSel = i
						break
					}
				}
				if r := m.toolSelected(); r == nil || r.kind != "mcp" || !strings.EqualFold(r.id, focus) {
					m.panelMsg = fmt.Sprintf("no MCP server named %q — /mcp lists all", focus)
					notFound = true
				}
			} else {
				for i, r := range m.toolRows {
					if r.kind == "mcp" {
						m.panelSel = i
						break
					}
				}
			}
		}
		if msg.mcpN == 0 && len(m.toolRows) > 0 && !notFound {
			m.panelMsg = fmt.Sprintf("%d built-ins · no MCP servers configured", len(msg.tls))
		}
	case panelConfig:
		m.cfgRows = buildCfgRows(msg.cfg, msg.usr, msg.con)
		m.panelMsg = ""
	case panelAgents:
		// Anchor the selection by TaskID across rebuilds: a registry insert
		// above must not silently re-target the stop gate.
		var selTask string
		if m.panelSel >= 0 && m.panelSel < len(m.agentsReg) {
			selTask = m.agentsReg[m.panelSel].TaskID
		}
		m.agentsReg = msg.sag
		for i := range m.agentsReg {
			if m.agentsReg[i].TaskID == selTask {
				m.panelSel = i
				break
			}
		}
		if len(msg.sag) == 0 {
			m.panelMsg = "no sub-agent activity recorded"
		} else if m.confirm != confirmStopAgent {
			m.panelMsg = "" // keep the armed stop gate's prompt visible
		}
	}
	if m.panelSel >= m.panelLen() {
		m.panelSel = max(m.panelLen()-1, 0)
	}
}

// anchorRow re-locates a selection by its row text after a rebuild: an
// insert above must not silently change what the selection points at. Falls
// back to clamping when the row vanished.
// sameMemRow reports whether two rows name the same fact or episode.
func sameMemRow(a, b memRow) bool {
	return a.kind == b.kind && a.text == b.text && a.sessionID == b.sessionID &&
		a.summarySHA256 == b.summarySHA256
}

func anchorRow(prev int, rows []memRow, text string) int {
	if text != "" {
		for i := range rows {
			if rows[i].text == text {
				return i
			}
		}
	}
	return max(0, min(prev, len(rows)-1))
}

func buildMemRows(v client.MemoryView) []memRow {
	var rows []memRow
	for _, target := range []string{"user", "env"} {
		for _, f := range v.Facts[target] {
			rows = append(rows, memRow{kind: target, text: f})
		}
	}
	for _, e := range v.Episodes.Pending {
		rows = append(rows, memRow{kind: "episode", text: e.Summary, sessionID: e.SessionID,
			summarySHA256: e.SummarySHA256, sources: e.Provenance.Sources})
	}
	return rows
}

func buildToolRows(tools []client.Tool, servers []client.MCPServer) []toolRow {
	rows := make([]toolRow, 0, len(tools)+len(servers))
	for _, t := range tools {
		state := "on"
		if !t.Enabled {
			state = "off"
		}
		rows = append(rows, toolRow{kind: "tool", text: t.Name, dim: state})
	}
	for _, s := range servers {
		detail := s.Command
		if s.Enabled {
			detail += " · enabled"
		} else {
			detail += " · disabled"
		}
		if s.Project {
			detail += " · project"
		}
		if s.AutoApprove {
			detail += " · auto-approve"
		}
		rows = append(rows, toolRow{kind: "mcp", text: s.Name, dim: detail, id: s.Name, srv: &s})
	}
	return rows
}

func buildCfgRows(cfg map[string]any, usage client.Usage, conns []client.Connection) []cfgRow {
	var rows []cfgRow
	rows = append(rows, cfgRow{kind: "usage", k: "prompts", v: fmt.Sprintf("%d started · %d completed · %d failed",
		usage.PromptsStarted, usage.PromptsCompleted, usage.PromptsFailed)})
	rows = append(rows, cfgRow{kind: "usage", k: "tokens", v: fmt.Sprintf("⇥%s ↦%s", human(int(usage.TokensIn)), human(int(usage.TokensOut)))})
	if usage.PricesConfigured {
		rows = append(rows, cfgRow{kind: "usage", k: "lifetime cost", v: formatUSD(usage.EstimatedCostUSD)})
	}
	if usage.PlansCreated > 0 || usage.PlansUpdated > 0 || usage.PlansBlocked > 0 {
		rows = append(rows, cfgRow{kind: "usage", k: "plans", v: fmt.Sprintf("%d created · %d updated · %d blocked",
			usage.PlansCreated, usage.PlansUpdated, usage.PlansBlocked)})
	}
	if cfg != nil {
		keys := make([]string, 0, len(cfg))
		for k := range cfg {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rows = appendCfgRow(rows, k, cfg[k])
		}
	}
	for _, c := range conns {
		v := fmt.Sprintf("%s · %d prompts", c.RemoteAddr, c.Prompts)
		if c.Busy {
			v += " · busy"
		}
		rows = append(rows, cfgRow{kind: "conn", k: "connection " + shortID(c.ID), v: v, id: c.ID})
	}
	return rows
}

// scalarOrMarker renders a config value as a scalar, or a "·" marker for
// nested maps (their leaves are flattened one level in a future pass).
func scalarOrMarker(v any) string {
	switch x := v.(type) {
	case nil:
		return "—"
	case string:
		if x == "" {
			return "—"
		}
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return fmt.Sprintf("%g", x)
	case map[string]any:
		return fmt.Sprintf("· %d keys", len(x))
	default:
		return fmt.Sprintf("%v", x)
	}
}

// appendCfgRow flattens one level of a config value into list rows:
// scalars render as "k", a map's children as "k.child". Anything deeper
// (nested maps, slices) keeps a "·" marker with the raw JSON stashed in
// raw for the detail view.
func appendCfgRow(rows []cfgRow, k string, v any) []cfgRow {
	if isList(v) {
		return append(rows, cfgRow{kind: "cfg", k: k, v: "·", raw: rawJSON(v)})
	}
	if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
		keys := make([]string, 0, len(sub))
		for ck := range sub {
			keys = append(keys, ck)
		}
		sort.Strings(keys)
		for _, ck := range keys {
			kk, vv := k+"."+ck, sub[ck]
			if _, nested := vv.(map[string]any); nested || isList(vv) {
				rows = append(rows, cfgRow{kind: "cfg", k: kk, v: "·", raw: rawJSON(vv)})
				continue
			}
			rows = append(rows, cfgRow{kind: "cfg", k: kk, v: scalarOrMarker(vv)})
		}
		return rows
	}
	r := cfgRow{kind: "cfg", k: k, v: scalarOrMarker(v)}
	if _, ok := v.(map[string]any); ok { // empty map: marker with raw body
		r.raw = rawJSON(v)
	}
	return append(rows, r)
}

func isList(v any) bool { _, ok := v.([]any); return ok }

// rawJSON pretty-prints a nested config value for the detail view; a
// marshal failure yields "" and the detail simply falls back to the row.
func rawJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	return string(b)
}

// ── memory actions ──────────────────────────────────────────────────────────

func (m *Model) memSelected() *memRow {
	if m.panel == panelMemory && m.panelSel < len(m.memRows) {
		return &m.memRows[m.panelSel]
	}
	return nil
}

func (m *Model) memDeleteSelected() tea.Cmd {
	r := m.memSelected()
	if r == nil || r.kind == "episode" {
		return nil
	}
	cl := m.cl
	target, text := r.kind, r.text
	return func() tea.Msg { return mgmtActionMsg{tab: panelMemory, err: cl.DeleteMemoryFact(target, text)} }
}

func (m *Model) memPromoteSelected() tea.Cmd {
	r := m.memSelected()
	if r == nil || r.kind != "episode" {
		return nil
	}
	if r.summarySHA256 == "" {
		m.panelMsg = "cannot promote: episode text unreadable"
		m.refresh()
		return nil
	}
	cl := m.cl
	sid, hash := r.sessionID, r.summarySHA256
	return func() tea.Msg {
		res, err := cl.PromoteEpisode(sid, hash)
		return mgmtPromoteMsg{tab: panelMemory, res: res, err: err}
	}
}

// memDiscardSelected drops the selected tainted episode without promoting.
func (m *Model) memDiscardSelected() tea.Cmd {
	r := m.memSelected()
	if r == nil || r.kind != "episode" {
		return nil
	}
	cl := m.cl
	sid := r.sessionID
	return func() tea.Msg { return mgmtActionMsg{tab: panelMemory, err: cl.DiscardEpisode(sid)} }
}

// mgmtPromoteMsg reports an episode-promotion outcome. Promotion has its
// own message because the v2.34.0 failures are typed: a 409 means the
// stored text changed since it was listed, so the row must be refetched
// and re-reviewed rather than retried blindly.
type mgmtPromoteMsg struct {
	tab panelMode
	res client.PromoteResult
	err error
}

// afterMgmtPromote surfaces the promote outcome. 409 (or any other 4xx,
// where the row is likely stale) refetches; 5xx and network errors keep
// the row so the user can retry.
func (m *Model) afterMgmtPromote(msg mgmtPromoteMsg) tea.Cmd {
	if msg.err == nil {
		srcs := "none"
		if len(msg.res.Sources) > 0 {
			srcs = strings.Join(msg.res.Sources, ", ")
		}
		note := fmt.Sprintf("episode promoted (%d chars, sources: %s)", utf8.RuneCountInString(msg.res.Summary), srcs)
		m.pendingMemReload = false
		cmd := m.openMemory()
		m.panelMsg = note // openMemory resets the line; the outcome outlives it
		return cmd
	}
	var pe *client.PromoteError
	if errors.As(msg.err, &pe) && pe.Status >= 400 && pe.Status < 500 {
		n := "promote failed: " + pe.Message
		if pe.Status == http.StatusConflict {
			n = "summary changed since you reviewed it — reloaded, review again"
		}
		m.pendingMemReload = true
		cmd := m.openMemory()
		m.panelMsg = n // openMemory resets the line; the outcome outlives it
		return cmd
	}
	m.panelMsg = "promote failed: " + msg.err.Error()
	m.pendingMemReload = false
	return nil
}

func (m *Model) memConsolidate(target string) tea.Cmd {
	cl := m.cl
	return func() tea.Msg { return mgmtActionMsg{tab: panelMemory, err: cl.ConsolidateMemory(target)} }
}

// memFactDraft submits the add-fact editor (draft → target).
func (m *Model) memFactDraft(draft string) tea.Cmd {
	cl := m.cl
	target, text := m.memTarget, strings.TrimSpace(draft)
	if text == "" {
		return nil
	}
	return func() tea.Msg { return mgmtActionMsg{tab: panelMemory, err: cl.AddMemoryFact(target, text)} }
}

// afterMgmtAction refetches the tab after a successful mutation.
func (m *Model) afterMgmtAction(msg mgmtActionMsg) tea.Cmd {
	if msg.err != nil {
		m.panelMsg = "action failed: " + msg.err.Error()
		m.refresh()
		return nil
	}
	switch msg.tab {
	case panelMemory:
		return m.openMemory()
	case panelSkills:
		return m.openSkills()
	case panelTools:
		return m.openTools()
	case panelConfig:
		return m.openConfig()
	}
	return nil
}

// ── skills actions ──────────────────────────────────────────────────────────

func (m *Model) skillSelected() *client.Skill {
	if m.panel == panelSkills && m.panelSel < len(m.skills) {
		return &m.skills[m.panelSel]
	}
	return nil
}

func (m *Model) skillPromote(force bool) tea.Cmd {
	s := m.skillSelected()
	if s == nil || !s.NeedsReview {
		return nil
	}
	cl := m.cl
	name := s.Name
	return func() tea.Msg { return mgmtActionMsg{tab: panelSkills, err: cl.PromoteSkill(name, force)} }
}

// ── config actions ──────────────────────────────────────────────────────────

func (m *Model) cfgSelected() *cfgRow {
	if m.panel == panelConfig && m.panelSel < len(m.cfgRows) {
		return &m.cfgRows[m.panelSel]
	}
	return nil
}

func (m *Model) cfgKickSelected() tea.Cmd {
	r := m.cfgSelected()
	if r == nil || r.kind != "conn" {
		return nil
	}
	cl := m.cl
	id := r.id
	return func() tea.Msg { return mgmtActionMsg{tab: panelConfig, err: cl.KickConnection(id)} }
}

// ── rendering ───────────────────────────────────────────────────────────────

func (m *Model) memRowsRender(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.memRows))
	for i, r := range m.memRows {
		label := collapse(r.text)
		detail := "  fact · " + r.kind
		if r.kind == "episode" {
			detail = "  ⏳ pending episode · " + shortID(r.sessionID)
			if r.summarySHA256 == "" {
				detail += " · text unreadable — cannot promote"
			}
		}
		budget := w - 2 - lipgloss.Width(detail)
		prefix, lab := "  ", th.acItem.Render(truncate(label, budget))
		if i == m.panelSel {
			if m.confirm == confirmFactDelete {
				prefix, lab = th.badgeDanger.Render("⚠ "), th.badgeDanger.Render(truncate(label, budget))
			} else {
				prefix, lab = th.acSel.Render("› "), th.acSel.Render(truncate(label, budget))
			}
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

func (m *Model) skillRowsRender(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.skills)*2)
	for i, s := range m.skills {
		badges := ""
		if s.NeedsReview {
			badges += "  ⚠ needs review"
		}
		if s.Untrusted {
			badges += "  ⚠ untrusted"
		}
		detail := fmt.Sprintf("  ×%d · %s", s.UsageCount, collapse(s.Source)) + badges
		budget := w - 2 - lipgloss.Width(detail)
		name := collapse(s.Name)
		prefix, lab := "  ", th.acItem.Render(truncate(name, budget))
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(truncate(name, budget))
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
		// A dim description line under each name: the list stays scannable
		// while the skill's purpose is finally readable at a glance.
		if d := strings.TrimSpace(s.Description); d != "" {
			rows = append(rows, "    "+th.acDim.Render(truncate(collapse(sanitize(d)), w-4)))
		}
	}
	return rows
}

func (m *Model) toolRowsRender(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.toolRows))
	for i, r := range m.toolRows {
		dim := collapse(r.dim)
		text := collapse(r.text)
		detail := "  " + dim
		if r.kind == "mcp" {
			detail = "  mcp · " + dim
		}
		budget := w - 2 - lipgloss.Width(detail)
		prefix, lab := "  ", th.acItem.Render(truncate(text, budget))
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(truncate(text, budget))
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

func (m *Model) cfgRowsRender(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.cfgRows))
	for i, r := range m.cfgRows {
		k := collapse(r.k)
		detail := "  " + collapse(r.v)
		if r.kind == "conn" {
			detail += "  · d kicks"
		}
		budget := w - 2 - lipgloss.Width(detail)
		prefix, lab := "  ", th.acItem.Render(truncate(k, budget))
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(truncate(k, budget))
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

// ── detail view (management tabs) ───────────────────────────────────────────
//
// Enter on a list row expands it into a readable block: the full text the
// promote/delete gates assume the human can see. Esc folds back to the list
// with the selection intact.

// mgmtPanel reports whether p is a management drawer tab.
func mgmtPanel(p panelMode) bool {
	switch p {
	case panelAgents, panelJobs, panelPlan, panelMemory, panelSkills, panelTools, panelConfig:
		return true
	}
	return false
}

// closeDetail folds the detail view back to the list, selection intact.
func (m *Model) closeDetail() {
	m.panelDetail = false
	m.detailScroll = 0
	m.relayout() // detail mode changes the sheet split; the viewport must follow
	m.refresh()
}

// detailMaxScroll is the last scroll offset that keeps the final detail line
// on screen; scrolling stops there. It must use the panel's own budget (as
// renderPanel does), not the terminal height, or the tail is unreachable.
func (m *Model) detailMaxScroll() int {
	visible := m.panelHeight() - 5 // border(2) + title(1) + breathing room
	if visible < 1 {
		visible = 1
	}
	return max(len(m.mgmtDetailLines(m.width-8))-visible, 0)
}

// skillSelRow maps the selected skill to its visual row in the list,
// accounting for the description line some skills render below their name.
func (m *Model) skillSelRow() int {
	row := 0
	for i := range m.skills {
		if i == m.panelSel {
			break
		}
		row++
		if strings.TrimSpace(m.skills[i].Description) != "" {
			row++
		}
	}
	return row
}

func (m *Model) toolSelected() *toolRow {
	if m.panel == panelTools && m.panelSel < len(m.toolRows) {
		return &m.toolRows[m.panelSel]
	}
	return nil
}

// mgmtDetailLines renders the selected row's detail block, wrapped to w.
// Everything from the wire goes through sanitize().
// agentRowsRender renders the agents tab: one row per registry entry —
// status glyph, redacted goal, and a compact usage tail.
func (m *Model) agentRowsRender(w int) []string {
	th := m.th
	rows := make([]string, 0, len(m.agentsReg))
	for i, e := range m.agentsReg {
		goal := collapse(e.Goal)
		if goal == "" {
			goal = "(no goal recorded)"
		}
		sa := i + 1
		if a := m.liveCard(e.TaskID); a != nil {
			sa = a.idx + 1
		} else if a := m.cardByTask(e.TaskID); a != nil {
			sa = a.idx + 1
		}
		var detail string
		// Prefer the live card's telemetry — it moves on every wire state
		// frame while the REST row lags up to a poll period behind. Lost
		// cards (socket dropped mid-run) are skipped: their frozen values
		// would lie forever. A finished card always supplies the FINAL
		// telemetry (the wire carries it at finish; discarding it would roll
		// the numbers back for a poll period), and cost comes from the card
		// too so the row never pairs fresh tokens with a stale dollar figure.
		phase, status, step, tool := e.Phase, e.Status, e.Step, e.LastTool
		iters, tokens, durS, cost := e.Iterations, e.TokensUsed, e.DurationSeconds, e.CostUSD
		if card := m.liveCard(e.TaskID); card != nil && !card.lost {
			phase, status = card.phase, card.status
			step, tool = card.step, card.tool
			iters, tokens, durS = card.iters, card.tokens, card.durS
			if card.costUSD > 0 {
				cost = card.costUSD
			}
		} else if card := m.cardByTask(e.TaskID); card != nil && !card.lost {
			phase, status = card.phase, card.status
			step, tool = card.step, card.tool
			iters, tokens, durS = card.iters, card.tokens, card.durS
			if card.costUSD > 0 {
				cost = card.costUSD
			}
		}
		if phase == "finished" {
			detail = fmt.Sprintf("  %s · %d it · %s tok", collapse(status), iters, human(tokens))
		} else {
			t := collapse(tool)
			if t == "" && step > 0 {
				t = fmt.Sprintf("step %d", step)
			}
			if t == "" {
				t = "running"
			}
			detail = "  running · " + t
		}
		if durS > 0 {
			detail += fmt.Sprintf(" · %.1fs", durS)
		}
		if cost > 0 {
			detail += " · " + fmtCost(cost)
		}
		budget := w - 2 - lipgloss.Width(detail)
		// The glyph reads the merged phase/status so a row never shows a
		// spinning glyph beside a finished summary (or the reverse).
		label := agentStatusGlyph(phase, status) + fmt.Sprintf(" SA%d ", sa) + goal
		prefix, lab := "  ", th.acItem.Render(truncate(label, budget))
		if i == m.panelSel {
			prefix, lab = th.acSel.Render("› "), th.acSel.Render(truncate(label, budget))
		}
		rows = append(rows, prefix+lab+th.acDetail.Render(detail))
	}
	return rows
}

func (m *Model) cardByTask(taskID string) *agentCard {
	for i := range m.msgs {
		for j := range m.msgs[i].steps {
			if a := m.msgs[i].steps[j].card(taskID); a != nil {
				return a
			}
		}
	}
	return nil
}

// agentStatusGlyph mirrors the live-card glyph set.
func agentStatusGlyph(phase, status string) string {
	if phase != "finished" {
		if phase == "queued" {
			return "◔" // ◔ not ◌: the lamp glyphs belong to the connection state
		}
		return "▸"
	}
	switch status {
	case "success":
		return "✓"
	case "partial", "budget_exhausted":
		return "◐"
	case "error", "cancelled", "timeout":
		return "✗"
	}
	return "•"
}

func (m *Model) mgmtDetailLines(w int) []string {
	th := m.th
	var out []string
	switch m.panel {
	case panelPlan:
		st := m.planStepAt(m.panelSel)
		if st == nil {
			return []string{th.acDim.Render("no step selected")}
		}
		out = append(out, th.acSel.Render("› "+planGlyph(st.Status)+" "+sanitize(st.ID)))
		meta := []string{collapse(string(st.Status))} // REST snapshot status is wire text
		if m.planInit {
			meta = append(meta, fmt.Sprintf("v%d", m.plan.Version))
		}
		out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
		if t := strings.TrimSpace(st.Title); t != "" {
			out = append(out, "")
			out = append(out, wrapText(sanitize(t), w)...)
		}
		if n := strings.TrimSpace(st.Note); n != "" {
			out = append(out, "")
			out = append(out, th.acDetail.Render("note:"))
			out = append(out, wrapText(sanitize(n), w)...)
		}
	case panelSkills:
		s := m.skillSelected()
		if s == nil {
			return []string{th.acDim.Render("no skill selected")}
		}
		out = append(out, th.acSel.Render("› "+sanitize(s.Name)))
		meta := []string{fmt.Sprintf("×%d used", s.UsageCount), sanitize(s.Source)}
		if s.AutoLoad {
			meta = append(meta, "auto-load")
		}
		if s.NeedsReview {
			meta = append(meta, "needs review")
		}
		if s.Untrusted {
			meta = append(meta, "untrusted")
		}
		out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
		if d := strings.TrimSpace(s.Description); d != "" {
			out = append(out, "")
			out = append(out, wrapText(sanitize(d), w)...)
		}
	case panelJobs:
		if m.panelSel >= len(m.jobs) {
			return []string{th.acDim.Render("no job selected")}
		}
		j := m.jobs[m.panelSel]
		out = append(out, th.acSel.Render("› "+jobStatusGlyph(j.Status)+" "+sanitize(j.ID)))
		meta := []string{sanitize(j.Status), fmtRuntime(j.RuntimeS)}
		if j.ExitCode != nil {
			meta = append(meta, fmt.Sprintf("exit %d", *j.ExitCode))
		}
		out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
		out = append(out, th.acDetail.Render("command: "+sanitize(j.Command)))
		out = append(out, "")
		switch {
		case m.jobsOutID != j.ID:
			out = append(out, th.acDim.Render("(output not loaded — fold and reopen)"))
		case m.jobsOut != "":
			out = append(out, wrapText(sanitize(m.jobsOut), w)...)
		default:
			out = append(out, th.acDim.Render("(no output yet)"))
		}
		out = append(out, "")
		out = append(out, th.acDim.Render("f · more output · esc folds back"))
	case panelMemory:
		r := m.memSelected()
		if r == nil {
			return []string{th.acDim.Render("no row selected")}
		}
		if r.kind == "episode" {
			out = append(out, th.acSel.Render("› pending episode"))
			out = append(out, th.acDetail.Render("session "+sanitize(r.sessionID)))
			meta := []string{"hash " + sanitize(shortHash(r.summarySHA256))}
			if len(r.sources) > 0 {
				meta = append(meta, "sources: "+sanitize(strings.Join(r.sources, ", ")))
			} else {
				meta = append(meta, "sources: none")
			}
			out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
			if r.summarySHA256 == "" {
				out = append(out, th.acDim.Render("cannot promote: episode text unreadable"))
			}
		} else {
			out = append(out, th.acSel.Render("› "+sanitize(r.kind)+" fact"))
		}
		out = append(out, "")
		out = append(out, wrapText(sanitize(r.text), w)...)
	case panelAgents:
		if m.panelSel >= len(m.agentsReg) {
			return []string{th.acDim.Render("no entry selected")}
		}
		e := m.agentsReg[m.panelSel]
		out = append(out, th.acSel.Render("› "+agentStatusGlyph(e.Phase, e.Status)+" "+sanitize(e.Goal)))
		meta := []string{sanitize(e.Phase), sanitize(e.Status), "task " + sanitize(e.TaskID)}
		if e.LastTool != "" {
			meta = append(meta, "last "+sanitize(e.LastTool))
		}
		out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
		out = append(out, "")
		out = append(out, th.acDetail.Render(fmt.Sprintf("run %s · %d iterations · %d tokens · %.1fs",
			sanitize(e.RunKey), e.Iterations, e.TokensUsed, e.DurationSeconds)))
		if !e.StartedAt.IsZero() {
			out = append(out, th.acDetail.Render("started "+e.StartedAt.String()))
		}
		if !e.FinishedAt.IsZero() {
			out = append(out, th.acDetail.Render("finished "+e.FinishedAt.String()))
		}
		if e.Profile != "" || e.MaxRisk != "" {
			var trust []string
			if e.Profile != "" {
				trust = append(trust, "profile="+sanitize(e.Profile))
			}
			if e.MaxRisk != "" {
				trust = append(trust, "risk="+sanitize(e.MaxRisk))
			}
			out = append(out, th.acDetail.Render(strings.Join(trust, " · ")))
		}
		if e.BudgetSeconds > 0 || e.BudgetIterations > 0 || e.BudgetCostUSD > 0 {
			var b []string
			if e.BudgetSeconds > 0 {
				b = append(b, fmt.Sprintf("%ds", e.BudgetSeconds))
			}
			if e.BudgetIterations > 0 {
				b = append(b, fmt.Sprintf("%d it", e.BudgetIterations))
			}
			if e.BudgetCostUSD > 0 {
				b = append(b, strings.TrimPrefix(fmtCost(e.BudgetCostUSD), "~"))
			}
			out = append(out, th.acDetail.Render("budget "+strings.Join(b, " · ")))
		}
		if e.CostUSD > 0 {
			out = append(out, th.acDetail.Render("cost "+fmtCost(e.CostUSD)))
		}
		if len(e.Artifacts) > 0 {
			out = append(out, th.acDetail.Render(fmt.Sprintf("%d artifacts", len(e.Artifacts))))
			for _, art := range e.Artifacts {
				al := "⎘ " + sanitize(art.ID)
				if art.Path != "" {
					al += " · " + sanitize(art.Path)
				}
				out = append(out, th.acDetail.Render(al))
			}
		}
	case panelTools:
		r := m.toolSelected()
		if r == nil {
			return []string{th.acDim.Render("no row selected")}
		}
		if r.kind == "mcp" && r.srv != nil {
			srv := r.srv
			out = append(out, th.acSel.Render("› "+sanitize(srv.Name)+" · mcp server"))
			cmd := sanitize(srv.Command)
			for _, a := range srv.Args {
				cmd += " " + sanitize(a)
			}
			out = append(out, th.acDetail.Render(cmd))
			var meta []string
			if srv.Enabled {
				meta = append(meta, "enabled")
			} else {
				meta = append(meta, "disabled")
			}
			if srv.Project {
				meta = append(meta, "project-scoped")
			}
			if srv.AutoApprove {
				meta = append(meta, "auto-approve")
			}
			if srv.TimeoutSeconds > 0 {
				meta = append(meta, fmt.Sprintf("timeout %ds", srv.TimeoutSeconds))
			}
			if srv.MaxResponseBytes > 0 {
				meta = append(meta, fmt.Sprintf("max response %s", human(int(srv.MaxResponseBytes))))
			}
			if srv.MaxResultChars > 0 {
				meta = append(meta, fmt.Sprintf("max result %s chars", human(srv.MaxResultChars)))
			}
			if len(meta) > 0 {
				out = append(out, th.acDetail.Render(strings.Join(meta, " · ")))
			}
		} else {
			out = append(out, th.acSel.Render("› "+sanitize(r.text)))
			state := "enabled"
			if r.dim != "on" {
				state = "disabled"
			}
			out = append(out, th.acDetail.Render("built-in tool · "+state))
		}
	case panelConfig:
		r := m.cfgSelected()
		if r == nil {
			return []string{th.acDim.Render("no row selected")}
		}
		out = append(out, th.acSel.Render("› "+sanitize(r.k)))
		out = append(out, th.acDetail.Render(sanitize(r.v)))
		if r.raw != "" {
			out = append(out, "")
			out = append(out, wrapText(sanitize(r.raw), w)...)
		}
	}
	return fitDetailLines(out, w)
}

// fitDetailLines bounds every detail row by display cells: embedded
// newlines split, tabs expand, and wide runes wrap at the cell edge, so the
// windowed panel's row count is the rendered row count.
func fitDetailLines(lines []string, w int) []string {
	w = max(w, 1)
	fit := make([]string, 0, len(lines))
	for _, ln := range lines {
		for _, sub := range strings.Split(strings.ReplaceAll(ln, "\t", "    "), "\n") {
			fit = append(fit, strings.Split(ansi.Hardwrap(sub, w, true), "\n")...)
		}
	}
	return fit
}
