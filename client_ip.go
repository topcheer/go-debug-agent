package debugagent

import (
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

const trustedProxiesEnv = "DEBUG_AGENT_TRUSTED_PROXIES"

// defaultTrustedProxyPrefixes are the loopback and private/link-local networks
// trusted by default as direct proxy peers (M4 shared contract across ports):
// 127.0.0.0/8, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, ::1/128, fc00::/7, fe80::/10.
var defaultTrustedProxyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// trustedProxyList holds pre-parsed extra trusted proxy prefixes so request
// handling never parses DEBUG_AGENT_TRUSTED_PROXIES on the hot path.
type trustedProxyList struct {
	prefixes []netip.Prefix
}

// parseTrustedProxies parses a comma-separated list of IP addresses or CIDR
// prefixes (e.g. "203.0.113.10, 203.0.113.0/24, 2001:db8::/32"). Invalid entries
// are logged as a single warning and ignored so misconfiguration never prevents
// the host application from starting.
func parseTrustedProxies(raw string) *trustedProxyList {
	list := &trustedProxyList{}
	if strings.TrimSpace(raw) == "" {
		return list
	}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				log.Printf("[debug-agent] WARNING: ignoring invalid %s entry %q: %v", trustedProxiesEnv, entry, err)
				continue
			}
			addr := prefix.Addr()
			if addr.Is4In6() {
				bits := prefix.Bits() - 96
				if bits < 0 {
					bits = 0
				}
				prefix = netip.PrefixFrom(addr.Unmap(), bits)
			}
			list.prefixes = append(list.prefixes, prefix.Masked())
			continue
		}
		addr, ok := parseIPAddr(entry)
		if !ok {
			log.Printf("[debug-agent] WARNING: ignoring invalid %s entry %q", trustedProxiesEnv, entry)
			continue
		}
		list.prefixes = append(list.prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return list
}

func (p *trustedProxyList) isTrusted(addr netip.Addr) bool {
	for _, pref := range defaultTrustedProxyPrefixes {
		if pref.Contains(addr) {
			return true
		}
	}
	if p != nil {
		for _, pref := range p.prefixes {
			if pref.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// parseIPAddr parses an IP address in bare, host:port, [ipv6]:port, [ipv6],
// or zone-qualified form using net/netip, stripping any port, brackets, zone
// identifier, and IPv4-in-IPv6 mapping.
func parseIPAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().WithZone("").Unmap(), true
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.WithZone("").Unmap(), true
	}
	// Bracketed IPv6 literal without port (e.g. "[::1]" or "[fe80::1%eth0]").
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		if ap, err := netip.ParseAddrPort(s + ":0"); err == nil {
			return ap.Addr().WithZone("").Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// resolveClientIP resolves the client IP using this trusted proxy list.
func (p *trustedProxyList) resolveClientIP(remoteAddr string, r *http.Request) string {
	peer, ok := parseIPAddr(remoteAddr)
	if !ok {
		return strings.TrimSpace(remoteAddr)
	}
	if r == nil || !p.isTrusted(peer) {
		return peer.String()
	}

	xffValues := r.Header.Values("X-Forwarded-For")
	if len(xffValues) == 0 {
		return peer.String()
	}
	xff := strings.Join(xffValues, ",")
	if strings.TrimSpace(xff) == "" {
		return peer.String()
	}

	// Walk X-Forwarded-For from right to left, skipping trusted proxy hops.
	// The first untrusted entry is the client; stop at any invalid entry and
	// return the last valid address seen.
	parts := strings.Split(xff, ",")
	lastValid := peer
	for i := len(parts) - 1; i >= 0; i-- {
		addr, valid := parseIPAddr(parts[i])
		if !valid {
			break
		}
		lastValid = addr
		if !p.isTrusted(addr) {
			return addr.String()
		}
	}
	return lastValid.String()
}

// Package-level cache for standalone ClientIP calls: parsed once per distinct
// DEBUG_AGENT_TRUSTED_PROXIES value (never re-parsed on the hot path).
var (
	defaultProxiesMu     sync.RWMutex
	defaultProxiesLoaded bool
	defaultProxiesRaw    string
	defaultProxiesList   *trustedProxyList
)

func getDefaultTrustedProxies() *trustedProxyList {
	raw := getenv(trustedProxiesEnv)

	defaultProxiesMu.RLock()
	if defaultProxiesLoaded && defaultProxiesRaw == raw {
		list := defaultProxiesList
		defaultProxiesMu.RUnlock()
		return list
	}
	defaultProxiesMu.RUnlock()

	defaultProxiesMu.Lock()
	defer defaultProxiesMu.Unlock()
	if defaultProxiesLoaded && defaultProxiesRaw == raw {
		return defaultProxiesList
	}
	defaultProxiesList = parseTrustedProxies(raw)
	defaultProxiesRaw = raw
	defaultProxiesLoaded = true
	return defaultProxiesList
}

// ClientIP resolves the client IP address for HTTP request r given the direct
// peer address remoteAddr (typically r.RemoteAddr).
//
// Only direct peers in the trusted proxy set—loopback (127.0.0.0/8, ::1),
// private/link-local ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16,
// fc00::/7, fe80::/10), and any extra IPs or CIDR prefixes configured in
// DEBUG_AGENT_TRUSTED_PROXIES—may supply X-Forwarded-For. For untrusted peers
// all forwarding headers are ignored and the peer address is returned directly.
//
// When the peer is trusted, only X-Forwarded-For is consulted (X-Real-IP,
// CF-Connecting-IP, and other headers are ignored). Entries are walked from
// right to left, skipping trusted proxy addresses; the first untrusted entry
// is returned as the client IP. Walking stops at any invalid entry, returning
// the last valid address seen. IPv6 brackets, ports, and zone IDs are stripped
// via net/netip.
func ClientIP(remoteAddr string, r *http.Request) string {
	return getDefaultTrustedProxies().resolveClientIP(remoteAddr, r)
}
