package debugagent

import (
	"testing"
)

// ─── detect_pool_leaks ───────────────────────────────────────────────────────

func TestM8DetectPoolLeaks_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	withOnlyDBs(t)
	res := runToolObject(t, "detect_pool_leaks", nil)
	assertKeysPresent(t, "detect_pool_leaks", res, "leak_detected", "threshold_seconds", "pools", "message", "count", "overall_risk", "databases")
	if res["leak_detected"] != false || res["threshold_seconds"] != float64(30) {
		t.Errorf("leak_detected/threshold_seconds = %v/%v, want false/30", res["leak_detected"], res["threshold_seconds"])
	}
	if pools, ok := res["pools"].([]map[string]any); !ok || len(pools) != 0 {
		t.Errorf("pools = %v, want an empty list", res["pools"])
	}
}

func TestM8DetectPoolLeaks_PoolsWithCommonKeysAndParams(t *testing.T) {
	withOnlyDBs(t)
	withRegisteredDB(t, "orders")
	withRegisteredDB(t, "audit")
	t.Setenv("M8_UNUSED", "1")

	res := runToolObject(t, "detect_pool_leaks", nil)
	pools, _ := res["pools"].([]map[string]any)
	if len(pools) != 2 || pools[0]["name"] != "audit" {
		t.Fatalf("pools = %v, want audit and orders sorted", res["pools"])
	}
	p := pools[0]
	for _, k := range []string{"name", "leak_detected", "risk_level", "issues", "long_held_connections", "stats"} {
		if _, ok := p[k]; !ok {
			t.Errorf("pools[0].%s missing: %v", k, p)
		}
	}
	if p["risk_level"] != "none" || p["leak_detected"] != false {
		t.Errorf("risk_level/leak_detected = %v/%v", p["risk_level"], p["leak_detected"])
	}
	if p["long_held_connections"] != nil {
		t.Errorf("long_held_connections = %v, want null (database/sql reports no checkout time)", p["long_held_connections"])
	}
	stats, _ := p["stats"].(map[string]any)
	for _, k := range []string{"total", "idle", "active", "waiting", "max"} {
		if _, ok := stats[k]; !ok {
			t.Errorf("pools[0].stats.%s missing: %v", k, stats)
		}
	}
	issues, _ := p["issues"].([]map[string]any)
	if len(issues) == 0 {
		t.Fatalf("pools[0].issues empty")
	}
	if _, ok := issues[0]["message"]; !ok {
		t.Errorf("pools[0].issues[0].message missing: %v", issues[0])
	}

	one := runToolObject(t, "detect_pool_leaks", map[string]any{"pool_name": "orders", "threshold_seconds": float64(7)})
	if one["threshold_seconds"] != float64(7) {
		t.Errorf("threshold_seconds = %v, want 7", one["threshold_seconds"])
	}
	if pools, _ := one["pools"].([]map[string]any); len(pools) != 1 || pools[0]["name"] != "orders" {
		t.Errorf("pool_name filter: pools = %v", one["pools"])
	}
	legacy := runToolObject(t, "detect_pool_leaks", map[string]any{"db_name": "audit"})
	if pools, _ := legacy["pools"].([]map[string]any); len(pools) != 1 || pools[0]["name"] != "audit" {
		t.Errorf("db_name filter (kept): pools = %v", legacy["pools"])
	}
	assertDefinitionParams(t, "detect_pool_leaks", "db_name", "pool_name", "threshold_seconds")
}

// ─── get_pool_wait_stats ─────────────────────────────────────────────────────

func TestM8GetPoolWaitStats_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	withOnlyDBs(t)
	res := runToolObject(t, "get_pool_wait_stats", nil)
	assertKeysPresent(t, "get_pool_wait_stats", res, "pool_count", "pools", "message", "count", "stats")
}

func TestM8GetPoolWaitStats_PoolsListWithCommonKeys(t *testing.T) {
	withOnlyDBs(t)
	withRegisteredDB(t, "orders")
	res := runToolObject(t, "get_pool_wait_stats", nil)
	if res["pool_count"] != 1 {
		t.Errorf("pool_count = %v, want 1", res["pool_count"])
	}
	pools, _ := res["pools"].([]map[string]any)
	if len(pools) != 1 {
		t.Fatalf("pools = %v", res["pools"])
	}
	p := pools[0]
	for _, k := range []string{"name", "sample_count", "wait_count", "avg_wait_ms", "min_wait_ms", "max_wait_ms", "p95_wait_ms", "timeout_count", "threads_waiting", "estimated", "message"} {
		if _, ok := p[k]; !ok {
			t.Errorf("pools[0].%s missing: %v", k, p)
		}
	}
	if p["sample_count"] != 0 || p["p95_wait_ms"] != nil || p["timeout_count"] != nil || p["threads_waiting"] != nil {
		t.Errorf("nothing measured: sample_count/p95/timeout/threads = %v/%v/%v/%v", p["sample_count"], p["p95_wait_ms"], p["timeout_count"], p["threads_waiting"])
	}
	if p["estimated"] != false {
		t.Errorf("estimated = %v, want false when no figure is derived", p["estimated"])
	}
	if _, ok := res["stats"].([]map[string]any); !ok {
		t.Errorf("stats (platform key) = %v", res["stats"])
	}

	one := runToolObject(t, "get_pool_wait_stats", map[string]any{"pool_name": "orders"})
	if pools, _ := one["pools"].([]map[string]any); len(pools) != 1 || pools[0]["name"] != "orders" {
		t.Errorf("pool_name filter: pools = %v", one["pools"])
	}
	assertDefinitionParams(t, "get_pool_wait_stats", "db_name", "pool_name")
}
