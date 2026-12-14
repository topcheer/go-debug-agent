package debugagent

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"
)

// M8 step 3: get_runtime_metrics, a platform-specific tool (no contract): a
// curated runtime/metrics set under stable keys plus go.gc_tuning (GOGC,
// GOMEMLIMIT, the cgroup memory limit and a sentence comparing them).
//
// Metric names the running Go does not know are skipped without an error; six
// scheduler gauges only exist from Go 1.26 on (CI runs Go 1.25), so the tests
// never assume a specific Go: they compare the answer with what the runtime
// knows, and a regression test injects the name set of a Go 1.25.

// metricsNeedingGo126 are the curated keys whose runtime/metrics names were
// added in Go 1.26 (absent on the module's minimum, Go 1.25).
var metricsNeedingGo126 = []string{
	"goroutines_running", "goroutines_runnable", "goroutines_waiting",
	"goroutines_not_in_go", "threads_total", "goroutines_created_total",
}

func knownRuntimeMetricNames(t *testing.T) map[string]bool {
	t.Helper()
	known := map[string]bool{}
	for _, n := range runtimeMetricsAll() {
		known[n] = true
	}
	return known
}

func TestM8RuntimeMetrics_CuratedSetAndTuning(t *testing.T) {
	initInspectors()
	start := time.Now()
	res := runToolObject(t, "get_runtime_metrics", nil)
	elapsed := time.Since(start)
	t.Logf("get_runtime_metrics read cost: %v", elapsed)

	for _, k := range []string{"metrics", "groups", "since", "measured_at", "cumulative_since_process_start", "measured", "go"} {
		if _, ok := res[k]; !ok {
			t.Errorf("%s missing: %v", k, res)
		}
	}
	metrics, ok := res["metrics"].(map[string]any)
	if !ok {
		t.Fatalf("metrics = %T, want an object", res["metrics"])
	}

	// Every curated name the running Go knows is in the answer, as a sane
	// number; the names it does not know are not, and are accounted for.
	known := knownRuntimeMetricNames(t)
	var wantMissing []string
	for _, c := range curatedRuntimeMetrics() {
		if !known[c.metric] {
			wantMissing = append(wantMissing, c.key)
			continue
		}
		v, ok := metrics[c.key].(float64)
		if !ok {
			t.Errorf("metrics.%s missing or not a number: %v", c.key, metrics[c.key])
			continue
		}
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			t.Errorf("metrics.%s = %v, want a finite non-negative number", c.key, v)
		}
	}
	if len(metrics) == 0 {
		t.Fatal("metrics is empty")
	}
	if metrics["gomaxprocs"] == float64(0) {
		t.Errorf("gomaxprocs = %v, want the real value", metrics["gomaxprocs"])
	}
	if metrics["goroutines"] == float64(0) {
		t.Errorf("goroutines = %v, want the real value", metrics["goroutines"])
	}
	// Nothing outside the curated set is reported.
	for k := range metrics {
		found := false
		for _, c := range curatedRuntimeMetrics() {
			if c.key == k {
				found = true
			}
		}
		if !found {
			t.Errorf("metrics.%s is not a curated key", k)
		}
	}
	// res["error"]: a read never fails on a name the runtime lacks.
	if res["error"] != nil {
		t.Errorf("error = %v, want null", res["error"])
	}
	if since, _ := res["since"].(string); since == "" {
		t.Errorf("since = %v, want the process start (cumulative counters start there)", res["since"])
	}
	if res["cumulative_since_process_start"] != true {
		t.Errorf("cumulative_since_process_start = %v, want true", res["cumulative_since_process_start"])
	}

	// groups lists exactly the keys that were answered, per group.
	assertGroupsMatchMetrics(t, res)
	goSection, _ := res["go"].(map[string]any)

	// The names this Go lacks are named, with the version they need and the
	// version running.
	unavailable, _ := goSection["unavailable_metrics"].([]string)
	sort.Strings(unavailable)
	sort.Strings(wantMissing)
	if strings.Join(unavailable, ",") != strings.Join(wantMissing, ",") {
		t.Errorf("go.unavailable_metrics = %v, want the keys this Go lacks: %v", unavailable, wantMissing)
	}
	goVersion, _ := goSection["go_version"].(string)
	if goVersion == "" {
		t.Errorf("go.go_version = %v, want the running version", goSection["go_version"])
	}
	if len(wantMissing) > 0 {
		note, _ := goSection["unavailable_note"].(string)
		if !strings.Contains(note, "1.26") || !strings.Contains(note, goVersion) {
			t.Errorf("go.unavailable_note = %q, want it to name Go 1.26 and the running version %q", note, goVersion)
		}
	} else if goSection["unavailable_note"] != nil {
		t.Errorf("go.unavailable_note = %v, want null when every curated metric is available", goSection["unavailable_note"])
	}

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

// assertGroupsMatchMetrics: every key in groups is in metrics, every key in
// metrics is in exactly one group, and no group is empty.
func assertGroupsMatchMetrics(t *testing.T, res map[string]any) {
	t.Helper()
	metrics, _ := res["metrics"].(map[string]any)
	groups := map[string]any{}
	switch g := res["groups"].(type) {
	case map[string]any:
		for k, v := range g {
			groups[k] = v
		}
	case map[string][]string:
		for k, v := range g {
			groups[k] = v
		}
	default:
		t.Fatalf("groups = %T, want an object of key lists", res["groups"])
	}
	if len(groups) == 0 {
		t.Fatalf("groups is empty: %v", res["groups"])
	}
	seen := map[string]int{}
	for g, raw := range groups {
		var keys []string
		switch v := raw.(type) {
		case []string:
			keys = v
		case []any:
			for _, item := range v {
				k, ok := item.(string)
				if !ok {
					t.Fatalf("groups.%s holds %T, want key strings", g, item)
				}
				keys = append(keys, k)
			}
		default:
			t.Fatalf("groups.%s = %T, want a list of keys", g, raw)
		}
		if len(keys) == 0 {
			t.Errorf("groups.%s is empty, want it left out", g)
		}
		for _, k := range keys {
			if _, ok := metrics[k]; !ok {
				t.Errorf("groups.%s lists %s, but metrics has no such key (the model would think the value was lost)", g, k)
			}
			seen[k]++
		}
	}
	for k := range metrics {
		if seen[k] == 0 {
			t.Errorf("metrics.%s is in no group", k)
		} else if seen[k] > 1 {
			t.Errorf("metrics.%s is listed in %d groups", k, seen[k])
		}
	}
}

// TestM8RuntimeMetrics_RuntimeWithoutGo126Names is the regression test for
// the CI failure: on a Go that lacks the 1.26 scheduler metric names (the
// module's minimum, Go 1.25) the tool does not fail, answers the other keys,
// lists only those in groups, and names the missing ones with the version
// they need. The name set is injected, so the test does not need to run on
// Go 1.25.
func TestM8RuntimeMetrics_RuntimeWithoutGo126Names(t *testing.T) {
	var names125 []string
	for _, n := range runtimeMetricsAll() {
		needs126 := false
		for _, c := range curatedRuntimeMetrics() {
			if c.metric == n && c.requiresGo == "1.26" {
				needs126 = true
			}
		}
		if !needs126 {
			names125 = append(names125, n)
		}
	}
	curated := curatedRuntimeMetrics()
	names := make([]string, 0, len(curated))
	for _, c := range curated {
		names = append(names, c.metric)
	}
	values := readMetricValuesFrom(names125, names)
	for _, key := range metricsNeedingGo126 {
		for _, c := range curated {
			if c.key == key {
				if _, ok := values[c.metric]; ok {
					t.Fatalf("%s read although the injected Go 1.25 name set lacks it", c.metric)
				}
			}
		}
	}

	metrics, groups, unavailable, note := collectRuntimeMetrics(curated, values, "go1.25.14")
	wantCount := len(curated) - len(metricsNeedingGo126)
	if len(metrics) != wantCount {
		t.Errorf("metrics = %d entries, want %d (curated minus the 1.26 names)", len(metrics), wantCount)
	}
	for _, key := range metricsNeedingGo126 {
		if _, ok := metrics[key]; ok {
			t.Errorf("metrics.%s present on a Go 1.25 name set", key)
		}
	}
	assertGroupsMatchMetrics(t, map[string]any{"metrics": metrics, "groups": groups})
	var groupKeys []string
	for _, keys := range groups {
		groupKeys = append(groupKeys, keys...)
	}
	if len(groupKeys) != wantCount {
		t.Errorf("groups list %d keys, want %d", len(groupKeys), wantCount)
	}
	sort.Strings(unavailable)
	want := append([]string(nil), metricsNeedingGo126...)
	sort.Strings(want)
	if strings.Join(unavailable, ",") != strings.Join(want, ",") {
		t.Errorf("unavailable = %v, want %v", unavailable, want)
	}
	if !strings.Contains(note, "1.26") || !strings.Contains(note, "go1.25.14") {
		t.Errorf("note = %q, want it to name Go 1.26 and go1.25.14", note)
	}

	// And with every curated name answered (values fed to the builder directly,
	// so this does not depend on the Go running the test): nothing is
	// unavailable and the note is empty.
	all := map[string]float64{}
	for _, c := range curated {
		all[c.metric] = 1
	}
	metricsAll, groupsAll, unavailableAll, noteAll := collectRuntimeMetrics(curated, all, "go1.27.4")
	if len(metricsAll) != len(curated) {
		t.Errorf("metrics = %d entries, want all %d curated keys", len(metricsAll), len(curated))
	}
	if len(unavailableAll) != 0 || noteAll != "" {
		t.Errorf("unavailable = %v, note = %q; want none when every name is known", unavailableAll, noteAll)
	}
	assertGroupsMatchMetrics(t, map[string]any{"metrics": metricsAll, "groups": groupsAll})
}

func TestM8RuntimeMetrics_SkipsUnknownNamesQuietly(t *testing.T) {
	initInspectors()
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
	// With an injected name set only the names in it are read.
	values = readMetricValuesFrom([]string{"/gc/heap/goal:bytes"}, []string{"/gc/heap/goal:bytes", "/sched/gomaxprocs:threads"})
	if len(values) != 1 {
		t.Errorf("values = %v, want only /gc/heap/goal:bytes from the injected name set", values)
	}
}
