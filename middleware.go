package debugagent

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sseHeartbeatInterval controls how often /api/chat emits an SSE comment
// heartbeat (": ping\n\n") while generating (C1.5). Package-level variable so
// tests can override it without changing production defaults.
var sseHeartbeatInterval = 15 * time.Second

// Middleware returns an http.Handler that serves the debug agent UI and API.
//
// Hardening, all controlled through AgentConfig (see config.go):
//   - Enabled=false  → every request under BasePath answers 404.
//   - RuntimeToggle   → SetEnabled / a switch file can close the gate while the
//     process runs; closed = every request answers 404, before CORS and auth.
//   - APIKey set     → UI and /api/* require the key (Bearer / X-API-Key /
//     ?api_key=); otherwise 401. With a key set, CORS is same-origin only
//     unless CORSOrigin is configured explicitly.
//   - MaxBodyBytes   → oversized POST bodies answer 413.
//   - RateLimitPerMinute → POST /api/chat is limited per client IP (429).
func Middleware(config *AgentConfig) http.Handler {
	cfg := config
	if cfg == nil {
		cfg = DefaultConfig()
	}
	if !cfg.Enabled {
		return http.NotFoundHandler()
	}
	engine := NewDebugEngine(cfg)
	configureRuntimeSwitch(cfg)
	recordAgentCORS(cfg)
	base := cfg.BasePath
	limiter := newRateLimiter(cfg.RateLimitPerMinute)
	trustedProxies := parseTrustedProxies(cfg.TrustedProxies)

	mux := http.NewServeMux()

	// Chat UI
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, renderChatPage(base))
	})
	mux.HandleFunc(base+"/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base+"/" || r.URL.Path == base {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, renderChatPage(base))
			return
		}
		http.NotFound(w, r)
	})

	// SSE streaming chat
	mux.HandleFunc(base+"/api/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(trustedProxies.resolveClientIP(r.RemoteAddr, r)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate limit exceeded, retry later"})
			return
		}

		var body struct {
			Message   string `json:"message"`
			SessionID string `json:"sessionId"`
		}
		if !decodeJSON(w, r, cfg.MaxBodyBytes, &body) {
			return
		}

		sessionID := body.SessionID
		if sessionID == "" {
			sessionID = "session-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		rc := http.NewResponseController(w)
		if err := rc.Flush(); err != nil && errors.Is(err, http.ErrNotSupported) && flusher != nil {
			flusher.Flush()
		}

		cancelled := newCancelFlag(r.Context())
		cb := &sseCallback{w: w, flusher: flusher, rc: rc, cancelled: cancelled}

		stopHeartbeat := make(chan struct{})
		var heartbeatWG sync.WaitGroup
		if interval := sseHeartbeatInterval; interval > 0 {
			heartbeatWG.Add(1)
			go func() {
				defer heartbeatWG.Done()
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-stopHeartbeat:
						return
					case <-r.Context().Done():
						cancelled.Cancel()
						return
					case <-ticker.C:
						cb.writePing()
						if cancelled.IsCancelled() {
							return
						}
					}
				}
			}()
		}

		engine.chatWithCancel(body.Message, sessionID, cb, cancelled)

		close(stopHeartbeat)
		heartbeatWG.Wait()
		cb.close()
	})

	// Clear conversation
	mux.HandleFunc(base+"/api/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SessionID string `json:"sessionId"`
		}
		if !decodeJSON(w, r, cfg.MaxBodyBytes, &body) {
			return
		}
		if body.SessionID != "" {
			engine.ClearSession(body.SessionID)
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
	})

	// Health check
	mux.HandleFunc(base+"/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "agent": "go-debug-agent"})
	})

	// List tools
	mux.HandleFunc(base+"/api/tools", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"tools": AllSchemas()})
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The runtime gate comes first: a closed agent looks exactly like one
		// that is not mounted (no CORS, no auth challenge, nothing cached).
		if !theSwitch.allows() {
			http.NotFound(w, r)
			return
		}

		setCORS(w, r, cfg)

		// Preflight never requires auth: browsers send no custom headers here.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !authorized(r, cfg.APIKey) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		mux.ServeHTTP(w, r)
	})
}

// authorized reports whether the request carries the configured API key.
// An empty configured key disables auth entirely.
func authorized(r *http.Request, apiKey string) bool {
	if apiKey == "" {
		return true
	}
	presented := r.Header.Get("X-API-Key")
	if presented == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			presented = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		}
	}
	if presented == "" {
		presented = r.URL.Query().Get("api_key")
	}
	if presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(apiKey)) == 1
}

// setCORS applies the configured CORS policy. With auth enabled and the default
// wildcard origin, no CORS headers are emitted (same-origin only), because a
// wildcard origin must never be combined with a bearer-protected endpoint.
func setCORS(w http.ResponseWriter, r *http.Request, cfg *AgentConfig) {
	origin := cfg.CORSOrigin
	if origin == "" {
		origin = "*"
	}
	if cfg.APIKey != "" && origin == "*" {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
	if origin != "*" {
		w.Header().Set("Vary", "Origin")
	}
}

// decodeJSON reads a JSON body with the configured size limit, writing 413/400
// and returning false on failure.
func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int, v any) bool {
	if maxBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, int64(maxBytes))
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		}
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// clientIP delegates to the exported ClientIP helper so all client-address
// lookups share a single implementation.
func clientIP(r *http.Request) string {
	return ClientIP(r.RemoteAddr, r)
}

// rateLimiter is a fixed-window per-IP limiter (requests per minute).
type rateLimiter struct {
	limit int
	mu    sync.Mutex
	hits  map[string]*rateWindow
}

type rateWindow struct {
	start time.Time
	count int
}

func newRateLimiter(perMinute int) *rateLimiter {
	return &rateLimiter{limit: perMinute, hits: map[string]*rateWindow{}}
}

func (l *rateLimiter) allow(ip string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Bound memory: reset the table if an attacker sprays source addresses.
	if len(l.hits) > 10000 {
		l.hits = map[string]*rateWindow{}
	}
	w, ok := l.hits[ip]
	if !ok || now.Sub(w.start) >= time.Minute {
		l.hits[ip] = &rateWindow{start: now, count: 1}
		return true
	}
	w.count++
	return w.count <= l.limit
}

// sseCallback implements ChatCallback for SSE streaming.
type sseCallback struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	flusher   http.Flusher
	rc        *http.ResponseController
	cancelled *cancelFlag
	closed    bool
}

func (c *sseCallback) writeRaw(payload string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.cancelled.IsCancelled() {
		return
	}
	if _, err := io.WriteString(c.w, payload); err != nil {
		c.cancelled.Cancel()
		return
	}
	if c.rc != nil {
		if err := c.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			c.cancelled.Cancel()
		}
	} else if c.flusher != nil {
		c.flusher.Flush()
	}
}

func (c *sseCallback) write(event string, data string) {
	c.writeRaw(fmt.Sprintf("event: %s\ndata: %s\n\n", event, data))
}

func (c *sseCallback) writePing() {
	c.writeRaw(": ping\n\n")
}

func (c *sseCallback) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *sseCallback) OnContent(chunk string) {
	encoded, _ := json.Marshal(chunk)
	c.write("content", string(encoded))
}

func (c *sseCallback) OnToolStart(toolName, args string) {
	c.write("tool_start", toolName)
}

func (c *sseCallback) OnToolResult(toolName, result string) {
	c.write("tool_result", toolName+": "+result)
}

func (c *sseCallback) OnComplete() {
	c.write("done", "")
}

func (c *sseCallback) OnError(message string) {
	c.write("error", message)
}

func (c *sseCallback) OnContextCompressed(original, compressed, removedRounds int) {
	info, _ := json.Marshal(map[string]int{
		"originalTokens":   original,
		"compressedTokens": compressed,
		"removedRounds":    removedRounds,
	})
	c.write("context_compressed", string(info))
}
