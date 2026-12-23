package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/BackendStack21/bodek/internal/client"
)

func TestOverhaulFindAllowsNAndReversesCleanly(t *testing.T) {
	m := newTestModel()
	m.resize(80, 20)
	filler := strings.Repeat("filler line\n", 25)
	m.msgs = []message{
		{role: roleAsst, content: "first main token " + filler},
		{role: roleAsst, content: "second main token " + filler},
		{role: roleAsst, content: "third main token " + filler},
	}
	m.refresh()

	m.openFind()
	// Searching for "main" must keep 'n' in the query rather than eating it.
	for _, r := range "main" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if string(m.find.query) != "main" {
		t.Fatalf("find query = %q, want %q", string(m.find.query), "main")
	}
	if len(m.find.matches) != 3 {
		t.Fatalf("matches = %d, want 3", len(m.find.matches))
	}

	// Jump forward twice (match 1/3 -> match 2/3), then reverse (ctrl+p) back to match 1/3.
	m.Update(key("enter"))
	y0 := m.vp.YOffset
	m.Update(key("enter"))
	y1 := m.vp.YOffset
	if y1 <= y0 || m.find.sel != 1 {
		t.Fatalf("second jump failed: sel=%d y0=%d y1=%d", m.find.sel, y0, y1)
	}
	if bar := plain(m.findBar()); !strings.Contains(bar, "match 2/3") {
		t.Errorf("findBar missing position readout: %q", bar)
	}
	m.Update(key("ctrl+p"))
	if m.find.sel != 0 || m.vp.YOffset != y0 {
		t.Fatalf("ctrl+p did not return to match 1/3: sel=%d y=%d want 0/%d", m.find.sel, m.vp.YOffset, y0)
	}

	// Highlighting paints active query in visible viewport rows.
	if tv := m.transcriptView(); !strings.Contains(tv, selOn) {
		t.Error("expected find match highlight in transcriptView()")
	}
}

func TestOverhaulKeyboardInspectEntryAndHiddenDraftProtection(t *testing.T) {
	m := newTestModel()
	m.resize(80, 24)
	m.ta.SetValue("important draft")
	m.msgs = []message{{
		role: roleAsst,
		steps: []step{{
			name:     "delegate_tasks",
			subagent: true,
			done:     true,
			result:   "done",
			agents: []*agentCard{
				{taskID: "a1", idx: 0, phase: "finished", status: "success"},
				{taskID: "a2", idx: 1, phase: "finished", status: "success"},
			},
		}},
		items: []turnItem{{stepIdx: 0}},
	}}
	m.refresh()

	// alt+e enters inspect mode from keyboard.
	m.Update(key("alt+e"))
	if !m.validInspect() {
		t.Fatal("alt+e did not enter inspect mode")
	}
	// Backspace / ctrl+w while inspecting must NOT mutate the hidden composer draft.
	m.Update(key("backspace"))
	m.Update(key("ctrl+w"))
	if m.ta.Value() != "important draft" {
		t.Fatalf("hidden draft mutated while inspecting: %q", m.ta.Value())
	}
	// Left cycles sub-agent chips in reverse.
	m.Update(key("left"))
	if m.msgs[0].steps[0].focusedIdx() != 1 {
		t.Fatalf("left chip cycle = %d, want 1", m.msgs[0].steps[0].focusedIdx())
	}
	// alt+e toggles inspect off.
	m.Update(key("alt+e"))
	if m.validInspect() {
		t.Fatal("second alt+e did not exit inspect mode")
	}
}

func TestOverhaulHomeResumeRespectsNonEmptyDraft(t *testing.T) {
	m := newTestModel()
	m.resize(80, 24)
	m.homePrompt = "old"
	m.homeSess = []client.Session{{ID: "s1", Task: "previous"}}
	m.ta.SetValue("fix issue ")

	if cmd := m.handleHomeResumeKey("1"); cmd != nil {
		t.Fatal("home quick-resume hijacked digit typed into a non-empty draft")
	}
	if out := plain(m.sessionHome()); !strings.Contains(out, "^L clears") || strings.Contains(out, "^K clears") {
		t.Errorf("sessionHome copy wrong: %q", out)
	}
}

func TestOverhaulWindowedSlashACAndPinnedNotice(t *testing.T) {
	m := newTestModel()
	m.resize(80, 24)
	m.ta.SetValue("/")
	m.syncAC()
	if !m.ac.open {
		t.Fatal("expected slash autocomplete to open")
	}
	if h := lineCount(m.acPopup()); h > maxACRows+3 {
		t.Fatalf("slash acPopup not windowed: %d lines (cap %d)", h, maxACRows+3)
	}

	// Pinned notice renders when scrolled up in history.
	m.closeAC()
	m.msgs = []message{{role: roleAsst, content: strings.Repeat("line\n", 40)}}
	m.refresh()
	m.vp.GotoTop()
	m.pushNote("turn 1/1 — alt+y copies this reply", time.Now().Add(noticeTTL))
	if pn := plain(m.pinnedNotice()); !strings.Contains(pn, "turn 1/1") {
		t.Fatalf("pinnedNotice missing while scrolled up: %q", pn)
	}
}

func TestOverhaulOverlayWheelAndStepClickToggle(t *testing.T) {
	m := newTestModel()
	m.resize(80, 24)
	m.msgs = []message{{
		role:  roleAsst,
		steps: []step{{name: "shell", arg: "ls", done: true, result: "ok"}},
		items: []turnItem{{stepIdx: 0}},
	}}
	m.refresh()

	// Wheel while palette is open moves palette selection instead of transcript.
	m.Update(key("ctrl+k"))
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	if m.pal.sel != 1 {
		t.Fatalf("wheel down did not advance palette selection: sel=%d", m.pal.sel)
	}
	m.pal.open = false

	// Clicking a step opens it; clicking it a second time collapses it.
	if len(m.stepLineIndex) == 0 {
		t.Fatal("expected stepLineIndex entry")
	}
	stepY := headerHeight + m.stepLineIndex[0].line - m.vp.YOffset
	m.mouseClick(4, stepY)
	if !m.msgs[0].steps[0].expanded {
		t.Fatal("first step click did not expand step")
	}
	m.mouseClick(4, stepY)
	if m.msgs[0].steps[0].expanded {
		t.Fatal("second step click did not collapse expanded step")
	}
}

func TestOverhaulPanelEditPasteQueueEditAndHistoryDetach(t *testing.T) {
	m := newTestModel()
	m.resize(80, 24)

	// Panel edit accepts paste and ctrl+w.
	m.panel = panelMemory
	m.panelEdit = panelEditFact
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("hello world"), Paste: true})
	if m.panelDraft != "hello world" {
		t.Fatalf("panelEdit dropped paste: %q", m.panelDraft)
	}
	m.Update(key("ctrl+w"))
	if m.panelDraft != "hello " {
		t.Fatalf("panelEdit ctrl+w = %q, want %q", m.panelDraft, "hello ")
	}
	m.closePanel()

	// Queue edit pulls selected prompt into empty composer.
	m.queue = []string{"fix typo", "second"}
	m.qfocus = true
	m.Update(key("e"))
	if m.ta.Value() != "fix typo" || len(m.queue) != 1 || m.qfocus {
		t.Fatalf("queue edit failed: draft=%q queue=%v qfocus=%v", m.ta.Value(), m.queue, m.qfocus)
	}

	// Editing recalled history detaches histNav so ctrl+n does not overwrite edits.
	m.history = []string{"old prompt", "newer prompt"}
	m.ta.SetValue("my draft")
	m.Update(key("ctrl+p"))
	if m.ta.Value() != "newer prompt" {
		t.Fatalf("ctrl+p did not recall history: %q", m.ta.Value())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("!")})
	if m.histNav {
		t.Fatal("typing after recall did not detach histNav")
	}
	m.Update(key("ctrl+n"))
	if !strings.HasSuffix(m.ta.Value(), "!") {
		t.Fatalf("ctrl+n overwrote edited prompt: %q", m.ta.Value())
	}
}

func TestOverhaulReduceMotionUltrawideAndDynamicHints(t *testing.T) {
	// ReduceMotion freezes spinner to static single frame and skips blink.
	cl := &client.Client{Events: make(chan client.Event, 4)}
	m := New(cl, Options{ReduceMotion: true})
	if len(m.sp.Spinner.Frames) != 1 || m.sp.Spinner.Frames[0] != "⠿" {
		t.Fatalf("ReduceMotion did not freeze spinner: %v", m.sp.Spinner.Frames)
	}

	// Ultrawide terminal caps glamour wrap width at 108 cols.
	m.resize(220, 40)
	if m.glamWrap != 108 {
		t.Fatalf("ultrawide glamWrap = %d, want 108", m.glamWrap)
	}

	// Dynamic approval hints switch to Alt+ when draft is non-empty.
	m.approvals = []client.Event{{ID: "a1", Risk: "high", Command: "rm -rf x", AllowTrust: true}}
	if !strings.Contains(plain(m.approvalBody()), "HIGH RISK") {
		t.Error("high-risk approval missing non-color HIGH RISK badge")
	}
	m.ta.SetValue("unfinished thought")
	if row := plain(m.approvalActionRow(&m.approvals[0], 80)); !strings.Contains(row, "Alt+A") || !strings.Contains(row, "Alt+D") {
		t.Errorf("approvalActionRow did not switch to Alt+ with non-empty draft: %q", row)
	}

	// panelFooter preserves mode prefix even when overflowing.
	m.approvals = nil
	m.resize(40, 20)
	m.panel = panelRuns
	pf := plain(m.panelFooter("long action one", "long action two", "esc close"))
	if !strings.Contains(pf, "runs") {
		t.Errorf("panelFooter dropped mode prefix on overflow: %q", pf)
	}
	if lipgloss.Width(pf) > 40 {
		t.Errorf("panelFooter overflowed width 40: %d", lipgloss.Width(pf))
	}
}

func TestOverhaulAdversarialRegressions(t *testing.T) {
	// #1: composerCaretByte handles soft-wrapped lines and wide CJK glyphs.
	m := newTestModel()
	m.resize(40, 20)
	longWrapped := strings.Repeat("word ", 14) + "@main"
	m.ta.SetValue(longWrapped)
	if got := m.composerCaretByte(); got != len(longWrapped) {
		t.Errorf("soft-wrapped composerCaretByte = %d, want %d", got, len(longWrapped))
	}
	cjk := "日本語 @foo"
	m.ta.SetValue(cjk)
	if got := m.composerCaretByte(); got != len(cjk) {
		t.Errorf("CJK composerCaretByte = %d, want %d", got, len(cjk))
	}

	// #2: pinnedNotice stays in lockstep with relayout across scroll/jumpTurn/prune.
	m2 := newTestModel()
	m2.resize(80, 24)
	for range 6 {
		m2.msgs = append(m2.msgs,
			message{role: roleUser, content: "question"},
			message{role: roleAsst, content: strings.Repeat("line\n", 10)},
		)
	}
	m2.refresh()
	m2.Update(key("alt+up")) // jumpTurn scrolls up AND adds transient notice
	if rows := viewRows(m2); rows != m2.height {
		t.Errorf("jumpTurn + pinnedNotice overflowed: viewRows=%d height=%d", rows, m2.height)
	}
	// Wheel scroll while notice is live must also preserve exact height.
	m2.Update(key("ctrl+g"))
	m2.addTransientNote("scroll test")
	m2.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	if rows := viewRows(m2); rows != m2.height {
		t.Errorf("wheel up + pinnedNotice overflowed: viewRows=%d height=%d", rows, m2.height)
	}
	m2.pruneNotices(time.Now().Add(time.Minute))
	if rows := viewRows(m2); rows != m2.height {
		t.Errorf("after pruneNotices: viewRows=%d height=%d", rows, m2.height)
	}

	// #3: highlightFindBlock safely handles UTF-8 runes whose lower-case byte length changes.
	for _, tc := range []struct{ row, q string }{
		{"İfoo", "foo"},
		{"İfoo bar", "foo"},
		{"İéx", "é"},
		{"İfoo", "İ"},
		{"Kelvin scale", "elvin"},
	} {
		out := highlightFindBlock(tc.row, tc.q)
		if plain(out) != tc.row {
			t.Errorf("highlightFindBlock(%q, %q) corrupted text: %q", tc.row, tc.q, plain(out))
		}
		if out == tc.row {
			t.Errorf("highlightFindBlock(%q, %q) dropped highlight", tc.row, tc.q)
		}
	}

	// #4 & #5: narrow drawer tabBar and drawerRow never overflow width.
	m3 := newTestModel()
	m3.resize(20, 16)
	m3.panel = panelPlan
	m3.plan = client.PlanSnapshot{Version: 3, Steps: []client.PlanStep{{ID: "1", Title: "step one", Status: "done"}}}
	if got := m3.tabBar(-4); got != "" {
		t.Errorf("tabBar(-4) = %q, want empty", got)
	}
	for _, ln := range strings.Split(plain(m3.renderPanel(20, 10)), "\n") {
		if w := lipgloss.Width(ln); w > 20 {
			t.Errorf("narrow drawer line overflowed 20: width=%d (%q)", w, ln)
		}
	}
	if w := lipgloss.Width(plain(m3.drawerRow(true, "very long label", "meta", 8))); w > 8 {
		t.Errorf("drawerRow(w=8) overflowed: width=%d", w)
	}

	// #6: shelf and footer clicks respect inspectChrome and modal overlays.
	m4 := newTestModel()
	m4.resize(80, 20)
	m4.msgs = []message{{
		role: roleAsst,
		items: []turnItem{
			{stepIdx: 0},
			{reply: true, text: strings.Repeat("line\n", 25)},
		},
		steps: []step{{name: "shell", arg: "ls", done: true}},
	}}
	m4.queue = []string{"queued prompt"}
	m4.refresh()
	m4.openInspectStep(0, 0)
	shelfY := m4.height - footerHeight - (m4.ta.Height() + 2) - 1
	m4.mouseClick(5, shelfY)
	if m4.qfocus {
		t.Error("shelf click during inspectChrome hijacked qfocus")
	}
	m4.clearInspect()
	m4.vp.GotoTop()
	m4.openFind()
	m4.mouseClick(5, m4.height-1)
	if m4.vp.AtBottom() {
		t.Error("footer click while find open jumped viewport to bottom")
	}

	// #7: wheel prioritizes palette over drawer and preserves mid-drag transcript scroll.
	m5 := newTestModel()
	m5.resize(80, 20)
	m5.panel = panelSessions
	m5.sessions = []client.Session{{ID: "s1"}, {ID: "s2"}, {ID: "s3"}}
	m5.togglePalette()
	m5.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if m5.pal.sel != 1 || m5.panelSel != 0 {
		t.Errorf("palette wheel routed wrong: pal.sel=%d panelSel=%d", m5.pal.sel, m5.panelSel)
	}
	m5.togglePalette()
	m5.panel = panelNone
	m5.popover = true
	for range 50 {
		m5.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	}
	if m5.popScroll > m5.popoverMaxScroll() {
		t.Errorf("popScroll %d exceeded max %d", m5.popScroll, m5.popoverMaxScroll())
	}

	// #8: empty clarify enter renders note and schedules noticeSweep.
	m6 := newTestModel()
	m6.clarify = &client.Event{Type: "clarify_request", ID: "c1", Question: "pick one"}
	_, cmd := m6.handleClarifyKey(key("enter"))
	if cmd == nil {
		t.Error("empty clarify enter must schedule noticeSweep")
	}
	if len(m6.notices) == 0 {
		t.Error("empty clarify enter must push feedback note")
	}

	// #9: openFind closes AC so inputAreaHeight matches inputArea.
	m7 := newTestModel()
	m7.resize(80, 20)
	m7.openCmdAC("")
	m7.openFind()
	if m7.ac.open {
		t.Error("openFind left ac.open true")
	}
	if rows := viewRows(m7); rows != m7.height {
		t.Errorf("openFind after AC overflowed: viewRows=%d height=%d", rows, m7.height)
	}

	// #10: transcriptVP handles negative Height defensively.
	vp := newTranscriptVP(40, -5)
	vp.SetContent("a\nb\nc")
	if got := vp.maxYOffset(); got != 3 {
		t.Errorf("negative Height maxYOffset = %d, want 3", got)
	}
	if got := vp.ScrollPercent(); got != 1.0 {
		t.Errorf("negative Height ScrollPercent = %v, want 1.0", got)
	}
}
