package debugagent

import (
	"net/http"
	"sort"
	"strings"
)

// M8 contract get_routes: every route the process registered, in one list
// across frameworks. The three framework tools (get_gin_routes,
// get_echo_routes, get_chi_routes) stay as they are; get_routes is the unified
// view on top of the same registries, plus net/http.

// RouteInfo is one route the host registers explicitly with RegisterRoutes.
// net/http's ServeMux has no API that lists its patterns, so this is how
// net/http routes reach get_routes.
type RouteInfo struct {
	Path    string   `json:"path"`
	Methods []string `json:"methods"`
	Name    string   `json:"name"`
}

type muxRegistration struct {
	mux *http.ServeMux
}

var (
	registeredMuxes  = map[string]*muxRegistration{}
	registeredRoutes = map[string][]RouteInfo{}
)

// RegisterRoutes registers routes for get_routes under a source name, for
// routers the agent cannot read itself (net/http's ServeMux).
func RegisterRoutes(name string, routes []RouteInfo) {
	routesRegistryMu.Lock()
	defer routesRegistryMu.Unlock()
	copied := make([]RouteInfo, 0, len(routes))
	for _, r := range routes {
		methods := make([]string, 0, len(r.Methods))
		for _, m := range r.Methods {
			if m = strings.ToUpper(strings.TrimSpace(m)); m != "" {
				methods = append(methods, m)
			}
		}
		copied = append(copied, RouteInfo{Path: r.Path, Methods: methods, Name: r.Name})
	}
	registeredRoutes[name] = append(registeredRoutes[name], copied...)
	if _, ok := registeredMuxes[name]; !ok {
		registeredMuxes[name] = &muxRegistration{}
	}
}

// WrapServeMux registers a *http.ServeMux as a route source for get_routes and
// returns the same mux. A ServeMux cannot be enumerated (and Handle/HandleFunc
// cannot be intercepted on the same object), so its routes are the ones given
// to RegisterRoutes under the same name; the source is still listed with its
// kind, and get_routes says how the routes are registered.
func WrapServeMux(mux *http.ServeMux) *http.ServeMux {
	if mux == nil {
		return mux
	}
	routesRegistryMu.Lock()
	registeredMuxes["default"] = &muxRegistration{mux: mux}
	if _, ok := registeredRoutes["default"]; !ok {
		registeredRoutes["default"] = nil
	}
	routesRegistryMu.Unlock()
	return mux
}

// unifiedRoute is one route of the common list plus its go detail.
type unifiedRoute struct {
	framework   string
	path        string
	methods     []string
	name        any
	handler     any
	hasSubroute any
}

func registerUnifiedRoutesInspector() {
	RegisterTool("get_routes", "All registered routes in one list across frameworks (gin, echo, chi, net/http via RegisterRoutes): framework, path, methods, handler name.", map[string]ToolParam{
		"framework": {Type: "string", Description: "Only this framework: gin, echo, chi or net/http (optional)", Required: false},
	}, func(args map[string]any) (any, error) {
		filter, _ := args["framework"].(string)
		filter = strings.ToLower(strings.TrimSpace(filter))

		routesRegistryMu.RLock()
		ginEngines := make([]any, 0, len(registeredGinEngines))
		echoApps := make([]any, 0, len(registeredEchoApps))
		chiRouters := make([]any, 0, len(registeredChiRouters))
		for _, v := range registeredGinEngines {
			ginEngines = append(ginEngines, v)
		}
		for _, v := range registeredEchoApps {
			echoApps = append(echoApps, v)
		}
		for _, v := range registeredChiRouters {
			chiRouters = append(chiRouters, v)
		}
		muxNames := make([]string, 0, len(registeredMuxes))
		for n := range registeredMuxes {
			muxNames = append(muxNames, n)
		}
		sort.Strings(muxNames)
		muxIsServeMux := map[string]bool{}
		explicitRoutes := map[string][]RouteInfo{}
		for n, rs := range registeredRoutes {
			explicitRoutes[n] = rs
		}
		for n, m := range registeredMuxes {
			muxIsServeMux[n] = m != nil && m.mux != nil
		}
		routesRegistryMu.RUnlock()

		routes := make([]unifiedRoute, 0)
		sources := make([]map[string]any, 0)
		want := func(f string) bool { return filter == "" || filter == f }

		if want("gin") {
			for _, e := range ginEngines {
				rs, err := ginRoutesViaReflect(e)
				if err != nil {
					continue
				}
				sources = append(sources, map[string]any{"name": "default", "kind": "gin.Engine", "route_count": len(rs)})
				for _, r := range rs {
					method, _ := r["method"].(string)
					path, _ := r["path"].(string)
					handler, _ := r["handler"].(string)
					routes = append(routes, unifiedRoute{framework: "gin", path: path, methods: []string{strings.ToUpper(method)}, name: nilOrString(handler), handler: nilOrString(handler)})
				}
			}
		}
		if want("echo") {
			for _, e := range echoApps {
				rs, err := echoRoutesViaReflect(e)
				if err != nil {
					continue
				}
				sources = append(sources, map[string]any{"name": "default", "kind": "echo.Echo", "route_count": len(rs)})
				for _, r := range rs {
					method, _ := r["method"].(string)
					path, _ := r["path"].(string)
					name, _ := r["name"].(string)
					routes = append(routes, unifiedRoute{framework: "echo", path: path, methods: []string{strings.ToUpper(method)}, name: nilOrString(name)})
				}
			}
		}
		if want("chi") {
			for _, r := range chiRouters {
				rs, err := chiRoutesViaReflect(r)
				if err != nil {
					continue
				}
				sources = append(sources, map[string]any{"name": "default", "kind": "chi.Router", "route_count": len(rs)})
				for _, cr := range rs {
					pattern, _ := cr["pattern"].(string)
					var methods []string
					if ms, ok := cr["methods"].([]string); ok {
						methods = append(methods, ms...)
					}
					sort.Strings(methods)
					var hasSub any
					if b, ok := cr["has_subroutes"].(bool); ok {
						hasSub = b
					}
					routes = append(routes, unifiedRoute{framework: "chi", path: pattern, methods: methods, name: nil, hasSubroute: hasSub})
				}
			}
		}
		if want("net/http") {
			for _, n := range muxNames {
				kind := "http.Handler"
				if muxIsServeMux[n] {
					kind = "http.ServeMux"
				}
				sources = append(sources, map[string]any{"name": n, "kind": kind, "route_count": len(explicitRoutes[n])})
				for _, r := range explicitRoutes[n] {
					routes = append(routes, unifiedRoute{framework: "net/http", path: r.Path, methods: append([]string(nil), r.Methods...), name: nilOrString(r.Name)})
				}
			}
		}

		sort.SliceStable(routes, func(i, j int) bool {
			if routes[i].framework != routes[j].framework {
				return routes[i].framework < routes[j].framework
			}
			if routes[i].path != routes[j].path {
				return routes[i].path < routes[j].path
			}
			return strings.Join(routes[i].methods, ",") < strings.Join(routes[j].methods, ",")
		})

		common := make([]map[string]any, 0, len(routes))
		detail := make([]map[string]any, 0, len(routes))
		frameworks := map[string]bool{}
		for _, r := range routes {
			frameworks[r.framework] = true
			methods := r.methods
			if methods == nil {
				methods = []string{}
			}
			common = append(common, map[string]any{"framework": r.framework, "path": r.path, "methods": methods, "name": r.name})
			detail = append(detail, map[string]any{"handler": r.handler, "has_subroutes": r.hasSubroute})
		}

		var framework any
		if len(frameworks) == 1 {
			for f := range frameworks {
				framework = f
			}
		}
		var message any
		switch {
		case len(sources) == 0 && filter != "":
			message = "No router registered for framework " + filter + "."
		case len(sources) == 0:
			message = "No router registered. Call debugagent.RegisterGinEngine, RegisterEchoApp, RegisterChiRouter, or RegisterRoutes/WrapServeMux for net/http."
		case len(routes) == 0:
			message = "A ServeMux cannot be enumerated: pass its routes to debugagent.RegisterRoutes(name, []debugagent.RouteInfo{Path, Methods, Name})."
		}

		return map[string]any{
			"framework":   framework,
			"route_count": len(common),
			"routes":      common,
			"message":     message,
			"go": map[string]any{
				"sources": sources,
				"routes":  detail,
			},
		}, nil
	})
}

func nilOrString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
