package debugagent

import (
	"fmt"
	"math"
	"testing"
)

// M8 step 1, item 2 (percentile with a negative index). get_request_stats
// indexed the sorted durations with int(p*n)-1, which is -1 for a single
// request (panic, reported as "tool get_request_stats panicked") and one rank
// too low for every other n (p95 of [12.5, 30] came back as 12.5).
func withHTTPRecords(t *testing.T, records []httpRecord) {
	t.Helper()
	httpBufferLock.Lock()
	saved := httpBuffer
	httpBuffer = records
	httpBufferLock.Unlock()
	t.Cleanup(func() {
		httpBufferLock.Lock()
		httpBuffer = saved
		httpBufferLock.Unlock()
	})
}

func requestStatsLatency(t *testing.T) map[string]float64 {
	t.Helper()
	initInspectors()
	res, ok := ExecuteTool("get_request_stats", nil).(map[string]any)
	if !ok {
		t.Fatalf("get_request_stats returned %T", res)
	}
	if err, present := res["error"]; present {
		t.Fatalf("get_request_stats returned an error: %v", err)
	}
	latency, ok := res["latency_ms"].(map[string]float64)
	if !ok {
		t.Fatalf("latency_ms = %T, want map[string]float64", res["latency_ms"])
	}
	return latency
}

func TestM8Item2_RequestStatsOneRequestDoesNotPanic(t *testing.T) {
	withHTTPRecords(t, []httpRecord{{Method: "GET", Path: "/one", Status: 200, DurationMs: 12.5}})
	latency := requestStatsLatency(t)
	for _, key := range []string{"min", "p50", "p95", "p99", "max"} {
		if latency[key] != 12.5 {
			t.Errorf("%s = %v, want 12.5 (the only request)", key, latency[key])
		}
	}
}

func TestM8Item2_RequestStatsPercentilesUseNearestRank(t *testing.T) {
	// Ten sorted requests, 10 ms apart; the nearest rank of p50 is the 5th,
	// of p95 and p99 the 10th (the maximum).
	records := make([]httpRecord, 0, 10)
	for i := 1; i <= 10; i++ {
		records = append(records, httpRecord{Method: "GET", Path: fmt.Sprintf("/r%d", i), Status: 200, DurationMs: float64(i * 10)})
	}
	withHTTPRecords(t, records)
	latency := requestStatsLatency(t)
	want := map[string]float64{"min": 10, "p50": 50, "p95": 100, "p99": 100, "max": 100}
	for key, w := range want {
		if latency[key] != w {
			t.Errorf("%s = %v, want %v", key, latency[key], w)
		}
	}

	// Two requests: p50 is the lower, p95 and p99 the higher.
	withHTTPRecords(t, []httpRecord{
		{Method: "GET", Path: "/a", Status: 200, DurationMs: 12.5},
		{Method: "GET", Path: "/b", Status: 200, DurationMs: 30},
	})
	latency = requestStatsLatency(t)
	want = map[string]float64{"min": 12.5, "p50": 12.5, "p95": 30, "p99": 30, "max": 30}
	for key, w := range want {
		if latency[key] != w {
			t.Errorf("(two requests) %s = %v, want %v", key, latency[key], w)
		}
	}
}

func TestM8Item2_NearestRankHelperBounds(t *testing.T) {
	cases := []struct {
		p    float64
		n    int
		want int
	}{
		{0.5, 1, 0}, {0.95, 1, 0}, {0.99, 1, 0},
		{0.5, 2, 0}, {0.95, 2, 1}, {0.99, 2, 1},
		{0.5, 10, 4}, {0.95, 10, 9}, {0.99, 10, 9},
		{0.5, 100, 49}, {0.95, 100, 94}, {0.99, 100, 98}, {0.99, 1000, 989},
	}
	for _, c := range cases {
		if got := nearestRankIndex(c.p, c.n); got != c.want {
			t.Errorf("nearestRankIndex(%v, %d) = %d, want %d", c.p, c.n, got, c.want)
		}
	}
	// Float rounding must never push the index past the last element.
	for n := 1; n <= 64; n++ {
		for _, p := range []float64{0.5, 0.95, 0.99} {
			idx := nearestRankIndex(p, n)
			if idx < 0 || idx >= n {
				t.Errorf("nearestRankIndex(%v, %d) = %d, out of [0, %d)", p, n, idx, n-1)
			}
			if want := int(math.Ceil(p*float64(n))) - 1; idx != want && want >= 0 && want < n {
				t.Errorf("nearestRankIndex(%v, %d) = %d, want %d", p, n, idx, want)
			}
		}
	}
}
