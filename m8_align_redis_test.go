package debugagent

import (
	"testing"
)

// ─── get_redis_latency ───────────────────────────────────────────────────────

func TestM8GetRedisLatency_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	withOnlyRedisClients(t)
	res := runToolObject(t, "get_redis_latency", nil)
	assertKeysPresent(t, "get_redis_latency", res, "client_count", "clients", "message", "count")
	if res["client_count"] != 0 {
		t.Errorf("client_count = %v, want 0", res["client_count"])
	}
}

func TestM8GetRedisLatency_ClientsListWithMilliseconds(t *testing.T) {
	withOnlyRedisClients(t)
	RegisterRedisClient("cache", &m8RedisClient{})
	RegisterRedisClient("queue", &m8RedisClient{})
	RegisterRedisClient("broken", &m8RedisClient{fail: true})

	res := runToolObject(t, "get_redis_latency", nil)
	if res["client_count"] != 3 {
		t.Errorf("client_count = %v, want 3", res["client_count"])
	}
	if res["message"] != nil {
		t.Errorf("message = %v, want null when clients are reported", res["message"])
	}
	clients, _ := res["clients"].([]map[string]any)
	if len(clients) != 3 {
		t.Fatalf("clients = %v", res["clients"])
	}
	byName := map[string]map[string]any{}
	for _, c := range clients {
		byName[c["name"].(string)] = c
	}
	c := byName["cache"]
	for _, k := range []string{"name", "samples", "successful_pings", "failed_pings", "min_ms", "avg_ms", "max_ms", "budget_exceeded"} {
		if _, ok := c[k]; !ok {
			t.Errorf("clients[cache].%s missing: %v", k, c)
		}
	}
	for _, k := range []string{"min_ms", "avg_ms", "max_ms"} {
		if _, ok := c[k].(float64); !ok {
			t.Errorf("clients[cache].%s = %v, want a number", k, c[k])
		}
	}
	// The platform keys stay.
	for _, k := range []string{"min_us", "avg_us", "max_us", "min", "avg", "max"} {
		if _, ok := c[k]; !ok {
			t.Errorf("clients[cache].%s (platform key) missing", k)
		}
	}
	broken := byName["broken"]
	if broken["min_ms"] != nil || broken["successful_pings"] != 0 || broken["failed_pings"] != 10 {
		t.Errorf("failing client: min_ms/successful/failed = %v/%v/%v", broken["min_ms"], broken["successful_pings"], broken["failed_pings"])
	}
	if _, ok := broken["error"].(string); !ok {
		t.Errorf("failing client: error = %v, want the failure", broken["error"])
	}

	one := runToolObject(t, "get_redis_latency", map[string]any{"client_name": "queue", "samples": float64(3)})
	if clients, _ := one["clients"].([]map[string]any); len(clients) != 1 || clients[0]["name"] != "queue" || clients[0]["samples"] != 3 {
		t.Errorf("client_name/samples: clients = %v", one["clients"])
	}
	if one["client_count"] != 3 {
		t.Errorf("client_count with a filter = %v, want 3 (registered clients)", one["client_count"])
	}
	assertDefinitionParams(t, "get_redis_latency", "name", "client_name", "samples")
}
