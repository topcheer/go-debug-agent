package debugagent

import (
	"sort"
	"strings"
	"testing"
)

// ─── get_active_sessions ─────────────────────────────────────────────────────

func TestM8GetActiveSessions_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	withOnlySessionStores(t)
	res := runToolObject(t, "get_active_sessions", nil)
	assertKeysPresent(t, "get_active_sessions", res, "total_sessions", "stores", "message", "count")
	if res["total_sessions"] != 0 {
		t.Errorf("total_sessions = %v, want 0", res["total_sessions"])
	}
}

func TestM8GetActiveSessions_StoreEntriesAndSessions(t *testing.T) {
	withOnlySessionStores(t)
	RegisterSessionStore("web", map[string]any{
		"sess-raw-1": map[string]any{"user_id": "u1", "created_at": "2026-12-14T10:00:00Z", "expires_at": "2026-12-14T11:00:00Z"},
		"sess-raw-2": map[string]any{"user_id": "u2"},
	})
	RegisterSessionStore("api", 42) // a store the reflection cannot read

	res := runToolObject(t, "get_active_sessions", nil)
	stores, _ := res["stores"].([]map[string]any)
	if len(stores) != 2 {
		t.Fatalf("stores = %v", res["stores"])
	}
	byName := map[string]map[string]any{}
	for _, s := range stores {
		byName[s["name"].(string)] = s
	}
	web := byName["web"]
	for _, k := range []string{"name", "active_count", "sessions"} {
		if _, ok := web[k]; !ok {
			t.Errorf("stores[web].%s missing: %v", k, web)
		}
	}
	if web["active_count"] != 2 {
		t.Errorf("stores[web].active_count = %v, want 2", web["active_count"])
	}
	if res["total_sessions"] != 2 {
		t.Errorf("total_sessions = %v, want 2", res["total_sessions"])
	}
	sessions, _ := web["sessions"].([]map[string]any)
	if len(sessions) != 2 {
		t.Fatalf("web sessions = %v", web["sessions"])
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i]["user_id"].(string) < sessions[j]["user_id"].(string) })
	for _, k := range []string{"session_id", "user", "created_at", "expires_at"} {
		if _, ok := sessions[0][k]; !ok {
			t.Errorf("session entry missing %q: %v", k, sessions[0])
		}
	}
	if sid, _ := sessions[0]["session_id"].(string); !strings.HasPrefix(sid, "sha256:") || len(sid) != len("sha256:")+8 {
		t.Errorf("session_id = %q, want Go's 8-hex-character sha256 fingerprint", sid)
	}
	if sessions[0]["user"] != "u1" {
		t.Errorf("user = %v, want u1 (from user_id)", sessions[0]["user"])
	}
	api := byName["api"]
	if _, ok := api["active_count"]; !ok {
		t.Errorf("stores[api].active_count missing: %v", api)
	}
	if api["sessions"] != nil && api["active_count"] == nil {
		t.Errorf("unreadable store: active_count/sessions = %v/%v", api["active_count"], api["sessions"])
	}

	one := runToolObject(t, "get_active_sessions", map[string]any{"store_name": "api"})
	if stores, _ := one["stores"].([]map[string]any); len(stores) != 1 || stores[0]["name"] != "api" {
		t.Errorf("store_name filter: stores = %v", one["stores"])
	}
	if msg, _ := one["message"].(string); msg == "" {
		t.Errorf("unreadable store only: message = %v, want why nothing is reported", one["message"])
	}
	assertDefinitionParams(t, "get_active_sessions", "store", "store_name")
}
