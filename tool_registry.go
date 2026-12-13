package debugagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	toolTimeoutEnv            = "DEBUG_AGENT_TOOL_TIMEOUT_SECONDS"
	defaultToolTimeoutSeconds = 30
	maxInflightToolWorkers    = 32
)

// getenv is a wrapper for testing.
var getenv = os.Getenv

// ToolFunc is the signature for a debug tool function.
// It receives a map of arguments and returns any JSON-serializable result.
type ToolFunc func(args map[string]any) (any, error)

// ToolFuncWithContext is the context-aware signature for debug tools that
// support cooperative cancellation when the tool timeout expires.
type ToolFuncWithContext func(ctx context.Context, args map[string]any) (any, error)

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
	FuncCtx     ToolFuncWithContext
	Params      map[string]ToolParam

	// Timeout overrides the default registry tool timeout when > 0
	// (e.g. 120s for heavy heap snapshots).
	Timeout time.Duration

	// Mutating marks tools that change runtime state, affect business data, or
	// issue non-safe HTTP requests to the host app. They are hidden from the
	// LLM and refused by ExecuteTool unless DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true.
	Mutating bool
}

// allowMutating mirrors AgentConfig.AllowMutatingTools for the global registry.
var allowMutating atomic.Bool

// toolTimeoutOverride stores an explicit default tool timeout in nanoseconds
// when configured via SetToolTimeout / NewDebugEngine (0 = read env or 30s).
var toolTimeoutOverride atomic.Int64

// toolWorkerSem bounds total concurrent/stuck tool worker goroutines so even
// un-cancellable tools cannot leak goroutines without bound.
var toolWorkerSem = make(chan struct{}, maxInflightToolWorkers)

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
	registerWithOptions(name, description, params, fn, nil, false, 0)
}

// RegisterToolWithContext registers a context-aware read-only debug tool in
// the global registry so it can cancel promptly on timeout.
func RegisterToolWithContext(name, description string, params map[string]ToolParam, fn ToolFuncWithContext) {
	registerWithOptions(name, description, params, nil, fn, false, 0)
}

// RegisterMutatingTool registers a tool with side effects (GC, log level,
// cache clears, non-safe HTTP to the host app). See ToolDefinition.Mutating.
func RegisterMutatingTool(name, description string, params map[string]ToolParam, fn ToolFunc) {
	registerWithOptions(name, description, params, fn, nil, true, 0)
}

func register(name, description string, params map[string]ToolParam, fn ToolFunc, mutating bool) {
	registerWithOptions(name, description, params, fn, nil, mutating, 0)
}

func registerWithOptions(name, description string, params map[string]ToolParam, fn ToolFunc, fnCtx ToolFuncWithContext, mutating bool, timeout time.Duration) {
	registry.mu.Lock()
	registry.tools[name] = &ToolDefinition{
		Name:        name,
		Description: description,
		Func:        fn,
		FuncCtx:     fnCtx,
		Params:      params,
		Timeout:     timeout,
		Mutating:    mutating,
	}
	registry.version++
	registry.cachedSchemas = nil
	registry.mu.Unlock()
}

// SetToolTimeout sets the default per-tool timeout backstop (0 resets to
// DEBUG_AGENT_TOOL_TIMEOUT_SECONDS or the 30s default).
func SetToolTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	toolTimeoutOverride.Store(int64(d))
}

// DefaultToolTimeout returns the active default per-tool timeout backstop.
func DefaultToolTimeout() time.Duration {
	if ns := toolTimeoutOverride.Load(); ns > 0 {
		return time.Duration(ns)
	}
	secs := envPositiveInt(toolTimeoutEnv, defaultToolTimeoutSeconds)
	return time.Duration(secs) * time.Second
}

func effectiveToolTimeout(tool *ToolDefinition) time.Duration {
	if tool != nil && tool.Timeout > 0 {
		return tool.Timeout
	}
	return DefaultToolTimeout()
}

func formatTimeoutSeconds(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10)
	}
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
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

// isToolCallMutating reports whether a specific tool invocation has side
// effects and must run serially (registered as mutating, or an endpoint-test
// call using a non-safe HTTP method).
func isToolCallMutating(name string, args map[string]any) bool {
	registry.mu.RLock()
	tool, ok := registry.tools[name]
	registry.mu.RUnlock()
	if ok && tool.Mutating {
		return true
	}
	switch name {
	case "test_endpoint":
		method, _ := args["method"].(string)
		return !SafeHTTPMethod(method)
	case "batch_test_endpoints":
		if tests, ok := args["tests"].([]any); ok {
			for _, raw := range tests {
				if m, ok := raw.(map[string]any); ok {
					method, _ := m["method"].(string)
					if !SafeHTTPMethod(method) {
						return true
					}
				}
			}
		}
	}
	return false
}

// ExecuteTool runs a registered tool by name with the registry timeout
// backstop. Tool errors, timeouts, and panics are all returned as a structured
// {"error": ...} result so one bad or slow tool never holds up the turn or
// takes down the host process.
func ExecuteTool(name string, args map[string]any) any {
	return ExecuteToolContext(context.Background(), name, args)
}

// ExecuteToolContext runs a registered tool under parentCtx and the tool's
// effective timeout backstop.
func ExecuteToolContext(parentCtx context.Context, name string, args map[string]any) (result any) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	registry.mu.RLock()
	tool, ok := registry.tools[name]
	registry.mu.RUnlock()
	if !ok {
		return map[string]any{"error": "Unknown tool: " + name}
	}
	if tool.Mutating && !allowMutating.Load() {
		return map[string]any{"error": name + " is " + ErrMutatingDisabled}
	}

	timeout := effectiveToolTimeout(tool)
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	// Acquire a bounded worker slot so even un-cancellable stuck tools cannot
	// spawn unbounded goroutines.
	select {
	case toolWorkerSem <- struct{}{}:
	case <-ctx.Done():
		return map[string]any{
			"error": fmt.Sprintf("tool '%s' timed out after %s seconds", name, formatTimeoutSeconds(timeout)),
		}
	default:
		return map[string]any{
			"error": fmt.Sprintf("tool '%s' rejected: too many timed-out tool calls still running", name),
		}
	}

	done := make(chan any, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- map[string]any{"error": redactString(fmt.Sprintf("tool %s panicked: %v", name, r))}
			}
			<-toolWorkerSem
		}()
		var (
			res any
			err error
		)
		if tool.FuncCtx != nil {
			res, err = tool.FuncCtx(ctx, args)
		} else {
			res, err = tool.Func(args)
		}
		if err != nil {
			done <- map[string]any{"error": redactString(err.Error())}
			return
		}
		done <- redactValue(res)
	}()

	select {
	case out := <-done:
		return out
	case <-ctx.Done():
		cancel()
		if errors.Is(parentCtx.Err(), context.Canceled) {
			return map[string]any{"error": fmt.Sprintf("tool '%s' canceled", name)}
		}
		return map[string]any{
			"error": fmt.Sprintf("tool '%s' timed out after %s seconds", name, formatTimeoutSeconds(timeout)),
		}
	}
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
