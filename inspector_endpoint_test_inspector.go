package debugagent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ─── Endpoint target validation (SSRF guard) & response limits ───────────────

const (
	endpointAllowedHostsEnv      = "DEBUG_AGENT_ENDPOINT_ALLOWED_HOSTS"
	maxEndpointResponseBodyBytes = 1 << 20 // 1 MiB cap on response body reads
	maxEndpointRedirects         = 10
	maxBatchTestEndpoints        = 20
	endpointConnectTimeout       = 5 * time.Second
	endpointReadTimeout          = 10 * time.Second
)

// Overridable in tests.
var (
	endpointRequestTimeout = 10 * time.Second
	batchTestTotalBudget   = 25 * time.Second
)

var (
	errEndpointTargetRejected = errors.New("endpoint target rejected: only loopback hosts or hosts in " + endpointAllowedHostsEnv + " are allowed")
	absoluteURLSchemeRe       = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
)

func isLoopbackEndpointHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isAllowedEndpointHost(host string) bool {
	raw := getenv(endpointAllowedHostsEnv)
	if raw == "" {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(host))
	if target == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.ToLower(strings.TrimSpace(part)) == target {
			return true
		}
	}
	return false
}

func validateEndpointURL(u *url.URL) error {
	if u == nil {
		return errEndpointTargetRejected
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errEndpointTargetRejected
	}
	host := u.Hostname()
	if host == "" {
		return errEndpointTargetRejected
	}
	if !isLoopbackEndpointHost(host) && !isAllowedEndpointHost(host) {
		return errEndpointTargetRejected
	}
	return nil
}

func resolveEndpointTarget(baseURL, rawPath string) (string, error) {
	isAbs := absoluteURLSchemeRe.MatchString(rawPath) || strings.HasPrefix(rawPath, "//")
	candidate := rawPath
	if !isAbs {
		candidate = baseURL + rawPath
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return candidate, errEndpointTargetRejected
	}
	if !isAbs && parsed.User != nil {
		return candidate, errEndpointTargetRejected
	}
	if err := validateEndpointURL(parsed); err != nil {
		return candidate, err
	}
	return parsed.String(), nil
}

func newEndpointTestClient() *http.Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: endpointConnectTimeout,
		}).DialContext,
		TLSHandshakeTimeout:   endpointConnectTimeout,
		ResponseHeaderTimeout: endpointReadTimeout,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Timeout:   endpointRequestTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxEndpointRedirects {
				return fmtErrorf("stopped after %d redirects", maxEndpointRedirects)
			}
			return validateEndpointURL(req.URL)
		},
	}
}

// ─── Endpoint testing state ──────────────────────────────────────────────────

var (
	testedEndpoints = map[string]bool{} // "METHOD:path" → true
	endpointTestMu  sync.Mutex
)

// markEndpointTested records that an endpoint was tested (with query secrets scrubbed).
func markEndpointTested(method, path string) {
	endpointTestMu.Lock()
	defer endpointTestMu.Unlock()
	key := strings.ToUpper(method) + ":" + redactStringByValue(path)
	testedEndpoints[key] = true
}

// getTestedEndpoints returns a sorted copy of all tested endpoint keys.
func getTestedEndpoints() []string {
	endpointTestMu.Lock()
	defer endpointTestMu.Unlock()
	keys := make([]string, 0, len(testedEndpoints))
	for k := range testedEndpoints {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func registerEndpointTestInspector() {
	RegisterToolWithContext("test_endpoint", "Make an HTTP request to own app and return full response (status, headers, body, duration). Useful for self-testing endpoints.", map[string]ToolParam{
		"method":  {Type: "string", Description: "HTTP method (GET, POST, PUT, DELETE). Default GET.", Required: false},
		"path":    {Type: "string", Description: "Request path (e.g. /api/orders)", Required: true},
		"headers": {Type: "object", Description: "Optional HTTP headers as key-value pairs", Required: false},
		"body":    {Type: "string", Description: "Optional request body (for POST/PUT)", Required: false},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		path, _ := args["path"].(string)
		if path == "" {
			return nil, fmtErrorf("path is required")
		}

		method, _ := args["method"].(string)
		if method == "" {
			method = "GET"
		}
		method = strings.ToUpper(method)
		if !SafeHTTPMethod(method) && !MutatingAllowed() {
			return nil, fmtErrorf("%s %s is %s", method, path, ErrMutatingDisabled)
		}

		// Build and validate target URL
		baseURL := "http://localhost:8080"
		port := getenv("PORT")
		if port != "" {
			baseURL = "http://localhost:" + port
		}
		targetURL, err := resolveEndpointTarget(baseURL, path)
		if err != nil {
			return map[string]any{
				"error":  err.Error(),
				"method": method,
				"path":   path,
				"url":    targetURL,
			}, nil
		}

		// Build request body if provided
		var bodyReader io.Reader
		if bodyStr, ok := args["body"].(string); ok && bodyStr != "" {
			bodyReader = bytes.NewReader([]byte(bodyStr))
		}

		var req *http.Request
		if bodyReader != nil {
			req, err = http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		} else {
			req, err = http.NewRequestWithContext(ctx, method, targetURL, nil)
		}
		if err != nil {
			return map[string]any{
				"error":  "Failed to create request",
				"detail": err.Error(),
			}, nil
		}

		// Set headers
		if headers, ok := args["headers"].(map[string]any); ok {
			for key, val := range headers {
				if s, ok := val.(string); ok {
					req.Header.Set(key, s)
				}
			}
		}

		// Set default content type if body provided and no content-type
		if bodyReader != nil && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}

		// Make request with timeout and redirect host validation
		client := newEndpointTestClient()
		start := time.Now()
		resp, err := client.Do(req)
		duration := time.Since(start)

		if err != nil {
			errMsg := "Request failed"
			if errors.Is(err, errEndpointTargetRejected) {
				errMsg = errEndpointTargetRejected.Error()
			}
			return map[string]any{
				"error":    errMsg,
				"detail":   err.Error(),
				"method":   method,
				"url":      targetURL,
				"duration": duration.String(),
			}, nil
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxEndpointResponseBodyBytes))
		bodyStr := redactString(string(body))
		if len(bodyStr) > 5000 {
			bodyStr = bodyStr[:5000] + "\n... (truncated, 5000 chars)"
		}

		// Collect response headers (sensitive headers redacted)
		respHeaders := make(map[string]string, len(resp.Header))
		for k, vs := range resp.Header {
			if isSensitiveKeyName(k) {
				respHeaders[k] = redactedMask
			} else {
				respHeaders[k] = redactString(strings.Join(vs, ", "))
			}
		}

		// Record tested endpoint
		markEndpointTested(method, path)

		return map[string]any{
			"method":      method,
			"url":         targetURL,
			"path":        path,
			"status":      resp.StatusCode,
			"status_text": resp.Status,
			"headers":     respHeaders,
			"body":        bodyStr,
			"body_size":   len(body),
			"duration":    duration.String(),
			"duration_ms": duration.Milliseconds(),
		}, nil
	})

	RegisterToolWithContext("batch_test_endpoints", "Test multiple endpoints in one call (max 20 endpoints, 25s total budget). Returns results for each endpoint and compares against expected status codes if provided.", map[string]ToolParam{
		"tests": {Type: "array", Description: "Array of test objects (max 20): {method, path, headers (optional), body (optional), expected_status (optional)}", Required: true},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		testsRaw, ok := args["tests"].([]any)
		if !ok || len(testsRaw) == 0 {
			return nil, fmtErrorf("tests array is required and must not be empty")
		}

		truncated := false
		if len(testsRaw) > maxBatchTestEndpoints {
			testsRaw = testsRaw[:maxBatchTestEndpoints]
			truncated = true
		}

		baseURL := "http://localhost:8080"
		port := getenv("PORT")
		if port != "" {
			baseURL = "http://localhost:" + port
		}

		batchCtx, batchCancel := context.WithTimeout(ctx, batchTestTotalBudget)
		defer batchCancel()

		client := newEndpointTestClient()
		results := make([]map[string]any, 0, len(testsRaw))
		passCount := 0
		failCount := 0
		budgetExceeded := false

		for i, testRaw := range testsRaw {
			if batchCtx.Err() != nil {
				budgetExceeded = true
				results = append(results, map[string]any{
					"index":  i,
					"error":  "batch time budget exceeded",
					"passed": false,
				})
				failCount++
				continue
			}
			test, ok := testRaw.(map[string]any)
			if !ok {
				results = append(results, map[string]any{
					"index": i,
					"error": "invalid test object (expected map)",
				})
				failCount++
				continue
			}

			path, _ := test["path"].(string)
			if path == "" {
				results = append(results, map[string]any{
					"index": i,
					"error": "path is required",
				})
				failCount++
				continue
			}

			method, _ := test["method"].(string)
			if method == "" {
				method = "GET"
			}
			method = strings.ToUpper(method)
			if !SafeHTTPMethod(method) && !MutatingAllowed() {
				results = append(results, map[string]any{
					"index":  i,
					"path":   path,
					"method": method,
					"error":  method + " " + path + " is " + ErrMutatingDisabled,
					"passed": false,
				})
				failCount++
				continue
			}

			targetURL, err := resolveEndpointTarget(baseURL, path)
			if err != nil {
				results = append(results, map[string]any{
					"index":  i,
					"method": method,
					"path":   path,
					"error":  err.Error(),
					"passed": false,
				})
				failCount++
				continue
			}

			// Build request
			var bodyReader io.Reader
			if bodyStr, ok := test["body"].(string); ok && bodyStr != "" {
				bodyReader = bytes.NewReader([]byte(bodyStr))
			}

			var req *http.Request
			if bodyReader != nil {
				req, err = http.NewRequestWithContext(batchCtx, method, targetURL, bodyReader)
			} else {
				req, err = http.NewRequestWithContext(batchCtx, method, targetURL, nil)
			}
			if err != nil {
				results = append(results, map[string]any{
					"index":  i,
					"path":   path,
					"error":  "Failed to create request: " + err.Error(),
					"passed": false,
				})
				failCount++
				continue
			}

			// Set headers
			if headers, ok := test["headers"].(map[string]any); ok {
				for key, val := range headers {
					if s, ok := val.(string); ok {
						req.Header.Set(key, s)
					}
				}
			}
			if bodyReader != nil && req.Header.Get("Content-Type") == "" {
				req.Header.Set("Content-Type", "application/json")
			}

			// Execute
			start := time.Now()
			resp, err := client.Do(req)
			duration := time.Since(start)

			if err != nil {
				results = append(results, map[string]any{
					"index":    i,
					"method":   method,
					"path":     path,
					"error":    "Request failed: " + err.Error(),
					"passed":   false,
					"duration": duration.String(),
				})
				failCount++
				continue
			}

			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxEndpointResponseBodyBytes))
			resp.Body.Close()

			// Redact then truncate body
			bodyStr := redactString(string(body))
			if len(bodyStr) > 2000 {
				bodyStr = bodyStr[:2000] + "..."
			}

			// Check against expected status
			passed := true
			expectedStatus := 0
			if es, ok := test["expected_status"].(float64); ok {
				expectedStatus = int(es)
				if resp.StatusCode != expectedStatus {
					passed = false
				}
			}

			markEndpointTested(method, path)

			entry := map[string]any{
				"index":       i,
				"method":      method,
				"path":        path,
				"status":      resp.StatusCode,
				"duration":    duration.String(),
				"duration_ms": duration.Milliseconds(),
				"body":        bodyStr,
				"passed":      passed,
			}
			if expectedStatus > 0 {
				entry["expected_status"] = expectedStatus
				if !passed {
					entry["error"] = fmtSprintf("Expected status %d, got %d", expectedStatus, resp.StatusCode)
				}
			}

			if passed {
				passCount++
			} else {
				failCount++
			}

			results = append(results, entry)
		}

		out := map[string]any{
			"total":   len(results),
			"passed":  passCount,
			"failed":  failCount,
			"results": results,
		}
		if truncated {
			out["truncated"] = true
			out["max_tests"] = maxBatchTestEndpoints
		}
		if budgetExceeded {
			out["budget_exceeded"] = true
		}
		return out, nil
	})

	RegisterTool("get_endpoint_coverage", "Compare registered routes vs tested endpoints. Shows which routes have been tested and which have not.", nil, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		tested := getTestedEndpoints()

		// Collect all registered routes from Gin/Echo/Chi
		allRoutes := []string{}
		routesRegistryMu.RLock()
		for _, engine := range registeredGinEngines {
			routes, err := ginRoutesViaReflect(engine)
			if err != nil {
				continue
			}
			for _, r := range routes {
				method, _ := r["method"].(string)
				path, _ := r["path"].(string)
				if method != "" && path != "" {
					allRoutes = append(allRoutes, strings.ToUpper(method)+":"+path)
				}
			}
		}
		for _, app := range registeredEchoApps {
			routes, err := echoRoutesViaReflect(app)
			if err != nil {
				continue
			}
			for _, r := range routes {
				method, _ := r["method"].(string)
				path, _ := r["path"].(string)
				if method != "" && path != "" {
					allRoutes = append(allRoutes, strings.ToUpper(method)+":"+path)
				}
			}
		}
		routesRegistryMu.RUnlock()

		sort.Strings(allRoutes)

		// Build coverage map
		testedSet := map[string]bool{}
		for _, t := range tested {
			testedSet[t] = true
		}

		covered := make([]string, 0)
		uncovered := make([]string, 0)
		for _, route := range allRoutes {
			if testedSet[route] {
				covered = append(covered, route)
			} else {
				uncovered = append(uncovered, route)
			}
		}

		coveragePct := 0.0
		if len(allRoutes) > 0 {
			coveragePct = float64(len(covered)) / float64(len(allRoutes)) * 100.0
		}

		return map[string]any{
			"total_routes":     len(allRoutes),
			"total_tested":     len(tested),
			"covered_count":    len(covered),
			"uncovered_count":  len(uncovered),
			"coverage_percent": fmtSprintf("%.1f%%", coveragePct),
			"covered":          covered,
			"uncovered":        uncovered,
			"all_tested":       tested,
		}, nil
	})
}
