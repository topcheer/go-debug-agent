package debugagent

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// HTTP request ring buffer
var (
	httpBuffer     []httpRecord
	httpBufferLock sync.Mutex
)

const httpBufferMaxSize = 500

// Cumulative counters behind get_metric_history (request_rate,
// request_latency_ms, response_4xx_rate, response_5xx_rate).
var (
	httpTotalsMu sync.Mutex
	httpTotals   struct {
		count      uint64
		durationMs float64
		status5xx  uint64
		status4xx  uint64
	}
)

type httpRecord struct {
	Timestamp  time.Time
	Method     string
	Path       string
	Status     int
	DurationMs float64
	Client     string
}

// RecordHTTPRequest records an HTTP request. Call this from your middleware.
func RecordHTTPRequest(method, path string, status int, durationMs float64, client string) {
	httpBufferLock.Lock()
	defer httpBufferLock.Unlock()

	httpBuffer = append(httpBuffer, httpRecord{
		Timestamp:  time.Now(),
		Method:     method,
		Path:       path,
		Status:     status,
		DurationMs: durationMs,
		Client:     client,
	})
	if len(httpBuffer) > httpBufferMaxSize {
		httpBuffer = httpBuffer[len(httpBuffer)-httpBufferMaxSize:]
	}

	httpTotalsMu.Lock()
	httpTotals.count++
	httpTotals.durationMs += durationMs
	switch {
	case status >= 500:
		httpTotals.status5xx++
	case status >= 400:
		httpTotals.status4xx++
	}
	httpTotalsMu.Unlock()
}

// activeEntry is one in-flight request as reported by get_active_requests.
type activeEntry struct {
	Method    string    `json:"method"`
	Path      string    `json:"path"`
	Client    string    `json:"client"`
	AgeMs     float64   `json:"age_ms"`
	StartedAt time.Time `json:"started_at"`
}

// In-flight requests between BeginRequest and the returned end function.
type activeRequest struct {
	id      uint64
	method  string
	path    string
	client  string
	started time.Time
}

var (
	activeMu   sync.RWMutex
	activeByID = map[uint64]*activeRequest{}
	activeSeq  uint64
)

// BeginRequest registers an in-flight HTTP request and returns the function to
// call when it completes. The end function removes the request from the
// in-flight table and records it (RecordHTTPRequest) with its real duration;
// calling it more than once is a no-op. Wrap your handlers with it:
//
//	end := debugagent.BeginRequest(r.Method, r.URL.Path, debugagent.ClientIP(r.RemoteAddr, r))
//	defer end(status)
func BeginRequest(method, path, client string) (end func(status int)) {
	rec := &activeRequest{id: atomic.AddUint64(&activeSeq, 1), method: method, path: path, client: client, started: time.Now()}
	activeMu.Lock()
	activeByID[rec.id] = rec
	activeMu.Unlock()
	var once sync.Once
	return func(status int) {
		once.Do(func() {
			activeMu.Lock()
			delete(activeByID, rec.id)
			activeMu.Unlock()
			RecordHTTPRequest(method, path, status, float64(time.Since(rec.started).Milliseconds()), client)
		})
	}
}

func activeSnapshot() []*activeRequest {
	activeMu.RLock()
	defer activeMu.RUnlock()
	out := make([]*activeRequest, 0, len(activeByID))
	for _, r := range activeByID {
		out = append(out, r)
	}
	return out
}

func httpBufferSnapshot() []httpRecord {
	httpBufferLock.Lock()
	defer httpBufferLock.Unlock()
	result := make([]httpRecord, len(httpBuffer))
	copy(result, httpBuffer)
	return result
}

func registerHTTPTrackerInspector() {
	RegisterTool("get_recent_requests", "Get recent HTTP requests from the in-memory ring buffer", map[string]ToolParam{
		"limit": {Type: "integer", Description: "Max results to return", Required: false},
	}, func(args map[string]any) (any, error) {
		reqs := httpBufferSnapshot()
		if limit, ok := args["limit"].(float64); ok && int(limit) < len(reqs) {
			reqs = reqs[len(reqs)-int(limit):]
		}
		// Reverse (most recent first)
		for i, j := 0, len(reqs)-1; i < j; i, j = i+1, j-1 {
			reqs[i], reqs[j] = reqs[j], reqs[i]
		}
		return map[string]any{"total": len(httpBuffer), "requests": reqs}, nil
	})

	RegisterTool("get_slow_requests", "Get slowest HTTP requests sorted by duration", map[string]ToolParam{
		"threshold_ms": {Type: "number", Description: "Minimum duration in ms", Required: false},
	}, func(args map[string]any) (any, error) {
		reqs := httpBufferSnapshot()
		if thr, ok := args["threshold_ms"].(float64); ok {
			var filtered []httpRecord
			for _, r := range reqs {
				if r.DurationMs >= thr {
					filtered = append(filtered, r)
				}
			}
			reqs = filtered
		}
		// Sort descending by duration
		for i := 0; i < len(reqs); i++ {
			for j := i + 1; j < len(reqs); j++ {
				if reqs[j].DurationMs > reqs[i].DurationMs {
					reqs[i], reqs[j] = reqs[j], reqs[i]
				}
			}
		}
		maxReturn := 20
		if len(reqs) > maxReturn {
			reqs = reqs[:maxReturn]
		}
		return map[string]any{"count": len(reqs), "requests": reqs}, nil
	})

	RegisterTool("get_active_requests", "HTTP requests in flight right now, oldest first, with age; only requests wrapped with BeginRequest are tracked. Long-lived entries point at stuck handlers or slow downstream calls", map[string]ToolParam{
		"limit":           {Type: "integer", Description: "Max requests to return (default 20)", Required: false},
		"min_duration_ms": {Type: "number", Description: "Only requests in flight for at least this long", Required: false},
	}, func(args map[string]any) (any, error) {
		limit := 20
		if v, ok := args["limit"].(float64); ok && v > 0 {
			limit = int(v)
		}
		minMs := 0.0
		if v, ok := args["min_duration_ms"].(float64); ok && v > 0 {
			minMs = v
		}
		now := time.Now()
		active := activeSnapshot()
		total := len(active)
		oldest := 0.0
		stuck := 0
		entries := make([]activeEntry, 0, total)
		for _, r := range active {
			age := float64(now.Sub(r.started).Milliseconds())
			if age > oldest {
				oldest = age
			}
			if age > 30000 {
				stuck++
			}
			if age >= minMs {
				entries = append(entries, activeEntry{Method: r.method, Path: r.path, Client: r.client, AgeMs: age, StartedAt: r.started})
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].AgeMs > entries[j].AgeMs })
		if len(entries) > limit {
			entries = entries[:limit]
		}
		warnings := []string{}
		if stuck > 0 {
			warnings = append(warnings, fmt.Sprintf("%d request(s) in flight for more than 30 s", stuck))
		}
		return map[string]any{
			"total":         total,
			"oldest_age_ms": oldest,
			"requests":      entries,
			"tracking_hint": "in-flight tracking needs handlers wrapped with debugagent.BeginRequest",
			"warnings":      warnings,
		}, nil
	})

	RegisterTool("get_error_requests", "Get all error requests (4xx/5xx status codes)", nil, func(args map[string]any) (any, error) {
		reqs := httpBufferSnapshot()
		var errors []httpRecord
		for _, r := range reqs {
			if r.Status >= 400 {
				errors = append(errors, r)
			}
		}
		return map[string]any{"count": len(errors), "requests": errors}, nil
	})

	RegisterTool("get_request_stats", "Get HTTP request statistics: count, P50/P95/P99 latency, error rate", nil, func(args map[string]any) (any, error) {
		reqs := httpBufferSnapshot()
		if len(reqs) == 0 {
			return map[string]any{"message": "No requests recorded yet"}, nil
		}
		// Sort durations
		durations := make([]float64, len(reqs))
		for i, r := range reqs {
			durations[i] = r.DurationMs
		}
		for i := 0; i < len(durations); i++ {
			for j := i + 1; j < len(durations); j++ {
				if durations[j] < durations[i] {
					durations[i], durations[j] = durations[j], durations[i]
				}
			}
		}
		n := len(durations)
		pct := func(p float64) float64 { return durations[nearestRankIndex(p, n)] }
		errorCount := 0
		for _, r := range reqs {
			if r.Status >= 400 {
				errorCount++
			}
		}
		return map[string]any{
			"total_requests": n,
			"error_count":    errorCount,
			"error_rate":     fmt.Sprintf("%.1f%%", float64(errorCount)/float64(n)*100),
			"latency_ms": map[string]float64{
				"min": durations[0],
				"p50": pct(0.5),
				"p95": pct(0.95),
				"p99": pct(0.99),
				"max": durations[n-1],
			},
		}, nil
	})
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// nearestRankIndex maps a percentile p in [0, 1] onto an index of n sorted
// values using the nearest-rank definition (ceil(p*n)-1, clamped to [0, n-1]).
// int(p*n)-1 was used before: it is -1 for a single value and one rank too
// low whenever p*n is not an integer.
func nearestRankIndex(p float64, n int) int {
	if n <= 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	// Floating point can make p*n land just below an integer (0.99*100 =
	// 99.00000000000001 is fine, but 0.29*100 = 28.999999999999996 is not);
	// round to the nearest integer first so ceil is taken on the intended value.
	if frac := p*float64(n) - math.Round(p*float64(n)); math.Abs(frac) < 1e-9 {
		idx = int(math.Round(p*float64(n))) - 1
	}
	return max(0, min(idx, n-1))
}
