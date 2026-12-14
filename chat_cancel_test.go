package debugagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedLLMRequest struct {
	Messages []chatMessage `json:"messages"`
}

func assertToolHistoryPaired(t *testing.T, msgs []chatMessage) map[string]string {
	t.Helper()
	resultsByID := map[string]string{}
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		wantIDs := make([]string, len(msgs[i].ToolCalls))
		for j, tc := range msgs[i].ToolCalls {
			wantIDs[j] = tc.ID
		}
		for j, id := range wantIDs {
			idx := i + 1 + j
			if idx >= len(msgs) {
				t.Fatalf("unpaired tool_call %q: history ended at len=%d", id, len(msgs))
			}
			m := msgs[idx]
			if m.Role != "tool" || m.ToolCallID != id {
				t.Fatalf("message[%d] = {role:%q tool_call_id:%q}, want {role:\"tool\" tool_call_id:%q}", idx, m.Role, m.ToolCallID, id)
			}
			resultsByID[id] = m.Content
		}
	}
	return resultsByID
}

func TestM7_C1_4_C1_6_C1_7_ClientDisconnectStopsLoopAndPairsHistory(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })

	t.Run("disconnect during running tool skips remaining tools and second model call and pairs history", func(t *testing.T) {
		var tool1Runs atomic.Int32
		var tool2Runs atomic.Int32
		tool1Started := make(chan struct{})
		releaseTool1 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseTool1:
			default:
				close(releaseTool1)
			}
		})

		// tool1 is read-only (runs alone before mutating tool2).
		registerTempTool(t, "m7_slow_tool_1", func(args map[string]any) (any, error) {
			if tool1Runs.Add(1) == 1 {
				close(tool1Started)
			}
			<-releaseTool1
			return map[string]any{"step": 1}, nil
		})
		RegisterMutatingTool("m7_skipped_tool_2", "must not run after disconnect", nil, func(args map[string]any) (any, error) {
			tool2Runs.Add(1)
			return map[string]any{"step": 2}, nil
		})
		t.Cleanup(func() {
			registry.mu.Lock()
			delete(registry.tools, "m7_skipped_tool_2")
			registry.version++
			registry.cachedSchemas = nil
			registry.mu.Unlock()
		})

		var llmMu sync.Mutex
		var llmReqs []recordedLLMRequest
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var parsed recordedLLMRequest
			_ = json.Unmarshal(raw, &parsed)
			llmMu.Lock()
			llmReqs = append(llmReqs, parsed)
			n := len(llmReqs)
			llmMu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
					`{"index":0,"id":"call_1","type":"function","function":{"name":"m7_slow_tool_1","arguments":"{}"}},`+
					`{"index":1,"id":"call_2","type":"function","function":{"name":"m7_skipped_tool_2","arguments":"{}"}}`+
					`]}}]}`+"\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			// Second request must only happen on our explicit follow-up turn.
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"followup-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(mockLLM.Close)

		cfg := hardeningConfig(func(c *AgentConfig) {
			c.AllowMutatingTools = true
			c.MaxBodyBytes = 4096
			c.LLM.BaseURL = mockLLM.URL
			c.LLM.APIKey = "test-key"
			c.LLM.Model = "test-model"
			c.LLM.MaxToolRounds = 5
			c.LLM.TimeoutSeconds = 10
		})

		handlerDone := make(chan struct{}, 2)
		mw := Middleware(cfg)
		agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mw.ServeHTTP(w, r)
			handlerDone <- struct{}{}
		}))
		t.Cleanup(agentSrv.Close)

		// Send Request 1 and disconnect as soon as tool1 is running.
		reqCtx, cancelReq := context.WithCancel(context.Background())
		req1, err := http.NewRequestWithContext(reqCtx, http.MethodPost, agentSrv.URL+"/agent/api/chat",
			strings.NewReader(`{"message":"diagnose","sessionId":"m7-sess-1"}`))
		if err != nil {
			t.Fatal(err)
		}
		req1.Header.Set("Content-Type", "application/json")

		client := &http.Client{}
		resp1, err := client.Do(req1)
		if err != nil {
			t.Fatalf("POST /agent/api/chat failed: %v", err)
		}

		select {
		case <-tool1Started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for m7_slow_tool_1 to start")
		}

		// Disconnect client while tool1 is still running.
		cancelReq()
		_ = resp1.Body.Close()
		// Give server's net/http connReader a moment to cancel r.Context(), then let tool1 finish.
		time.Sleep(50 * time.Millisecond)
		close(releaseTool1)

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cancelled /api/chat handler to return")
		}

		if got := tool1Runs.Load(); got != 1 {
			t.Errorf("m7_slow_tool_1 runs = %d, want 1 (in-flight tool finishes cleanly)", got)
		}
		if got := tool2Runs.Load(); got != 0 {
			t.Errorf("m7_skipped_tool_2 runs = %d, want 0 (no further tool call after disconnect)", got)
		}
		llmMu.Lock()
		reqsAfterDisconnect := len(llmReqs)
		llmMu.Unlock()
		if reqsAfterDisconnect != 1 {
			t.Fatalf("LLM requests after disconnect = %d, want 1 (no second model request)", reqsAfterDisconnect)
		}

		// Follow-up request in the same session must succeed and carry paired tool history.
		resp2, err := http.Post(agentSrv.URL+"/agent/api/chat", "application/json",
			strings.NewReader(`{"message":"try again","sessionId":"m7-sess-1"}`))
		if err != nil {
			t.Fatalf("follow-up POST failed: %v", err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "followup-ok") {
			t.Fatalf("follow-up response status=%d body=%q, want 200 with followup-ok", resp2.StatusCode, string(body2))
		}

		llmMu.Lock()
		defer llmMu.Unlock()
		if len(llmReqs) != 2 {
			t.Fatalf("total LLM requests = %d, want 2", len(llmReqs))
		}
		results := assertToolHistoryPaired(t, llmReqs[1].Messages)
		if results["call_1"] != `{"step":1}` {
			t.Errorf("call_1 history result = %q, want %q", results["call_1"], `{"step":1}`)
		}
		if results["call_2"] != `{"error": "cancelled by user"}` {
			t.Errorf("call_2 history result = %q, want %q", results["call_2"], `{"error": "cancelled by user"}`)
		}
	})

	t.Run("disconnect while model response is in flight skips unexecuted tool and pairs history", func(t *testing.T) {
		var toolRuns atomic.Int32
		registerTempTool(t, "m7_unstarted_tool", func(args map[string]any) (any, error) {
			toolRuns.Add(1)
			return map[string]any{"ran": true}, nil
		})

		llmStarted := make(chan struct{})
		releaseLLM := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseLLM:
			default:
				close(releaseLLM)
			}
		})

		var llmCalls atomic.Int32
		var secondReqMessages []chatMessage
		var msgMu sync.Mutex

		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var parsed recordedLLMRequest
			_ = json.Unmarshal(raw, &parsed)
			n := llmCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				close(llmStarted)
				<-releaseLLM
				fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
					`{"index":0,"id":"call_unstarted","type":"function","function":{"name":"m7_unstarted_tool","arguments":"{}"}}`+
					`]}}]}`+"\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			msgMu.Lock()
			secondReqMessages = parsed.Messages
			msgMu.Unlock()
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(mockLLM.Close)

		cfg := hardeningConfig(func(c *AgentConfig) {
			c.MaxBodyBytes = 4096
			c.LLM.BaseURL = mockLLM.URL
			c.LLM.APIKey = "test-key"
			c.LLM.Model = "test-model"
			c.LLM.MaxToolRounds = 3
			c.LLM.TimeoutSeconds = 10
		})
		handlerDone := make(chan struct{}, 2)
		mw := Middleware(cfg)
		agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mw.ServeHTTP(w, r)
			handlerDone <- struct{}{}
		}))
		t.Cleanup(agentSrv.Close)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req1, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, agentSrv.URL+"/agent/api/chat",
			strings.NewReader(`{"message":"hang","sessionId":"m7-sess-2"}`))
		req1.Header.Set("Content-Type", "application/json")
		resp1, err := (&http.Client{}).Do(req1)
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}
		<-llmStarted
		cancelReq()
		_ = resp1.Body.Close()
		time.Sleep(50 * time.Millisecond)
		close(releaseLLM)

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cancelled handler to finish")
		}

		if got := toolRuns.Load(); got != 0 {
			t.Errorf("m7_unstarted_tool runs = %d, want 0", got)
		}
		if got := llmCalls.Load(); got != 1 {
			t.Errorf("LLM calls = %d, want 1", got)
		}

		// Follow-up verifies paired {"error": "cancelled by user"} tool result.
		resp2, err := http.Post(agentSrv.URL+"/agent/api/chat", "application/json",
			strings.NewReader(`{"message":"next","sessionId":"m7-sess-2"}`))
		if err != nil {
			t.Fatalf("follow-up POST failed: %v", err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()

		msgMu.Lock()
		defer msgMu.Unlock()
		results := assertToolHistoryPaired(t, secondReqMessages)
		if results["call_unstarted"] != `{"error": "cancelled by user"}` {
			t.Errorf("call_unstarted result = %q, want %q", results["call_unstarted"], `{"error": "cancelled by user"}`)
		}
	})

	t.Run("disconnect skips forced final summary at MaxToolRounds", func(t *testing.T) {
		toolStarted := make(chan struct{})
		releaseTool := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseTool:
			default:
				close(releaseTool)
			}
		})
		registerTempTool(t, "m7_last_round_tool", func(args map[string]any) (any, error) {
			close(toolStarted)
			<-releaseTool
			return map[string]any{"done": true}, nil
		})

		var llmCalls atomic.Int32
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			llmCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"call_last","type":"function","function":{"name":"m7_last_round_tool","arguments":"{}"}}`+
				`]}}]}`+"\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(mockLLM.Close)

		cfg := hardeningConfig(func(c *AgentConfig) {
			c.MaxBodyBytes = 4096
			c.LLM.BaseURL = mockLLM.URL
			c.LLM.APIKey = "test-key"
			c.LLM.Model = "test-model"
			c.LLM.MaxToolRounds = 1 // triggers forced final summary if not cancelled
			c.LLM.TimeoutSeconds = 10
		})
		handlerDone := make(chan struct{}, 1)
		mw := Middleware(cfg)
		agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mw.ServeHTTP(w, r)
			handlerDone <- struct{}{}
		}))
		t.Cleanup(agentSrv.Close)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, agentSrv.URL+"/agent/api/chat",
			strings.NewReader(`{"message":"max rounds","sessionId":"m7-sess-3"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}
		<-toolStarted
		cancelReq()
		_ = resp.Body.Close()
		time.Sleep(50 * time.Millisecond)
		close(releaseTool)

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for handler")
		}

		if got := llmCalls.Load(); got != 1 {
			t.Errorf("LLM calls = %d, want 1 (forced final summary must be skipped when cancelled)", got)
		}
	})

	t.Run("disconnect during concurrent read-only batch skips queued calls beyond semaphore", func(t *testing.T) {
		var started atomic.Int32
		fourStarted := make(chan struct{})
		releaseFirstFour := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseFirstFour:
			default:
				close(releaseFirstFour)
			}
		})

		var queuedRuns atomic.Int32
		for i := 1; i <= 6; i++ {
			idx := i
			name := fmt.Sprintf("m7_par_ro_%d", idx)
			registerTempTool(t, name, func(args map[string]any) (any, error) {
				if idx <= 4 {
					if started.Add(1) == 4 {
						close(fourStarted)
					}
					<-releaseFirstFour
				} else {
					queuedRuns.Add(1)
				}
				return map[string]any{"idx": idx}, nil
			})
		}

		var llmMu sync.Mutex
		var llmReqs []recordedLLMRequest
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var parsed recordedLLMRequest
			_ = json.Unmarshal(raw, &parsed)
			llmMu.Lock()
			llmReqs = append(llmReqs, parsed)
			n := len(llmReqs)
			llmMu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				var parts []string
				for i := 1; i <= 6; i++ {
					parts = append(parts, fmt.Sprintf(
						`{"index":%d,"id":"p%d","type":"function","function":{"name":"m7_par_ro_%d","arguments":"{}"}}`,
						i-1, i, i,
					))
				}
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[%s]}}]}\n\n", strings.Join(parts, ","))
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"par-followup-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(mockLLM.Close)

		cfg := hardeningConfig(func(c *AgentConfig) {
			c.MaxBodyBytes = 4096
			c.LLM.BaseURL = mockLLM.URL
			c.LLM.APIKey = "test-key"
			c.LLM.Model = "test-model"
			c.LLM.MaxToolRounds = 3
			c.LLM.TimeoutSeconds = 10
		})
		handlerDone := make(chan struct{}, 2)
		mw := Middleware(cfg)
		agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mw.ServeHTTP(w, r)
			handlerDone <- struct{}{}
		}))
		t.Cleanup(agentSrv.Close)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req1, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, agentSrv.URL+"/agent/api/chat",
			strings.NewReader(`{"message":"parallel","sessionId":"m7-sess-4"}`))
		req1.Header.Set("Content-Type", "application/json")
		resp1, err := (&http.Client{}).Do(req1)
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}

		select {
		case <-fourStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first 4 parallel read-only tools")
		}
		cancelReq()
		_ = resp1.Body.Close()
		time.Sleep(50 * time.Millisecond)
		close(releaseFirstFour)

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cancelled handler")
		}

		if got := queuedRuns.Load(); got != 0 {
			t.Errorf("queued tools 5..6 ran %d times after disconnect, want 0", got)
		}

		// Follow-up confirms all 6 tool_calls are paired in exact call order.
		resp2, err := http.Post(agentSrv.URL+"/agent/api/chat", "application/json",
			strings.NewReader(`{"message":"after parallel","sessionId":"m7-sess-4"}`))
		if err != nil {
			t.Fatalf("follow-up POST failed: %v", err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()

		llmMu.Lock()
		defer llmMu.Unlock()
		if len(llmReqs) != 2 {
			t.Fatalf("LLM requests = %d, want 2", len(llmReqs))
		}
		results := assertToolHistoryPaired(t, llmReqs[1].Messages)
		for i := 1; i <= 4; i++ {
			id := fmt.Sprintf("p%d", i)
			want := fmt.Sprintf(`{"idx":%d}`, i)
			if results[id] != want {
				t.Errorf("%s result = %q, want %q", id, results[id], want)
			}
		}
		for i := 5; i <= 6; i++ {
			id := fmt.Sprintf("p%d", i)
			if results[id] != `{"error": "cancelled by user"}` {
				t.Errorf("%s result = %q, want %q", id, results[id], `{"error": "cancelled by user"}`)
			}
		}
	})
}

type failingResponseWriter struct {
	header http.Header
	err    error
}

func (f *failingResponseWriter) Header() http.Header         { return f.header }
func (f *failingResponseWriter) WriteHeader(statusCode int)  {}
func (f *failingResponseWriter) Write(p []byte) (int, error) { return 0, f.err }

func TestM7_C1_5_HeartbeatPingOnSilentModelAndWriteErrorCancels(t *testing.T) {
	if sseHeartbeatInterval != 15*time.Second {
		t.Fatalf("default sseHeartbeatInterval = %v, want 15s", sseHeartbeatInterval)
	}

	t.Run("silent model yields : ping within heartbeat interval", func(t *testing.T) {
		oldInterval := sseHeartbeatInterval
		sseHeartbeatInterval = 40 * time.Millisecond
		t.Cleanup(func() { sseHeartbeatInterval = oldInterval })

		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(180 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"silent-done\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(mockLLM.Close)

		cfg := hardeningConfig(func(c *AgentConfig) {
			c.MaxBodyBytes = 4096
			c.LLM.BaseURL = mockLLM.URL
			c.LLM.APIKey = "test-key"
			c.LLM.Model = "test-model"
			c.LLM.MaxToolRounds = 2
			c.LLM.TimeoutSeconds = 10
		})
		agentSrv := httptest.NewServer(Middleware(cfg))
		t.Cleanup(agentSrv.Close)

		resp, err := http.Post(agentSrv.URL+"/agent/api/chat", "application/json",
			strings.NewReader(`{"message":"wait","sessionId":"m7-ping-sess"}`))
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}
		defer resp.Body.Close()

		// Verify the first : ping arrives promptly while the model is still silent.
		start := time.Now()
		var buf bytes.Buffer
		reader := bufio.NewReader(resp.Body)
		sawPing := false
		var pingElapsed time.Duration
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				buf.WriteString(line)
				if !sawPing && line == ": ping\n" {
					sawPing = true
					pingElapsed = time.Since(start)
				}
			}
			if err != nil {
				break
			}
		}

		if !sawPing {
			t.Fatalf("expected SSE heartbeat ': ping' from silent model, got body:\n%s", buf.String())
		}
		if pingElapsed > 160*time.Millisecond {
			t.Errorf("first : ping arrived after %v, expected well before silent model finished at 180ms", pingElapsed)
		}
		if !strings.Contains(buf.String(), ": ping\n\n") {
			t.Errorf("heartbeat must be ': ping' followed by an empty line, got:\n%s", buf.String())
		}
		if !strings.Contains(buf.String(), "silent-done") {
			t.Errorf("expected final content after heartbeat, got:\n%s", buf.String())
		}
	})

	t.Run("failed heartbeat write sets cancel flag", func(t *testing.T) {
		cancelled := newCancelFlag(context.Background())
		fw := &failingResponseWriter{header: make(http.Header), err: errors.New("broken pipe")}
		cb := &sseCallback{w: fw, cancelled: cancelled}
		if cancelled.IsCancelled() {
			t.Fatal("cancelFlag unexpectedly cancelled before write")
		}
		cb.writePing()
		if !cancelled.IsCancelled() {
			t.Errorf("failed : ping write must set the cancel flag")
		}
	})
}

func TestM7_C1_4_LibraryCallerWithoutCancelFlagUnchanged(t *testing.T) {
	initInspectors()
	registerTempTool(t, "m7_lib_tool", func(args map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})

	var calls atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"lib_1","type":"function","function":{"name":"m7_lib_tool","arguments":"{}"}}]}}]}`+"\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"library-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockLLM.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.LLM.BaseURL = mockLLM.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 3
		c.LLM.TimeoutSeconds = 10
	})
	engine := NewDebugEngine(cfg)
	engine.Chat("library call", "m7-lib-sess", noopChatCallback{})

	if got := calls.Load(); got != 2 {
		t.Errorf("LLM calls = %d, want 2", got)
	}
	sess := engine.getOrCreateSession("m7-lib-sess")
	if len(sess.Messages) == 0 || sess.Messages[len(sess.Messages)-1].Content != "library-ok" {
		t.Errorf("last session message = %+v, want assistant 'library-ok'", sess.Messages)
	}
}
