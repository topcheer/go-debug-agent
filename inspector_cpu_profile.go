package debugagent

import (
	"bytes"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/pprof/profile"
	"runtime/pprof"
)

// ─── CPU profiling state ─────────────────────────────────────────────────────

var (
	cpuProfileBuf      bytes.Buffer
	cpuProfileMu       sync.Mutex
	cpuProfilingActive bool
	cpuProfileDuration int
	cpuProfileStart    time.Time
	lastTopFunctions   []cpuFuncEntry
	// The last finished run (auto-stopped or stopped by hand), so a second
	// stop_cpu_profile can answer "completed" with it (M8 contract).
	lastProfileSamples int
	lastProfileElapsed time.Duration
	lastProfileAt      time.Time
)

type cpuFuncEntry struct {
	Name         string `json:"name"`
	File         string `json:"file"`
	Line         int64  `json:"line"`
	CumulativeNs int64  `json:"cumulative_ns"`
	SelfNs       int64  `json:"self_ns"`
	Count        int64  `json:"count"`
}

func registerCPUProfileInspector() {
	RegisterTool("start_cpu_profile", "Start sampling the CPU use of the whole process and return at once; the profile runs in the background for duration_seconds (default 10, max 120) or until stop_cpu_profile.", map[string]ToolParam{
		"duration_seconds": {Type: "integer", Description: "Seconds before auto-stopping (default 10, 1-120)", Required: false},
	}, func(args map[string]any) (any, error) {
		cpuProfileMu.Lock()
		defer cpuProfileMu.Unlock()

		if cpuProfilingActive {
			return map[string]any{
				"status":           "already_running",
				"active":           true,
				"duration_seconds": cpuProfileDuration,
				"started_at":       cpuProfileStart.Format(time.RFC3339),
				"message":          fmtSprintf("CPU profiling is already active (started %s ago). Call stop_cpu_profile to end it.", time.Since(cpuProfileStart).Round(time.Second)),
				"error":            nil,
			}, nil
		}

		duration := 10
		if v, ok := args["duration_seconds"].(float64); ok {
			duration = int(v)
			if duration < 1 {
				duration = 1
			}
			if duration > 120 {
				duration = 120
			}
		}

		cpuProfileBuf.Reset()
		if err := pprof.StartCPUProfile(&cpuProfileBuf); err != nil {
			// pprof profiles the whole process: every goroutine, every thread.
			return map[string]any{
				"status":           "error",
				"active":           cpuProfilingActive,
				"duration_seconds": duration,
				"started_at":       nil,
				"message":          nil,
				"error":            "Failed to start CPU profiling: " + err.Error(),
			}, nil
		}

		cpuProfilingActive = true
		cpuProfileDuration = duration
		cpuProfileStart = time.Now()

		time.AfterFunc(time.Duration(duration)*time.Second, func() {
			cpuProfileMu.Lock()
			defer cpuProfileMu.Unlock()
			if cpuProfilingActive {
				finishCPUProfile()
			}
		})

		return map[string]any{
			"status":           "started",
			"active":           true,
			"duration_seconds": duration,
			"started_at":       cpuProfileStart.Format(time.RFC3339),
			"message":          fmtSprintf("CPU profiling started; it samples every goroutine for %d seconds or until stop_cpu_profile.", duration),
			"error":            nil,
		}, nil
	})

	RegisterTool("stop_cpu_profile", "Stop the running CPU profile (or read the last finished one) and return the top functions by total time.", nil, func(args map[string]any) (any, error) {
		cpuProfileMu.Lock()
		defer cpuProfileMu.Unlock()

		if cpuProfilingActive {
			finishCPUProfile()
			return cpuProfileStopResult("stopped"), nil
		}
		if lastTopFunctions != nil || lastProfileSamples > 0 {
			return cpuProfileStopResult("completed"), nil
		}
		return map[string]any{
			"status":          "not_running",
			"elapsed_seconds": nil,
			"total_samples":   nil,
			"top_functions":   nil,
			"message":         "No CPU profile is running and none has finished yet. Call start_cpu_profile first.",
			"last_available":  false,
		}, nil
	})

	RegisterTool("get_top_functions", "Top functions of the last CPU profile, sorted by total, self, samples or calls (limit 1-200).", map[string]ToolParam{
		"limit":   {Type: "integer", Description: "Number of top functions to return (default 20, 1-200)", Required: false},
		"sort_by": {Type: "string", Description: "Sort: total (default), self, samples or calls", Required: false},
	}, func(args map[string]any) (any, error) {
		cpuProfileMu.Lock()
		defer cpuProfileMu.Unlock()

		limit := 20
		if v, ok := args["limit"].(float64); ok && int(v) > 0 {
			limit = int(v)
		}
		if limit > 200 {
			limit = 200
		}
		sortBy, _ := args["sort_by"].(string)
		sortBy = normalizeProfileSort(sortBy)

		if len(lastTopFunctions) == 0 {
			return map[string]any{
				"count":     0,
				"sort_by":   sortBy,
				"functions": nil,
				"message":   "No CPU profile data available. Call start_cpu_profile then stop_cpu_profile first.",
			}, nil
		}

		funcs := make([]cpuFuncEntry, len(lastTopFunctions))
		copy(funcs, lastTopFunctions)

		switch sortBy {
		case "self":
			sort.Slice(funcs, func(i, j int) bool { return funcs[i].SelfNs > funcs[j].SelfNs })
		case "samples", "calls":
			// pprof CPU profiles carry samples, not call counts.
			sort.Slice(funcs, func(i, j int) bool { return funcs[i].Count > funcs[j].Count })
		default:
			sort.Slice(funcs, func(i, j int) bool { return funcs[i].CumulativeNs > funcs[j].CumulativeNs })
		}

		if limit < len(funcs) {
			funcs = funcs[:limit]
		}

		return map[string]any{
			"count":     len(funcs),
			"sort_by":   sortBy,
			"functions": cpuFuncViews(funcs),
			"message":   nil,
		}, nil
	})
}

// finishCPUProfile stops a running profile and remembers the run (functions,
// sample count, elapsed time). Called with cpuProfileMu held.
func finishCPUProfile() {
	elapsed := time.Since(cpuProfileStart)
	pprof.StopCPUProfile()
	cpuProfilingActive = false
	lastTopFunctions = parseCPUProfile(&cpuProfileBuf)
	lastProfileSamples = cpuProfileSampleCount(&cpuProfileBuf)
	lastProfileElapsed = elapsed
	lastProfileAt = time.Now()
}

// cpuProfileStopResult is the contract's answer of stop_cpu_profile for a
// profile that just stopped or finished earlier. Called with cpuProfileMu held.
func cpuProfileStopResult(status string) map[string]any {
	top := lastTopFunctions
	if limit := 20; limit < len(top) {
		top = top[:limit]
	}
	var samples any
	if lastProfileSamples > 0 || lastTopFunctions != nil {
		samples = lastProfileSamples
	}
	return map[string]any{
		"status":          status,
		"elapsed_seconds": float64(lastProfileElapsed.Microseconds()) / 1e6,
		"total_samples":   samples,
		"top_functions":   cpuFuncViews(top),
		"message":         fmtSprintf("CPU profiling %s after %s", status, lastProfileElapsed.Round(time.Millisecond)),
		"elapsed":         lastProfileElapsed.Round(time.Millisecond).String(),
		"last_available":  lastTopFunctions != nil,
	}
}

// cpuFuncViews renders function entries with the contract's fields (function,
// file, line, self_ms, total_ms, samples, calls) and keeps the keys Go
// returned before M8 (name, cumulative_ns, self_ns, count).
func cpuFuncViews(entries []cpuFuncEntry) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"function":      e.Name,
			"file":          e.File,
			"line":          e.Line,
			"self_ms":       float64(e.SelfNs) / 1e6,
			"total_ms":      float64(e.CumulativeNs) / 1e6,
			"samples":       e.Count,
			"calls":         nil, // pprof CPU profiles carry samples, not calls
			"name":          e.Name,
			"cumulative_ns": e.CumulativeNs,
			"self_ns":       e.SelfNs,
			"count":         e.Count,
		})
	}
	return out
}

// normalizeProfileSort maps the sort names onto the contract's four (total,
// self, samples, calls); the names Go used before M8 (cumulative, count) are
// still accepted.
func normalizeProfileSort(sortBy string) string {
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "self":
		return "self"
	case "samples", "count":
		return "samples"
	case "calls":
		return "calls"
	}
	return "total"
}

// cpuProfileSampleCount is the number of samples of a serialized CPU profile.
func cpuProfileSampleCount(buf *bytes.Buffer) int {
	defer func() { _ = recover() }()
	if buf == nil || buf.Len() == 0 {
		return 0
	}
	p, err := profile.ParseData(buf.Bytes())
	if err != nil || p == nil {
		return 0
	}
	return len(p.Sample)
}

// parseCPUProfile parses a protobuf CPU profile buffer and returns function
// entries sorted by cumulative nanoseconds descending.
func parseCPUProfile(buf *bytes.Buffer) []cpuFuncEntry {
	defer func() {
		// Defensive: recover from any parsing panic
		_ = recover()
	}()

	if buf.Len() == 0 {
		return nil
	}

	data := buf.Bytes()
	p, err := profile.ParseData(data)
	if err != nil || p == nil {
		return nil
	}

	type funcKey struct {
		name string
		file string
		line int64
	}

	cumulative := map[funcKey]int64{}
	self := map[funcKey]int64{}
	counts := map[funcKey]int64{}

	for _, s := range p.Sample {
		var cumValue int64
		for _, v := range s.Value {
			cumValue += v
		}

		// Self time = last location in the stack
		if len(s.Location) > 0 {
			loc := s.Location[0]
			if len(loc.Line) > 0 {
				line := loc.Line[0]
				var fnName, fileName string
				if line.Function != nil {
					fnName = line.Function.Name
					if line.Function.Filename != "" {
						fileName = line.Function.Filename
					}
				}
				k := funcKey{name: fnName, file: fileName, line: line.Line}
				self[k] += cumValue
				counts[k]++
			}
		}

		// Cumulative time = every location in the stack
		for _, loc := range s.Location {
			for _, line := range loc.Line {
				var fnName, fileName string
				if line.Function != nil {
					fnName = line.Function.Name
					if line.Function.Filename != "" {
						fileName = line.Function.Filename
					}
				}
				k := funcKey{name: fnName, file: fileName, line: line.Line}
				cumulative[k] += cumValue
			}
		}
	}

	allKeys := make(map[funcKey]bool)
	for k := range cumulative {
		allKeys[k] = true
	}

	entries := make([]cpuFuncEntry, 0, len(allKeys))
	for k := range allKeys {
		entries = append(entries, cpuFuncEntry{
			Name:         k.name,
			File:         k.file,
			Line:         k.line,
			CumulativeNs: cumulative[k],
			SelfNs:       self[k],
			Count:        counts[k],
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].CumulativeNs > entries[j].CumulativeNs
	})

	return entries
}
