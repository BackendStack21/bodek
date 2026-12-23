package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unsafe"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/BackendStack21/bodek/internal/client"
)

// noticeTTL is how long transient info traces (skill / memory / signal /
// subagent) stay on screen before fading out.
const noticeTTL = 3 * time.Second

// hintTTL is how long just-in-time teaching tips dwell. Five seconds
// longer than info traces so a chord has time to land.
const hintTTL = noticeTTL + 5*time.Second

// alertTTL is how long alert-tier notices (errors, warnings, disconnects,
// shutdown / upgrade hints) dwell before fading — longer than the info
// traces so a glance away doesn't miss them, but bounded like everything
// else in the strip. Durable state (disconnected, server shut down) lives
// in the header badge, not here.
const alertTTL = 10 * time.Second

// noticeExpireMsg fires when the earliest pending notice expiry passes; the
// handler prunes expired notices and re-arms the sweep while any remain.
type noticeExpireMsg struct{}

// ingestWireEvent applies one server event and the Update-level side
// effects that used to live next to the eventMsg case (plain print, jobs
// watcher bind).
func (m *Model) ingestWireEvent(ev client.Event) (tea.Model, tea.Cmd) {
	m.lastEvent = time.Now()
	mm, cmd := m.handleEvent(ev)
	pm := mm.(*Model)
	if pm.plain {
		cmd = tea.Batch(cmd, pm.plainPrintCmd(ev))
	}
	if ev.Type == "session" && pm.sessionID != "" && pm.authToken != "" {
		// (Re)bind the jobs watcher to the live session — connect,
		// reconnect, and session switches all re-fire this frame;
		// stale generations just drop.
		cmd = tea.Batch(cmd, pm.armJobsWatch())
	}
	return pm, cmd
}

// ingestWireBatch applies a listen-drained burst in one Update. Intermediate
// handleEvent cmds are dropped so we do not start N listen goroutines.
// Follow-up cmds are a FLAT tea.Batch — wrapping handleEvent's already-batched
// listen inside another Batch left execBatchMsg waiting on a nested listen
// and the header's ready badge never came back after Hi.
func (m *Model) ingestWireBatch(events []client.Event) (tea.Model, tea.Cmd) {
	m.lastEvent = time.Now() // (R5) the head's last-event age resets on each batch
	var model tea.Model = m
	var plainLines []string
	// handleEvent consumes its follow-ups' state (queue pop, kick flags, plan
	// triggers, the done bell) while building them; in a batch it parks the
	// resulting cmds in batchCarry instead of dropping them.
	m.inBatch, m.batchCarry = true, nil
	defer func() { m.inBatch, m.batchCarry = false, nil }()
	for _, ev := range events {
		var cmd tea.Cmd
		model, cmd = model.(*Model).handleEvent(ev)
		pm := model.(*Model)
		if pm.plain {
			// Capture output at each event's state, before later frames close
			// the turn or open another. One print preserves the wire order.
			plainLines = append(plainLines, pm.plainEventLines(ev)...)
		}
		if ev.Type == "session" && pm.sessionID != "" && pm.authToken != "" {
			// Carried, not joined to the dropped per-event cmd: arming bumps
			// jobsWatchSeq, so a lost tick would end the watcher chain.
			pm.batchCarry = append(pm.batchCarry, pm.armJobsWatch())
		}
		if ev.Type == client.EventDisconnected {
			return model, tea.Batch(cmd, tea.Batch(pm.batchCarry...), plainLinesCmd(plainLines))
		}
	}
	pm := model.(*Model)
	// Kicks ride as model flags so a burst coalesces into ONE fetch per
	// kind — a swarm of state frames must not flood the registry endpoint.
	return pm, tea.Batch(
		plainLinesCmd(plainLines),
		listen(pm.events),
		pm.rearmRenderFlush(),
		pm.noticeSweep(),
		pm.approvalSweep(),
		pm.planFollowup(),
		pm.sendQueued(),
		pm.flushKicks(),
		tea.Batch(pm.batchCarry...),
	)
}

func (m *Model) handleEvent(ev client.Event) (tea.Model, tea.Cmd) {
	stream := false  // high-frequency event: coalesce the render (see queueRender)
	var attn tea.Cmd // terminal attention (title/bell/notify); joined into the return batch
	switch ev.Type {
	case "session":
		prevSession := m.sessionID
		m.sessionID = ev.SessionID
		m.awaitSessionConfirm = false // any session frame confirms the current id
		if m.suppressRemember {
			m.suppressRemember = false // /new: the placeholder frame must not re-persist
		} else if !m.freshStart {
			m.rememberSession(m.homePrompt)
		}
		if ev.AuthToken != "" {
			m.authToken = ev.AuthToken
			m.tokens.Set(ev.SessionID, ev.AuthToken)
		}
		if prevSession != "" && ev.SessionID != prevSession {
			m.planResetPending = true // switch/attach: drop + refetch at the tail
			m.resetJobsState()        // jobs are session-scoped; re-baseline on the next snapshot
		}
		if ev.Model != "" {
			id := collapse(ev.Model)
			if id != m.model {
				m.maxContextWire = 0 // previous model's wire limit must not leak
			}
			m.model = id
			m.resolveMaxContext()
		}
		m.sandbox = ev.Sandbox
		if ev.SystemInitiated && m.cur() < 0 && !m.busy {
			m.openWakeTurn() // server-started turn: open the card from the wire
		}

	case "turn_started":
		// odek ≥ the turn_started protocol announces EVERY turn right after
		// the session frame (R1): initiated=system is a wake, operator a
		// plain turn — including turns prompted from another client on this
		// session, which now open a visible remote card instead of waiting
		// for the lazy fallback. The guards make replays idempotent (R2);
		// the stamped session frame and ensureWireTurn stay as fallbacks,
		// so a turn must be missed by all three paths to drop.
		if m.cur() >= 0 || m.busy {
			break
		}
		m.beginWireTurn(ev.Initiated == "system")

	case "thinking", "thinking_delta":
		// Bulk reasoning and live streamed fragments (streaming on) share one
		// path: append to the open reasoning block (the last timeline item
		// when it is a thinking item), or start a new one after a tool call.
		// The full text is stored; only the rendered excerpt is capped (see
		// maxThinkingLen), so expandAll can unfold the complete block once the
		// turn finalizes.
		m.ensureWireTurn()
		if i := m.cur(); i >= 0 {
			msg := &m.msgs[i]
			if n := len(msg.items); n > 0 && msg.items[n-1].thinking {
				msg.items[n-1].text = appendStable(&msg.items[n-1].textBuf, msg.items[n-1].text, sanitize(ev.Content))
			} else {
				sealThinking(msg)
				s := sanitize(ev.Content)
				msg.items = append(msg.items, turnItem{thinking: true,
					text: s, started: time.Now()})
			}
		}
		m.setRunStatus("thinking")
		stream = true

	case "token", "token_delta":
		// token_delta is the live fragment stream (server --stream); with
		// fragments delivered the server suppresses the bulk token re-send,
		// so both event types must accumulate the same way. Prose lands on
		// the timeline as its own reply segment — appended to the open one,
		// or opened fresh after reasoning/tools — so each think→reply cycle
		// renders independently (appendReply keeps msg.content in sync).
		m.ensureWireTurn()
		if i := m.cur(); i >= 0 {
			text := sanitize(ev.Content)
			// A bulk (non-streamed) final answer that failed strict
			// verification arrives prefixed with odek's fixed marker; the
			// turn's ✗ unverified chip carries it instead of the prose.
			if rest, ok := stripVerifyMarker(text); ok {
				text = rest
				m.msgs[i].unverified = true
			}
			appendReply(&m.msgs[i], text)
			m.msgs[i].streaming = true
			if ev.Type == "token" && text != "" {
				// Bulk text is already final: a buffered pre-tool note, or
				// the answer sent after verification. odek supersedes only
				// streamed drafts, so it paints now instead of at done.
				m.msgs[i].committed = len(m.msgs[i].items)
			}
		}
		m.setRunStatus("responding")
		stream = true

	case "answer_superseded":
		// The reply streamed since the last tool call was a draft: odek is
		// re-asking the model and the next reply replaces it. Fold it now
		// so the turn never shows two answers.
		if i := m.cur(); i >= 0 {
			rest := supersedeDraft(&m.msgs[i], collapse(ev.Reason))
			if m.plain {
				m.plainDraft += rest
			}
			m.invalidateMsgBlock(i)
		}
		stream = true

	case "runtime_event":
		// Only the final-answer verification lifecycle has a surface; other
		// runtime records (iteration, budget) live in the events tab.
		if ev.Runtime != nil {
			switch ev.Runtime.Type {
			case "verification_started":
				m.verifying = true
			case "verification_completed":
				m.verifying = false
				// Re-asks (completion check, verification retry) all come
				// before a settled verdict, so a pass or uncertain verdict
				// ships the held answer now — done trails the session save.
				// Everything else waits for done: a fail is superseded or
				// ships unverified, and a skip after a fail (budget, error,
				// then exhausted) ships unverified too — the chip lands with
				// the reply. Unknown verdicts hold: failing safe is a delay.
				verdict, _ := ev.Runtime.Data["verdict"].(string)
				if i := m.cur(); i >= 0 && (verdict == "pass" || verdict == "uncertain") {
					m.msgs[i].committed = len(m.msgs[i].items)
				}
			}
		}
		stream = true

	case "tool_call":
		arg := argPreview(ev.Data)
		callArgs, argsOmitted := retainToolArgs(ev.Data)
		if ev.Name == "plan" {
			if s := planArgSummary(ev.Data); s != "" {
				arg = s // semantic one-liner replaces the JSON blob (docs §4A)
			}
		}
		nm := collapse(ev.Name) // tool names are wire-borne; collapse before anything renders them
		m.ensureWireTurn()
		if i := m.cur(); i >= 0 {
			sealThinking(&m.msgs[i])
			m.msgs[i].steps = append(m.msgs[i].steps,
				step{name: nm, arg: arg, callArgs: callArgs, argsOmitted: argsOmitted,
					subagent: isSubagent(nm), started: time.Now()})
			last := len(m.msgs[i].steps) - 1
			if m.msgs[i].steps[last].subagent {
				// Per-task identity (goals, profiles) lives in the parent's
				// argument, not on the subagent_state frames.
				m.msgs[i].steps[last].manifest = parseDelegateManifest(ev.Data)
			}
			m.msgs[i].items = append(m.msgs[i].items, turnItem{stepIdx: last})
			m.teach(hintSteps, "tip: click a step to inspect its invocation and result · ^E expands all")
		}
		m.lastTool = nm
		m.lastArg = arg
		if ev.Name == "plan" {
			// Apply the mutation now so the narration strip tracks the
			// step on this frame. REST confirms after tool_result — a
			// fetch here would race the store and paint the previous
			// snapshot (see plan.go).
			_ = m.applyPlanMutation(ev.Data)
		}
		m.setRunStatus("running " + nm)

	case "tool_result":
		nm := collapse(ev.Name) // same collapse() tool_call stored the step under
		if i := m.cur(); i >= 0 {
			steps := m.msgs[i].steps
			// FIFO: seal the OLDEST undone step with this name. Parallel same-name
			// calls stream results in call order; a backward scan sealed the
			// newest call with the first result, swapping bodies, durations, and
			// error auto-expands between the two steps.
			for j := range steps {
				if steps[j].name == nm && !steps[j].done {
					steps[j].done = true
					steps[j].result = toolResultPreview(nm, ev.Data)
					steps[j].isErr = looksLikeError(steps[j].result) || hasFailedExit(ev.Data)
					if steps[j].isErr && !steps[j].expanded {
						// A failing step is why anyone expands anything —
						// unfold it once so the diagnosis is on screen
						// without a hunt (the user can re-collapse it).
						steps[j].expanded = true
						clearStepBlockCache(&steps[j])
						m.invalidateMsgBlock(i)
					}
					if steps[j].subagent {
						steps[j].resultCard = parseAgentResult(ev.Data)
						if rc := steps[j].resultCard; rc != nil && rc.denialsTotal > 0 {
							note := fmt.Sprintf("sub-agent · %d denied op", rc.denialsTotal)
							if rc.denialsTotal > 1 {
								note += "s"
							}
							m.addTransientNote(note + " — see the result card")
						}
					}
					if !steps[j].started.IsZero() {
						steps[j].dur = time.Since(steps[j].started)
					}
					break
				}
			}
		}
		m.lastTool = ""
		m.lastArg = ""
		if ev.Name == "plan" || nm == "plan" {
			// The store is written when the tool finishes; this is the
			// safe moment to refetch the structured snapshot.
			m.planTrig = true
		}

	case "done":
		// Capture per-turn telemetry from the live message BEFORE finalize()
		// clears curIdx.
		if i := m.cur(); i >= 0 {
			wall := time.Duration(0)
			if !m.runStart.IsZero() {
				wall = time.Since(m.runStart)
			}
			thought := false
			for _, it := range m.msgs[i].items {
				if it.thinking {
					thought = true
					break
				}
			}
			rate, kind := ev.PickTokPerSec()
			if rate <= 0 {
				// Done omitted the rate: keep this turn's last usage chip
				// (resetCallMetrics cleared the previous turn at start).
				rate, kind = m.tokPerSec, m.tokPerSecKind
			}
			ttft, callDur := ev.TTFTMs, ev.CallDurationMs
			if ttft <= 0 {
				ttft = m.ttftMs
			}
			if callDur <= 0 {
				callDur = m.callDurMs
			}
			ts := turnStats{
				latency:       ev.Latency,
				wall:          wall,
				ctxTok:        ev.BillingTokens(),
				outTok:        ev.OutputTokens,
				cacheWrite:    ev.CacheCreationTokens,
				cacheRead:     ev.CacheReadTokens,
				cachedTok:     ev.CachedTokens,
				toolCount:     len(m.msgs[i].steps),
				toolGlyphs:    stepGlyphs(m.msgs[i].steps),
				thought:       thought,
				tokPerSec:     rate,
				tokPerSecKind: kind,
				ttftMs:        ttft,
				callDurMs:     callDur,
				llmDurMs:      ev.LLMDurationMs,
			}
			m.msgs[i].stats = &ts
			if ev.Verified == "fail" {
				m.msgs[i].unverified = true
			}
			m.turnStats = append(m.turnStats, ts)
			m.toolTotal += ts.toolCount
		}
		m.renderPending = false // the turn's final state renders now, not on a flush
		m.finalize()
		m.busy = false
		m.lastTool = ""
		m.lastArg = ""
		// Pending approvals die with the turn — the same contract disconnect
		// documents. Leaving them armed captures the keyboard after the
		// engine has moved on, so ⏎ never sends the next prompt.
		m.approvals = nil
		m.apprDeadlines = nil
		m.apprBells = nil
		m.resetApprovalInput()
		m.clearClarify()
		m.status = "ready"
		m.sessCtxTok = ev.SessionContextTokens
		m.sessOutTok = ev.SessionOutputTokens
		m.applyCtxWindow(ev)
		m.applyCallMetrics(ev)
		m.runCtxCum = 0 // run over — the next run's pre-v2.3 cumulative restarts
		m.lastLatency = ev.Latency
		m.relayout() // the busy status line releases its row
		attn = m.attentionCmd(m.attentionFor(attentionDone))

	case "usage":
		// Per-iteration report from odek serve: keeps the header gauge live
		// during a run instead of waiting for "done". Wire v3 sends the
		// parent window directly; older engines still send a cumulative
		// (applyCtxWindow). Absent/zero holds the last fill. This-call
		// tok/s is the same contract: a missing rate is held, never
		// invented from cumulative outputTokens / wall latency.
		// No ensureWireTurn here: a usage frame trailing a finalized turn
		// (done/usage batching order) must not open an orphan card — the
		// lazy fallback exists for thinking/token frames, which always
		// precede usage in a genuine turn.
		m.applyCtxWindow(ev)
		m.applyCallMetrics(ev)
		stream = true

	case "keepalive":
		// odek ≥ v2.1.0 pushes idle traffic every 20s so proxies do not
		// drop a socket waiting on a thinking model. Not a ping reply —
		// ignore without refresh so the cadence cannot drain the queue
		// or flicker the transcript.
		return m, listen(m.events)

	case "server_info", "pong":
		// The connect hello and every heartbeat reply carry the same server
		// snapshot. Only the pong closes a round trip.
		if ev.Type == "pong" && !m.pingSentAt.IsZero() {
			m.rtt = time.Since(m.pingSentAt)
			m.pingSentAt = time.Time{}
		}
		if ev.Version != "" {
			m.odekVersion = collapse(ev.Version)
		}
		if ev.Model != "" && m.model == "" {
			m.model = collapse(ev.Model) // only until the first session/prompt reports the live one
			m.maxContextWire = 0
			m.resolveMaxContext()
		}
		m.sandbox = ev.Sandbox
		m.serverStream = ev.Stream
		m.srvUptime = time.Duration(ev.UptimeSeconds) * time.Second
		m.srvConns = ev.WSConnections

	case "cancelled":
		// The server honored a cancel for a session on this connection. The
		// aborted run follows with an error event ("context canceled") —
		// flagged here so that trailing event renders as a clean cancel
		// marker instead of a scary error bubble.
		if ev.Idle {
			m.addTransientNote("cancel: nothing was running")
			m.clearCancelling() // no-op cancel: drop a raced local latch
			break
		}
		m.cancelAck = true
		m.status = "cancelling"

	case "approval_ack":
		// The panel already closed when the answer was sent; the ack needs no
		// UI beyond keeping the transcript quiet.

	case "error":
		// A cancel shows up here: the aborted run returns ctx.Err(). When we
		// saw the cancelled event (or the message is unambiguous context
		// cancellation — e.g. a REST cancel from elsewhere), close the turn
		// as cancelled rather than as a failure.
		cancelled := m.cancelAck || isContextCanceled(ev.Message)
		m.cancelAck = false
		if i := m.cur(); i >= 0 {
			if cancelled {
				markCancel(&m.msgs[i])
			} else {
				// Every failure variant lands on the turn itself: the
				// classified card renders below a partial reply, or as the
				// turn's only content. No side-note degradation.
				setTurnMarker(&m.msgs[i], m.errorCard(ev.Message))
				m.msgs[i].failed = true // ✗ marks the head for this session; a resumed transcript re-derives nothing
				// (A3) one BEL per failed turn: the guard latches until the next
				// turn opens, so trailing retries cannot re-ring it.
				if !m.failBellFired {
					m.failBellFired = true
					attn = m.attentionCmd(m.attentionFor(attentionFailed))
				}
			}
		} else if !cancelled {
			m.addNote("error: " + ev.Message)
		}
		m.renderPending = false
		m.finalize()
		m.busy = false
		m.lastTool = ""
		m.lastArg = ""
		m.approvals = nil
		m.apprDeadlines = nil
		m.apprBells = nil
		m.resetApprovalInput()
		m.clearClarify()
		if cancelled {
			m.status = "ready"
		} else {
			m.status = "error"
		}
		m.runCtxCum = 0 // same contract as done: the failed run's cumulative is spent
		m.restoreComposerPrompt()
		m.relayout() // the busy status line releases its row

	case "clarify_request":
		ev := ev
		m.clarify = &ev
		m.clarifyBuf = ""
		m.clarifyOff = 0
		m.setRunStatus("question")
		m.relayout()

	case "clarify_ack", "clarify_expired":
		if m.clarify != nil && (ev.ID == "" || ev.ID == m.clarify.ID) {
			m.clearClarify()
			if m.busy {
				m.setRunStatus("thinking")
			}
			m.relayout()
		}

	case "approval_request":
		// odek runs parallel tools, so several requests can be in flight at
		// once — queue them FIFO; the panel answers the head and shows the
		// remaining count. Input state resets only when the head changes.
		if len(m.approvals) == 0 {
			m.resetApprovalInput()
		}
		m.approvals = append(m.approvals, ev)
		m.stampApprovalDeadline(ev) // the engine expires the request server-side — track its clock
		m.setRunStatus("approval required")
		m.relayout() // the panel is taller than the textarea — shrink the viewport
		attn = m.attentionCmd(m.attentionFor(attentionApproval))

	case "skill_event":
		if ev.SubType == "suggested" {
			e := ev
			e.SkillName = collapse(e.SkillName) // model-controlled wire text renders on the card
			e.Detail = collapse(e.Detail)
			m.skillSuggest = &e // the card shows until answered or the next prompt
			m.relayout()
		}
		// Skill loads are engine bookkeeping: no reachable action, and the
		// drawer's skill tab already shows what is loaded.
	case "memory_event":
		// Facts just changed server-side: refresh the open memory tab so
		// the list never lies about what exists. The flag flushes as ONE
		// coalesced fetch (bursty writers must not flood the endpoint).
		// The strip stays out of it — the tab owns the surface.
		m.kickMemory = true
	case "agent_signal":
		// Engine housekeeping signals carry no operator action: the
		// transcript (in-flight steps), status line, and header ctx gauge
		// already own this state — never reach the strip.
	case "subagent_log":
		line := strings.TrimSpace(ev.SubType + " " + ev.Name)
		// The relay delivers the payload in data (Detail is only a legacy
		// fallback) and the child's log status in status — surface both,
		// capped like every other one-line preview.
		if d := collapse(ev.Data); d != "" {
			line = strings.TrimSpace(line + " · " + truncate(d, 72))
		} else if d := collapse(ev.Detail); d != "" {
			line = strings.TrimSpace(line + " · " + truncate(d, 72))
		}
		if ev.Status != "" {
			line = strings.TrimSpace(line + " · " + ev.Status)
		}
		line += eventTail(ev)
		// Nest the log under the in-flight sub-agent step when there is
		// one; strays (resumed turn, idle, unwrapped) are dropped — the
		// agents tab builds from card telemetry and state frames, not
		// stray log lines.
		if i := m.cur(); i >= 0 && m.attachSubLog(i, line) {
			break
		}

	case "subagent_state":
		// Per-task lifecycle telemetry (odek v1.30+): attach to the
		// in-flight sub-agent step; strays (resumed turn, idle, late
		// frames) fall back to a notice so nothing vanishes silently.
		// The finished frame's final cost banks first — spent is spent
		// even when the frame has no step left to attach to.
		m.recordSubCost(ev)
		// Progress moved: refresh the open agents tab now instead of
		// waiting for the 3s poll. The flag flushes as ONE coalesced fetch
		// per burst; the live card below also feeds the renderer between
		// polls.
		m.kickAgents = true
		if i := m.cur(); i >= 0 && m.attachSubState(i, ev) {
			stream = true // coalesce redraws — state frames arrive in bursts
			m.subagentTerminalNote(ev)
			if ev.Phase == "active" { // teach on live swarms, not terminal frames
				m.teach(hintSwarm, hintSwarmText)
			}
			break
		}
		// Stray state frames (resumed turn, idle, late arrivals) belong to
		// the agents tab — the card path above owns the transcript view.

	case "subagent_cancelled":
		// Stop ack. accepted:false is a benign race — the task already
		// finished. The card's terminal state comes exclusively from the
		// subagent_state frame; the ack never flips UI state.
		if !ev.Accepted {
			m.addTransientNote("stop declined · sub-agent already finished")
		}

	case "bg_wake":
		// odek ≥ v1.40 enqueued a wake turn for a finished background job:
		// the stamped session frame that follows opens the card. The
		// flag also arms the lazy marker (ensureWireTurn) so the wake keeps
		// its identity even when the stamped frame is missed. No strip
		// note only when the wake card cannot open (an operator turn is
		// streaming — openWakeTurn opens nothing then, and the completion
		// must still be reported). While idle, the card itself is the
		// signal.
		m.wakeArmed = true
		if m.busy {
			m.addNote("background job finished · agent will wake after this turn")
		}

	case "bg_job":
		// Push notification of a job start/exit (≥ v1.40): refresh the
		// snapshot now instead of waiting for the next watcher tick. The
		// REST watcher stays as the fallback; applyJobs diffs the
		// transition into notes/attention as before. The kick rides the
		// flushKicks flag — a per-event cmd is dropped when the frame
		// arrives inside a listen-drained batch.
		m.kickJobs = true
		m.refresh()

	case client.EventDisconnected:
		m.disconn = true
		m.busy = false
		m.renderPending = false
		m.cancelAck = false // stale: the error it muted died with the socket
		m.skillSuggest = nil
		// Pending approvals die with the socket — the same contract /new
		// documents. Leaving them armed captures the keyboard (and the
		// footer) so ⏎ retry never runs.
		m.approvals = nil
		m.apprDeadlines = nil
		m.apprBells = nil
		m.resetApprovalInput()
		m.clearClarify()
		if m.shutdownReq {
			// The user asked for this drop: no reconnect spiral, just the
			// fresh-start affordance (⏎ respawns in spawn mode).
			m.shutdownReq = false
			// A turn running at shutdown did not complete: mark it and seal
			// its live sub-agent cards, as a lost connection does.
			if i := m.cur(); i >= 0 {
				setTurnMarker(&m.msgs[i], "**Interrupted:** server shut down")
			}
			_ = m.loseLiveAgents()
			m.finalize()
			m.relayout()
			m.status = "server shut down"
			m.addNote("server shut down · ⏎ starts a fresh instance")
			m.refresh()
			return m, m.noticeSweep()
		}
		// A turn in flight when the socket drops will never finish: close it
		// out with an interrupted marker instead of leaving it streaming
		// forever. Idempotent — with no open turn this is a no-op, so a
		// later resume is untouched.
		if i := m.cur(); i >= 0 {
			setTurnMarker(&m.msgs[i], "**Interrupted:** connection lost")
		}
		// In-flight cards just became unknowable: seal them so no spinner
		// runs forever. The strip stays quiet — the header lamp and
		// reconnect status own connection state.
		_ = m.loseLiveAgents()
		m.finalize()
		m.relayout() // the busy status line is gone with the socket
		if cmd := m.scheduleReconnect(0); cmd != nil {
			m.status = "reconnecting…"
			m.refresh()
			// The header lamp (◌) owns the interim state; the reconnect
			// outcome (success or the ⏎-retry hint) replaces it within
			// seconds.
			return m, tea.Batch(cmd, m.noticeSweep())
		}
		m.status = "disconnected"
		m.addNote("disconnected from odek serve")
		if m.opts.LogPath != "" {
			m.addNote("server log · " + m.opts.LogPath)
		}
		m.refresh()
		return m, m.noticeSweep()
	}

	if m.inBatch {
		if stream {
			_ = m.queueRender() // flag only; rearmRenderFlush arms the one flush
			return m, nil
		}
		m.refresh()
		// Queue pop, plan followups, and tab kicks run ONCE at the end of
		// ingestWireBatch so bursts coalesce and a mid-batch done followed by
		// EventDisconnected or a wake session frame never drains prematurely.
		if attn != nil {
			m.batchCarry = append(m.batchCarry, attn)
		}
		return m, nil
	}
	if stream {
		return m, tea.Batch(listen(m.events), m.noticeSweep(), m.approvalSweep(), m.queueRender(), m.flushKicks())
	}
	m.refresh()
	// Evaluate planFollowup before sendQueued so a turn-end dirty plan sees
	// !m.busy before a queued prompt starts the next turn.
	return m, tea.Batch(listen(m.events), m.noticeSweep(), m.approvalSweep(), m.planFollowup(), m.sendQueued(), attn, m.flushKicks())
}

// flushKicks drains the pending open-tab refresh flags into ONE fetch per
// kind — bursty wire frames coalesce instead of flooding the endpoints,
// and the flags survive batch ingestion (a per-event cmd would not).
func (m *Model) flushKicks() tea.Cmd {
	var cmds []tea.Cmd
	if m.kickAgents {
		m.kickAgents = false
		if cmd := m.kickAgentsFetch(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if m.kickJobs {
		m.kickJobs = false
		if cmd := m.kickJobsFetch(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if m.kickMemory {
		m.kickMemory = false
		if cmd := m.kickMemoryFetch(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

// openWakeTurn opens a streaming assistant card for a server-initiated turn
// (background-job wake): without it, every streaming event would find no
// open card and drop — cards historically opened only on the local send
// path. The card carries the systemWake marker so the unprompted turn is
// never mistaken for an operator exchange.
func (m *Model) openWakeTurn() {
	m.beginWireTurn(true)
}

// ensureWireTurn lazily opens a streaming card when events arrive for a turn
// that has no card: in bodek every operator turn begins with a local send,
// so idle-plus-stream proves a server-initiated turn whose stamped session
// frame was missed (reconnect race, wire quirk). It also heals the corrupt
// busy-without-card state, which the normal flow can never produce —
// sendPrompt/openWakeTurn set both atomically and done/error clear both.
// Without this, thinking/token/tool_call would drop silently while m.status
// still mutated, leaving a phantom "running <tool>" line over an empty
// transcript and sub-agent frames degraded to transient notes.
func (m *Model) ensureWireTurn() {
	if m.cur() >= 0 {
		return // live operator/wake turn: keep absorbing
	}
	wake := m.wakeArmed
	m.busy = false // heal corrupt state before reopening
	m.beginWireTurn(wake)
}

// beginWireTurn appends the streaming card and arms the busy turn state
// shared by the stamped-frame path (openWakeTurn) and the lazy path
// (ensureWireTurn). wake decides the systemWake marker and status line.
// The viewport is left alone: refresh() already sticks when the reader
// is at the bottom; a forced GotoBottom would yank scrollback.
func (m *Model) beginWireTurn(wake bool) {
	m.lastEvent = time.Now() // a fresh turn must not inherit the idle gap as a stale age
	m.msgs = append(m.msgs, message{role: roleAsst, streaming: true, systemWake: wake, paintLive: !m.engineRevises()})
	m.curIdx = len(m.msgs) - 1
	m.busy = true
	m.sessionLive = true    // a wire turn runs inside a real session
	m.cancelAck = false     // a wake run's errors are real errors again
	m.failBellFired = false // a fresh turn re-arms the failure BEL
	m.skillSuggest = nil    // the suggestion's window closed with the last turn
	m.wakeArmed = false     // consumed: the marker lives on the card now
	if wake {
		m.status = "waking for bg job"
	} else {
		m.status = "remote turn"
	}
	m.runStart = time.Now()
	if m.sessionStart.IsZero() {
		m.sessionStart = m.runStart
	}
	m.resetCallMetrics()  // previous turn's rate must not show as this think-step
	m.relayout()          // the busy status line claims a row above the input
	m.refresh()           // sticks only when already at the bottom — leave scrollback
	m.planLiveKick = true // wake/remote turns skip sendPrompt; planFollowup arms the strip poll
}

// stepGlyphs returns up to 4 deduped tool glyphs for a turn's steps, in
// first-seen order, for the per-turn stat line.
func stepGlyphs(steps []step) []string {
	const max = 4
	seen := make(map[string]bool, len(steps))
	out := make([]string, 0, max)
	for _, s := range steps {
		g := toolGlyph(s.name)
		if seen[g] {
			continue
		}
		seen[g] = true
		out = append(out, g)
		if len(out) == max {
			break
		}
	}
	return out
}

// eventTail renders the optional ×count / #task-index suffix shared by the
// engine-event notices (subagent).
func eventTail(ev client.Event) string {
	s := ""
	if ev.Count > 0 {
		s += fmt.Sprintf(" ×%d", ev.Count)
	}
	if ev.TaskIdx > 0 {
		s += fmt.Sprintf(" #%d", ev.TaskIdx)
	}
	return s
}

// normalizeToolResult prepares raw tool output for DISPLAY ONLY — the stored
// and forwarded data is never touched. It handles three render-noise shapes:
//  1. JSON envelopes (read_file, search_files, …): Go's encoding/json
//     HTML-escapes <, >, & in string values, so the odek prompt-injection
//     wrapper shows up as <untrusted_content_… — the envelope is
//     decoded and the real content rendered, with remaining scalar metadata
//     as a one-line footer.
//  2. results arrays (including delegate_tasks): each item renders its display
//     body, stderr, and non-zero exit code; command echoes and durations stay
//     hidden. Retired tools bypass normalization in toolResultPreview.
//  3. untrusted_content wrappers, folded away entirely
//     body renders. Both the literal tag form (live stream events) and the
//     < escaped form (undecoded JSON envelopes) are recognized.
//
// Fail-safe: anything that does not match a known shape exactly is returned
// unchanged — normalization is never lossy.
func normalizeToolResult(data string) string {
	return foldUntrustedWrappers(decodeToolEnvelope(decodeResultsArray(data)))
}

// decodeToolEnvelope unwraps a JSON object with a string "content" field,
// returning the decoded content plus a footer line of the remaining scalar
// metadata (e.g. "total_lines: 430"). Nested objects/arrays, missing
// content, or invalid JSON mean an unknown shape — returned unchanged.
func decodeToolEnvelope(data string) string {
	t := strings.TrimSpace(data)
	if len(t) < 2 || t[0] != '{' {
		return data
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(t), &env); err != nil {
		return data
	}
	content, ok := env["content"].(string)
	if !ok {
		return data
	}
	meta := make(map[string]string, len(env)-1)
	for k, v := range env {
		if k == "content" || v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			meta[k] = x
		case float64:
			meta[k] = strconv.FormatFloat(x, 'f', -1, 64)
		case bool:
			meta[k] = strconv.FormatBool(x)
		default:
			return data // nested value: not a known envelope shape
		}
	}
	if len(meta) == 0 {
		return content
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+meta[k])
	}
	return content + "\n(" + strings.Join(parts, " · ") + ")"
}

// resultsItemFields lists, in priority order, the per-item string fields a
// parallel-tool result may carry; the first non-empty one is the item's
// display body (shell stdout, delegate headline, …).
var resultsItemFields = []string{
	"stdout", "content", "result", "output", "text", "headline", "summary",
}

// decodeResultsArray unwraps a parallel-tool envelope: a JSON object whose
// "results" field is an array of per-call objects from delegate_tasks. Each
// item renders as its display body plus stderr and non-zero exit-code lines;
// items are labelled [1], [2], … only when there are several. Metadata beside "results" is ignored — the items are
// the payload. Any foreign shape — empty arrays, non-object items, items
// without a known display field — is returned unchanged: never lossy.
func decodeResultsArray(data string) string {
	t := strings.TrimSpace(data)
	if len(t) < 2 || t[0] != '{' {
		return data
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(t), &env); err != nil {
		return data
	}
	raw, ok := env["results"].([]any)
	if !ok || len(raw) == 0 {
		return data
	}
	items := make([]string, 0, len(raw))
	for _, r := range raw {
		obj, ok := r.(map[string]any)
		if !ok {
			return data
		}
		var body string
		known := false
		for _, k := range resultsItemFields {
			v, ok := obj[k]
			if !ok {
				continue
			}
			known = true
			if s, ok := v.(string); ok && s != "" {
				body = s
				break
			}
		}
		if !known {
			return data
		}
		if body != "" {
			body = decodeToolEnvelope(body) // item stdout may itself be an envelope
		}
		parts := make([]string, 0, 3)
		if f, ok := obj["exit_code"].(float64); ok && f != 0 {
			// Leading line, not a suffix: looksLikeError keys off the "exit
			// status" prefix, so failed items tint red and auto-expand.
			parts = append(parts, "exit status "+strconv.Itoa(int(f)))
		}
		if body != "" {
			parts = append(parts, body)
		}
		if s, ok := obj["stderr"].(string); ok && s != "" {
			parts = append(parts, "stderr: "+s)
		}
		if len(parts) == 0 {
			parts = append(parts, "(no output)")
		}
		items = append(items, strings.Join(parts, "\n"))
	}
	if len(items) == 1 {
		return items[0]
	}
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("[")
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString("] ")
		b.WriteString(it)
	}
	return b.String()
}

// hasFailedExit reports whether a raw parallel-tool envelope carries any
// non-zero exit_code — the extracted display text can otherwise read as
// innocuous and slip past looksLikeError.
func hasFailedExit(data string) bool {
	t := strings.TrimSpace(data)
	if len(t) < 2 || t[0] != '{' {
		return false
	}
	var env struct {
		Results []struct {
			ExitCode int `json:"exit_code"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(t), &env); err != nil {
		return false
	}
	for _, r := range env.Results {
		if r.ExitCode != 0 {
			return true
		}
	}
	return false
}

// untrustedWrapperRe matches an odek prompt-injection wrapper in either its
// literal form or the < escaped form produced by encoding/json.
// Capture groups: 1 = source attribute, 2 = wrapped body.
var untrustedWrapperRe = regexp.MustCompile(
	`(?s)(?:<|\\u003c)untrusted_content_[0-9a-f]+ source=\\?"([^"]*)\\?"(?:>|\\u003e)\n?(.*?)\n?(?:<|\\u003c)/untrusted_content_[0-9a-f]+(?:>|\\u003e)`)

// foldUntrustedWrappers strips each untrusted_content wrapper with the wrapped body only — display stays content-only under the peek framing.
func foldUntrustedWrappers(s string) string {
	if !strings.Contains(s, "untrusted_content_") {
		return s
	}
	return untrustedWrapperRe.ReplaceAllStringFunc(s, func(m string) string {
		return untrustedWrapperRe.FindStringSubmatch(m)[2]
	})
}

// cur returns the index of the active streaming assistant message, or -1.
func (m *Model) cur() int {
	if m.curIdx >= 0 && m.curIdx < len(m.msgs) {
		return m.curIdx
	}
	return -1
}

// appendStable appends s to an append-only byte buffer and returns a string
// view over the immutable prefix [0:len]. Bytes in [0:oldLen] are never
// overwritten (rewrites allocate a fresh slice), turning O(N²) streaming
// concatenation into amortized O(N).
func appendStable(buf *[]byte, cur, s string) string {
	if s == "" {
		return cur
	}
	if len(*buf) != len(cur) {
		*buf = make([]byte, len(cur), len(cur)+len(s))
		copy(*buf, cur)
	}
	*buf = append(*buf, s...)
	return unsafe.String(unsafe.SliceData(*buf), len(*buf))
}

// appendReply appends answer text to the turn's open reply segment, or
// starts a new one after a reasoning block or tool call — so every
// think→reply cycle renders independently. msg.content stays in sync for
// export, stats, and hand-built messages without a timeline; distinct
// cycles join it with a blank line so copied/exported prose stays readable.
func appendReply(msg *message, s string) {
	if s == "" {
		return
	}
	if n := len(msg.items); n > 0 && msg.items[n-1].reply {
		msg.items[n-1].text = appendStable(&msg.items[n-1].textBuf, msg.items[n-1].text, s)
		msg.content = appendStable(&msg.contentBuf, msg.content, s)
		return
	}
	sealThinking(msg)
	if msg.content != "" {
		msg.content = appendStable(&msg.contentBuf, msg.content, "\n\n")
	}
	msg.content = appendStable(&msg.contentBuf, msg.content, s)
	msg.items = append(msg.items, turnItem{reply: true, text: s})
}

// verifyFailedMarker is the fixed header odek puts on a final answer that
// failed strict verification (or exhausted its corrective cycles).
const verifyFailedMarker = "[Verification failed — answer returned unverified]"

// stripVerifyMarker removes a leading verification-failed marker, reporting
// whether one was present.
func stripVerifyMarker(s string) (string, bool) {
	if !strings.HasPrefix(s, verifyFailedMarker) {
		return s, false
	}
	return strings.TrimLeft(s[len(verifyFailedMarker):], "\n"), true
}

// supersedeDraft folds the reply segments streamed since the last tool call
// into draft items: odek is re-asking the model and the next reply replaces
// them. msg.content is rebuilt from the surviving replies, so export, copy,
// and stats carry only the answer. Returns the draft text linear mode had
// not printed yet, and pulls its cursor back so the replacement prints whole.
func supersedeDraft(msg *message, reason string) string {
	start := candidateStart(msg)
	found := false
	for j := start; j < len(msg.items); j++ {
		if it := &msg.items[j]; it.reply {
			it.reply, it.draft, it.draftReason = false, true, reason
			it.rendered, it.renderedLen, it.stepIdx = "", 0, -1
			it.textBuf = nil
			found = true
		}
	}
	if !found {
		return ""
	}
	old := msg.content
	msg.content = joinReplies(msg.items)
	msg.contentBuf = nil
	msg.rendered = ""
	unprinted := ""
	if from := max(msg.plainPrinted, len(msg.content)); from < len(old) {
		unprinted = strings.TrimPrefix(old[from:], "\n\n")
	}
	msg.plainPrinted = min(msg.plainPrinted, len(msg.content))
	return unprinted
}

// candidateStart is the timeline index after the last tool step: the reply
// segments from here on are the candidate answer odek may still supersede.
// supersedeDraft folds exactly this range and heldFrom holds it.
func candidateStart(msg *message) int {
	start := len(msg.items)
	for start > 0 && !msg.items[start-1].isStep() {
		start--
	}
	return start
}

// joinReplies is the msg.content blob of a timeline: its reply segments
// joined by a blank line, as appendReply builds it.
func joinReplies(items []turnItem) string {
	var parts []string
	for _, it := range items {
		if it.reply {
			parts = append(parts, it.text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// draftReasonLabel names why odek re-asked the model, for the folded row.
func draftReasonLabel(reason string) string {
	switch reason {
	case "completion_nudge":
		return "completion check"
	case "verify_retry":
		return "verification"
	default:
		return "re-asked"
	}
}

// setTurnMarker closes out a turn with a bold status line ("**Cancelled.**",
// "**Interrupted:** …", "**Error:** …"): below the existing reply when the
// turn already produced prose, or as its only reply segment otherwise — the
// marker always renders attached to the final card.
func setTurnMarker(msg *message, marker string) {
	if msg.content == "" {
		appendReply(msg, marker)
		return
	}
	msg.content = appendStable(&msg.contentBuf, msg.content, "\n\n"+marker)
	if n := len(msg.items); n > 0 && msg.items[n-1].reply {
		msg.items[n-1].text = appendStable(&msg.items[n-1].textBuf, msg.items[n-1].text, "\n\n"+marker)
		return
	}
	sealThinking(msg)
	msg.items = append(msg.items, turnItem{reply: true, text: marker})
}

// isContextCanceled reports whether an error message is the abort a run's
// context returns once a cancel is honored ("context canceled", possibly
// wrapped by the provider client on its way out).
func isContextCanceled(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "context cancel")
}

// markCancel closes out a streaming turn as cancelled — the deliberate
// sibling of the interrupted marker a disconnect leaves behind.
func markCancel(msg *message) {
	setTurnMarker(msg, "**Cancelled.**")
}

// setRunStatus updates the live status line unless a cancel is in flight.
// thinking/token/tool_call must not drop the cancelling latch: submit()
// refuses to re-queue restored drafts only while status=="cancelling".
func (m *Model) setRunStatus(s string) {
	if m.status == "cancelling" {
		return
	}
	m.status = s
}

// applyCallMetrics records a this-call rate from a usage/done frame.
// Missing / zero rates are held, not zeroed, so a silent provider frame
// does not blank the chip mid-run. Never derived from cumulative tokens.
func (m *Model) applyCallMetrics(ev client.Event) {
	if rate, kind := ev.PickTokPerSec(); rate > 0 {
		m.tokPerSec = rate
		m.tokPerSecKind = kind
	}
	if ev.TTFTMs > 0 {
		m.ttftMs = ev.TTFTMs
	}
	if ev.CallDurationMs > 0 {
		m.callDurMs = ev.CallDurationMs
	}
}

// resetCallMetrics clears the live speed chip at the start of a new turn
// so the previous turn's rate is not shown as current while the first
// think step is still in flight.
func (m *Model) resetCallMetrics() {
	m.tokPerSec = 0
	m.tokPerSecKind = ""
	m.ttftMs = 0
	m.callDurMs = 0
}

// applyCtxWindow seeds the header gauge from a usage/done frame.
// Wire v3 (odek ≥ v2.3): windowTokens is the parent conversation window
// (last parent call's prompt — children never move it). 0/omitted holds
// the last fill. maxContextTokens overrides the /api/models table.
// Pre-v2.3: contextTokens is run-cumulative and the fill is the delta
// between reports.
func (m *Model) applyCtxWindow(ev client.Event) {
	if ev.MaxContextTokens > 0 {
		m.maxContextWire = ev.MaxContextTokens
		m.maxContext = ev.MaxContextTokens
	}
	if ev.WindowTokens > 0 {
		m.winCtxTok = ev.WindowTokens
		return
	}
	if ev.ContextTokens > 0 {
		if fill := ev.ContextTokens - m.runCtxCum; fill > 0 {
			m.winCtxTok = fill
		}
		m.runCtxCum = ev.ContextTokens
	}
}

// finalize closes out the streaming assistant message and drops the cursor:
// the swarm verdict (when the turn delegated sub-agents) lands as the turn
// marker.
func (m *Model) finalize() {
	m.verifying = false
	if i := m.cur(); i >= 0 {
		m.closeTurn(&m.msgs[i])
		m.invalidateMsgBlock(i)
		m.wakeArmed = false // the window closed with the turn
	}
	m.curIdx = -1
}

// swarmVerdict summarizes a turn's sub-agent outcomes as a receipt rail —
// "sub-agents: 5 ✓ · 1 ✗ — #4 error" — so a failure in a multi-agent turn
// can't scroll by uncounted. "" when the turn delegated nothing.
func swarmVerdict(msg *message) string {
	var ok, partial, failed, cancelled, timed, live, lostN int
	var bad []string
	for j := range msg.steps {
		if !msg.steps[j].subagent {
			continue
		}
		for _, a := range msg.steps[j].agents {
			switch {
			case !a.finished():
				if a.lost {
					lostN++ // orphaned by a disconnect: neither live nor terminal
				} else {
					live++
				}
			case a.status == "success":
				ok++
			case a.status == "partial", a.status == "budget_exhausted":
				partial++
			case a.status == "error":
				failed++
				bad = append(bad, fmt.Sprintf("#%d %s", a.idx+1, a.status))
			case a.status == "timeout":
				timed++
				bad = append(bad, fmt.Sprintf("#%d %s", a.idx+1, a.status))
			case a.status == "cancelled":
				cancelled++
				bad = append(bad, fmt.Sprintf("#%d %s", a.idx+1, a.status))
			}
		}
	}
	total := ok + partial + failed + cancelled + timed + live + lostN
	if total == 0 {
		return ""
	}
	parts := make([]string, 0, 6)
	if ok > 0 {
		parts = append(parts, fmt.Sprintf("%d ✓", ok))
	}
	if partial > 0 {
		parts = append(parts, fmt.Sprintf("%d ◐", partial))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d ✗", failed))
	}
	if timed > 0 {
		parts = append(parts, fmt.Sprintf("%d ⏱", timed))
	}
	if cancelled > 0 {
		parts = append(parts, fmt.Sprintf("%d ⊘", cancelled))
	}
	if lostN > 0 {
		parts = append(parts, fmt.Sprintf("%d lost", lostN))
	}
	if live > 0 {
		parts = append(parts, fmt.Sprintf("%d live", live))
	}
	line := "sub-agents: " + strings.Join(parts, " · ")
	if len(bad) > 0 {
		line += " — " + strings.Join(bad, ", ")
	}
	return line
}

// closeTurn renders finalized markdown for one assistant turn: each reply
// segment goes through glamour individually (cached on the item, re-rendered
// only on resize), reasoning folds into msg.thinking, and reasoning blocks
// the renderer auto-opened for the live stream collapse here (the WebUI's
// accordion rule): the next turn starts with history folded, and only blocks
// the user opened themselves stay open. Shared by finalize() and the
// session-replay flush.
// msgHasTimelineReplies reports whether msg carries reply segments whose
// joined prose covers msg.content (true for all live/replayed turns, false
// for hand-built messages without timeline items).
func msgHasTimelineReplies(msg message) bool {
	has := false
	for _, it := range msg.items {
		if it.reply {
			has = true
			break
		}
	}
	return has
}

func (m *Model) closeTurn(msg *message) {
	msg.streaming = false
	var thoughts []string
	hasReplies := false
	for j := range msg.items {
		it := &msg.items[j]
		if len(it.textBuf) > 0 {
			if len(it.textBuf) == len(it.text) {
				// Freeze to an exact-sized string so finalized turns drop spare capacity.
				it.text = string(it.textBuf)
			}
			it.textBuf = nil
		}
		switch {
		case it.thinking:
			thoughts = append(thoughts, it.text)
			if !it.started.IsZero() && it.dur == 0 {
				it.dur = time.Since(it.started)
			}
			it.open = false
		case it.reply:
			hasReplies = true
			if it.rendered == "" || it.renderedLen != len(it.text) {
				it.rendered = m.render(it.text)
				it.renderedLen = len(it.text)
			}
		}
	}
	if len(msg.contentBuf) > 0 {
		if len(msg.contentBuf) == len(msg.content) {
			msg.content = string(msg.contentBuf)
		}
		msg.contentBuf = nil
	}
	// Keep the turn's reasoning concatenated on the message for
	// compatibility; the timeline (items) drives the actual rendering.
	msg.thinking = strings.Join(thoughts, "\n")
	if !hasReplies {
		msg.rendered = m.render(msg.content)
	} else {
		msg.rendered = ""
	}
}

// addNote appends an alert-tier notice (errors, warnings, disconnects) that
// dwells for alertTTL before fading — long enough to read, bounded like
// every notice in the strip.
func (m *Model) addNote(s string) {
	m.pushNote(s, time.Now().Add(alertTTL))
}

// addTransientNote appends an info trace that fades after noticeTTL. This
// is the ENGINE path (skill loads, memory merges, sub-agent frames): the
// verbosity dial gates it, because quiet means "engine chatter off".
// Operator-originated feedback goes through transientNoteCmd, which always
// shows — your own actions must answer in every dial state.
func (m *Model) addTransientNote(s string) {
	if m.verbosity == verbosityQuiet {
		return
	}
	m.pushNote(collapse(s), time.Now().Add(noticeTTL))
}

// transientNoteCmd adds a transient note and returns the sweep cmd. Every
// caller outside handleEvent must batch this cmd or the note only fades on
// the next unrelated render. This is the OPERATOR path — commands, staging,
// navigation, toggles — so it bypasses the quiet gate: your own actions
// must answer in every dial state. Engine chatter goes through
// addTransientNote, which quiet suppresses.
func (m *Model) transientNoteCmd(s string) tea.Cmd {
	m.pushNote(s, time.Now().Add(noticeTTL))
	return m.noticeSweep()
}

func (m *Model) pushNote(s string, exp time.Time) {
	// Provider errors routinely embed full 4xx bodies — cap the size so one
	// verbose notice cannot flood the transcript tail (count caps below).
	// Tier rides the deadline: alert dwell ⇒ alert tier (errors,
	// disconnects) outranking newer transients in the one-line pick. The
	// threshold sits between noticeTTL and alertTTL so scheduling jitter
	// cannot misfile either tier.
	alert := time.Until(exp) > noticeTTL
	m.notices = append(m.notices, truncate(sanitize(s), 400))
	m.noticeExp = append(m.noticeExp, exp)
	m.noticeAlert = append(m.noticeAlert, alert)
	if len(m.notices) > 6 {
		m.notices = m.notices[len(m.notices)-6:]
		m.noticeExp = m.noticeExp[len(m.noticeExp)-6:]
		m.noticeAlert = m.noticeAlert[len(m.noticeAlert)-6:]
	}
	m.syncPinnedLayout()
}

// pruneNotices drops transient notices whose expiry has passed.
func (m *Model) pruneNotices(now time.Time) {
	kept := m.notices[:0]
	keptExp := m.noticeExp[:0]
	keptAlert := m.noticeAlert[:0]
	for i, n := range m.notices {
		if exp := m.noticeExp[i]; exp.IsZero() || now.Before(exp) {
			kept = append(kept, n)
			keptExp = append(keptExp, exp)
			keptAlert = append(keptAlert, m.noticeAlert[i])
		}
	}
	m.notices = kept
	m.noticeExp = keptExp
	m.noticeAlert = keptAlert
	m.syncPinnedLayout()
}

// noticeSweep schedules the next expiry sweep at the earliest pending
// notice expiry; nil when the strip has nothing pending. The tick handler
// prunes and re-arms, so expired notes disappear even on an idle TUI and
// the timer chain stops itself once the strip is clean.
func (m *Model) noticeSweep() tea.Cmd {
	var earliest time.Time
	for _, exp := range m.noticeExp {
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	if earliest.IsZero() {
		return nil
	}
	d := time.Until(earliest)
	if d < 0 {
		d = 0
	}
	return tea.Tick(d, func(time.Time) tea.Msg {
		return noticeExpireMsg{}
	})
}

// argPreview extracts a short, human-friendly summary from a tool's JSON args.
func argPreview(data string) string {
	data = strings.TrimSpace(data)
	if data == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return truncate(collapse(data), 72)
	}
	for _, key := range []string{
		"command", "cmd", "path", "file", "pattern", "query", "url",
		"prompt", "task", "description", "instruction",
	} {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return truncate(collapse(s), 72)
			}
		}
	}
	parts := make([]string, 0, len(m))
	for _, v := range m {
		if s, ok := v.(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	return truncate(collapse(strings.Join(parts, " ")), 72)
}

// toolResultPreview preserves retired results as generic data while supported
// tools keep normal envelope decoding. Every path sanitizes and bounds output.
func toolResultPreview(name, data string) string {
	if retiredTool(name) {
		return boundedResultPreview(foldUntrustedWrappers(data))
	}
	return resultPreview(data)
}

// resultPreview sanitizes normalized output and caps it so the transcript does
// not retain the unbounded output of a chatty tool.
func resultPreview(data string) string {
	return boundedResultPreview(normalizeToolResult(data))
}

func boundedResultPreview(data string) string {
	s := sanitize(data)
	const byteLimit = 128 * 1024
	if len(s) > byteLimit {
		cut := byteLimit
		for cut > 0 && (s[cut]&0xc0) == 0x80 {
			cut--
		}
		s = s[:cut] + "\n… output preview limited to 128 KiB"
	}
	lines := strings.Split(s, "\n")
	const cap = 200
	if len(lines) > cap {
		lines = append(lines[:cap], "… more output omitted from preview")
	}
	return strings.Join(lines, "\n")
}

// isSubagent reports whether a tool name denotes a sub-agent delegation. The
// substrings mirror toolGlyph / toolProgress so the three stay consistent.
func isSubagent(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "delegate") ||
		strings.Contains(n, "subagent") ||
		strings.Contains(n, "task")
}

// looksLikeError reports whether a tool result reads as a failure. It is
// deliberately conservative — keyed off leading error tokens and a couple of
// unambiguous shell phrases — so ordinary output that merely mentions "error"
// is not tinted red.
func looksLikeError(s string) bool {
	t := strings.ToLower(strings.TrimSpace(s))
	switch {
	case strings.HasPrefix(t, "error"),
		strings.HasPrefix(t, "fatal"),
		strings.HasPrefix(t, "panic:"),
		strings.HasPrefix(t, "traceback"),
		strings.HasPrefix(t, "exception"),
		strings.HasPrefix(t, "exit status"):
		return true
	}
	return strings.Contains(t, "command not found") ||
		strings.Contains(t, "no such file or directory")
}

// attachSubLog nests a sub-agent activity line under the most recent
// sub-agent step in message i, reporting whether one was found. The log
// mutates in place — newest line first (DESC), capped at maxSubLogs with the
// oldest rolling off — so a long-running agent's card always shows its
// latest activity rather than freezing on its first frames.
func (m *Model) attachSubLog(i int, line string) bool {
	const maxSubLogs = 8
	steps := m.msgs[i].steps
	for j := len(steps) - 1; j >= 0; j-- {
		if !steps[j].subagent {
			continue
		}
		steps[j].logs = append([]string{sanitize(line)}, steps[j].logs...)
		if len(steps[j].logs) > maxSubLogs {
			steps[j].logs = steps[j].logs[:maxSubLogs]
		}
		return true
	}
	return false
}

// maxThinkingLen caps the rendered "thinking…" excerpt so a verbose reasoning
// block does not push the transcript off-screen. The full text stays stored on
// the turn item; expandAll renders it whole (for finalized turns).
const maxThinkingLen = 240

// capThinkingText trims s to its first n runes, backing off to the last
// whitespace so the visible excerpt does not stop mid-word. Showing the head
// orients the reader at the thought's beginning, not its end.
func capThinkingText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	r = r[:n]
	for i := len(r) - 1; i >= 0; i-- {
		if unicode.IsSpace(r[i]) {
			r = r[:i]
			break
		}
	}
	return string(r)
}

func collapse(s string) string {
	return strings.Join(strings.Fields(sanitize(s)), " ")
}

// collapseResources strips control bytes from /api/resources rows before
// they land in the @-popup or the composer.
func collapseResources(items []client.Resource) []client.Resource {
	if items == nil {
		return nil
	}
	out := make([]client.Resource, len(items))
	for i, it := range items {
		it.ID = collapse(it.ID)
		it.Type = collapse(it.Type)
		it.Label = collapse(it.Label)
		it.Detail = collapse(it.Detail)
		out[i] = it
	}
	return out
}

// stripToolResultFrame unwraps the delimiter frame odek adds around persisted
// tool results (a "┌── TOOL RESULT: …" header line and a matching
// "└── END TOOL RESULT: …" footer) for prompt-injection safety, returning the
// raw inner output. Live tool_result events carry the unframed output, so
// resume strips the frame to render both identically. Unframed input is
// returned unchanged.
func stripToolResultFrame(s string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if len(lines) >= 3 &&
		strings.HasPrefix(lines[0], "┌── TOOL RESULT:") &&
		strings.HasPrefix(lines[len(lines)-1], "└── END TOOL RESULT:") {
		return strings.Join(lines[1:len(lines)-1], "\n")
	}
	return s
}
