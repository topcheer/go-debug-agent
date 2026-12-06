package debugagent

import (
	"fmt"
	"os"
	"strings"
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
	tools map[string]*ToolDefinition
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
	registry.tools[name] = &ToolDefinition{
		Name:        name,
		Description: description,
		Func:        fn,
		Params:      params,
		Mutating:    mutating,
	}
}

// SetAllowMutating toggles mutating tools for the global registry.
func SetAllowMutating(allowed bool) { allowMutating.Store(allowed) }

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

// AllSchemas returns schemas for all tools the LLM may call: mutating tools
// are omitted while they are disabled.
func AllSchemas() []map[string]any {
	result := make([]map[string]any, 0, len(registry.tools))
	allowed := allowMutating.Load()
	for _, t := range registry.tools {
		if t.Mutating && !allowed {
			continue
		}
		result = append(result, t.Schema())
	}
	return result
}

// ExecuteTool runs a registered tool by name. Tool errors and panics are both
// returned as a structured {"error": ...} result so one bad tool never takes
// down the request or the host process.
func ExecuteTool(name string, args map[string]any) (result any) {
	tool, ok := registry.tools[name]
	if !ok {
		return map[string]any{"error": "Unknown tool: " + name}
	}
	if tool.Mutating && !allowMutating.Load() {
		return map[string]any{"error": name + " is " + ErrMutatingDisabled}
	}
	defer func() {
		if r := recover(); r != nil {
			result = map[string]any{"error": fmt.Sprintf("tool %s panicked: %v", name, r)}
		}
	}()
	var err error
	result, err = tool.Func(args)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return result
}

// ToolNames returns all registered tool names.
func ToolNames() []string {
	names := make([]string, 0, len(registry.tools))
	for name := range registry.tools {
		names = append(names, name)
	}
	return names
}
