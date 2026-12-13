package debugagent

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Default outbound HTTP client configuration and DNS resolver diagnostics.
// Everything here either inspects in-memory defaults or does a DNS lookup;
// no HTTP connection is ever made.

// resolvConfPath is overridable in tests.
var (
	resolvConfPath     = "/etc/resolv.conf"
	dnsLookupTimeout   = 5 * time.Second
	dialTimeoutNote    = "the dial (connect) timeout is not introspectable; net/http's DefaultTransport dials with a 30 s timeout"
	perHostDefaultNote = "MaxIdleConnsPerHost is 0, which means net/http's built-in default of 2 idle connections per host"
)

func registerHTTPClientConfigTool() {
	RegisterTool("get_http_client_config", "Effective defaults of the runtime's default outbound HTTP client (timeouts, keep-alive, pool sizes, proxy, redirects, TLS) with warnings for missing timeouts; no network I/O", nil, func(args map[string]any) (any, error) {
		return defaultHTTPClientConfig(), nil
	})
}

func defaultHTTPClientConfig() map[string]any {
	notes, warnings := []string{}, []string{}
	result := map[string]any{
		"platform":                      runtime.GOOS,
		"client":                        "net/http DefaultClient + DefaultTransport",
		"connect_timeout_ms":            nil,
		"tls_handshake_timeout_ms":      nil,
		"response_header_timeout_ms":    nil,
		"read_timeout_ms":               nil,
		"write_timeout_ms":              nil,
		"overall_request_timeout_ms":    nil,
		"keep_alive":                    nil,
		"keep_alive_timeout_ms":         nil,
		"max_idle_connections":          nil,
		"max_idle_connections_per_host": nil,
		"max_connections_per_host":      nil,
		"proxy":                         map[string]any{"mode": "unknown", "http": nil, "https": nil, "no_proxy": nil},
		"follows_redirects":             true,
		"max_redirects":                 10,
		"tls":                           map[string]any{"min_version": nil, "insecure_skip_verify": nil},
		"notes":                         notes,
		"warnings":                      warnings,
	}
	notes = append(notes, dialTimeoutNote,
		"net/http has no per-request read or write timeout on the default transport; only Client.Timeout bounds a whole exchange")

	client := http.DefaultClient
	if client == nil {
		return result
	}
	if client.Timeout > 0 {
		result["overall_request_timeout_ms"] = int64(client.Timeout.Milliseconds())
	} else {
		warnings = append(warnings, "No overall request timeout: a hung downstream blocks the caller until the OS gives up")
	}
	if client.CheckRedirect != nil {
		notes = append(notes, "DefaultClient.CheckRedirect is customised by the application: the redirect limit is not introspectable")
		result["max_redirects"] = nil
	}

	transport := http.DefaultTransport
	if client.Transport != nil {
		transport = client.Transport
		if _, isDefault := transport.(*http.Transport); !isDefault {
			notes = append(notes, "DefaultClient.Transport was replaced by the application; reporting net/http's DefaultTransport values instead")
			transport = http.DefaultTransport
		}
	}
	tr, ok := transport.(*http.Transport)
	if !ok || tr == nil {
		notes = append(notes, "DefaultTransport is not an *http.Transport; transport-level values are unavailable")
		result["notes"], result["warnings"] = notes, warnings
		return result
	}
	if tr.TLSHandshakeTimeout > 0 {
		result["tls_handshake_timeout_ms"] = int64(tr.TLSHandshakeTimeout.Milliseconds())
	}
	if tr.ResponseHeaderTimeout > 0 {
		result["response_header_timeout_ms"] = int64(tr.ResponseHeaderTimeout.Milliseconds())
	}
	if tr.IdleConnTimeout > 0 {
		result["keep_alive_timeout_ms"] = int64(tr.IdleConnTimeout.Milliseconds())
	}
	result["keep_alive"] = !tr.DisableKeepAlives
	if tr.MaxIdleConns > 0 {
		result["max_idle_connections"] = int64(tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost > 0 {
		result["max_idle_connections_per_host"] = int64(tr.MaxIdleConnsPerHost)
	} else {
		notes = append(notes, perHostDefaultNote)
	}
	if tr.MaxConnsPerHost > 0 {
		result["max_connections_per_host"] = int64(tr.MaxConnsPerHost)
	} else {
		notes = append(notes, "MaxConnsPerHost is 0: the per-host connection pool is unbounded")
	}
	if defaultTr, ok := http.DefaultTransport.(*http.Transport); ok && tr.DialContext != nil && defaultTr.DialContext != nil &&
		reflect.ValueOf(tr.DialContext).Pointer() != reflect.ValueOf(defaultTr.DialContext).Pointer() {
		notes = append(notes, "DialContext is customised by the application; its connect timeout is not introspectable")
	}

	proxy := result["proxy"].(map[string]any)
	switch {
	case tr.Proxy == nil:
		proxy["mode"] = "none"
	case reflect.ValueOf(tr.Proxy).Pointer() == reflect.ValueOf(http.ProxyFromEnvironment).Pointer():
		proxy["mode"] = "env"
		proxy["http"] = redactProxyValue(firstNonEmpty(os.Getenv("HTTP_PROXY"), os.Getenv("http_proxy")))
		proxy["https"] = redactProxyValue(firstNonEmpty(os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy")))
		proxy["no_proxy"] = firstNonEmpty(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))
	default:
		proxy["mode"] = "fixed"
		notes = append(notes, "Proxy is a custom function; proxy hosts are not introspectable")
	}

	if tr.TLSClientConfig != nil {
		tlsInfo := result["tls"].(map[string]any)
		tlsInfo["insecure_skip_verify"] = tr.TLSClientConfig.InsecureSkipVerify
		if tr.TLSClientConfig.MinVersion != 0 {
			tlsInfo["min_version"] = tls.VersionName(tr.TLSClientConfig.MinVersion)
		}
		if tr.TLSClientConfig.InsecureSkipVerify {
			warnings = append(warnings, "TLS certificate verification is disabled on the default client")
		}
	} else {
		notes = append(notes, "TLSClientConfig is nil: net/http defaults apply (minimum TLS 1.2 for Go 1.18+, certificate verification on)")
	}
	if result["response_header_timeout_ms"] == nil && result["read_timeout_ms"] == nil && result["overall_request_timeout_ms"] == nil {
		warnings = append(warnings, "No response timeout: a server that accepts the connection and never answers hangs the call")
	}
	result["notes"], result["warnings"] = notes, warnings
	return result
}

func firstNonEmpty(values ...string) any {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return nil
}

func redactProxyValue(v any) any {
	if s, ok := v.(string); ok {
		return redactStringByValue(s)
	}
	return v
}

// ---------- DNS ----------

// resolvConfig is the subset of /etc/resolv.conf the DNS tool reports.
type resolvConfig struct {
	Nameservers   []string
	SearchDomains []string
	Options       map[string]any
	Path          string
}

var resolvConfExists = func(path string) bool { st, err := os.Stat(path); return err == nil && !st.IsDir() }

// parseResolvConf parses nameserver / search / domain / options lines; comments
// start with '#' or ';'. Returns nil when the file cannot be read.
func parseResolvConf(path string) *resolvConfig {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	cfg := &resolvConfig{Nameservers: []string{}, SearchDomains: []string{}, Options: map[string]any{}, Path: path}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			cfg.Nameservers = append(cfg.Nameservers, f[1])
		case "search":
			cfg.SearchDomains = append(cfg.SearchDomains, f[1:]...)
		case "domain":
			cfg.SearchDomains = append(cfg.SearchDomains, f[1])
		case "options":
			for _, opt := range f[1:] {
				k, v, _ := strings.Cut(opt, ":")
				if n, err := strconv.Atoi(v); err == nil {
					cfg.Options[k] = n
				} else {
					cfg.Options[k] = v
				}
			}
		}
	}
	return cfg
}

// dnsInfo performs one DNS lookup (no connection) and reports the resolver configuration.
func dnsInfo(hostname string) map[string]any {
	return dnsInfoWithContext(context.Background(), hostname)
}

func dnsInfoWithContext(parentCtx context.Context, hostname string) map[string]any {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	warnings := []string{}
	notes := []string{}
	result := map[string]any{
		"hostname":             hostname,
		"resolved_ips":         nil,
		"resolution_time_ms":   0.0,
		"resolution_time":      "0s",
		"nameservers":          nil,
		"search_domains":       nil,
		"resolver_options":     nil,
		"resolver_config_path": nil,
		"nameserver":           nil,
		"error":                nil,
		"notes":                notes,
		"warnings":             warnings,
	}
	if cfg := parseResolvConf(resolvConfPath); cfg != nil {
		result["nameservers"] = cfg.Nameservers
		result["search_domains"] = cfg.SearchDomains
		result["resolver_options"] = cfg.Options
		result["resolver_config_path"] = cfg.Path
		if len(cfg.Nameservers) > 0 {
			result["nameserver"] = cfg.Nameservers[0] // legacy single-value field
		}
		if ndots, ok := cfg.Options["ndots"].(int); ok && ndots >= 3 && len(cfg.SearchDomains) >= 2 {
			warnings = append(warnings, "ndots="+strconv.Itoa(ndots)+" with "+strconv.Itoa(len(cfg.SearchDomains))+" search domains: every external name may cost several lookups (typical in Kubernetes); consider FQDNs or a smaller ndots")
		}
	} else if runtime.GOOS == "windows" {
		notes = append(notes, "resolv.conf does not exist on Windows; the system resolver configuration is not reported")
	}

	ctx, cancel := context.WithTimeout(parentCtx, dnsLookupTimeout)
	defer cancel()
	start := time.Now()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", hostname)
	elapsed := time.Since(start)
	result["resolution_time_ms"] = float64(elapsed.Microseconds()) / 1000
	result["resolution_time"] = elapsed.String()
	if err != nil {
		result["error"] = err.Error()
	} else {
		ipStrs := make([]string, 0, len(ips))
		for _, ip := range ips {
			ipStrs = append(ipStrs, ip.String())
		}
		result["resolved_ips"] = ipStrs
	}
	if elapsed > 500*time.Millisecond {
		warnings = append(warnings, "DNS resolution took "+elapsed.Round(time.Millisecond).String()+" - slow name resolution adds latency to every new connection")
	}
	// appends above may have reallocated: publish the final slices
	result["notes"], result["warnings"] = notes, warnings
	return result
}
