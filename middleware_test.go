package debugagent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// hardeningConfig builds a deterministic config (no env) with tiny limits so
// the hardening paths can be exercised without touching an LLM.
func hardeningConfig(mut func(*AgentConfig)) *AgentConfig {
	cfg := &AgentConfig{
		Enabled:            true,
		BasePath:           "/agent",
		CORSOrigin:         "*",
		MaxBodyBytes:       64,
		RateLimitPerMinute: 0,
		LLM:                LLMConfig{MaxToolRounds: 1},
	}
	if mut != nil {
		mut(cfg)
	}
	return cfg
}

func doRequest(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDisabledAgentAnswers404(t *testing.T) {
	h := Middleware(hardeningConfig(func(c *AgentConfig) { c.Enabled = false }))
	for _, p := range []string{"/agent", "/agent/api/health"} {
		if rec := doRequest(t, h, http.MethodGet, p, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s with agent disabled = %d, want 404", p, rec.Code)
		}
	}
}

func TestAuthRequiredWhenKeyConfigured(t *testing.T) {
	h := Middleware(hardeningConfig(func(c *AgentConfig) { c.APIKey = "secret" }))
	checks := []struct {
		method, path, body string
		headers            map[string]string
	}{
		{http.MethodGet, "/agent", "", nil},
		{http.MethodGet, "/agent/api/health", "", nil},
		{http.MethodGet, "/agent/api/tools", "", nil},
		{http.MethodPost, "/agent/api/clear", `{"sessionId":"x"}`, nil},
		{http.MethodGet, "/agent/api/health", "", map[string]string{"Authorization": "Bearer wrong"}},
		{http.MethodGet, "/agent/api/health", "", map[string]string{"X-API-Key": "wrong"}},
		{http.MethodPost, "/agent/api/chat", `{"message":"hi"}`, nil},
	}
	for _, tc := range checks {
		if rec := doRequest(t, h, tc.method, tc.path, tc.body, tc.headers); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s (%v) = %d, want 401", tc.method, tc.path, tc.headers, rec.Code)
		}
	}
}

func TestAuthAcceptsBearerHeaderAndQuery(t *testing.T) {
	h := Middleware(hardeningConfig(func(c *AgentConfig) { c.APIKey = "secret" }))
	checks := []struct {
		path    string
		headers map[string]string
	}{
		{"/agent/api/health", map[string]string{"Authorization": "Bearer secret"}},
		{"/agent/api/health", map[string]string{"X-API-Key": "secret"}},
		{"/agent/api/health?api_key=secret", nil},
		{"/agent?api_key=secret", nil},
	}
	for _, tc := range checks {
		if rec := doRequest(t, h, http.MethodGet, tc.path, "", tc.headers); rec.Code != http.StatusOK {
			t.Errorf("GET %s (%v) = %d, want 200", tc.path, tc.headers, rec.Code)
		}
	}
}

func TestNoAuthWhenKeyEmpty(t *testing.T) {
	h := Middleware(hardeningConfig(nil))
	if rec := doRequest(t, h, http.MethodGet, "/agent/api/health", "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /api/health without configured key = %d, want 200", rec.Code)
	}
}

func TestCORSPolicy(t *testing.T) {
	t.Run("wildcard without auth keeps legacy behaviour", func(t *testing.T) {
		h := Middleware(hardeningConfig(nil))
		rec := doRequest(t, h, http.MethodGet, "/agent/api/health", "", nil)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("Allow-Origin = %q, want *", got)
		}
	})
	t.Run("wildcard is dropped once auth is enabled", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) { c.APIKey = "secret" }))
		rec := doRequest(t, h, http.MethodGet, "/agent/api/health", "", map[string]string{"X-API-Key": "secret"})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Allow-Origin = %q, want empty (same-origin only)", got)
		}
	})
	t.Run("explicit origin is echoed with Vary", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) {
			c.APIKey = "secret"
			c.CORSOrigin = "https://ops.example.com"
		}))
		rec := doRequest(t, h, http.MethodGet, "/agent/api/health", "", map[string]string{"X-API-Key": "secret"})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://ops.example.com" {
			t.Errorf("Allow-Origin = %q, want explicit origin", got)
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
			t.Errorf("Vary = %q, want it to include Origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-API-Key") {
			t.Errorf("Allow-Headers = %q, want it to include X-API-Key", got)
		}
	})
	t.Run("preflight needs no credentials", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) { c.APIKey = "secret" }))
		if rec := doRequest(t, h, http.MethodOptions, "/agent/api/chat", "", nil); rec.Code != http.StatusNoContent {
			t.Errorf("OPTIONS without key = %d, want 204", rec.Code)
		}
	})
}

func TestOversizedBodyIsRejected(t *testing.T) {
	h := Middleware(hardeningConfig(nil)) // MaxBodyBytes = 64
	big := `{"sessionId":"` + strings.Repeat("x", 200) + `"}`
	for _, p := range []string{"/agent/api/clear", "/agent/api/chat"} {
		rec := doRequest(t, h, http.MethodPost, p, big, nil)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s oversized = %d, want 413", p, rec.Code)
		}
	}
}

func TestMalformedBodyIsRejected(t *testing.T) {
	h := Middleware(hardeningConfig(nil))
	rec := doRequest(t, h, http.MethodPost, "/agent/api/clear", "{not json", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST malformed = %d, want 400", rec.Code)
	}
}

func TestChatRateLimitPerIP(t *testing.T) {
	h := Middleware(hardeningConfig(func(c *AgentConfig) { c.RateLimitPerMinute = 2 }))
	big := `{"sessionId":"` + strings.Repeat("x", 200) + `"}` // 413, but still counted
	want := []int{http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests}
	for i, w := range want {
		rec := doRequest(t, h, http.MethodPost, "/agent/api/chat", big, nil)
		if rec.Code != w {
			t.Errorf("request %d = %d, want %d", i+1, rec.Code, w)
		}
	}
	// Spoofing X-Forwarded-For from the same untrusted public peer (192.0.2.1) must not bypass the limit.
	spoofed := doRequest(t, h, http.MethodPost, "/agent/api/chat", big, map[string]string{"X-Forwarded-For": "203.0.113.9"})
	if spoofed.Code != http.StatusTooManyRequests {
		t.Errorf("spoofed XFF from untrusted peer = %d, want 429", spoofed.Code)
	}
	// A different client IP behind a trusted proxy gets its own budget.
	req := httptest.NewRequest(http.MethodPost, "/agent/api/chat", strings.NewReader(big))
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusTooManyRequests {
		t.Errorf("other IP via trusted proxy = 429, want its own budget")
	}
}

func TestClientIPIgnoresPortAndHonoursForwardedFor(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.7:4444"
	if got := clientIP(req); got != "198.51.100.7" {
		t.Errorf("clientIP = %q, want host without port", got)
	}
	// Untrusted public peer: X-Forwarded-For is ignored.
	req.Header.Set("X-Forwarded-For", "203.0.113.5, 10.0.0.1")
	if got := clientIP(req); got != "198.51.100.7" {
		t.Errorf("clientIP from untrusted peer with XFF = %q, want direct peer 198.51.100.7", got)
	}
	// Trusted private peer: walks XFF right-to-left skipping trusted 10.0.0.1.
	req.RemoteAddr = "10.0.0.2:4444"
	if got := clientIP(req); got != "203.0.113.5" {
		t.Errorf("clientIP from trusted peer with XFF = %q, want 203.0.113.5", got)
	}
}
