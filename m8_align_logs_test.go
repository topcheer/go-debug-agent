package debugagent

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ─── get_log_buffer ──────────────────────────────────────────────────────────

func TestM8GetLogBuffer_EmptyReturnsEveryCommonKey(t *testing.T) {
	withEmptyLogBuffer(t)
	res := runToolObject(t, "get_log_buffer", nil)
	assertKeysPresent(t, "get_log_buffer", res, "total", "returned", "entries", "filters", "total_in_buffer")
	if res["total"] != 0 || res["returned"] != 0 {
		t.Errorf("total/returned = %v/%v, want 0/0", res["total"], res["returned"])
	}
	filters, _ := res["filters"].(map[string]any)
	for _, k := range []string{"level", "source", "contains", "since_seconds", "limit"} {
		if _, ok := filters[k]; !ok {
			t.Errorf("filters.%s missing: %v", k, filters)
		}
	}
	if filters["limit"] != 20 {
		t.Errorf("filters.limit = %v, want the contract default 20", filters["limit"])
	}
}

func TestM8GetLogBuffer_DefaultReturnsTwenty(t *testing.T) {
	withEmptyLogBuffer(t)
	now := time.Now()
	for i := 0; i < 60; i++ {
		LogCapture(LogEntry{Timestamp: now.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano), Level: "info", Message: fmt.Sprintf("entry %d", i)})
	}
	res := runToolObject(t, "get_log_buffer", nil)
	if res["returned"] != 20 || res["total"] != 60 {
		t.Errorf("total/returned = %v/%v, want 60/20 with the default limit", res["total"], res["returned"])
	}
}

func TestM8GetLogBuffer_FiltersNewestFirstAndException(t *testing.T) {
	withEmptyLogBuffer(t)
	now := time.Now()
	LogCapture(LogEntry{Timestamp: now.Add(-3 * time.Minute).Format(time.RFC3339Nano), Level: "debug", Source: "app", Message: "starting up"})
	LogCapture(LogEntry{Timestamp: now.Format(time.RFC3339Nano), Level: "error", Source: "http", Message: "handler panicked: boom", Fields: map[string]any{"exception": "runtime.Error: boom"}})
	LogCapture(LogEntry{Timestamp: now.Add(-time.Second).Format(time.RFC3339Nano), Level: "warn", Message: "slow query"})

	res := runToolObject(t, "get_log_buffer", map[string]any{"level": "warn"})
	if res["returned"] != 2 {
		t.Errorf("level=warn is the lowest level: returned = %v, want 2 (warn + error)", res["returned"])
	}
	entries, _ := res["entries"].([]map[string]any)
	if entries[0]["level"] != "error" || entries[1]["level"] != "warn" {
		t.Errorf("entries not newest first: %v", res["entries"])
	}
	for _, k := range []string{"timestamp", "level", "source", "message", "exception"} {
		if _, ok := entries[0][k]; !ok {
			t.Errorf("entries[0].%s missing: %v", k, entries[0])
		}
	}
	if entries[1]["source"] != nil {
		t.Errorf("entries[1].source = %v, want null (no source)", entries[1]["source"])
	}
	if ex, _ := entries[0]["exception"].(string); !strings.Contains(ex, "boom") {
		t.Errorf("entries[0].exception = %v, want the fields.exception", entries[0]["exception"])
	}
	if entries[1]["exception"] != nil {
		t.Errorf("entries[1].exception = %v, want null", entries[1]["exception"])
	}

	contains := runToolObject(t, "get_log_buffer", map[string]any{"contains": "PANICKED"})
	if contains["returned"] != 1 {
		t.Errorf("contains (case-insensitive): returned = %v, want 1", contains["returned"])
	}
	recent := runToolObject(t, "get_log_buffer", map[string]any{"since_seconds": float64(30)})
	if recent["returned"] != 2 {
		t.Errorf("since_seconds=30: returned = %v, want 2", recent["returned"])
	}
	limited := runToolObject(t, "get_log_buffer", map[string]any{"limit": float64(1)})
	if limited["returned"] != 1 {
		t.Errorf("limit=1: returned = %v, want 1", limited["returned"])
	}
	assertDefinitionParams(t, "get_log_buffer", "limit", "level", "source", "contains", "since_seconds")
}
