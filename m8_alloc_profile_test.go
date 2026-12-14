package debugagent

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// M8 step 3: get_alloc_profile against its contract. Go's heap profile counts
// since the process started: window_seconds is null, since is the process
// start, the figures are sampled (runtime.MemProfileRate) and every site also
// carries the bytes still alive.

// numAny reads a JSON-style number whether the Go value is an int64 (before
// marshaling) or a float64 (after).
func numAny(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func allocateForProfile(n int) {
	for i := 0; i < n; i++ {
		_ = make([]byte, 64*1024)
	}
	keep := make([][]byte, 0, n)
	for i := 0; i < n; i++ {
		keep = append(keep, make([]byte, 128*1024))
	}
	_ = keep
}

func TestM8AllocProfile_DefaultArguments(t *testing.T) {
	initInspectors()
	allocateForProfile(300)

	start := time.Now()
	res := runToolObject(t, "get_alloc_profile", nil)
	elapsed := time.Since(start)
	t.Logf("get_alloc_profile read cost: %v", elapsed)

	assertKeysPresent(t, "get_alloc_profile", res,
		"available", "window_seconds", "since", "total_bytes", "sampled", "sites", "truncated", "message", "error", "go")
	if res["available"] != true {
		t.Errorf("available = %v, want true (runtime.MemProfileRate is %d)", res["available"], runtime.MemProfileRate)
	}
	if res["window_seconds"] != nil {
		t.Errorf("window_seconds = %v, want null (Go's heap profile has no window)", res["window_seconds"])
	}
	since, ok := res["since"].(string)
	if !ok {
		t.Fatalf("since = %v, want the process start as RFC 3339", res["since"])
	}
	if _, err := time.Parse(time.RFC3339, since); err != nil {
		t.Errorf("since = %q is not RFC 3339", since)
	}
	if res["sampled"] != true {
		t.Errorf("sampled = %v, want true", res["sampled"])
	}
	total, ok := numAny(res["total_bytes"])
	if !ok || total <= 0 {
		t.Errorf("total_bytes = %v, want a positive number after allocating", res["total_bytes"])
	}
	sites, ok := res["sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("sites = %v, want entries", res["sites"])
	}
	if len(sites) > 20 {
		t.Errorf("default limit exceeded: %d sites", len(sites))
	}
	var sawTestSite bool
	for i, s := range sites {
		for _, k := range []string{"function", "file", "line", "bytes", "count", "inuse_bytes"} {
			if _, ok := s[k]; !ok {
				t.Errorf("sites[%d].%s missing: %v", i, k, s)
			}
		}
		if i > 0 {
			prev, _ := numAny(sites[i-1]["bytes"])
			cur, _ := numAny(s["bytes"])
			if cur > prev {
				t.Errorf("sites not sorted by bytes: %v before %v", prev, cur)
			}
		}
		if fn, _ := s["function"].(string); strings.Contains(fn, "allocateForProfile") {
			sawTestSite = true
		}
	}
	if !sawTestSite {
		t.Errorf("no site attributed to this test's allocations: %v", sites)
	}
	if res["truncated"] != (len(sites) == 20) && len(sites) >= 20 {
		t.Errorf("truncated = %v with %d sites", res["truncated"], len(sites))
	}
	if res["message"] != nil || res["error"] != nil {
		t.Errorf("message/error = %v/%v, want null", res["message"], res["error"])
	}
	goSection, _ := res["go"].(map[string]any)
	if rate, _ := numAny(goSection["sample_rate"]); int(rate) != runtime.MemProfileRate {
		t.Errorf("go.sample_rate = %v, want %d", goSection["sample_rate"], runtime.MemProfileRate)
	}
	if elapsed > 2*time.Second {
		t.Errorf("one read took %v; the profile must stay cheap", elapsed)
	}
}

func TestM8AllocProfile_LimitAndUnusedDuration(t *testing.T) {
	initInspectors()
	res := runToolObject(t, "get_alloc_profile", map[string]any{"limit": float64(1), "duration_seconds": float64(3)})
	sites := res["sites"].([]map[string]any)
	if len(sites) != 1 {
		t.Errorf("limit 1: %d sites", len(sites))
	}
	if res["window_seconds"] != nil {
		t.Errorf("duration_seconds must not open a window in Go; window_seconds = %v", res["window_seconds"])
	}
	if res["truncated"] != true {
		t.Errorf("truncated = %v, want true (more sites exist)", res["truncated"])
	}
	assertDefinitionParams(t, "get_alloc_profile", "duration_seconds", "limit")
}
