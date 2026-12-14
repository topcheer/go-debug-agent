# Go Debug Agent

[![Go Reference](https://pkg.go.dev/badge/github.com/topcheer/go-debug-agent.svg)](https://pkg.go.dev/github.com/topcheer/go-debug-agent)
![Tools](https://img.shields.io/badge/tools-107-blue)
![Inspectors](https://img.shields.io/badge/inspectors-37-green)
![Go](https://img.shields.io/badge/Go-1.25%2B-00ADD8)
![go.mod](https://img.shields.io/badge/go.mod-v1.25.0-informational)

An AI-powered runtime debugging agent that embeds directly into your Go application. Add one import, configure an LLM key, and chat with your live app at `/agent` to inspect goroutines, memory, GC, database connections, Redis, GORM models, Gin routes, pprof profiles, build info, HTTP requests, locks & deadlocks, migrations, config, feature flags, endpoint coverage, connection pools, and more — **107 diagnostic tools across 37 inspectors**.

## Version Support

| Go Version | Status |
|------------|--------|
| 1.25       | Minimum supported (`go.mod` requires `1.25.0`) |
| 1.26       | Tested |

> Requires Go 1.25.0 or later (as declared in `go.mod`). No experimental features used.
>
> The scheduler gauges of `get_runtime_metrics` (`goroutines_running`, `goroutines_runnable`, `goroutines_waiting`, `goroutines_not_in_go`, `threads_total`, `goroutines_created_total`) need Go 1.26 or later; on Go 1.25 they are omitted and listed under `go.unavailable_metrics`.

## Add it with an AI coding agent

Paste the prompt below into your coding agent (Claude Code, Codex, Cursor, ggcode, Copilot, ...).
It is self-contained: the agent detects your framework, mounts the debug agent, keeps secrets in the
environment, verifies the build and reports back.

```text
Integrate the Go debug agent (module github.com/topcheer/go-debug-agent) into this repository. Full docs: https://github.com/topcheer/go-debug-agent#quick-start

Steps:
1. Find where the HTTP server, mux or router is created (net/http, gin, echo, chi, fiber ...) and the port the app listens on.
2. Add the latest release: go get github.com/topcheer/go-debug-agent
3. Mount the agent under /agent. It is a standard http.Handler: with net/http use http.Handle("/agent/", agent.Middleware(nil)); with another router mount that handler on the /agent prefix.
4. Recommended: wrap request handling with end := agent.BeginRequest(r.Method, r.URL.Path, clientIP) and defer end(status) so in-flight and slow requests are visible.
5. Document the environment variables in the README or .env.example without values: LLM_API_KEY (required), LLM_BASE_URL (optional, any OpenAI-compatible endpoint), LLM_MODEL (optional), DEBUG_AGENT_RUNTIME_TOGGLE and DEBUG_AGENT_ENABLED_FILE (optional, the runtime on/off switch - only if I ask for it).
Constraints:
- Configuration comes from environment variables only. Never hard-code keys and never commit secrets.
- Do not change application behaviour, existing routes or middleware order beyond mounting the agent.
- The agent has no authentication by default; that is only acceptable on localhost. Document DEBUG_AGENT_API_KEY (required on the UI and every /agent/api/* route) and DEBUG_AGENT_ENABLED=false for any reachable environment and do not weaken either.
- Leave DEBUG_AGENT_ALLOW_MUTATING_TOOLS off: troubleshooting stays read-only unless I opt in.
- Leave the runtime switch alone unless I ask for it: DEBUG_AGENT_RUNTIME_TOGGLE opts into the switch (debugagent.SetEnabled(false) from the application, or a switch file at DEBUG_AGENT_ENABLED_FILE). The switch has no HTTP endpoint - do not add one.
Finish by running the project's build and tests, then report: the files you changed, the environment variables I must set (names only), and the chat UI URL.
```

## Quick Start

### 1. Install

```bash
go get github.com/topcheer/go-debug-agent
```

### 2. Integrate

```go
package main

import (
    "net/http"
    agent "github.com/topcheer/go-debug-agent"
)

func main() {
    // One line to integrate
    http.Handle("/agent/", agent.Middleware(nil))
    http.ListenAndServe(":8080", nil)
}
```

### 3. Configure LLM

```bash
export LLM_API_KEY=your-key
export LLM_BASE_URL=https://open.bigmodel.cn/api/coding/paas/v4  # default
export LLM_MODEL=glm-5.2                                          # default
```

Supports any OpenAI-compatible endpoint.

### 4. Run and open

```
http://localhost:8080/agent
```

## Features

- **Streaming AI responses** with stop-generating support (Stop button / Esc, 15s SSE heartbeat, server-side disconnect cancellation with paired tool history) and real-time tool call badges (pending / success / error, collapsing into `+N` beyond two rows)
- **Context compression** — automatically summarizes old conversation when token limit is approached
- **Dark-themed chat UI** with full markdown rendering (tables, code blocks with built-in JSON/SQL/shell/log syntax highlighting, lists) and responsive mobile layout (safe areas, keyboard scroll, 44×44 touch targets)
- **Max tool rounds** (25) with forced final summary when limit is reached
- **107 diagnostic tools** across **37 inspectors** (103 read-only by default; mutating tools need `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`)
- **Runtime deep-dives** — allocation profile by call site, curated `runtime/metrics` with GC tuning (GOGC, GOMEMLIMIT, cgroup memory limit), and goroutines new, finished or still blocked between two calls
- **Configuration visibility** — registered configuration sources, the CORS policy in effect and every registered route in one list
- **Flight recorder** — process metrics (memory, CPU, GC, requests, errors) sampled every 10 s for the last 2 hours, with trend detection
- Zero external dependencies (no Datadog, no Grafana, no APM)

## Inspectors & Tools (107)

### Runtime Inspector
| Tool | Description |
|------|-------------|
| `get_memory_stats` | Go runtime memory statistics: heap, stack, GC |
| `get_alloc_stats` | Memory allocation stats: mallocs, frees, total alloc bytes |
| `get_alloc_profile` | Where the process allocates: sites (function, file, line) with the most bytes since the process started (sampled heap profile; no window in Go) |
| `get_mem_stats` | Detailed runtime.MemStats: HeapAlloc, HeapSys, NumGC, PauseNs |
| `trigger_gc` | Force GC with before/after comparison *(mutating: hidden unless `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`)* |
| `get_runtime_info` | Go version, CPU cores, GOMAXPROCS |
| `get_runtime_metrics` | Curated runtime/metrics under stable keys (scheduler, GC heap goal and cycles, allocation, resident memory) plus go.gc_tuning: GOGC, GOMEMLIMIT and the cgroup memory limit |
| `get_gc_stats` | GC since start: collection_count, pause_total_ms, heap_size_bytes, last_gc (plus Go's num_gc and pause_total) |
| `get_cpu_profile` | Sample goroutine profile for a short duration |

### Goroutine Inspector
| Tool | Description |
|------|-------------|
| `get_goroutine_count` | Current number of goroutines |
| `get_goroutine_stacks` | Goroutine stack traces grouped by similarity |
| `get_goroutine_states` | Goroutine state distribution (running, waiting, sleeping) |
| `get_goroutine_dump` | Full goroutine dump with stack traces |
| `diff_goroutines` | Goroutines new, finished or still blocked since the previous call (by goroutine number and stack signature); the first call establishes the baseline |

### Database Inspector
| Tool | Description |
|------|-------------|
| `get_db_connections` | List database connection pools with stats |
| `get_db_stats` | Detailed DBStats: wait count/duration, max idle/open |

### Build Info Inspector
| Tool | Description |
|------|-------------|
| `get_module_deps` | List module dependencies with versions |

### Network Inspector
| Tool | Description |
|------|-------------|
| `get_dns_info` | DNS resolver configuration (nameservers, search domains, ndots) and a timed lookup of a hostname; performs a DNS lookup only, no connection |
| `get_network_stats` | Get network-related info: local addresses, hostname, active goroutines, connection overview |
| `get_tcp_connection_states` | TCP sockets of the host by state (ESTABLISHED, CLOSE_WAIT, TIME_WAIT, ...) and the busiest remote endpoints; CLOSE_WAIT growth signals a connection leak |

### HTTP Tracker Inspector
| Tool | Description |
|------|-------------|
| `get_recent_requests` | HTTP request ring buffer |
| `get_active_requests` | HTTP requests in flight right now, oldest first, with age; only requests wrapped with BeginRequest are tracked. Long-lived entries point at stuck handlers or slow downstream calls |
| `get_slow_requests` | Slowest requests by duration |
| `get_error_requests` | Error requests (4xx/5xx) |
| `get_request_stats` | P50/P95/P99 latency, error rate |

The tracker only sees requests your app reports. Wrap handlers with `BeginRequest` (tracks the
request while it runs, then records it with its real duration) or call `RecordHTTPRequest` yourself:

```go
end := debugagent.BeginRequest(r.Method, r.URL.Path, debugagent.ClientIP(r.RemoteAddr, r))
defer end(status) // status = the response code you are about to write
```

### System Inspector
| Tool | Description |
|------|-------------|
| `get_process_info` | PID, memory limits, container detection |
| `get_system_info` | Hostname, CPU, disk |
| `get_disk_usage` | Disk usage for working directory (total, free, used %); `available: false` with a `reason` when the filesystem cannot be queried |
| `get_environment_variables` | Environment variables (secrets redacted as `[REDACTED]`) |

### Redis Inspector
| Tool | Description |
|------|-------------|
| `get_redis_info` | Redis server info: memory, clients, persistence |

| `get_redis_latency` | Measure Redis PING latency (min/avg/max) over 10 samples for all registered clients |
| `get_redis_pool_stats` | Get connection pool stats for all registered Redis clients (Hits, Misses, Timeouts, TotalConns, IdleConns, StaleConns) |

### HTTP Router Routes Inspector (Gin / Chi / Echo)
| Tool | Description |
|------|-------------|
| `get_gin_routes` | List all registered Gin routes with handlers and groups |

| `get_chi_routes` | List all registered Chi routes (pattern, methods) from registered chi.Router instances |
| `get_echo_routes` | List all registered Echo routes (method, path, name) from registered echo.Echo instances |
| `get_routes` | All registered routes in one list across frameworks (gin, echo, chi, net/http via `RegisterRoutes`): framework, path, methods, handler name |

### GORM Inspector
| Tool | Description |
|------|-------------|
| `get_gorm_models` | List registered GORM models, table names, field counts |

| `get_gorm_stats` | List registered GORM databases with connection pool stats (open, idle, in-use, max connections, wait count) |

### pprof Inspector
| Tool | Description |
|------|-------------|

### Context Inspector
| Tool | Description |
|------|-------------|
| `get_context_tree` | Active context.Context tree with cancellation status |

### Logging Inspector
| Tool | Description |
|------|-------------|
| `get_log_buffer` | Most recent log entries, newest first, filtered by lowest level, source, text and age (default 20, max 200) |
| `get_log_level` | Current log level for all registered loggers (slog, zap, zerolog) |
| `set_log_level` | Dynamically set the log level for a registered logger *(mutating: hidden unless `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`)* |
| `register_logger` | Register a logger for runtime inspection *(mutating: hidden unless `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`)* |

### Cache Inspector
| Tool | Description |
|------|-------------|
| `get_cache_stats` | Stats for registered caches (hit rate, miss count, key count) |
| `get_cache_keys` | List keys in a registered cache with optional prefix filter |
| `clear_cache` | Clear all entries from a registered cache *(mutating: hidden unless `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`)* |

### Outbound HTTP Inspector
| Tool | Description |
|------|-------------|
| `get_http_client_config` | Effective defaults of the runtime's default outbound HTTP client (timeouts, keep-alive, pool sizes, proxy, redirects, TLS) with warnings for missing timeouts; no network I/O |
| `get_http_transport_stats` | http.Transport pool settings and request stats; live idle-connection counts are `null` with a `note` (net/http exposes no public concurrency-safe API for them) |
| `get_outbound_summary` | Aggregated outbound HTTP call stats (total, avg latency, error rate, top hosts) |

### File Descriptor Inspector
| Tool | Description |
|------|-------------|
| `get_fd_count` | Current number of open file descriptors |
| `get_fd_limit` | File descriptor soft and hard limits (RLIMIT_NOFILE); `available: false` with a `reason` on platforms without rlimits |

### Metrics Inspector
| Tool | Description |
|------|-------------|
| `get_registered_metrics` | List all registered Prometheus metrics (name, type, help, sample count) |
| `get_metric_value` | Get current value of a specific metric by name |

### Wait Groups Inspector
| Tool | Description |
|------|-------------|
| `get_wait_groups` | List registered sync.WaitGroup states (counter, waiter count) |

### Locks & Deadlock Inspector
| Tool | Description |
|------|-------------|
| `get_block_profile` | Goroutine blocking profile from pprof: where goroutines block on channels, mutexes and WaitGroups |
| `get_lock_contention` | Mutex/RWMutex contention stats from pprof mutex profile |
| `detect_deadlock` | Heuristic deadlock analysis from goroutine stacks: detection, deadlock_detected, waiting_threads, cycle_count, risk_level, recommendation (plus Go's blocked_on_* and findings) |
| `get_mutex_holders` | List which goroutines hold which registered mutexes |

| `get_mutex_profile` | Get mutex contention profile (rate, sample count, top stack frames). Use runtime.SetMutexProfileRate to enable. |
| `get_threadcreate_profile` | Get OS thread creation profile (shows where new OS threads are being created) |

### Migration Inspector
| Tool | Description |
|------|-------------|
| `get_migration_status` | Current schema version, applied count, last migration |
| `get_pending_migrations` | Migrations not yet applied (version, description) |
| `get_migration_history` | Applied migration history (version, applied_at, duration) |

### Resource Limits Inspector
Answers "is this process starved?" - the first thing to check for latency in Kubernetes.

| Tool | Description |
|------|-------------|
| `get_resource_limits` | CPU/memory/pids limits of this process's cgroup (container quota), CPU throttling, OOM kills, pressure stall info and the open-files rlimit, with headroom warnings |

Companion tool: `get_tcp_connection_states` (see Network Inspector) reports the host's TCP
sockets by state and flags `CLOSE_WAIT` build-up.

### Configuration Inspector
| Tool | Description |
|------|-------------|
| `get_config_snapshot` | All registered config values (secrets redacted as `[REDACTED]`) |
| `get_env_vars` | Process environment variables with prefix filter |
| `get_config_diff` | Compare registered defaults vs actual values |
| `get_config_sources` | Where each key of each registered config comes from (env, file, default, override), from `RegisterConfigSources` |

### Feature Flags Inspector
| Tool | Description |
|------|-------------|
| `get_feature_flags` | List all registered feature flags with current state |
| `evaluate_flag` | Evaluate a specific flag for a context/user |

### Endpoint Testing Inspector
| Tool | Description |
|------|-------------|
| `test_endpoint` | Make an HTTP request to own app, return full response |
| `batch_test_endpoints` | Test multiple endpoints in one call |
| `get_endpoint_coverage` | Compare registered routes vs tested endpoints |

### Connection Pool Inspector
| Tool | Description |
|------|-------------|
| `get_pool_details` | Detailed DB pool stats (MaxOpen, InUse, Idle, WaitCount) |
| `detect_pool_leaks` | Heuristic leak detection (high wait ratio, saturation) |
| `get_pool_wait_stats` | Connection acquire wait stats (avg, P95, max, timeout) |

### CPU Profiler Inspector
| Tool | Description |
|------|-------------|
| `start_cpu_profile` | Start sampling the CPU use of the whole process and return at once (status, active, duration_seconds default 10, started_at) |
| `stop_cpu_profile` | Stop the running CPU profile or read the last one (status stopped/completed/not_running, elapsed_seconds, total_samples, top_functions) |
| `get_top_functions` | Top functions of the last CPU profile sorted by total, self, samples or calls (limit 1-200) |

### Memory Leak Detector Inspector
| Tool | Description |
|------|-------------|
| `take_heap_snapshot` | Capture a heap snapshot for leak analysis |
| `compare_heap_snapshots` | Compare two heap snapshots to identify object growth |
| `get_leak_candidates` | Identify objects likely to be memory leaks |

### Deployment/Build Info Inspector
| Tool | Description |
|------|-------------|
| `get_build_info` | Go version, module path/version, VCS revision (git SHA), VCS time, VCS modified, compiler, CGO |
| `get_deployment_info` | Deployment environment, container, and orchestration metadata |
| `get_runtime_version` | Runtime version, compiler, and platform details |

### Snapshot & Diff Inspector
| Tool | Description |
|------|-------------|
| `take_snapshot` | Capture a runtime state snapshot |
| `compare_snapshots` | Compare two snapshots to identify state changes |
| `list_snapshots` | List all saved snapshots with timestamps |

### Service Registry Inspector
| Tool | Description |
|------|-------------|
| `get_registered_services` | List all registered application services |
| `get_service_dependencies` | Map service-to-service dependency graph |

### Error Inspector
| Tool | Description |
|------|-------------|
| `get_error_patterns` | Group similar errors by message pattern and show count and first/last occurrence |
| `get_error_stats` | Get error statistics: total errors, error rate (errors per minute), top error types |
| `get_recent_errors` | Get recent unhandled errors and panics captured by the agent (timestamp, message, stack trace, goroutine). Ring buffer max 50. |

### Health Inspector
| Tool | Description |
|------|-------------|
| `get_health_detail` | Deep dive into a specific health check component with full details |
| `get_health_status` | Get aggregated health status from all registered health checks (each check: name, status UP/DOWN, details) |
| `run_health_check` | Execute a specific health check on demand and return the result |

### Scheduler Inspector
| Tool | Description |
|------|-------------|
| `get_job_history` | Runs of scheduled jobs: counts, avg duration, last run/status/error and newest history (`job_name` optional; `limit` default 50) |
| `get_scheduled_jobs` | List all registered scheduled/cron jobs (name, schedule expression, next run time, last run, last error) |

### Security Inspector
| Tool | Description |
|------|-------------|
| `get_active_sessions` | List active user sessions from registered session stores (hashed session ID, user ID, creation time, last access, IP) |
| `get_auth_config` | List all registered auth middleware configs (JWT secret presence, OAuth providers, session settings, API key headers) |
| `get_password_policy` | Show configured password requirements (min length, complexity rules, expiry) from registered auth configs |
| `get_cors_config` | CORS policy in effect: allowed origins, methods, headers, credentials, max age and where it was read from (`RegisterCorsConfig`; else the agent's own) |

### WebSocket Inspector
| Tool | Description |
|------|-------------|
| `get_ws_connections` | List active WebSocket connections (session ID, remote address, connected since, messages sent/received) |
| `get_ws_rooms` | List WebSocket rooms/channels with subscriber counts (for pub/sub patterns) |
| `get_ws_stats` | Get WebSocket statistics (total connections, active, messages sent, messages received, avg message size) |

### Metric History Inspector (flight recorder)

The agent samples its own process every `DEBUG_AGENT_METRICS_INTERVAL_SECONDS`
(default 10 s) and keeps the last 720 samples (2 hours at the default), so the
model can answer "is it growing", "when did it start" and "is it getting worse"
instead of only "how is it right now". Sampling only observes: one goroutine, a
fixed-size buffer, and a failed sample is dropped.

| Tool | Description |
|------|-------------|
| `get_metric_trends` | Trends of every sampled metric over a window (default 10 min): current, min, max, average, change percent and `rising` / `falling` / `flat` (10% threshold), most changed first. Start here |
| `get_metric_history` | Time series of one metric over a window (`metric`, `last_minutes`, `max_points`): points oldest first, averaged into at most 300 buckets, with a summary and trend |

| Metric | Kind | Meaning |
|--------|------|---------|
| `rss_bytes`, `heap_used_bytes` | gauge | Resident set size (Linux) and bytes of allocated heap objects |
| `cpu_percent` | per interval | CPU time as a percent of one core (100 = one full core; can exceed 100) |
| `thread_count`, `open_fds`, `goroutines` | gauge | OS threads and file descriptors (Linux), live goroutines |
| `active_requests` | gauge | Requests in flight (only those wrapped with `BeginRequest`) |
| `request_rate`, `request_latency_ms` | per interval | Requests recorded by the tracker per second, and their average duration |
| `response_4xx_rate`, `response_5xx_rate`, `error_rate` | per interval | 4xx / 5xx responses and captured errors per second |
| `gc_pause_ms`, `gc_count` | per interval / gauge | Stop-the-world pause time in the interval; GC cycles completed since mount |

A metric the platform cannot provide is reported as `null` and listed under
`unavailable_metrics`; a window with fewer than three samples says so instead of
presenting a two-point trend, and for the first two minutes after mount both
tools warn that start-up effects can dominate the trend. `DEBUG_AGENT_METRICS_INTERVAL_SECONDS=0` turns the
recorder off (both tools then answer with a `disabled` message).

## Custom Tools

```go
import agent "github.com/topcheer/go-debug-agent"

agent.RegisterTool("check_redis", "Check Redis connection", nil, func(args map[string]any) (any, error) {
    return map[string]any{"connected": true}, nil
})
```

## Configuration

| Env Var | Default | Description |
|---------|---------|-------------|
| `LLM_BASE_URL` | `https://open.bigmodel.cn/api/coding/paas/v4` | LLM endpoint |
| `LLM_API_KEY` | (required) | API key |
| `LLM_MODEL` | `glm-5.2` | Model name |
| `LLM_MAX_TOOL_ROUNDS` | `25` | Max tool-calling rounds |
| `LLM_CONTEXT_WINDOW_TOKENS` | `100000` | Context window size |
| `DEBUG_AGENT_ENABLED` | `true` | Set `false` to make every `/agent` route answer 404 |
| `DEBUG_AGENT_RUNTIME_TOGGLE` | `false` | Opt in to switching the agent on and off while it runs (`SetEnabled`, or a switch file) |
| `DEBUG_AGENT_ENABLED_FILE` | *(empty)* | With the toggle on: a file polled once a second whose content (`true`/`false`) is the agent's on/off state |
| `DEBUG_AGENT_BASE_PATH` | `/agent` | Mount path |
| `DEBUG_AGENT_API_KEY` | *(empty = no auth)* | When set, the UI and all `/agent/api/*` require this key |
| `DEBUG_AGENT_CORS_ORIGIN` | `*` | `Access-Control-Allow-Origin`; with an API key set, `*` means same-origin only |
| `DEBUG_AGENT_MAX_SESSIONS` | `200` | In-memory session cap (least-recently-active evicted first) |
| `DEBUG_AGENT_SESSION_TTL_SECONDS` | `3600` | Drop a session's history after this much inactivity |
| `DEBUG_AGENT_MAX_HISTORY` | `100` | Stored messages per session (oldest whole rounds dropped) |
| `DEBUG_AGENT_MAX_BODY_BYTES` | `1048576` | Request body limit for POST endpoints (413 beyond) |
| `DEBUG_AGENT_RATE_LIMIT` | `60` | `POST /agent/api/chat` requests per client IP per minute (429 beyond) |
| `DEBUG_AGENT_TRUSTED_PROXIES` | *(empty)* | Comma-separated extra proxy IPs or CIDR prefixes whose `X-Forwarded-For` header is trusted (in addition to loopback and private networks). Required when deployed behind a public reverse proxy, otherwise all clients share one rate-limit bucket |
| `DEBUG_AGENT_ALLOW_MUTATING_TOOLS` | `false` | Opt in to tools with side effects: `trigger_gc`, `set_log_level`, `register_logger`, `clear_cache`, and non-GET/HEAD/OPTIONS requests through `test_endpoint` / `batch_test_endpoints` |
| `DEBUG_AGENT_ENDPOINT_ALLOWED_HOSTS` | *(empty)* | Comma-separated extra hosts `test_endpoint` / `batch_test_endpoints` may target (exact host match, case-insensitive). Loopback is always allowed |
| `DEBUG_AGENT_TOOL_TIMEOUT_SECONDS` | `30` | Default per-tool execution timeout backstop in seconds (timed-out calls return `{"error": "tool '<name>' timed out after <N> seconds"}`; heavy tools such as `take_heap_snapshot` declare a 120 s limit) |
| `DEBUG_AGENT_TOOL_RESULT_MAX_CHARS` | `12000` | Character budget for a tool result written into the conversation (clamped to `1000`–`100000`). Results within budget are sent unchanged; larger ones are trimmed by shape (see [Tool result budget](#tool-result-budget)) |
| `DEBUG_AGENT_METRICS_INTERVAL_SECONDS` | `10` | Seconds between flight-recorder samples (720 kept = 2 h at the default); `0` disables metric history |

### Troubleshooting is read-only by default

Only read-only tools are offered to the model. Mutating tools are hidden from the
tool list and refused with a `disabled` error until `DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true`.
Endpoint testing still works for `GET`/`HEAD`/`OPTIONS` and only ever targets
loopback hosts or hosts explicitly listed in `DEBUG_AGENT_ENDPOINT_ALLOWED_HOSTS`
(including across redirects). Every tool result and error is recursively
redacted before reaching the LLM using the uniform `[REDACTED]` marker (and
`get_active_sessions` replaces raw session IDs with their 8-character SHA-256
prefix); redaction cannot be disabled. Starting without `DEBUG_AGENT_API_KEY` logs a
one-line warning to stderr; it does not change behaviour.

> **Upgrade note (breaking):** before this change the mutating tools above were
available by default. After upgrading they are hidden from the model and refused
with a `disabled` error; calls with `POST`/`PUT`/`PATCH`/`DELETE` through the
endpoint-testing tools are refused in the same way. Set
`DEBUG_AGENT_ALLOW_MUTATING_TOOLS=true` to restore the previous behaviour.

### Switching the agent on and off at runtime

`DEBUG_AGENT_ENABLED` is read once, at start-up. To switch a running process, opt in explicitly:

```bash
export DEBUG_AGENT_RUNTIME_TOGGLE=true
export DEBUG_AGENT_ENABLED_FILE=/etc/myapp/debug-agent.enabled   # optional
```

With the opt-in the agent has a process-wide on/off gate with two sources:

- **Switch file** - polled once a second. Content is `true`/`false` (also `1`/`0`,
  `yes`/`no`, `on`/`off`, `enabled`/`disabled`); a missing or unparsable file keeps the
  last state. The file also decides the initial state, so create it with `false` before
  starting to start switched off. In a container, mount it from a ConfigMap or run
  `kubectl exec <pod> -- sh -c 'echo false > /etc/myapp/debug-agent.enabled'`.
- **From the application** - `debugagent.SetEnabled(false)` / `debugagent.Enabled()`.
  `SetEnabled` reports whether it had an effect; the result stays until the file content
  changes. Use it to wire the switch to your own admin UI or config centre - authentication
  is then the host's job.

While the agent is switched off every `/agent` route answers 404 - before CORS, auth and
rate limiting, so nothing of the agent is visible - and the flight recorder pauses (its
history is kept for when the agent is switched back on). A request that already passed the
gate, such as a streaming answer, finishes. Sessions, history and the ring buffers are kept.

`DEBUG_AGENT_ENABLED=false` stays a hard-off: nothing is created and `SetEnabled(true)`
returns `false`. Without `DEBUG_AGENT_RUNTIME_TOGGLE` the switch is inert as well
(`SetEnabled` returns `false` and changes nothing). There is deliberately no HTTP endpoint
for the switch: a switched-off agent must offer nothing to probe.

### Security in production

By default the agent has **no authentication** and allows any origin — fine on a
developer laptop, not on a reachable port. Before exposing it:

```bash
export DEBUG_AGENT_API_KEY=$(openssl rand -hex 32)   # required on every agent route
export DEBUG_AGENT_ENABLED=false                     # or switch it off entirely in prod
```

With a key set, present it as `Authorization: Bearer <key>`, `X-API-Key: <key>`,
or open the UI as `/agent?api_key=<key>` (the page then sends it as a Bearer
header). CORS becomes same-origin only unless `DEBUG_AGENT_CORS_ORIGIN` names an
explicit origin. `POST /api/chat` is rate-limited per client IP resolved via
`ClientIP(r.RemoteAddr, r)`: `X-Forwarded-For` is only honoured when the direct
peer is loopback, private-network, or listed in `DEBUG_AGENT_TRUSTED_PROXIES`
(walked right-to-left, skipping trusted proxies; `X-Real-IP` and other headers
are ignored). When deploying behind a public reverse proxy (CDN, cloud load
balancer, etc.), you must add the proxy's IP or CIDR range to
`DEBUG_AGENT_TRUSTED_PROXIES`, otherwise every client is counted as the proxy's
address and shares a single rate-limit quota.

### Tool timeouts and concurrency

Every tool execution runs under a registry-wide timeout backstop
(`DEBUG_AGENT_TOOL_TIMEOUT_SECONDS`, default `30` s; `take_heap_snapshot`
declares a `120` s limit). When a tool exceeds its limit it returns
`{"error": "tool '<name>' timed out after <N> seconds"}` without holding up the
conversation turn.

- **Per-tool I/O and callback limits**: `get_dns_info` 5 s; `test_endpoint` 5 s
  connect / 10 s read; `batch_test_endpoints` max 20 tests and 25 s total budget;
  `get_redis_info` 5 s; `get_redis_latency` 2 s per PING and 10 s total budget;
  `get_health_status` / `get_health_detail` / `run_health_check` and migration
  status callbacks 5 s each; `get_tcp_connection_states` netstat 2 s;
  `trigger_gc` 10 s cooldown.
- **Clamped parameters**: `get_cpu_profile` `duration_seconds` is clamped to
  `1–10` (default `3`); `start_cpu_profile` `duration_seconds` is clamped to
  `1–120` (default `10`); `get_redis_latency` `samples` is clamped to `1–50`
  (default `10`); `batch_test_endpoints` caps batches at `20` items.
- **Concurrency**: when the model requests multiple tool calls in one turn,
  contiguous read-only calls run concurrently (max `4` in flight) and results
  are returned in exact call order; mutating calls run serially.

### Tool result budget

Every tool result is serialized, redacted, and measured in **characters** (not
bytes) against `DEBUG_AGENT_TOOL_RESULT_MAX_CHARS` (default `12000`, clamped to
`1000`–`100000`; unset or invalid falls back to `12000`).

- **Within budget the result is sent unchanged** - no keys are added, so a 2 KB
  list of 60 short items stays complete.
- **Over budget** the result is trimmed by shape, never cut at a byte offset, so
  the model always receives valid JSON. Rounds are tried in order with array keep
  size `20`, `10`, `5`, `2`; each round restarts from the original result and the
  first round that fits wins. Within a round, recursively at every level:
  an array with more than `50` items keeps its first K items and its containing
  object gains a sibling `<field>_truncated` key with the omitted count; a string
  value longer than `2000` characters keeps its first `2000` characters followed
  by `… [truncated, total N chars]`; any object or array at level `7` or deeper
  (the top level is `1`) becomes `[object, depth limit]`.
- **Top level after trimming**: an object gains `"truncated": true`; an array
  becomes `{"items": [...], "items_truncated": N, "truncated": true}`; a string
  becomes `{"result": "first 2000 chars… [truncated, total N chars]",
  "truncated": true}`. Numbers, booleans and null never exceed the budget.
- **Fallback**: if even the keep-`2` round exceeds the budget, the result becomes
  `{"error": "result too large", "chars": N, "preview": "..."}` where the
  preview is the first `2000` characters (or `budget − 400` when the budget is
  below `2400`) of the original followed by `…`. Half a JSON document is never
  emitted.
- Tools' own `truncated` / `<field>_truncated` keys are kept as-is when nothing
  was trimmed; after trimming the formatter's values win.

## Run the Demo

The demo uses **Gin** + **GORM/SQLite** + **Redis**. Start Redis with Docker Compose first:

### Docker Compose

```yaml
# docker-compose.yml
services:
  redis:
    image: redis:7-alpine
    ports:
      - "6379:6379"
    command: redis-server --save 60 1 --loglevel warning
```

```bash
docker compose up -d
```

### Start the app

```bash
export LLM_API_KEY=your-key
cd demo && go run main.go
# Open http://localhost:8080/agent
```

## Built With

[![ggcode](https://img.shields.io/badge/built%20with-ggcode-blue)](https://github.com/topcheer/ggcode)

This project was built using [ggcode](https://github.com/topcheer/ggcode) — an AI coding assistant for terminal-based development.

## License

MIT
