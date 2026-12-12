package debugagent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func setupEndpointTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	initInspectors()
	SetAllowMutating(false)

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	oldGetenv := getenv
	getenv = func(k string) string {
		if k == "PORT" {
			return port
		}
		if k == "DEBUG_AGENT_ENDPOINT_ALLOWED_HOSTS" {
			return ""
		}
		return oldGetenv(k)
	}
	t.Cleanup(func() { getenv = oldGetenv })
	return srv
}

func TestEndpointTestRejectsHostHijackAndDisallowedURLs(t *testing.T) {
	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	disallowed := []string{
		"x@evil.com/",
		"x@evil.invalid/",
		"@evil.invalid/secret",
		"x@127.0.0.1:1/",
		"http://evil.invalid/secret",
		"https://169.254.169.254/latest/meta-data/",
		"http://localhost.evil.invalid/",
		"http://0.0.0.0:8080/",
		"file:///etc/passwd",
		"//evil.invalid/secret",
	}

	for _, p := range disallowed {
		t.Run(p, func(t *testing.T) {
			res, ok := ExecuteTool("test_endpoint", map[string]any{
				"method": "GET",
				"path":   p,
			}).(map[string]any)
			if !ok {
				t.Fatalf("test_endpoint(%q) returned %T, want map", p, res)
			}
			errMsg, _ := res["error"].(string)
			if !strings.Contains(errMsg, "endpoint target rejected") {
				encoded, _ := json.Marshal(res)
				t.Errorf("test_endpoint(%q) = %s, want error containing %q", p, encoded, "endpoint target rejected")
			}
		})
	}
}

func TestBatchTestEndpointsRejectsHostHijackAndDisallowedURLs(t *testing.T) {
	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	res, ok := ExecuteTool("batch_test_endpoints", map[string]any{
		"tests": []any{
			map[string]any{"method": "GET", "path": "/ok", "expected_status": float64(200)},
			map[string]any{"method": "GET", "path": "x@evil.invalid/"},
			map[string]any{"method": "GET", "path": "http://evil.invalid/secret"},
			map[string]any{"method": "GET", "path": "file:///etc/passwd"},
		},
	}).(map[string]any)
	if !ok {
		t.Fatalf("batch_test_endpoints returned %T, want map", res)
	}
	if res["passed"] != 1 || res["failed"] != 3 {
		encoded, _ := json.Marshal(res)
		t.Fatalf("batch_test_endpoints summary = %s, want passed=1 failed=3", encoded)
	}
	results, _ := res["results"].([]map[string]any)
	if len(results) != 4 {
		t.Fatalf("len(results) = %d, want 4", len(results))
	}
	for _, idx := range []int{1, 2, 3} {
		errMsg, _ := results[idx]["error"].(string)
		if !strings.Contains(errMsg, "endpoint target rejected") {
			t.Errorf("results[%d] error = %q, want it to contain %q", idx, errMsg, "endpoint target rejected")
		}
		if results[idx]["passed"] != false {
			t.Errorf("results[%d] passed = %v, want false", idx, results[idx]["passed"])
		}
	}
}

func TestEndpointTestAllowsLoopbackAndExplicitAllowedHosts(t *testing.T) {
	srv := setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("loopback-ok"))
	}))
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")

	// Relative path (including '@' inside a path segment) and absolute loopback URLs are allowed.
	for _, target := range []string{"/ok", "/users/alice@example.com", srv.URL + "/ok", "http://localhost:" + port + "/ok"} {
		res := ExecuteTool("test_endpoint", map[string]any{"method": "GET", "path": target}).(map[string]any)
		if res["status"] != http.StatusOK || res["body"] != "loopback-ok" {
			encoded, _ := json.Marshal(res)
			t.Errorf("test_endpoint(%q) = %s, want 200 loopback-ok", target, encoded)
		}
	}

	// Explicit allowlist permits exact case-insensitive host match only.
	baseGetenv := getenv
	getenv = func(k string) string {
		if k == "DEBUG_AGENT_ENDPOINT_ALLOWED_HOSTS" {
			return "Staging.Example.Invalid, api.internal.invalid "
		}
		return baseGetenv(k)
	}
	t.Cleanup(func() { getenv = baseGetenv })

	// Exact match passes target validation (fails only on DNS/connect, not target rejection).
	allowedRes := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "http://staging.example.invalid/ok",
	}).(map[string]any)
	if errMsg, _ := allowedRes["error"].(string); strings.Contains(errMsg, "endpoint target rejected") {
		t.Errorf("allowlisted host was unexpectedly rejected: %v", allowedRes)
	}

	// Subdomain of an allowlisted host is still rejected.
	subRes := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "http://sub.staging.example.invalid/ok",
	}).(map[string]any)
	if errMsg, _ := subRes["error"].(string); !strings.Contains(errMsg, "endpoint target rejected") {
		t.Errorf("subdomain of allowlisted host = %v, want endpoint target rejected", subRes)
	}

	// Relative-path userinfo hijack is still rejected even when the hijacked host is allowlisted.
	hijackRes := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "x@staging.example.invalid/",
	}).(map[string]any)
	if errMsg, _ := hijackRes["error"].(string); !strings.Contains(errMsg, "endpoint target rejected") {
		t.Errorf("relative userinfo hijack to allowlisted host = %v, want endpoint target rejected", hijackRes)
	}
}

func TestEndpointTestBlocksRedirectToUnvalidatedHost(t *testing.T) {
	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect-evil":
			http.Redirect(w, r, "http://evil.invalid/secret", http.StatusFound)
		case "/redirect-local":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("reached-final"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	// Redirect to disallowed host must be rejected before following.
	res := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "/redirect-evil",
	}).(map[string]any)
	encoded, _ := json.Marshal(res)
	if !strings.Contains(string(encoded), "endpoint target rejected") {
		t.Errorf("test_endpoint redirect to evil.invalid = %s, want endpoint target rejected", encoded)
	}

	// Batch tool must also block redirect to disallowed host.
	batchRes := ExecuteTool("batch_test_endpoints", map[string]any{
		"tests": []any{
			map[string]any{"method": "GET", "path": "/redirect-evil"},
		},
	}).(map[string]any)
	batchEncoded, _ := json.Marshal(batchRes)
	if batchRes["failed"] != 1 || !strings.Contains(string(batchEncoded), "endpoint target rejected") {
		t.Errorf("batch_test_endpoints redirect to evil.invalid = %s, want failed=1 with endpoint target rejected", batchEncoded)
	}

	// Redirect to another loopback path still succeeds.
	okRes := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "/redirect-local",
	}).(map[string]any)
	if okRes["status"] != http.StatusOK || okRes["body"] != "reached-final" {
		okEncoded, _ := json.Marshal(okRes)
		t.Errorf("test_endpoint redirect to /final = %s, want 200 reached-final", okEncoded)
	}
}

func TestEndpointTestCapsResponseBodyRead(t *testing.T) {
	const oneMiB = 1 << 20
	var streamBytesWritten atomic.Int64

	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/huge":
			w.WriteHeader(http.StatusOK)
			chunk := make([]byte, 64*1024)
			for i := range chunk {
				chunk[i] = 'A'
			}
			for written := 0; written < 2*oneMiB; written += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		case "/stream":
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			chunk := make([]byte, 64*1024)
			for i := range chunk {
				chunk[i] = 'B'
			}
			for total := 0; total < 16*oneMiB; total += len(chunk) {
				n, err := w.Write(chunk)
				streamBytesWritten.Add(int64(n))
				if flusher != nil {
					flusher.Flush()
				}
				if err != nil {
					return
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	res := ExecuteTool("test_endpoint", map[string]any{
		"method": "GET",
		"path":   "/huge",
	}).(map[string]any)
	if res["status"] != http.StatusOK {
		t.Fatalf("test_endpoint(/huge) status = %v, want 200", res["status"])
	}
	bodySize, ok := res["body_size"].(int)
	if !ok {
		t.Fatalf("body_size = %T (%v), want int", res["body_size"], res["body_size"])
	}
	if bodySize > oneMiB {
		t.Errorf("test_endpoint(/huge) body_size = %d, want <= %d (response body read must be capped)", bodySize, oneMiB)
	}

	batchRes := ExecuteTool("batch_test_endpoints", map[string]any{
		"tests": []any{
			map[string]any{"method": "GET", "path": "/stream", "expected_status": float64(200)},
		},
	}).(map[string]any)
	if batchRes["passed"] != 1 {
		encoded, _ := json.Marshal(batchRes)
		t.Fatalf("batch_test_endpoints(/stream) = %s, want passed=1", encoded)
	}
	if got := streamBytesWritten.Load(); got >= 8*oneMiB {
		t.Errorf("batch_test_endpoints(/stream) server wrote %d bytes (expected client to stop reading well under 8 MiB)", got)
	}
}
