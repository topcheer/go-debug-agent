package debugagent

import (
	"testing"
	"time"
)

// ─── get_health_detail ───────────────────────────────────────────────────────

func TestM8GetHealthDetail_NotFoundAndRun(t *testing.T) {
	withOnlyHealthChecks(t)
	RegisterHealthCheck("db", func() (string, map[string]any) { return "DEGRADED", map[string]any{"latency_ms": 3} })

	missing := runToolObject(t, "get_health_detail", map[string]any{"component_name": "m8-no-such-check"})
	assertKeysPresent(t, "get_health_detail", missing, "name", "status", "latency_ms", "details", "available", "error", "timestamp")
	if avail, _ := missing["available"].([]string); len(avail) != 1 || avail[0] != "db" {
		t.Errorf("available = %v, want [db]", missing["available"])
	}
	if missing["status"] != nil || missing["latency_ms"] != nil || missing["timestamp"] != nil {
		t.Errorf("not run: status/latency_ms/timestamp = %v/%v/%v", missing["status"], missing["latency_ms"], missing["timestamp"])
	}

	res := runToolObject(t, "get_health_detail", map[string]any{"component_name": "db"})
	for _, k := range []string{"name", "status", "latency_ms", "details", "available", "error", "timestamp"} {
		if _, ok := res[k]; !ok {
			t.Errorf("%s missing: %v", k, res)
		}
	}
	if res["name"] != "db" || res["status"] != "DEGRADED" || res["error"] != nil || res["available"] != nil {
		t.Errorf("name/status/error/available = %v/%v/%v/%v", res["name"], res["status"], res["error"], res["available"])
	}
	if _, ok := res["latency_ms"].(float64); !ok {
		t.Errorf("latency_ms = %v, want a number", res["latency_ms"])
	}
	if ts, ok := res["timestamp"].(string); !ok {
		t.Errorf("timestamp = %v, want an RFC 3339 string", res["timestamp"])
	} else if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Errorf("timestamp = %q is not RFC 3339: %v", ts, err)
	}
	assertDefinitionParams(t, "get_health_detail", "component_name")
}
