package debugagent

import (
	"fmt"
	"math"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// M8 step 3, platform-specific get_runtime_metrics: a curated set of
// runtime/metrics under stable keys (scheduler, GC heap goal and cycles,
// allocation, resident memory classes) plus go.gc_tuning: GOGC, GOMEMLIMIT,
// the memory limit of the process's cgroup and a sentence comparing them.
//
// Counters are cumulative since the process started; the tool says so. Metric
// names this runtime does not know are skipped, never an error: they are not
// listed in groups (a listed key without a value would look like lost data)
// and are named under go.unavailable_metrics with the Go version they need
// and the version running. Nothing is switched on: runtime/metrics is always
// available.

type curatedMetric struct {
	metric     string // runtime/metrics name
	key        string // stable output key
	group      string // scheduler | gc | allocation | memory
	requiresGo string // "" when Go 1.25 (the module's minimum) has it, else "1.26"
}

// curatedRuntimeMetrics is the curated set. Names not in metrics.All() of the
// running runtime are skipped.
func curatedRuntimeMetrics() []curatedMetric {
	return []curatedMetric{
		// Scheduler. The six gauges below gomaxprocs/goroutines were added in
		// Go 1.26 (/sched/goroutines/*, /sched/threads, /sched/goroutines-created).
		{"/sched/gomaxprocs:threads", "gomaxprocs", "scheduler", ""},
		{"/sched/goroutines:goroutines", "goroutines", "scheduler", ""},
		{"/sched/goroutines/running:goroutines", "goroutines_running", "scheduler", "1.26"},
		{"/sched/goroutines/runnable:goroutines", "goroutines_runnable", "scheduler", "1.26"},
		{"/sched/goroutines/waiting:goroutines", "goroutines_waiting", "scheduler", "1.26"},
		{"/sched/goroutines/not-in-go:goroutines", "goroutines_not_in_go", "scheduler", "1.26"},
		{"/sched/threads/total:threads", "threads_total", "scheduler", "1.26"},
		{"/sched/goroutines-created:goroutines", "goroutines_created_total", "scheduler", "1.26"},
		// GC: heap goal, live heap, cycles, assist limiter
		{"/gc/heap/goal:bytes", "gc_heap_goal_bytes", "gc", ""},
		{"/gc/heap/live:bytes", "gc_heap_live_bytes", "gc", ""},
		{"/gc/heap/objects:objects", "gc_heap_objects", "gc", ""},
		{"/gc/cycles/total:gc-cycles", "gc_cycles_total", "gc", ""},
		{"/gc/cycles/automatic:gc-cycles", "gc_cycles_automatic_total", "gc", ""},
		{"/gc/cycles/forced:gc-cycles", "gc_cycles_forced_total", "gc", ""},
		{"/gc/limiter/last-enabled:gc-cycle", "gc_assist_limiter_last_enabled_cycle", "gc", ""},
		{"/gc/scan/total:bytes", "gc_scan_total_bytes", "gc", ""},
		// Allocation (cumulative)
		{"/gc/heap/allocs:bytes", "gc_heap_allocs_bytes_total", "allocation", ""},
		{"/gc/heap/allocs:objects", "gc_heap_allocs_objects_total", "allocation", ""},
		{"/gc/heap/frees:bytes", "gc_heap_frees_bytes_total", "allocation", ""},
		{"/gc/heap/tiny/allocs:objects", "gc_tiny_allocs_objects_total", "allocation", ""},
		// Resident memory classes
		{"/memory/classes/total:bytes", "memory_total_bytes", "memory", ""},
		{"/memory/classes/heap/objects:bytes", "memory_heap_objects_bytes", "memory", ""},
		{"/memory/classes/heap/free:bytes", "memory_heap_free_bytes", "memory", ""},
		{"/memory/classes/heap/unused:bytes", "memory_heap_unused_bytes", "memory", ""},
		{"/memory/classes/heap/released:bytes", "memory_heap_released_bytes", "memory", ""},
		{"/memory/classes/heap/stacks:bytes", "memory_heap_stacks_bytes", "memory", ""},
		{"/memory/classes/os-stacks:bytes", "memory_os_stacks_bytes", "memory", ""},
		{"/memory/classes/metadata/other:bytes", "memory_metadata_other_bytes", "memory", ""},
		{"/memory/classes/other:bytes", "memory_other_bytes", "memory", ""},
		{"/memory/classes/profiling/buckets:bytes", "memory_profiling_buckets_bytes", "memory", ""},
	}
}

// gcTuningMetrics are the runtime/metrics names of the GC tuning values.
const (
	metricGOGC       = "/gc/gogc:percent"
	metricGOMEMLIMIT = "/gc/gomemlimit:bytes"
)

func runtimeMetricsAll() []string {
	descs := metrics.All()
	names := make([]string, 0, len(descs))
	for _, d := range descs {
		names = append(names, d.Name)
	}
	return names
}

// cgroupMemoryLimit returns the memory limit of the process's cgroup in bytes
// (v2 memory.max, v1 memory.limit_in_bytes); false when there is none (no
// cgroup, outside a container, or "max").
func cgroupMemoryLimit() (int64, string, bool) {
	paths := detectCgroup()
	if paths.memDir == "" {
		return 0, "", false
	}
	if paths.version == "v2" {
		if s, ok := readTrim(paths.memDir + "/memory.max"); ok && s != "max" {
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v < unlimitedBytes {
				return v, "v2", true
			}
		}
		return 0, "v2", false
	}
	if v, ok := readIntFile(paths.memDir + "/memory.limit_in_bytes"); ok && v < unlimitedBytes {
		return v, "v1", true
	}
	return 0, "v1", false
}

// readMetricValues reads scalar runtime/metrics values by name, against the
// names the running runtime knows.
func readMetricValues(names []string) map[string]float64 {
	return readMetricValuesFrom(runtimeMetricsAll(), names)
}

// readMetricValuesFrom reads the scalar values of names, treating known as the
// set of metric names the runtime has. Names outside it are skipped without
// an error, and so are histograms. The known set is a parameter so a runtime
// that lacks some names can be simulated in a test.
func readMetricValuesFrom(known []string, names []string) map[string]float64 {
	has := make(map[string]bool, len(known))
	for _, n := range known {
		has[n] = true
	}
	samples := make([]metrics.Sample, 0, len(names))
	for _, n := range names {
		if has[n] {
			samples = append(samples, metrics.Sample{Name: n})
		}
	}
	metrics.Read(samples)
	values := map[string]float64{}
	for _, s := range samples {
		switch s.Value.Kind() {
		case metrics.KindUint64:
			values[s.Name] = float64(s.Value.Uint64())
		case metrics.KindFloat64:
			values[s.Name] = s.Value.Float64()
		}
	}
	return values
}

// collectRuntimeMetrics builds the metrics object and the groups from the
// values that were read: groups lists only the keys that are answered. The
// curated names without a value come back as unavailable (their keys) with a
// sentence naming the Go version they need and the version running (empty
// when nothing is missing).
func collectRuntimeMetrics(curated []curatedMetric, values map[string]float64, goVersion string) (map[string]any, map[string][]string, []string, string) {
	out := make(map[string]any, len(curated))
	groups := map[string][]string{}
	unavailable := []string{}
	needVersions := []string{}
	for _, c := range curated {
		v, ok := values[c.metric]
		if !ok {
			unavailable = append(unavailable, c.key)
			if c.requiresGo != "" {
				found := false
				for _, v := range needVersions {
					if v == c.requiresGo {
						found = true
					}
				}
				if !found {
					needVersions = append(needVersions, c.requiresGo)
				}
			}
			continue
		}
		out[c.key] = v
		groups[c.group] = append(groups[c.group], c.key)
	}
	note := ""
	if len(unavailable) > 0 {
		reason := "this Go does not provide them"
		if len(needVersions) > 0 {
			reason = "they need Go " + strings.Join(needVersions, ", Go ") + " or later"
		}
		note = fmt.Sprintf("Not reported because %s (running %s): %s.", reason, goVersion, strings.Join(unavailable, ", "))
	}
	return out, groups, unavailable, note
}

func registerRuntimeMetricsInspector() {
	RegisterTool("get_runtime_metrics", "Curated runtime/metrics (scheduler, GC heap goal and cycles, allocation, resident memory) under stable keys, plus go.gc_tuning: GOGC, GOMEMLIMIT and the cgroup memory limit.", nil, func(args map[string]any) (any, error) {
		curated := curatedRuntimeMetrics()
		names := make([]string, 0, len(curated)+2)
		for _, c := range curated {
			names = append(names, c.metric)
		}
		names = append(names, metricGOGC, metricGOMEMLIMIT)
		values := readMetricValues(names)
		goVersion := runtime.Version()
		out, groups, unavailable, unavailableNote := collectRuntimeMetrics(curated, values, goVersion)

		var gogc any
		if v, ok := values[metricGOGC]; ok {
			gogc = v
		}
		var memLimit any
		memLimitSet := false
		if v, ok := values[metricGOMEMLIMIT]; ok && v > 0 && v < float64(math.MaxInt64) {
			memLimit = v
			memLimitSet = true
		}
		cgroupLimit, cgroupVersion, hasCgroup := cgroupMemoryLimit()
		var cgroupAny any
		if hasCgroup {
			cgroupAny = cgroupLimit
		}
		if cgroupVersion == "" {
			cgroupVersion = "none"
		}
		note := gcTuningNote(memLimit, memLimitSet, cgroupLimit, hasCgroup)
		var unavailableNoteOrNull any
		if unavailableNote != "" {
			unavailableNoteOrNull = unavailableNote
		}

		return map[string]any{
			"metrics":                        out,
			"groups":                         groups,
			"since":                          agentProcessStart.Format(time.RFC3339),
			"measured_at":                    time.Now().Format(time.RFC3339),
			"cumulative_since_process_start": true,
			"measured":                       "runtime/metrics read once; *_total counters are cumulative since the process started, the rest are gauges at measured_at. groups lists only the keys answered; names this Go does not provide are named in go.unavailable_metrics",
			"go": map[string]any{
				"go_version":          goVersion,
				"unavailable_metrics": unavailable,
				"unavailable_note":    unavailableNoteOrNull,
				"gc_tuning": map[string]any{
					"gogc":                      gogc,
					"gomemlimit_bytes":          memLimit,
					"gomemlimit_set":            memLimitSet,
					"cgroup_memory_limit_bytes": cgroupAny,
					"cgroup_version":            cgroupVersion,
					"note":                      note,
				},
			},
		}, nil
	})
}

// gcTuningNote is the one sentence that puts GOMEMLIMIT next to the cgroup
// memory limit.
func gcTuningNote(memLimit any, memLimitSet bool, cgroupLimit int64, hasCgroup bool) string {
	switch {
	case memLimitSet && hasCgroup && cgroupLimit > 0:
		pct := float64(memLimit.(float64)) / float64(cgroupLimit) * 100
		return fmt.Sprintf("GOMEMLIMIT is %.0f%% of the cgroup memory limit (%d bytes); the GC soft-limits the heap to the smaller of the two.", pct, cgroupLimit)
	case memLimitSet && hasCgroup:
		return fmt.Sprintf("GOMEMLIMIT is set to %d bytes; the cgroup has no memory limit (max), so only GOMEMLIMIT applies.", int64(memLimit.(float64)))
	case memLimitSet:
		return fmt.Sprintf("GOMEMLIMIT is set to %d bytes; the process is not in a cgroup with a memory limit.", int64(memLimit.(float64)))
	case hasCgroup && cgroupLimit > 0:
		return fmt.Sprintf("GOMEMLIMIT is not set, so the Go runtime does not know the cgroup memory limit of %d bytes; set GOMEMLIMIT (or debug.SetMemoryLimit) below it to let the GC react before the OOM killer does.", cgroupLimit)
	default:
		return "GOMEMLIMIT is not set and the process has no cgroup memory limit; the GC follows GOGC alone."
	}
}
