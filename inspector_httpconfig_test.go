package debugagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withResolvConf(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := resolvConfPath
	resolvConfPath = path
	t.Cleanup(func() { resolvConfPath = old })
}

func TestParseResolvConf(t *testing.T) {
	withResolvConf(t, "# comment\n; another comment\nnameserver 10.96.0.10   # inline\nsearch default.svc.cluster.local svc.cluster.local\ndomain example.org\noptions ndots:5 timeout:2 attempts:2 rotate\nbogus\n")
	cfg := parseResolvConf(resolvConfPath)
	if cfg == nil {
		t.Fatal("config not parsed")
	}
	if strings.Join(cfg.Nameservers, ",") != "10.96.0.10" {
		t.Errorf("nameservers = %v", cfg.Nameservers)
	}
	// "domain" is appended after the explicit search list
	if len(cfg.SearchDomains) != 3 || cfg.SearchDomains[0] != "default.svc.cluster.local" {
		t.Errorf("search domains = %v", cfg.SearchDomains)
	}
	if cfg.Options["ndots"] != 5 || cfg.Options["timeout"] != 2 || cfg.Options["rotate"] != "" {
		t.Errorf("options = %v", cfg.Options)
	}
	if parseResolvConf(filepath.Join(t.TempDir(), "missing")) != nil {
		t.Errorf("missing file must yield nil")
	}
}

func TestDNSInfoReportsResolverConfigAndLookup(t *testing.T) {
	withResolvConf(t, "nameserver 10.96.0.10\nsearch default.svc.cluster.local svc.cluster.local\noptions ndots:5\n")
	res := dnsInfo("localhost")
	for _, k := range []string{"hostname", "resolved_ips", "resolution_time_ms", "resolution_time", "nameservers", "search_domains", "resolver_options", "resolver_config_path", "error", "warnings"} {
		if _, ok := res[k]; !ok {
			t.Errorf("missing key %q", k)
		}
	}
	if res["error"] != nil {
		t.Fatalf("localhost did not resolve: %v", res["error"])
	}
	ips := res["resolved_ips"].([]string)
	loopback := false
	for _, ip := range ips {
		if strings.HasPrefix(ip, "127.") || ip == "::1" {
			loopback = true
		}
	}
	if !loopback {
		t.Errorf("resolved_ips = %v, want a loopback address", ips)
	}
	if res["resolution_time_ms"].(float64) < 0 || res["nameservers"].([]string)[0] != "10.96.0.10" {
		t.Errorf("timing / nameservers wrong: %v / %v", res["resolution_time_ms"], res["nameservers"])
	}
	wantWarnings(t, res, "ndots=5 with 2 search domains")
	// legacy single-value field kept for backward compatibility
	if res["nameserver"] != "10.96.0.10" {
		t.Errorf("legacy nameserver field = %v", res["nameserver"])
	}
}

func TestDNSInfoUnknownHostIsAnErrorNotACrash(t *testing.T) {
	withResolvConf(t, "nameserver 127.0.0.1\n")
	res := dnsInfo("this-host-does-not-exist.invalid")
	if res["error"] == nil || res["resolved_ips"] != nil {
		t.Errorf("expected an error result, got %v", res)
	}
}

func TestHTTPClientConfigDefaults(t *testing.T) {
	res := defaultHTTPClientConfig()
	if res["client"] != "net/http DefaultClient + DefaultTransport" || res["keep_alive"] != true {
		t.Errorf("unexpected client / keep-alive: %v / %v", res["client"], res["keep_alive"])
	}
	if res["tls_handshake_timeout_ms"] != int64(10000) || res["keep_alive_timeout_ms"] != int64(90000) || res["max_idle_connections"] != int64(100) {
		t.Errorf("DefaultTransport values = %v / %v / %v", res["tls_handshake_timeout_ms"], res["keep_alive_timeout_ms"], res["max_idle_connections"])
	}
	for _, k := range []string{"connect_timeout_ms", "response_header_timeout_ms", "read_timeout_ms", "write_timeout_ms", "overall_request_timeout_ms", "max_connections_per_host", "max_idle_connections_per_host"} {
		if res[k] != nil {
			t.Errorf("%s should be null (unset) for the default client, got %v", k, res[k])
		}
	}
	proxy := res["proxy"].(map[string]any)
	if proxy["mode"] != "env" {
		t.Errorf("DefaultTransport.Proxy should be ProxyFromEnvironment, mode = %v", proxy["mode"])
	}
	// The two headline warnings of the tool, and the slice must reach the result (append aliasing).
	wantWarnings(t, res, "No overall request timeout", "No response timeout")
	if len(res["warnings"].([]string)) != 2 {
		t.Errorf("unexpected extra warnings: %v", res["warnings"])
	}
	notes := res["notes"].([]string)
	if len(notes) == 0 || !strings.Contains(strings.Join(notes, "\n"), "not introspectable") {
		t.Errorf("notes should disclose what cannot be introspected: %v", notes)
	}
}

// TestOfferedToolsSurviveRegistryCall executes every offered tool the way the
// engine does (String-keyed empty arguments). Tests used to call tool functions
// directly, which hid registry-path defects in sibling ports; this pins the
// invariant that a tool answers with data or a plain message, never a crash.
func TestOfferedToolsSurviveRegistryCall(t *testing.T) {
	NewDebugEngine(hardeningConfig(nil))
	forbidden := []string{"panic", "runtime error", "nil pointer", "invalid memory", "unknown keyword", "index out of range", "deadlock"}
	names := []string{}
	for _, s := range AllSchemas() {
		names = append(names, s["function"].(map[string]any)["name"].(string))
	}
	if len(names) < 94 {
		t.Fatalf("only %d offered tools; the library lost tools", len(names))
	}
	for _, n := range names {
		res, ok := ExecuteTool(n, map[string]any{}).(map[string]any)
		if !ok {
			t.Errorf("%s returned %T, want a JSON object", n, res)
			continue
		}
		e, _ := res["error"].(string)
		lower := strings.ToLower(e)
		for _, f := range forbidden {
			if strings.Contains(lower, f) {
				t.Errorf("%s returned an exception-style error: %q", n, e)
			}
		}
	}
	ExecuteTool("stop_cpu_profile", map[string]any{}) // never leave the profiler running
}
