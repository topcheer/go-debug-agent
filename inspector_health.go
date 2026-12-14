package debugagent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// healthCheckTimeout bounds each individual health check callback execution.
// Overridable in tests.
var healthCheckTimeout = 5 * time.Second

// ─── Health check registry ──────────────────────────────────────────────────

// HealthCheck represents a single health check component.
type HealthCheck struct {
	Name  string
	Check func() (status string, details map[string]any)
}

var (
	healthChecks = map[string]HealthCheck{}
	healthMu     sync.RWMutex
)

// RegisterHealthCheck registers a health check that can be executed on demand.
// The check function returns a status ("UP" or "DOWN") and optional details.
func RegisterHealthCheck(name string, check func() (string, map[string]any)) {
	healthMu.Lock()
	defer healthMu.Unlock()
	healthChecks[name] = HealthCheck{Name: name, Check: check}
}

// ─── Inspector registration ─────────────────────────────────────────────────

func snapshotHealthChecks() map[string]HealthCheck {
	healthMu.RLock()
	defer healthMu.RUnlock()
	cp := make(map[string]HealthCheck, len(healthChecks))
	for k, v := range healthChecks {
		cp[k] = v
	}
	return cp
}

func registerHealthInspector() {
	RegisterToolWithContext("get_health_status", "Get aggregated health status from all registered health checks (each check: name, status UP/DOWN, details)", nil, func(ctx context.Context, args map[string]any) (any, error) {
		snap := snapshotHealthChecks()

		if len(snap) == 0 {
			return map[string]any{
				"message": "No health checks registered. Call debugagent.RegisterHealthCheck(name, check) to enable health inspection.",
				"count":   0,
			}, nil
		}

		checks := make([]map[string]any, 0, len(snap))
		overallStatus := "UP"
		upCount := 0
		downCount := 0

		for name, hc := range snap {
			entry := map[string]any{"name": name}
			status, details := executeHealthCheck(ctx, hc)
			entry["status"] = status
			if details != nil {
				entry["details"] = details
			}
			if status == "UP" {
				upCount++
			} else {
				downCount++
				overallStatus = "DEGRADED"
			}
			checks = append(checks, entry)
		}

		if downCount > 0 && upCount == 0 {
			overallStatus = "DOWN"
		}

		return map[string]any{
			"overall_status": overallStatus,
			"total_checks":   len(snap),
			"up":             upCount,
			"down":           downCount,
			"checks":         checks,
		}, nil
	})

	RegisterToolWithContext("get_health_detail", "Run one registered health check: status (UP/DOWN/DEGRADED), latency_ms, details and the time it ran.", map[string]ToolParam{
		"component_name": {Type: "string", Description: "Name of the health check component to inspect", Required: true},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		componentName, _ := args["component_name"].(string)
		if componentName == "" {
			return nil, fmtErrorf("component_name is required")
		}

		snap := snapshotHealthChecks()
		hc, ok := snap[componentName]
		if !ok {
			available := make([]string, 0, len(snap))
			for name := range snap {
				available = append(available, name)
			}
			sort.Strings(available)
			return map[string]any{
				"error":      "Health check component not found: " + componentName,
				"available":  available,
				"name":       nil,
				"status":     nil,
				"latency_ms": nil,
				"details":    nil,
				"timestamp":  nil,
			}, nil
		}

		start := time.Now()
		status, details := executeHealthCheck(ctx, hc)
		latency := time.Since(start)

		// The contract's status is UP, DOWN or DEGRADED; any other text the
		// check returned (UNKNOWN, a number, prose) stays under go.raw_status.
		var commonStatus any
		var rawStatus any
		switch strings.ToUpper(strings.TrimSpace(status)) {
		case "UP", "DOWN", "DEGRADED":
			commonStatus = strings.ToUpper(strings.TrimSpace(status))
		default:
			rawStatus = status
		}
		result := map[string]any{
			"name":       componentName,
			"status":     commonStatus,
			"details":    details,
			"latency_ms": float64(latency.Microseconds()) / 1000,
			"available":  nil,
			"error":      nil,
			"timestamp":  time.Now().Format(time.RFC3339),
			"go":         map[string]any{"raw_status": rawStatus},
		}
		return result, nil
	})

	RegisterToolWithContext("run_health_check", "Execute a specific health check on demand and return the result", map[string]ToolParam{
		"component_name": {Type: "string", Description: "Name of the health check to run (default: all)", Required: false},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		targetName, _ := args["component_name"].(string)
		snap := snapshotHealthChecks()

		if targetName != "" {
			hc, ok := snap[targetName]
			if !ok {
				return map[string]any{"error": "Unknown health check: " + targetName}, nil
			}
			status, details := executeHealthCheck(ctx, hc)
			return map[string]any{
				"component": targetName,
				"status":    status,
				"details":   details,
			}, nil
		}

		// Run all checks
		results := make([]map[string]any, 0, len(snap))
		for name, hc := range snap {
			status, details := executeHealthCheck(ctx, hc)
			results = append(results, map[string]any{
				"component": name,
				"status":    status,
				"details":   details,
			})
		}
		return map[string]any{
			"count":   len(results),
			"results": results,
		}, nil
	})
}

// executeHealthCheck safely runs a health check with panic recovery and timeout.
func executeHealthCheck(parentCtx context.Context, hc HealthCheck) (status string, details map[string]any) {
	if hc.Check == nil {
		return "UNKNOWN", map[string]any{"error": "No check function registered"}
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	timeout := healthCheckTimeout
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	type hcResult struct {
		status  string
		details map[string]any
	}
	done := make(chan hcResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- hcResult{
					status: "DOWN",
					details: map[string]any{
						"error": "Health check panicked",
						"panic": fmtSprintf("%v", r),
					},
				}
			}
		}()
		s, d := hc.Check()
		if s == "" {
			s = "UNKNOWN"
		}
		done <- hcResult{status: s, details: d}
	}()

	select {
	case res := <-done:
		return res.status, res.details
	case <-ctx.Done():
		return "DOWN", map[string]any{
			"error": fmt.Sprintf("health check '%s' timed out after %s seconds", hc.Name, formatTimeoutSeconds(timeout)),
		}
	}
}

// fmtSprintf wraps fmt.Sprintf for use across inspectors.
func fmtSprintf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// fmtErrorf wraps fmt.Errorf for use across inspectors.
func fmtErrorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}
