package debugagent

import (
	"math"
	"testing"
	"time"
)

// M8 step 3: get_runtime_metrics, a platform-specific tool (no contract): a
// curated runtime/metrics set under stable keys plus go.gc_tuning (GOGC,
// GOMEMLIMIT, the cgroup memory limit and a sentence comparing them).

func TestM8RuntimeMetrics_CuratedSetAndTuning(t *testing.T) {
	initInspectors()
	start := time.Now()
	res := runToolObject(t, "get_runtime_metrics", nil)
	elapsed := time.Since(start)
	t.Logf("get_runtime_metrics read cost: %v", elapsed)

	for _, k := range []string{"metrics", "since", "measured_at", "cumulative_since_process_start", "go"} {
		if _, ok := res[k]; !ok {
			t.Errorf("%s missing: %v", k, res)
		}
	}
	metrics, ok := res["metrics"].(map[string]any)
	if !ok {
		t.Fatalf("metrics = %T, want an object", res["metrics"])
	}
	// Scheduler, GC heap goal, allocation, resident memory: the curated groups.
	for _, k := range []string{
		"gomaxprocs", "goroutines", "goroutines_running", "goroutines_runnable", "goroutines_waiting",
		"gc_heap_goal_bytes", "gc_heap_live_bytes", "gc_heap_objects",
		"gc_heap_allocs_bytes_total", "gc_heap_allocs_objects_total", "gc_cycles_total",
		"memory_total_bytes", "memory_heap_objects_bytes", "memory_heap_free_bytes", "memory_os_stacks_bytes",
	} {
		v, ok := metrics[k]
		if !ok {
			t.Errorf("metrics.%s missing: %v", k, metrics)
			continue
		}
		if _, isNum := v.(float64); !isNum {
			t.Errorf("metrics.%s = %T %v, want a number", k, v, v)
		}
	}
	if metrics["gomaxprocs"] == float64(0) {
		t.Errorf("gomaxprocs = %v, want the real value", metrics["gomaxprocs"])
	}
	if metrics["goroutines"] == float64(0) {
		t.Errorf("goroutines = %v, want the real value", metrics["goroutines"])
	}
	// Metric names this runtime does not know are skipped, never an error.
	if res["error"] != nil {
		t.Errorf("error = %v, want null", res["error"])
	}
	if since, _ := res["since"].(string); since == "" {
		t.Errorf("since = %v, want the process start (cumulative counters start there)", res["since"])
	}
	if res["cumulative_since_process_start"] != true {
		t.Errorf("cumulative_since_process_start = %v, want true", res["cumulative_since_process_start"])
	}

	goSection, _ := res["go"].(map[string]any)
	tuning, ok := goSection["gc_tuning"].(map[string]any)
	if !ok {
		t.Fatalf("go.gc_tuning = %v, want an object", goSection["gc_tuning"])
	}
	for _, k := range []string{"gogc", "gomemlimit_bytes", "gomemlimit_set", "cgroup_memory_limit_bytes", "cgroup_version", "note"} {
		if _, ok := tuning[k]; !ok {
			t.Errorf("go.gc_tuning.%s missing: %v", k, tuning)
		}
	}
	if gogc, ok := tuning["gogc"].(float64); !ok || gogc <= 0 {
		t.Errorf("go.gc_tuning.gogc = %v, want the live GOGC percent", tuning["gogc"])
	}
	if note, _ := tuning["note"].(string); note == "" {
		t.Errorf("go.gc_tuning.note = %v, want a sentence comparing GOMEMLIMIT with the cgroup limit", tuning["note"])
	}
	if tuning["gomemlimit_set"] == false && tuning["gomemlimit_bytes"] != nil {
		t.Errorf("gomemlimit not set but gomemlimit_bytes = %v (want null, not MaxInt64)", tuning["gomemlimit_bytes"])
	}
	if tuning["gomemlimit_set"] == true {
		if lim, ok := tuning["gomemlimit_bytes"].(float64); !ok || lim <= 0 || lim >= float64(math.MaxInt64) {
			t.Errorf("gomemlimit_bytes = %v, want the live limit", tuning["gomemlimit_bytes"])
		}
	}
	if tuning["cgroup_memory_limit_bytes"] != nil {
		if lim, ok := tuning["cgroup_memory_limit_bytes"].(float64); !ok || lim <= 0 {
			t.Errorf("cgroup_memory_limit_bytes = %v, want a positive number or null", tuning["cgroup_memory_limit_bytes"])
		}
	}
	assertDefinitionParams(t, "get_runtime_metrics")
	if elapsed > time.Second {
		t.Errorf("one read took %v", elapsed)
	}
}

func TestM8RuntimeMetrics_SkipsUnknownNamesQuietly(t *testing.T) {
	initInspectors()
	// Every curated name is either known to this runtime or skipped: the
	// tool never fails on a name the runtime lacks.
	names := curatedRuntimeMetrics()
	known := map[string]bool{}
	for _, d := range runtimeMetricsAll() {
		known[d] = true
	}
	missing := 0
	for _, c := range names {
		if !known[c.metric] {
			missing++
		}
	}
	t.Logf("curated metrics: %d, unknown to this runtime (skipped): %d", len(names), missing)
	res := runToolObject(t, "get_runtime_metrics", nil)
	metrics, _ := res["metrics"].(map[string]any)
	if len(metrics) != len(names)-missing {
		t.Errorf("metrics = %d entries, want %d (curated minus unknown)", len(metrics), len(names)-missing)
	}

	// The skip path itself: an unknown name and a histogram never reach the
	// answer and never raise an error.
	values := readMetricValues([]string{"/sched/gomaxprocs:threads", "/gc/heap/goal:bytes", "/no/such/metric:bytes", "/gc/pauses:seconds"})
	if _, ok := values["/no/such/metric:bytes"]; ok {
		t.Errorf("an unknown metric name was reported")
	}
	if _, ok := values["/gc/pauses:seconds"]; ok {
		t.Errorf("a histogram was reported as a scalar")
	}
	if _, ok := values["/sched/gomaxprocs:threads"]; !ok {
		t.Errorf("a known scalar metric is missing")
	}
}
