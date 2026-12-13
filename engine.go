package debugagent

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"
)

// DebugEngine orchestrates the LLM ↔ Tool reasoning loop.
type DebugEngine struct {
	config            *AgentConfig
	llm               *LLMClient
	sessions          sync.Map // map[string]*ChatSession
	promptBuilder     *SystemPromptBuilder
	systemPrompt      string
	contextCompressor *ContextCompressor
}

var (
	engineOnce sync.Once
)

// NewDebugEngine creates a new engine with the given config.
func NewDebugEngine(config *AgentConfig) *DebugEngine {
	initInspectors()
	SetAllowMutating(config.AllowMutatingTools)
	if config.ToolTimeoutSeconds > 0 {
		SetToolTimeout(time.Duration(config.ToolTimeoutSeconds) * time.Second)
	}
	startMetricSampler(config.MetricsIntervalSeconds)
	warnIfUnauthenticated(config)
	engine := &DebugEngine{
		config:        config,
		llm:           NewLLMClient(config.LLM),
		promptBuilder: NewSystemPromptBuilder(),
	}
	engine.systemPrompt = engine.promptBuilder.Build()
	engine.contextCompressor = NewContextCompressor(
		engine.llm, config.LLM.Model, config.LLM.Temperature, config.LLM.ContextWindowTokens,
	)
	return engine
}

// warnIfUnauthenticated emits a one-line startup warning (stderr) when the agent
// is mounted without an API key: anyone who can reach the port can then drive
// the LLM and every diagnostic tool. This does not change behaviour — only the
// operator can decide whether the port is reachable.
var warnOnce sync.Once

func warnIfUnauthenticated(config *AgentConfig) {
	if config == nil || config.APIKey != "" {
		return
	}
	warnOnce.Do(func() {
		log.Printf("[debug-agent] WARNING: DEBUG_AGENT_API_KEY is not set - the agent UI and API are unauthenticated; " +
			"anyone who can reach this port can drive the LLM and diagnostic tools (safe on localhost only).")
	})
}

func (e *DebugEngine) getOrCreateSession(sessionID string) *ChatSession {
	if sessionID == "" {
		sessionID = "default"
	}
	if val, ok := e.sessions.Load(sessionID); ok {
		s := val.(*ChatSession)
		if e.sessionExpired(s) {
			// Idle beyond the TTL: drop the stale history and start over.
			s = e.newSession(sessionID)
			e.sessions.Store(sessionID, s)
		}
		return s
	}
	session := e.newSession(sessionID)
	e.sessions.Store(sessionID, session)
	e.evictOverflowSessions()
	return session
}

func (e *DebugEngine) newSession(sessionID string) *ChatSession {
	s := NewChatSession(sessionID)
	s.MaxHistory = e.config.MaxHistoryMessages
	return s
}

func (e *DebugEngine) sessionExpired(s *ChatSession) bool {
	ttl := e.config.SessionTTLSeconds
	return ttl > 0 && time.Since(s.LastActive()) > time.Duration(ttl)*time.Second
}

// evictOverflowSessions keeps the session table within MaxSessions by dropping
// the least-recently-active session. 0 disables the cap.
func (e *DebugEngine) evictOverflowSessions() {
	max := e.config.MaxSessions
	if max <= 0 {
		return
	}
	var count int
	var oldestID string
	var oldest time.Time
	e.sessions.Range(func(k, v any) bool {
		s, ok := v.(*ChatSession)
		id, idOK := k.(string)
		if !ok || !idOK {
			return true
		}
		count++
		active := s.LastActive()
		if oldestID == "" || active.Before(oldest) {
			oldestID, oldest = id, active
		}
		return true
	})
	if count > max {
		e.sessions.Delete(oldestID)
	}
}

// Chat processes a user message with streaming via the callback.
func (e *DebugEngine) Chat(userMessage string, sessionID string, cb ChatCallback) {
	session := e.getOrCreateSession(sessionID)
	session.AddMessage(chatMessage{Role: "user", Content: userMessage})
	e.runToolLoop(session, cb)
}

// ClearSession clears a session's history.
func (e *DebugEngine) ClearSession(sessionID string) {
	if session, ok := e.sessions.Load(sessionID); ok {
		session.(*ChatSession).Clear()
	}
}

func (e *DebugEngine) runToolLoop(session *ChatSession, cb ChatCallback) {
	maxRounds := e.config.LLM.MaxToolRounds
	emptyRetried := false // guard against infinite empty-response loop
	systemPrompt := e.systemPrompt
	if e.promptBuilder != nil {
		systemPrompt = e.promptBuilder.Build()
	}
	tools := AllSchemas()

	for round := 0; round < maxRounds; round++ {
		// Context compression check
		if round > 0 && e.contextCompressor.NeedsCompression(session.GetCurrentContextTokens()) {
			result := e.contextCompressor.Compress(session)
			if result != nil {
				cb.OnContent(fmt.Sprintf("\n\n> [Context auto-compressed: %d → ~%d tokens (%s)]\n\n",
					result.OriginalTokens, result.CompressedTokens, result.Strategy))
				cb.OnContextCompressed(result.OriginalTokens, result.CompressedTokens, result.RemovedRounds)
			}
		}

		// Build messages with system prompt
		messages := make([]chatMessage, 0, len(session.Messages)+1)
		messages = append(messages, chatMessage{Role: "system", Content: systemPrompt})
		messages = append(messages, session.Messages...)

		// Stream the response
		var contentBuilder string
		var toolCallHolder []toolCall
		var usageHolder *tokenUsage
		hadError := false

		var wg sync.WaitGroup
		wg.Add(1)

		handler := &engineStreamHandler{
			onContent: func(chunk string) {
				contentBuilder += chunk
				cb.OnContent(chunk)
			},
			onComplete: func(toolCalls []toolCall, finishReason string, usage *tokenUsage) {
				toolCallHolder = toolCalls
				usageHolder = usage
				wg.Done()
			},
			onError: func(err error) {
				hadError = true
				cb.OnError(fmt.Sprintf("LLM API error: %v", err))
				wg.Done()
			},
		}

		toolChoice := "auto"
		e.llm.ChatStream(messages, tools, toolChoice, handler)
		wg.Wait()

		if hadError {
			return
		}

		// Record token usage
		if usageHolder != nil {
			session.RecordTokenUsage(usageHolder)
		}

		if len(toolCallHolder) == 0 {
			// If LLM returned empty content after tool calls, prompt it to summarize once
			if contentBuilder == "" && !emptyRetried && round > 0 {
				emptyRetried = true
				session.AddMessage(chatMessage{Role: "assistant", Content: ""})
				session.AddMessage(chatMessage{
					Role: "system",
					Content: "You just completed diagnostic tool calls but returned no analysis. " +
						"Based on the tool results above, please provide a clear summary " +
						"of your findings and actionable recommendations.",
				})
				continue
			}
			// Final answer
			session.AddMessage(chatMessage{Role: "assistant", Content: contentBuilder})
			cb.OnComplete()
			return
		}

		// Reset empty-retry guard — new tool calls mean a new round sequence
		emptyRetried = false

		// Execute tool calls: contiguous read-only calls run concurrently
		// (max 4), while mutating calls stay serial. Results are always
		// emitted and appended in original call order.
		assistantMsg := chatMessage{Role: "assistant", Content: contentBuilder, ToolCalls: toolCallHolder}
		session.AddMessage(assistantMsg)

		e.executeToolCalls(session, toolCallHolder, cb)
	}

	// Max rounds — force final summary
	finalMessages := make([]chatMessage, 0, len(session.Messages)+2)
	finalMessages = append(finalMessages, chatMessage{Role: "system", Content: systemPrompt})
	finalMessages = append(finalMessages, session.Messages...)
	finalMessages = append(finalMessages, chatMessage{
		Role: "system",
		Content: "You have reached the maximum number of tool-calling rounds. " +
			"Based on all the diagnostic data you have gathered so far, " +
			"provide a comprehensive analysis and actionable recommendations NOW. " +
			"Do not attempt to call more tools.",
	})

	var wg sync.WaitGroup
	wg.Add(1)
	handler := &engineStreamHandler{
		onContent: func(chunk string) { cb.OnContent(chunk) },
		onComplete: func(toolCalls []toolCall, finishReason string, usage *tokenUsage) {
			if usage != nil {
				session.RecordTokenUsage(usage)
			}
			wg.Done()
		},
		onError: func(err error) {
			cb.OnContent("\n\n*I've gathered diagnostic data from multiple tools but reached the analysis limit.*")
			wg.Done()
		},
	}
	e.llm.ChatStream(finalMessages, []map[string]any{}, "none", handler)
	wg.Wait()
	cb.OnComplete()
}

const maxConcurrentReadOnlyTools = 4

type parsedToolCall struct {
	tc       toolCall
	args     map[string]any
	mutating bool
}

func formatEngineToolResult(result any) string {
	resultStr, _ := json.Marshal(result)
	resultStrTrunc := redactJSONPayload(string(resultStr))
	if len(resultStrTrunc) > 12000 {
		resultStrTrunc = resultStrTrunc[:12000]
	}
	return resultStrTrunc
}

// executeToolCalls runs contiguous read-only tool calls concurrently (up to
// maxConcurrentReadOnlyTools) and mutating calls serially, always emitting
// callbacks and appending tool results to the session in exact call order.
func (e *DebugEngine) executeToolCalls(session *ChatSession, calls []toolCall, cb ChatCallback) {
	parsed := make([]parsedToolCall, len(calls))
	for i, tc := range calls {
		args := map[string]any{}
		if tc.Function.Arguments != "" {
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		}
		parsed[i] = parsedToolCall{
			tc:       tc,
			args:     args,
			mutating: isToolCallMutating(tc.Function.Name, args),
		}
	}

	for i := 0; i < len(parsed); {
		if parsed[i].mutating {
			p := parsed[i]
			cb.OnToolStart(p.tc.Function.Name, p.tc.Function.Arguments)
			resStr := formatEngineToolResult(ExecuteTool(p.tc.Function.Name, p.args))
			cb.OnToolResult(p.tc.Function.Name, resStr)
			session.AddMessage(chatMessage{Role: "tool", ToolCallID: p.tc.ID, Content: resStr})
			i++
			continue
		}

		// Collect contiguous run of read-only calls.
		end := i + 1
		for end < len(parsed) && !parsed[end].mutating {
			end++
		}
		run := parsed[i:end]

		if len(run) == 1 {
			p := run[0]
			cb.OnToolStart(p.tc.Function.Name, p.tc.Function.Arguments)
			resStr := formatEngineToolResult(ExecuteTool(p.tc.Function.Name, p.args))
			cb.OnToolResult(p.tc.Function.Name, resStr)
			session.AddMessage(chatMessage{Role: "tool", ToolCallID: p.tc.ID, Content: resStr})
			i = end
			continue
		}

		for _, p := range run {
			cb.OnToolStart(p.tc.Function.Name, p.tc.Function.Arguments)
		}

		outputs := make([]string, len(run))
		sem := make(chan struct{}, maxConcurrentReadOnlyTools)
		var wg sync.WaitGroup
		for idx, p := range run {
			wg.Add(1)
			go func(slot int, call parsedToolCall) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				outputs[slot] = formatEngineToolResult(ExecuteTool(call.tc.Function.Name, call.args))
			}(idx, p)
		}
		wg.Wait()

		for idx, p := range run {
			cb.OnToolResult(p.tc.Function.Name, outputs[idx])
			session.AddMessage(chatMessage{Role: "tool", ToolCallID: p.tc.ID, Content: outputs[idx]})
		}
		i = end
	}
}

// engineStreamHandler implements StreamHandler for the engine.
type engineStreamHandler struct {
	onContent  func(chunk string)
	onComplete func(toolCalls []toolCall, finishReason string, usage *tokenUsage)
	onError    func(err error)
}

func (h *engineStreamHandler) OnContent(chunk string) { h.onContent(chunk) }
func (h *engineStreamHandler) OnStreamComplete(toolCalls []toolCall, finishReason string, usage *tokenUsage) {
	h.onComplete(toolCalls, finishReason, usage)
}
func (h *engineStreamHandler) OnStreamError(err error) { h.onError(err) }
