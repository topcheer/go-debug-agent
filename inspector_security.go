package debugagent

import (
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// ─── Security registry ──────────────────────────────────────────────────────

var (
	registeredAuthConfigs   = map[string]any{}
	registeredSessionStores = map[string]any{}
	securityMu              sync.RWMutex
)

// ─── CORS (M8 contract get_cors_config) ──────────────────────────────────────

var (
	registeredCorsConfigs = map[string]any{}
	corsRegistryMu        sync.RWMutex
)

// RegisterCorsConfig registers a host CORS policy for get_cors_config: the
// options struct of a CORS middleware (rs/cors, gin-contrib/cors, go-chi/cors,
// echo's middleware.CORSConfig) or a map with snake_case keys (origins,
// allow_all_origins, methods, headers, expose_headers, allow_credentials,
// max_age). The entry named "default" is the policy the common keys describe;
// without one, the first name in alphabetical order.
func RegisterCorsConfig(name string, cfg any) {
	corsRegistryMu.Lock()
	defer corsRegistryMu.Unlock()
	registeredCorsConfigs[name] = cfg
}

// agentCORS is the agent's own CORS policy as Middleware applied it.
type agentCORS struct {
	CORSOrigin string // "" = the default "*"
	APIKeySet  bool
}

var (
	agentCORSPolicy agentCORS
	agentCORSMu     sync.RWMutex
)

// recordAgentCORS is called by Middleware with the configuration it mounted.
func recordAgentCORS(cfg *AgentConfig) {
	agentCORSMu.Lock()
	defer agentCORSMu.Unlock()
	agentCORSPolicy = agentCORS{CORSOrigin: cfg.CORSOrigin, APIKeySet: cfg.APIKey != ""}
}

func currentAgentCORS() agentCORS {
	agentCORSMu.RLock()
	defer agentCORSMu.RUnlock()
	return agentCORSPolicy
}

// corsPolicyView is one policy in the shape of the contract's common keys.
type corsPolicyView struct {
	Name             string   `json:"name"`
	Source           string   `json:"source"`
	Origins          []string `json:"origins"`
	AllowAllOrigins  bool     `json:"allow_all_origins"`
	Methods          []string `json:"methods"`
	Headers          []string `json:"headers"`
	ExposeHeaders    []string `json:"expose_headers"`
	AllowCredentials bool     `json:"allow_credentials"`
	MaxAge           *int     `json:"max_age"`
}

// corsSourceName derives the contract's source label from the type of the
// registered value: the library path without the host ("rs/cors",
// "gin-contrib/cors", "go-chi/cors", "labstack/echo"); "map" for a map.
func corsSourceName(v any) string {
	if v == nil {
		return "unknown"
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() == reflect.Map {
		return "map"
	}
	pkg := t.PkgPath()
	if pkg == "" {
		return t.Name()
	}
	pkg = strings.TrimPrefix(pkg, "github.com/")
	parts := strings.Split(pkg, "/")
	if len(parts) >= 2 {
		return parts[0] + "/" + parts[1]
	}
	return pkg
}

// corsField reads a field of a struct by any of the given names. The value
// is unwrapped from interface{} so callers see the concrete kind.
func corsField(rv reflect.Value, names ...string) (reflect.Value, bool) {
	if rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return reflect.Value{}, false
		}
		rv = rv.Elem()
	}
	if rv.Kind() == reflect.Interface && !rv.IsNil() {
		rv = rv.Elem()
	}
	if rv.Kind() == reflect.Map {
		for _, n := range names {
			key := reflect.ValueOf(n)
			if !key.Type().AssignableTo(rv.Type().Key()) && rv.Type().Key().Kind() == reflect.Interface {
				key = reflect.ValueOf(n).Convert(rv.Type().Key())
			}
			if v := rv.MapIndex(key); v.IsValid() {
				if v.Kind() == reflect.Interface && !v.IsNil() {
					v = v.Elem()
				}
				return v, true
			}
		}
		return reflect.Value{}, false
	}
	if rv.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	for _, n := range names {
		if f := rv.FieldByName(n); f.IsValid() {
			return f, true
		}
	}
	return reflect.Value{}, false
}

// corsStrings reads a []string as written (no case change); nil when the
// value is missing or not a string slice.
func corsStrings(v reflect.Value) []string {
	if !v.IsValid() {
		return nil
	}
	if v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil
	}
	out := make([]string, 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		e := v.Index(i)
		if e.Kind() == reflect.Interface && !e.IsNil() {
			e = e.Elem()
		}
		if e.Kind() != reflect.String {
			return nil
		}
		out = append(out, e.String())
	}
	return out
}

// corsUpperStrings reads a []string and upper-cases every entry (methods and
// headers are reported in upper case).
func corsUpperStrings(v reflect.Value) []string {
	lower := corsStrings(v)
	out := make([]string, len(lower))
	for i, s := range lower {
		out[i] = strings.ToUpper(s)
	}
	return out
}

func corsBool(v reflect.Value) bool {
	return v.IsValid() && v.Kind() == reflect.Bool && v.Bool()
}

// corsMaxAge reports seconds; a time.Duration is converted.
func corsMaxAge(v reflect.Value) *int {
	if !v.IsValid() {
		return nil
	}
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := int(v.Int())
		if v.Type() == reflect.TypeOf(time.Duration(0)) {
			n = int(time.Duration(v.Int()).Seconds())
		}
		return &n
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n := int(v.Uint())
		return &n
	case reflect.Float32, reflect.Float64:
		n := int(v.Float())
		return &n
	}
	return nil
}

// corsView builds the common-key view of one registered policy.
func corsView(name string, cfg any) corsPolicyView {
	view := corsPolicyView{Name: name, Source: corsSourceName(cfg)}
	rv := reflect.ValueOf(cfg)
	if v, ok := corsField(rv, "AllowedOrigins", "AllowOrigins", "origins"); ok {
		view.Origins = corsStrings(v)
	}
	if v, ok := corsField(rv, "AllowAllOrigins", "allow_all_origins"); ok {
		view.AllowAllOrigins = corsBool(v)
	}
	if v, ok := corsField(rv, "AllowedMethods", "AllowMethods", "methods"); ok {
		view.Methods = corsUpperStrings(v)
	}
	if v, ok := corsField(rv, "AllowedHeaders", "AllowHeaders", "headers"); ok {
		view.Headers = corsUpperStrings(v)
	}
	if v, ok := corsField(rv, "ExposedHeaders", "ExposeHeaders", "expose_headers"); ok {
		view.ExposeHeaders = corsUpperStrings(v)
	}
	if v, ok := corsField(rv, "AllowCredentials", "allow_credentials"); ok {
		view.AllowCredentials = corsBool(v)
	}
	if v, ok := corsField(rv, "MaxAge", "max_age"); ok {
		view.MaxAge = corsMaxAge(v)
	}
	return view
}

func registerCorsInspector() {
	RegisterTool("get_cors_config", "CORS policy in effect: allowed origins, methods, headers, credentials, max age and where it was read from (RegisterCorsConfig; else the agent's own).", nil, func(args map[string]any) (any, error) {
		corsRegistryMu.RLock()
		registered := make(map[string]any, len(registeredCorsConfigs))
		for n, c := range registeredCorsConfigs {
			registered[n] = c
		}
		corsRegistryMu.RUnlock()

		agent := currentAgentCORS()
		origin := agent.CORSOrigin
		if origin == "" {
			origin = "*"
		}
		sameOriginOnly := agent.APIKeySet && agent.CORSOrigin == ""
		agentView := map[string]any{
			"cors_origin":                   origin,
			"same_origin_only_when_api_key": sameOriginOnly,
			"headers_emitted":               !sameOriginOnly,
		}

		result := map[string]any{
			"detected":          false,
			"source":            nil,
			"origins":           nil,
			"allow_all_origins": nil,
			"methods":           nil,
			"headers":           nil,
			"expose_headers":    nil,
			"allow_credentials": nil,
			"max_age":           nil,
			"message":           nil,
		}

		policies := make([]map[string]any, 0)
		registeredList := make([]map[string]any, 0)
		var chosen *corsPolicyView
		for _, name := range corsSortedNames(registered) {
			view := corsView(name, registered[name])
			policies = append(policies, map[string]any{
				"name": view.Name, "source": view.Source, "origins": view.Origins,
				"allow_all_origins": view.AllowAllOrigins, "methods": view.Methods, "headers": view.Headers,
				"expose_headers": view.ExposeHeaders, "allow_credentials": view.AllowCredentials, "max_age": view.MaxAge,
			})
			registeredList = append(registeredList, map[string]any{"name": view.Name, "type": fmtSprintf("%T", registered[name])})
			if chosen == nil || name == "default" {
				v := view
				chosen = &v
			}
		}

		if chosen != nil {
			result["detected"] = true
			result["source"] = chosen.Source
			if chosen.Origins != nil || chosen.AllowAllOrigins {
				origins := chosen.Origins
				if origins == nil {
					origins = []string{"*"}
				}
				result["origins"] = origins
			}
			result["allow_all_origins"] = chosen.AllowAllOrigins
			if chosen.Methods != nil {
				result["methods"] = chosen.Methods
			}
			if chosen.Headers != nil {
				result["headers"] = chosen.Headers
			}
			if chosen.ExposeHeaders != nil {
				result["expose_headers"] = chosen.ExposeHeaders
			}
			result["allow_credentials"] = chosen.AllowCredentials
			if chosen.MaxAge != nil {
				result["max_age"] = *chosen.MaxAge
			}
		} else {
			// Nothing registered from the host: the keys describe the agent's
			// own endpoints (setCORS in middleware.go).
			result["detected"] = true
			result["source"] = "debug-agent"
			result["origins"] = []string{origin}
			result["allow_all_origins"] = origin == "*"
			result["methods"] = []string{"GET", "POST", "OPTIONS"}
			result["headers"] = []string{"CONTENT-TYPE", "AUTHORIZATION", "X-API-KEY"}
			result["allow_credentials"] = false
			result["message"] = "No host CORS policy registered; the keys describe the debug agent's own endpoints. Call debugagent.RegisterCorsConfig(name, cfg) with your CORS middleware options."
		}
		if result["message"] == nil && len(registered) > 1 {
			result["message"] = fmtSprintf("%d policies registered; the keys describe %q. All of them are under go.policies.", len(registered), chosen.Name)
		}
		result["go"] = map[string]any{
			"agent_cors": agentView,
			"registered": registeredList,
			"policies":   policies,
		}
		return result, nil
	})
}

func corsSortedNames(m map[string]any) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// RegisterAuthConfig registers an auth middleware configuration for inspection.
// The config can be any struct or map describing JWT secrets, OAuth providers,
// session settings, etc.
func RegisterAuthConfig(name string, config any) {
	securityMu.Lock()
	defer securityMu.Unlock()
	registeredAuthConfigs[name] = config
}

// RegisterSessionStore registers a session store for active-session inspection.
// The store can be any type that supports listing active sessions via reflection.
func RegisterSessionStore(name string, store any) {
	securityMu.Lock()
	defer securityMu.Unlock()
	registeredSessionStores[name] = store
}

// ─── Inspector registration ─────────────────────────────────────────────────

func registerSecurityInspector() {
	RegisterTool("get_auth_config", "List all registered auth middleware configs (JWT secret presence, OAuth providers, session settings, API key headers)", nil, func(args map[string]any) (any, error) {
		securityMu.RLock()
		defer securityMu.RUnlock()

		if len(registeredAuthConfigs) == 0 {
			return map[string]any{
				"message": "No auth configs registered. Call debugagent.RegisterAuthConfig(name, config) to enable security inspection.",
				"count":   0,
			}, nil
		}

		configs := make([]map[string]any, 0, len(registeredAuthConfigs))
		for name, cfg := range registeredAuthConfigs {
			entry := map[string]any{"name": name}
			extractAuthFields(cfg, entry)
			configs = append(configs, entry)
		}

		return map[string]any{
			"count":   len(registeredAuthConfigs),
			"configs": configs,
		}, nil
	})

	RegisterTool("get_active_sessions", "Active user sessions from registered session stores (session IDs hashed): per store active_count and sessions (session_id, user, created_at, expires_at).", map[string]ToolParam{
		"store":      {Type: "string", Description: "Specific session store name (default: all registered stores)", Required: false},
		"store_name": {Type: "string", Description: "Only this store (same as store; default: all)", Required: false},
	}, func(args map[string]any) (any, error) {
		securityMu.RLock()
		defer securityMu.RUnlock()

		if len(registeredSessionStores) == 0 {
			return map[string]any{
				"message":        "No session stores registered. Call debugagent.RegisterSessionStore(name, store) to enable session inspection.",
				"count":          0,
				"stores":         []map[string]any{},
				"total_sessions": 0,
			}, nil
		}

		targetStore, _ := args["store_name"].(string)
		if targetStore == "" {
			targetStore, _ = args["store"].(string)
		}
		names := make([]string, 0, len(registeredSessionStores))
		for name := range registeredSessionStores {
			if targetStore != "" && targetStore != name {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)

		stores := make([]map[string]any, 0, len(names))
		totalSessions := 0
		anyCounted := false
		for _, name := range names {
			entry := map[string]any{"name": name}
			extractSessionInfo(registeredSessionStores[name], entry)
			switch s := entry["sessions"].(type) {
			case map[string]any:
				// a store that returned one record: a list of one
				entry["sessions"] = []map[string]any{s}
			}
			if sessions, ok := entry["sessions"].([]map[string]any); ok {
				entry["active_count"] = len(sessions)
				totalSessions += len(sessions)
				anyCounted = true
				for _, s := range sessions {
					ensureSessionCommonKeys(s)
				}
			} else {
				if entry["active_count"] == nil {
					entry["active_count"] = nil
					entry["error"] = "store exposes no session list (ListSessions/GetAll/Sessions/Active method or map of sessions)"
				}
				entry["sessions"] = nil
				if c, ok := entry["active_count"].(int); ok {
					totalSessions += c
					anyCounted = true
				}
			}
			if entry["sessions"] == nil {
				entry["sessions"] = nil
			}
			stores = append(stores, entry)
		}

		var message any
		if !anyCounted {
			message = "No session count could be read from the listed stores. Register a store with a ListSessions/GetAll/Sessions/Active method or a map of sessions."
		}
		return map[string]any{
			"count":          len(stores),
			"stores":         stores,
			"total_sessions": totalSessions,
			"message":        message,
		}, nil
	})

	RegisterTool("get_password_policy", "Show configured password requirements (min length, complexity rules, expiry) from registered auth configs", nil, func(args map[string]any) (any, error) {
		securityMu.RLock()
		defer securityMu.RUnlock()

		if len(registeredAuthConfigs) == 0 {
			return map[string]any{
				"message": "No auth configs registered. Register a config with password policy fields via RegisterAuthConfig().",
				"count":   0,
			}, nil
		}

		policies := make([]map[string]any, 0, len(registeredAuthConfigs))
		for name, cfg := range registeredAuthConfigs {
			entry := extractPasswordPolicy(cfg)
			entry["auth_config"] = name
			policies = append(policies, entry)
		}

		return map[string]any{
			"count":    len(policies),
			"policies": policies,
		}, nil
	})
}

// extractAuthFields pulls common auth-related fields from a config via reflection,
// redacting sensitive keys and values with the uniform [REDACTED] marker.
func extractAuthFields(cfg any, entry map[string]any) {
	defer func() { recover() }()

	// Handle map configs directly with recursive redaction
	if m, ok := cfg.(map[string]any); ok {
		for k, v := range m {
			entry[k] = redactField(k, v)
		}
		return
	}

	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		entry["config"] = redactValue(cfg)
		return
	}

	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)
		if !fieldVal.CanInterface() {
			continue
		}
		jsonTag := field.Tag.Get("json")
		if commaIdx := strings.Index(jsonTag, ","); commaIdx >= 0 {
			jsonTag = jsonTag[:commaIdx]
		}
		if jsonTag == "" || jsonTag == "-" {
			jsonTag = field.Name
		}
		effectiveKey := jsonTag
		if isSensitiveKeyName(field.Name) && !isSensitiveKeyName(jsonTag) {
			effectiveKey = field.Name
		}
		entry[jsonTag] = redactField(effectiveKey, fieldVal.Interface())
	}
}

// extractSessionInfo attempts to list sessions from a store via reflection.
// Raw session identifiers are always replaced with their 8-char SHA-256 hash.
func extractSessionInfo(store any, entry map[string]any) {
	defer func() { recover() }()

	// Try calling a common method like ListSessions / GetAll / Sessions
	v := reflect.ValueOf(store)
	for _, methodName := range []string{"ListSessions", "GetAll", "Sessions", "Active"} {
		method := v.MethodByName(methodName)
		if method.IsValid() {
			results := method.Call(nil)
			if len(results) > 0 && results[0].CanInterface() {
				entry["sessions"] = sanitizeSessionEntries(results[0].Interface())
			}
			return
		}
	}

	// Fall back to treating store as a map of sessions
	if v.Kind() == reflect.Map {
		sessions := make([]map[string]any, 0)
		for _, key := range v.MapKeys() {
			val := v.MapIndex(key)
			if val.CanInterface() {
				hashedID := hashSessionID(fmtSprintf("%v", key.Interface()))
				sessEntry := map[string]any{}
				extractSessionRecord(val.Interface(), sessEntry)
				sessEntry["session_id"] = hashedID
				sessions = append(sessions, sessEntry)
			}
		}
		entry["sessions"] = sessions
		entry["active_count"] = len(sessions)
		return
	}

	// If it's a struct with a Count or similar field
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		extractSessionRecord(store, entry)
	}
}

// ensureSessionCommonKeys adds the contract's per-session keys to an entry
// when the store spelled them differently: session_id (8-character hash),
// user, created_at, expires_at. Missing information stays null.
func ensureSessionCommonKeys(entry map[string]any) {
	firstString := func(keys ...string) any {
		for _, k := range keys {
			if v, ok := entry[k].(string); ok && v != "" {
				return v
			}
		}
		return nil
	}
	if sid, ok := entry["session_id"].(string); ok && sid != "" {
		// already hashed by extractSessionRecord
	} else if raw := firstString("id", "sessionID", "session", "sid"); raw != nil {
		if s, ok := raw.(string); ok {
			entry["session_id"] = hashSessionID(s)
		} else {
			entry["session_id"] = nil
		}
	} else {
		entry["session_id"] = nil
	}
	if _, ok := entry["user"]; !ok {
		entry["user"] = firstString("user_id", "userID", "userId", "username", "user_name", "owner")
	}
	if _, ok := entry["created_at"]; !ok {
		entry["created_at"] = firstString("createdAt", "CreatedAt", "created", "login_at", "issued_at")
	}
	if _, ok := entry["expires_at"]; !ok {
		entry["expires_at"] = firstString("expiresAt", "ExpiresAt", "expiry", "expires", "valid_until")
	}
}

func sanitizeSessionEntries(raw any) any {
	if raw == nil {
		return nil
	}
	rv := reflect.ValueOf(raw)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]map[string]any, 0, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			item := rv.Index(i)
			if !item.CanInterface() {
				continue
			}
			m := map[string]any{}
			extractSessionRecord(item.Interface(), m)
			out = append(out, m)
		}
		return out
	case reflect.Map, reflect.Struct:
		m := map[string]any{}
		extractSessionRecord(rv.Interface(), m)
		return m
	default:
		return redactValue(raw)
	}
}

// extractSessionRecord extracts a single session entry, replacing any raw
// session_id with its 8-char SHA-256 fingerprint and redacting other secrets.
func extractSessionRecord(rec any, entry map[string]any) {
	if rec == nil {
		return
	}
	if m, ok := rec.(map[string]any); ok {
		for k, v := range m {
			if isSessionIDKey(k) && v != nil {
				entry[k] = hashSessionID(fmtSprintf("%v", v))
			} else {
				entry[k] = redactField(k, v)
			}
		}
		return
	}
	v := reflect.ValueOf(rec)
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		entry["value"] = redactValue(rec)
		return
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)
		if !fieldVal.CanInterface() {
			continue
		}
		jsonTag := field.Tag.Get("json")
		if commaIdx := strings.Index(jsonTag, ","); commaIdx >= 0 {
			jsonTag = jsonTag[:commaIdx]
		}
		if jsonTag == "" || jsonTag == "-" {
			jsonTag = field.Name
		}
		if isSessionIDKey(field.Name) || isSessionIDKey(jsonTag) {
			entry[jsonTag] = hashSessionID(fmtSprintf("%v", fieldVal.Interface()))
		} else {
			effectiveKey := jsonTag
			if isSensitiveKeyName(field.Name) && !isSensitiveKeyName(jsonTag) {
				effectiveKey = field.Name
			}
			entry[jsonTag] = redactField(effectiveKey, fieldVal.Interface())
		}
	}
}

// extractPasswordPolicy pulls password-policy related fields from a config.
func extractPasswordPolicy(cfg any) map[string]any {
	result := map[string]any{}
	defer func() { recover() }()

	if m, ok := cfg.(map[string]any); ok {
		for _, key := range []string{"min_length", "min_password_length", "require_uppercase", "require_lowercase", "require_digit", "require_symbol", "expiry_days", "password_expiry"} {
			if v, exists := m[key]; exists {
				result[key] = v
			}
		}
		// Include any nested password_policy map
		if pp, ok := m["password_policy"]; ok {
			if pm, ok := pp.(map[string]any); ok {
				for k, v := range pm {
					result[k] = v
				}
			}
		}
		return result
	}

	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return result
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return result
	}

	// Check for a nested PasswordPolicy struct field
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)
		if !fieldVal.CanInterface() {
			continue
		}
		nameLower := toLower(field.Name)
		if containsAny(nameLower, "password", "minlength", "min_length", "expiry", "complexity") {
			jsonTag := field.Tag.Get("json")
			if commaIdx := strings.Index(jsonTag, ","); commaIdx >= 0 {
				jsonTag = jsonTag[:commaIdx]
			}
			if jsonTag == "" || jsonTag == "-" {
				jsonTag = toLowerSnake(field.Name)
			}
			// Never expose actual secret/password values as password policy metadata.
			if isSensitiveKeyName(field.Name) || isSensitiveKeyName(jsonTag) {
				continue
			}
			result[jsonTag] = redactField(jsonTag, fieldVal.Interface())
		}
		// Recurse into nested password policy struct
		if fieldVal.Kind() == reflect.Struct || (fieldVal.Kind() == reflect.Ptr && !fieldVal.IsNil() && fieldVal.Elem().Kind() == reflect.Struct) {
			fv := fieldVal
			if fv.Kind() == reflect.Ptr {
				fv = fv.Elem()
			}
			ft := fv.Type()
			if containsAny(toLower(field.Name), "password", "policy") {
				for j := 0; j < ft.NumField(); j++ {
					nestedField := ft.Field(j)
					nestedVal := fv.Field(j)
					if nestedVal.CanInterface() {
						jsonTag := nestedField.Tag.Get("json")
						if commaIdx := strings.Index(jsonTag, ","); commaIdx >= 0 {
							jsonTag = jsonTag[:commaIdx]
						}
						if jsonTag == "" || jsonTag == "-" {
							jsonTag = toLowerSnake(nestedField.Name)
						}
						if isSensitiveKeyName(nestedField.Name) || isSensitiveKeyName(jsonTag) {
							continue
						}
						result[jsonTag] = redactField(jsonTag, nestedVal.Interface())
					}
				}
			}
		}
	}
	return result
}

func toLower(s string) string {
	result := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			result[i] = c + 32
		} else {
			result[i] = c
		}
	}
	return string(result)
}

func toLowerSnake(s string) string {
	var result []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				result = append(result, '_')
			}
			result = append(result, c+32)
		} else {
			result = append(result, c)
		}
	}
	return string(result)
}

func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if len(s) >= len(sub) {
			for i := 0; i <= len(s)-len(sub); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
