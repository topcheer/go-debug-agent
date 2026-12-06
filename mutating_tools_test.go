package debugagent

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func toolNames(schemas []map[string]any) map[string]bool {
	names := map[string]bool{}
	for _, s := range schemas {
		fn, _ := s["function"].(map[string]any)
		if n, ok := fn["name"].(string); ok {
			names[n] = true
		}
	}
	return names
}

func TestMutatingToolsHiddenAndRefusedByDefault(t *testing.T) {
	SetAllowMutating(false)
	names := toolNames(AllSchemas())
	for _, n := range []string{"trigger_gc", "set_log_level", "register_logger", "clear_cache"} {
		if names[n] {
			t.Errorf("mutating tool %q is exposed to the LLM while mutating tools are off", n)
		}
		res := ExecuteTool(n, map[string]any{}).(map[string]any)
		err, _ := res["error"].(string)
		if !strings.Contains(err, "disabled") {
			t.Errorf("ExecuteTool(%q) error = %q, want it to say the tool is disabled", n, err)
		}
	}
	// Read-only tools remain available.
	if !names["get_gc_stats"] || !names["test_endpoint"] {
		t.Errorf("read-only tools disappeared from schemas: %v", names)
	}
}

func TestMutatingToolsEnabledByOptIn(t *testing.T) {
	t.Cleanup(func() { SetAllowMutating(false) })
	SetAllowMutating(true)
	names := toolNames(AllSchemas())
	for _, n := range []string{"trigger_gc", "set_log_level"} {
		if !names[n] {
			t.Errorf("mutating tool %q missing after opt-in", n)
		}
	}
	if res := ExecuteTool("trigger_gc", nil).(map[string]any); res["error"] != nil {
		t.Errorf("trigger_gc with opt-in returned error %v", res["error"])
	}
}

func TestEndpointToolRefusesUnsafeMethodsByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	old := getenv
	getenv = func(k string) string {
		if k == "PORT" {
			return port
		}
		return old(k)
	}
	t.Cleanup(func() { getenv = old })

	SetAllowMutating(false)
	for _, tool := range []string{"test_endpoint", "batch_test_endpoints"} {
		res := ExecuteTool(tool, map[string]any{
			"method": "DELETE",
			"path":   "/api/orders/1",
			"tests":  []any{map[string]any{"method": "POST", "path": "/api/orders"}},
		}).(map[string]any)
		encoded, _ := json.Marshal(res)
		if !strings.Contains(string(encoded), "disabled") {
			t.Errorf("%s DELETE/POST was not refused: %s", tool, encoded)
		}
	}

	// Safe methods still work against the local test server.
	res := ExecuteTool("test_endpoint", map[string]any{"method": "GET", "path": "/x"}).(map[string]any)
	encoded, _ := json.Marshal(res)
	if strings.Contains(string(encoded), "disabled") || res["status"] != http.StatusOK {
		t.Errorf("GET test_endpoint = %s, want 200 without refusal", encoded)
	}

	// Opt-in unlocks unsafe methods.
	SetAllowMutating(true)
	res = ExecuteTool("test_endpoint", map[string]any{"method": "POST", "path": "/x", "body": "{}"}).(map[string]any)
	encoded, _ = json.Marshal(res)
	if strings.Contains(string(encoded), "disabled") {
		t.Errorf("POST test_endpoint refused after opt-in: %s", encoded)
	}
}

func TestSafeHTTPMethod(t *testing.T) {
	for _, m := range []string{"", "GET", "get", "HEAD", "OPTIONS"} {
		if !SafeHTTPMethod(m) {
			t.Errorf("SafeHTTPMethod(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE", "TRACE"} {
		if SafeHTTPMethod(m) {
			t.Errorf("SafeHTTPMethod(%q) = true, want false", m)
		}
	}
}

func TestAllowMutatingToolsEnvDefaultFalse(t *testing.T) {
	old := getenv
	t.Cleanup(func() { getenv = old })

	getenv = func(string) string { return "" }
	if DefaultConfig().AllowMutatingTools {
		t.Errorf("AllowMutatingTools default = true, want false")
	}
	getenv = func(k string) string {
		if k == "DEBUG_AGENT_ALLOW_MUTATING_TOOLS" {
			return "true"
		}
		return ""
	}
	if !DefaultConfig().AllowMutatingTools {
		t.Errorf("AllowMutatingTools with DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true = false")
	}
}

func TestEngineAppliesMutatingFlag(t *testing.T) {
	t.Cleanup(func() { SetAllowMutating(false) })
	NewDebugEngine(hardeningConfig(nil))
	if MutatingAllowed() {
		t.Errorf("engine with AllowMutatingTools=false left mutating tools on")
	}
	NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.AllowMutatingTools = true }))
	if !MutatingAllowed() {
		t.Errorf("engine with AllowMutatingTools=true did not enable mutating tools")
	}
}

func TestStartupWarningWithoutApiKey(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	out := atomic.Value{}
	out.Store(&buf)
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Load().(*bytes.Buffer).Write(p)
	}))
	defer log.SetOutput(log.Default().Writer())
	warnOnce = sync.Once{} // earlier tests already consumed the once

	NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.APIKey = "secret" }))
	if buf.Len() != 0 {
		t.Errorf("warning emitted although an API key is configured: %q", buf.String())
	}
	NewDebugEngine(hardeningConfig(nil))
	msg := buf.String()
	if !strings.Contains(msg, "DEBUG_AGENT_API_KEY") || !strings.Contains(msg, "unauthenticated") {
		t.Errorf("warning = %q, want it to name DEBUG_AGENT_API_KEY and say unauthenticated", msg)
	}
	if strings.Count(msg, "\n") != 1 {
		t.Errorf("warning should be a single line, got %q", msg)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
