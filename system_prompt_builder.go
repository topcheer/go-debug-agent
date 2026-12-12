package debugagent

import (
	"sort"
	"strings"
	"sync"
)

type categoryRule struct {
	keyword  string
	category string
}

// Ordered rules ensure deterministic category assignment even when a tool name
// matches multiple keywords (unlike iterating a Go map).
var categoryRules = []categoryRule{
	// Memory & GC
	{"memory", "Memory & GC"},
	{"heap", "Memory & GC"},
	{"gc", "Memory & GC"},
	{"alloc", "Memory & GC"},
	{"mem", "Memory & GC"},
	{"leak", "Memory & GC"},
	{"snapshots", "Memory & Snapshots"},
	{"snapshot", "Memory & Snapshots"},
	{"compare", "Memory & Snapshots"},
	// Goroutines & Threads
	{"goroutine", "Goroutines"},
	{"go", "Goroutines"},
	{"thread", "Goroutines"},
	{"lock", "Locks & Mutex"},
	{"mutex", "Locks & Mutex"},
	{"contention", "Locks & Mutex"},
	{"deadlock", "Locks & Mutex"},
	{"sync", "Locks & Mutex"},
	{"waitgroup", "Locks & Mutex"},
	// Process & Runtime
	{"process", "Process Info"},
	{"runtime", "Runtime Info"},
	{"system", "System Info"},
	{"resource", "System Info"},
	{"cpu", "System Info"},
	{"disk", "System Info"},
	{"uptime", "System Info"},
	{"pprof", "Profiling"},
	{"profile", "Profiling"},
	{"start", "Profiling"},
	{"stop", "Profiling"},
	{"top", "Profiling"},
	// Framework
	{"routes", "Framework"},
	{"gin", "Framework"},
	{"echo", "Framework"},
	{"mux", "Framework"},
	{"chi", "Framework"},
	// HTTP
	{"recent", "HTTP Requests"},
	{"slow", "HTTP Requests"},
	{"request", "HTTP Requests"},
	{"http", "HTTP Requests"},
	{"outbound", "HTTP Requests"},
	{"client", "HTTP Requests"},
	// Database
	{"db", "Database"},
	{"gorm", "Database"},
	{"sql", "Database"},
	{"migration", "Database Migration"},
	{"pending", "Database Migration"},
	// Network
	{"network", "Network"},
	{"dns", "Network"},
	{"tcp", "Network"},
	{"conn", "Network"},
	{"websocket", "WebSocket"},
	{"ws", "WebSocket"},
	// Module & Build
	{"module", "Module Info"},
	{"build", "Build & Deployment"},
	{"deployment", "Build & Deployment"},
	{"version", "Build & Deployment"},
	// Configuration
	{"config", "Configuration"},
	{"env", "Configuration"},
	{"environment", "Configuration"},
	// Cache
	{"cache", "Cache"},
	{"redis", "Redis"},
	// Health & Security
	{"health", "Health Checks"},
	{"security", "Security"},
	{"auth", "Security"},
	{"cors", "Security"},
	// Error Tracking
	{"error", "Error Tracking"},
	{"warning", "Error Tracking"},
	// Feature Flags
	{"feature", "Feature Flags"},
	{"flag", "Feature Flags"},
	{"evaluate", "Feature Flags"},
	// Endpoint Testing
	{"test", "Endpoint Testing"},
	{"batch", "Endpoint Testing"},
	{"endpoint", "Endpoint Testing"},
	{"coverage", "Endpoint Testing"},
	// Connection Pool
	{"pool", "Connection Pool"},
	// File Descriptors
	{"fd", "File Descriptors"},
	{"handle", "File Descriptors"},
	{"open", "File Descriptors"},
	// Metrics
	{"metric", "Metrics"},
	{"counter", "Metrics"},
	{"gauge", "Metrics"},
	// Service Registry
	{"registered", "Service Registry"},
	{"service", "Service Registry"},
	{"registry", "Service Registry"},
	{"dependencies", "Service Registry"},
	// Context
	{"context", "Context & Lifecycle"},
	{"scheduler", "Scheduler"},
	// Logging
	{"log", "Logging"},
}

var (
	promptCacheMu             sync.RWMutex
	cachedSystemPrompt        string
	cachedPromptValid         bool
	cachedPromptVersion       uint64
	cachedPromptAllowMutating bool
)

// SystemPromptBuilder generates the system prompt from registered tool categories
// and caches the result until the registry or mutating-tools toggle changes.
type SystemPromptBuilder struct{}

func NewSystemPromptBuilder() *SystemPromptBuilder {
	return &SystemPromptBuilder{}
}

func (b *SystemPromptBuilder) Build() string {
	ver, allowMut := registryRevision()

	promptCacheMu.RLock()
	if cachedPromptValid &&
		cachedPromptVersion == ver &&
		cachedPromptAllowMutating == allowMut {
		prompt := cachedSystemPrompt
		promptCacheMu.RUnlock()
		return prompt
	}
	promptCacheMu.RUnlock()

	promptCacheMu.Lock()
	defer promptCacheMu.Unlock()

	ver, allowMut = registryRevision()
	if cachedPromptValid &&
		cachedPromptVersion == ver &&
		cachedPromptAllowMutating == allowMut {
		return cachedSystemPrompt
	}

	categories := b.activeCategories()

	var sb strings.Builder
	sb.WriteString("You are an expert Go runtime debugging assistant.\n")
	sb.WriteString("You are running INSIDE the developer's Go application and have direct access\n")
	sb.WriteString("to its runtime state through diagnostic tools.\n\n")
	sb.WriteString("## Your Capabilities\n")
	sb.WriteString("You can inspect the live application using the diagnostic tools attached to each request\n")
	sb.WriteString("(see the tool definitions for full tool names, descriptions, and parameters).\n")
	sb.WriteString("Available diagnostic categories:\n")
	for _, category := range categories {
		sb.WriteString("- ")
		sb.WriteString(category)
		sb.WriteString("\n")
	}
	sb.WriteString("\n")

	sb.WriteString("## Workflow\n")
	sb.WriteString("1. Understand the developer's problem description\n")
	sb.WriteString("2. Proactively call the most relevant tools to gather diagnostic data\n")
	sb.WriteString("3. Analyze the collected data to identify root causes\n")
	sb.WriteString("4. Provide clear, actionable solutions with data evidence\n\n")
	sb.WriteString("## Guidelines\n")
	sb.WriteString("- Be proactive: gather data with tools before answering\n")
	sb.WriteString("- Always present data in a readable format (tables, bullet points)\n")
	sb.WriteString("- Respond in the same language the developer uses\n")
	sb.WriteString("- When you find a problem, explain the root cause and give concrete fix suggestions\n")
	sb.WriteString("- You can call multiple tools in parallel if they are independent\n")

	prompt := sb.String()
	cachedSystemPrompt = prompt
	cachedPromptValid = true
	cachedPromptVersion = ver
	cachedPromptAllowMutating = allowMut
	return prompt
}

func (b *SystemPromptBuilder) activeCategories() []string {
	seen := map[string]struct{}{}
	for _, schema := range AllSchemas() {
		fn, _ := schema["function"].(map[string]any)
		name, _ := fn["name"].(string)
		seen[extractCategory(name)] = struct{}{}
	}
	categories := make([]string, 0, len(seen))
	for cat := range seen {
		categories = append(categories, cat)
	}
	sort.Strings(categories)
	return categories
}

func extractCategory(toolName string) string {
	// Remove common verb prefixes
	name := strings.TrimPrefix(toolName, "get_")
	name = strings.TrimPrefix(name, "trigger_")
	name = strings.TrimPrefix(name, "list_")
	name = strings.TrimPrefix(name, "start_")
	name = strings.TrimPrefix(name, "stop_")
	name = strings.TrimPrefix(name, "take_")
	name = strings.TrimPrefix(name, "compare_")
	name = strings.TrimPrefix(name, "test_")
	name = strings.TrimPrefix(name, "batch_")
	name = strings.TrimPrefix(name, "evaluate_")

	// Try keyword containment on the stripped name in deterministic order
	for _, rule := range categoryRules {
		if strings.Contains(name, rule.keyword) {
			return rule.category
		}
	}

	// Fallback: try on the full original tool name
	for _, rule := range categoryRules {
		if strings.Contains(toolName, rule.keyword) {
			return rule.category
		}
	}

	return "Other Tools"
}
