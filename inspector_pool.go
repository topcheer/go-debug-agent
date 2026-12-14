package debugagent

import (
	"database/sql"
	"sort"
	"sync"
)

// ─── DB pool registry ────────────────────────────────────────────────────────

var (
	registeredDBs    = map[string]*sql.DB{}
	dbPoolRegistryMu sync.RWMutex
)

// RegisterDatabase registers a *sql.DB for deep connection pool inspection.
// Call this after opening a database connection to enable pool analysis tools.
func RegisterDatabase(name string, db *sql.DB) {
	dbPoolRegistryMu.Lock()
	defer dbPoolRegistryMu.Unlock()
	registeredDBs[name] = db
}

func registerPoolInspector() {
	RegisterTool("get_pool_details", "Get detailed DB connection pool stats for database/sql: MaxOpen, Open, InUse, Idle, WaitCount, WaitDuration, MaxIdleClosed, MaxLifetimeClosed.", map[string]ToolParam{
		"db_name": {Type: "string", Description: "Name of the registered database to inspect (default: all)", Required: false},
	}, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		dbPoolRegistryMu.RLock()
		defer dbPoolRegistryMu.RUnlock()

		if len(registeredDBs) == 0 {
			return map[string]any{
				"message": "No databases registered. Call debugagent.RegisterDatabase(name, db) to enable pool inspection.",
				"count":   0,
			}, nil
		}

		targetName, _ := args["db_name"].(string)
		pools := make([]map[string]any, 0, len(registeredDBs))

		// Sort names for deterministic output
		names := make([]string, 0, len(registeredDBs))
		for name := range registeredDBs {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			if targetName != "" && name != targetName {
				continue
			}

			db := registeredDBs[name]
			entry := map[string]any{"name": name}

			if db == nil {
				entry["error"] = "nil database"
				pools = append(pools, entry)
				continue
			}

			stats := db.Stats()
			entry["max_open_connections"] = stats.MaxOpenConnections
			entry["open_connections"] = stats.OpenConnections
			entry["in_use"] = stats.InUse
			entry["idle"] = stats.Idle
			entry["wait_count"] = stats.WaitCount
			entry["wait_duration"] = stats.WaitDuration.String()
			entry["wait_duration_ns"] = stats.WaitDuration.Nanoseconds()
			entry["max_idle_closed"] = stats.MaxIdleClosed
			entry["max_idle_time_closed"] = stats.MaxIdleTimeClosed
			entry["max_lifetime_closed"] = stats.MaxLifetimeClosed

			// Compute utilization metrics
			if stats.MaxOpenConnections > 0 {
				entry["utilization_pct"] = fmtSprintf("%.1f%%", float64(stats.InUse)/float64(stats.MaxOpenConnections)*100.0)
				entry["idle_pct"] = fmtSprintf("%.1f%%", float64(stats.Idle)/float64(stats.MaxOpenConnections)*100.0)
			}
			if stats.OpenConnections > 0 {
				entry["in_use_pct_of_open"] = fmtSprintf("%.1f%%", float64(stats.InUse)/float64(stats.OpenConnections)*100.0)
			}

			pools = append(pools, entry)
		}

		return map[string]any{
			"count": len(pools),
			"pools": pools,
		}, nil
	})

	RegisterTool("detect_pool_leaks", "Heuristic leak detection for DB connection pools: high wait ratio, saturation, churn. Per pool: leak_detected, risk_level, issues, stats.", map[string]ToolParam{
		"db_name":           {Type: "string", Description: "Name of the registered database to inspect (default: all)", Required: false},
		"pool_name":         {Type: "string", Description: "Only this pool (same as db_name; default: all)", Required: false},
		"threshold_seconds": {Type: "number", Description: "Wait time in seconds before a pool counts as long held (default 30)", Required: false},
	}, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		threshold := 30.0
		if v, ok := args["threshold_seconds"].(float64); ok && v > 0 {
			threshold = v
		}

		dbPoolRegistryMu.RLock()
		defer dbPoolRegistryMu.RUnlock()

		if len(registeredDBs) == 0 {
			return map[string]any{
				"message":           "No databases registered. Call debugagent.RegisterDatabase(name, db) to enable pool leak detection.",
				"count":             0,
				"overall_risk":      "none",
				"databases":         []map[string]any{},
				"leak_detected":     false,
				"threshold_seconds": threshold,
				"pools":             []map[string]any{},
			}, nil
		}

		targetName, _ := args["pool_name"].(string)
		if targetName == "" {
			targetName, _ = args["db_name"].(string)
		}
		results := make([]map[string]any, 0, len(registeredDBs))

		// Sort names for deterministic output
		names := make([]string, 0, len(registeredDBs))
		for name := range registeredDBs {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			if targetName != "" && name != targetName {
				continue
			}

			db := registeredDBs[name]
			entry := map[string]any{"name": name}

			if db == nil {
				entry["error"] = "nil database"
				results = append(results, entry)
				continue
			}

			stats := db.Stats()
			issues := make([]map[string]any, 0)
			riskLevel := "none"

			// Check 1: High wait count ratio (> 50% of requests waited)
			if stats.WaitCount > 0 && stats.OpenConnections > 0 {
				// Approximate total requests by WaitCount + OpenConnections as a rough proxy
				totalApprox := stats.WaitCount + int64(stats.OpenConnections)
				if totalApprox > 0 {
					waitRatio := float64(stats.WaitCount) / float64(totalApprox)
					if waitRatio > 0.5 {
						issues = append(issues, map[string]any{
							"type":       "high_wait_ratio",
							"severity":   "warning",
							"detail":     fmtSprintf("Wait ratio %.1f%% (> 50%%) — connections may be held too long", waitRatio*100),
							"wait_count": stats.WaitCount,
							"open_conns": stats.OpenConnections,
							"wait_ratio": fmtSprintf("%.1f%%", waitRatio*100),
						})
						riskLevel = "elevated"
					}
				}
			}

			// Check 2: Significant wait duration (the threshold in effect)
			if stats.WaitDuration.Seconds() > threshold {
				issues = append(issues, map[string]any{
					"type":          "long_wait_duration",
					"severity":      "warning",
					"detail":        fmtSprintf("Total wait duration %s — connections may be leaking", stats.WaitDuration.String()),
					"wait_duration": stats.WaitDuration.String(),
				})
				if riskLevel == "none" {
					riskLevel = "elevated"
				}
			}

			// Check 3: All connections in use with high wait (saturation)
			if stats.MaxOpenConnections > 0 && stats.InUse == stats.MaxOpenConnections && stats.WaitCount > 0 {
				issues = append(issues, map[string]any{
					"type":       "pool_saturation",
					"severity":   "critical",
					"detail":     fmtSprintf("Pool saturated: %d/%d connections in use with %d waits", stats.InUse, stats.MaxOpenConnections, stats.WaitCount),
					"in_use":     stats.InUse,
					"max_open":   stats.MaxOpenConnections,
					"wait_count": stats.WaitCount,
				})
				riskLevel = "high"
			}

			// Check 4: High lifetime closed (connections cycling too fast)
			if stats.MaxLifetimeClosed > int64(stats.OpenConnections)*10 && stats.OpenConnections > 0 {
				issues = append(issues, map[string]any{
					"type":            "high_connection_churn",
					"severity":        "info",
					"detail":          fmtSprintf("High connection churn: %d lifetime closed with %d open", stats.MaxLifetimeClosed, stats.OpenConnections),
					"lifetime_closed": stats.MaxLifetimeClosed,
				})
				if riskLevel == "none" {
					riskLevel = "low"
				}
			}

			// Check 5: High idle closed (idle connections being reclaimed too aggressively)
			if stats.MaxIdleClosed > int64(stats.OpenConnections)*10 && stats.OpenConnections > 0 {
				issues = append(issues, map[string]any{
					"type":        "high_idle_churn",
					"severity":    "info",
					"detail":      fmtSprintf("High idle connection churn: %d idle closed with %d open", stats.MaxIdleClosed, stats.OpenConnections),
					"idle_closed": stats.MaxIdleClosed,
				})
				if riskLevel == "none" {
					riskLevel = "low"
				}
			}

			if len(issues) == 0 {
				issues = append(issues, map[string]any{
					"type":     "no_leaks_detected",
					"severity": "none",
					"detail":   "No connection pool leak indicators detected.",
				})
			}

			for i := range issues {
				issues[i]["message"] = issues[i]["detail"]
			}

			risk := riskLevel
			entry["risk_level"] = risk
			entry["leak_detected"] = risk == "elevated" || risk == "high"
			entry["issue_count"] = len(issues)
			entry["issues"] = issues
			// database/sql reports no per-connection checkout time, so long-held
			// connections cannot be listed (the contract's null for Go).
			entry["long_held_connections"] = nil
			entry["stats"] = map[string]any{
				"total":   stats.OpenConnections,
				"idle":    stats.Idle,
				"active":  stats.InUse,
				"waiting": stats.WaitCount,
				"max":     stats.MaxOpenConnections,
			}
			entry["stats_summary"] = map[string]any{
				"open":            stats.OpenConnections,
				"in_use":          stats.InUse,
				"idle":            stats.Idle,
				"max_open":        stats.MaxOpenConnections,
				"wait_count":      stats.WaitCount,
				"wait_duration":   stats.WaitDuration.String(),
				"idle_closed":     stats.MaxIdleClosed,
				"lifetime_closed": stats.MaxLifetimeClosed,
			}

			results = append(results, entry)
		}

		// Overall assessment
		overallRisk := "none"
		for _, r := range results {
			risk, _ := r["risk_level"].(string)
			if risk == "high" {
				overallRisk = "high"
				break
			}
			if risk == "elevated" && overallRisk != "high" {
				overallRisk = "elevated"
			}
			if risk == "low" && overallRisk == "none" {
				overallRisk = "low"
			}
		}

		return map[string]any{
			"count":             len(results),
			"overall_risk":      overallRisk,
			"databases":         results,
			"leak_detected":     overallRisk == "elevated" || overallRisk == "high",
			"threshold_seconds": threshold,
			"pools":             results,
			"message":           nil,
		}, nil
	})

	RegisterTool("get_pool_wait_stats", "Connection acquire wait statistics per pool: waits observed, avg, p95 and max (estimated), timeouts, requests waiting now.", map[string]ToolParam{
		"db_name":   {Type: "string", Description: "Name of the registered database to inspect (default: all)", Required: false},
		"pool_name": {Type: "string", Description: "Only this pool (same as db_name; default: all)", Required: false},
	}, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		dbPoolRegistryMu.RLock()
		defer dbPoolRegistryMu.RUnlock()

		if len(registeredDBs) == 0 {
			return map[string]any{
				"message":    "No databases registered. Call debugagent.RegisterDatabase(name, db) to enable wait stats.",
				"count":      0,
				"stats":      []map[string]any{},
				"pool_count": 0,
				"pools":      []map[string]any{},
			}, nil
		}

		targetName, _ := args["pool_name"].(string)
		if targetName == "" {
			targetName, _ = args["db_name"].(string)
		}
		results := make([]map[string]any, 0, len(registeredDBs))

		// Sort names for deterministic output
		names := make([]string, 0, len(registeredDBs))
		for name := range registeredDBs {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			if targetName != "" && name != targetName {
				continue
			}

			db := registeredDBs[name]
			entry := map[string]any{"name": name}

			if db == nil {
				entry["error"] = "nil database"
				results = append(results, entry)
				continue
			}

			stats := db.Stats()

			// Compute wait statistics
			avgWaitNs := int64(0)
			if stats.WaitCount > 0 {
				avgWaitNs = int64(stats.WaitDuration.Nanoseconds()) / int64(stats.WaitCount)
			}

			// P95 estimate: for a well-behaved pool, P95 ≈ avg * 2.5
			// This is a heuristic since database/sql doesn't track per-request latency distribution
			p95WaitNs := avgWaitNs * 5 / 2

			// Max wait estimate: for most pools, max is bounded by connection acquire timeout
			// We approximate as avg * 5 as an upper bound heuristic
			maxWaitEstimateNs := avgWaitNs * 5
			if maxWaitEstimateNs == 0 {
				maxWaitEstimateNs = stats.WaitDuration.Nanoseconds()
			}

			// Timeout count: database/sql doesn't directly track this, but we can infer
			// from lifetime closed connections if wait duration is high
			timeoutEstimate := int64(0)
			if stats.WaitCount > 0 && stats.WaitDuration.Seconds() > 1 {
				// Rough estimate: connections that closed due to context deadlines
				timeoutEstimate = stats.MaxLifetimeClosed
			}

			entry["wait_count"] = stats.WaitCount
			entry["total_wait_duration"] = stats.WaitDuration.String()
			entry["total_wait_ns"] = stats.WaitDuration.Nanoseconds()
			entry["avg_wait"] = formatDurationNs(avgWaitNs)
			entry["avg_wait_ns"] = avgWaitNs
			entry["p95_wait_estimate"] = formatDurationNs(p95WaitNs)
			entry["p95_wait_ns"] = p95WaitNs
			entry["max_wait_estimate"] = formatDurationNs(maxWaitEstimateNs)
			entry["max_wait_ns"] = maxWaitEstimateNs
			entry["timeout_count_estimate"] = timeoutEstimate
			entry["note"] = "P95 and max wait are estimates based on average. database/sql does not track per-request latency distribution."

			// Wait ratio
			if stats.OpenConnections > 0 {
				totalApprox := stats.WaitCount + int64(stats.OpenConnections)
				if totalApprox > 0 {
					waitRatio := float64(stats.WaitCount) / float64(totalApprox) * 100
					entry["wait_ratio_pct"] = fmtSprintf("%.1f%%", waitRatio)
					if waitRatio > 10 {
						entry["assessment"] = "high_wait_ratio"
					} else {
						entry["assessment"] = "normal"
					}
				}
			}

			// Common keys of the M8 contract. database/sql has no wait
			// distribution: the minimum is unknown, p95 and max are derived from
			// the average (estimated), and neither timeouts nor the number of
			// threads waiting right now are tracked.
			ms := func(ns int64) float64 { return float64(ns) / 1e6 }
			round3 := func(v float64) float64 { return float64(int64(v*1000+0.5)) / 1000 }
			sampleCount := int(stats.WaitCount)
			entry["sample_count"] = sampleCount
			entry["wait_count"] = sampleCount
			if sampleCount > 0 {
				entry["avg_wait_ms"] = round3(ms(avgWaitNs))
				entry["max_wait_ms"] = round3(ms(maxWaitEstimateNs))
				entry["estimated"] = true
			} else {
				entry["avg_wait_ms"] = nil
				entry["max_wait_ms"] = nil
				entry["estimated"] = false
			}
			entry["min_wait_ms"] = nil
			if sampleCount >= 20 {
				entry["p95_wait_ms"] = round3(ms(p95WaitNs))
			} else {
				entry["p95_wait_ms"] = nil
			}
			entry["timeout_count"] = nil
			entry["threads_waiting"] = nil
			if sampleCount == 0 {
				entry["message"] = "No connection waits recorded yet; nothing to measure."
			}

			results = append(results, entry)
		}

		return map[string]any{
			"count":      len(results),
			"stats":      results,
			"pool_count": len(registeredDBs),
			"pools":      results,
			"message":    nil,
		}, nil
	})
}

// formatDurationNs converts a nanosecond value to a human-readable duration string.
func formatDurationNs(ns int64) string {
	if ns <= 0 {
		return "0s"
	}
	d := ns
	if d < 1000 {
		return fmtSprintf("%dns", d)
	}
	if d < 1000000 {
		return fmtSprintf("%.2fµs", float64(d)/1000.0)
	}
	if d < 1000000000 {
		return fmtSprintf("%.2fms", float64(d)/1000000.0)
	}
	return fmtSprintf("%.2fs", float64(d)/1000000000.0)
}
