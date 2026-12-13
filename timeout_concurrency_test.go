package debugagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestM5RegistryTimeoutBackstopAndNoGoroutineLeak(t *testing.T) {
	initInspectors()

	// Verify DEBUG_AGENT_TOOL_TIMEOUT_SECONDS env config parsing.
	oldGetenv := getenv
	getenv = func(k string) string {
		if k == toolTimeoutEnv {
			return "45"
		}
		return oldGetenv(k)
	}
	SetToolTimeout(0)
	if got := DefaultConfig().ToolTimeoutSeconds; got != 45 {
		t.Errorf("DefaultConfig().ToolTimeoutSeconds = %d, want 45", got)
	}
	if got := DefaultToolTimeout(); got != 45*time.Second {
		t.Errorf("DefaultToolTimeout() = %v, want 45s", got)
	}
	getenv = oldGetenv

	// Verify take_heap_snapshot declares its 120s per-tool timeout override.
	registry.mu.RLock()
	heapTool := registry.tools["take_heap_snapshot"]
	registry.mu.RUnlock()
	if heapTool == nil || heapTool.Timeout != 120*time.Second {
		t.Fatalf("take_heap_snapshot.Timeout = %v, want 120s", heapTool)
	}

	// Register a deliberately slow context-aware tool that blocks until cancelled.
	const slowCtxTool = "m5_slow_ctx_tool"
	RegisterToolWithContext(slowCtxTool, "blocks until ctx canceled", nil, func(ctx context.Context, args map[string]any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	t.Cleanup(func() {
		SetToolTimeout(0)
		registry.mu.Lock()
		delete(registry.tools, slowCtxTool)
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	})

	// Register a tool with its own per-tool timeout (300ms) that succeeds in 80ms
	// even while the default registry timeout is 40ms.
	const customTimeoutTool = "m5_custom_timeout_tool"
	registerWithOptions(customTimeoutTool, "custom 300ms timeout", nil, nil, func(ctx context.Context, args map[string]any) (any, error) {
		select {
		case <-time.After(80 * time.Millisecond):
			return map[string]any{"ok": true}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, false, 300*time.Millisecond)
	t.Cleanup(func() {
		registry.mu.Lock()
		delete(registry.tools, customTimeoutTool)
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	})

	SetToolTimeout(40 * time.Millisecond)

	// Per-tool timeout overrides default 40ms.
	customRes, _ := ExecuteTool(customTimeoutTool, nil).(map[string]any)
	if customRes["ok"] != true {
		t.Errorf("custom per-tool timeout tool = %v, want ok=true", customRes)
	}

	// Establish baseline goroutine count, then run slow tool 10 times and verify
	// exact timeout error format and no goroutine growth.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	for i := range 10 {
		res, ok := ExecuteTool(slowCtxTool, nil).(map[string]any)
		if !ok {
			t.Fatalf("call %d: returned %T, want map", i, res)
		}
		errMsg, _ := res["error"].(string)
		want := "tool 'm5_slow_ctx_tool' timed out after 0.04 seconds"
		if errMsg != want {
			t.Errorf("call %d: error = %q, want %q", i, errMsg, want)
		}
	}

	// Give cancelled worker goroutines a brief moment to unwind.
	time.Sleep(40 * time.Millisecond)
	runtime.GC()
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+3 {
		t.Errorf("goroutine leak detected: before=%d, after 10 timed-out calls=%d", baseGoroutines, afterGoroutines)
	}

	// Also verify an un-cancellable tool still returns immediately on timeout without deadlocking its worker.
	const uncancellableTool = "m5_uncancellable_slow"
	registerTempTool(t, uncancellableTool, func(args map[string]any) (any, error) {
		time.Sleep(120 * time.Millisecond)
		return map[string]any{"late": true}, nil
	})
	start := time.Now()
	res, _ := ExecuteTool(uncancellableTool, nil).(map[string]any)
	elapsed := time.Since(start)
	if !strings.Contains(fmt.Sprint(res["error"]), "timed out") {
		t.Errorf("uncancellable slow tool = %v, want timed out error", res)
	}
	if elapsed > 100*time.Millisecond {
		t.Errorf("uncancellable slow tool held up caller for %v", elapsed)
	}
	time.Sleep(150 * time.Millisecond) // let background worker finish cleanly
}

func TestM5DuplicateDNSInfoRegistrationFixed(t *testing.T) {
	initInspectors()
	res, ok := ExecuteTool("get_dns_info", map[string]any{"hostname": "localhost"}).(map[string]any)
	if !ok {
		t.Fatalf("get_dns_info returned %T, want map", res)
	}
	for _, key := range []string{"resolution_time_ms", "nameservers", "search_domains", "resolver_options", "warnings"} {
		if _, exists := res[key]; !exists {
			t.Errorf("get_dns_info missing key %q (overwritten by untimed duplicate in inspector_network.go): %v", key, res)
		}
	}
}

func TestM5BatchTestEndpointsCountCapAndTotalBudget(t *testing.T) {
	// 1. Item count cap (max 20)
	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(80 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	tests := make([]any, 30)
	for i := range tests {
		tests[i] = map[string]any{"method": "GET", "path": "/ok", "expected_status": float64(200)}
	}
	res, ok := ExecuteTool("batch_test_endpoints", map[string]any{"tests": tests}).(map[string]any)
	if !ok {
		t.Fatalf("batch_test_endpoints returned %T, want map", res)
	}
	if total, _ := res["total"].(int); total != maxBatchTestEndpoints {
		t.Errorf("batch_test_endpoints ran %d tests, want cap %d", total, maxBatchTestEndpoints)
	}
	if res["truncated"] != true {
		t.Errorf("batch_test_endpoints truncated = %v, want true", res["truncated"])
	}

	// 2. Total time budget cap
	oldBudget := batchTestTotalBudget
	batchTestTotalBudget = 120 * time.Millisecond
	t.Cleanup(func() { batchTestTotalBudget = oldBudget })

	slowTests := make([]any, 6)
	for i := range slowTests {
		slowTests[i] = map[string]any{"method": "GET", "path": "/slow"}
	}
	start := time.Now()
	budgetRes, _ := ExecuteTool("batch_test_endpoints", map[string]any{"tests": slowTests}).(map[string]any)
	elapsed := time.Since(start)
	if budgetRes["budget_exceeded"] != true {
		t.Errorf("expected budget_exceeded=true, got %v", budgetRes)
	}
	if elapsed > 350*time.Millisecond {
		t.Errorf("batch_test_endpoints exceeded total budget: took %v", elapsed)
	}
}

type fakeRedisStringCmd struct {
	val string
	err error
}

func (c *fakeRedisStringCmd) Val() string { return c.val }
func (c *fakeRedisStringCmd) Err() error  { return c.err }

type fakeSlowRedisClient struct {
	delay time.Duration
	pings atomic.Int32
}

func (c *fakeSlowRedisClient) Ping(ctx context.Context) *fakeRedisStringCmd {
	c.pings.Add(1)
	select {
	case <-time.After(c.delay):
		return &fakeRedisStringCmd{val: "PONG"}
	case <-ctx.Done():
		return &fakeRedisStringCmd{err: ctx.Err()}
	}
}

func TestM5RedisLatencyClampsSamplesAndTotalBudget(t *testing.T) {
	initInspectors()

	fastClient := &fakeSlowRedisClient{delay: 0}
	RegisterRedisClient("m5_fast_redis", fastClient)
	t.Cleanup(func() {
		redisRegistryMu.Lock()
		delete(registeredRedisClients, "m5_fast_redis")
		delete(registeredRedisClients, "m5_slow_redis")
		redisRegistryMu.Unlock()
	})

	// Samples > 50 must clamp to 50.
	resHigh, _ := ExecuteTool("get_redis_latency", map[string]any{"name": "m5_fast_redis", "samples": float64(100)}).(map[string]any)
	clientsHigh := resHigh["clients"].([]map[string]any)
	if clientsHigh[0]["samples"] != 50 {
		t.Errorf("samples=100 clamped to %v, want 50", clientsHigh[0]["samples"])
	}

	// Samples <= 0 must clamp to 1.
	resLow, _ := ExecuteTool("get_redis_latency", map[string]any{"name": "m5_fast_redis", "samples": float64(-5)}).(map[string]any)
	clientsLow := resLow["clients"].([]map[string]any)
	if clientsLow[0]["samples"] != 1 {
		t.Errorf("samples=-5 clamped to %v, want 1", clientsLow[0]["samples"])
	}

	// Total budget stops slow PING loop early.
	oldBudget := redisLatencyTotalBudget
	redisLatencyTotalBudget = 120 * time.Millisecond
	t.Cleanup(func() { redisLatencyTotalBudget = oldBudget })

	slowClient := &fakeSlowRedisClient{delay: 45 * time.Millisecond}
	RegisterRedisClient("m5_slow_redis", slowClient)
	start := time.Now()
	resSlow, _ := ExecuteTool("get_redis_latency", map[string]any{"name": "m5_slow_redis", "samples": float64(50)}).(map[string]any)
	elapsed := time.Since(start)
	clientsSlow := resSlow["clients"].([]map[string]any)
	if clientsSlow[0]["budget_exceeded"] != true {
		t.Errorf("slow redis latency = %v, want budget_exceeded=true", clientsSlow[0])
	}
	if elapsed > 300*time.Millisecond {
		t.Errorf("slow redis latency ran %v, want <= 300ms under 120ms budget", elapsed)
	}
}

func TestM5HealthCheckAndMigrationCallbackTimeouts(t *testing.T) {
	initInspectors()

	oldHC := healthCheckTimeout
	oldHost := hostCallbackTimeout
	healthCheckTimeout = 80 * time.Millisecond
	hostCallbackTimeout = 80 * time.Millisecond
	t.Cleanup(func() {
		healthCheckTimeout = oldHC
		hostCallbackTimeout = oldHost
	})

	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		healthMu.Lock()
		delete(healthChecks, "m5_hung_check")
		healthMu.Unlock()
		RegisterMigrationStatus(nil)
	})

	RegisterHealthCheck("m5_hung_check", func() (string, map[string]any) {
		<-release
		return "UP", nil
	})

	res, ok := ExecuteTool("get_health_detail", map[string]any{"component_name": "m5_hung_check"}).(map[string]any)
	if !ok {
		t.Fatalf("get_health_detail returned %T, want map", res)
	}
	encoded, _ := json.Marshal(res)
	if res["status"] != "DOWN" || !strings.Contains(string(encoded), "timed out") {
		t.Errorf("hung health check = %s, want status=DOWN with timed out", encoded)
	}

	// Hung host migration callback must also time out instead of hanging.
	RegisterMigrationStatus(func() MigrationStatus {
		<-release
		return MigrationStatus{Current: "v1"}
	})
	migRes, _ := ExecuteTool("get_migration_status", nil).(map[string]any)
	if !strings.Contains(fmt.Sprint(migRes["error"]), "timed out") {
		t.Errorf("hung migration callback = %v, want timed out error", migRes)
	}
}

func TestM5ParameterClampingAndTriggerGCCooldown(t *testing.T) {
	initInspectors()
	t.Cleanup(func() {
		SetAllowMutating(false)
		SetToolTimeout(0)
		gcCooldownMu.Lock()
		lastGCTime = time.Time{}
		gcCooldownMu.Unlock()
	})

	// get_cpu_profile respects context cancellation and clamps duration_seconds.
	SetToolTimeout(60 * time.Millisecond)
	start := time.Now()
	cpuRes, _ := ExecuteTool("get_cpu_profile", map[string]any{"duration_seconds": float64(999)}).(map[string]any)
	if !strings.Contains(fmt.Sprint(cpuRes["error"]), "timed out") {
		t.Errorf("get_cpu_profile under 60ms timeout = %v, want timed out", cpuRes)
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Errorf("get_cpu_profile did not cancel promptly on timeout")
	}
	SetToolTimeout(0)

	// start_cpu_profile clamps duration_seconds to [1, 120].
	startRes, _ := ExecuteTool("start_cpu_profile", map[string]any{"duration_seconds": float64(999)}).(map[string]any)
	if msg, _ := startRes["message"].(string); !strings.Contains(msg, "120 seconds") {
		t.Errorf("start_cpu_profile(999) = %v, want clamped to 120 seconds", startRes)
	}
	ExecuteTool("stop_cpu_profile", nil)

	// trigger_gc enforces cooldown.
	gcCooldownMu.Lock()
	lastGCTime = time.Time{}
	gcCooldownMu.Unlock()

	SetAllowMutating(true)
	first, _ := ExecuteTool("trigger_gc", nil).(map[string]any)
	if first["error"] != nil {
		t.Fatalf("first trigger_gc failed: %v", first)
	}
	second, _ := ExecuteTool("trigger_gc", nil).(map[string]any)
	errMsg, _ := second["error"].(string)
	if !strings.Contains(strings.ToLower(errMsg), "cooldown") {
		t.Errorf("immediate second trigger_gc = %v, want cooldown error", second)
	}
}

func TestM5EngineRunsReadOnlyToolsConcurrentlyInCallOrder(t *testing.T) {
	initInspectors()

	var current atomic.Int32
	var peak atomic.Int32

	for i := 1; i <= 6; i++ {
		idx := i
		name := fmt.Sprintf("m5_parallel_ro_%d", idx)
		registerTempTool(t, name, func(args map[string]any) (any, error) {
			c := current.Add(1)
			for {
				p := peak.Load()
				if c <= p || peak.CompareAndSwap(p, c) {
					break
				}
			}
			// Stagger completion so reverse-order finishes first; output must still stay in call order.
			time.Sleep(time.Duration(7-idx) * 20 * time.Millisecond)
			current.Add(-1)
			return map[string]any{"order": idx}, nil
		})
	}

	var mu sync.Mutex
	var requests [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, body)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			var parts []string
			for i := 1; i <= 6; i++ {
				parts = append(parts, fmt.Sprintf(
					`{"index":%d,"id":"c%d","type":"function","function":{"name":"m5_parallel_ro_%d","arguments":"{}"}}`,
					i-1, i, i,
				))
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[%s]}}]}\n\n", strings.Join(parts, ","))
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.LLM.BaseURL = srv.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 5
		c.LLM.TimeoutSeconds = 10
	})
	engine := NewDebugEngine(cfg)
	engine.Chat("run 6 parallel read-only tools", "m5-par-sess", noopChatCallback{})

	gotPeak := peak.Load()
	if gotPeak < 2 || gotPeak > 4 {
		t.Errorf("read-only tool peak concurrency = %d, want between 2 and 4", gotPeak)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected >= 2 LLM requests, got %d", len(requests))
	}
	var round2 struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(requests[1], &round2); err != nil {
		t.Fatalf("unmarshal round 2: %v", err)
	}
	var gotIDs []string
	var gotOrders []string
	for _, m := range round2.Messages {
		if m.Role == "tool" {
			gotIDs = append(gotIDs, m.ToolCallID)
			gotOrders = append(gotOrders, m.Content)
		}
	}
	wantIDs := []string{"c1", "c2", "c3", "c4", "c5", "c6"}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Errorf("tool result order = %v, want %v", gotIDs, wantIDs)
	}
	for i, content := range gotOrders {
		want := fmt.Sprintf(`{"order":%d}`, i+1)
		if content != want {
			t.Errorf("tool result[%d] = %q, want %q", i, content, want)
		}
	}
}

func TestM5EngineRunsMutatingToolsSerially(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })

	var mutCurrent atomic.Int32
	var mutPeak atomic.Int32
	var eventsMu sync.Mutex
	var events []string

	record := func(e string) {
		eventsMu.Lock()
		events = append(events, e)
		eventsMu.Unlock()
	}

	for i := 1; i <= 2; i++ {
		idx := i
		name := fmt.Sprintf("m5_serial_mut_%d", idx)
		RegisterMutatingTool(name, "mutating test tool", nil, func(args map[string]any) (any, error) {
			c := mutCurrent.Add(1)
			for {
				p := mutPeak.Load()
				if c <= p || mutPeak.CompareAndSwap(p, c) {
					break
				}
			}
			record(fmt.Sprintf("start-m%d", idx))
			time.Sleep(40 * time.Millisecond)
			record(fmt.Sprintf("end-m%d", idx))
			mutCurrent.Add(-1)
			return map[string]any{"mut": idx}, nil
		})
		t.Cleanup(func() {
			registry.mu.Lock()
			delete(registry.tools, name)
			registry.version++
			registry.cachedSchemas = nil
			registry.mu.Unlock()
		})
	}

	registerTempTool(t, "m5_after_mut_ro", func(args map[string]any) (any, error) {
		record("ro-after")
		return map[string]any{"ro": true}, nil
	})

	var mu sync.Mutex
	var requests [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, body)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"m1","type":"function","function":{"name":"m5_serial_mut_1","arguments":"{}"}},`+
				`{"index":1,"id":"m2","type":"function","function":{"name":"m5_serial_mut_2","arguments":"{}"}},`+
				`{"index":2,"id":"r1","type":"function","function":{"name":"m5_after_mut_ro","arguments":"{}"}}`+
				`]}}]}`+"\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.AllowMutatingTools = true
		c.LLM.BaseURL = srv.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 5
		c.LLM.TimeoutSeconds = 10
	})
	engine := NewDebugEngine(cfg)
	engine.Chat("run mutating tools serially", "m5-mut-sess", noopChatCallback{})

	if got := mutPeak.Load(); got != 1 {
		t.Errorf("mutating tool peak concurrency = %d, want 1 (strictly serial)", got)
	}
	wantSeq := "start-m1,end-m1,start-m2,end-m2,ro-after"
	if gotSeq := strings.Join(events, ","); gotSeq != wantSeq {
		t.Errorf("execution sequence = %q, want %q", gotSeq, wantSeq)
	}
}
