package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"h2/internal/session/agent/monitor"
	"h2/internal/session/agent/shared/debugenv"
)

// EventHandler parses Codex OTEL payloads and emits AgentEvents.
// Codex emits high-level codex.* events as OTEL logs via /v1/logs.
// We also keep /v1/traces parsing for backwards compatibility/debugging.
type EventHandler struct {
	events    chan<- monitor.AgentEvent
	debugPath string
	debugMu   sync.Mutex
	debugFile *os.File

	tokenMu          sync.Mutex
	hasTokenBase     bool
	lastInputTokens  int64
	lastCachedTokens int64

	stateMu         sync.Mutex
	currentState    monitor.State
	currentSubState monitor.SubState
	// promptSubmitted records whether a user prompt has been sent since this
	// launch. Codex makes model requests of its own at startup (e.g. a
	// websocket prewarm), and a usage limit rejecting one of those is not a
	// failed message: reporting it would auto-rotate an agent off a profile
	// the user deliberately put it on (`h2 session rotate --force`) before
	// the user ever tried to use it.
	promptSubmitted bool

	idleMu    sync.Mutex
	idleTimer *time.Timer
	idleSeq   uint64

	interruptMu             sync.Mutex
	suppressActiveUntilTime time.Time

	// onConversationStarted is called when conversation.id is discovered.
	// The harness uses this to discover the native session log path and returns
	// whether the conversation is the top-level TUI conversation. Codex
	// sub-agents inherit the OTEL exporter, so their events reach this handler
	// too and must not be emitted as h2 session starts.
	onConversationStarted func(conversationID string) bool
}

var codexIdleDebounceDelay = 200 * time.Millisecond
var codexInterruptSuppressDelay = 500 * time.Millisecond

// NewEventHandler creates a parser that emits events on the given channel.
func NewEventHandler(events chan<- monitor.AgentEvent) *EventHandler {
	return &EventHandler{
		events:          events,
		currentState:    monitor.StateInitialized,
		currentSubState: monitor.SubStateNone,
	}
}

// SetOnConversationStarted registers a callback invoked when Codex reports a
// conversation ID. The callback returns true only for the top-level TUI
// conversation; false suppresses sub-agent session-start events.
func (p *EventHandler) SetOnConversationStarted(fn func(conversationID string) bool) {
	p.onConversationStarted = fn
}

// ConfigureDebug sets the debug log path and eagerly initializes the file.
func (p *EventHandler) ConfigureDebug(path string) {
	p.debugMu.Lock()
	defer p.debugMu.Unlock()
	if !debugenv.OtelDebugLoggingEnabled() {
		p.debugPath = ""
		return
	}
	p.debugPath = path
	p.ensureDebugFile()
	if p.debugFile != nil {
		_, _ = p.debugFile.WriteString(time.Now().Format(time.RFC3339Nano) + " " + fmt.Sprintf("startup parser=codex_otel path=%s pid=%d", path, os.Getpid()) + "\n")
	}
}

// OnTraces is the callback for /v1/traces payloads from the OTEL server.
func (p *EventHandler) OnTraces(body []byte) {
	p.debugf("received /v1/traces payload bytes=%d", len(body))

	var payload otelTracesPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		p.debugf("invalid json: %v body=%q", err, truncate(body, 600))
		return
	}

	spanCount, emittedCount, unknown := p.processTraces(payload)
	if spanCount == 0 {
		p.debugf("parsed payload but found zero spans")
		return
	}
	if len(unknown) > 0 {
		p.debugf("processed spans=%d emitted=%d unknown_spans=%s", spanCount, emittedCount, strings.Join(unknown, ","))
		return
	}
	p.debugf("processed spans=%d emitted=%d", spanCount, emittedCount)
}

// OnLogs is the callback for /v1/logs payloads from the OTEL server.
func (p *EventHandler) OnLogs(body []byte) {
	p.debugf("received /v1/logs payload bytes=%d", len(body))

	var payload otelLogsPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		p.debugf("invalid json logs: %v body=%q", err, truncate(body, 600))
		return
	}

	recordCount, emittedCount, unknown := p.processLogs(payload)
	if recordCount == 0 {
		p.debugf("parsed logs payload but found zero log records")
		return
	}
	if len(unknown) > 0 {
		p.debugf("processed log_records=%d emitted=%d unknown_events=%s", recordCount, emittedCount, strings.Join(unknown, ","))
		return
	}
	p.debugf("processed log_records=%d emitted=%d", recordCount, emittedCount)
}

// OnMetricsRaw records that /v1/metrics was hit for Codex OTEL debugging.
func (p *EventHandler) OnMetricsRaw(body []byte) {
	p.debugf("received /v1/metrics payload bytes=%d", len(body))
}

// OnSessionLogLine parses one Codex rollout JSONL line and emits an
// EventAgentMessage for each assistant message. OTEL telemetry carries no
// message text, so the rollout log is the only source of full assistant
// content for peek.
func (p *EventHandler) OnSessionLogLine(line []byte) {
	if ev, ok := parseCodexSessionLine(line); ok {
		if ev.Type == monitor.EventServerErrorInfo {
			// A transient HTTP 429 may still be retried by Codex. Only its
			// terminal task_complete error proves the agent has stopped.
			p.cancelPendingIdle()
			err := ev.Data.(monitor.ServerErrorData)
			switch err.StatusCode {
			case "429":
				p.emitStateChange(ev.Timestamp, monitor.StateIdle, monitor.SubStateUsageLimit)
				p.emit(monitor.AgentEvent{Type: monitor.EventUsageLimitInfo, Timestamp: ev.Timestamp,
					Data: monitor.UsageLimitData{Message: err.Message}})
				return
			case "401":
				p.emitStateChange(ev.Timestamp, monitor.StateIdle, monitor.SubStateAuthError)
				p.emit(monitor.AgentEvent{Type: monitor.EventAuthErrorInfo, Timestamp: ev.Timestamp,
					Data: monitor.AuthErrorData{Message: err.Message}})
				return
			default:
				p.emitStateChange(ev.Timestamp, monitor.StateIdle, monitor.SubStateServerError)
			}
		}
		p.emit(ev)
	}
}

func (p *EventHandler) processTraces(payload otelTracesPayload) (spanCount int, emittedCount int, unknown []string) {
	now := time.Now()
	unknownSet := make(map[string]struct{})
	for _, rs := range payload.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, span := range ss.Spans {
				spanCount++
				res := p.processEvent(span.Name, span.Attributes, now)
				emittedCount += res.emitted
				if !res.recognized {
					unknownSet[span.Name] = struct{}{}
				}
			}
		}
	}
	for name := range unknownSet {
		unknown = append(unknown, name)
	}
	return spanCount, emittedCount, unknown
}

func (p *EventHandler) processLogs(payload otelLogsPayload) (recordCount int, emittedCount int, unknown []string) {
	now := time.Now()
	unknownSet := make(map[string]struct{})
	for ri, rl := range payload.ResourceLogs {
		for si, sl := range rl.ScopeLogs {
			for li, rec := range sl.LogRecords {
				recordCount++
				eventName := getAttr(rec.Attributes, "event.name")
				p.debugf("log_record resource=%d scope=%d index=%d event.name=%q attrs={%s}", ri, si, li, eventName, formatAttrs(rec.Attributes))
				res := p.processEvent(eventName, rec.Attributes, now)
				emittedCount += res.emitted
				if !res.recognized {
					if eventName == "" {
						eventName = "(missing event.name)"
					}
					unknownSet[eventName] = struct{}{}
				}
			}
		}
	}
	for name := range unknownSet {
		unknown = append(unknown, name)
	}
	return recordCount, emittedCount, unknown
}

type spanProcessResult struct {
	recognized bool
	emitted    int
}

func (p *EventHandler) processEvent(name string, attrs []otelAttribute, ts time.Time) spanProcessResult {
	switch name {
	case "codex.conversation_starts":
		convID := getAttr(attrs, "conversation.id")
		model := getAttr(attrs, "model")
		// Call onConversationStarted BEFORE emitting the SessionStarted event
		// so that NativeLogPathSuffix is set on the RC before the daemon's
		// OnSessionStarted callback writes it to disk.
		if p.onConversationStarted != nil && convID != "" && !p.onConversationStarted(convID) {
			p.debugf("span=codex.conversation_starts conversation.id=%q ignored_non_root=true", convID)
			return spanProcessResult{recognized: true}
		}
		p.cancelPendingIdle()
		p.resetTokenBaselines()
		p.emit(monitor.AgentEvent{
			Type:      monitor.EventSessionStarted,
			Timestamp: ts,
			Data: monitor.SessionStartedData{
				SessionID: convID,
				Model:     model,
			},
		})
		p.emitStateChange(ts, monitor.StateIdle, monitor.SubStateNone)
		p.debugf("span=codex.conversation_starts conversation.id=%q model=%q", convID, model)
		return spanProcessResult{recognized: true, emitted: 2}

	case "codex.user_prompt":
		p.cancelPendingIdle()
		p.markPromptSubmitted()
		p.emit(monitor.AgentEvent{
			Type:      monitor.EventUserPrompt,
			Timestamp: ts,
		})
		// Don't flip to Active/Thinking if we're in usage limit — the agent
		// can't actually do anything until the limit resets. Avoid a brief
		// misleading Active flash before the next 429 puts us back.
		if !p.isUsageLimited() {
			p.emitStateChange(ts, monitor.StateActive, monitor.SubStateThinking)
			p.debugf("span=codex.user_prompt")
			return spanProcessResult{recognized: true, emitted: 2}
		}
		p.debugf("span=codex.user_prompt (usage_limit, skipped state change)")
		return spanProcessResult{recognized: true, emitted: 1}

	case "codex.sse_event":
		eventKind := getAttr(attrs, "event.kind")
		if eventKind == "response.created" {
			if p.shouldSuppressActiveTransitions(ts) {
				p.debugf("span=codex.sse_event event.kind=%q (suppressed after interrupt)", eventKind)
				return spanProcessResult{recognized: true}
			}
			p.cancelPendingIdle()
			p.emitStateChange(ts, monitor.StateActive, monitor.SubStateThinking)
			p.debugf("span=codex.sse_event event.kind=%q", eventKind)
			return spanProcessResult{recognized: true, emitted: 1}
		}
		if eventKind != "response.completed" {
			p.debugf("span=codex.sse_event event.kind=%q (ignored)", eventKind)
			return spanProcessResult{recognized: true}
		}
		input := getIntAttr(attrs, "input_token_count")
		output := getIntAttr(attrs, "output_token_count")
		cached := getIntAttr(attrs, "cached_token_count")
		if input > 0 || output > 0 {
			deltaInput, deltaCached := p.deltaInputAndCached(input, cached)
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventTurnCompleted,
				Timestamp: ts,
				Data: monitor.TurnCompletedData{
					InputTokens:  deltaInput,
					OutputTokens: output,
					CachedTokens: deltaCached,
				},
			})
			if p.shouldScheduleIdleAfterCompletion() {
				p.schedulePendingIdle()
			}
			p.debugf("span=codex.sse_event completed input=%d output=%d cached=%d delta_input=%d delta_cached=%d", input, output, cached, deltaInput, deltaCached)
			return spanProcessResult{recognized: true, emitted: 1}
		}
		// Zero tokens with an error.message containing usage limit text
		// means the request was rejected due to rate limiting. This is
		// the primary path for Codex websocket-based rate limit errors.
		errMsg := getAttr(attrs, "error.message")
		if errMsg != "" && isUsageLimitError(errMsg) {
			resetsAt := parseCodexResetsAtHuman(errMsg, ts)
			if resetsAt.IsZero() {
				resetsAt = parseCodexResetsAt(errMsg, ts)
			}
			p.debugf("span=codex.sse_event usage_limit error=%q resets_at=%v", errMsg, resetsAt)
			return p.reportUsageLimit(ts, resetsAt, errMsg)
		}
		p.debugf("span=codex.sse_event completed but zero tokens (ignored)")
		return spanProcessResult{recognized: true}

	case "codex.tool_result":
		toolName := getAttr(attrs, "tool_name")
		callID := getAttr(attrs, "call_id")
		durationMs := getIntAttr(attrs, "duration_ms")
		success := getAttr(attrs, "success") != "false"
		if toolName != "" {
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventToolCompleted,
				Timestamp: ts,
				Data: monitor.ToolCompletedData{
					ToolName:   toolName,
					CallID:     callID,
					DurationMs: durationMs,
					Success:    success,
				},
			})
			// Transition back to Active/Thinking so that a subsequent
			// response.completed can schedule the idle debounce. Without
			// this, shouldScheduleIdleAfterCompletion() still sees ToolUse
			// and the agent gets stuck in "active tool_use" permanently.
			p.emitStateChange(ts, monitor.StateActive, monitor.SubStateThinking)
			p.debugf("span=codex.tool_result tool=%q call_id=%q duration_ms=%d success=%t", toolName, callID, durationMs, success)
			return spanProcessResult{recognized: true, emitted: 2}
		}
		p.debugf("span=codex.tool_result missing tool_name")
		return spanProcessResult{recognized: true}

	case "codex.api_request":
		statusCode := getAttr(attrs, "http.response.status_code")
		errMsg := getAttr(attrs, "error.message")
		p.debugf("span=codex.api_request status=%s error=%q", statusCode, errMsg)
		if statusCode == "429" && strings.Contains(errMsg, "usage_limit_reached") {
			return p.reportUsageLimit(ts, parseCodexResetsAt(errMsg, ts), errMsg)
		}
		if statusCode == "401" {
			p.cancelPendingIdle()
			p.emitStateChange(ts, monitor.StateIdle, monitor.SubStateAuthError)
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventAuthErrorInfo,
				Timestamp: ts,
				Data:      monitor.AuthErrorData{Message: errMsg},
			})
			return spanProcessResult{recognized: true, emitted: 2}
		}
		if len(statusCode) > 0 && statusCode[0] == '5' {
			p.cancelPendingIdle()
			p.emitStateChange(ts, monitor.StateIdle, monitor.SubStateServerError)
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventServerErrorInfo,
				Timestamp: ts,
				Data:      monitor.ServerErrorData{StatusCode: statusCode, Message: errMsg},
			})
			return spanProcessResult{recognized: true, emitted: 2}
		}
		return spanProcessResult{recognized: true}

	case "codex.tool_decision":
		decision := getAttr(attrs, "decision")
		if decision == "approved" {
			if p.shouldSuppressActiveTransitions(ts) {
				p.debugf("span=codex.tool_decision decision=approved (suppressed after interrupt)")
				return spanProcessResult{recognized: true}
			}
			p.cancelPendingIdle()
			toolName := getAttr(attrs, "tool_name")
			callID := getAttr(attrs, "call_id")
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventToolStarted,
				Timestamp: ts,
				Data: monitor.ToolStartedData{
					ToolName: toolName,
					CallID:   callID,
				},
			})
			p.emitStateChange(ts, monitor.StateActive, monitor.SubStateToolUse)
			p.debugf("span=codex.tool_decision decision=approved tool=%q call_id=%q", toolName, callID)
			return spanProcessResult{recognized: true, emitted: 2}
		}
		if decision == "ask_user" {
			if p.shouldSuppressActiveTransitions(ts) {
				p.debugf("span=codex.tool_decision decision=ask_user (suppressed after interrupt)")
				return spanProcessResult{recognized: true}
			}
			p.cancelPendingIdle()
			toolName := getAttr(attrs, "tool_name")
			callID := getAttr(attrs, "call_id")
			p.emit(monitor.AgentEvent{
				Type:      monitor.EventApprovalRequested,
				Timestamp: ts,
				Data: monitor.ApprovalRequestedData{
					ToolName: toolName,
					CallID:   callID,
				},
			})
			p.emitStateChange(ts, monitor.StateActive, monitor.SubStateBlockedOnPermission)
			p.debugf("span=codex.tool_decision decision=ask_user tool=%q call_id=%q", toolName, callID)
			return spanProcessResult{recognized: true, emitted: 2}
		}
		p.debugf("span=codex.tool_decision decision=%q (ignored)", decision)
		return spanProcessResult{recognized: true}
	}
	p.debugf("event=%q (unknown)", name)
	return spanProcessResult{}
}

// SignalInterrupt updates internal Codex parser state so in-flight OTEL events
// from the interrupted turn don't immediately flip state back to active.
func (p *EventHandler) OnInterrupt() {
	p.cancelPendingIdle()
	p.emitStateChange(time.Now(), monitor.StateIdle, monitor.SubStateNone)
	p.interruptMu.Lock()
	p.suppressActiveUntilTime = time.Now().Add(codexInterruptSuppressDelay)
	p.interruptMu.Unlock()
}

func (p *EventHandler) shouldSuppressActiveTransitions(now time.Time) bool {
	p.interruptMu.Lock()
	defer p.interruptMu.Unlock()
	if p.suppressActiveUntilTime.IsZero() {
		return false
	}
	if now.Before(p.suppressActiveUntilTime) {
		return true
	}
	p.suppressActiveUntilTime = time.Time{}
	return false
}

func formatAttrs(attrs []otelAttribute) string {
	if len(attrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		parts = append(parts, fmt.Sprintf("%s=%q", a.Key, attrValueString(a.Value)))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func attrValueString(v otelAttrValue) string {
	if len(v.IntValue) > 0 {
		s := string(v.IntValue)
		if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			s = s[1 : len(s)-1]
		}
		return s
	}
	return v.StringValue
}

func (p *EventHandler) resetTokenBaselines() {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()
	p.hasTokenBase = false
	p.lastInputTokens = 0
	p.lastCachedTokens = 0
}

func (p *EventHandler) emitStateChange(ts time.Time, state monitor.State, subState monitor.SubState) {
	p.setState(state, subState)
	p.emit(monitor.AgentEvent{
		Type:      monitor.EventStateChange,
		Timestamp: ts,
		Data: monitor.StateChangeData{
			State:    state,
			SubState: subState,
		},
	})
}

func (p *EventHandler) setState(state monitor.State, subState monitor.SubState) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.currentState = state
	p.currentSubState = subState
}

// reportUsageLimit moves to Idle/UsageLimit and emits EventUsageLimitInfo,
// which records the profile's rate limit and fires auto-rotation. It does
// nothing until a user prompt has been submitted: only a message that failed
// on the limit counts, never a request Codex made on its own at startup.
func (p *EventHandler) reportUsageLimit(ts time.Time, resetsAt time.Time, errMsg string) spanProcessResult {
	if !p.hasPromptSubmitted() {
		p.debugf("usage_limit before any user prompt (ignored) error=%q", errMsg)
		return spanProcessResult{recognized: true}
	}
	p.cancelPendingIdle()
	p.emitStateChange(ts, monitor.StateIdle, monitor.SubStateUsageLimit)
	p.emit(monitor.AgentEvent{
		Type:      monitor.EventUsageLimitInfo,
		Timestamp: ts,
		Data:      monitor.UsageLimitData{ResetsAt: resetsAt, Message: errMsg},
	})
	return spanProcessResult{recognized: true, emitted: 2}
}

func (p *EventHandler) markPromptSubmitted() {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.promptSubmitted = true
}

func (p *EventHandler) hasPromptSubmitted() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.promptSubmitted
}

func (p *EventHandler) isUsageLimited() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.currentSubState == monitor.SubStateUsageLimit
}

func (p *EventHandler) shouldScheduleIdleAfterCompletion() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.currentState == monitor.StateActive && p.currentSubState != monitor.SubStateToolUse
}

func (p *EventHandler) schedulePendingIdle() {
	p.idleMu.Lock()
	defer p.idleMu.Unlock()

	p.idleSeq++
	seq := p.idleSeq
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	p.idleTimer = time.AfterFunc(codexIdleDebounceDelay, func() {
		p.idleMu.Lock()
		if seq != p.idleSeq {
			p.idleMu.Unlock()
			return
		}
		p.idleMu.Unlock()

		p.stateMu.Lock()
		state := p.currentState
		sub := p.currentSubState
		p.stateMu.Unlock()
		if state == monitor.StateActive && sub != monitor.SubStateToolUse {
			p.emitStateChange(time.Now(), monitor.StateIdle, monitor.SubStateNone)
		}
	})
}

func (p *EventHandler) cancelPendingIdle() {
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	p.idleSeq++
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
}

func (p *EventHandler) deltaInputAndCached(input, cached int64) (int64, int64) {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()

	if !p.hasTokenBase {
		p.hasTokenBase = true
		p.lastInputTokens = input
		p.lastCachedTokens = cached
		return input, cached
	}

	deltaInput := input - p.lastInputTokens
	deltaCached := cached - p.lastCachedTokens
	if deltaInput < 0 {
		deltaInput = input
	}
	if deltaCached < 0 {
		deltaCached = cached
	}

	p.lastInputTokens = input
	p.lastCachedTokens = cached
	return deltaInput, deltaCached
}

func (p *EventHandler) emit(ev monitor.AgentEvent) {
	p.debugf("emit type=%s", ev.Type.String())
	select {
	case p.events <- ev:
	default:
		// Drop event if channel is full.
		p.debugf("drop type=%s reason=events_channel_full", ev.Type.String())
	}
}

// --- OTEL trace JSON types (local to avoid circular imports) ---

type otelTracesPayload struct {
	ResourceSpans []otelResourceSpans `json:"resourceSpans"`
}

type otelResourceSpans struct {
	ScopeSpans []otelScopeSpans `json:"scopeSpans"`
}

type otelScopeSpans struct {
	Spans []otelSpan `json:"spans"`
}

type otelSpan struct {
	Name       string          `json:"name"`
	Attributes []otelAttribute `json:"attributes"`
}

type otelLogsPayload struct {
	ResourceLogs []otelResourceLogs `json:"resourceLogs"`
}

type otelResourceLogs struct {
	ScopeLogs []otelScopeLogs `json:"scopeLogs"`
}

type otelScopeLogs struct {
	LogRecords []otelLogRecord `json:"logRecords"`
}

type otelLogRecord struct {
	Attributes []otelAttribute `json:"attributes"`
}

type otelAttribute struct {
	Key   string        `json:"key"`
	Value otelAttrValue `json:"value"`
}

type otelAttrValue struct {
	StringValue string          `json:"stringValue,omitempty"`
	IntValue    json.RawMessage `json:"intValue,omitempty"`
}

// --- Codex rollout session log parsing ---

// codexRolloutLine is the outer envelope of a Codex rollout JSONL line.
type codexRolloutLine struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// codexAgentMessagePayload is the payload of an event_msg/agent_message line.
// Codex records assistant text twice per message — as a nested response_item
// (role=assistant, output_text blocks) and as this flat event_msg. We parse
// only this form so each message emits a single EventAgentMessage.
type codexAgentMessagePayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Phase   string `json:"phase"`
}

// parseCodexSessionLine parses one rollout JSONL line into an EventAgentMessage
// if it is an assistant message. Both commentary (interstitial) and
// final_answer phases are emitted — they are all visible assistant text.
func parseCodexSessionLine(line []byte) (monitor.AgentEvent, bool) {
	var entry codexRolloutLine
	if err := json.Unmarshal(line, &entry); err != nil {
		return monitor.AgentEvent{}, false
	}
	if entry.Type != "event_msg" || len(entry.Payload) == 0 {
		return monitor.AgentEvent{}, false
	}
	var pl struct {
		codexAgentMessagePayload
		Error *struct {
			Message string          `json:"message"`
			Info    json.RawMessage `json:"codex_error_info"`
		} `json:"error"`
	}
	if err := json.Unmarshal(entry.Payload, &pl); err != nil {
		return monitor.AgentEvent{}, false
	}
	if pl.Type == "task_complete" && pl.Error != nil && pl.Error.Message != "" {
		var info struct {
			FailedAttempts struct {
				StatusCode int `json:"http_status_code"`
			} `json:"response_too_many_failed_attempts"`
		}
		_ = json.Unmarshal(pl.Error.Info, &info)
		status := ""
		if info.FailedAttempts.StatusCode != 0 {
			status = strconv.Itoa(info.FailedAttempts.StatusCode)
		}
		return monitor.AgentEvent{Type: monitor.EventServerErrorInfo, Timestamp: time.Now(),
			Data: monitor.ServerErrorData{StatusCode: status, Message: pl.Error.Message}}, true
	}
	if pl.Type != "agent_message" || pl.Message == "" {
		return monitor.AgentEvent{}, false
	}
	return monitor.AgentEvent{
		Type:      monitor.EventAgentMessage,
		Timestamp: time.Now(),
		Data:      monitor.AgentMessageData{Content: pl.Message},
	}, true
}

// reResetsInSeconds extracts the "resets_in_seconds" value from a Codex
// usage limit error message. The error body is JSON embedded in the HTTP
// error text with escaped quotes, e.g.:
// http 429 Too Many Requests: Some("{\"error\":{...\"resets_in_seconds\":112523}}")
var reResetsInSeconds = regexp.MustCompile(`\\?"resets_in_seconds\\?"\s*:\s*(\d+)`)

// parseCodexResetsAt extracts the reset time from a Codex usage limit error
// message. Falls back to zero time if the field is not found.
func parseCodexResetsAt(errMsg string, now time.Time) time.Time {
	m := reResetsInSeconds.FindStringSubmatch(errMsg)
	if m == nil {
		return time.Time{}
	}
	secs, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return time.Time{}
	}
	return now.Add(time.Duration(secs) * time.Second)
}

// isUsageLimitError returns true if the error message indicates a usage limit.
func isUsageLimitError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "session limit") ||
		strings.Contains(lower, "usage_limit_reached")
}

// reHumanResetsAt matches "try again at <date>" in Codex usage limit messages.
// Example: "try again at Mar 25th, 2026 12:45 PM."
var reHumanResetsAt = regexp.MustCompile(`(?i)try again at\s+([A-Za-z]+)\s+(\d+)(?:st|nd|rd|th)?,?\s+(\d{4})\s+(\d{1,2}:\d{2}\s*[APap][Mm])`)

// reTimeOnlyResetsAt matches "try again at <time>" without a date.
// Example: "try again at 11:40 PM."
var reTimeOnlyResetsAt = regexp.MustCompile(`(?i)try again at\s+(\d{1,2}:\d{2}\s*[APap][Mm])`)

// parseCodexResetsAtHuman extracts the reset time from a human-readable Codex
// usage limit message. Supports two formats:
//   - Full date+time: "try again at Mar 25th, 2026 12:45 PM."
//   - Time only:      "try again at 11:40 PM."
//
// For time-only, assumes today; if the time has already passed, assumes tomorrow.
func parseCodexResetsAtHuman(errMsg string, now time.Time) time.Time {
	// Try full date+time first.
	if m := reHumanResetsAt.FindStringSubmatch(errMsg); m != nil {
		// m[1]=month, m[2]=day, m[3]=year, m[4]=time
		dateStr := fmt.Sprintf("%s %s, %s %s", m[1], m[2], m[3], strings.TrimSpace(m[4]))
		t, err := time.ParseInLocation("Jan 2, 2006 3:04 PM", dateStr, now.Location())
		if err == nil {
			return t
		}
	}

	// Try time-only format.
	if m := reTimeOnlyResetsAt.FindStringSubmatch(errMsg); m != nil {
		timeStr := strings.TrimSpace(m[1])
		ref := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		t, err := time.ParseInLocation("3:04 PM", timeStr, now.Location())
		if err == nil {
			result := ref.Add(time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute)
			if result.Before(now) {
				result = result.Add(24 * time.Hour)
			}
			return result
		}
	}

	return time.Time{}
}

// --- Attribute extraction helpers ---

func getAttr(attrs []otelAttribute, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			return attrValueString(a.Value)
		}
	}
	return ""
}

func getIntAttr(attrs []otelAttribute, key string) int64 {
	for _, a := range attrs {
		if a.Key == key {
			if len(a.Value.IntValue) > 0 {
				s := string(a.Value.IntValue)
				if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
					s = s[1 : len(s)-1]
				}
				if v, err := strconv.ParseInt(s, 10, 64); err == nil {
					return v
				}
			}
			if a.Value.StringValue != "" {
				if v, err := strconv.ParseInt(a.Value.StringValue, 10, 64); err == nil {
					return v
				}
			}
		}
	}
	return 0
}

func (p *EventHandler) debugf(format string, args ...any) {
	if p.debugPath == "" {
		return
	}
	if !debugenv.OtelDebugLoggingEnabled() {
		return
	}

	p.debugMu.Lock()
	defer p.debugMu.Unlock()

	p.ensureDebugFile()
	if p.debugFile == nil {
		return
	}

	msg := fmt.Sprintf(format, args...)
	_, _ = p.debugFile.WriteString(time.Now().Format(time.RFC3339Nano) + " " + msg + "\n")
}

func (p *EventHandler) ensureDebugFile() {
	if p.debugFile != nil || p.debugPath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p.debugPath), 0o755)
	f, err := os.OpenFile(p.debugPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		p.debugFile = f
	}
}

func truncate(body []byte, n int) string {
	s := string(body)
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}
