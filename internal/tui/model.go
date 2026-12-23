package tui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/BackendStack21/bodek/internal/client"
	"github.com/BackendStack21/bodek/internal/tokens"
	"github.com/BackendStack21/bodek/internal/update"
	"github.com/BackendStack21/bodek/internal/workspace"
)

// role identifies who authored a conversation entry.
type role int

const (
	roleUser role = iota
	roleAsst
	roleNote
)

// step is a single tool invocation within an assistant turn.
type step struct {
	name         string
	arg          string
	callArgs     string // retained tool-call arguments for deliberate inspection
	argsOmitted  bool   // callArgs exceeded the bounded inspection limit
	result       string // sanitized tool output (multi-line); excerpted at render
	detailOffset int    // first visible line in the expanded response
	done         bool
	isErr        bool          // the result reads as a failure (tints the status glyph red)
	subagent     bool          // this call delegates to a sub-agent (renders its log tree)
	logs         []string      // nested sub-agent activity, from subagent_log events
	agents       []*agentCard  // live per-task telemetry, from subagent_state frames
	manifest     []taskSlot    // delegate arg parsed at tool-call time: per-task identity
	resultCard   *agentResult  // framed result envelope (delegate tools)
	expanded     bool          // user has expanded this step to show full output/logs
	agentSel     int           // focused chip: 0 = none, else 1-based SA number
	started      time.Time     // when the tool_call arrived; zero for resumed history
	dur          time.Duration // wall-clock the call took; 0 until the result lands
	// Render cache for finished steps (peek/detail are expensive to re-parse).
	blockCache      string
	blockRefs       []stepRef
	blockWidth      int
	blockExpanded   bool
	blockExpandAll  bool
	blockDetailRows int
}

// replyCardIdx is the stepIdx sentinel for answer-card hit boxes
// (turn heads use -1). Clicking a card copies that turn's reply.
const replyCardIdx = -2

// stepRef maps a rendered transcript line to a specific step for mouse
// hit-testing. Answer-card ranges reuse this type with stepIdx
// replyCardIdx; end is the inclusive last line of the card.
type stepRef struct {
	msgIdx   int
	stepIdx  int
	line     int
	end      int // inclusive last line; 0 = single-line (heads, chips)
	agentIdx int // chip target (task idx); ignored unless x1 > x0
	x0, x1   int // chip hit box in viewport columns; 0,0 = head row
}

// turnItem is one entry in a turn's chronological timeline: a reasoning
// block, a tool call, or a response text segment (one think→reply cycle),
// in arrival order.
type turnItem struct {
	thinking    bool          // true = reasoning block
	reply       bool          // true = response text segment
	text        string        // thinking / reply text (stored in full)
	textBuf     []byte        // append-only streaming buffer backing text
	stepIdx     int           // index into msg.steps when a tool call
	open        bool          // reasoning: user wants the full block (live turns auto-open)
	rendered    string        // cached glamour render (reply segments)
	renderedLen int           // len(text) when rendered was produced
	started     time.Time     // reasoning: when the block opened; zero on replay
	dur         time.Duration // reasoning: sealed when the cycle yields; 0 while live

	// draft marks a reply the engine superseded by re-asking the model
	// (answer_superseded): it folds to one row and opens like reasoning.
	// draftReason is the wire reason (completion_nudge | verify_retry).
	draft       bool
	draftReason string
}

// isStep reports whether the item references a tool step rather than
// reasoning, a reply segment, or a superseded draft.
func (it turnItem) isStep() bool { return !it.thinking && !it.reply && !it.draft }

// foldable reports whether the item opens on demand (Enter while
// inspecting, ^E): non-empty reasoning blocks and superseded drafts.
func (it turnItem) foldable() bool {
	return (it.thinking || it.draft) && strings.TrimSpace(it.text) != ""
}

// turnStats is the telemetry of one finalized assistant turn, captured from the
// done event plus locally-tracked timing/tool activity. It powers the per-turn
// stat line and the /stats session dashboard.
type turnStats struct {
	latency       float64       // model latency reported by the server (seconds)
	wall          time.Duration // wall-clock from prompt submit to done
	ctxTok        int           // run-cumulative input (billing; inputTokens / legacy contextTokens)
	outTok        int           // output tokens produced this turn
	cacheWrite    int           // provider cache writes (prompt cache stores)
	cacheRead     int           // provider cache hits
	cachedTok     int           // automatic prefix-match cache tokens
	toolCount     int           // tool invocations this turn
	toolGlyphs    []string      // up to 4 deduped tool glyphs, in first-seen order
	thought       bool          // the model streamed reasoning this turn
	tokPerSec     float64       // last think-step rate; 0 = unknown (never invented)
	tokPerSecKind string        // client.TokPerSecGeneration | TokPerSecE2E | ""
	ttftMs        int64         // last-call time-to-first-token; 0 = unknown
	callDurMs     int64         // last-call wall; 0 = unknown
	llmDurMs      int64         // run-total think-step LLM duration (done only)
}

// message is one entry in the transcript.
type message struct {
	role         role
	content      string // raw text/markdown
	contentBuf   []byte // append-only streaming buffer backing content
	rendered     string // cached glamour render (assistant, finalized)
	thinking     string // captured reasoning for this turn (finalized)
	steps        []step
	items        []turnItem // chronological timeline of reasoning blocks and tool calls
	receiptCache receipt    // incremental receipt cached across completed steps
	receiptSteps int        // number of completed steps folded into receiptCache
	receiptFiles map[string]struct{}
	streaming    bool
	stats        *turnStats // finalized-turn telemetry; nil while streaming / for history
	raw          bool       // content is pre-styled; render verbatim, never re-render
	help         bool       // raw /help card: regenerated (not glamour) on theme switch
	sentAt       time.Time  // user turns: when the prompt was submitted (drives the head's age)
	collapsed    bool       // turn card folded to its head + summary line (c)
	systemWake   bool       // server-initiated turn (background-job wake): marker on the card
	failed       bool       // the run ended in error — ✗ marks the turn head (in-session state; replay does not restore it)
	unverified   bool       // the final answer failed odek's verification (done.verified, or a persisted marker on replay)
	committed    int        // live turns: items before this index are final (bulk text, a shipping verdict) and paint before done (see heldFrom)
	paintLive    bool       // live turn on an engine that never supersedes answers (odek < v2.33): nothing is held

	plainPrinted int // reply bytes already emitted to linear scrollback
}

// Options carries startup display info into the model.
type Options struct {
	Model       string
	Sandbox     bool
	CWD         string
	LogPath     string // file the spawned server's stderr is captured to, if any
	OdekVersion string // engine version for the header (empty when attached/unknown)
	Version     string // bodek's own version; drives the startup update check

	// Attention controls (see attention.go): Bell rings the terminal bell
	// when a turn completes or an approval waits (--bel=false mutes);
	// Notify raises desktop notifications via OSC 9 (--notify).
	Bell   bool
	Notify bool

	// ReduceMotion slows the transcript's live-motion surfaces (clock lane
	// cadence, accent pulses) for motion-sensitive readers (--reduce-motion).
	ReduceMotion bool

	// Theme names the startup palette (ember-dark, ember-light,
	// high-contrast, obsidian, classic). Empty defers to BODEK_THEME, then the
	// settings file — the same order /theme persists into.
	Theme string

	// Verbosity names the startup noise dial (quiet, normal, detailed).
	// Empty keeps the default: normal.
	Verbosity string

	// OnThemeChange persists a runtime /theme switch. Nil (tests, embedded
	// uses) skips persistence; an error surfaces as a note while the
	// switch still applies for this run.
	OnThemeChange func(name string) error

	// OnVerbosityChange persists a runtime /verbosity switch. Nil skips
	// persistence; an error surfaces as a note while the dial still applies.
	OnVerbosityChange func(name string) error

	// Thinking is the startup reasoning depth (disabled, low, medium, high).
	// Empty inherits the odek serve default until the user sets a level.
	Thinking string

	// OnThinkingChange persists a runtime /thinking switch. Nil skips
	// persistence; an error surfaces as a note while the level still applies.
	OnThinkingChange func(level string) error

	// Workspace, when set, persists per-cwd draft/queue/history and the
	// last session id. Tests leave it nil so they never touch disk.
	Workspace *workspace.Store

	// Fresh skips last-session resume (--new / after /new).
	Fresh bool

	// ResumeSession names one exact session id to resume on start
	// (--session <id>). It beats the cwd's last-session id from the
	// workspace store; Fresh (--new) still wins. Empty keeps the
	// workspace-driven default.
	ResumeSession string

	// Plain selects the linear rendering mode: no alt-screen, append-only
	// scrollback transcript, severity prefixes instead of color (--plain).
	Plain bool

	// Reconnect, when set, redials the server after the socket drops. The
	// session resumes transparently: every prompt already carries
	// session_id + auth_token, so the next send re-binds it server-side.
	Reconnect func() (*client.Client, error)
}

// Model is the Bubble Tea model for bodek.
type Model struct {
	cl           *client.Client
	events       <-chan client.Event
	opts         Options
	th           theme
	tokens       *tokens.Store
	bell         bool // terminal bell on done / approval (--bel)
	notify       bool // OSC 9 desktop notifications (--notify)
	plain        bool // linear mode: scrollback transcript, minimal chrome (--plain)
	reduceMotion bool // calmer transcript: slower clock lane, no accent pulses

	width, height    int
	ready            bool
	lastPinnedNotice bool

	vp   transcriptVP
	ta   textarea.Model
	sp   spinner.Model
	glam *glamour.TermRenderer

	msgs       []message
	curIdx     int // index of the streaming assistant message, -1 when idle
	busy       bool
	wakeArmed  bool // bg_wake seen but its turn not carded yet: arms the lazy wake marker
	runStart   time.Time
	inBatch    bool      // ingestWireBatch is draining frames: handleEvent parks follow-ups in batchCarry
	batchCarry []tea.Cmd // follow-up cmds collected during the batch
	lastEvent  time.Time // (R5) last eventBatchMsg arrival; drives the stale-age head segment
	lastTool   string
	lastArg    string

	failBellFired bool   // (A3) the failure BEL rang for this turn — guard against double-fire
	apprBells     []bool // per-approval urgent-window BEL latch, parallel to apprDeadlines
	apprSweeping  bool   // an approvalExpireMsg tick is in flight (one chain at a time)

	approvals      []client.Event   // pending approval queue — odek runs parallel tools, so requests FIFO
	apprDeadlines  []time.Time      // per-approval expiry, stamped on arrival (parallel to approvals)
	apprSel        int              // highlighted option in the approval panel
	apprExpanded   bool             // tab: show the full command/description text
	apprTyped      string           // friction mode: the literal word being typed ("approve")
	apprEditing    bool             // explicit focus on the friction confirmation editor
	apprOffset     int              // expanded approval command page
	ac             autocomplete     // @-reference completion state
	pal            palState         // ⌘K command palette — the navigation spine
	skillSuggest   *client.Event    // pending skill suggestion card (skill_event "suggested")
	clarify        *client.Event    // pending principal-channel question
	clarifyBuf     string           // typed answer (not the composer)
	clarifyOff     int              // first painted question row when the question outgrows the card
	queue          []string         // prompts typed mid-turn, sent when the turn ends
	qfocus         bool             // the queue strip owns the keyboard (ctrl+q)
	qsel           int              // selected strip row while qfocus
	qarm           int              // armed-for-delete row while qfocus (-1 = none)
	qRefused       string           // queueSendKey of a head refused as too large (drain stays quiet until it changes)
	lastPrompt     string           // most recent prompt sent — /retry re-sends it
	ws             *workspace.Store // nil in tests unless injected
	pendingResume  string           // cwd last-session id; consumed by resumeLast
	resumeInFlight bool             // startup resume fetch pending: hold queued/new prompts until it lands
	resumeGen      int              // bumped by /new: a session detail fetched before it is stale
	resumeTitle    string           // sanitized last-session title for the home card
	attachPaths    []string         // original paths for staged files (persist only)
	persistSeq     int              // generation guard for persistDraftMsg
	copyMark       copySpan         // alt+m span start; zero = none
	homePrompt     string           // last user prompt, kept across ^L for the session home
	homeReceipt    string           // last turn's coding receipt, shown on the cleared home
	homeSess       []client.Session // recent sessions for the home dashboard
	homeSessDone   bool             // the current clear's fetch already ran
	homeSessGen    int              // bumped per clear; stale fetches dropped
	focusIdx       int              // transcript cursor: turn head alt+↑/↓ last jumped to (-1 none)
	inspect        *inspectTarget   // explicit keyboard focus on one transcript item

	history   []string // submitted prompts, newest last (recalled with ↑)
	histNav   bool     // true while ^P/^N is walking the history
	histIdx   int      // index into history while navigating
	histDraft string   // input stashed while navigating history

	model               string
	sandbox             bool
	sessionID           string
	sessionLive         bool   // a prompt created/adopted this session — copy-session-id's gate
	awaitSessionConfirm bool   // armed per prompt; cleared by the confirming session frame
	suppressRemember    bool   // one-shot: /new's first post-reconnect session frame must not re-persist
	authToken           string // session-scoped token (for cancel / resume)
	pendModel           string // model to apply on the next prompt
	thinking            string // canonical: "" inherit, or disabled|low|medium|high
	expandAll           bool   // Ctrl+E: render every step's full output/logs

	odekVersion  string // engine version, shown in the cockpit stats sheet ("" hides it)
	bodekVersion string // bodek's own version, for the startup update check

	panel    panelMode
	sessions []client.Session
	models   []client.ModelInfo
	panelSel int
	panelMsg string // status/error line inside a panel
	// Detail submode for the management tabs: Enter expands the selected
	// row into a readable block (skill description, full fact text, MCP
	// args, raw config JSON) — the promote/delete gates assume the human
	// can see what they are gating.
	panelDetail  bool // management tab: detail view open
	detailScroll int  // detail view top-line scroll offset
	popScroll    int  // cockpit card top-line offset
	popover      bool // cockpit overlay (h): server/link/budget/session consolidation

	// Sessions panel state: server-side search plus paged "load more".
	sessQuery    string        // applied search text (server-side substring match)
	sessHasMore  bool          // last page was full — more may follow
	panelEdit    panelEditMode // text-entry submode while a panel is open
	panelDraft   string        // the text being edited (search query / rename)
	runApprRunID string        // run ID locked in while panelEditRunApprove is open
	runApprID    string        // approval ID locked in while panelEditRunApprove is open
	confirm      confirmKind   // armed destructive action: y fires, any other key disarms
	stopTarget   string        // task_id armed by confirmStopAgent

	agentsReg         []client.SubagentEntry // agents tab: sub-agent registry snapshot
	agentsSeq         int                    // agents-tab poll generation; stale ticks drop
	eventsTabSeq      int                    // events-tab poll generation; stale ticks drop
	kickAgents        bool                   // pending agents-tab refresh (flushKicks)
	kickJobs          bool                   // pending jobs-tab refresh (flushKicks)
	kickMemory        bool                   // pending memory-tab refresh (flushKicks)
	planConfirmIssued bool                   // tool_result debounce fired a confirm fetch

	// Background jobs tab + lifecycle watcher (odek v1.38+ /api/jobs — the
	// engine pushes nothing for job lifecycle, so bodek watches REST).
	jobs          []client.Job
	jobsPrev      map[string]string // watcher diff state: id → last status
	jobsSeq       int               // tab poll generation
	reconnGen     int               // reconnect chain generation (manual retry guard)
	jobsWatchSeq  int               // 10s watcher generation
	jobsOff       bool              // server predates /api/jobs — stop watching
	jobsOut       string            // detail: fetched output (sanitized at render)
	jobsOutID     string            // detail: which job the output belongs to
	jobsOutCursor int               // detail: next chunk cursor (0 = end)
	stopJobID     string            // job armed by confirmStopJob

	liveTasks map[string]*agentCard // every unfinished card, any turn: stop paths resolve across turns

	// Drawer state: runs polling + the events feed.
	runs            []client.Run
	feed            []client.RuntimeEvent
	runsSeq         int    // poll generation; a stale tick after closing is dropped
	evSessionFilter bool   // events tab: filter the ring to the active session
	evRunFilter     string // events tab: drill-in — the ring of one run (wins over session)

	// Management tab state (memory / skills / tools / config).
	memView          client.MemoryView
	memRows          []memRow
	pendingMemReload bool   // a stale-row promote failure scheduled a refetch
	memTarget        string // add-fact editor target ("user" | "env")
	skills           []client.Skill
	toolRows         []toolRow
	mcpJump          bool   // a /mcp invocation armed a one-shot focus
	mcpFocus         string // /mcp <name> focus target, consumed on fetch
	cfgRows          []cfgRow
	shutdownReq      bool // shutdown sent — the socket drop is expected, not a failure

	// Cockpit live snapshots (one-shot fetch on open).
	healthSnap *client.Health
	usageSnap  *client.Usage

	sessCtxTok     int
	subCosts       map[string]float64 // finished sub-agent final costs by task id
	sessOutTok     int
	winCtxTok      int // live context-window fill: last parent prompt (windowTokens)
	runCtxCum      int // pre-v2.3: last cumulative contextTokens (fill = delta)
	maxContextWire int // server-reported maxContextTokens; beats /api/models
	lastLatency    float64
	tokPerSec      float64 // live last-call rate from usage/done; 0 = unknown
	tokPerSecKind  string  // client.TokPerSecGeneration | TokPerSecE2E | ""
	ttftMs         int64   // live last-call TTFT; 0 = unknown
	callDurMs      int64   // live last-call wall; 0 = unknown

	// WS protocol v2 server snapshot (server_info on connect, refreshed by
	// every pong) plus the heartbeat that measures it.
	serverStream bool          // server streams token_delta/thinking_delta live
	rtt          time.Duration // last ping round-trip (0 = never measured)
	pingSentAt   time.Time     // when the outstanding heartbeat left
	srvUptime    time.Duration // server uptime at the latest snapshot
	srvConns     int64         // live WS connections at the latest snapshot
	cancelAck    bool          // cancelled seen — the run's trailing error event is expected noise

	attachments []client.Attachment // files staged for the next prompt (/attach)

	limits       client.Limits     // server budget limits + token prices (zero prices → cost hidden)
	serverModel  string            // /api/limits model — effective_prices apply to it
	effectivePrx client.ModelPrice // server-resolved prices for serverModel
	maxContext   int               // active model's context window (0 = unknown → gauge hidden)
	turnStats    []turnStats       // per-turn telemetry retained for the /stats dashboard
	toolTotal    int               // cumulative tool calls this session
	sessionStart time.Time         // first-prompt timestamp, for session wall-clock

	// Planning surface state (see plan.go): WS triggers → debounced REST fetch.
	plan             client.PlanSnapshot // last accepted snapshot
	planVer          int                 // accepted snapshot version (monotonic guard)
	planInit         bool                // any snapshot accepted for this session
	planAvail        planAvailability    // endpoint health tri-state
	planTrig         bool                // a plan tool_result awaits tail-batch pickup
	planLiveKick     bool                // turn start wants the 1s strip poll
	planDirty        bool                // optimistic mutation; only a confirm fetch may land
	planResetPending bool                // session changed; reset+refetch at tail
	freshStart       bool                // /new drop: reconnect lands on a fresh session
	planDebSeq       int                 // debounce window sequence
	planReqSeq       int                 // fetch request sequence
	planPollSeq      int                 // armed poll tick sequence

	status        string
	notices       []string
	noticeExp     []time.Time     // parallel to notices; when each one fades
	noticeAlert   []bool          // parallel to notices; true = alert tier (addNote)
	hintsShown    map[string]bool // JIT hints already delivered (hints.go)
	verbosity     int             // noise dial: 0 normal · 1 quiet · 2 detailed
	disconn       bool
	reconnAttempt int // current redial attempt index (drives the status-line backoff readout)
	quitting      bool
	verifying     bool   // odek's final-answer verification side call is running (status line label)
	plainDraft    string // plain mode: superseded draft text not yet printed to scrollback

	glamWrap  int    // wrap width m.glam was built for; -1 forces rebuild (theme switch)
	logoCache string // cached gradient logo (width-independent)

	canvasFG, canvasBG string            // cached paintCanvas probe colors for the active theme
	canvasReplacer     *strings.Replacer // cached per-theme SGR replacer for paintCanvas
	canvasPad          string            // cached spaces buffer for paintCanvas
	canvasSGRValid     bool              // canvasFG/BG populated; cleared on theme switch
	cardBG             string            // cached surfaceSGR(answerCard); cleared on theme switch
	cardBGValid        bool
	ruleCache          string // cached horizontal rule for ruleWidth
	ruleWidth          int

	convPrefix        string          // joined finalized prefix (assembled from msgBlocks)
	convPrefixSlice   []string        // cached split lines of convPrefix (shared by transcriptVP)
	convPrefixLines   int             // len(convPrefixSlice), cached so refresh skips re-measuring
	convPrefixGen     int             // bumped whenever convPrefixSlice rebuilds
	vpPrefixGen       int             // convPrefixGen last loaded into vp
	vpTailEmpty       bool            // whether last refresh had zero tail lines
	convPrefixRefs    []stepRef       // step header line index for the cached prefix
	convPrefixTurn    []stepRef       // turn-head line index for the cached prefix (stepIdx -1)
	convPrefixReplies []stepRef       // answer-card range index for the cached prefix
	convPrefixMsgs    []stepRef       // per-message first-line index for the cached prefix
	convCount         int             // messages the prefix covers (-1 = wholesale invalid)
	msgBlocks         []msgBlockCache // per-message render cache for the finalized prefix
	tailClockPending  bool            // coalesced live step-clock refresh scheduled
	tailClockSeq      int
	stepLineIndex     []stepRef // full transcript step index for mouse hit-testing
	turnLineIndex     []stepRef // full transcript turn-head index (stepIdx -1) for jump/collapse
	replyLineIndex    []stepRef // answer-card ranges (stepIdx replyCardIdx) for click-to-copy
	msgLineIndex      []stepRef // full transcript per-message first-line index for find jumps
	copyFlashUntil    time.Time // footer ✓ Copied dwell; zero when idle
	copyFlashSeq      int       // drops stale expire ticks after a re-copy
	vpContent         string    // the transcript as handed to the viewport
	vpLines           []string  // vpContent split into rows, built on demand (selection, links)
	sel               selection // mouse text selection (selection.go)
	press             mousePress
	lastClick         clickMark
	selScrollSeq      int         // drops stale edge-scroll ticks
	selScrolling      bool        // an edge-scroll tick is pending
	link              *linkPrompt // open-link confirmation window (links.go)
	find              findState   // transcript search bar (alt+f)

	renderPending bool // a coalesced streaming render is scheduled
	renderSeq     int  // bumped per scheduled flush, to drop stale ticks
}

// New builds the initial model.
func New(cl *client.Client, opts Options) *Model {
	// The startup palette: an explicit option wins, else BODEK_THEME, then
	// the persisted settings default — all resolved by themeName().
	if canonical, ok := canonicalTheme(opts.Theme); ok {
		themeOverride = canonical
	}
	th := newTheme()

	ta := textarea.New()
	ta.Placeholder = "Ask odek anything… (/ commands · @ files)"
	// No per-line prompt glyphs: the rounded box frames the composer, and
	// bubbles repeats the prompt on every row — a stacked ❯❯❯ reads as noise.
	ta.Prompt = " "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(composerMinRows)
	ta.FocusedStyle.CursorLine = th.taCursorLine
	ta.FocusedStyle.Text = th.inputText
	ta.BlurredStyle.Text = th.inputText
	ta.FocusedStyle.Placeholder = th.inputPlaceholder
	ta.BlurredStyle.Placeholder = th.inputPlaceholder
	ta.Focus()

	sp := spinner.New()
	// A smooth braille spinner reads as fluid motion at small size. With
	// motion disabled (NO_MOTION=1) a single static frame replaces it — same
	// footprint, zero animation.
	sp.Spinner = spinner.Spinner{
		Frames: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"},
		FPS:    time.Second / 12,
	}
	if !motionEnabled || opts.ReduceMotion {
		sp.Spinner = spinner.Spinner{Frames: []string{"⠿"}, FPS: time.Second}
	}
	sp.Style = th.spinner

	m := &Model{
		cl:           cl,
		events:       cl.Events,
		opts:         opts,
		th:           th,
		tokens:       tokens.Open(),
		ws:           opts.Workspace,
		ta:           ta,
		sp:           sp,
		curIdx:       -1,
		focusIdx:     -1,
		qarm:         -1,
		model:        opts.Model,
		sandbox:      opts.Sandbox,
		thinking:     seedStartupThinking(opts.Thinking),
		verbosity:    verbosityFrom(opts.Verbosity),
		expandAll:    verbosityFrom(opts.Verbosity) == verbosityDetailed,
		status:       "ready",
		odekVersion:  opts.OdekVersion,
		bodekVersion: opts.Version,
		bell:         opts.Bell,
		notify:       opts.Notify,
		reduceMotion: opts.ReduceMotion,
		plain:        opts.Plain,
	}
	m.restoreWorkspace()
	return m
}

func (m *Model) Init() tea.Cmd {
	var blink tea.Cmd
	if motionEnabled && !m.reduceMotion {
		blink = textarea.Blink
	}
	return tea.Batch(blink, m.sp.Tick, listen(m.events),
		m.fetchModels(), m.fetchLimits(), m.fetchThinkingSeed(), m.checkUpdate(),
		m.armHeartbeat(), enableShiftEnterCmd, m.resumeLast(), m.protocolNote())
}

// pingEvery is the application-level heartbeat cadence (20s). Matches the
// odek ≥ v2.1.0 server keepalive and stays under typical 30–60s proxy idle
// timeouts so a thinking turn that is silent for minutes does not drop the
// socket. The server answers inline — even mid-run — so the ping doubles
// as a liveness probe and the pong refreshes the server snapshot.
const pingEvery = 20 * time.Second

// heartbeatMsg re-arms the heartbeat loop.
type heartbeatMsg struct{}

// armHeartbeat schedules the next ping. The send time is stamped in Update
// when the tick fires (model state must only mutate on the update goroutine);
// only the socket write itself runs async — the client serializes writes.
func (m *Model) armHeartbeat() tea.Cmd {
	return tea.Tick(pingEvery, func(time.Time) tea.Msg {
		return heartbeatMsg{}
	})
}

func (m *Model) handleHeartbeat() tea.Cmd {
	if m.disconn {
		// The socket is down and reconnect is backing off: pinging the dead
		// client only stamps an RTT clock no pong can ever answer. Re-arm.
		return m.armHeartbeat()
	}
	m.pingSentAt = time.Now()
	cl := m.cl
	if cl == nil {
		return m.armHeartbeat()
	}
	send := func() tea.Msg {
		_ = cl.Ping()
		return nil
	}
	return tea.Batch(send, m.armHeartbeat())
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return m, m.resize(msg.Width, msg.Height)

	case tea.KeyMsg:
		return m.handleKey(msg)

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		if m.ac.loading {
			m.refresh()
			return m, cmd
		}
		// The status-line spinner animates outside the viewport; only refresh
		// the transcript for live transcript clocks (the streaming head
		// counter, running step timers), and coalesce that lane.
		if m.busy && m.hasLiveStepClock() {
			return m, tea.Batch(cmd, m.queueTailClock())
		}
		return m, cmd

	case tailClockFlushMsg:
		if msg.seq == m.tailClockSeq && m.tailClockPending {
			m.tailClockPending = false
			if m.busy {
				m.refresh()
			}
		}
		return m, nil

	case heartbeatMsg:
		return m, m.handleHeartbeat()

	case persistDraftMsg:
		m.handlePersistDraft(msg)
		return m, nil

	case renderFlushMsg:
		if msg.seq == m.renderSeq && m.renderPending {
			m.renderPending = false
			m.refreshStreamingReplies()
			m.refresh()
		}
		return m, nil

	case errMsg:
		m.busy = false
		m.status = "error"
		// Close out the turn sendPrompt opened — otherwise the transcript
		// keeps a phantom streaming assistant message with no reply. Same
		// classified card as a server-side error event; the note is the
		// fallback when no turn is open to hold it.
		if i := m.cur(); i >= 0 {
			setTurnMarker(&m.msgs[i], m.errorCard(errText(msg.err)))
		} else {
			m.addNote("error: " + errText(msg.err))
		}
		m.finalize()
		m.restoreComposerPrompt()
		// Pending approvals die with the turn — the same contract done /
		// error / disconnect already document. Leaving them armed captures
		// the keyboard after busy is already false.
		m.approvals = nil
		m.apprDeadlines = nil
		m.apprBells = nil // lockstep with apprDeadlines — a stale latch must not leak
		m.resetApprovalInput()
		m.clearClarify()
		m.relayout() // the busy status line releases its row
		m.refresh()
		// Do not sendQueued here: a write failure is usually a dying
		// socket, and draining the rest would burn them into phantom
		// error cards before EventDisconnected can preserve the queue.
		return m, m.noticeSweep()

	case approvalSendErrMsg:
		// Restore the popped head: the engine never saw the reply. Stay
		// busy and keep the remaining queue — unlike errMsg, this is not
		// a turn-ending write failure.
		reason := errText(msg.err)
		if m.disconn || !m.busy {
			// Disconnect / done / error already dropped the form. A late
			// send-fail must not re-arm a dead gate over the keyboard.
			m.addNote("approval send failed — " + reason)
			m.refresh()
			return m, m.noticeSweep()
		}
		m.approvals = append([]client.Event{msg.ev}, m.approvals...)
		m.apprDeadlines = append([]time.Time{msg.dl}, m.apprDeadlines...)
		m.apprBells = append([]bool{msg.bell}, m.apprBells...)
		m.setRunStatus("approval required")
		m.resetApprovalInput()
		m.addNote("approval send failed — " + reason)
		m.relayout()
		m.refresh()
		return m, tea.Batch(m.noticeSweep(), m.approvalSweep())

	case skillSendErrMsg:
		// Restore the chip: the engine never saw the ack. Stay busy and
		// keep pending approvals — unlike errMsg, this is not a
		// turn-ending write failure.
		reason := errText(msg.err)
		if m.disconn || !m.busy {
			m.addNote("skill send failed — " + reason)
			m.refresh()
			return m, m.noticeSweep()
		}
		ev := msg.ev
		m.skillSuggest = &ev
		m.addNote("skill send failed — " + reason)
		m.relayout()
		m.refresh()
		return m, m.noticeSweep()

	case acResultMsg:
		if msg.seq != m.ac.seq || m.ac.mode != acRef {
			return m, nil // stale response, or popup switched to command mode
		}
		m.ac.loading = false
		m.ac.items = collapseResources(msg.items)
		if m.ac.sel >= len(m.ac.items) {
			m.ac.sel = 0
		}
		m.relayout()
		m.refresh()
		return m, nil

	case sessionsMsg:
		m.handleSessionsMsg(msg)
		m.refresh()
		return m, nil

	case sessionsPageMsg:
		m.handleSessionsPageMsg(msg)
		m.refresh()
		return m, nil

	case modelsMsg:
		m.handleModelsMsg(msg)
		m.refresh()
		return m, nil

	case sessionUpdatedMsg:
		return m, m.handleSessionUpdated(msg)

	case sessionRenamedMsg:
		return m, m.handleSessionRenamed(msg)

	case sessionExportedMsg:
		return m, m.handleSessionExported(msg)

	case restoreAfterExecMsg:
		// tea.Exec's ReleaseTerminal disables mouse and drops the
		// Shift+Enter keyboard protocol; RestoreTerminal does not put
		// either back. Re-arm so the wheel keeps working after a
		// clipboard exec.
		return m, m.restoreAfterExec()

	case copyResultMsg:
		// Local helpers run off-thread (no tea.Exec) — do not re-arm
		// mouse/Shift+Enter; that mode rewrite flickers the alt-screen.
		if msg.err != nil {
			m.copyFlashUntil = time.Time{}
			m.addNote("copy failed — " + msg.err.Error())
			m.refresh()
		}
		return m, nil

	case sessionSwitchMsg:
		return m, m.handleSessionSwitch(msg)

	case palSessionsMsg:
		return m, m.handlePalSessions(msg)

	case homeSessionsMsg:
		m.handleHomeSessions(msg)
		return m, nil

	case runsMsg:
		if m.panel == panelRuns {
			m.handleRunsMsg(msg)
			m.refresh()
			return m, m.armRunPoll() // keeps the 3s chain alive while visible
		}
		return m, nil

	case eventsMsg:
		if m.panel == panelEvents {
			m.handleEventsMsg(msg)
			m.refresh()
			return m, m.armEventsPoll() // keeps the 3s chain alive while visible
		}
		return m, nil

	case eventsTickMsg:
		return m, m.handleEventsTick(msg)

	case runsTickMsg:
		return m, m.handleRunsTick(msg)

	case agentsTickMsg:
		return m, m.handleAgentsTick(msg)

	case planMsg:
		return m, m.handlePlanMsg(msg)

	case planDebounceMsg:
		return m, m.handlePlanDebounce(msg)

	case planTickMsg:
		return m, m.handlePlanTick(msg)

	case runActionMsg:
		return m, m.handleRunAction(msg)

	case runApprovalsMsg:
		return m, m.handleRunApprovals(msg)

	case runStartedMsg:
		return m, m.handleRunStarted(msg)

	case cockpitMsg:
		return m, m.handleCockpitMsg(msg)

	case shutdownDoneMsg:
		if msg.err != nil {
			m.shutdownReq = false // a later drop is a real disconnect again
			m.addNote("shutdown failed: " + msg.err.Error())
			m.refresh()
		}
		return m, m.noticeSweep()

	case mgmtMsg:
		m.handleMgmtMsg(msg)
		m.refresh()
		if msg.tab == panelAgents && m.panel == panelAgents {
			return m, m.armAgentsPoll() // keeps the 3s chain alive while visible
		}
		return m, nil

	case jobsTickMsg:
		return m, m.handleJobsTick(msg)

	case jobsFetchedMsg:
		if msg.sid != "" && msg.sid != m.sessionID {
			// In flight across a switch/resume: the previous session's jobs
			// must not become this session's baseline. Keep the chain alive.
			return m, m.rearmJobs()
		}
		attn := m.applyJobs(msg.jobs, msg.err)
		m.refresh()
		return m, tea.Batch(m.rearmJobs(), m.noticeSweep(), attn)

	case jobOutputMsg:
		return m, m.handleJobOutput(msg)

	case jobStopDoneMsg:
		return m, m.handleJobStopDone(msg)

	case mgmtActionMsg:
		if m.panel == msg.tab {
			return m, m.afterMgmtAction(msg)
		}
		return m, nil

	case mgmtPromoteMsg:
		if m.panel == msg.tab {
			return m, m.afterMgmtPromote(msg)
		}
		return m, nil

	case limitsMsg:
		m.handleLimitsMsg(msg)
		return m, nil

	case thinkingSeedMsg:
		m.applyThinkingSeed(msg)
		m.refresh()
		return m, nil

	case sessionDetailMsg:
		return m, m.handleSessionDetail(msg)

	case sessionDeletedMsg:
		return m, m.handleSessionDeleted(msg)

	case cancelDoneMsg:
		if msg.err != nil {
			m.addNote("cancel failed: " + errText(msg.err))
			m.clearCancelling()
			m.refresh()
		} else {
			// The API accepted the abort; the turn's done event settles the
			// status shortly after. Acknowledge the keypress in the meantime.
			cmd := m.transientNoteCmd("cancelled")
			m.refresh()
			return m, cmd
		}
		return m, m.noticeSweep()

	case stopAgentDoneMsg:
		if msg.err != nil {
			// The stop never left — un-advertise it so the card doesn't
			// claim a stop is in flight.
			if a := m.liveCard(msg.taskID); a != nil {
				a.stopSent = false
			}
			m.addNote("stop failed · " + msg.err.Error())
			m.refresh()
		}
		return m, m.noticeSweep()

	case updateCheckMsg:
		// Silent on error or when already current: the hint only ever nags
		// once, at startup, when a newer release is confirmed.
		if msg.err == nil && update.Newer(msg.latest, m.bodekVersion) {
			m.addNote(fmt.Sprintf("⬆ bodek %s available — run `bodek upgrade`", msg.latest))
			m.refresh()
		}
		return m, m.noticeSweep()

	case eventMsg:
		return m.ingestWireEvent(client.Event(msg))

	case eventBatchMsg:
		return m.ingestWireBatch(msg)

	case reconnectMsg:
		return m.handleReconnect(msg)

	case noticeExpireMsg:
		m.pruneNotices(time.Now())
		m.refresh()
		return m, m.noticeSweep() // re-arm while pending notices remain

	case copyFlashExpireMsg:
		if msg.seq != m.copyFlashSeq {
			return m, nil
		}
		m.copyFlashUntil = time.Time{}
		return m, nil

	case approvalExpireMsg:
		m.apprSweeping = false // this chain's tick landed; approvalSweep may re-arm it
		drop := m.handleApprovalExpiry(time.Now())
		m.refresh()
		return m, tea.Batch(drop, m.approvalSweep()) // re-arm while a form is open

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case selScrollMsg:
		return m, m.handleSelScroll(msg)

	case linkOpenedMsg:
		if msg.err != nil {
			m.addNote("could not open the link — " + errText(msg.err) + " · click it again and press c to copy")
			m.refresh()
		}
		return m, m.noticeSweep()
	}

	// Forward anything else to the focused input. Skip syncComposer on pure
	// cursor blink ticks: blinking never changes draft height.
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	if _, isBlink := msg.(cursor.BlinkMsg); !isBlink {
		m.syncComposer()
	}
	return m, cmd
}

func (m *Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Any key drops a text selection (its copy already happened on release).
	selected := m.selectionVisible()
	if m.sel.on || m.press.down {
		m.clearSelection()
	}
	// An armed destructive confirm captures the keyboard first: y fires the
	// pending delete, ANY other key — palette chords, navigation, esc —
	// disarms. Deletes never fire on the keypress that armed them.
	if m.confirm != confirmNone {
		return m.handleConfirmKey(msg)
	}
	// Stop has one stable path, independent of open drawers or historical details.
	if msg.String() == "ctrl+x" && m.busy {
		return m, m.armConfirm(confirmCancel, "the running turn")
	}
	// An unmapped enhanced-key chord is a diagnostic, not input: intercept
	// the sentinel at the very top of the ladder so no capture surface
	// (palette, popups, find bar, approval composer, queue strip) can type
	// or swallow it — it always becomes the transient note.
	if msg.String() == "alt+unmapped-chord" {
		return m, m.transientNoteCmd("unmapped key chord ignored")
	}
	// The open-link window is modal: ⏎ opens, c copies, anything else cancels.
	if m.link != nil {
		return m.handleLinkKey(msg)
	}
	// ESC with a selection on screen only clears it — never on to the
	// overlays or the cancel gate below. One scrolled out of view is
	// dropped silently and ESC carries on.
	if selected && msg.String() == "esc" {
		return m, nil
	}
	// shift+delete is the composer's clear chord. Every other capture
	// surface (approval composer + friction editor, clarify, popups, panel
	// editors) would splice its sentinel text in, so it is a no-op there.
	if msg.String() == "shift+delete" && (m.curApproval() != nil || m.clarify != nil ||
		m.ac.open || m.pal.open || m.panel != panelNone) {
		return m, nil
	}
	// The palette works from every rung of the modality ladder — except over
	// a live approval or clarify card, which captures the keyboard until
	// answered (a chord answering underneath would be a surprise decision).
	if m.pal.open {
		return m.handlePaletteKey(msg)
	}
	if msg.String() == "ctrl+k" && m.curApproval() == nil && m.clarify == nil {
		return m, m.togglePalette()
	}

	// ESC folds inspect chrome (drawer / cockpit / find / @ / queue)
	// before the approval form — AGENTS.md stack. Decision keys (A/D/T/⏎)
	// still answer even if a leftover sheet is open.
	if msg.String() == "esc" {
		if m.panel != panelNone {
			return m.handlePanelKey(msg)
		}
		if m.popover {
			return m.handlePopoverKey(msg)
		}
		if m.find.open {
			return m.handleFindKey(msg)
		}
		if m.ac.open {
			return m.handleACKey(msg)
		}
		if m.qfocus {
			return m.queueStripKey(msg)
		}
	}

	// Approval mode captures the keyboard until answered; only the transcript
	// scroll keys pass through to the viewport.
	if m.curApproval() != nil {
		return m.handleApprovalKey(msg)
	}
	if m.clarify != nil {
		return m.handleClarifyKey(msg)
	}

	// A full-area panel (sessions / models) captures the keyboard while open.
	if m.panel != panelNone {
		return m.handlePanelKey(msg)
	}

	// The cockpit popover pages its card; the run keeps streaming underneath.
	if m.popover {
		return m.handlePopoverKey(msg)
	}

	// The find bar captures keys while open — typed runes filter matches,
	// they never reach the composer.
	if m.find.open {
		return m.handleFindKey(msg)
	}

	// The @-reference popup captures navigation keys while open.
	if m.ac.open {
		return m.handleACKey(msg)
	}

	// The queue strip holds focus before the skill suggestion chip: a
	// chord underneath must not answer a passive card while the operator
	// is managing the queue.
	if m.qfocus {
		return m.queueStripKey(msg)
	}

	// A pending skill suggestion answers on alt-chords — or bare s/x on an
	// empty draft, mirroring the approval card's plain-key fallback.
	if mm, cmd, handled := m.handleSuggestKeys(msg); handled {
		return mm, cmd
	}

	// No bare character keys are ever bound in the composer context — every
	// printable rune must reach the textarea, so prompts can start with any
	// character ("?why", "[TODO]", "reboot…"). Help, jumps, and the
	// disconnected retry live on non-character keys (F1, alt+arrows, ⏎).

	// Queue-strip focus captures everything (except quit) until esc/⏎/ctrl+q
	// returns it to the composer.

	if cmd := m.handleHomeResumeKey(msg.String()); cmd != nil {
		return m, cmd
	}
	if handled := m.handleInspectKey(msg); handled {
		return m, nil
	}

	// The newline family routes through one helper before the binding
	// switch so no consumer can drift from the chord set.
	if s := msg.String(); s != "enter" && newlineChord(s) {
		return m, tea.Batch(m.insertNewline(), m.syncAC())
	}

	switch msg.String() {
	case "ctrl+c":
		return m, m.armConfirm(confirmQuit, "bodek")
	case "esc":
		// Overlays and inspect chrome close first. Only a bare composer
		// ESC while busy arms the cancel gate.
		if ok, cmd := m.dismissChrome(); ok {
			return m, cmd
		}
		if m.busy {
			return m, m.armConfirm(confirmCancel, "the running turn")
		}
		return m, nil
	case "f1":
		m.showHelp()
		return m, nil
	case "ctrl+u", "shift+delete":
		// Whole-draft clear — readline's ^U, plus the enhanced-key alias
		// (see keyMsgFromCode). Reached only when no capture surface
		// (approval, clarify, panels) holds the keyboard, so the gates
		// come for free from handleKey's ordering.
		return m, m.clearComposer()
	case "ctrl+r":
		return m, m.openSessions()
	case "ctrl+o":
		return m, m.openModels()
	case "enter":
		return m, m.submit()
	case "ctrl+q":
		// Queue-strip focus: a chord, so typing a q is never hijacked.
		// Only latches when there is something queued to manage.
		if m.queueHeld() {
			m.qfocus = true
			m.qsel = 0
			m.relayout()
			m.refresh()
		}
		return m, nil
	case "ctrl+s":
		// Stop one running sub-agent — a chord, so queue typing is never
		// hijacked — behind the same two-step gate as every destructive
		// action. /stop <SA#> targets a specific card.
		if m.busy {
			if id, label, ok := m.firstLiveAgent(); ok {
				return m, m.armStopAgent(id, label)
			}
			return m, m.transientNoteCmd("no running sub-agents")
		}
		return m, nil
	case "ctrl+t":
		return m, m.cycleThinkingLevel()
	case "ctrl+l":
		// The whole transcript is conversation-scope destructive: arm the
		// same two-step gate the panel row deletes use, idle-only like ^L.
		if !m.busy {
			return m, m.armConfirm(confirmClear, "the conversation")
		}
		return m, nil
	case "ctrl+e":
		// Global details toggle: reasoning previews and every step's full
		// output/logs (including in-flight ones) paint only while this is on;
		// the per-block and per-step toggles still layer on top.
		m.expandAll = !m.expandAll
		state := "off"
		if m.expandAll {
			state = "on"
		}
		cmd := m.transientNoteCmd("details " + state)
		m.invalidateAllMsgBlocks()
		for i := range m.msgs {
			for j := range m.msgs[i].steps {
				clearStepBlockCache(&m.msgs[i].steps[j])
			}
		}
		m.refresh()
		return m, cmd
	case "alt+e":
		// Keyboard entry into transcript inspect mode (step/reasoning/draft).
		if m.validInspect() {
			m.clearInspect()
			return m, nil
		}
		m.moveInspect(true)
		if !m.validInspect() {
			return m, m.transientNoteCmd("no tool steps or reasoning to inspect")
		}
		return m, nil
	case "ctrl+p":
		// Prompt-history recall lives on this dedicated readline-style
		// binding so bare ↑/↓ are free to scroll the transcript — the far
		// more frequent intent while the input holds focus. Allowed on line 0
		// even with an in-progress single-line draft so histDraft can stash
		// and restore it on ^N.
		if m.ta.Line() == 0 && (m.histNav || m.ta.LineCount() <= 1) {
			m.historyPrev()
			return m, nil
		}
	case "ctrl+n":
		if m.ta.Line() == m.ta.LineCount()-1 && m.histNav {
			m.historyNext()
			return m, nil
		}
	case "up", "down":
		// At the input's edge lines, scroll the transcript; inside a
		// multi-line input the textarea moves the cursor instead.
		if msg.String() == "up" && m.ta.Line() == 0 {
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			m.syncPinnedLayout()
			return m, cmd
		}
		if msg.String() == "down" && m.ta.Line() == m.ta.LineCount()-1 {
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			m.syncPinnedLayout()
			return m, cmd
		}
	case "ctrl+y":
		// Copy the latest reply — a chord, so typing a y is never hijacked.
		return m, m.copyLastReply()
	case "alt+y":
		// Copy the focused surface — the one alt+↑/↓ last jumped to (falls
		// back to the latest reply). After alt+m this yanks the span.
		return m, m.copyFocusedTurn()
	case "alt+i":
		return m, m.copyFocusedInvocation()
	case "alt+m":
		return m, m.markCopySpan()
	case "alt+r":
		// While disconnected, alt+r retries without wiping the user's draft.
		if m.disconn && m.opts.Reconnect != nil {
			m.status = "reconnecting…"
			note := m.transientNoteCmd("retrying connection…")
			m.refresh()
			return m, tea.Batch(m.scheduleReconnect(0), note)
		}
		// Re-send the last prompt — a chord, so typing an r is never hijacked.
		return m, m.retryLast()
	case "ctrl+g":
		// Jump to the latest output. A ctrl binding, so typing a capital G
		// (even as the first character of a prompt) is never hijacked.
		m.vp.GotoBottom()
		m.syncPinnedLayout()
		return m, nil
	case "alt+up":
		// Turn-to-turn navigation on arrow chords — never characters, so
		// prompts like "[TODO] fix" or array literals always type.
		return m, m.jumpTurn(false)
	case "alt+down":
		return m, m.jumpTurn(true)
	case "alt+f":
		// Transcript search — a chord, so a bare f always types.
		m.openFind()
		return m, nil
	case "ctrl+f":
		// Fold/unfold the most recent turn card — long sessions scan top-down
		// when the noisy turns collapse to a receipt + telemetry foot. A chord:
		// bare letters belong to the composer.
		m.toggleCollapseLast()
		return m, nil
	case "end":
		// End doubles as jump-to-latest — only with an empty input, so its
		// cursor-movement meaning inside a draft keeps working.
		if m.ta.Value() == "" {
			m.vp.GotoBottom()
			m.syncPinnedLayout()
			return m, nil
		}
	case "pgup", "pgdown", "ctrl+d":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.syncPinnedLayout()
		return m, cmd
	}

	// Normal typing — update the input, then re-evaluate @-completion.
	prevVal := m.ta.Value()
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	if m.ta.Value() != prevVal {
		// Editing a recalled prompt detaches history navigation so ^N never
		// silently overwrites the user's edits.
		m.histNav = false
		m.histDraft = ""
	}
	m.syncComposer()
	return m, tea.Batch(cmd, m.syncAC(), m.schedulePersist())
}

// ── actions ──────────────────────────────────────────────────────────────

// clearConversation wipes the transcript and the session-scoped telemetry, so
// /stats, the header gauge, and the footer start fresh after a clear instead
// of reporting turns, tools, tokens, and age from before it (mirrors the
// reset done when resuming a session).
func (m *Model) clearConversation() tea.Cmd {
	m.inspect = nil
	m.focusIdx = -1 // stale anchor would copy/move against the regrown transcript
	// Pending approvals and clarify die with the conversation — leaving them
	// armed captures the keyboard over a request with no turn behind it
	// (the same contract done/error/disconnect document).
	m.approvals = nil
	m.apprDeadlines = nil
	m.apprBells = nil
	m.resetApprovalInput()
	m.clearClarify()
	captureHome(m)
	m.msgs = nil
	m.curIdx = -1
	m.resetMsgBlocks()
	m.convPrefixSlice = nil
	m.convPrefixRefs = nil
	m.convPrefixTurn = nil
	m.convPrefixReplies = nil
	m.convPrefixMsgs = nil
	m.vpPrefixGen = -1
	m.find = findState{} // nothing left to search
	m.copyMark = copySpan{}
	m.stepLineIndex = nil
	m.replyLineIndex = nil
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
	m.refresh()
	// Fresh dashboard snapshot per clear: drop the stale rows, re-arm the
	// once-guard, and bump the generation so an in-flight older fetch can
	// never stamp this clear's home.
	m.homeSess = nil
	m.homeSessDone = false
	m.homeSessGen++
	return m.fetchHomeSessions()
}

// startFreshSession tears down the current conversation AND its server-side
// session: /clear only wipes the local view, while the session (history,
// context) keeps accumulating on the server. Dropping sessionID/authToken
// before the forced redial leaves adoptSession nothing to re-adopt, so the
// fresh connection stays sessionless — and odek mints a brand-new session
// (new ID, empty history and memory buffer) on the connection's first prompt.
// The old session stays on disk, resumable via /sessions.
func (m *Model) startFreshSession() tea.Cmd {
	homeFetch := m.clearConversation()
	m.sessionID = ""
	m.sessionLive = false // /new: no session until the next prompt creates one
	m.awaitSessionConfirm = false
	m.authToken = ""
	m.pendModel = m.model // the new session re-asserts the active model
	m.resetPlanState()
	m.resetJobsState()
	clearHome(m)
	m.freshStart = true
	m.suppressRemember = true // the fresh connection's first session frame carries only a placeholder
	m.pendingResume = ""
	m.resumeInFlight = false // a startup resume still in flight now targets the abandoned session
	m.resumeGen++
	if m.ws != nil && m.opts.CWD != "" {
		m.ws.ClearSession(m.opts.CWD)
	}
	m.ta.Reset()
	m.queue = nil
	m.attachments = nil
	m.attachPaths = nil
	m.syncComposer()
	m.refresh() // drop the session-home snapshot clearConversation just painted
	cl := m.cl
	return tea.Batch(homeFetch, func() tea.Msg {
		if cl != nil {
			_ = cl.Close() // the drop runs the standard disconnect→reconnect flow
		}
		return nil
	})
}

// curApproval returns the head of the approval queue, or nil when empty.
func (m *Model) curApproval() *client.Event {
	if len(m.approvals) == 0 {
		return nil
	}
	return &m.approvals[0]
}

// ── helpers ────────────────────────────────────────────────────────────────

// resolveMaxContext sets m.maxContext from an exact /api/models id match.
// A live maxContextTokens from usage/done (maxContextWire) wins — it
// reflects runtime overrides such as llm.context_window. No match and no
// wire value leaves 0, which hides the gauge rather than guessing.
func (m *Model) resolveMaxContext() {
	m.maxContext = 0
	for _, md := range m.models {
		if md.ID == m.model {
			m.maxContext = md.MaxContext
			break
		}
	}
	if m.maxContextWire > 0 {
		m.maxContext = m.maxContextWire
	}
}

// fetchModels loads the advertised model catalog at startup so the
// context-window gauge knows the active model's budget without the picker
// ever being opened. The same list is the picker source (^O).
func (m *Model) fetchModels() tea.Cmd {
	cl := m.cl
	return func() tea.Msg {
		items, err := cl.Models()
		return modelsMsg{items: items, err: err}
	}
}

// prices returns the effective per-million token prices for the active
// model: the server's effective_prices when it matches, otherwise the
// client-side resolution twin. Zero prices mean "cost unavailable".
func (m *Model) prices() (inPerMillion, outPerMillion float64) {
	return client.LimitsResponse{
		Model:           m.serverModel,
		Limits:          m.limits,
		EffectivePrices: m.effectivePrx,
	}.PricesFor(m.model)
}

// fetchLimits loads the server's budget limits and token prices at startup so
// turn footers and /stats can render cost. Prices resolve per active model at
// render time, so model switches need no refetch.
func (m *Model) fetchLimits() tea.Cmd {
	cl := m.cl
	return func() tea.Msg {
		resp, err := cl.Limits()
		return limitsMsg{resp: resp, err: err}
	}
}

// render runs content through glamour; falls back to raw text on error.
func (m *Model) render(content string) string {
	if m.glam == nil || strings.TrimSpace(content) == "" {
		return sanitize(content)
	}
	out, err := m.glam.Render(content)
	if err != nil {
		return sanitize(content)
	}
	return strings.TrimRight(sanitizeGlamourOutput(out), "\n")
}

// maxSGRParamLen caps the byte length of an SGR parameter list preserved from
// glamour output (a truecolor fg+bg+attrs sequence is ~40 bytes).
const maxSGRParamLen = 64

// sanitizeGlamourOutput scrubs terminal-hostile sequences that glamour's HTML
// entity unescaping can re-introduce from printable numeric entities (such as
// &#27;, &#x1b;, &#7;, &#13;, &#x9d;, &#x202e;). Only allowlisted SGR styling
// sequences produced by glamour survive; every other escape sequence (including
// SGR conceal/blink/reverse and empty resets) and every control/invisible rune
// (other than \n and \t) is dropped.
func sanitizeGlamourOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if end, keep := consumeEscSeq(s, i); end > i {
				if keep {
					b.WriteString(s[i:end])
				}
				i = end
				continue
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if !needsSanitize(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func consumeEscSeq(s string, i int) (end int, keep bool) {
	n := len(s)
	if i+1 >= n {
		return n, false
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params(0x30-0x3f) intermediates(0x20-0x2f) final(0x40-0x7e)
		j := i + 2
		for j < n && s[j] >= 0x30 && s[j] <= 0x3f {
			j++
		}
		paramEnd := j
		hasInter := false
		for j < n && s[j] >= 0x20 && s[j] <= 0x2f {
			hasInter = true
			j++
		}
		if j < n && s[j] >= 0x40 && s[j] <= 0x7e {
			return j + 1, !hasInter && s[j] == 'm' && isSafeSGR(s[i+2:paramEnd])
		}
		return j, false
	case ']': // OSC: terminated by BEL, ESC \, or C1 ST (U+009C)
		return consumeStringSeq(s, i+2, true), false
	case 'P', 'X', '^', '_': // DCS, SOS, PM, APC: terminated by ST
		return consumeStringSeq(s, i+2, false), false
	default:
		// 2-byte or nF escape sequence: ESC intermediates(0x20-0x2f)* final(0x30-0x7e)
		j := i + 1
		for j < n && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < n && s[j] >= 0x30 && s[j] <= 0x7e {
			return j + 1, false
		}
		return i + 1, false
	}
}

func isSafeSGR(params string) bool {
	if len(params) == 0 || len(params) > maxSGRParamLen {
		return false
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "" {
			return false
		}
		code, err := strconv.Atoi(parts[i])
		if err != nil || code < 0 {
			return false
		}
		switch {
		case code == 0, code == 1, code == 2, code == 3, code == 4, code == 9,
			code == 22, code == 23, code == 24, code == 29,
			(code >= 30 && code <= 37), code == 39,
			(code >= 40 && code <= 47), code == 49,
			(code >= 90 && code <= 97), (code >= 100 && code <= 107):
		case code == 38 || code == 48:
			if i+1 >= len(parts) {
				return false
			}
			mode, err := strconv.Atoi(parts[i+1])
			if err != nil {
				return false
			}
			switch mode {
			case 5:
				if i+2 >= len(parts) {
					return false
				}
				v, err := strconv.Atoi(parts[i+2])
				if err != nil || v < 0 || v > 255 {
					return false
				}
				i += 2
			case 2:
				if i+4 >= len(parts) {
					return false
				}
				for k := 2; k <= 4; k++ {
					v, err := strconv.Atoi(parts[i+k])
					if err != nil || v < 0 || v > 255 {
						return false
					}
				}
				i += 4
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

func consumeStringSeq(s string, j int, allowBEL bool) int {
	n := len(s)
	for j < n {
		if allowBEL && s[j] == 0x07 {
			return j + 1
		}
		if s[j] == 0x1b {
			if j+1 < n && s[j+1] == '\\' {
				return j + 2
			}
			// ECMA-48 abort: an unterminated string sequence stops before the
			// next ESC so glamour's closing SGR reset and subsequent spans are
			// never swallowed.
			return j
		}
		if s[j] == 0xc2 && j+1 < n && s[j+1] == 0x9c {
			return j + 2
		}
		if s[j] == 0x9c {
			return j + 1
		}
		j++
	}
	return n
}

func (m *Model) resize(w, h int) tea.Cmd {
	m.width, m.height = w, h

	if !m.ready {
		m.vp = newTranscriptVP(w, 3)
		m.ready = true
	}
	m.ta.SetWidth(w - 4)
	m.syncComposer() // the new width re-wraps content — refit the box
	m.invalidateAllMsgBlocks()
	for i := range m.msgs {
		for j := range m.msgs[i].steps {
			clearStepBlockCache(&m.msgs[i].steps[j])
		}
	}
	m.relayout()

	// Cap Glamour's prose measure on ultrawide monitors (~108 cols) for
	// comfortable reading rhythm while keeping narrow terminals full-width.
	wrap := min(w-6, 108)
	if wrap < 20 {
		wrap = 20
	}
	// The transcript's glamour renders depend only on the wrap width —
	// rebuilding the renderer and re-rendering every message on height-only
	// or no-op resizes (window-drag bursts) is wasted full-transcript work.
	// glamWrap == -1 forces a rebuild (theme switch swaps the palette).
	if wrap == m.glamWrap {
		// Same width: no renderer rebuild, but a finalized message whose
		// render was never produced (finalized after the last resize)
		// still needs its glamour pass once.
		for i := range m.msgs {
			if m.msgs[i].role != roleAsst || m.msgs[i].raw || m.msgs[i].streaming || m.msgs[i].rendered != "" || msgHasTimelineReplies(m.msgs[i]) {
				continue
			}
			m.msgs[i].rendered = m.render(m.msgs[i].content)
		}
		m.refresh()
		return nil
	}
	m.glamWrap = wrap
	if r, err := glamour.NewTermRenderer(
		glamour.WithStyles(answerGlamourStyle()),
		glamour.WithColorProfile(lipgloss.ColorProfile()),
		glamour.WithWordWrap(wrap),
	); err == nil {
		m.glam = r
		// Re-render finalized assistant messages at the new width. Pre-styled
		// cards (raw) are point-in-time snapshots and must never go through
		// glamour, which would mangle their embedded ANSI.
		for i := range m.msgs {
			if m.msgs[i].role != roleAsst || m.msgs[i].raw {
				continue
			}
			if m.msgs[i].streaming {
				for j := range m.msgs[i].items {
					if m.msgs[i].items[j].reply && strings.TrimSpace(m.msgs[i].items[j].text) != "" {
						m.msgs[i].items[j].rendered = m.render(m.msgs[i].items[j].text)
						m.msgs[i].items[j].renderedLen = len(m.msgs[i].items[j].text)
					}
				}
				continue
			}
			hasItems := false
			for j := range m.msgs[i].items {
				if m.msgs[i].items[j].reply {
					hasItems = true
					m.msgs[i].items[j].rendered = m.render(m.msgs[i].items[j].text)
					m.msgs[i].items[j].renderedLen = len(m.msgs[i].items[j].text)
				}
			}
			if !hasItems {
				m.msgs[i].rendered = m.render(m.msgs[i].content)
			} else {
				m.msgs[i].rendered = ""
			}
		}
	}
	m.refresh()
	return nil
}

// relayout recomputes the viewport height from the current chrome, accounting
// for the approval panel or the @-reference popup when either is open.
func (m *Model) relayout() {
	if !m.ready {
		return
	}
	wasBottom := m.vp.AtBottom()
	inputH := m.inputAreaHeight()
	sheet := m.drawerLayoutBudgetWith(inputH)
	vpH := m.height - headerHeight - footerHeight - inputH - sheet
	// Degradation ladder, step 1: when the layout doesn't fit, give the
	// transcript rows back by shrinking the composer first — a one-visible-
	// row terminal beats a View that never fits.
	if vpH < 1 && m.ta.Height() > 1 {
		over := 1 - vpH
		m.ta.SetHeight(max(1, m.ta.Height()-over))
		inputH = m.inputAreaHeight()
		sheet = m.drawerLayoutBudgetWith(inputH)
		vpH = m.height - headerHeight - footerHeight - inputH - sheet
	}
	// Ladder, restore: with room again the composer returns to its
	// content-fitted height (syncComposer's bounds — not the old fixed 3).
	if vpH >= 4 && m.ta.Height() < m.desiredComposerHeight() {
		m.ta.SetHeight(m.desiredComposerHeight())
		inputH = m.inputAreaHeight()
		sheet = m.drawerLayoutBudgetWith(inputH)
		vpH = m.height - headerHeight - footerHeight - inputH - sheet
	}
	// Floor of 1, not 3: below the old floor the View was guaranteed taller
	// than the terminal (permanent scroll-jitter in alt-screen).
	if vpH < 1 {
		vpH = 1
	}
	m.vp.Width = m.width
	m.vp.Height = vpH
	if wasBottom {
		m.vp.GotoBottom()
	} else {
		m.vp.clampOffset()
	}
	// Re-check once in case AtBottom() flipped (e.g. pinnedNotice appeared/vanished).
	if newInputH := m.inputAreaHeight(); newInputH != inputH {
		newSheet := m.drawerLayoutBudgetWith(newInputH)
		m.vp.Height = max(1, m.height-headerHeight-footerHeight-newInputH-newSheet)
		if wasBottom {
			m.vp.GotoBottom()
		} else {
			m.vp.clampOffset()
		}
	}
	m.lastPinnedNotice = m.pinnedNotice() != ""
}

// syncPinnedLayout keeps vp.Height in lockstep with pinnedNotice() whenever
// notices are added/pruned or viewport scrolling flips AtBottom().
func (m *Model) syncPinnedLayout() {
	if !m.ready {
		return
	}
	if (m.pinnedNotice() != "") != m.lastPinnedNotice {
		m.relayout()
	}
}

// inputAreaHeight is the number of rows below the transcript viewport — the
// input area plus the busy status line when it shows — so the viewport
// shrinks by exactly the right amount and the footer never moves.
func (m *Model) inputAreaHeight() int {
	if m.inspectChrome() {
		h := 1 // one-row return hint in place of the composer box
		if m.statusLineVisible() {
			h += 2
		}
		return h
	}
	h := m.ta.Height() + 2 // composer box: text rows + top/bottom border
	if m.curApproval() != nil && !m.pal.open {
		h += lineCount(m.approvalPanel()) // boxed card sits above the composer
	}
	if m.clarify != nil && !m.pal.open {
		h += lineCount(m.clarifyPanel())
	}
	if m.statusLineVisible() {
		h += 2 // busy status line + blank separator row above the input box
	}
	if m.pal.open {
		h += m.palHeight()
	}
	if m.ac.open && !m.pal.open && !m.find.open {
		h += m.acHeight()
	}
	if m.find.open && !m.pal.open {
		h++ // the one-row search strip above the input box
	}
	if m.pinnedNotice() != "" {
		h++ // fixed notice toast when scrolled up
	}
	h += m.shelfHeight()
	h += m.queueStripHeight()
	return h
}

// elapsed formats the current run's wall-clock time in whole seconds (the live
// badge re-renders with every spinner tick, so tenths would flicker). The
// finalized per-turn stat line keeps tenths via formatDuration.
func (m *Model) elapsed() string {
	if m.runStart.IsZero() {
		return ""
	}
	d := time.Since(m.runStart)
	var s string
	if d < time.Minute {
		s = fmt.Sprintf("running %ds", int(d.Seconds()))
	} else {
		s = fmt.Sprintf("running %dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	// (R5) the last-event age rides the same segment: whole seconds since
	// the last event batch, only while busy and past the staleness threshold.
	// Rides the slow tail-clock lane with the elapsed counter (no extra row).
	if a := m.staleAge(); a != "" {
		s += " " + a
	}
	return s
}

// staleEventThreshold is how long a busy turn may stay silent before the
// head admits it: below this the stream reads as merely between tokens.
const staleEventThreshold = 5 * time.Second

// staleAge renders the '· Ns' last-event age for the streaming head: the
// whole seconds since the last eventBatchMsg landed, only when the turn is
// busy and the gap exceeds staleEventThreshold. Empty otherwise.
func (m *Model) staleAge() string {
	if !m.busy || m.lastEvent.IsZero() {
		return ""
	}
	d := time.Since(m.lastEvent)
	if d < staleEventThreshold {
		return ""
	}
	return fmt.Sprintf("· %ds", int(d.Seconds()))
}

// sanitize strips terminal-hostile content from untrusted text before it is
// rendered. Agent output — streamed tokens, tool results, file contents,
// resumed transcripts — is attacker-influenced; raw control bytes (C0, C1,
// notably ESC 0x1b and the 8-bit CSI/OSC forms) could drive ANSI/OSC escapes
// that move the cursor, clear the screen, or exfiltrate via OSC 52. Invisible
// and direction-forcing characters (bidi overrides, zero-width, soft hyphen,
// Unicode line separators) are dropped so displayed text can never disagree
// with itself. Newlines are kept; tabs expand to four spaces so width math
// never meets an ambiguous tab stop. Readable text survives untouched.
// Tabs are kept — copied prose (Makefiles, gofmt output) must paste intact;
// display paths expand them where cell math happens (truncate, clampLines).
func sanitize(s string) string {
	// Invalid UTF-8 takes the slow path too: a lone 0x9b/0x9d byte is an
	// 8-bit CSI/OSC to some emulators; ranging rewrites it as U+FFFD.
	if !strings.ContainsFunc(s, needsSanitize) && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !needsSanitize(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// needsSanitize is the fast-path predicate: whether the rune is anything
// sanitize would rewrite.
func needsSanitize(r rune) bool {
	return isControl(r) || isInvisible(r)
}

// isControl reports whether r is a control character we strip from untrusted
// text: C0 controls, C1 controls (whose 8-bit CSI/OSC forms some emulators
// execute), and DEL — except newline and tab, which sanitize handles.
func isControl(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || (r >= 0x7f && r < 0xa0)
}

// isInvisible reports whether r is a zero-width, direction-forcing, or
// line-separating character that must never reach the display: it is either
// unseen payload or it can visually reverse text (a bidi override can dress
// a hostile approval command up as something harmless).
func isInvisible(r rune) bool {
	switch {
	case r == 0xad: // soft hyphen
		return true
	case r == 0x200b, r == 0x200e, r == 0x200f: // ZWSP, LRM, RLM
		return true
	case r >= 0x2028 && r <= 0x202e: // line/paragraph separators, bidi overrides
		return true
	case r == 0x2060: // word joiner
		return true
	case r >= 0x2066 && r <= 0x2069: // bidi isolates
		return true
	case r == 0xfeff: // BOM / zero-width no-break space
		return true
	case r == 0x061c, r == 0x180e: // Arabic letter mark, Mongolian vowel separator
		return true
	case r >= 0x2061 && r <= 0x2064: // invisible math operators
		return true
	case r >= 0xfff9 && r <= 0xfffb: // interlinear annotation controls
		return true
	case r >= 0xe0000 && r <= 0xe007f: // tag characters (hidden payload)
		return true
	}
	return false
}

// formatDuration renders a short, friendly elapsed time.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// formatStepDur renders a tool call's response time compactly: milliseconds
// under a second, tenths of a second under a minute, then minutes+seconds.
func formatStepDur(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
}

// truncate cuts s to at most n display columns, marking the cut with an
// ellipsis. Budgets across the TUI are column counts derived from
// lipgloss.Width, so the cut is width-aware: CJK, emoji, and ZWJ sequences
// count their real cell width and graphemes are never split mid-cluster.
// Styled input is not expected — call sites truncate before styling.
func truncate(s string, n int) string {
	if n < 1 {
		return "" // no room even for the ellipsis (very narrow terminal)
	}
	if strings.Contains(s, "\t") {
		s = strings.ReplaceAll(s, "\t", "    ") // tabs are columns 1–8; width math needs a fixed pitch
	}
	if lipgloss.Width(s) <= n {
		return s
	}
	return ansi.Truncate(s, n, "…")
}

// toggleStep flips the expanded state of a step and invalidates the transcript
// prefix cache so the re-render picks it up.
func (m *Model) toggleStep(msgIdx, stepIdx int) {
	if msgIdx < 0 || msgIdx >= len(m.msgs) {
		return
	}
	steps := m.msgs[msgIdx].steps
	if stepIdx < 0 || stepIdx >= len(steps) {
		return
	}
	steps[stepIdx].expanded = !steps[stepIdx].expanded
	clearStepBlockCache(&steps[stepIdx])
	m.invalidateMsgBlock(msgIdx)
}

func (m *Model) selectAgentChip(msgIdx, stepIdx, agentIdx int) {
	if msgIdx < 0 || msgIdx >= len(m.msgs) {
		return
	}
	steps := m.msgs[msgIdx].steps
	if stepIdx < 0 || stepIdx >= len(steps) {
		return
	}
	s := &steps[stepIdx]
	if s.focusedIdx() == agentIdx {
		s.clearAgentFocus()
	} else {
		s.setAgentFocus(agentIdx)
	}
	clearStepBlockCache(s)
	m.invalidateMsgBlock(msgIdx)
}

// cycleAgentFocus walks the latest sub-agent chip strip: none → first →
// next → none. Returns false when the turn has no swarm to focus.
func (m *Model) cycleAgentFocus() bool {
	for i := len(m.msgs) - 1; i >= 0; i-- {
		if m.msgs[i].role != roleAsst {
			continue
		}
		for j := len(m.msgs[i].steps) - 1; j >= 0; j-- {
			s := &m.msgs[i].steps[j]
			chips := s.agentChips()
			if len(chips) == 0 {
				continue
			}
			cur := s.focusedIdx()
			next := chips[0].idx
			if cur >= 0 {
				next = -1
				for k, c := range chips {
					if c.idx == cur && k+1 < len(chips) {
						next = chips[k+1].idx
						break
					}
				}
			}
			s.setAgentFocus(next)
			clearStepBlockCache(s)
			m.invalidateMsgBlock(i)
			return true
		}
		return false
	}
	return false
}

// toggleCollapseLast folds/unfolds the focused assistant turn (or the most
// recent assistant turn when no focus is parked).
func (m *Model) toggleCollapseLast() {
	if m.focusIdx >= 0 && m.focusIdx < len(m.msgs) {
		msg := m.msgs[m.focusIdx]
		if msg.role == roleAsst && !msg.raw && !msg.streaming &&
			(len(msg.steps) > 0 || strings.TrimSpace(msg.content) != "" || strings.TrimSpace(msg.thinking) != "") {
			m.msgs[m.focusIdx].collapsed = !m.msgs[m.focusIdx].collapsed
			m.invalidateMsgBlock(m.focusIdx)
			m.refresh()
			return
		}
	}
	for i := len(m.msgs) - 1; i >= 0; i-- {
		msg := m.msgs[i]
		if msg.role != roleAsst || msg.raw || msg.streaming {
			continue
		}
		if len(msg.steps) == 0 && strings.TrimSpace(msg.content) == "" && strings.TrimSpace(msg.thinking) == "" {
			continue // nothing to fold
		}
		m.msgs[i].collapsed = !m.msgs[i].collapsed
		m.invalidateMsgBlock(i)
		m.refresh()
		return
	}
}

// toggleCollapseAt folds/unfolds the turn card at a transcript message index
// (mouse click on a turn head).
func (m *Model) toggleCollapseAt(msgIdx int) {
	if msgIdx < 0 || msgIdx >= len(m.msgs) || m.msgs[msgIdx].raw || m.msgs[msgIdx].streaming {
		return
	}
	m.msgs[msgIdx].collapsed = !m.msgs[msgIdx].collapsed
	m.invalidateMsgBlock(msgIdx)
}

// toggleThinkingLast opens/closes the most recent reasoning accordion block
// (tab): manual opens persist across the renderer's auto-collapse. Reports
// whether a block was found, so tab can fall through to the last step.
func (m *Model) toggleThinkingLast() bool {
	for i := len(m.msgs) - 1; i >= 0; i-- {
		if m.msgs[i].role != roleAsst {
			continue
		}
		for j := len(m.msgs[i].items) - 1; j >= 0; j-- {
			if m.msgs[i].items[j].thinking && strings.TrimSpace(m.msgs[i].items[j].text) != "" {
				m.msgs[i].items[j].open = !m.msgs[i].items[j].open
				m.invalidateMsgBlock(i)
				return true
			}
		}
		return false
	}
	return false
}

// jumpTurn scrolls to the previous ([) or next (]) assistant turn head, so
// long sessions read turn-by-turn instead of line-by-line. Every jump and
// every boundary reports its landing — the copy target (alt+y) must be
// verifiable on screen.
func (m *Model) jumpTurn(next bool) tea.Cmd {
	if len(m.turnLineIndex) == 0 {
		return nil
	}
	cur := m.vp.YOffset
	var target = -1
	if next {
		// +1: a previous jump parks the view one line above a head — that
		// head must not count as "next" again, or the jump is a no-op.
		for _, r := range m.turnLineIndex {
			if r.line > cur+1 {
				target = r.line
				break
			}
		}
		if target < 0 {
			last := m.turnLineIndex[len(m.turnLineIndex)-1]
			m.focusTurnAt(last.line)
			return m.transientNoteCmd("already at the last turn")
		}
	} else {
		for i := len(m.turnLineIndex) - 1; i >= 0; i-- {
			if m.turnLineIndex[i].line < cur {
				target = m.turnLineIndex[i].line
				break
			}
		}
		if target < 0 {
			m.vp.GotoTop()
			m.syncPinnedLayout()
			m.focusTurnAt(m.turnLineIndex[0].line)
			return m.transientNoteCmd(fmt.Sprintf("turn 1/%d", len(m.turnLineIndex)))
		}
	}
	headLine := target
	if target > 0 {
		target-- // land with one line of context above the head
	}
	m.vp.SetYOffset(target)
	m.syncPinnedLayout()
	m.focusTurnAt(headLine)
	m.refresh()
	for i, r := range m.turnLineIndex {
		if r.line == headLine { // key off the landed head line, not prior focus state
			return m.transientNoteCmd(fmt.Sprintf("turn %d/%d — alt+y copies this reply", i+1, len(m.turnLineIndex)))
		}
	}
	// The focus did not land (degenerate layout) — never claim alt+y will
	// copy something it won't.
	return m.transientNoteCmd("top of transcript — alt+y copies the latest reply")
}

// focusTurnAt records the turn head at the given viewport line as the copy
// target (alt+y). A no-op when no head sits on that line.
func (m *Model) focusTurnAt(line int) {
	if idx, ok := m.turnAtLine(line); ok {
		m.focusIdx = idx
	}
}

// scrollToMessage parks the viewport at a message's turn head (one line of
// context above it), bottom when the turn isn't indexed yet (in-flight).
func (m *Model) scrollToMessage(msgIdx int) {
	for _, r := range m.turnLineIndex {
		if r.msgIdx == msgIdx {
			off := r.line
			if off > 0 {
				off--
			}
			m.vp.SetYOffset(off)
			return
		}
	}
	m.vp.GotoBottom()
}

// turnAtLine maps a viewport content line to a turn head (stepIdx -1).
func (m *Model) turnAtLine(line int) (msgIdx int, ok bool) {
	i := sort.Search(len(m.turnLineIndex), func(i int) bool { return m.turnLineIndex[i].line >= line })
	if i < len(m.turnLineIndex) && m.turnLineIndex[i].line == line {
		return m.turnLineIndex[i].msgIdx, true
	}
	return 0, false
}

// replyAtLine maps a viewport content line to an answer card (or a
// collapsed turn's summary). The card's full height is the hit box so a
// click anywhere on the raised reply copies it.
func (m *Model) replyAtLine(line int) (msgIdx int, ok bool) {
	// Find the last reply whose start line <= line.
	i := sort.Search(len(m.replyLineIndex), func(i int) bool { return m.replyLineIndex[i].line > line }) - 1
	if i >= 0 {
		r := m.replyLineIndex[i]
		end := r.end
		if end < r.line {
			end = r.line
		}
		if line >= r.line && line <= end {
			return r.msgIdx, true
		}
	}
	return 0, false
}

// stepAtLine maps a viewport content line to a step for mouse hit-testing,
// matching only the step's own header line (the chevron row) — a click on
// detail lines or prose below a step must not toggle it.
func (m *Model) stepAtLine(line int) (msgIdx, stepIdx int, ok bool) {
	i := sort.Search(len(m.stepLineIndex), func(i int) bool { return m.stepLineIndex[i].line >= line })
	for ; i < len(m.stepLineIndex) && m.stepLineIndex[i].line == line; i++ {
		r := m.stepLineIndex[i]
		if r.x1 <= r.x0 && r.stepIdx >= 0 {
			return r.msgIdx, r.stepIdx, true
		}
	}
	return
}

func (m *Model) chipAt(line, x int) (msgIdx, stepIdx, agentIdx int, ok bool) {
	i := sort.Search(len(m.stepLineIndex), func(i int) bool { return m.stepLineIndex[i].line >= line })
	for ; i < len(m.stepLineIndex) && m.stepLineIndex[i].line == line; i++ {
		r := m.stepLineIndex[i]
		if r.x1 <= r.x0 {
			continue
		}
		if x >= r.x0 && x < r.x1 {
			return r.msgIdx, r.stepIdx, r.agentIdx, true
		}
	}
	return
}
