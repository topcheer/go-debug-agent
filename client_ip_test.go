package debugagent

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func withTrustedProxiesEnv(t *testing.T, val string) {
	t.Helper()
	old := getenv
	getenv = func(k string) string {
		if k == trustedProxiesEnv {
			return val
		}
		return old(k)
	}
	t.Cleanup(func() {
		getenv = old
		defaultProxiesMu.Lock()
		defaultProxiesLoaded = false
		defaultProxiesRaw = ""
		defaultProxiesList = nil
		defaultProxiesMu.Unlock()
	})
}

func TestClientIPTrustedProxyRules(t *testing.T) {
	withTrustedProxiesEnv(t, "")

	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string][]string
		want       string
	}{
		{
			name:       "no header uses direct public peer",
			remoteAddr: "198.51.100.7:4444",
			want:       "198.51.100.7",
		},
		{
			name:       "no header uses direct loopback peer",
			remoteAddr: "127.0.0.1:4444",
			want:       "127.0.0.1",
		},
		{
			name:       "untrusted public peer ignores spoofed XFF",
			remoteAddr: "198.51.100.7:4444",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4"}},
			want:       "198.51.100.7",
		},
		{
			name:       "link-local metadata IPv4 is not trusted",
			remoteAddr: "169.254.169.254:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4"}},
			want:       "169.254.169.254",
		},
		{
			name:       "loopback peer picks rightmost untrusted hop",
			remoteAddr: "127.0.0.1:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4, 5.6.7.8"}},
			want:       "5.6.7.8",
		},
		{
			name:       "private 10/8 peer skips trusted proxy from right",
			remoteAddr: "10.0.0.2:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4, 10.0.0.1"}},
			want:       "1.2.3.4",
		},
		{
			name:       "private 10/8 peer ignores spoofed left hop beyond first untrusted",
			remoteAddr: "10.0.0.2:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"9.9.9.9, 1.2.3.4, 10.0.0.1"}},
			want:       "1.2.3.4",
		},
		{
			name:       "private 172.16/12 and 192.168/16 peers are trusted",
			remoteAddr: "172.16.5.4:8080",
			headers:    map[string][]string{"X-Forwarded-For": {"198.51.100.9, 192.168.1.1"}},
			want:       "198.51.100.9",
		},
		{
			name:       "ipv6 loopback peer with brackets and port skips trusted hop",
			remoteAddr: "[::1]:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"2001:db8::1, 10.0.0.9"}},
			want:       "2001:db8::1",
		},
		{
			name:       "ipv6 link-local peer strips zone id and trusts XFF",
			remoteAddr: "[fe80::1%eth0]:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"[2001:db8::2]:5555, fc00::1"}},
			want:       "2001:db8::2",
		},
		{
			name:       "ipv6 link-local without header strips zone id and brackets",
			remoteAddr: "[fe80::1%en0]:1234",
			want:       "fe80::1",
		},
		{
			name:       "ipv4-mapped ipv6 loopback is unmapped and trusted",
			remoteAddr: "[::ffff:127.0.0.1]:9000",
			headers:    map[string][]string{"X-Forwarded-For": {"198.51.100.5"}},
			want:       "198.51.100.5",
		},
		{
			name:       "ignores X-Real-IP and CF-Connecting-IP even from trusted peer",
			remoteAddr: "127.0.0.1:1234",
			headers: map[string][]string{
				"X-Real-IP":        {"198.51.100.8"},
				"CF-Connecting-IP": {"198.51.100.9"},
			},
			want: "127.0.0.1",
		},
		{
			name:       "stops at invalid entry and returns last valid",
			remoteAddr: "10.0.0.2:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4, not-an-ip, 10.0.0.1"}},
			want:       "10.0.0.1",
		},
		{
			name:       "all invalid XFF falls back to direct peer",
			remoteAddr: "10.0.0.2:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"garbage"}},
			want:       "10.0.0.2",
		},
		{
			name:       "all trusted hops returns leftmost trusted hop",
			remoteAddr: "10.0.0.2:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"192.168.1.50, 10.0.0.1"}},
			want:       "192.168.1.50",
		},
		{
			name:       "multiple X-Forwarded-For header lines handled right-to-left",
			remoteAddr: "127.0.0.1:1234",
			headers:    map[string][]string{"X-Forwarded-For": {"1.2.3.4", "5.6.7.8"}},
			want:       "5.6.7.8",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/agent/api/chat", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, vals := range tc.headers {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			if got := ClientIP(req.RemoteAddr, req); got != tc.want {
				t.Errorf("ClientIP(remote=%q, headers=%v) = %q, want %q", tc.remoteAddr, tc.headers, got, tc.want)
			}
		})
	}
}

func TestClientIPTrustedProxiesAllowlistAndCIDR(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/agent/api/chat", nil)
	req.RemoteAddr = "203.0.113.10:5555"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")

	// Empty allowlist: 203.0.113.10 is untrusted -> returns 203.0.113.10.
	withTrustedProxiesEnv(t, "")
	if got := ClientIP(req.RemoteAddr, req); got != "203.0.113.10" {
		t.Errorf("empty allowlist: ClientIP = %q, want 203.0.113.10", got)
	}

	// Single IP allowlist: 203.0.113.10 is trusted -> returns 198.51.100.7.
	withTrustedProxiesEnv(t, "203.0.113.10")
	if got := ClientIP(req.RemoteAddr, req); got != "198.51.100.7" {
		t.Errorf("single IP allowlist: ClientIP = %q, want 198.51.100.7", got)
	}
	if cfg := DefaultConfig(); cfg.TrustedProxies != "203.0.113.10" {
		t.Errorf("DefaultConfig().TrustedProxies = %q, want 203.0.113.10", cfg.TrustedProxies)
	}

	// CIDR prefix allowlist + invalid entries: invalid entries warn and are ignored, valid CIDR works.
	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	withTrustedProxiesEnv(t, "not-a-cidr, 203.0.113.0/24, 999.999.999.999/8")
	cidrReq := httptest.NewRequest(http.MethodPost, "/agent/api/chat", nil)
	cidrReq.RemoteAddr = "203.0.113.42:5555"
	cidrReq.Header.Set("X-Forwarded-For", "198.51.100.7, 203.0.113.99")
	if got := ClientIP(cidrReq.RemoteAddr, cidrReq); got != "198.51.100.7" {
		t.Errorf("CIDR allowlist: ClientIP = %q, want 198.51.100.7", got)
	}
	if !strings.Contains(logBuf.String(), "DEBUG_AGENT_TRUSTED_PROXIES") {
		t.Errorf("expected startup warning for invalid DEBUG_AGENT_TRUSTED_PROXIES entry, got %q", logBuf.String())
	}
}

func TestMiddlewareRateLimitUsesTrustedProxyClientIP(t *testing.T) {
	big := `{"sessionId":"` + strings.Repeat("x", 200) + `"}` // hits 413 when allowed by rate limiter

	postChat := func(h http.Handler, remoteAddr, xff string) int {
		req := httptest.NewRequest(http.MethodPost, "/agent/api/chat", strings.NewReader(big))
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("two clients behind same trusted proxy get separate quotas", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) { c.RateLimitPerMinute = 2 }))
		// Client A uses its 2-request quota via proxy 10.0.0.2.
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.10"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("client A req 1 = %d, want 413", code)
		}
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.10"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("client A req 2 = %d, want 413", code)
		}
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.10"); code != http.StatusTooManyRequests {
			t.Fatalf("client A req 3 = %d, want 429", code)
		}
		// Client B behind the exact same proxy still has its own quota of 2.
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.20"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("client B req 1 = %d, want 413", code)
		}
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.20"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("client B req 2 = %d, want 413", code)
		}
		if code := postChat(h, "10.0.0.2:1234", "198.51.100.20"); code != http.StatusTooManyRequests {
			t.Fatalf("client B req 3 = %d, want 429", code)
		}
	})

	t.Run("same client spoofing left-side XFF behind trusted proxy cannot gain extra quota", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) { c.RateLimitPerMinute = 2 }))
		spoofedChains := []string{
			"1.1.1.1, 198.51.100.30",
			"2.2.2.2, 198.51.100.30",
			"3.3.3.3, 198.51.100.30",
		}
		want := []int{http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests}
		for i, xff := range spoofedChains {
			if code := postChat(h, "127.0.0.1:4444", xff); code != want[i] {
				t.Errorf("request %d (xff=%q) = %d, want %d", i+1, xff, code, want[i])
			}
		}
	})

	t.Run("untrusted public peer spoofing XFF cannot bypass rate limit", func(t *testing.T) {
		h := Middleware(hardeningConfig(func(c *AgentConfig) { c.RateLimitPerMinute = 2 }))
		spoofed := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"}
		want := []int{http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests}
		for i, fakeIP := range spoofed {
			if code := postChat(h, "192.0.2.1:5000", fakeIP); code != want[i] {
				t.Errorf("spoofed request %d (xff=%q) = %d, want %d", i+1, fakeIP, code, want[i])
			}
		}
	})

	t.Run("configured public reverse proxy CIDR separates client quotas", func(t *testing.T) {
		hTrusted := Middleware(hardeningConfig(func(c *AgentConfig) {
			c.RateLimitPerMinute = 1
			c.TrustedProxies = "203.0.113.0/24"
		}))
		if code := postChat(hTrusted, "203.0.113.10:443", "198.51.100.40"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("trusted proxy client 1 = %d, want 413", code)
		}
		if code := postChat(hTrusted, "203.0.113.10:443", "198.51.100.41"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("trusted proxy client 2 = %d, want 413 (separate quota)", code)
		}

		// Without TrustedProxies, both clients are collapsed into proxy IP 203.0.113.10 and share one quota.
		hUntrusted := Middleware(hardeningConfig(func(c *AgentConfig) {
			c.RateLimitPerMinute = 1
		}))
		if code := postChat(hUntrusted, "203.0.113.10:443", "198.51.100.40"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("untrusted proxy req 1 = %d, want 413", code)
		}
		if code := postChat(hUntrusted, "203.0.113.10:443", "198.51.100.41"); code != http.StatusTooManyRequests {
			t.Fatalf("untrusted proxy req 2 = %d, want 429 (shared proxy quota)", code)
		}
	})
}
