package debugagent

import "strconv"

// AgentConfig holds all configuration for the debug agent.
type AgentConfig struct {
	Enabled  bool
	BasePath string

	// RuntimeToggle opts into switching the agent on and off while the
	// process runs (SetEnabled, or a switch file when EnabledFile is set).
	// Off by default: DEBUG_AGENT_ENABLED=false at start-up is then a hard-off
	// for the lifetime of the process. See runtime_switch.go.
	RuntimeToggle bool

	// EnabledFile is a file whose content (true/false, 1/0, yes/no, on/off,
	// enabled/disabled) is polled once a second while RuntimeToggle is on.
	// A missing or unparsable file keeps the last state.
	EnabledFile string

	// APIKey, when non-empty, is required on every agent endpoint
	// (UI page and /api/*). Requests may present it as `Authorization: Bearer
	// <key>`, `X-API-Key: <key>`, or the `api_key` query parameter (used by
	// the chat UI when opened as /agent?api_key=...). Empty means no auth
	// (development mode) — never run that way on a reachable port.
	APIKey string `json:"-"`

	// CORSOrigin is the value for Access-Control-Allow-Origin (default "*").
	// When APIKey is set and CORSOrigin is "*", CORS headers are omitted so
	// the UI only works same-origin. Set an explicit origin to allow
	// cross-origin use with auth.
	CORSOrigin string

	// MaxSessions bounds the in-memory session table (LRU eviction by last
	// activity; 0 = unlimited). SessionTTLSeconds drops a session's history
	// after that much inactivity (0 = never).
	MaxSessions       int
	SessionTTLSeconds int

	// MaxHistoryMessages caps stored messages per session (0 = unlimited).
	// Oldest whole rounds are dropped; a tool result is never separated from
	// its assistant tool_call message.
	MaxHistoryMessages int

	// MaxBodyBytes caps request body size for POST endpoints (default 1 MiB).
	MaxBodyBytes int

	// RateLimitPerMinute limits POST /api/chat per client IP (0 = unlimited).
	RateLimitPerMinute int

	// TrustedProxies is a comma-separated list of extra proxy IP addresses or
	// CIDR prefixes (DEBUG_AGENT_TRUSTED_PROXIES) whose X-Forwarded-For header
	// is trusted in addition to loopback and private-network direct peers.
	TrustedProxies string

	// AllowMutatingTools enables tools with side effects (trigger GC, change
	// log level, clear caches, non-safe HTTP to the host app). Off by default:
	// troubleshooting is read-only unless the operator opts in.
	AllowMutatingTools bool

	// ToolTimeoutSeconds is the default per-tool execution timeout backstop
	// (DEBUG_AGENT_TOOL_TIMEOUT_SECONDS, default 30). Individual tools may
	// declare a higher limit (e.g. take_heap_snapshot at 120s).
	ToolTimeoutSeconds int

	// ToolResultMaxChars is the character budget for a tool result written into
	// the conversation (DEBUG_AGENT_TOOL_RESULT_MAX_CHARS, default 12000,
	// clamped to 1000..100000). Larger results are trimmed by shape.
	ToolResultMaxChars int

	// MetricsIntervalSeconds is the cadence of the flight recorder that feeds
	// get_metric_history / get_metric_trends (default 10; 720 samples are
	// kept, 2 hours at the default). 0 disables sampling; the tools then say so.
	MetricsIntervalSeconds int

	LLM LLMConfig
}

// LLMConfig holds LLM provider settings.
type LLMConfig struct {
	BaseURL             string
	APIKey              string `json:"-"`
	Model               string
	Temperature         float64
	MaxTokens           int
	MaxToolRounds       int
	TimeoutSeconds      int
	MaxRetries          int
	RetryBaseDelayMs    int
	RetryMaxDelayMs     int
	ContextWindowTokens int
}

// DefaultConfig returns a config populated from environment variables.
func DefaultConfig() *AgentConfig {
	return &AgentConfig{
		Enabled:                envBool("DEBUG_AGENT_ENABLED", true),
		RuntimeToggle:          envBool("DEBUG_AGENT_RUNTIME_TOGGLE", false),
		EnabledFile:            getenv("DEBUG_AGENT_ENABLED_FILE"),
		BasePath:               envOrDefault("DEBUG_AGENT_BASE_PATH", "/agent"),
		APIKey:                 getenv("DEBUG_AGENT_API_KEY"),
		CORSOrigin:             envOrDefault("DEBUG_AGENT_CORS_ORIGIN", "*"),
		MaxSessions:            envInt("DEBUG_AGENT_MAX_SESSIONS", 200),
		SessionTTLSeconds:      envInt("DEBUG_AGENT_SESSION_TTL_SECONDS", 3600),
		MaxHistoryMessages:     envInt("DEBUG_AGENT_MAX_HISTORY", 100),
		MaxBodyBytes:           envInt("DEBUG_AGENT_MAX_BODY_BYTES", 1<<20),
		RateLimitPerMinute:     envInt("DEBUG_AGENT_RATE_LIMIT", 60),
		TrustedProxies:         getenv(trustedProxiesEnv),
		AllowMutatingTools:     envBool("DEBUG_AGENT_ALLOW_MUTATING_TOOLS", false),
		ToolTimeoutSeconds:     envPositiveInt(toolTimeoutEnv, defaultToolTimeoutSeconds),
		ToolResultMaxChars:     toolResultMaxCharsFromEnv(),
		MetricsIntervalSeconds: envInt(metricsIntervalEnv, defaultMetricsInterval),
		LLM: LLMConfig{
			BaseURL:             envOrDefault("LLM_BASE_URL", "https://open.bigmodel.cn/api/coding/paas/v4"),
			APIKey:              envOrDefault("LLM_API_KEY", envOrDefault("OPENAI_API_KEY", "")),
			Model:               envOrDefault("LLM_MODEL", "glm-5.2"),
			Temperature:         0.3,
			MaxTokens:           4096,
			MaxToolRounds:       envInt("LLM_MAX_TOOL_ROUNDS", 25),
			TimeoutSeconds:      120,
			MaxRetries:          3,
			RetryBaseDelayMs:    1000,
			RetryMaxDelayMs:     30000,
			ContextWindowTokens: envInt("LLM_CONTEXT_WINDOW_TOKENS", 100000),
		},
	}
}

func envOrDefault(key, defaultVal string) string {
	val := getenv(key)
	if val == "" {
		return defaultVal
	}
	return val
}

func envInt(key string, defaultVal int) int {
	val := getenv(key)
	if val == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 {
		return defaultVal
	}
	return n
}

func envPositiveInt(key string, defaultVal int) int {
	n := envInt(key, defaultVal)
	if n <= 0 {
		return defaultVal
	}
	return n
}

func envBool(key string, defaultVal bool) bool {
	val := getenv(key)
	if val == "" {
		return defaultVal
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		return defaultVal
	}
	return b
}
