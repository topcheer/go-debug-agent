package debugagent

import (
	"errors"
	"math"
	"sort"
	"strings"
	"testing"
	"time"
)

// resetHistoryForTest detaches the real sampler, clears the buffer and lets the
// tests drive the tools with synthetic samples, so nothing depends on wall time.
func resetHistoryForTest(t *testing.T, interval int) {
	t.Helper()
	stopMetricSampler()
	historyMu.Lock()
	historyLen, historyNext = 0, 0
	historyInterval = interval
	historyStarted = true // never let a test start the real sampler lazily
	historyMu.Unlock()
	prevClock, prevCollect := historyClock, historyCollect
	t.Cleanup(func() {
		historyClock, historyCollect = prevClock, prevCollect
	})
}

var historyBase = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).UnixMilli()

// at returns a sample at the i-th tick of a 10 s cadence with the given fields.
func at(i int, fields MetricSample) MetricSample {
	fields.TS = historyBase + int64(i)*10000
	return fields
}

func f(v float64) *float64 { return &v }

func historyTool(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	res, ok := ExecuteTool(name, args).(map[string]any)
	if !ok {
		t.Fatalf("%s returned %T, want map", name, res)
	}
	if err, _ := res["error"].(string); err != "" {
		t.Fatalf("%s returned error %q", name, err)
	}
	return res
}

func pointValues(t *testing.T, res map[string]any) []any {
	t.Helper()
	raw, ok := res["points"].([]any)
	if !ok {
		t.Fatalf("points = %T, want []any", res["points"])
	}
	return raw
}

func wantNumber(t *testing.T, what string, got any, want float64) {
	t.Helper()
	g, ok := got.(float64)
	if !ok || math.Abs(g-want) > 1e-3 {
		t.Errorf("%s = %#v, want %v", what, got, want)
	}
}

func TestMetricHistoryGaugeWindowAndDownsampling(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < 120; i++ {
		recordSample(at(i, MetricSample{RSSBytes: f(float64(100 + i))}))
	}
	historyClock = func() int64 { return at(120, MetricSample{}).TS }

	res := historyTool(t, "get_metric_history", map[string]any{
		"metric": "rss_bytes", "last_minutes": float64(10), "max_points": float64(30),
	})
	if res["error"] != nil {
		t.Fatalf("error: %v", res["error"])
	}
	// The window covers the last 10 of the 20 minutes: samples 60..119.
	if res["sample_count"] != 60 || res["total_samples"] != 120 {
		t.Errorf("sample_count=%v total_samples=%v, want 60 / 120", res["sample_count"], res["total_samples"])
	}
	pts := pointValues(t, res)
	if len(pts) != 30 {
		t.Fatalf("got %d points, want 30", len(pts))
	}
	first, _ := pts[0].([]any)
	last, _ := pts[len(pts)-1].([]any)
	if first[0].(int64) >= last[0].(int64) || first[1].(float64) >= last[1].(float64) {
		t.Errorf("points are not oldest-first and increasing: %v ... %v", first, last)
	}
	summary := res["summary"].(map[string]any)
	if summary["trend"] != "rising" {
		t.Errorf("trend = %v, want rising", summary["trend"])
	}
	// First third of the window averages 169.5, last third 209.5: +23.6%.
	wantNumber(t, "change_percent", summary["change_percent"], 23.5988)
	wantNumber(t, "summary.first", summary["first"], 160)
	wantNumber(t, "summary.last", summary["last"], 219)
	wantNumber(t, "window_minutes", res["window_minutes"], 10)
	wantNumber(t, "retention_minutes", res["retention_minutes"], 120)
	if res["sampling_interval_seconds"] != 10 || res["available"] != true || res["unit"] != "bytes" || res["kind"] != "gauge" {
		t.Errorf("metadata = interval %v available %v unit %v kind %v", res["sampling_interval_seconds"], res["available"], res["unit"], res["kind"])
	}
}

func TestMetricHistoryDerivesRatesFromCounters(t *testing.T) {
	resetHistoryForTest(t, 10)
	counts := []float64{0, 6, 6, 18}
	durations := []float64{0, 600, 600, 5400}
	e5 := []float64{0, 1, 1, 1}
	errs := []float64{0, 0, 5, 5}
	for i := range counts {
		recordSample(at(i, MetricSample{RequestCount: &counts[i], RequestMsTotal: &durations[i], Response5xx: &e5[i], ErrorCount: &errs[i]}))
	}
	historyClock = func() int64 { return at(3, MetricSample{}).TS }

	cases := map[string][]*float64{
		"request_rate":       {f(0.6), f(0), f(1.2)},
		"request_latency_ms": {f(100), nil, f(400)}, // no request completed in the second interval
		"response_5xx_rate":  {f(0.1), f(0), f(0)},
		"error_rate":         {f(0), f(0.5), f(0)},
	}
	for metric, want := range cases {
		res := historyTool(t, "get_metric_history", map[string]any{"metric": metric})
		pts := pointValues(t, res)
		if len(pts) != len(want) {
			t.Errorf("%s: %d points, want %d", metric, len(pts), len(want))
			continue
		}
		for i, w := range want {
			p := pts[i].([]any)
			if w == nil {
				if p[1] != nil {
					t.Errorf("%s[%d] = %v, want null", metric, i, p[1])
				}
				continue
			}
			wantNumber(t, metric+"["+string(rune('0'+i))+"]", p[1], *w)
		}
		if res["kind"] != "per_interval" {
			t.Errorf("%s kind = %v, want per_interval", metric, res["kind"])
		}
	}
}

func TestMetricHistoryRejectsUnknownMetric(t *testing.T) {
	resetHistoryForTest(t, 10)
	res, _ := ExecuteTool("get_metric_history", map[string]any{}).(map[string]any)
	if err := res["error"].(string); !strings.Contains(err, "metric is required") || !strings.Contains(err, "rss_bytes") {
		t.Errorf("error = %q, want it to name the requirement and the metrics", err)
	}
	res, _ = ExecuteTool("get_metric_history", map[string]any{"metric": "nope"}).(map[string]any)
	if err := res["error"].(string); !strings.Contains(err, `unknown metric "nope"`) || !strings.Contains(err, "gc_pause_ms") {
		t.Errorf("error = %q, want the unknown name and the list", err)
	}
}

func TestMetricHistoryBeforeFirstSample(t *testing.T) {
	resetHistoryForTest(t, 10)
	res := historyTool(t, "get_metric_history", map[string]any{"metric": "heap_used_bytes"})
	if msg, _ := res["message"].(string); !strings.Contains(msg, "No metric samples yet") {
		t.Errorf("message = %q", res["message"])
	}
	if pts := pointValues(t, res); len(pts) != 0 {
		t.Errorf("points = %v, want none", pts)
	}
	if trend := res["summary"].(map[string]any)["trend"]; trend != "unknown" {
		t.Errorf("trend = %v, want unknown", trend)
	}
	trends := historyTool(t, "get_metric_trends", nil)
	if msg, _ := trends["message"].(string); !strings.Contains(msg, "No metric samples yet") || len(trends["trends"].([]any)) != 0 {
		t.Errorf("trends before the first sample = %v", trends)
	}
}

func TestMetricHistoryReportsWhenDisabled(t *testing.T) {
	resetHistoryForTest(t, 0)
	for _, name := range []string{"get_metric_history", "get_metric_trends"} {
		args := map[string]any{}
		if name == "get_metric_history" {
			args["metric"] = "rss_bytes"
		}
		res, _ := ExecuteTool(name, args).(map[string]any)
		if err, _ := res["error"].(string); !strings.Contains(err, "DEBUG_AGENT_METRICS_INTERVAL_SECONDS=0") {
			t.Errorf("%s error = %q, want the disabled message", name, err)
		}
	}
}

func TestMetricHistoryUnavailableOnPlatform(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < 3; i++ {
		recordSample(at(i, MetricSample{HeapUsedBytes: f(1)}))
	}
	res := historyTool(t, "get_metric_history", map[string]any{"metric": "rss_bytes"})
	if res["available"] != false {
		t.Errorf("available = %v, want false", res["available"])
	}
	if msg, _ := res["message"].(string); !strings.Contains(msg, "not available") {
		t.Errorf("message = %q", res["message"])
	}
}

func TestMetricTrendsMostChangedFirst(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < 6; i++ {
		recordSample(at(i, MetricSample{RSSBytes: f(float64(100 + 20*i)), HeapUsedBytes: f(50)}))
	}
	historyClock = func() int64 { return at(5, MetricSample{}).TS }

	res := historyTool(t, "get_metric_trends", map[string]any{})
	trends := res["trends"].([]any)
	if len(trends) != 2 {
		t.Fatalf("got %d trends, want 2: %v", len(trends), trends)
	}
	top := trends[0].(map[string]any)
	if top["metric"] != "rss_bytes" || top["trend"] != "rising" {
		t.Errorf("first trend = %v, want rss_bytes rising", top)
	}
	// First third of the window averages 110, last third 190: +72.7%.
	wantNumber(t, "rss change_percent", top["change_percent"], 72.7273)
	wantNumber(t, "rss current", top["current"], 200)
	calm := trends[1].(map[string]any)
	if calm["metric"] != "heap_used_bytes" || calm["trend"] != "flat" {
		t.Errorf("second trend = %v, want heap_used_bytes flat", calm)
	}
	unavailable := strings.Join(toStrings(res["unavailable_metrics"]), " ")
	for _, name := range []string{"goroutines", "cpu_percent", "request_rate"} {
		if !strings.Contains(unavailable, name) {
			t.Errorf("unavailable_metrics = %q, want it to list %s", unavailable, name)
		}
	}
	if res["sample_count"] != 6 || res["trend_threshold_percent"] != 10.0 {
		t.Errorf("sample_count=%v threshold=%v", res["sample_count"], res["trend_threshold_percent"])
	}

	// A window that only covers the last two samples says so instead of
	// presenting a two-point trend as a finding.
	short := historyTool(t, "get_metric_trends", map[string]any{"last_minutes": 0.25})
	if note, _ := short["note"].(string); !strings.Contains(note, "only 2 sample(s)") || short["sample_count"] != 2 {
		t.Errorf("short window = sample_count %v note %q", short["sample_count"], short["note"])
	}
}

func toStrings(v any) []string {
	items, _ := v.([]string)
	return items
}

func TestMetricHistoryYoungHistoryNote(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < 6; i++ {
		recordSample(at(i, MetricSample{HeapUsedBytes: f(float64(i))}))
	}
	historyClock = func() int64 { return at(5, MetricSample{}).TS } // 50 s after mount
	for _, name := range []string{"get_metric_history", "get_metric_trends"} {
		args := map[string]any{"metric": "heap_used_bytes"}
		res, _ := ExecuteTool(name, args).(map[string]any)
		if note, _ := res["note"].(string); !strings.Contains(note, "history covers only 50 s since the agent was mounted") {
			t.Errorf("%s note = %q, want the start-up warning", name, note)
		}
	}
	// Once the buffer reaches back beyond two minutes the warning disappears.
	historyClock = func() int64 { return at(5, MetricSample{}).TS + 120*1000 }
	res, _ := ExecuteTool("get_metric_trends", nil).(map[string]any)
	if res["sample_count"] != 6 || res["note"] != nil {
		t.Errorf("old buffer: sample_count=%v note=%v, want all six samples and no note", res["sample_count"], res["note"])
	}
}

func TestHistoryRingKeepsLastCapacitySamples(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < historyCapacity+10; i++ {
		recordSample(at(i, MetricSample{HeapUsedBytes: f(float64(i))}))
	}
	samples, _ := historySnapshot()
	if len(samples) != historyCapacity {
		t.Fatalf("kept %d samples, want %d", len(samples), historyCapacity)
	}
	if samples[0].TS != at(10, MetricSample{}).TS || samples[len(samples)-1].TS != at(historyCapacity+9, MetricSample{}).TS {
		t.Errorf("ring kept the wrong range: first %d last %d", samples[0].TS, samples[len(samples)-1].TS)
	}
	historyClock = func() int64 { return at(historyCapacity+9, MetricSample{}).TS }
	// A window larger than the retention is clamped to it.
	res := historyTool(t, "get_metric_history", map[string]any{"metric": "heap_used_bytes", "last_minutes": float64(100000)})
	wantNumber(t, "window_minutes", res["window_minutes"], 120)
	if res["sample_count"] != historyCapacity {
		t.Errorf("sample_count = %v, want %d", res["sample_count"], historyCapacity)
	}
	if pts := pointValues(t, res); len(pts) != historyDefaultPoints {
		t.Errorf("got %d points, want the default %d", len(pts), historyDefaultPoints)
	}
}

func TestMetricHistoryClampsMaxPoints(t *testing.T) {
	resetHistoryForTest(t, 10)
	for i := 0; i < 400; i++ {
		recordSample(at(i, MetricSample{HeapUsedBytes: f(float64(i))}))
	}
	historyClock = func() int64 { return at(399, MetricSample{}).TS }
	res := historyTool(t, "get_metric_history", map[string]any{"metric": "heap_used_bytes", "last_minutes": float64(120), "max_points": float64(5000)})
	if pts := pointValues(t, res); len(pts) != historyMaxPoints {
		t.Errorf("got %d points, want the cap %d", len(pts), historyMaxPoints)
	}
}

func TestSampleMetricsDropsCollectorPanic(t *testing.T) {
	resetHistoryForTest(t, 10)
	historyCollect = func() MetricSample { panic("collector exploded") }
	sampleMetrics()
	if samples, _ := historySnapshot(); len(samples) != 0 {
		t.Errorf("a panicking collector recorded %d sample(s)", len(samples))
	}
}

func TestNormalizeMetricsInterval(t *testing.T) {
	cases := map[int]int{0: 0, -5: defaultMetricsInterval, 5: 5, 5000: defaultMetricsInterval, maxMetricsInterval: maxMetricsInterval}
	for in, want := range cases {
		if got := normalizeMetricsInterval(in); got != want {
			t.Errorf("normalizeMetricsInterval(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestFlightRecorderSeesTrackerAndErrorCounters(t *testing.T) {
	before := collectMetricSample()
	time.Sleep(5 * time.Millisecond) // a measurable interval for cpu_percent
	RecordHTTPRequest("GET", "/ok", 200, 5, "c")
	RecordHTTPRequest("GET", "/boom", 500, 25, "c")
	RecordHTTPRequest("GET", "/nf", 404, 1, "c")
	CaptureError(errors.New("captured"), "stack")
	end := BeginRequest("GET", "/slow", "c")
	after := collectMetricSample()
	end(200)

	wantNumber(t, "request count delta", *after.RequestCount-*before.RequestCount, 3)
	wantNumber(t, "5xx delta", *after.Response5xx-*before.Response5xx, 1)
	wantNumber(t, "4xx delta", *after.Response4xx-*before.Response4xx, 1)
	wantNumber(t, "duration delta", *after.RequestMsTotal-*before.RequestMsTotal, 31)
	wantNumber(t, "error delta", *after.ErrorCount-*before.ErrorCount, 1)
	wantNumber(t, "active delta", *after.ActiveRequests-*before.ActiveRequests, 1)
	if after.HeapUsedBytes == nil || after.GCCount == nil || after.Goroutines == nil {
		t.Errorf("heap/gc/goroutines missing from the sample: %+v", after)
	}
	if after.CPUPercent == nil || *after.CPUPercent < 0 {
		t.Errorf("cpu_percent = %v, want a non-negative value on unix", deref(after.CPUPercent))
	}
	if *after.GCCount < *before.GCCount {
		t.Errorf("gc_count went backwards: %v -> %v", *before.GCCount, *after.GCCount)
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestHistoryToolsAreReadOnlyAndCategorised(t *testing.T) {
	initInspectors()
	exposed := toolNames(AllSchemas())
	for _, name := range []string{"get_metric_history", "get_metric_trends"} {
		td := registry.tools[name]
		if td == nil || td.Mutating {
			t.Errorf("%s missing or marked mutating", name)
			continue
		}
		if !exposed[name] {
			t.Errorf("%s is not offered to the model", name)
		}
		if got := extractCategory(name); got != "Metrics" {
			t.Errorf("extractCategory(%s) = %q, want Metrics", name, got)
		}
	}
	if _, ok := registry.tools["get_metric_history"].Params["metric"]; !ok {
		t.Errorf("get_metric_history has no metric parameter")
	}
}

// TestAllToolsExecuteWithEmptyArgs is the permanent registry-path smoke test:
// every tool offered to the model must answer empty arguments with a plain
// result. A "x is required" message is fine; a panic or runtime error text is not.
func TestAllToolsExecuteWithEmptyArgs(t *testing.T) {
	initInspectors()
	names := ToolNames()
	sort.Strings(names)
	for _, name := range names {
		td := registry.tools[name]
		if td.Mutating || name == "test_panic_tool" || name == "test_err_tool" {
			continue
		}
		res, ok := ExecuteTool(name, map[string]any{}).(map[string]any)
		if !ok {
			t.Errorf("%s returned %T, want map", name, res)
			continue
		}
		err, _ := res["error"].(string)
		lower := strings.ToLower(err)
		for _, bad := range []string{"panic", "runtime error", "goroutine ", "invalid memory address", "nil pointer"} {
			if strings.Contains(lower, bad) {
				t.Errorf("%s: exception-style error %q", name, err)
			}
		}
	}
}

// TestStartMetricSamplerIsIdempotentAndSamplesImmediately runs last: it starts
// the real sampler and leaves production behaviour (a not-started recorder that
// the next engine start launches) behind.
func TestStartMetricSamplerIsIdempotentAndSamplesImmediately(t *testing.T) {
	stopMetricSampler()
	historyMu.Lock()
	historyLen, historyNext = 0, 0
	historyStarted = false
	historyMu.Unlock()
	t.Cleanup(func() {
		stopMetricSampler()
		historyMu.Lock()
		historyLen, historyNext = 0, 0
		historyInterval = defaultMetricsInterval
		historyStarted = false
		historyMu.Unlock()
	})

	startMetricSampler(3600)
	startMetricSampler(1) // ignored: the first start wins

	deadline := time.Now().Add(5 * time.Second)
	for {
		historyMu.Lock()
		n, interval := historyLen, historyInterval
		historyMu.Unlock()
		if n >= 1 {
			if interval != 3600 {
				t.Errorf("sampling interval = %d, want the first start's 3600", interval)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sampler took no first sample within 5 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	samples, _ := historySnapshot()
	if samples[0].HeapUsedBytes == nil {
		t.Errorf("the real collector recorded no heap value: %+v", samples[0])
	}
	// The disabled recorder never starts and says so through the tools.
	stopMetricSampler()
	historyMu.Lock()
	historyLen, historyNext = 0, 0
	historyStarted = false
	historyMu.Unlock()
	startMetricSampler(0)
	historyMu.Lock()
	started, interval := historyStarted, historyInterval
	historyMu.Unlock()
	if !started || interval != 0 {
		t.Errorf("disabled recorder: started=%v interval=%d", started, interval)
	}
}
