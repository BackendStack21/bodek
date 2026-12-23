// Package client speaks odek serve's WebSocket protocol.
//
// bodek does not re-implement any agent logic. It connects to a running
// `odek serve` instance and renders the events it streams — tokens, tool
// calls, approvals, skills, memory — so the full odek engine (tools, danger
// gating, sandbox, skills, memory, sessions) is reused as-is. This file is the
// thin transport + event-decoding layer between that engine and the TUI.
package client

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	ws "golang.org/x/net/websocket"
)

// Event is a decoded server→client message. It is a union of every event the
// odek serve protocol emits; only the fields relevant to Type are populated.
type Event struct {
	Type string `json:"type"`

	// tool_call / tool_result / subagent_log
	Name string `json:"name"`
	Data string `json:"data"`

	// token / thinking
	Content string `json:"content"`

	// answer_superseded (odek ≥ v2.33): the reply streamed since the last
	// tool call was a draft and the next reply replaces it. Reason is
	// completion_nudge | verify_retry; Cycle counts re-asks of that kind
	// within the run, from 1.
	Reason string `json:"reason,omitempty"`
	Cycle  int    `json:"cycle,omitempty"`

	// done (odek ≥ v2.33): the final answer's verification outcome — pass |
	// fail | uncertain | skipped; absent when verification did not run.
	Verified string `json:"verified,omitempty"`

	// runtime_event: the odek.event/v1 record. Decoded separately because
	// the frame's "event" key is an object, while sub-agent frames carry a
	// string there (SubType).
	Runtime *RuntimeEvent `json:"-"`

	// error
	Message string `json:"message"`

	// session
	SessionID string `json:"session_id"`
	AuthToken string `json:"auth_token"`
	Model     string `json:"model"`
	Sandbox   bool   `json:"sandbox"`

	// session — true when odek itself started the turn (wake-on-complete,
	// ≥ v1.40); absent on operator turns.
	SystemInitiated bool `json:"system_initiated,omitempty"`

	// turn_started (≥ the turn_started protocol): identity and provenance
	// of every turn — initiated is "system" for wake turns, "operator"
	// otherwise. turn_id also annotates thinking/token/tool_call/
	// tool_result/done/error while the turn is live (R3) for mid-turn
	// attribution; the TUI currently keys only off turn_started itself.
	TurnID    string `json:"turn_id,omitempty"`
	Initiated string `json:"initiated,omitempty"`

	// done / usage — token economics (odek ≥ v2.3 wire v3).
	// WindowTokens is the parent conversation window (last parent LLM
	// call's provider-normalized prompt). It drives the ctx gauge.
	// MaxContextTokens is the resolved model limit (0/omitted = unknown).
	// InputTokens is the run-cumulative billing total across ALL calls,
	// including charged sub-agent spend — never a gauge. ContextTokens is
	// the pre-v2.3 cumulative (usage + done); older engines still send it.
	// The Session* pair are cumulative totals across runs that only grow.
	// The cache trio is provider cache activity for the turn (0 = not reported).
	Latency              float64 `json:"latency"`
	WindowTokens         int     `json:"windowTokens"`
	MaxContextTokens     int     `json:"maxContextTokens"`
	InputTokens          int     `json:"inputTokens"`
	ContextTokens        int     `json:"contextTokens"`
	OutputTokens         int     `json:"outputTokens"`
	CacheCreationTokens  int     `json:"cacheCreationTokens"`
	CacheReadTokens      int     `json:"cacheReadTokens"`
	CachedTokens         int     `json:"cachedTokens"`
	SessionContextTokens int     `json:"sessionContextTokens"`
	SessionOutputTokens  int     `json:"sessionOutputTokens"`

	// This-call LLM performance on usage/done (odek generation-speed
	// fields). All omitted when unknown: buffered calls have no TTFT;
	// rates stay off when the provider sent no output tokens or the
	// call was shorter than 50ms. OutputTokens on these frames stays
	// run-cumulative — never divide it by latency to invent a rate.
	CallDurationMs            int64   `json:"callDurationMs"`
	TTFTMs                    int64   `json:"ttftMs"`
	GenerationMs              int64   `json:"generationMs"`
	CallInputTokens           int     `json:"callInputTokens"`
	CallOutputTokens          int     `json:"callOutputTokens"`
	TokensPerSecond           float64 `json:"tokensPerSecond"`
	GenerationTokensPerSecond float64 `json:"generationTokensPerSecond"`
	LLMDurationMs             int64   `json:"llmDurationMs"` // done only: sum of think-step LLM durations

	// approval_request. Friction is the approval-fatigue gate: the server
	// demands the literal word "approve" (no shortcut) and the UI must show
	// FrictionApprovals (same-class approvals inside the window).
	ID                string `json:"id"`
	Risk              string `json:"risk"`
	Command           string `json:"command"`
	Description       string `json:"description"`
	IsOperation       bool   `json:"is_operation"`
	AllowTrust        bool   `json:"allow_trust"`
	Friction          bool   `json:"friction"`
	FrictionApprovals int    `json:"friction_approvals"`

	// approval lifetime advertised per request (absent on current odek
	// frames; zero → the TUI falls back to the server's interactive
	// default instead of guessing).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`

	// clarify_request: the agent's principal-channel question.
	Question string `json:"question,omitempty"`

	// approval_ack (Action echoes the client's reply) / cancelled (Idle is
	// true when nothing was running for the target session) /
	// subagent_cancelled (Accepted:false is a benign race — task already done).
	Action   string `json:"action"`
	Idle     bool   `json:"idle"`
	Accepted bool   `json:"accepted"`

	// server_info / pong snapshot. T is the pong timestamp (unix ms); the
	// client measures round-trip latency from its own send clock instead.
	T             int64  `json:"t"`
	Version       string `json:"version"`
	Stream        bool   `json:"stream"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	WSConnections int64  `json:"ws_connections"`

	// skill_event / memory_event / agent_signal / subagent_log: the event
	// subtype (e.g. "loaded", "merge", "context_trimmed") plus a few shared details.
	// Status carries the child-reported log status on subagent_log frames.
	SubType   string `json:"event"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
	Status    string `json:"status,omitempty"`
	SkillName string `json:"skill_name"`
	Untrusted bool   `json:"untrusted"`
	Count     int    `json:"count"`
	TaskIdx   int    `json:"task_idx"`

	// subagent_state: per-task lifecycle telemetry (odek v1.30+). All
	// omitempty — older servers degrade to zero values and the TUI renders
	// exactly what it did before. Status is shared with the block above
	// (both frames carry "status").
	TaskID          string  `json:"task_id,omitempty"`
	RunKey          string  `json:"run_key,omitempty"`
	Phase           string  `json:"phase,omitempty"` // queued | started | active | finished
	Step            int     `json:"step,omitempty"`
	Iterations      int     `json:"iterations,omitempty"`
	Tool            string  `json:"tool,omitempty"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	TokensUsed      int     `json:"tokens_used,omitempty"`

	// Wire v2 (odek): identity, budgets, and cost on state frames — all
	// omitted when unset, so older engines degrade to the block above only.
	Goal             string          `json:"goal,omitempty"`
	Profile          string          `json:"profile,omitempty"`
	MaxRisk          string          `json:"max_risk,omitempty"`
	BudgetSeconds    int             `json:"budget_seconds,omitempty"`
	BudgetIterations int             `json:"budget_iterations,omitempty"`
	CostUSD          float64         `json:"cost_usd,omitempty"`
	BudgetCostUSD    float64         `json:"budget_cost_usd,omitempty"`
	Artifacts        []StateArtifact `json:"artifacts,omitempty"`
}

// BillingTokens is the run-cumulative input for cost and the turn receipt.
// Wire v3 (odek ≥ v2.3) sends inputTokens; older engines send contextTokens.
func (e Event) BillingTokens() int {
	if e.InputTokens > 0 {
		return e.InputTokens
	}
	return e.ContextTokens
}

// TokPerSecKind names which this-call rate PickTokPerSec chose.
const (
	TokPerSecGeneration = "generation"
	TokPerSecE2E        = "e2e"
)

// PickTokPerSec prefers decode-ish generation rate when the stream measured
// TTFT separately; otherwise end-to-end throughput. 0 / absent means
// unknown — callers must not invent a rate from cumulative outputTokens
// or wall latency.
func (e Event) PickTokPerSec() (rate float64, kind string) {
	if e.GenerationTokensPerSecond > 0 {
		return e.GenerationTokensPerSecond, TokPerSecGeneration
	}
	if e.TokensPerSecond > 0 {
		return e.TokensPerSecond, TokPerSecE2E
	}
	return 0, ""
}

// StateArtifact is the bounded artifact metadata carried on subagent_state
// frames and registry entries (wire v2).
type StateArtifact struct {
	ID    string `json:"id"`
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// ResultArtifact is one artifact.Ref from a framed sub-agent result
// (odek.artifact-ref/v1).
type ResultArtifact struct {
	ID        string `json:"id"`
	URI       string `json:"uri,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Summary   string `json:"summary,omitempty"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

// ResultDenial is one policy denial reported in a framed sub-agent result.
type ResultDenial struct {
	Tool   string `json:"tool"`
	Class  string `json:"class,omitempty"`
	Reason string `json:"reason"`
}

// decodeRuntimeFrame decodes a runtime_event frame, whose object-valued
// "event" key cannot unmarshal into Event.SubType. Any other frame that
// failed the plain decode stays malformed.
func decodeRuntimeFrame(data []byte) (Event, bool) {
	var f struct {
		Type   string        `json:"type"`
		TurnID string        `json:"turn_id"`
		Event  *RuntimeEvent `json:"event"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Type != "runtime_event" || f.Event == nil {
		return Event{}, false
	}
	return Event{Type: f.Type, TurnID: f.TurnID, Runtime: f.Event}, true
}

// EventDisconnected is a synthetic Type emitted on the Events channel when the
// socket closes, so the TUI can react instead of hanging.
const EventDisconnected = "_disconnected"

// eventBuffer is the Events channel depth. A thinking turn on glm-5.3 can
// emit several hundred thinking_delta frames; 256 filled the channel, blocked
// readLoop, and odek's write timeout closed the socket after any prompt.
const eventBuffer = 4096

// deltaCoalesceMax merges this many consecutive thinking_delta frames in
// readLoop so a reasoning firehose does not enqueue one event per fragment.
// Assistant text is delivered immediately; short notes must not wait for a
// future frame. The TUI coalesces their redraws. Type/turn changes flush.
const deltaCoalesceMax = 16

// Resource is a single @-reference completion candidate from /api/resources.
type Resource struct {
	ID     string `json:"id"`     // full reference, e.g. "@src/main.go"
	Type   string `json:"type"`   // "file" | "session" | "skill"
	Label  string `json:"label"`  // display label
	Detail string `json:"detail"` // one-line description
}

// Client is a connected odek serve session.
type Client struct {
	conn       *ws.Conn
	wmu        sync.Mutex // serializes frame writes: heartbeat, prompts, and approvals race otherwise
	baseURL    string
	serveToken string
	http       *http.Client
	Events     chan Event

	stopOnce   sync.Once    // lazy: only jobs-stop pays the longer timeout budget
	stopClient *http.Client // 12s — odek's stop endpoint blocks stopGrace+4s
	slowHTTP   *http.Client // 30s — bulk payload reads (session detail, export)

	// done is closed by Close. Every Events send selects on it: when a
	// reconnect abandons a full Events channel, readLoop must exit instead of
	// parking forever on a send nobody will ever receive.
	done       chan struct{}
	closeOnce  sync.Once
	closeGrace time.Duration // snapshotted at Dial time so readLoop never races test overrides
}

// Dial connects to an odek serve WebSocket. wsURL is the ws:// endpoint,
// origin is an http://localhost-based origin accepted by the server, baseURL is
// the http:// root (used for the REST APIs), and token is the per-instance
// CSRF token resolved by server.Connect (token URL, stderr banner, or legacy
// cookie). It is sent on the WS handshake and on every REST request.
func Dial(wsURL, origin, baseURL, token string) (*Client, error) {
	cfg, err := ws.NewConfig(wsURL, origin)
	if err != nil {
		return nil, fmt.Errorf("ws config: %w", err)
	}
	cfg.Header.Set("X-Odek-Ws-Token", token)

	conn, err := dialWS(cfg)
	if err != nil {
		return nil, fmt.Errorf("ws dial: %w", err)
	}

	c := &Client{
		conn:       conn,
		baseURL:    baseURL,
		serveToken: token,
		http:       &http.Client{Timeout: 3 * time.Second, CheckRedirect: noRedirect},
		// Thinking models stream hundreds of delta frames per turn. The TUI
		// batch-drains this channel, but a deep buffer keeps readLoop from
		// blocking (which trips odek's 30s write watchdog and drops the socket).
		Events: make(chan Event, eventBuffer),
		// Large transcript payloads (SessionDetail of a long session, full
		// exports) legitimately take longer than interactive REST calls; a
		// dedicated 30s client serves them so the 3s interactive budget does
		// not cut their body reads.
		slowHTTP:   &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirect},
		done:       make(chan struct{}),
		closeGrace: closeGrace,
	}
	go c.readLoop()
	return c, nil
}

// wsDialTimeout bounds the TCP dial and the WS handshake: ws.DialConfig has
// no timeout of its own, so a black-holed remote blocked Dial until the OS
// TCP timeout.
var wsDialTimeout = 10 * time.Second

// dialWS dials the server under an explicit deadline and runs the WS
// handshake over the same (deadline-carrying) connection, then clears the
// deadline so the live stream is unbounded.
func dialWS(cfg *ws.Config) (*ws.Conn, error) {
	raw, err := net.DialTimeout("tcp", hostPortAddr(cfg.Location), wsDialTimeout)
	if err != nil {
		return nil, err
	}
	if err := raw.SetDeadline(time.Now().Add(wsDialTimeout)); err != nil {
		_ = raw.Close()
		return nil, err
	}
	// ws.NewClient speaks plain WS over whatever it is handed; a wss:// URL
	// needs the TLS handshake done here (ws.DialConfig would, but has no
	// dial timeout).
	nc := net.Conn(raw)
	if cfg.Location.Scheme == "wss" {
		tc := cfg.TlsConfig
		if tc == nil {
			tc = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tc.ServerName == "" {
			tc = tc.Clone()
			tc.ServerName = cfg.Location.Hostname()
		}
		tlsConn := tls.Client(raw, tc)
		if err := tlsConn.Handshake(); err != nil {
			_ = raw.Close()
			return nil, err
		}
		nc = tlsConn
	}
	conn, err := ws.NewClient(cfg, nc)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	_ = nc.SetDeadline(time.Time{}) // live stream: no deadline
	return conn, nil
}

// hostPortAddr extracts host:port from a ws/wss URL, defaulting to the
// scheme's standard port when absent (odek serve always prints one, but a
// hand-typed ws://host URL should still dial).
func hostPortAddr(u *url.URL) string {
	if u.Host != "" && u.Port() == "" {
		// u.Port() is empty for bare hosts AND bracketed IPv6 literals
		// ("[::1]" contains ':' but no port) — both get the scheme default.
		if u.Scheme == "wss" || u.Scheme == "https" {
			return net.JoinHostPort(u.Hostname(), "443")
		}
		return net.JoinHostPort(u.Hostname(), "80")
	}
	return u.Host
}

// Resources queries the server's @-reference completion endpoint.
func (c *Client) Resources(query string, limit int) ([]Resource, error) {
	u := fmt.Sprintf("%s/api/resources?q=%s&limit=%d",
		c.baseURL, url.QueryEscape(query), limit)
	resp, err := c.do(http.MethodGet, u, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("resources: status %s", resp.Status)
	}
	var out []Resource
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// readLoop decodes frames into Events until the socket closes.

// readIdleTimeout is the inbound-silence budget before readLoop declares
// the socket dead (half-open TCP — laptop sleep, NAT reset — otherwise
// never yields an error or EventDisconnected, stranding the TUI on a dead
// link with reconnect bypassed). Live sessions carry the server's inline
// heartbeat answers every pingEvery (20s), so 45s of true inbound silence
// only happens on a dead link. A test hook; do not shrink further.
var readIdleTimeout = 45 * time.Second

// thinkingIdleFlush bounds how long a merged thinking_delta run may sit
// pending when the stream goes quiet: the coalescer only flushes on the next
// frame, so the tail of a reasoning burst would otherwise stay invisible
// until the server's next heartbeat.
var thinkingIdleFlush = 50 * time.Millisecond

func (c *Client) readLoop() {
	defer close(c.Events)
	defer func() {
		// Shorten the write deadline before Close so a half-open socket with a
		// stalled WriteClose cannot block readLoop cleanup for writeTimeout.
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.grace()))
		_ = c.conn.Close()
	}() // release the fd even when the sender never closes (reconnect swap)
	var (
		mu      sync.Mutex // guards pending/n/closed and orders every emit
		pending *Event
		n       int
		closed  bool
		timer   *time.Timer
	)
	flush := func() { // caller holds mu
		if pending == nil {
			return
		}
		c.emit(*pending)
		pending = nil
		n = 0
	}
	defer func() { // runs before close(c.Events): the idle timer must not emit after it
		mu.Lock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
	}()
	for {
		var data []byte
		_ = c.conn.SetReadDeadline(time.Now().Add(readIdleTimeout))
		if err := ws.Message.Receive(c.conn, &data); err != nil {
			mu.Lock()
			flush()
			c.emit(Event{Type: EventDisconnected})
			mu.Unlock()
			return
		}
		_ = c.conn.SetReadDeadline(time.Time{}) // received: drop the deadline while decoding
		var ev Event
		if err := json.Unmarshal(data, &ev); err != nil {
			rt, ok := decodeRuntimeFrame(data)
			if !ok {
				continue // ignore malformed frames
			}
			ev = rt
		}
		mu.Lock()
		if ev.Type == "thinking_delta" {
			if pending != nil && pending.Type == ev.Type && pending.TurnID == ev.TurnID {
				pending.Content += ev.Content
				n++
				if n >= deltaCoalesceMax {
					flush()
				}
			} else {
				flush()
				e := ev
				pending = &e
				n = 1
			}
			if pending != nil {
				if timer == nil {
					timer = time.AfterFunc(thinkingIdleFlush, func() {
						mu.Lock()
						defer mu.Unlock()
						if !closed {
							flush()
						}
					})
				} else {
					timer.Reset(thinkingIdleFlush)
				}
			}
			mu.Unlock()
			continue
		}
		flush()
		c.emit(ev)
		mu.Unlock()
	}
}

// prompt is the client→server prompt message.
type prompt struct {
	Type        string       `json:"type"`
	Content     string       `json:"content"`
	Thinking    string       `json:"thinking,omitempty"`
	Model       string       `json:"model,omitempty"`
	SessionID   string       `json:"session_id,omitempty"`
	AuthToken   string       `json:"auth_token,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a file inlined into a prompt. It crosses the trust boundary
// wrapped in the server's nonce'd untrusted-content envelope, exactly like a
// WebUI drag-and-drop attachment.
type Attachment struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// PromptOpts are optional parameters for a prompt turn.
type PromptOpts struct {
	Thinking    string       // disabled|low|medium|high; "" inherits the server default
	Model       string       // switch the active model when set
	SessionID   string       // resume/continue a specific session
	AuthToken   string       // session-scoped token, required when SessionID is set
	Attachments []Attachment // files inlined into the prompt (5 MB each / 10 MB total)
}

// SendPrompt submits a task. Session continuity is automatic on a single
// connection; SessionID+AuthToken resume a saved conversation.
func (c *Client) SendPrompt(content string, opts PromptOpts) error {
	return c.send(promptFrame(content, opts))
}

// CheckPromptSize reports ErrFrameTooLarge for a prompt whose frame odek
// would refuse, so callers can keep the draft and attachments instead of
// committing a turn that cannot be sent.
func CheckPromptSize(content string, opts PromptOpts) error {
	_, err := encodeFrame(promptFrame(content, opts))
	return err
}

func promptFrame(content string, opts PromptOpts) prompt {
	return prompt{
		Type:        "prompt",
		Content:     content,
		Thinking:    opts.Thinking,
		Model:       opts.Model,
		SessionID:   opts.SessionID,
		AuthToken:   opts.AuthToken,
		Attachments: opts.Attachments,
	}
}

// approval is the client→server response to an approval_request.
type approval struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Action string `json:"action"` // "approve" | "deny" | "trust"
}

// SendApproval answers a pending approval_request.
func (c *Client) SendApproval(id, action string) error {
	return c.send(approval{Type: "approval_response", ID: id, Action: action})
}

// SendClarify answers a pending clarify_request with principal text.
func (c *Client) SendClarify(id, answer string) error {
	return c.send(struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Answer string `json:"answer"`
	}{Type: "clarify_response", ID: id, Answer: answer})
}

// Ping sends the application-level heartbeat. The server answers inline with
// a pong — even mid-run — which also refreshes the server snapshot fields.
func (c *Client) Ping() error {
	return c.send(struct {
		Type string `json:"type"`
	}{"ping"})
}

// SendCancel aborts the prompt running on a session over the WebSocket (same
// session-scoped auth as POST /api/cancel, which remains the REST fallback).
func (c *Client) SendCancel(sessionID, authToken string) error {
	return c.send(struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		AuthToken string `json:"auth_token,omitempty"`
	}{Type: "cancel", SessionID: sessionID, AuthToken: authToken})
}

// SendSubagentCancel stops ONE running sub-agent by task id over the
// WebSocket (handled inline by the socket reader, so it works while
// delegate_tasks occupies the prompt processor; session-scoped auth). The
// subagent_cancelled ack replies; the card's terminal state arrives as a
// subagent_state transition.
func (c *Client) SendSubagentCancel(sessionID, authToken, taskID string) error {
	return c.send(struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		AuthToken string `json:"auth_token,omitempty"`
		TaskID    string `json:"task_id"`
	}{Type: "subagent_cancel", SessionID: sessionID, AuthToken: authToken, TaskID: taskID})
}

// SessionSwitch adopts an existing session without sending a prompt: the
// connection's agent restores the session's memory buffer and the server
// emits the standard `session` event.
func (c *Client) SessionSwitch(sessionID, authToken string) error {
	return c.send(struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		AuthToken string `json:"auth_token,omitempty"`
	}{Type: "session_switch", SessionID: sessionID, AuthToken: authToken})
}

// SendSkillPromptResponse acknowledges a skill_event "suggested" card
// (save/skip). Persistence itself is handled server-side by auto-save.
func (c *Client) SendSkillPromptResponse(action, skillName string) error {
	return c.send(struct {
		Type      string `json:"type"`
		Action    string `json:"action"`
		SkillName string `json:"skill_name"`
	}{Type: "skill_prompt_response", Action: action, SkillName: skillName})
}

// writeTimeout bounds one frame write. A peer that stops reading would
// otherwise park send forever while holding wmu, wedging every later
// approval and cancel behind it. Generous enough for a 10 MB attachment
// prompt on a slow link.
var writeTimeout = 60 * time.Second

// MaxFrameBytes is odek serve's inbound WebSocket message cap (8 MiB). A
// larger frame makes odek drop the whole connection — the prompt is lost
// behind a bare "connection lost" — so send refuses it with a reason.
const MaxFrameBytes = 8 << 20

// ErrFrameTooLarge reports a frame over odek's inbound message cap.
var ErrFrameTooLarge = errors.New("message exceeds odek serve's 8 MiB frame limit")

// send marshals v and writes it as one frame, serialized against other writers.
func (c *Client) send(v any) error {
	frame, err := encodeFrame(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return ws.Message.Send(c.conn, string(frame)) // string → text frame, as JSON.Send
}

// encodeFrame marshals one wire frame, refusing one over MaxFrameBytes.
func encodeFrame(v any) ([]byte, error) {
	// No HTML escaping: < > & would each grow to six bytes, so attached
	// source files could blow past the frame cap that their size passed.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	frame := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(frame) > MaxFrameBytes {
		return nil, fmt.Errorf("%w (%.1f MiB encoded) — attach fewer or smaller files", ErrFrameTooLarge, float64(len(frame))/(1<<20))
	}
	return frame, nil
}

// closeGrace bounds Close's close-frame write. A send stuck on a half-open
// link holds the write lock until writeTimeout; Close moves that deadline
// in so it (and the update loop calling it) cannot wedge for up to 60s.
var closeGrace = time.Second

// noRedirect keeps REST calls on the origin they were addressed to. Go
// strips Authorization on cross-host redirects but copies custom headers,
// so following one would hand X-Odek-Ws-Token / X-Session-Token (and a
// replayed POST body on 307/308) to another host. odek's API never
// redirects; the 3xx reaches the caller as a status error.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// Close shuts the connection and releases a readLoop parked on Events.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
	})
	if c.conn == nil {
		return nil
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.grace())) // applies to a pending write too
	return c.conn.Close()
}

func (c *Client) grace() time.Duration {
	if c.closeGrace > 0 {
		return c.closeGrace
	}
	return closeGrace
}

// emit delivers ev to Events unless the client is closed. A send to an
// abandoned full channel would otherwise park readLoop forever.
func (c *Client) emit(ev Event) {
	select {
	case c.Events <- ev:
	case <-c.done:
	}
}
