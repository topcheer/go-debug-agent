package debugagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func registerTempTool(t *testing.T, name string, fn ToolFunc) {
	t.Helper()
	RegisterTool(name, "temporary M3 test tool", nil, fn)
	t.Cleanup(func() {
		registry.mu.Lock()
		delete(registry.tools, name)
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	})
}

func TestExitRedactionNestedObjectsArraysAndJSONStrings(t *testing.T) {
	initInspectors()

	registerTempTool(t, "m3_nested_probe", func(args map[string]any) (any, error) {
		return map[string]any{
			// Sensitive keys (mixed case, separators, camelCase, scalars, objects, arrays)
			"password":         "SENTINEL_PASSWORD",
			"db_passwd":        "SENTINEL_PASSWD",
			"adminPwd":         "SENTINEL_PWD",
			"client-secret":    "SENTINEL_CLIENT_SECRET",
			"authToken":        "SENTINEL_TOKEN",
			"api_key":          "SENTINEL_API_KEY",
			"accessKey":        "SENTINEL_ACCESS_KEY",
			"private_key":      "SENTINEL_PRIVATE_KEY",
			"signingKey":       "SENTINEL_SIGNING_KEY",
			"encryption-key":   "SENTINEL_ENCRYPTION_KEY",
			"credential":       map[string]any{"user": "alice", "pass": "SENTINEL_CRED_OBJ"},
			"api_keys":         []string{"SENTINEL_ARR_K1", "SENTINEL_ARR_K2"},
			"authorization":    "SENTINEL_AUTH_HEADER",
			"cookie":           "SENTINEL_COOKIE_VAL",
			"Set-Cookie":       "SENTINEL_SET_COOKIE_VAL",
			"session_id":       "SENTINEL_RAW_SESSION_ID",
			"jwt":              "SENTINEL_JWT_FIELD",
			"bearer":           "SENTINEL_BEARER_FIELD",
			"db_dsn":           "SENTINEL_DSN_FIELD",
			"connectionString": "SENTINEL_CONN_STRING",
			"accountKey":       "SENTINEL_ACCOUNT_KEY",
			"sharedAccessKey":  "SENTINEL_SHARED_ACCESS_KEY",
			"numeric_token":    987654321,
			"nested": map[string]any{
				"inner": []any{
					map[string]any{"secret": "SENTINEL_DEEP_SECRET", "label": "keep-me"},
				},
			},
			// JSON string payload containing secrets + exempt metadata
			"json_payload": `{"api_key":"SENTINEL_JSON_APIKEY","nested":{"password":"SENTINEL_JSON_PASS"},"password_policy":{"min_length":12,"require_digit":true},"ok":true}`,
			// Unparseable JSON-like string with value pattern
			"broken_json": `{"note":"truncated sk-SENTINEL_BROKEN_JSON_KEY`,
			// Metadata keys (Rule 3) — MUST remain readable
			"password_policy": map[string]any{
				"min_length":    12,
				"require_digit": true,
			},
			"token_count":         42,
			"has_secret":          true,
			"is_token_valid":      true,
			"secret_length":       32,
			"api_key_present":     true,
			"token_ttl":           3600,
			"password_expiry":     90,
			"jwt_algorithm":       "HS256",
			"secret_configured":   true,
			"secret_required":     true,
			"secret_rotation":     "30d",
			"session_id_timeout":  1800,
			"api_key_name":        "X-API-Key",
			"token_status":        "active",
			"max_token_size":      4096,
			"min_password_length": 8,
			"token_limit":         100,
			"token_age":           60,
			"token_enabled":       true,
			"token_type":          "jwt",
		}, nil
	})

	res, ok := ExecuteTool("m3_nested_probe", nil).(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res)
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	raw := string(encoded)

	sentinels := []string{
		"SENTINEL_PASSWORD", "SENTINEL_PASSWD", "SENTINEL_PWD",
		"SENTINEL_CLIENT_SECRET", "SENTINEL_TOKEN", "SENTINEL_API_KEY",
		"SENTINEL_ACCESS_KEY", "SENTINEL_PRIVATE_KEY", "SENTINEL_SIGNING_KEY",
		"SENTINEL_ENCRYPTION_KEY", "SENTINEL_CRED_OBJ", "SENTINEL_ARR_K1", "SENTINEL_ARR_K2",
		"SENTINEL_AUTH_HEADER", "SENTINEL_COOKIE_VAL", "SENTINEL_SET_COOKIE_VAL",
		"SENTINEL_RAW_SESSION_ID", "SENTINEL_JWT_FIELD", "SENTINEL_BEARER_FIELD",
		"SENTINEL_DSN_FIELD", "SENTINEL_CONN_STRING", "SENTINEL_ACCOUNT_KEY",
		"SENTINEL_SHARED_ACCESS_KEY", "987654321", "SENTINEL_DEEP_SECRET",
		"SENTINEL_JSON_APIKEY", "SENTINEL_JSON_PASS", "SENTINEL_BROKEN_JSON_KEY",
	}
	for _, s := range sentinels {
		if strings.Contains(raw, s) {
			t.Errorf("sentinel %q leaked in tool output: %s", s, raw)
		}
	}

	// Sensitive object/array must be replaced as a whole with "[REDACTED]".
	if res["credential"] != "[REDACTED]" {
		t.Errorf("credential object = %#v, want [REDACTED]", res["credential"])
	}
	if res["api_keys"] != "[REDACTED]" {
		t.Errorf("api_keys array = %#v, want [REDACTED]", res["api_keys"])
	}
	if res["numeric_token"] != "[REDACTED]" {
		t.Errorf("numeric_token = %#v, want [REDACTED]", res["numeric_token"])
	}

	// Metadata keys must stay readable.
	if res["token_count"] != 42 {
		t.Errorf("token_count = %v, want 42", res["token_count"])
	}
	if res["has_secret"] != true {
		t.Errorf("has_secret = %v, want true", res["has_secret"])
	}
	if res["is_token_valid"] != true {
		t.Errorf("is_token_valid = %v, want true", res["is_token_valid"])
	}
	if res["jwt_algorithm"] != "HS256" {
		t.Errorf("jwt_algorithm = %v, want HS256", res["jwt_algorithm"])
	}
	if res["api_key_name"] != "X-API-Key" {
		t.Errorf("api_key_name = %v, want X-API-Key", res["api_key_name"])
	}
	pp, ok := res["password_policy"].(map[string]any)
	if !ok || pp["min_length"] != 12 || pp["require_digit"] != true {
		t.Errorf("password_policy = %#v, want readable map {min_length:12, require_digit:true}", res["password_policy"])
	}

	// JSON string must remain valid JSON with redacted secrets and intact metadata.
	jsonPayload, _ := res["json_payload"].(string)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonPayload), &parsed); err != nil {
		t.Fatalf("json_payload not valid JSON after redaction: %v (%q)", err, jsonPayload)
	}
	if parsed["api_key"] != "[REDACTED]" {
		t.Errorf("json_payload api_key = %v, want [REDACTED]", parsed["api_key"])
	}
	if nested, _ := parsed["nested"].(map[string]any); nested["password"] != "[REDACTED]" {
		t.Errorf("json_payload nested.password = %v, want [REDACTED]", nested)
	}
	if jpp, _ := parsed["password_policy"].(map[string]any); jpp["min_length"] != float64(12) {
		t.Errorf("json_payload password_policy = %v, want min_length=12", jpp)
	}
}

func TestExitRedactionValuePatternsRegardlessOfKeyName(t *testing.T) {
	initInspectors()

	const (
		sampleJWT  = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJTRU5USU5FTF9KV1QifQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
		samplePEM  = "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEASENTINELPEMBODY\n-----END RSA PRIVATE KEY-----"
		sampleSK   = "sk-SENTINEL_OPENAI_123456"
		sampleGHP  = "ghp_SENTINEL_GITHUB_123456"
		sampleGPAT = "github_pat_SENTINEL_PAT_123456"
		sampleAKIA = "AKIAIOSFODNN7EXAMPLE"
		sampleAIza = "AIzaSySENTINELGOOGLEKEY12345"
		sampleXox  = "xoxb-1234567890-SENTINELSLACK"
		sampleGL   = "glpat-SENTINELGITLAB123"
		sampleHVS  = "hvs.SENTINELVAULTTOKEN123"
	)

	registerTempTool(t, "m3_value_patterns_probe", func(args map[string]any) (any, error) {
		return map[string]any{
			"note_jwt":    "received " + sampleJWT + " from client",
			"note_pem":    samplePEM,
			"note_sk":     "using " + sampleSK,
			"note_ghp":    sampleGHP,
			"note_gpat":   sampleGPAT,
			"note_akia":   sampleAKIA,
			"note_aiza":   sampleAIza,
			"note_xox":    sampleXox,
			"note_gl":     sampleGL,
			"note_hvs":    sampleHVS,
			"note_url":    "postgres://dbadmin:SENTINEL_URL_PASS@db.internal:5432/orders",
			"note_redis":  "redis://:SENTINEL_REDIS_PASS@127.0.0.1:6379/0",
			"note_cs1":    "Server=db;Database=app;Password=SENTINEL_CS_PASS;",
			"note_cs2":    "host=db user=app pwd=SENTINEL_CS_PWD dbname=app",
			"note_cs3":    "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=SENTINEL_ACCT_KEY==;",
			"note_cs4":    "Endpoint=sb://bus/;SharedAccessKeyName=Root;SharedAccessKey=SENTINEL_SAS_KEY==",
			"note_qs":     "https://api.local/v1?api_key=SENTINEL_QS_KEY&token=SENTINEL_QS_TOK&page=1",
			"note_bearer": "header was Bearer SENTINEL_BEARER_VALUE",
			"note_basic":  "header was Basic dXNlcjpTRU5USU5FTF9CQVNJQw==",
			"note_hdrs":   "Authorization: SENTINEL_HDR_AUTH\nCookie: sid=SENTINEL_HDR_COOKIE\nSet-Cookie: sid=SENTINEL_HDR_SETCOOKIE; HttpOnly\nX-API-Key: SENTINEL_HDR_XAPI",
			"safe_prose":  "Basic authentication on http://localhost:8080/users/alice@example.com?page=2",
		}, nil
	})

	res := ExecuteTool("m3_value_patterns_probe", nil).(map[string]any)
	encoded, _ := json.Marshal(res)
	raw := string(encoded)

	for _, sentinel := range []string{
		sampleJWT, "SENTINELPEMBODY", "BEGIN RSA PRIVATE KEY",
		sampleSK, sampleGHP, sampleGPAT, sampleAKIA, sampleAIza, sampleXox, sampleGL, sampleHVS,
		"SENTINEL_URL_PASS", "SENTINEL_REDIS_PASS",
		"SENTINEL_CS_PASS", "SENTINEL_CS_PWD", "SENTINEL_ACCT_KEY", "SENTINEL_SAS_KEY",
		"SENTINEL_QS_KEY", "SENTINEL_QS_TOK",
		"SENTINEL_BEARER_VALUE", "dXNlcjpTRU5USU5FTF9CQVNJQw==",
		"SENTINEL_HDR_AUTH", "SENTINEL_HDR_COOKIE", "SENTINEL_HDR_SETCOOKIE", "SENTINEL_HDR_XAPI",
	} {
		if strings.Contains(raw, sentinel) {
			t.Errorf("value-pattern sentinel %q leaked in output: %s", sentinel, raw)
		}
	}

	if res["safe_prose"] != "Basic authentication on http://localhost:8080/users/alice@example.com?page=2" {
		t.Errorf("safe_prose was unexpectedly altered: %q", res["safe_prose"])
	}
	if !strings.Contains(res["note_url"].(string), "db.internal:5432/orders") {
		t.Errorf("note_url lost non-secret host/path: %q", res["note_url"])
	}
	if !strings.Contains(res["note_qs"].(string), "page=1") {
		t.Errorf("note_qs lost non-secret query param: %q", res["note_qs"])
	}
}

func TestEngineNeverSendsSentinelFromToolResultOrErrorToLLM(t *testing.T) {
	initInspectors()

	registerTempTool(t, "m3_sentinel_result_tool", func(args map[string]any) (any, error) {
		return map[string]any{
			"secret":       "SENTINEL_ENG_RESULT_SECRET",
			"json_blob":    `{"token":"SENTINEL_ENG_JSON_TOKEN"}`,
			"untagged_key": "sk-SENTINEL_ENG_SK_VALUE",
		}, nil
	})
	registerTempTool(t, "m3_sentinel_error_tool", func(args map[string]any) (any, error) {
		return nil, errors.New("connect postgres://admin:SENTINEL_ENG_ERR_PASS@db:5432 failed: Bearer SENTINEL_ENG_ERR_BEARER")
	})
	registerTempTool(t, "m3_sentinel_panic_tool", func(args map[string]any) (any, error) {
		panic("unexpected sk-SENTINEL_ENG_PANIC_KEY")
	})

	var mu sync.Mutex
	var requests [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, body)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"c1","type":"function","function":{"name":"m3_sentinel_result_tool","arguments":"{}"}},`+
				`{"index":1,"id":"c2","type":"function","function":{"name":"m3_sentinel_error_tool","arguments":"{}"}},`+
				`{"index":2,"id":"c3","type":"function","function":{"name":"m3_sentinel_panic_tool","arguments":"{}"}}`+
				`]}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.LLM.BaseURL = srv.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 5
		c.LLM.TimeoutSeconds = 10
	})
	engine := NewDebugEngine(cfg)
	engine.Chat("run sentinel tools", "m3-sess", noopChatCallback{})

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected at least 2 LLM requests, got %d", len(requests))
	}
	round2 := string(requests[1])

	for _, sentinel := range []string{
		"SENTINEL_ENG_RESULT_SECRET",
		"SENTINEL_ENG_JSON_TOKEN",
		"sk-SENTINEL_ENG_SK_VALUE",
		"SENTINEL_ENG_ERR_PASS",
		"SENTINEL_ENG_ERR_BEARER",
		"sk-SENTINEL_ENG_PANIC_KEY",
	} {
		if strings.Contains(round2, sentinel) {
			t.Errorf("sentinel %q was sent to LLM in round 2 request: %s", sentinel, round2)
		}
	}
	if !strings.Contains(round2, "[REDACTED]") {
		t.Errorf("expected [REDACTED] marker in round 2 tool messages: %s", round2)
	}
}

func TestSourceTighteningConfigAndEnvUniformRedactedMask(t *testing.T) {
	initInspectors()

	type nestedDB struct {
		Host     string `json:"host"`
		Password string `json:"password"`
		DSN      string `json:"dsn"`
	}
	type appCfg struct {
		AppName  string         `json:"app_name"`
		APIKey   string         `json:"api_key"`
		RedisURL string         `json:"redis_url"`
		DB       nestedDB       `json:"db"`
		Extra    map[string]any `json:"extra"`
	}

	const cfgName = "m3_test_cfg"
	RegisterConfig(cfgName, appCfg{
		AppName:  "orders",
		APIKey:   "SENTINEL_CFG_APIKEY",
		RedisURL: "redis://:SENTINEL_CFG_REDIS@127.0.0.1:6379/0",
		DB: nestedDB{
			Host:     "db.local",
			Password: "SENTINEL_CFG_DBPASS",
			DSN:      "postgres://u:SENTINEL_CFG_DSN@db.local:5432/app",
		},
		Extra: map[string]any{"token": "SENTINEL_CFG_EXTRA_TOK"},
	})
	t.Cleanup(func() {
		configRegistryMu.Lock()
		delete(registeredConfigs, cfgName)
		configRegistryMu.Unlock()
	})

	t.Setenv("M3_TEST_SECRET", "SENTINEL_ENV_SECRET")
	t.Setenv("M3_TEST_REDIS_URL", "redis://user:SENTINEL_ENV_REDIS@127.0.0.1:6379/0")
	t.Setenv("M3_TEST_CFG_API_KEY", "SENTINEL_OVERRIDE_KEY")

	snap := ExecuteTool("get_config_snapshot", nil).(map[string]any)
	snapJSON, _ := json.Marshal(snap)
	snapStr := string(snapJSON)
	for _, s := range []string{"SENTINEL_CFG_APIKEY", "SENTINEL_CFG_REDIS", "SENTINEL_CFG_DBPASS", "SENTINEL_CFG_DSN", "SENTINEL_CFG_EXTRA_TOK"} {
		if strings.Contains(snapStr, s) {
			t.Errorf("get_config_snapshot leaked %q: %s", s, snapStr)
		}
	}
	if strings.Contains(snapStr, `"***"`) {
		t.Errorf("get_config_snapshot still uses legacy *** mask: %s", snapStr)
	}
	if !strings.Contains(snapStr, "[REDACTED]") {
		t.Errorf("get_config_snapshot missing [REDACTED]: %s", snapStr)
	}

	env1 := ExecuteTool("get_env_vars", map[string]any{"prefix": "M3_TEST_"}).(map[string]any)
	env1Vars := env1["env_vars"].(map[string]string)
	if env1Vars["M3_TEST_SECRET"] != "[REDACTED]" {
		t.Errorf("get_env_vars M3_TEST_SECRET = %q, want [REDACTED]", env1Vars["M3_TEST_SECRET"])
	}
	if strings.Contains(env1Vars["M3_TEST_REDIS_URL"], "SENTINEL_ENV_REDIS") {
		t.Errorf("get_env_vars leaked Redis URL password: %q", env1Vars["M3_TEST_REDIS_URL"])
	}

	env2 := ExecuteTool("get_environment_variables", map[string]any{"prefix": "M3_TEST_"}).(map[string]any)
	env2Vars := env2["variables"].(map[string]string)
	if env2Vars["M3_TEST_SECRET"] != "[REDACTED]" {
		t.Errorf("get_environment_variables M3_TEST_SECRET = %q, want [REDACTED] (not ***masked***)", env2Vars["M3_TEST_SECRET"])
	}
	if strings.Contains(env2Vars["M3_TEST_REDIS_URL"], "SENTINEL_ENV_REDIS") {
		t.Errorf("get_environment_variables leaked Redis URL password: %q", env2Vars["M3_TEST_REDIS_URL"])
	}

	diff := ExecuteTool("get_config_diff", nil).(map[string]any)
	diffJSON, _ := json.Marshal(diff)
	if strings.Contains(string(diffJSON), `"***"`) || strings.Contains(string(diffJSON), "SENTINEL_CFG_APIKEY") {
		t.Errorf("get_config_diff leaked or used legacy *** mask: %s", diffJSON)
	}
}

type m3MethodSessionItem struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Token     string `json:"token"`
}

type m3MethodSessionStore struct {
	items []m3MethodSessionItem
}

func (s *m3MethodSessionStore) ListSessions() []m3MethodSessionItem {
	return s.items
}

func TestSourceTighteningSecurityAuthSessionsAndPasswordPolicy(t *testing.T) {
	initInspectors()

	type authStruct struct {
		Type             string `json:"type"`
		JWTSecret        string `json:"jwt_secret"`
		AdminPassword    string `json:"admin_password"`
		MinPasswordLen   int    `json:"min_password_length"`
		RequireUppercase bool   `json:"require_uppercase"`
		ExpiryDays       int    `json:"expiry_days"`
	}

	RegisterAuthConfig("m3_map_auth", map[string]any{
		"provider":      "oauth2",
		"client_secret": "SENTINEL_MAP_AUTH_SECRET",
		"api_key":       "SENTINEL_MAP_AUTH_APIKEY",
		"password_policy": map[string]any{
			"min_length": 10,
		},
	})
	RegisterAuthConfig("m3_struct_auth", authStruct{
		Type:             "jwt",
		JWTSecret:        "xySENTINEL_STRUCT_JWT_SECRETzw",
		AdminPassword:    "SENTINEL_ADMIN_PASS",
		MinPasswordLen:   14,
		RequireUppercase: true,
		ExpiryDays:       60,
	})

	const rawSessMap = "raw-session-token-map-987654321"
	const rawSessMethod = "raw-session-token-method-123456789"
	RegisterSessionStore("m3_map_store", map[string]map[string]any{
		rawSessMap: {"user_id": "u-map", "ip": "127.0.0.1"},
	})
	RegisterSessionStore("m3_method_store", &m3MethodSessionStore{
		items: []m3MethodSessionItem{
			{SessionID: rawSessMethod, UserID: "u-method", Token: "SENTINEL_SESS_TOK"},
		},
	})
	t.Cleanup(func() {
		securityMu.Lock()
		delete(registeredAuthConfigs, "m3_map_auth")
		delete(registeredAuthConfigs, "m3_struct_auth")
		delete(registeredSessionStores, "m3_map_store")
		delete(registeredSessionStores, "m3_method_store")
		securityMu.Unlock()
	})

	// 1. get_auth_config: map + struct secrets redacted to [REDACTED], no prefix/suffix exposure.
	authRes := ExecuteTool("get_auth_config", nil).(map[string]any)
	authJSON, _ := json.Marshal(authRes)
	authStr := string(authJSON)
	for _, forbidden := range []string{
		"SENTINEL_MAP_AUTH_SECRET", "SENTINEL_MAP_AUTH_APIKEY",
		"SENTINEL_STRUCT_JWT_SECRET", "xy****zw", "****", "[redacted]", "SENTINEL_ADMIN_PASS",
	} {
		if strings.Contains(authStr, forbidden) {
			t.Errorf("get_auth_config leaked/used legacy mask %q: %s", forbidden, authStr)
		}
	}
	if !strings.Contains(authStr, "[REDACTED]") {
		t.Errorf("get_auth_config missing [REDACTED]: %s", authStr)
	}

	// 2. get_active_sessions: raw session IDs replaced with SHA-256 first 8 hex chars.
	sumMap := sha256.Sum256([]byte(rawSessMap))
	wantHashMap := hex.EncodeToString(sumMap[:])[:8]
	sumMethod := sha256.Sum256([]byte(rawSessMethod))
	wantHashMethod := hex.EncodeToString(sumMethod[:])[:8]

	sessRes := ExecuteTool("get_active_sessions", nil).(map[string]any)
	sessJSON, _ := json.Marshal(sessRes)
	sessStr := string(sessJSON)
	for _, forbidden := range []string{rawSessMap, rawSessMethod, "SENTINEL_SESS_TOK"} {
		if strings.Contains(sessStr, forbidden) {
			t.Errorf("get_active_sessions leaked %q: %s", forbidden, sessStr)
		}
	}
	if !strings.Contains(sessStr, wantHashMap) {
		t.Errorf("get_active_sessions missing 8-char SHA-256 hash %q for map store: %s", wantHashMap, sessStr)
	}
	if !strings.Contains(sessStr, wantHashMethod) {
		t.Errorf("get_active_sessions missing 8-char SHA-256 hash %q for method store: %s", wantHashMethod, sessStr)
	}

	// 3. get_password_policy: keeps policy metadata, never leaks AdminPassword.
	polRes := ExecuteTool("get_password_policy", nil).(map[string]any)
	polJSON, _ := json.Marshal(polRes)
	polStr := string(polJSON)
	if strings.Contains(polStr, "SENTINEL_ADMIN_PASS") {
		t.Errorf("get_password_policy leaked AdminPassword: %s", polStr)
	}
	if !strings.Contains(polStr, `"min_password_length":14`) || !strings.Contains(polStr, `"min_length":10`) {
		t.Errorf("get_password_policy lost readable policy metadata: %s", polStr)
	}
}

func TestSourceTighteningProxyContextCacheEndpointAndHealth(t *testing.T) {
	initInspectors()

	// 1. get_http_client_config proxy URL credentials
	t.Setenv("HTTP_PROXY", "http://proxyuser:SENTINEL_PROXY_PASS@proxy.local:8080")
	t.Setenv("HTTPS_PROXY", "https://proxyuser:SENTINEL_HTTPS_PROXY_PASS@proxy.local:8443")
	hcRes := ExecuteTool("get_http_client_config", nil).(map[string]any)
	hcJSON, _ := json.Marshal(hcRes)
	hcStr := string(hcJSON)
	if strings.Contains(hcStr, "SENTINEL_PROXY_PASS") || strings.Contains(hcStr, "SENTINEL_HTTPS_PROXY_PASS") {
		t.Errorf("get_http_client_config leaked proxy password: %s", hcStr)
	}
	if !strings.Contains(hcStr, "proxy.local:8080") || !strings.Contains(hcStr, "[REDACTED]") {
		t.Errorf("get_http_client_config did not preserve host or redact creds: %s", hcStr)
	}

	// 2. get_context_tree sensitive key/value
	type ctxKey string
	ctx := context.WithValue(context.Background(), ctxKey("api_key"), "SENTINEL_CTX_PLAIN")
	ctx = context.WithValue(ctx, ctxKey("request_id"), "req-42")
	RegisterContext("m3_ctx", ctx)
	t.Cleanup(func() {
		contextMu.Lock()
		delete(contextRegistry, "m3_ctx")
		contextMu.Unlock()
	})
	ctxRes := ExecuteTool("get_context_tree", map[string]any{"name": "m3_ctx"}).(map[string]any)
	ctxJSON, _ := json.Marshal(ctxRes)
	if strings.Contains(string(ctxJSON), "SENTINEL_CTX_PLAIN") {
		t.Errorf("get_context_tree leaked api_key context value: %s", ctxJSON)
	}
	if !strings.Contains(string(ctxJSON), "req-42") {
		t.Errorf("get_context_tree lost non-sensitive request_id: %s", ctxJSON)
	}

	// 3. get_cache_keys sensitive cache keys
	var cache sync.Map
	cache.Store("session:SENTINEL_CACHE_SESS", "v1")
	cache.Store("token:SENTINEL_CACHE_TOK", "v2")
	cache.Store("order:12345", "v3")
	RegisterCache("m3_cache", &cache)
	t.Cleanup(func() {
		cacheRegistryMu.Lock()
		delete(cacheRegistry, "m3_cache")
		cacheRegistryMu.Unlock()
	})
	cacheRes := ExecuteTool("get_cache_keys", map[string]any{"cache_name": "m3_cache"}).(map[string]any)
	cacheJSON, _ := json.Marshal(cacheRes)
	if strings.Contains(string(cacheJSON), "SENTINEL_CACHE_SESS") || strings.Contains(string(cacheJSON), "SENTINEL_CACHE_TOK") {
		t.Errorf("get_cache_keys leaked secret in cache key: %s", cacheJSON)
	}
	if !strings.Contains(string(cacheJSON), "order:12345") {
		t.Errorf("get_cache_keys lost non-sensitive key order:12345: %s", cacheJSON)
	}

	// 4. test_endpoint Set-Cookie header + JSON body secret
	setupEndpointTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "sid=SENTINEL_ENDPOINT_COOKIE; HttpOnly")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"access_token":"SENTINEL_ENDPOINT_BODY_TOK"}`))
	}))
	epRes := ExecuteTool("test_endpoint", map[string]any{"method": "GET", "path": "/ok?api_key=SENTINEL_EP_QUERY"}).(map[string]any)
	epJSON, _ := json.Marshal(epRes)
	for _, s := range []string{"SENTINEL_ENDPOINT_COOKIE", "SENTINEL_ENDPOINT_BODY_TOK", "SENTINEL_EP_QUERY"} {
		if strings.Contains(string(epJSON), s) {
			t.Errorf("test_endpoint leaked %q: %s", s, epJSON)
		}
	}

	// 5. get_health_status error details with DSN password
	RegisterHealthCheck("m3_db", func() (string, map[string]any) {
		return "DOWN", map[string]any{"error": "dial postgres://u:SENTINEL_HEALTH_PASS@db:5432/app refused"}
	})
	t.Cleanup(func() {
		healthMu.Lock()
		delete(healthChecks, "m3_db")
		healthMu.Unlock()
	})
	hRes := ExecuteTool("get_health_status", nil).(map[string]any)
	hJSON, _ := json.Marshal(hRes)
	if strings.Contains(string(hJSON), "SENTINEL_HEALTH_PASS") {
		t.Errorf("get_health_status leaked DSN password in details: %s", hJSON)
	}

	// 6. get_recent_requests query-string secret
	RecordHTTPRequest("GET", "/api/orders?token=SENTINEL_HTTP_QS_TOK&page=3", 200, 12.5, "127.0.0.1")
	reqRes := ExecuteTool("get_recent_requests", map[string]any{"limit": float64(10)}).(map[string]any)
	reqJSON, _ := json.Marshal(reqRes)
	if strings.Contains(string(reqJSON), "SENTINEL_HTTP_QS_TOK") {
		t.Errorf("get_recent_requests leaked query-string token: %s", reqJSON)
	}

	// 7. get_recent_errors secret in error message/stack
	CaptureError(errors.New("redis dial redis://:SENTINEL_ERR_BUF_PASS@127.0.0.1:6379 failed"), "Bearer SENTINEL_ERR_STACK_TOK")
	errRes := ExecuteTool("get_recent_errors", map[string]any{"limit": float64(5)}).(map[string]any)
	errJSON, _ := json.Marshal(errRes)
	if strings.Contains(string(errJSON), "SENTINEL_ERR_BUF_PASS") || strings.Contains(string(errJSON), "SENTINEL_ERR_STACK_TOK") {
		t.Errorf("get_recent_errors leaked secret: %s", errJSON)
	}

	// 8. get_log_buffer secret in log message and structured fields
	LogCapture(LogEntry{
		Level:   "error",
		Message: "upstream failed with sk-SENTINEL_LOG_MSG_KEY",
		Source:  "m3_test",
		Fields: map[string]any{
			"password":    "SENTINEL_LOG_FIELD_PASS",
			"token_count": 3,
		},
	})
	logRes := ExecuteTool("get_log_buffer", map[string]any{"source": "m3_test"}).(map[string]any)
	logJSON, _ := json.Marshal(logRes)
	if strings.Contains(string(logJSON), "SENTINEL_LOG_MSG_KEY") || strings.Contains(string(logJSON), "SENTINEL_LOG_FIELD_PASS") {
		t.Errorf("get_log_buffer leaked secret: %s", logJSON)
	}
	if !strings.Contains(string(logJSON), `"token_count":3`) {
		t.Errorf("get_log_buffer lost metadata field token_count: %s", logJSON)
	}
}

func TestNoDisableRedactionSwitchExists(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })
	SetAllowMutating(true)

	forbiddenParams := []string{
		"show_sensitive", "showsensitive",
		"include_details", "includedetails",
		"unmasked", "raw_secrets",
		"disable_redact", "disable_mask", "no_redact", "no_mask",
	}

	for _, schema := range AllSchemas() {
		fn := schema["function"].(map[string]any)
		toolName := fn["name"].(string)
		params := fn["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		for pname := range props {
			lower := strings.ToLower(pname)
			for _, bad := range forbiddenParams {
				if strings.Contains(lower, bad) {
					t.Errorf("tool %q exposes forbidden redaction-bypass parameter %q", toolName, pname)
				}
			}
		}
	}

	cfgType := reflect.TypeOf(AgentConfig{})
	for i := 0; i < cfgType.NumField(); i++ {
		name := strings.ToLower(cfgType.Field(i).Name)
		for _, bad := range forbiddenParams {
			if strings.Contains(name, bad) {
				t.Errorf("AgentConfig exposes forbidden redaction-bypass field %q", cfgType.Field(i).Name)
			}
		}
	}
}

func TestRedactPreservesGoTypesAndIdentityWhenUnchanged(t *testing.T) {
	initInspectors()

	type innerInfo struct {
		Host   string
		Port   int
		Ratio  float64
		Counts map[string]int
	}
	type outerInfo struct {
		Name      string
		CreatedAt time.Time
		Tags      []string
		Fixed     [2]string
		Inner     innerInfo
	}

	now := time.Date(2026, 12, 13, 1, 2, 3, 0, time.UTC)
	byState := map[string]int{"ESTABLISHED": 5, "LISTEN": 2}
	tags := []string{"alpha", "beta"}
	fixed := [2]string{"x", "y"}
	ratio := 3.14159
	nested := outerInfo{
		Name:      "orders",
		CreatedAt: now,
		Tags:      tags,
		Fixed:     fixed,
		Inner: innerInfo{
			Host:   "127.0.0.1",
			Port:   8080,
			Ratio:  ratio,
			Counts: byState,
		},
	}
	nestedPtr := &nested

	// 1. Direct redactValue checks: DeepEqual + identical dynamic type + same reference where applicable.
	cases := []struct {
		name string
		val  any
	}{
		{"map[string]int", byState},
		{"[]string", tags},
		{"[2]string", fixed},
		{"nested struct", nested},
		{"*nested struct", nestedPtr},
		{"time.Time", now},
		{"float64", ratio},
	}
	for _, tc := range cases {
		out := redactValue(tc.val)
		if reflect.TypeOf(out) != reflect.TypeOf(tc.val) {
			t.Errorf("%s: type changed from %T to %T", tc.name, tc.val, out)
			continue
		}
		if !reflect.DeepEqual(out, tc.val) {
			t.Errorf("%s: value changed from %#v to %#v", tc.name, tc.val, out)
		}
	}

	// Verify exact identity (no unnecessary copy/re-allocation) on reference types.
	if outMap, ok := redactValue(byState).(map[string]int); !ok || reflect.ValueOf(outMap).Pointer() != reflect.ValueOf(byState).Pointer() {
		t.Errorf("clean map[string]int did not preserve original map identity")
	}
	if outSlice, ok := redactValue(tags).([]string); !ok || reflect.ValueOf(outSlice).Pointer() != reflect.ValueOf(tags).Pointer() {
		t.Errorf("clean []string did not preserve original slice identity")
	}
	if outPtr, ok := redactValue(nestedPtr).(*outerInfo); !ok || outPtr != nestedPtr {
		t.Errorf("clean *outerInfo did not preserve original pointer identity")
	}

	// 2. Through ExecuteTool registry exit path: nested typed values keep exact Go types.
	registerTempTool(t, "m3_clean_types_probe", func(args map[string]any) (any, error) {
		return map[string]any{
			"by_state": byState,
			"tags":     tags,
			"nested":   nested,
			"ptr":      nestedPtr,
			"ts":       now,
			"ratio":    ratio,
		}, nil
	})
	res, ok := ExecuteTool("m3_clean_types_probe", nil).(map[string]any)
	if !ok {
		t.Fatalf("ExecuteTool returned %T, want map[string]any", res)
	}
	if _, ok := res["by_state"].(map[string]int); !ok {
		t.Errorf("res[by_state] has type %T, want map[string]int", res["by_state"])
	}
	if _, ok := res["tags"].([]string); !ok {
		t.Errorf("res[tags] has type %T, want []string", res["tags"])
	}
	if _, ok := res["nested"].(outerInfo); !ok {
		t.Errorf("res[nested] has type %T, want outerInfo", res["nested"])
	}
	if gotPtr, ok := res["ptr"].(*outerInfo); !ok || gotPtr != nestedPtr {
		t.Errorf("res[ptr] = %T (%p), want *outerInfo (%p)", res["ptr"], gotPtr, nestedPtr)
	}
	if _, ok := res["ts"].(time.Time); !ok {
		t.Errorf("res[ts] has type %T, want time.Time", res["ts"])
	}
	if _, ok := res["ratio"].(float64); !ok {
		t.Errorf("res[ratio] has type %T, want float64", res["ratio"])
	}
}

func TestRedactConvertsTypedMapOnlyWhenSecretPresent(t *testing.T) {
	initInspectors()

	// Sensitive key inside map[string]int must widen to map[string]any with "[REDACTED]" value.
	dirty := map[string]int{"token": 12345, "active": 3}
	out := redactValue(dirty)
	outMap, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("dirty map[string]int returned %T, want map[string]any", out)
	}
	if outMap["token"] != "[REDACTED]" {
		t.Errorf("outMap[token] = %#v, want [REDACTED]", outMap["token"])
	}
	if outMap["active"] != 3 {
		t.Errorf("outMap[active] = %#v, want 3", outMap["active"])
	}
	// Original input map must not be mutated.
	if dirty["token"] != 12345 {
		t.Errorf("original dirty map was mutated: %v", dirty)
	}

	// Metadata-exempt key inside map[string]int must stay map[string]int.
	meta := map[string]int{"token_count": 7, "active": 3}
	metaOut := redactValue(meta)
	if _, ok := metaOut.(map[string]int); !ok {
		t.Errorf("metadata-only map[string]int returned %T, want map[string]int", metaOut)
	}
}

func TestRedactJSONPayloadPreservesFormattingWhenUnchanged(t *testing.T) {
	pretty := "{\n  \"z_key\": 1.00,\n  \"a_key\": \"hello\",\n  \"counts\": { \"ESTABLISHED\": 3, \"LISTEN\": 1 }\n}"

	if got := redactJSONPayload(pretty); got != pretty {
		t.Errorf("redactJSONPayload altered clean JSON:\ngot:  %q\nwant: %q", got, pretty)
	}
	if got := redactString(pretty); got != pretty {
		t.Errorf("redactString altered clean JSON:\ngot:  %q\nwant: %q", got, pretty)
	}

	dirty := "{\n  \"z_key\": 1.00,\n  \"api_key\": \"SENTINEL_PRETTY_KEY\"\n}"
	redacted := redactJSONPayload(dirty)
	if strings.Contains(redacted, "SENTINEL_PRETTY_KEY") || !strings.Contains(redacted, "[REDACTED]") {
		t.Errorf("redactJSONPayload did not redact dirty JSON: %q", redacted)
	}
}

func TestTCPStatesToolPreservesByStateMapTypeWithSyntheticProc(t *testing.T) {
	initInspectors()

	dir := t.TempDir()
	procFile := filepath.Join(dir, "tcp")
	procContent := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1001 1 0 100 0 0 10 0\n" +
		"   1: 0100007F:1F90 0200000A:C350 01 00000000:00000000 00:00000000 00000000     0        0 1002 1 0 100 0 0 10 0\n"
	if err := os.WriteFile(procFile, []byte(procContent), 0o644); err != nil {
		t.Fatal(err)
	}
	netstatFile := filepath.Join(dir, "netstat.txt")
	netstatContent := "Active Internet connections (including servers)\n" +
		"Proto Recv-Q Send-Q  Local Address          Foreign Address        (state)\n" +
		"tcp4       0      0  127.0.0.1.8080         *.*                    LISTEN\n" +
		"tcp4       0      0  127.0.0.1.8080         10.0.0.2.50000         ESTABLISHED\n"
	if err := os.WriteFile(netstatFile, []byte(netstatContent), 0o644); err != nil {
		t.Fatal(err)
	}

	oldPaths := procNetTCPPaths
	oldCmd := netstatCommand
	procNetTCPPaths = []string{procFile}
	netstatCommand = []string{"/bin/cat", netstatFile}
	t.Cleanup(func() {
		procNetTCPPaths = oldPaths
		netstatCommand = oldCmd
	})

	res, ok := ExecuteTool("get_tcp_connection_states", map[string]any{"limit": 3.0}).(map[string]any)
	if !ok {
		t.Fatalf("get_tcp_connection_states returned %T, want map[string]any", res)
	}
	if res["available"] != true {
		t.Fatalf("expected available=true with synthetic TCP input, got %v", res)
	}
	byState, ok := res["by_state"].(map[string]int)
	if !ok {
		t.Fatalf("by_state has type %T, want map[string]int: %v", res["by_state"], res)
	}
	if byState["LISTEN"] != 1 || byState["ESTABLISHED"] != 1 {
		t.Errorf("by_state = %v, want LISTEN=1 ESTABLISHED=1", byState)
	}
}
