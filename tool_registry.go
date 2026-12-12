package debugagent

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// getenv is a wrapper for testing.
var getenv = os.Getenv

// ToolFunc is the signature for a debug tool function.
// It receives a map of arguments and returns any JSON-serializable result.
type ToolFunc func(args map[string]any) (any, error)

// ToolParam describes a tool parameter.
type ToolParam struct {
	Type        string
	Description string
	Required    bool
}

// ToolDefinition represents a registered debug tool.
type ToolDefinition struct {
	Name        string
	Description string
	Func        ToolFunc
	Params      map[string]ToolParam

	// Mutating marks tools that change runtime state, affect business data, or
	// issue non-safe HTTP requests to the host app. They are hidden from the
	// LLM and refused by ExecuteTool unless DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true.
	Mutating bool
}

// allowMutating mirrors AgentConfig.AllowMutatingTools for the global registry.
var allowMutating atomic.Bool

// Schema returns the OpenAI function-calling JSON schema for this tool.
func (t *ToolDefinition) Schema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for pname, pmeta := range t.Params {
		props[pname] = map[string]any{
			"type":        pmeta.Type,
			"description": pmeta.Description,
		}
		if pmeta.Required {
			required = append(required, pname)
		}
	}
	sort.Strings(required)
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"parameters": map[string]any{
				"type":       "object",
				"properties": props,
				"required":   required,
			},
		},
	}
}

// --- Global Registry ---

var registry = &ToolRegistry{}

type ToolRegistry struct {
	mu                  sync.RWMutex
	tools               map[string]*ToolDefinition
	version             uint64
	cachedSchemas       []map[string]any
	cachedVersion       uint64
	cachedAllowMutating bool
}

func init() {
	registry.tools = make(map[string]*ToolDefinition)
}

// RegisterTool registers a read-only debug tool in the global registry.
func RegisterTool(name, description string, params map[string]ToolParam, fn ToolFunc) {
	register(name, description, params, fn, false)
}

// RegisterMutatingTool registers a tool with side effects (GC, log level,
// cache clears, non-safe HTTP to the host app). See ToolDefinition.Mutating.
func RegisterMutatingTool(name, description string, params map[string]ToolParam, fn ToolFunc) {
	register(name, description, params, fn, true)
}

func register(name, description string, params map[string]ToolParam, fn ToolFunc, mutating bool) {
	registry.mu.Lock()
	registry.tools[name] = &ToolDefinition{
		Name:        name,
		Description: description,
		Func:        fn,
		Params:      params,
		Mutating:    mutating,
	}
	registry.version++
	registry.cachedSchemas = nil
	registry.mu.Unlock()
}

// registryRevision returns the current registry version and mutating-tools
// flag so derived caches (such as the system prompt) can invalidate cleanly.
func registryRevision() (uint64, bool) {
	registry.mu.RLock()
	v := registry.version
	registry.mu.RUnlock()
	return v, allowMutating.Load()
}

// SetAllowMutating toggles mutating tools for the global registry.
func SetAllowMutating(allowed bool) {
	if allowMutating.Swap(allowed) != allowed {
		registry.mu.Lock()
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	}
}

// MutatingAllowed reports whether mutating tools are currently enabled.
func MutatingAllowed() bool { return allowMutating.Load() }

// ErrMutatingDisabled is the message returned when a mutating tool is refused.
const ErrMutatingDisabled = "disabled: this tool changes state and mutating tools are off (set DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true)"

// SafeHTTPMethod reports whether an HTTP method is read-only (GET/HEAD/OPTIONS).
func SafeHTTPMethod(method string) bool {
	switch strings.ToUpper(method) {
	case "", "GET", "HEAD", "OPTIONS":
		return true
	}
	return false
}

// AllSchemas returns schemas for all tools the LLM may call, sorted by tool
// name and cached until the registry or mutating-tools toggle changes.
// Mutating tools are omitted while they are disabled.
func AllSchemas() []map[string]any {
	allowed := allowMutating.Load()

	registry.mu.RLock()
	if registry.cachedSchemas != nil &&
		registry.cachedVersion == registry.version &&
		registry.cachedAllowMutating == allowed {
		cached := registry.cachedSchemas
		registry.mu.RUnlock()
		return cached
	}
	registry.mu.RUnlock()

	registry.mu.Lock()
	defer registry.mu.Unlock()

	allowed = allowMutating.Load()
	if registry.cachedSchemas != nil &&
		registry.cachedVersion == registry.version &&
		registry.cachedAllowMutating == allowed {
		return registry.cachedSchemas
	}

	names := make([]string, 0, len(registry.tools))
	for name, t := range registry.tools {
		if t.Mutating && !allowed {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	result := make([]map[string]any, 0, len(names))
	for _, name := range names {
		result = append(result, registry.tools[name].Schema())
	}

	registry.cachedSchemas = result
	registry.cachedVersion = registry.version
	registry.cachedAllowMutating = allowed
	return result
}

// ExecuteTool runs a registered tool by name. Tool errors and panics are both
// returned as a structured {"error": ...} result so one bad tool never takes
// down the request or the host process.
func ExecuteTool(name string, args map[string]any) (result any) {
	registry.mu.RLock()
	tool, ok := registry.tools[name]
	registry.mu.RUnlock()
	if !ok {
		return map[string]any{"error": "Unknown tool: " + name}
	}
	if tool.Mutating && !allowMutating.Load() {
		return map[string]any{"error": name + " is " + ErrMutatingDisabled}
	}
	defer func() {
		if r := recover(); r != nil {
			result = map[string]any{"error": redactString(fmt.Sprintf("tool %s panicked: %v", name, r))}
		}
	}()
	var err error
	result, err = tool.Func(args)
	if err != nil {
		return map[string]any{"error": redactString(err.Error())}
	}
	return redactValue(result)
}

// ToolNames returns all registered tool names sorted alphabetically.
func ToolNames() []string {
	registry.mu.RLock()
	names := make([]string, 0, len(registry.tools))
	for name := range registry.tools {
		names = append(names, name)
	}
	registry.mu.RUnlock()
	sort.Strings(names)
	return names
}
