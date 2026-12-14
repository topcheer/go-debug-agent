package debugagent

import (
	"testing"
)

// ─── get_gc_stats ────────────────────────────────────────────────────────────

func TestM8Rework_GetGCStatsCommonKeys(t *testing.T) {
	initInspectors()
	res := runToolObject(t, "get_gc_stats", nil)
	assertKeysPresent(t, "get_gc_stats", res, "collection_count", "generation_counts", "pause_total_ms", "heap_size_bytes", "last_gc", "error", "num_gc", "pause_total")
	if _, ok := res["collection_count"].(uint32); !ok {
		if _, ok := res["collection_count"].(int); !ok {
			t.Errorf("collection_count = %T %v, want an int", res["collection_count"], res["collection_count"])
		}
	}
	if res["generation_counts"] != nil {
		t.Errorf("generation_counts = %v, want null (Go has no generations)", res["generation_counts"])
	}
	if _, ok := res["pause_total_ms"].(float64); !ok {
		t.Errorf("pause_total_ms = %v, want a number", res["pause_total_ms"])
	}
	if _, ok := res["heap_size_bytes"].(float64); !ok {
		if _, ok := res["heap_size_bytes"].(uint64); !ok {
			t.Errorf("heap_size_bytes = %v, want a number", res["heap_size_bytes"])
		}
	}
	if s, _ := res["last_gc"].(string); s == "" {
		t.Errorf("last_gc = %v, want RFC 3339", res["last_gc"])
	}
	if res["error"] != nil {
		t.Errorf("error = %v, want null", res["error"])
	}
}
