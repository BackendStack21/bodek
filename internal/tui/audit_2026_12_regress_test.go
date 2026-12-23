package tui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	ws "golang.org/x/net/websocket"

	"github.com/BackendStack21/bodek/internal/client"
)

// dialTestClient spins up a minimal WS+REST server backed by handler and
// returns a connected *client.Client closed on test cleanup.
func dialTestClient(t *testing.T, handler http.Handler) *client.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/ws", ws.Handler(func(c *ws.Conn) {
		var buf [64]byte
		for {
			if _, err := c.Read(buf[:]); err != nil {
				return
			}
		}
	}))
	mux.Handle("/", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl, err := client.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", srv.URL, srv.URL, "")
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

func TestSanitizeGlamourOutputBlocksHTMLEntityEscapes(t *testing.T) {
	m := newTestModel()
	m.resize(80, 30)

	// HTML numeric entities survive pre-render sanitize() because they are
	// printable ASCII, then glamour's goldmark unescapes them into raw bytes.
	payload := strings.Join([]string{
		"clear &#27;[2J",
		"osc52 &#x1b;]52;c;cHduZWQ=&#7;",
		"dcs &#x1b;Pfoo&#x1b;\\bar",
		"ris &#x1b;c",
		"cr &#13;bell &#7;",
		"c1 &#x9b;31m",
		"bidi &#x202e;evil",
		"conceal &#27;[8mhidden&#27;[28m",
		"blink &#27;[5mflash&#27;[m",
		"**hello &#27;]0;unterminated**",
		"Critical warning survives.",
		"**bold survives**",
	}, "\n\n")

	out := m.render(sanitize(payload))
	// Must strip all non-SGR escape sequences, unsafe SGRs (conceal/blink/empty), and control/invisible runes.
	for _, forbidden := range []string{
		"\x1b[2J",
		"\x1b]52;",
		"\x1bP",
		"\x1bc",
		"\x1b[8m",
		"\x1b[28m",
		"\x1b[5m",
		"\x1b[m",
		"\r",
		"\x07",
		"\u009b",
		"\u202e",
	} {
		if strings.Contains(out, forbidden) {
			t.Errorf("glamour output leaked forbidden sequence %q:\n%q", forbidden, out)
		}
	}
	if !strings.Contains(plain(out), "Critical warning survives.") {
		t.Errorf("unterminated OSC swallowed following message text: %q", plain(out))
	}
	if !strings.Contains(plain(out), "bold survives") {
		t.Errorf("legitimate markdown lost: %q", plain(out))
	}
}

func TestConversationPrefixCachePreservesReplyLineIndex(t *testing.T) {
	m := newTestModel()
	m.resize(80, 30)
	m.msgs = []message{
		{role: roleUser, content: "hi"},
		{role: roleAsst, content: "finalized answer one", rendered: m.render("finalized answer one")},
		{role: roleAsst, streaming: true, items: []turnItem{{thinking: true, text: "thinking..."}}},
	}
	// First build populates the prefix cache (tail = 2).
	m.refresh()
	if len(m.replyLineIndex) == 0 {
		t.Fatal("initial build produced empty replyLineIndex")
	}
	firstLine := m.replyLineIndex[0].line
	if idx, ok := m.replyAtLine(firstLine); !ok || idx != 1 {
		t.Fatalf("initial replyAtLine(%d) = (%d, %v), want (1, true)", firstLine, idx, ok)
	}

	// Second build hits the prefix cache (m.convCount == tail).
	m.msgs[2].items[0].text += " more"
	m.refresh()
	if len(m.replyLineIndex) == 0 {
		t.Fatal("cache-hit build wiped replyLineIndex")
	}
	if idx, ok := m.replyAtLine(firstLine); !ok || idx != 1 {
		t.Fatalf("cache-hit replyAtLine(%d) = (%d, %v), want (1, true)", firstLine, idx, ok)
	}
}

func TestMemoryAddFactSubmitsDraftAndShowsLabel(t *testing.T) {
	var gotTarget, gotText string
	cl := dialTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/memory/facts":
			var body struct {
				Target  string `json:"target"`
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotTarget, gotText = body.Target, body.Content
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/memory":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"user_facts":[],"env_facts":[],"episodes":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))

	m := newTestModel()
	m.cl = cl
	m.resize(100, 30)
	m.panel = panelMemory

	// Press 'a' to add a user fact.
	m.Update(key("a"))
	if m.panelEdit != panelEditFact || m.memTarget != "user" {
		t.Fatalf("panelEdit=%d memTarget=%q", m.panelEdit, m.memTarget)
	}
	view := plain(m.View())
	if !strings.Contains(view, "add user fact:") {
		t.Errorf("expected 'add user fact:' label, got:\n%s", view)
	}
	for _, r := range "prefer Go" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, cmd := m.Update(key("enter"))
	if cmd == nil {
		t.Fatal("enter in panelEditFact returned nil cmd (draft was discarded)")
	}
	_ = exec(cmd)
	if gotTarget != "user" || gotText != "prefer Go" {
		t.Fatalf("AddMemoryFact got target=%q text=%q, want user / prefer Go", gotTarget, gotText)
	}

	// Shutdown gate label must say 'shutdown:', not 'search:'.
	m.panel = panelConfig
	m.startShutdownConfirm()
	if !strings.Contains(plain(m.View()), "shutdown:") {
		t.Errorf("expected 'shutdown:' prompt label:\n%s", plain(m.View()))
	}
}

func TestIngestWireBatchDefersQueuePopAndCoalescesKicks(t *testing.T) {
	// 1) [done, EventDisconnected] must NOT pop the queue onto a dead socket.
	m := newTestModel()
	m.resize(80, 30)
	m.busy = true
	m.msgs = []message{{role: roleAsst, streaming: true}}
	m.curIdx = 0
	m.queue = []string{"queued prompt"}
	m.ingestWireBatch([]client.Event{
		{Type: "done"},
		{Type: client.EventDisconnected},
	})
	if len(m.queue) != 1 || m.queue[0] != "queued prompt" {
		t.Fatalf("queue popped across [done, disconnect]: queue=%v", m.queue)
	}

	// 2) [done, session{SystemInitiated:true}] must NOT let queue hijack bg_wake.
	m2 := newTestModel()
	m2.resize(80, 30)
	m2.busy = true
	m2.msgs = []message{{role: roleAsst, streaming: true}}
	m2.curIdx = 0
	m2.queue = []string{"wait for wake"}
	m2.ingestWireBatch([]client.Event{
		{Type: "done"},
		{Type: "session", SessionID: "s1", SystemInitiated: true},
	})
	if len(m2.queue) != 1 {
		t.Fatalf("queue hijacked bg_wake turn: queue=%v", m2.queue)
	}

	// 3) Multiple subagent_state frames in one batch coalesce into ONE agents fetch.
	var agentsHits atomic.Int32
	cl3 := dialTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/subagents" {
			agentsHits.Add(1)
			_, _ = w.Write([]byte(`{"tasks":[]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	m3 := newTestModel()
	m3.cl = cl3
	// Close a dummy events channel so listen(m3.events) in the returned batch
	// returns immediately when runBatchCmds executes all follow-up cmds.
	closedCh := make(chan client.Event)
	close(closedCh)
	m3.events = closedCh
	m3.resize(80, 30)
	m3.panel = panelAgents
	m3.busy = true
	m3.msgs = []message{{
		role:      roleAsst,
		streaming: true,
		steps:     []step{{name: "delegate_tasks", subagent: true}},
		items:     []turnItem{{stepIdx: 0}},
	}}
	m3.curIdx = 0
	_, cmd := m3.ingestWireBatch([]client.Event{
		{Type: "subagent_state", TaskID: "t1", TaskIdx: 0, Phase: "active", Step: 1},
		{Type: "subagent_state", TaskID: "t1", TaskIdx: 0, Phase: "active", Step: 2},
		{Type: "subagent_state", TaskID: "t1", TaskIdx: 0, Phase: "active", Step: 3},
	})
	runBatchCmds(cmd)
	if got := agentsHits.Load(); got != 1 {
		t.Fatalf("agents endpoint hit %d times for 3 frames in one batch, want 1", got)
	}
}

func runBatchCmds(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if bm, ok := msg.(tea.BatchMsg); ok {
		for _, c := range bm {
			runBatchCmds(c)
		}
	}
}

func TestPlanTabNavigationAndSelectionHighlight(t *testing.T) {
	m := newTestModel()
	m.resize(100, 30)
	m.panel = panelPlan
	m.planInit = true
	m.planAvail = planAvailable
	m.plan = client.PlanSnapshot{
		Found:   true,
		Version: 2,
		Steps: []client.PlanStep{
			{ID: "s1\ninjected", Title: "first", Status: client.PlanDone},
			{ID: "s2", Title: "second", Status: client.PlanInProgress},
			{ID: "s3", Title: "third", Status: client.PlanPending},
		},
	}
	if got := m.panelLen(); got != 3 {
		t.Fatalf("panelLen() = %d, want 3", got)
	}
	m.Update(key("down"))
	if m.panelSel != 1 {
		t.Fatalf("panelSel after down = %d, want 1", m.panelSel)
	}
	rows := m.planRows(80)
	if len(rows) != 3 {
		t.Fatalf("len(planRows) = %d, want 3", len(rows))
	}
	if strings.Contains(rows[0], "\n") {
		t.Errorf("planRows did not collapse newline in ID: %q", rows[0])
	}
	if !strings.HasPrefix(plain(rows[1]), "› ") {
		t.Errorf("selected plan row not highlighted: %q", plain(rows[1]))
	}
	m.Update(key("enter"))
	if !m.panelDetail {
		t.Fatal("enter on selected plan step did not open detail view")
	}
}

func TestPlainModeToolResultEnvelopeErrorAndSubagentLogData(t *testing.T) {
	m := newTestModel()
	m.plain = true

	// Enveloped error (non-zero exit_code in parallel-tool results) must show ✗, not ✓.
	lines := m.plainEventLines(client.Event{
		Type: "tool_result",
		Name: "shell",
		Data: `{"results":[{"exit_code":1,"output":"done"}]}`,
	})
	if len(lines) != 1 || !strings.Contains(lines[0], "✗") {
		t.Fatalf("plain tool_result failed exit = %v, want ✗", lines)
	}

	// subagent_log must prefer Data over Detail and include Status.
	logLines := m.plainEventLines(client.Event{
		Type:    "subagent_log",
		SubType: "tool",
		Name:    "read_file",
		Data:    "main.go",
		Status:  "ok",
	})
	if len(logLines) != 1 || !strings.Contains(logLines[0], "main.go") || !strings.Contains(logLines[0], "ok") {
		t.Fatalf("plain subagent_log = %v, want Data and Status", logLines)
	}
}

func TestJobsTabAndFindBarSingleRowHeight(t *testing.T) {
	m := newTestModel()
	m.resize(80, 30)
	m.jobs = []client.Job{{
		ID:      "job\n1",
		Status:  "running\nextra",
		Command: "echo hi\nline2",
	}}
	rows := m.jobRowsRender(70)
	if len(rows) != 1 || strings.Contains(rows[0], "\n") {
		t.Fatalf("jobRowsRender produced multi-line row: %q", rows)
	}

	m.find.open = true
	m.find.query = []rune("line1\nline2")
	bar := m.findBar()
	if strings.Contains(bar, "\n") {
		t.Fatalf("findBar produced multi-line output: %q", bar)
	}
}

func TestSubagentNegativeTaskIdxClamped(t *testing.T) {
	m := newTestModel()
	m.msgs = []message{{
		role:      roleAsst,
		streaming: true,
		steps:     []step{{name: "delegate_tasks", subagent: true}},
		items:     []turnItem{{stepIdx: 0}},
	}}
	if ok := m.attachSubState(0, client.Event{TaskID: "neg-1", TaskIdx: -1, Phase: "active"}); !ok {
		t.Fatal("attachSubState returned false")
	}
	card := m.msgs[0].steps[0].agents[0]
	if card.idx < 0 {
		t.Fatalf("negative card.idx = %d collides with focusedIdx() == -1", card.idx)
	}
	if strings.Contains(agentCardLine(card), "SA0") {
		t.Errorf("agentCardLine rendered SA0: %q", agentCardLine(card))
	}
}

func TestDrawerRunsApprovalDetailsAndFrictionGate(t *testing.T) {
	var answered []string
	cl := dialTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/approvals/"):
			var body struct {
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			answered = append(answered, r.URL.Path+":"+body.Action)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/runs":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runs":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))

	m := newTestModel()
	m.cl = cl
	m.resize(120, 30)
	m.panel = panelRuns
	m.runs = []client.Run{{
		ID:     "run-friction-1",
		Status: "waiting_approval",
		Model:  "test-model",
		PendingApprovals: []client.RunApproval{{
			ID:          "ap-fric-1",
			Risk:        "destructive",
			Command:     "rm -rf /tmp/demo",
			Description: "wipe demo dir",
			Friction:    true,
		}},
	}}

	// Pending approval details (risk, command, description, friction) must render.
	view := plain(m.View())
	for _, want := range []string{"destructive", "rm -rf /tmp/demo", "wipe demo dir", "friction"} {
		if !strings.Contains(view, want) {
			t.Errorf("runs view missing %q:\n%s", want, view)
		}
	}

	// Pressing 'a' on a friction approval opens panelEditRunApprove without approving.
	_, cmd := m.Update(key("a"))
	if cmd != nil || m.panelEdit != panelEditRunApprove {
		t.Fatalf("friction approve did not enter panelEditRunApprove: cmd=%v panelEdit=%d", cmd, m.panelEdit)
	}
	if len(answered) != 0 {
		t.Fatalf("friction approval sent immediately: %v", answered)
	}

	// Wrong word keeps gate open.
	for _, r := range "yes" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, cmd = m.Update(key("enter"))
	if cmd != nil || m.panelEdit != panelEditRunApprove {
		t.Fatalf("wrong friction word exited gate: cmd=%v panelEdit=%d", cmd, m.panelEdit)
	}

	// Typing "approve" + Enter fires the approval.
	for _, r := range "approve" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, cmd = m.Update(key("enter"))
	if cmd == nil || m.panelEdit != panelEditNone {
		t.Fatalf("exact friction word did not fire approval: cmd=%v panelEdit=%d", cmd, m.panelEdit)
	}
	_ = exec(cmd)
	if len(answered) != 1 || !strings.HasSuffix(answered[0], ":approve") {
		t.Fatalf("expected 1 approve call, got %v", answered)
	}

	// Stale approval guard: if approval disappears while typing, confirm refuses to send.
	m.Update(key("a"))
	m.runs[0].PendingApprovals = nil
	for _, r := range "approve" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, cmd = m.Update(key("enter"))
	if cmd != nil {
		t.Fatal("confirmRunApprove fired for approval that is no longer pending")
	}

	// Lowercase 'x' must NOT deny on panelRuns; lowercase 'd' MUST deny.
	m.runs[0].PendingApprovals = []client.RunApproval{{ID: "ap-2", Risk: "shell_exec", Command: "ls"}}
	if _, cmd := m.Update(key("x")); cmd != nil {
		t.Error("lowercase x unexpectedly acted on panelRuns")
	}
	_, cmd = m.Update(key("d"))
	if cmd == nil {
		t.Fatal("lowercase d did not deny pending run approval")
	}
}

func TestMemoryDetailPromoteUsesConfirmationGate(t *testing.T) {
	m := newTestModel()
	m.resize(100, 30)
	m.panel = panelMemory
	m.panelDetail = true
	m.memRows = []memRow{{
		kind:          "episode",
		sessionID:     "ep-1",
		text:          "tainted summary",
		sources:       []string{"web"},
		summarySHA256: "abcdef0123456789",
	}}
	m.panelSel = 0

	m.Update(key("p"))
	if m.confirm != confirmEpisodePromote {
		t.Fatalf("detail-view promote bypassed confirmation gate: confirm=%d", m.confirm)
	}

	// Unreadable (empty hash) episode must refuse to arm even in detail view.
	m.confirm = confirmNone
	m.memRows[0].summarySHA256 = ""
	m.Update(key("p"))
	if m.confirm != confirmNone {
		t.Fatalf("unreadable episode armed promote gate in detail view: confirm=%d", m.confirm)
	}
}

func TestLinkSecurityPunycodeTrailingDotIPAndTightDialog(t *testing.T) {
	m := newTestModel()
	m.resize(60, 20)

	// Uppercase punycode must still trigger lookalike warning.
	m.openLinkPrompt("https://XN--pple-43d.com/login", false)
	if !strings.Contains(strings.Join(m.link.warn, "|"), "lookalike") {
		t.Errorf("uppercase XN-- bypassed punycode warning: %v", m.link.warn)
	}

	// Trailing-dot IPv4 and IPv6-with-zone must trigger raw-IP warning.
	for _, host := range []string{"127.0.0.1.", "2130706433.", "fe80::1%en0"} {
		if !ipHost(host) {
			t.Errorf("ipHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"example.com.", ""} {
		if ipHost(host) {
			t.Errorf("ipHost(%q) = true, want false", host)
		}
	}

	// Tight non-cramped terminal (room == 1) with long URL must still show URL chars.
	localBrowser(t)
	m.resize(50, 5)
	m.openLinkPrompt("https://example.com/a/very/long/path/that/wraps/across/multiple/lines", false)
	if m.linkCramped(m.link) {
		t.Fatal("expected height 5 with 0 warnings to be non-cramped")
	}
	box := plain(m.linkDialog())
	if !strings.Contains(box, "https://example.com/") {
		t.Errorf("tight non-cramped link dialog hid entire URL:\n%s", box)
	}
}

func TestKeyMsgFromCodeUppercaseShift(t *testing.T) {
	k, ok := keyMsgFromCode('A', 2) // xterm modifyOtherKeys=2: CSI 27;2;65~
	if !ok || k.Type != tea.KeyRunes || string(k.Runes) != "A" {
		t.Fatalf("keyMsgFromCode('A', 2) = (%+v, %v), want 'A'", k, ok)
	}
}

func TestReconnectAndQueueStripRelayout(t *testing.T) {
	m := newTestModel()
	m.resize(80, 20)
	// Queue strip focus expands chrome; relayout must shrink viewport so View fits.
	m.queue = []string{"first", "second"}
	m.relayout()
	baseH := m.vp.Height
	m.qfocus = true
	m.relayout()
	if m.vp.Height >= baseH {
		t.Fatalf("focused queue strip did not shrink vp.Height: base=%d focused=%d", baseH, m.vp.Height)
	}
	// Pressing esc in queueStripKey drops focus and calls relayout() restoring height.
	m.Update(key("esc"))
	if m.qfocus || m.vp.Height != baseH {
		t.Fatalf("after esc from queue strip: qfocus=%v vp.Height=%d want %d", m.qfocus, m.vp.Height, baseH)
	}
}

func TestFrictionApprovalGuardsOpenField(t *testing.T) {
	m := newTestModel()
	m.resize(80, 30)
	m.approvals = []client.Event{{
		Type:     "approval_request",
		ID:       "ap-f",
		Risk:     "destructive",
		Command:  "rm -rf /",
		Friction: true,
	}}
	m.find.open = true

	m.Update(key("a"))
	if m.apprEditing {
		t.Fatal("bare 'a' entered friction editor while find bar was open")
	}
	m.Update(key("d"))
	if len(m.approvals) != 1 {
		t.Fatal("bare 'd' denied friction approval while find bar was open")
	}
}

func TestHiddenSkillSuggestIgnoredInInspectMode(t *testing.T) {
	m := newTestModel()
	m.resize(80, 30)
	m.skillSuggest = &client.Event{Type: "skill_event", SkillName: "demo"}
	m.msgs = []message{{
		role:  roleAsst,
		steps: []step{{name: "shell", done: true, result: "ok"}},
		items: []turnItem{{stepIdx: 0}},
	}}
	m.inspect = &inspectTarget{msgIdx: 0, stepIdx: 0, itemIdx: -1}
	if !m.inspectChrome() {
		t.Fatal("expected inspectChrome() to be true")
	}

	m.Update(key("s"))
	if m.skillSuggest == nil {
		t.Fatal("bare 's' answered hidden skill suggestion while in inspect mode")
	}
	m.Update(key("x"))
	if m.skillSuggest == nil {
		t.Fatal("bare 'x' answered hidden skill suggestion while in inspect mode")
	}
}

func TestAttachRestageDoesNotDoubleCount(t *testing.T) {
	m := newTestModel()
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.txt")
	f2 := filepath.Join(dir, "b.txt")
	// 4 MiB each: staging both = 8 MiB <= 10 MiB; restaging f1 must replace
	// its 4 MiB rather than checking 8 + 4 = 12 MiB > 10 MiB.
	fourMB := bytes.Repeat([]byte("a"), 4<<20)
	if err := os.WriteFile(f1, fourMB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, fourMB, 0o600); err != nil {
		t.Fatal(err)
	}
	m.attachFile(f1)
	m.attachFile(f2)
	if len(m.attachments) != 2 {
		t.Fatalf("staged %d files, want 2", len(m.attachments))
	}
	m.attachFile(f1)
	if len(m.attachments) != 2 {
		t.Fatalf("after restage, staged %d files, want 2", len(m.attachments))
	}
	if len(m.notices) == 0 || !strings.Contains(m.notices[len(m.notices)-1], "restaged") {
		t.Fatalf("restage was rejected instead of replacing: notices=%v", m.notices)
	}
}

func TestCutBeforeSequenceDoesNotSplitStringSeqST(t *testing.T) {
	// Cut falls right between ESC and '\' of the OSC ST terminator.
	buf := []byte("a\x1b]0;title\x1b\\b")
	n := len("a\x1b]0;title\x1b") // index right before '\\'
	if got := cutBeforeSequence(buf, n); got != 1 {
		t.Fatalf("cutBeforeSequence(%q, %d) = %d, want 1 (before OSC opener)", buf, n, got)
	}

	// When the string sequence starts at offset 0, do not stall (return 0).
	buf0 := []byte("\x1b]0;title\x1b\\b")
	n0 := len("\x1b]0;title\x1b")
	if got := cutBeforeSequence(buf0, n0); got != 0 {
		t.Fatalf("cutBeforeSequence(%q, %d) = %d, want 0", buf0, n0, got)
	}

	// Valid short OSC in a >stringSeqCap buffer must still cut at opener (1).
	bigBuf := append([]byte("a\x1b]0;title\x1b\\"), bytes.Repeat([]byte("x"), stringSeqCap)...)
	if got := cutBeforeSequence(bigBuf, len("a\x1b]0;title\x1b")); got != 1 {
		t.Fatalf("cutBeforeSequence(>4KiB buf, ST split) = %d, want 1", got)
	}
	if got := cutBeforeSequence(bigBuf, len("a\x1b]0;title")); got != 1 {
		t.Fatalf("cutBeforeSequence(>4KiB buf, mid-OSC) = %d, want 1", got)
	}

	// Double ESC (Alt+Arrow / Esc + CSI) must not swallow the second ESC.
	if got := cutBeforeSequence([]byte("a\x1b\x1b[A"), 3); got != 2 {
		t.Fatalf("cutBeforeSequence(double-ESC, 3) = %d, want 2", got)
	}
	// Malformed CSI aborted by a new ESC must not swallow the new ESC.
	if got := cutBeforeSequence([]byte("a\x1b[1\x1b[A"), 5); got != 4 {
		t.Fatalf("cutBeforeSequence(aborted-CSI, 5) = %d, want 4", got)
	}
}

func TestAdversarialReviewRegressions(t *testing.T) {
	// 1. Multi-line run approval command + tiny drawer height never overflows h.
	m := newTestModel()
	m.resize(80, 20)
	m.panel = panelRuns
	m.panelMsg = "status\nsecond line"
	m.panelEdit = panelEditRunApprove
	m.panelDraft = strings.Repeat("approve ", 30)
	m.runApprRunID = "r1"
	m.runApprID = "ap-locked"
	m.runs = []client.Run{{
		ID:     "r1",
		Status: "waiting_approval",
		Model:  "m",
		PendingApprovals: []client.RunApproval{
			{ID: "ap-other", Risk: "shell_exec", Command: "ls"},
			{ID: "ap-locked", Risk: "destructive", Command: "echo a\necho b\necho c\necho d", Friction: true},
		},
	}}
	// Preview must show the locked approval, not ap-other, and collapse newlines.
	prev := plain(m.runApprovalPreview(70))
	if !strings.Contains(prev, `echo a\necho b`) || strings.Contains(prev, "ls") {
		t.Fatalf("runApprovalPreview did not stay pinned to locked approval: %q", prev)
	}
	// Drawer render must stay within height budget h=6.
	rendered := m.renderPanel(80, 6)
	if lc := lineCount(rendered); lc > 6 {
		t.Fatalf("renderPanel overflowed h=6: got %d lines:\n%s", lc, plain(rendered))
	}

	// 2. Switching to openModels/openConfig clears panelEditRunApprove & locked ids.
	m.openConfig()
	if m.panelEdit != panelEditNone || m.runApprRunID != "" || m.runApprID != "" || m.panelDraft != "" {
		t.Fatalf("openConfig leaked panelEdit state: edit=%d run=%q ap=%q draft=%q",
			m.panelEdit, m.runApprRunID, m.runApprID, m.panelDraft)
	}

	// 3. handleRunsMsg clears panelEditRunApprove when the locked approval vanishes.
	m.panel = panelRuns
	m.panelEdit = panelEditRunApprove
	m.runApprRunID = "r1"
	m.runApprID = "ap-locked"
	m.handleRunsMsg(runsMsg{runs: []client.Run{{ID: "r1", Status: "running"}}})
	if m.panelEdit != panelEditNone || m.runApprRunID != "" {
		t.Fatalf("handleRunsMsg kept stale panelEditRunApprove open: edit=%d", m.panelEdit)
	}

	// 4. Negative TaskIdx picks unique slot past existing agents and manifest.
	m2 := newTestModel()
	m2.msgs = []message{{
		role:      roleAsst,
		streaming: true,
		steps: []step{{
			name:     "delegate_tasks",
			subagent: true,
			manifest: []taskSlot{{goal: "g0"}, {goal: "g1"}},
		}},
		items: []turnItem{{stepIdx: 0}},
	}}
	m2.attachSubState(0, client.Event{TaskID: "t1", TaskIdx: 1, Phase: "active"})
	m2.attachSubState(0, client.Event{TaskID: "neg", TaskIdx: -1, Phase: "active"})
	if got := m2.msgs[0].steps[0].card("neg").idx; got < 2 {
		t.Fatalf("negative TaskIdx collided with manifest/existing idx: got %d, want >= 2", got)
	}

	// 5. handlePlanMsg clamps panelSel when steps shrink.
	m3 := newTestModel()
	m3.panel = panelPlan
	m3.panelSel = 4
	m3.handlePlanMsg(planMsg{snap: client.PlanSnapshot{
		Found:   true,
		Version: 2,
		Steps:   []client.PlanStep{{ID: "s1", Title: "one"}, {ID: "s2", Title: "two"}},
	}})
	if m3.panelSel != 1 {
		t.Fatalf("handlePlanMsg did not clamp panelSel: got %d, want 1", m3.panelSel)
	}

	// 6. ingestWireBatch evaluates planFollowup before sendQueued so a dirty
	// plan sees !m.busy and arms a confirm refresh instead of freezing.
	m4 := newTestModel()
	m4.resize(80, 24)
	m4.busy = true
	m4.sessionID = "s1"
	m4.planDirty = true
	m4.planConfirmIssued = false
	m4.queue = []string{"next turn"}
	m4.msgs = []message{{role: roleAsst, streaming: true}}
	m4.curIdx = 0
	m4.ingestWireBatch([]client.Event{{Type: "done"}})
	if m4.planDebSeq == 0 {
		t.Fatal("planFollowup did not run before sendQueued — dirty plan strip froze across queued turn")
	}
}
