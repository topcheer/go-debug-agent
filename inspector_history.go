package debugagent

import (
	"fmt"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ─── Flight recorder ───────────────────────────────────────────────────────────
//
// Every other inspector reports the present. The flight recorder samples a
// fixed set of process metrics every DEBUG_AGENT_METRICS_INTERVAL_SECONDS
// seconds from the moment the agent is mounted, keeps the last 720 samples in
// a bounded ring buffer and serves them through get_metric_history and
// get_metric_trends, so the model can answer "is it growing", "when did it
// start" and "is it getting worse" instead of only "how is it right now".
//
// The recorder only observes: one goroutine, a fixed-size buffer, no allocation
// proportional to the load of the host, and a sample that panics is dropped
// instead of propagated. Metric names and their meaning are shared verbatim
// with the other debug-agent ports; keep them aligned.

const (
	metricsIntervalEnv       = "DEBUG_AGENT_METRICS_INTERVAL_SECONDS"
	defaultMetricsInterval   = 10
	maxMetricsInterval       = 3600
	historyCapacity          = 720 // samples kept (2 h at the default interval)
	historyDefaultWindowMin  = 10.0
	historyMaxWindowMin      = 1440.0
	historyDefaultPoints     = 60
	historyMaxPoints         = 300
	historyTrendThresholdPct = 10.0
	historyYoungSeconds      = 120 // below this age the buffer still reflects start-up
)

// MetricSample is one tick of the flight recorder. A nil field is a value the
// platform cannot provide (reported as null); "since previous" values describe
// the interval that ended at TS.
type MetricSample struct {
	TS int64 // unix milliseconds

	RSSBytes        *float64 // resident set size
	HeapUsedBytes   *float64 // bytes of allocated heap objects
	CPUSecondsTotal *float64 // cumulative user+system CPU time of the process
	CPUPercent      *float64 // CPU time since the previous sample, percent of one core
	ThreadCount     *float64 // OS threads
	OpenFDs         *float64 // open file descriptors
	ActiveRequests  *float64 // HTTP requests in flight (0 when nothing is wrapped with BeginRequest)
	GCCount         *float64 // GC cycles completed since the agent was mounted
	GCPauseMsTotal  *float64 // cumulative GC pause time, ms
	RequestCount    *float64 // HTTP requests recorded by the tracker, cumulative
	RequestMsTotal  *float64 // their total duration, ms, cumulative
	Response5xx     *float64 // cumulative 5xx responses
	Response4xx     *float64 // cumulative 4xx responses
	ErrorCount      *float64 // errors/panics captured by CaptureError/CapturePanic, cumulative
	Goroutines      *float64 // Go-specific extra
}

type metricDef struct {
	name    string
	kind    string // "gauge" (sampled) or "per_interval" (for the interval ending at the sample)
	unit    string
	desc    string
	present func(s *MetricSample) bool              // the runtime/platform can measure it
	at      func(i int, ss []MetricSample) *float64 // value of sample i (nil = no value)
}

func sampled(get func(s *MetricSample) *float64) func(i int, ss []MetricSample) *float64 {
	return func(i int, ss []MetricSample) *float64 { return get(&ss[i]) }
}

// sincePrevious derives an interval value from two consecutive samples; the
// very first sample has no predecessor and therefore no value.
func sincePrevious(f func(prev, cur *MetricSample) *float64) func(i int, ss []MetricSample) *float64 {
	return func(i int, ss []MetricSample) *float64 {
		if i == 0 {
			return nil
		}
		return f(&ss[i-1], &ss[i])
	}
}

// perSecond turns a cumulative counter into a rate over the interval.
func perSecond(counter func(s *MetricSample) *float64) func(prev, cur *MetricSample) *float64 {
	return func(prev, cur *MetricSample) *float64 {
		a, b := counter(prev), counter(cur)
		secs := float64(cur.TS-prev.TS) / 1000
		if a == nil || b == nil || secs <= 0 {
			return nil
		}
		v := math.Max(0, *b-*a) / secs
		return &v
	}
}

func has(get func(s *MetricSample) *float64) func(s *MetricSample) bool {
	return func(s *MetricSample) bool { return get(s) != nil }
}

// metricDefs lists every metric the tools accept, in reporting order. The first
// thirteen names are the cross-port contract (see AGENTS.md); entries after
// them are Go-specific.
var metricDefs = []metricDef{
	{name: "rss_bytes", kind: "gauge", unit: "bytes",
		desc:    "Resident set size of the process (Linux procfs; null on other platforms)",
		present: has(func(s *MetricSample) *float64 { return s.RSSBytes }),
		at:      sampled(func(s *MetricSample) *float64 { return s.RSSBytes })},
	{name: "heap_used_bytes", kind: "gauge", unit: "bytes",
		desc:    "Bytes of allocated heap objects (runtime.MemStats.HeapAlloc)",
		present: has(func(s *MetricSample) *float64 { return s.HeapUsedBytes }),
		at:      sampled(func(s *MetricSample) *float64 { return s.HeapUsedBytes })},
	{name: "cpu_percent", kind: "per_interval", unit: "percent_of_one_core",
		desc:    "Process CPU time (user+system) over the interval as a percent of one core; 100 = one full core, can exceed 100",
		present: has(func(s *MetricSample) *float64 { return s.CPUSecondsTotal }),
		at:      sampled(func(s *MetricSample) *float64 { return s.CPUPercent })},
	{name: "thread_count", kind: "gauge", unit: "count",
		desc:    "OS threads of the process (Linux procfs; null on other platforms)",
		present: has(func(s *MetricSample) *float64 { return s.ThreadCount }),
		at:      sampled(func(s *MetricSample) *float64 { return s.ThreadCount })},
	{name: "open_fds", kind: "gauge", unit: "count",
		desc:    "Open file descriptors (Linux procfs; null on other platforms)",
		present: has(func(s *MetricSample) *float64 { return s.OpenFDs }),
		at:      sampled(func(s *MetricSample) *float64 { return s.OpenFDs })},
	{name: "active_requests", kind: "gauge", unit: "count",
		desc:    "HTTP requests in flight at the sample; only requests wrapped with BeginRequest are tracked",
		present: has(func(s *MetricSample) *float64 { return s.ActiveRequests }),
		at:      sampled(func(s *MetricSample) *float64 { return s.ActiveRequests })},
	{name: "request_rate", kind: "per_interval", unit: "per_second",
		desc:    "HTTP requests recorded by the tracker per second over the interval",
		present: has(func(s *MetricSample) *float64 { return s.RequestCount }),
		at:      sincePrevious(perSecond(func(s *MetricSample) *float64 { return s.RequestCount }))},
	{name: "request_latency_ms", kind: "per_interval", unit: "ms",
		desc:    "Average duration of the requests completed over the interval; null when no request completed",
		present: has(func(s *MetricSample) *float64 { return s.RequestMsTotal }),
		at: sincePrevious(func(prev, cur *MetricSample) *float64 {
			countA, countB := prev.RequestCount, cur.RequestCount
			if countA == nil || countB == nil || cur.RequestMsTotal == nil || prev.RequestMsTotal == nil {
				return nil
			}
			n := *countB - *countA
			if n <= 0 {
				return nil
			}
			v := (*cur.RequestMsTotal - *prev.RequestMsTotal) / n
			return &v
		})},
	{name: "response_5xx_rate", kind: "per_interval", unit: "per_second",
		desc:    "5xx responses recorded by the tracker per second over the interval",
		present: has(func(s *MetricSample) *float64 { return s.Response5xx }),
		at:      sincePrevious(perSecond(func(s *MetricSample) *float64 { return s.Response5xx }))},
	{name: "response_4xx_rate", kind: "per_interval", unit: "per_second",
		desc:    "4xx responses recorded by the tracker per second over the interval",
		present: has(func(s *MetricSample) *float64 { return s.Response4xx }),
		at:      sincePrevious(perSecond(func(s *MetricSample) *float64 { return s.Response4xx }))},
	{name: "error_rate", kind: "per_interval", unit: "per_second",
		desc:    "Errors and panics captured by CaptureError/CapturePanic per second over the interval",
		present: has(func(s *MetricSample) *float64 { return s.ErrorCount }),
		at:      sincePrevious(perSecond(func(s *MetricSample) *float64 { return s.ErrorCount }))},
	{name: "gc_pause_ms", kind: "per_interval", unit: "ms",
		desc:    "Total stop-the-world GC pause time during the interval",
		present: has(func(s *MetricSample) *float64 { return s.GCPauseMsTotal }),
		at: sincePrevious(func(prev, cur *MetricSample) *float64 {
			if prev.GCPauseMsTotal == nil || cur.GCPauseMsTotal == nil {
				return nil
			}
			v := math.Max(0, *cur.GCPauseMsTotal-*prev.GCPauseMsTotal)
			return &v
		})},
	{name: "gc_count", kind: "gauge", unit: "count",
		desc:    "GC cycles completed since the agent was mounted (cumulative)",
		present: has(func(s *MetricSample) *float64 { return s.GCCount }),
		at:      sampled(func(s *MetricSample) *float64 { return s.GCCount })},
	{name: "goroutines", kind: "gauge", unit: "count",
		desc:    "Goroutines alive at the sample (Go-specific)",
		present: has(func(s *MetricSample) *float64 { return s.Goroutines }),
		at:      sampled(func(s *MetricSample) *float64 { return s.Goroutines })},
}

func findMetricDef(name string) *metricDef {
	for i := range metricDefs {
		if metricDefs[i].name == name {
			return &metricDefs[i]
		}
	}
	return nil
}

func metricNames() string {
	names := make([]string, 0, len(metricDefs))
	for i := range metricDefs {
		names = append(names, metricDefs[i].name)
	}
	return strings.Join(names, ", ")
}

var (
	historyMu       sync.Mutex
	historyRing     [historyCapacity]MetricSample
	historyLen      int
	historyNext     int
	historyInterval = defaultMetricsInterval // seconds between samples; 0 = disabled
	historyStarted  bool                     // the sampler was started (or explicitly disabled)
	historyStop     chan struct{}            // closed to end a running sampler loop

	// Swapped by tests so the recorder and the tools run on a synthetic clock.
	historyClock   = func() int64 { return time.Now().UnixMilli() }
	historyCollect = collectMetricSample
)

// normalizeMetricsInterval maps the configured interval onto a sane value:
// 0 disables sampling, anything else outside 1..3600 falls back to the default.
func normalizeMetricsInterval(seconds int) int {
	if seconds == 0 {
		return 0
	}
	if seconds < 0 || seconds > maxMetricsInterval {
		return defaultMetricsInterval
	}
	return seconds
}

// startMetricSampler begins sampling once per process. The first start wins:
// a later call with another interval neither restarts the loop nor changes the
// reported cadence. 0 disables the recorder (the tools then say so).
func startMetricSampler(intervalSeconds int) {
	interval := normalizeMetricsInterval(intervalSeconds)
	historyMu.Lock()
	defer historyMu.Unlock()
	if historyStarted {
		return
	}
	historyStarted = true
	historyInterval = interval
	if interval == 0 {
		return
	}
	historyStop = make(chan struct{})
	go runMetricSampler(time.Duration(interval)*time.Second, historyStop)
}

func runMetricSampler(every time.Duration, stop <-chan struct{}) {
	// The first sample is taken immediately so there is data right after mount.
	sampleMetrics()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			sampleMetrics()
		case <-stop:
			return
		}
	}
}

// stopMetricSampler ends a running loop (used by tests; production never stops).
func stopMetricSampler() {
	historyMu.Lock()
	defer historyMu.Unlock()
	if historyStop != nil {
		close(historyStop)
		historyStop = nil
	}
}

// sampleMetrics takes one sample. A collector that panics is dropped: the
// recorder must never change how the host application fails. While the runtime
// switch is closed no sample is taken: the history is kept, not extended.
func sampleMetrics() {
	defer func() { _ = recover() }()
	if !theSwitch.allows() {
		return
	}
	s := historyCollect()
	recordSample(s)
}

func recordSample(s MetricSample) {
	historyMu.Lock()
	defer historyMu.Unlock()
	historyRing[historyNext] = s
	historyNext = (historyNext + 1) % historyCapacity
	if historyLen < historyCapacity {
		historyLen++
	}
}

// historySnapshot copies the retained samples, oldest first.
func historySnapshot() ([]MetricSample, int) {
	historyMu.Lock()
	defer historyMu.Unlock()
	out := make([]MetricSample, historyLen)
	start := (historyNext - historyLen + historyCapacity) % historyCapacity
	for i := 0; i < historyLen; i++ {
		out[i] = historyRing[(start+i)%historyCapacity]
	}
	return out, historyInterval
}

// ensureHistoryStarted covers callers that use the registry without an engine
// (ExecuteTool from their own loop): the recorder starts lazily with the
// environment interval. An engine that disabled it stays disabled.
func ensureHistoryStarted() {
	historyMu.Lock()
	started := historyStarted
	historyMu.Unlock()
	if !started {
		startMetricSampler(envInt(metricsIntervalEnv, defaultMetricsInterval))
	}
}

// ─── Series helpers ────────────────────────────────────────────────────────────

type historyPoint struct {
	TS int64
	V  *float64
}

func seriesOf(def *metricDef, samples []MetricSample) []historyPoint {
	pts := make([]historyPoint, 0, len(samples))
	for i := range samples {
		v := def.at(i, samples)
		// A per-interval metric has no value before the second sample; only a
		// platform gap leaves a null inside a series.
		if i == 0 && def.kind == "per_interval" {
			continue
		}
		pts = append(pts, historyPoint{TS: samples[i].TS, V: v})
	}
	return pts
}

func windowOf(pts []historyPoint, cutoff int64) []historyPoint {
	out := pts[:0:0]
	for _, p := range pts {
		if p.TS >= cutoff {
			out = append(out, p)
		}
	}
	return out
}

func valuesOf(pts []historyPoint) []float64 {
	vals := make([]float64, 0, len(pts))
	for _, p := range pts {
		if p.V != nil {
			vals = append(vals, *p.V)
		}
	}
	return vals
}

// downsample averages the points into at most maxPoints time buckets so the
// model never receives more than a few hundred numbers. A bucket without any
// value keeps its place on the time axis with a null.
func downsample(pts []historyPoint, maxPoints int) []historyPoint {
	if len(pts) <= maxPoints {
		return pts
	}
	out := make([]historyPoint, 0, maxPoints)
	t0, t1 := pts[0].TS, pts[len(pts)-1].TS
	span := float64(t1-t0) + 1
	i := 0
	for b := 0; b < maxPoints && i < len(pts); b++ {
		end := t0 + int64(span*float64(b+1)/float64(maxPoints))
		first := pts[i]
		var sum float64
		n := 0
		for i < len(pts) && pts[i].TS < end {
			if pts[i].V != nil {
				sum += *pts[i].V
				n++
			}
			i++
		}
		if n > 0 {
			v := sum / float64(n)
			out = append(out, historyPoint{TS: first.TS, V: &v})
		} else {
			out = append(out, historyPoint{TS: first.TS, V: nil})
		}
	}
	return out
}

func round4(v float64) float64 {
	return math.Round(v*1e4) / 1e4
}

func mean(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

// summarize describes a series. The trend compares the average of the first
// third of the window with the average of the last third: "rising" or
// "falling" once they differ by at least historyTrendThresholdPct percent,
// "flat" otherwise, "unknown" without any value. A metric that leaves zero is
// reported as rising without a change percent.
func summarize(vals []float64) map[string]any {
	out := map[string]any{"trend": "unknown"}
	n := len(vals)
	if n == 0 {
		return out
	}
	minV, maxV := vals[0], vals[0]
	for _, v := range vals {
		minV = math.Min(minV, v)
		maxV = math.Max(maxV, v)
	}
	out["first"] = round4(vals[0])
	out["last"] = round4(vals[n-1])
	out["min"] = round4(minV)
	out["max"] = round4(maxV)
	out["avg"] = round4(mean(vals))

	k := n / 3
	first, last := vals[0], vals[n-1]
	if k > 0 {
		first, last = mean(vals[:k]), mean(vals[n-k:])
	}
	switch {
	case first == 0 && last == 0:
		out["change_percent"] = 0.0
		out["trend"] = "flat"
	case first == 0:
		out["change_percent"] = nil
		out["trend"] = "rising"
		out["note"] = "was zero at the start of the window"
	default:
		change := (last - first) / math.Abs(first) * 100
		out["change_percent"] = round4(change)
		switch {
		case change >= historyTrendThresholdPct:
			out["trend"] = "rising"
		case change <= -historyTrendThresholdPct:
			out["trend"] = "falling"
		default:
			out["trend"] = "flat"
		}
	}
	return out
}

func argNumber(args map[string]any, key string) (float64, bool) {
	switch v := args[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		var f float64
		if _, err := fmt.Sscanf(v, "%g", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

// historyWindow resolves the requested window (minutes) against the retention.
func historyWindow(args map[string]any, interval int) float64 {
	retentionMin := float64(interval) * historyCapacity / 60
	window := historyDefaultWindowMin
	if v, ok := argNumber(args, "last_minutes"); ok && v > 0 {
		window = v
	}
	if window > historyMaxWindowMin {
		window = historyMaxWindowMin
	}
	if window > retentionMin {
		window = retentionMin
	}
	return window
}

func pointsJSON(pts []historyPoint) []any {
	out := make([]any, 0, len(pts))
	for _, p := range pts {
		if p.V == nil {
			out = append(out, []any{p.TS, nil})
		} else {
			out = append(out, []any{p.TS, round4(*p.V)})
		}
	}
	return out
}

// ─── Tools ─────────────────────────────────────────────────────────────────────

func registerHistoryInspector() {
	RegisterTool("get_metric_history",
		"Time series of one process metric sampled by the agent's flight recorder every DEBUG_AGENT_METRICS_INTERVAL_SECONDS (default 10 s, up to 2 h kept): "+
			metricNames()+". Returns points (oldest first, averaged when there are more than max_points) and a summary with a trend: rising/falling when the last third of the window differs from the first third by 10% or more. "+
			"Use it to answer \"is it growing\", \"when did it start\" and \"is it getting worse\"; start with get_metric_trends to see which metric changed.",
		map[string]ToolParam{
			"metric":       {Type: "string", Description: "Metric name: " + metricNames(), Required: true},
			"last_minutes": {Type: "number", Description: "Window ending now, in minutes (default 10, capped at the retention)", Required: false},
			"max_points":   {Type: "integer", Description: "Max points returned; older points are averaged into buckets (default 60, max 300)", Required: false},
		}, getMetricHistory)

	RegisterTool("get_metric_trends",
		"Trends of every sampled process metric over a window: current, min, max, average, change percent and trend (rising/falling at 10%, flat), most changed first. "+
			"One call shows what is abnormal before drilling in with get_metric_history. Trends need a few minutes of samples after the agent was mounted.",
		map[string]ToolParam{
			"last_minutes": {Type: "number", Description: "Window ending now, in minutes (default 10, capped at the retention)", Required: false},
		}, getMetricTrends)
}

func getMetricHistory(args map[string]any) (any, error) {
	ensureHistoryStarted()
	name, _ := args["metric"].(string)
	if name == "" {
		return map[string]any{"error": "metric is required; one of: " + metricNames()}, nil
	}
	def := findMetricDef(name)
	if def == nil {
		return map[string]any{"error": fmt.Sprintf("unknown metric %q; one of: %s", name, metricNames())}, nil
	}
	samples, interval := historySnapshot()
	window := historyWindow(args, interval)
	base := map[string]any{
		"metric":                    def.name,
		"kind":                      def.kind,
		"unit":                      def.unit,
		"description":               def.desc,
		"window_minutes":            window,
		"sampling_interval_seconds": interval,
		"retention_minutes":         round4(float64(interval) * historyCapacity / 60),
		"total_samples":             len(samples),
	}
	if interval == 0 {
		base["error"] = "metric history is disabled: DEBUG_AGENT_METRICS_INTERVAL_SECONDS=0"
		return base, nil
	}
	if len(samples) == 0 {
		base["message"] = "No metric samples yet: the flight recorder takes its first sample when the agent is mounted and then every sampling_interval_seconds."
		base["sample_count"] = 0
		base["points"] = []any{}
		base["summary"] = summarize(nil)
		return base, nil
	}
	now := historyClock()
	cutoff := now - int64(window*60000)
	pts := windowOf(seriesOf(def, samples), cutoff)
	vals := valuesOf(pts)
	maxPoints := historyDefaultPoints
	if v, ok := argNumber(args, "max_points"); ok && v >= 1 {
		maxPoints = int(math.Min(v, historyMaxPoints))
	}

	base["sample_count"] = len(pts)
	base["latest_sample_age_seconds"] = round4(float64(now-samples[len(samples)-1].TS) / 1000)
	base["points"] = pointsJSON(downsample(pts, maxPoints))
	base["summary"] = summarize(vals)

	available := false
	for i := range samples {
		if def.present(&samples[i]) {
			available = true
			break
		}
	}
	base["available"] = available
	var notes []string
	switch {
	case !available:
		base["message"] = def.name + " is not available on this platform or runtime"
	case len(vals) == 0:
		notes = append(notes, "no value in the window: "+def.desc)
	case len(vals) < 3:
		notes = append(notes, fmt.Sprintf("only %d sample(s) in the window: trends become meaningful after a few minutes", len(vals)))
	}
	if note := youngHistoryNote(samples, now); note != "" {
		notes = append(notes, note)
	}
	if len(notes) > 0 {
		base["note"] = strings.Join(notes, "; ")
	}
	return base, nil
}

// youngHistoryNote warns while the buffer still starts at the agent's mount:
// class loading, JIT and caches warming up dominate the first minutes.
func youngHistoryNote(samples []MetricSample, now int64) string {
	if len(samples) == 0 {
		return ""
	}
	age := float64(now-samples[0].TS) / 1000
	if age >= historyYoungSeconds {
		return ""
	}
	return fmt.Sprintf("history covers only %.0f s since the agent was mounted: start-up effects can dominate trends", age)
}

func getMetricTrends(args map[string]any) (any, error) {
	ensureHistoryStarted()
	samples, interval := historySnapshot()
	window := historyWindow(args, interval)
	out := map[string]any{
		"window_minutes":            window,
		"sampling_interval_seconds": interval,
		"retention_minutes":         round4(float64(interval) * historyCapacity / 60),
		"total_samples":             len(samples),
		"trend_threshold_percent":   historyTrendThresholdPct,
		"trends":                    []any{},
	}
	if interval == 0 {
		out["error"] = "metric history is disabled: DEBUG_AGENT_METRICS_INTERVAL_SECONDS=0"
		return out, nil
	}
	if len(samples) == 0 {
		out["message"] = "No metric samples yet: the flight recorder takes its first sample when the agent is mounted and then every sampling_interval_seconds."
		out["sample_count"] = 0
		return out, nil
	}
	now := historyClock()
	cutoff := now - int64(window*60000)
	inWindow := 0
	for i := range samples {
		if samples[i].TS >= cutoff {
			inWindow++
		}
	}
	out["sample_count"] = inWindow
	out["latest_sample_age_seconds"] = round4(float64(now-samples[len(samples)-1].TS) / 1000)

	type trendRow struct {
		key  float64
		name string
		row  map[string]any
	}
	rows := []trendRow{}
	var unavailable []string
	var notes []string
	for i := range metricDefs {
		def := &metricDefs[i]
		available := false
		for j := range samples {
			if def.present(&samples[j]) {
				available = true
				break
			}
		}
		if !available {
			unavailable = append(unavailable, def.name)
			continue
		}
		vals := valuesOf(windowOf(seriesOf(def, samples), cutoff))
		row := map[string]any{"metric": def.name, "kind": def.kind, "unit": def.unit, "description": def.desc}
		sum := summarize(vals)
		for k, v := range sum {
			row[k] = v
		}
		if len(vals) > 0 {
			row["current"] = round4(vals[len(vals)-1])
		}
		rows = append(rows, trendRow{key: sortKey(sum), name: def.name, row: row})
	}
	// Most changed first; a metric rising from zero counts as a 100% change.
	sort.SliceStable(rows, func(a, b int) bool {
		if rows[a].key != rows[b].key {
			return rows[a].key > rows[b].key
		}
		return rows[a].name < rows[b].name
	})
	trends := make([]any, 0, len(rows))
	for _, r := range rows {
		trends = append(trends, r.row)
	}
	out["trends"] = trends
	if len(unavailable) > 0 {
		out["unavailable_metrics"] = unavailable
	}
	if inWindow < 3 {
		notes = append(notes, fmt.Sprintf("only %d sample(s) in the window: trends become meaningful after a few minutes", inWindow))
	}
	if note := youngHistoryNote(samples, now); note != "" {
		notes = append(notes, note)
	}
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	return out, nil
}

func sortKey(sum map[string]any) float64 {
	change, ok := sum["change_percent"].(float64)
	if !ok {
		if sum["trend"] == "rising" {
			return 100 // left zero during the window
		}
		return 0
	}
	return math.Abs(change)
}

// ─── Collector ─────────────────────────────────────────────────────────────────

// collectorState carries the previous sample's cumulative values.
var collectorState struct {
	valid      bool
	ts         int64
	cpuSeconds float64
	numGC      uint32
	gcCycles   float64
}

func collectMetricSample() MetricSample {
	var s MetricSample
	s.TS = historyClock()
	if v, ok := residentSetSize(); ok {
		s.RSSBytes = &v
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	heap := float64(m.HeapAlloc)
	s.HeapUsedBytes = &heap
	pause := float64(m.PauseTotalNs) / 1e6
	s.GCPauseMsTotal = &pause

	var cpu float64
	if v, ok := cpuSecondsTotal(); ok {
		cpu = v
		s.CPUSecondsTotal = &v
		if collectorState.valid {
			if secs := float64(s.TS-collectorState.ts) / 1000; secs > 0 {
				p := math.Max(0, v-collectorState.cpuSeconds) / secs * 100
				s.CPUPercent = &p
			}
		}
	}
	if v, ok := osThreadCount(); ok {
		s.ThreadCount = &v
	}
	if v, ok := sampledFDCount(); ok {
		s.OpenFDs = &v
	}
	activeMu.RLock()
	active := float64(len(activeByID))
	activeMu.RUnlock()
	s.ActiveRequests = &active

	if collectorState.valid {
		// NumGC is a small counter; accumulate deltas modulo 256 so a wrap
		// (if the runtime ever applies one) cannot produce a spike.
		collectorState.gcCycles += float64((m.NumGC - collectorState.numGC) & 0xff)
	}
	gc := collectorState.gcCycles
	s.GCCount = &gc

	httpTotalsMu.Lock()
	req, ms := float64(httpTotals.count), httpTotals.durationMs
	e5, e4 := float64(httpTotals.status5xx), float64(httpTotals.status4xx)
	httpTotalsMu.Unlock()
	s.RequestCount, s.RequestMsTotal, s.Response5xx, s.Response4xx = &req, &ms, &e5, &e4

	errs := float64(atomic.LoadUint64(&errorCountTotal))
	s.ErrorCount = &errs
	g := float64(runtime.NumGoroutine())
	s.Goroutines = &g

	collectorState.valid, collectorState.ts, collectorState.cpuSeconds, collectorState.numGC = true, s.TS, cpu, m.NumGC
	return s
}
