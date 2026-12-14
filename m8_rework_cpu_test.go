package debugagent

import (
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

// ─── CPU profile family ──────────────────────────────────────────────────────

func stopProfileForTest(t *testing.T) {
	t.Helper()
	cpuProfileMu.Lock()
	if cpuProfilingActive {
		pprof.StopCPUProfile()
		cpuProfilingActive = false
	}
	cpuProfileMu.Unlock()
}

func burnCPU(ms int) {
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	x := 0
	for time.Now().Before(deadline) {
		for i := 0; i < 10000; i++ {
			x += i
		}
	}
	_ = x
}

func TestM8Rework_StartCpuProfileReturnsAtOnce(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { stopProfileForTest(t) })

	start := time.Now()
	res := runToolObject(t, "start_cpu_profile", map[string]any{"duration_seconds": float64(2)})
	if time.Since(start) > time.Second {
		t.Fatalf("start_cpu_profile blocked for %v; it must return at once", time.Since(start))
	}
	assertKeysPresent(t, "start_cpu_profile", res, "status", "active", "duration_seconds", "started_at", "message", "error")
	if res["status"] != "started" || res["active"] != true || res["duration_seconds"] != 2 {
		t.Errorf("status/active/duration_seconds = %v/%v/%v", res["status"], res["active"], res["duration_seconds"])
	}
	if s, _ := res["started_at"].(string); s == "" {
		t.Errorf("started_at = %v, want RFC 3339", res["started_at"])
	}
	if res["error"] != nil {
		t.Errorf("error = %v, want null", res["error"])
	}

	again := runToolObject(t, "start_cpu_profile", map[string]any{"duration_seconds": float64(5)})
	if again["status"] != "already_running" || again["active"] != true || again["duration_seconds"] != 2 {
		t.Errorf("second start: status/active/duration_seconds = %v/%v/%v, want already_running/true/2 (the run in effect)", again["status"], again["active"], again["duration_seconds"])
	}

	burnCPU(150)
	stopped := runToolObject(t, "stop_cpu_profile", nil)
	assertKeysPresent(t, "stop_cpu_profile", stopped, "status", "elapsed_seconds", "total_samples", "top_functions", "message")
	if stopped["status"] != "stopped" {
		t.Errorf("status = %v, want stopped", stopped["status"])
	}
	if _, ok := stopped["elapsed_seconds"].(float64); !ok {
		t.Errorf("elapsed_seconds = %v, want a number", stopped["elapsed_seconds"])
	}
	if n, ok := stopped["total_samples"].(int); !ok || n <= 0 {
		t.Errorf("total_samples = %v, want a positive int after burning CPU", stopped["total_samples"])
	}
	fns, ok := stopped["top_functions"].([]map[string]any)
	if !ok || len(fns) == 0 {
		t.Fatalf("top_functions = %v, want entries", stopped["top_functions"])
	}
	for _, k := range []string{"function", "file", "line", "self_ms", "total_ms", "samples", "calls"} {
		if _, ok := fns[0][k]; !ok {
			t.Errorf("top_functions[0].%s missing: %v", k, fns[0])
		}
	}
	// The profile covers every goroutine: the burner ran on the test goroutine,
	// not on the one that called start.
	var sawBurner bool
	for _, f := range fns {
		if strings.Contains(f["function"].(string), "burnCPU") {
			sawBurner = true
		}
	}
	if !sawBurner {
		t.Errorf("no burnCPU frame in the profile; the profile must cover all goroutines: %v", fns)
	}
}

func TestM8Rework_StopCpuProfileWithoutRunReadsTheLastOne(t *testing.T) {
	initInspectors()
	cpuProfileMu.Lock()
	savedActive, savedFns, savedSamples, savedElapsed := cpuProfilingActive, lastTopFunctions, lastProfileSamples, lastProfileElapsed
	cpuProfilingActive, lastTopFunctions, lastProfileSamples, lastProfileElapsed = false, nil, 0, 0
	cpuProfileMu.Unlock()
	t.Cleanup(func() {
		cpuProfileMu.Lock()
		cpuProfilingActive, lastTopFunctions, lastProfileSamples, lastProfileElapsed = savedActive, savedFns, savedSamples, savedElapsed
		cpuProfileMu.Unlock()
	})

	never := runToolObject(t, "stop_cpu_profile", nil)
	assertKeysPresent(t, "stop_cpu_profile", never, "status", "elapsed_seconds", "total_samples", "top_functions", "message")
	if never["status"] != "not_running" || never["elapsed_seconds"] != nil || never["total_samples"] != nil || never["top_functions"] != nil {
		t.Errorf("never run: %v", never)
	}

	res := runToolObject(t, "start_cpu_profile", nil)
	if res["duration_seconds"] != 10 {
		t.Errorf("default duration_seconds = %v, want 10", res["duration_seconds"])
	}
	burnCPU(120)
	stopped := runToolObject(t, "stop_cpu_profile", nil)
	if stopped["status"] != "stopped" {
		t.Fatalf("status = %v, want stopped", stopped["status"])
	}
	again := runToolObject(t, "stop_cpu_profile", nil)
	if again["status"] != "completed" {
		t.Errorf("second stop: status = %v, want completed (the last finished profile)", again["status"])
	}
	if again["total_samples"] == nil || again["top_functions"] == nil {
		t.Errorf("second stop must return the last profile: %v", again)
	}
}

func TestM8Rework_GetTopFunctionsContractSorts(t *testing.T) {
	initInspectors()
	cpuProfileMu.Lock()
	lastTopFunctions = []cpuFuncEntry{
		{Name: "pkg.selfHeavy", File: "a.go", Line: 10, CumulativeNs: 2_000_000, SelfNs: 2_000_000, Count: 2},
		{Name: "pkg.totalHeavy", File: "b.go", Line: 20, CumulativeNs: 9_000_000, SelfNs: 1_000_000, Count: 9},
	}
	cpuProfilingActive = false
	cpuProfileMu.Unlock()
	t.Cleanup(func() {
		cpuProfileMu.Lock()
		lastTopFunctions = nil
		cpuProfileMu.Unlock()
	})

	for _, tc := range []struct{ sortBy, want string }{
		{"total", "pkg.totalHeavy"}, {"self", "pkg.selfHeavy"}, {"samples", "pkg.totalHeavy"}, {"calls", "pkg.totalHeavy"},
		{"", "pkg.totalHeavy"}, {"cumulative", "pkg.totalHeavy"}, {"count", "pkg.totalHeavy"},
	} {
		args := map[string]any{}
		if tc.sortBy != "" {
			args["sort_by"] = tc.sortBy
		}
		res := runToolObject(t, "get_top_functions", args)
		assertKeysPresent(t, "get_top_functions", res, "count", "sort_by", "functions", "message")
		fns := res["functions"].([]map[string]any)
		if fns[0]["function"] != tc.want {
			t.Errorf("sort_by %q: first = %v, want %s", tc.sortBy, fns[0]["function"], tc.want)
		}
		wantSort := tc.sortBy
		if wantSort == "cumulative" || wantSort == "" {
			wantSort = "total"
		}
		if wantSort == "count" {
			wantSort = "samples"
		}
		if res["sort_by"] != wantSort {
			t.Errorf("sort_by %q reported as %v", tc.sortBy, res["sort_by"])
		}
		if fns[0]["total_ms"] != 9.0 && tc.want == "pkg.totalHeavy" {
			t.Errorf("total_ms = %v, want 9", fns[0]["total_ms"])
		}
	}
	limited := runToolObject(t, "get_top_functions", map[string]any{"limit": float64(1)})
	if limited["count"] != 1 {
		t.Errorf("limit 1: count = %v", limited["count"])
	}

	cpuProfileMu.Lock()
	lastTopFunctions = nil
	cpuProfileMu.Unlock()
	none := runToolObject(t, "get_top_functions", nil)
	assertKeysPresent(t, "get_top_functions", none, "count", "sort_by", "functions", "message")
	if none["count"] != 0 || none["functions"] != nil || none["message"] == nil {
		t.Errorf("no profile: %v", none)
	}
	assertDefinitionParams(t, "get_top_functions", "limit", "sort_by")
	assertDefinitionParams(t, "start_cpu_profile", "duration_seconds")
	assertDefinitionParams(t, "stop_cpu_profile")
}
