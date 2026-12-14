package debugagent

import (
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func newTestServeMux() *http.ServeMux { return &http.ServeMux{} }

// M8 step 2: the three gap tools of go-debug-agent (get_config_sources,
// get_cors_config, get_routes) against their contracts. Hard requirement of
// every contract: called with the default arguments and nothing registered in
// the process, the tool still returns every common key (an empty list, null,
// and a message).

func runToolObject(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	initInspectors()
	res, ok := ExecuteTool(name, args).(map[string]any)
	if !ok {
		t.Fatalf("%s returned %T (%v)", name, res, res)
	}
	return res
}

func assertKeysPresent(t *testing.T, tool string, res map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := res[k]; !ok {
			t.Errorf("%s: common key %q missing (keys: %v)", tool, k, sortedKeys(res))
		}
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// K8: the definition the model sees lists only the parameters the tool accepts.
func assertDefinitionParams(t *testing.T, tool string, want ...string) {
	t.Helper()
	registry.mu.RLock()
	def := registry.tools[tool]
	registry.mu.RUnlock()
	if def == nil {
		t.Fatalf("%s is not registered", tool)
	}
	if def.Mutating {
		t.Errorf("%s is marked mutating; contract tools are read-only", tool)
	}
	got := make([]string, 0, len(def.Params))
	for p := range def.Params {
		got = append(got, p)
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s definition parameters = %v, want exactly %v (K8)", tool, got, want)
	}
	schema := def.Schema()
	fn := schema["function"].(map[string]any)
	props := fn["parameters"].(map[string]any)["properties"].(map[string]any)
	if len(props) != len(want) {
		t.Errorf("%s schema lists %d properties, want %d", tool, len(props), len(want))
	}
}

// ─── get_config_sources ──────────────────────────────────────────────────────

func TestM8GetConfigSources_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	configRegistryMu.Lock()
	savedConfigs, savedSources := registeredConfigs, configSources
	registeredConfigs, configSources = map[string]any{}, map[string]map[string]string{}
	configRegistryMu.Unlock()
	t.Cleanup(func() {
		configRegistryMu.Lock()
		registeredConfigs, configSources = savedConfigs, savedSources
		configRegistryMu.Unlock()
	})

	res := runToolObject(t, "get_config_sources", nil)
	assertKeysPresent(t, "get_config_sources", res, "count", "configs", "config_name", "hint", "message", "go")
	if res["count"] != 0 {
		t.Errorf("count = %v, want 0", res["count"])
	}
	if cfg, ok := res["configs"].(map[string]any); !ok || len(cfg) != 0 {
		t.Errorf("configs = %v, want an empty object", res["configs"])
	}
	if res["config_name"] != nil {
		t.Errorf("config_name = %v, want null", res["config_name"])
	}
	if msg, _ := res["message"].(string); msg == "" || !strings.Contains(msg, "RegisterConfigSources") {
		t.Errorf("message = %v, want why nothing is reported and how to register", res["message"])
	}
	if res["hint"] == nil {
		t.Errorf("hint = null, want how sources are found")
	}
}

func TestM8GetConfigSources_ReportsRegisteredSources(t *testing.T) {
	type appConfig struct {
		Host   string `json:"host"`
		Port   int    `json:"port"`
		APIKey string `json:"api_key"`
		Quiet  bool   `json:"quiet"`
	}
	RegisterConfig("app", appConfig{Host: "0.0.0.0", Port: 8080, APIKey: "sk-SENTINEL", Quiet: true})
	RegisterConfigSources("app", map[string]string{"host": "env", "port": "default", "api_key": "file", "quiet": "override"})
	RegisterConfig("other", map[string]any{"x": 1}) // no sources registered
	t.Cleanup(func() {
		configRegistryMu.Lock()
		delete(registeredConfigs, "app")
		delete(registeredConfigs, "other")
		delete(configSources, "app")
		configRegistryMu.Unlock()
	})

	res := runToolObject(t, "get_config_sources", nil)
	if res["count"] != 1 {
		t.Errorf("count = %v, want 1 (only configs with registered sources)", res["count"])
	}
	configs, _ := res["configs"].(map[string]any)
	app, _ := configs["app"].(map[string]any)
	want := map[string]string{"host": "env", "port": "default", "quiet": "override"}
	if len(app) != len(want)+1 {
		t.Errorf("configs.app = %v, want %v plus api_key", app, want)
	}
	for k, v := range want {
		if app[k] != v {
			t.Errorf("configs.app[%s] = %v, want %q", k, app[k], v)
		}
	}
	// M3: every string under a key with a sensitive name is masked at the
	// exit, so the source label under api_key reads [REDACTED], never "file".
	if app["api_key"] != redactedMask {
		t.Errorf("configs.app[api_key] = %v, want %q (the exit redaction masks strings under sensitive key names)", app["api_key"], redactedMask)
	}
	if _, present := configs["other"]; present {
		t.Errorf("configs.other reported without registered sources: %v", configs)
	}
	if res["message"] != nil {
		t.Errorf("message = %v, want null when something is reported", res["message"])
	}
	goSection, _ := res["go"].(map[string]any)
	if goSection["env_key_derivation"] != "CONFIGNAME_FIELD" {
		t.Errorf("go.env_key_derivation = %v", goSection["env_key_derivation"])
	}
	overrides, _ := goSection["env_overrides"].([]map[string]any)
	if overrides == nil {
		t.Errorf("go.env_overrides = %v, want a list", goSection["env_overrides"])
	}
}

func TestM8GetConfigSources_OneConfigAndUnknownName(t *testing.T) {
	RegisterConfig("m8cfg", map[string]any{"host": "h"})
	RegisterConfigSources("m8cfg", map[string]string{"host": "env"})
	t.Cleanup(func() {
		configRegistryMu.Lock()
		delete(registeredConfigs, "m8cfg")
		delete(configSources, "m8cfg")
		configRegistryMu.Unlock()
	})

	res := runToolObject(t, "get_config_sources", map[string]any{"config_name": "m8cfg"})
	if res["count"] != 1 || res["config_name"] != "m8cfg" {
		t.Errorf("count/config_name = %v/%v, want 1/m8cfg", res["count"], res["config_name"])
	}
	configs, _ := res["configs"].(map[string]any)
	if c, _ := configs["m8cfg"].(map[string]any); c["host"] != "env" {
		t.Errorf("configs.m8cfg = %v", configs)
	}

	unknown := runToolObject(t, "get_config_sources", map[string]any{"config_name": "nope"})
	assertKeysPresent(t, "get_config_sources", unknown, "count", "configs", "config_name", "hint", "message", "go")
	if unknown["count"] != 0 || unknown["config_name"] != "nope" {
		t.Errorf("unknown name: count/config_name = %v/%v", unknown["count"], unknown["config_name"])
	}
	if msg, _ := unknown["message"].(string); !strings.Contains(msg, "nope") {
		t.Errorf("unknown name: message = %v, want it to name the configuration", unknown["message"])
	}
}

func TestM8GetConfigSources_Definition(t *testing.T) {
	assertDefinitionParams(t, "get_config_sources", "config_name")
}

// ─── get_cors_config ─────────────────────────────────────────────────────────

// resetCorsState empties the host registry and the agent's own policy.
func resetCorsState(t *testing.T) {
	t.Helper()
	corsRegistryMu.Lock()
	savedHost := registeredCorsConfigs
	registeredCorsConfigs = map[string]any{}
	corsRegistryMu.Unlock()
	agentCORSMu.Lock()
	savedAgent := agentCORSPolicy
	agentCORSPolicy = agentCORS{}
	agentCORSMu.Unlock()
	t.Cleanup(func() {
		corsRegistryMu.Lock()
		registeredCorsConfigs = savedHost
		corsRegistryMu.Unlock()
		agentCORSMu.Lock()
		agentCORSPolicy = savedAgent
		agentCORSMu.Unlock()
	})
}

func TestM8GetCorsConfig_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	resetCorsState(t)
	res := runToolObject(t, "get_cors_config", nil)
	assertKeysPresent(t, "get_cors_config", res,
		"detected", "source", "origins", "allow_all_origins", "methods", "headers",
		"expose_headers", "allow_credentials", "max_age", "message", "go")
	if res["source"] != "debug-agent" {
		t.Errorf("source = %v, want debug-agent (the agent's own policy)", res["source"])
	}
	if res["detected"] != true {
		t.Errorf("detected = %v, want true", res["detected"])
	}
	if msg, _ := res["message"].(string); !strings.Contains(msg, "RegisterCorsConfig") {
		t.Errorf("message = %v, want how to register a host policy", res["message"])
	}
	goSection, _ := res["go"].(map[string]any)
	agent, _ := goSection["agent_cors"].(map[string]any)
	for _, k := range []string{"cors_origin", "same_origin_only_when_api_key", "headers_emitted"} {
		if _, ok := agent[k]; !ok {
			t.Errorf("go.agent_cors.%s missing: %v", k, agent)
		}
	}
	if agent["cors_origin"] != "*" || agent["same_origin_only_when_api_key"] != false || agent["headers_emitted"] != true {
		t.Errorf("default agent policy = %v, want origin * with headers emitted", agent)
	}
	if _, ok := goSection["registered"].([]map[string]any); !ok {
		t.Errorf("go.registered = %v, want a list", goSection["registered"])
	}
}

func TestM8GetCorsConfig_RegisteredPolicyDrivesTheCommonKeys(t *testing.T) {
	resetCorsState(t)
	RegisterCorsConfig("default", map[string]any{
		"origins":           []string{"https://a.example", "https://b.example"},
		"methods":           []string{"get", "post"},
		"headers":           []string{"X-Trace-Id"},
		"expose_headers":    []string{"X-Request-Id"},
		"allow_credentials": true,
		"max_age":           600,
	})

	res := runToolObject(t, "get_cors_config", nil)
	if res["detected"] != true || res["source"] == nil || res["source"] == "debug-agent" {
		t.Errorf("detected/source = %v/%v, want the host policy", res["detected"], res["source"])
	}
	if origins := res["origins"].([]string); len(origins) != 2 || origins[0] != "https://a.example" {
		t.Errorf("origins = %v", res["origins"])
	}
	if res["allow_all_origins"] != false {
		t.Errorf("allow_all_origins = %v, want false", res["allow_all_origins"])
	}
	if methods := res["methods"].([]string); strings.Join(methods, ",") != "GET,POST" {
		t.Errorf("methods = %v, want upper case", res["methods"])
	}
	if headers := res["headers"].([]string); strings.Join(headers, ",") != "X-TRACE-ID" {
		t.Errorf("headers = %v, want upper case", res["headers"])
	}
	if expose := res["expose_headers"].([]string); strings.Join(expose, ",") != "X-REQUEST-ID" {
		t.Errorf("expose_headers = %v", res["expose_headers"])
	}
	if res["allow_credentials"] != true || res["max_age"] != 600 {
		t.Errorf("allow_credentials/max_age = %v/%v, want true/600", res["allow_credentials"], res["max_age"])
	}
	if res["message"] != nil {
		t.Errorf("message = %v, want null when a policy is reported", res["message"])
	}
}

// corsConfigLikeGin mimics gin-contrib/cors' Config: MaxAge is a time.Duration.
type corsConfigLikeGin struct {
	AllowAllOrigins  bool
	AllowOrigins     []string
	AllowMethods     []string
	AllowHeaders     []string
	ExposeHeaders    []string
	AllowCredentials bool
	MaxAge           time.Duration
}

func TestM8GetCorsConfig_StructPoliciesAndMultiplePolicies(t *testing.T) {
	resetCorsState(t)
	RegisterCorsConfig("default", corsConfigLikeGin{
		AllowAllOrigins: true,
		AllowMethods:    []string{"GET"},
		AllowHeaders:    []string{"Content-Type"},
		MaxAge:          90 * time.Second,
	})
	RegisterCorsConfig("api", corsConfigLikeGin{AllowOrigins: []string{"https://api.example"}})

	res := runToolObject(t, "get_cors_config", nil)
	if res["allow_all_origins"] != true {
		t.Errorf("allow_all_origins = %v, want true from the default policy", res["allow_all_origins"])
	}
	if res["max_age"] != 90 {
		t.Errorf("max_age = %v, want 90 (a Duration is reported in seconds)", res["max_age"])
	}
	if methods := res["methods"].([]string); strings.Join(methods, ",") != "GET" {
		t.Errorf("methods = %v", res["methods"])
	}
	goSection, _ := res["go"].(map[string]any)
	policies, _ := goSection["policies"].([]map[string]any)
	if len(policies) != 2 {
		t.Fatalf("go.policies = %v, want both policies", goSection["policies"])
	}
	if policies[0]["name"] != "api" || policies[1]["name"] != "default" {
		t.Errorf("go.policies names = %v, want sorted (api, default)", policies)
	}
}

func TestM8GetCorsConfig_Definition(t *testing.T) {
	assertDefinitionParams(t, "get_cors_config")
}

// ─── get_routes ──────────────────────────────────────────────────────────────

type fakeFrameworkRoute struct {
	Method  string
	Path    string
	Handler string
	Name    string
	Pattern string
}

type fakeGin struct{ routes []fakeFrameworkRoute }

func (f fakeGin) Routes() []fakeFrameworkRoute { return f.routes }

type fakeEcho struct{ routes []fakeFrameworkRoute }

func (f fakeEcho) Routes() []fakeFrameworkRoute { return f.routes }

type fakeChi struct {
	routes []chiLikeRoute
}

type chiLikeRoute struct {
	Pattern string
	Handlers
	SubRoutes *int
}

// Handlers mimics chi's map field; reflection only needs the map kind.
type Handlers = map[string]int

func (f fakeChi) Routes() []chiLikeRoute { return f.routes }

func resetRoutesState(t *testing.T) {
	t.Helper()
	routesRegistryMu.Lock()
	savedG, savedE, savedC, savedM, savedR := registeredGinEngines, registeredEchoApps, registeredChiRouters, registeredMuxes, registeredRoutes
	registeredGinEngines, registeredEchoApps, registeredChiRouters = map[string]any{}, map[string]any{}, map[string]any{}
	registeredMuxes, registeredRoutes = map[string]*muxRegistration{}, map[string][]RouteInfo{}
	routesRegistryMu.Unlock()
	t.Cleanup(func() {
		routesRegistryMu.Lock()
		registeredGinEngines, registeredEchoApps, registeredChiRouters, registeredMuxes, registeredRoutes = savedG, savedE, savedC, savedM, savedR
		routesRegistryMu.Unlock()
	})
}

func TestM8GetRoutes_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	resetRoutesState(t)
	res := runToolObject(t, "get_routes", nil)
	assertKeysPresent(t, "get_routes", res, "framework", "route_count", "routes", "message", "go")
	if res["route_count"] != 0 || res["framework"] != nil {
		t.Errorf("route_count/framework = %v/%v, want 0/null", res["route_count"], res["framework"])
	}
	if routes, ok := res["routes"].([]map[string]any); !ok || len(routes) != 0 {
		t.Errorf("routes = %v, want an empty list", res["routes"])
	}
	if msg, _ := res["message"].(string); msg == "" {
		t.Errorf("message = %v, want how to register a router", res["message"])
	}
}

func TestM8GetRoutes_OneFrameworkAcrossRouters(t *testing.T) {
	resetRoutesState(t)
	RegisterGinEngine(fakeGin{routes: []fakeFrameworkRoute{
		{Method: "GET", Path: "/users/:id", Handler: "main.getUser"},
		{Method: "POST", Path: "/users", Handler: "main.createUser"},
	}})

	res := runToolObject(t, "get_routes", nil)
	if res["framework"] != "gin" || res["route_count"] != 2 {
		t.Errorf("framework/route_count = %v/%v, want gin/2", res["framework"], res["route_count"])
	}
	routes := res["routes"].([]map[string]any)
	if routes[0]["path"] != "/users" || routes[0]["framework"] != "gin" {
		t.Errorf("routes[0] = %v, want /users first (sorted by path)", routes[0])
	}
	if methods := routes[1]["methods"].([]string); strings.Join(methods, ",") != "GET" {
		t.Errorf("routes[1].methods = %v", routes[1]["methods"])
	}
	if routes[1]["name"] != "main.getUser" {
		t.Errorf("routes[1].name = %v", routes[1]["name"])
	}
	if res["message"] != nil {
		t.Errorf("message = %v, want null when routes are reported", res["message"])
	}
	goSection, _ := res["go"].(map[string]any)
	sources, _ := goSection["sources"].([]map[string]any)
	if len(sources) != 1 || sources[0]["kind"] != "gin.Engine" {
		t.Errorf("go.sources = %v, want one gin.Engine", goSection["sources"])
	}
}

func TestM8GetRoutes_SeveralFrameworksAndFilter(t *testing.T) {
	resetRoutesState(t)
	RegisterGinEngine(fakeGin{routes: []fakeFrameworkRoute{{Method: "GET", Path: "/gin", Handler: "h"}}})
	RegisterEchoApp(fakeEcho{routes: []fakeFrameworkRoute{{Method: "DELETE", Path: "/echo", Name: "e"}}})
	RegisterChiRouter(fakeChi{routes: []chiLikeRoute{{Pattern: "/chi/{id}", Handlers: Handlers{"GET": 1, "POST": 1}}}})
	RegisterRoutes("api", []RouteInfo{{Path: "/api/health", Methods: []string{"GET"}, Name: "api.health"}})

	res := runToolObject(t, "get_routes", nil)
	if res["framework"] != nil {
		t.Errorf("framework = %v, want null with several frameworks", res["framework"])
	}
	routes := res["routes"].([]map[string]any)
	if len(routes) != 4 {
		t.Fatalf("route_count = %d, want 4: %v", len(routes), routes)
	}
	var sawChi, sawHTTP bool
	for _, r := range routes {
		switch r["framework"] {
		case "chi":
			sawChi = true
			if r["path"] != "/chi/{id}" {
				t.Errorf("chi path = %v", r["path"])
			}
			if methods := r["methods"].([]string); strings.Join(methods, ",") != "GET,POST" {
				t.Errorf("chi methods = %v, want sorted", methods)
			}
			if r["name"] != nil {
				t.Errorf("chi name = %v, want null", r["name"])
			}
		case "net/http":
			sawHTTP = true
			if r["name"] != "api.health" {
				t.Errorf("net/http name = %v", r["name"])
			}
		}
	}
	if !sawChi || !sawHTTP {
		t.Errorf("chi or net/http routes missing: %v", routes)
	}

	filtered := runToolObject(t, "get_routes", map[string]any{"framework": "echo"})
	if filtered["framework"] != "echo" || filtered["route_count"] != 1 {
		t.Errorf("filtered framework/route_count = %v/%v", filtered["framework"], filtered["route_count"])
	}
	if r := filtered["routes"].([]map[string]any)[0]; r["path"] != "/echo" || r["name"] != "e" {
		t.Errorf("filtered echo route = %v", r)
	}

	none := runToolObject(t, "get_routes", map[string]any{"framework": "fastapi"})
	assertKeysPresent(t, "get_routes", none, "framework", "route_count", "routes", "message", "go")
	if none["route_count"] != 0 || none["message"] == nil {
		t.Errorf("unknown framework: route_count/message = %v/%v", none["route_count"], none["message"])
	}
}

func TestM8GetRoutes_WrapServeMuxReturnsTheSameMuxAndRegistersIt(t *testing.T) {
	resetRoutesState(t)
	mux := newTestServeMux()
	if got := WrapServeMux(mux); got != mux {
		t.Fatalf("WrapServeMux must return the mux it was given")
	}
	res := runToolObject(t, "get_routes", nil)
	goSection, _ := res["go"].(map[string]any)
	sources, _ := goSection["sources"].([]map[string]any)
	if len(sources) != 1 || sources[0]["kind"] != "http.ServeMux" || sources[0]["name"] != "default" {
		t.Errorf("go.sources = %v, want the wrapped mux as http.ServeMux/default", goSection["sources"])
	}
	if res["route_count"] != 0 {
		t.Errorf("route_count = %v, want 0 (a ServeMux cannot be enumerated; routes come from RegisterRoutes)", res["route_count"])
	}
	if msg, _ := res["message"].(string); !strings.Contains(msg, "RegisterRoutes") {
		t.Errorf("message = %v, want it to say how net/http routes are registered", res["message"])
	}
}

func TestM8GetRoutes_Definition(t *testing.T) {
	assertDefinitionParams(t, "get_routes", "framework")
}

// reflect is referenced so that the fake types above stay honest about what
// the production helpers read.
var _ = reflect.TypeOf
