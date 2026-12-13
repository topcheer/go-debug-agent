package debugagent

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Resource limits inspector: answers "is this process starved?" without shell
// access. Reads the cgroup (v2 and v1) CPU / memory / pids limits and counters,
// pressure stall information, the open-files rlimit, and the host's TCP socket
// states. Everything here is read-only.

// Filesystem and command locations. Overridable in tests.
var (
	cgroupRoot      = "/sys/fs/cgroup"
	procSelfCgroup  = "/proc/self/cgroup"
	procNetTCPPaths = []string{"/proc/net/tcp", "/proc/net/tcp6"}
	netstatCommand  = netstatCommandFor(runtime.GOOS)
	netstatTimeout  = 2 * time.Second
)

// cgroupPaths are the directories holding the controller files of the current
// process. Empty fields mean "not available".
type cgroupPaths struct {
	version string // "v2", "v1" or ""
	cpuDir  string
	memDir  string
	pidsDir string
}

func netstatCommandFor(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"/usr/sbin/netstat", "-an", "-p", "tcp"}
	case "windows":
		return []string{"netstat", "-an", "-p", "TCP"}
	}
	return nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

// cgroup v1 reports "no limit" as a huge sentinel.
const unlimitedBytes = 1 << 60

func registerResourceLimitsInspector() {
	RegisterTool("get_resource_limits", "CPU/memory/pids limits of this process's cgroup (container quota), CPU throttling, OOM kills, pressure stall info and the open-files rlimit, with headroom warnings", nil, func(args map[string]any) (any, error) {
		return collectResourceLimits(), nil
	})
	RegisterToolWithContext("get_tcp_connection_states", "TCP sockets of the host by state (ESTABLISHED, CLOSE_WAIT, TIME_WAIT, ...) and the busiest remote endpoints; CLOSE_WAIT growth signals a connection leak", map[string]ToolParam{
		"limit": {Type: "integer", Description: "Max remote endpoints to return (default 10)", Required: false},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		limit := 10
		if v, ok := args["limit"].(float64); ok && v > 0 {
			limit = int(v)
		}
		return collectTCPStatesCtx(ctx, limit), nil
	})
}

// ---------- cgroup detection ----------

// detectCgroup locates this process's cgroup directories from /proc/self/cgroup.
func detectCgroup() cgroupPaths {
	data, err := os.ReadFile(procSelfCgroup)
	if err != nil {
		// Without procfs only a v2 root with controllers is usable.
		if isDir(filepath.Join(cgroupRoot, "cgroup.controllers")) {
			return cgroupPaths{version: "v2", cpuDir: cgroupRoot, memDir: cgroupRoot, pidsDir: cgroupRoot}
		}
		return cgroupPaths{}
	}
	var p cgroupPaths
	cpuMount, cpuRel, memRel, pidsRel := "", "", "", ""
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" { // unified hierarchy
			if dir := cgroupDir(parts[2]); dir != "" {
				return cgroupPaths{version: "v2", cpuDir: dir, memDir: dir, pidsDir: dir}
			}
			continue
		}
		controllers := strings.Split(parts[1], ",")
		for _, ctrl := range controllers {
			switch ctrl {
			case "cpu", "cpuacct":
				if cpuMount == "" {
					cpuMount, cpuRel = parts[1], parts[2]
				}
			case "memory":
				memRel = parts[2]
			case "pids":
				pidsRel = parts[2]
			}
		}
	}
	if cpuMount != "" {
		p.cpuDir = cgroupV1Dir(strings.Split(cpuMount, ","), cpuRel)
	}
	p.memDir = cgroupV1Dir([]string{"memory"}, memRel)
	p.pidsDir = cgroupV1Dir([]string{"pids"}, pidsRel)
	if p.cpuDir != "" || p.memDir != "" {
		p.version = "v1"
	}
	return p
}

// cgroupDir maps a unified-hierarchy path to a directory under cgroupRoot.
func cgroupDir(rel string) string {
	if rel == "" {
		return ""
	}
	dir := filepath.Join(cgroupRoot, rel)
	if isDir(dir) {
		return dir
	}
	return ""
}

// cgroupV1Dir finds the mount directory for a controller, trying the combined
// mount name first (e.g. "cpu,cpuacct") and then the first controller alone.
func cgroupV1Dir(controllers []string, rel string) string {
	if len(controllers) == 0 || rel == "" {
		return ""
	}
	for _, name := range []string{strings.Join(controllers, ","), controllers[0]} {
		if dir := filepath.Join(cgroupRoot, name, rel); isDir(dir) {
			return dir
		}
	}
	return ""
}

// ---------- cgroup file helpers ----------

func readTrim(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

// readIntFile returns the integer in a cgroup file. "max" and parse failures are
// reported as not ok so callers can render them as unlimited / missing.
func readIntFile(path string) (int64, bool) {
	s, ok := readTrim(path)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// readKVFile parses flat cgroup files such as cpu.stat ("nr_periods 100") into
// int64 values; lines that do not parse are skipped.
func readKVFile(path string) map[string]int64 {
	s, ok := readTrim(path)
	if !ok {
		return nil
	}
	out := map[string]int64{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			out[f[0]] = n
		}
	}
	return out
}

func kvOrNil(kv map[string]int64, key string) any {
	if v, ok := kv[key]; ok {
		return v
	}
	return nil
}

// readPSIAvg10 returns the avg10 value of the "some" line of a pressure file
// ("some avg10=1.25 avg60=... total=..."), or false when the file is absent.
func readPSIAvg10(path string) (float64, bool) {
	s, ok := readTrim(path)
	if !ok {
		return 0, false
	}
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		for _, tok := range strings.Fields(line)[1:] {
			if strings.HasPrefix(tok, "avg10=") {
				if v, err := strconv.ParseFloat(strings.TrimPrefix(tok, "avg10="), 64); err == nil {
					return v, true
				}
			}
		}
	}
	return 0, false
}

// ---------- get_resource_limits ----------

func collectResourceLimits() map[string]any {
	paths := detectCgroup()
	warnings := []string{}
	cpu := map[string]any{"quota_cores": nil, "quota_us": nil, "period_us": nil, "shares": nil, "nr_periods": nil, "nr_throttled": nil, "throttled_ms": nil, "throttle_ratio": nil}
	mem := map[string]any{"limit_bytes": nil, "usage_bytes": nil, "max_usage_bytes": nil, "usage_percent": nil, "oom_kills": nil}
	pids := map[string]any{"current": nil, "limit": nil}
	pressure := map[string]any{"cpu_some_avg10": nil, "memory_some_avg10": nil, "io_some_avg10": nil}
	rlimits := map[string]any{"open_files_soft": nil, "open_files_hard": nil}
	rlimitInto(rlimits)

	result := map[string]any{
		"platform":       runtime.GOOS,
		"available":      paths.version != "",
		"cgroup_version": nil,
		"cgroup_path":    nil,
		"cpu":            cpu,
		"memory":         mem,
		"pids":           pids,
		"pressure":       pressure,
		"rlimits":        rlimits,
		"warnings":       warnings,
	}
	if paths.version == "" {
		result["reason"] = "no cgroup found: container limits are only visible inside Linux cgroups (v1 or v2)"
		return result
	}
	result["cgroup_version"] = paths.version
	result["cgroup_path"] = paths.cpuDir

	// ---- CPU ----
	if paths.cpuDir != "" {
		if paths.version == "v2" {
			if s, ok := readTrim(filepath.Join(paths.cpuDir, "cpu.max")); ok {
				f := strings.Fields(s)
				if len(f) == 2 {
					if f[0] != "max" {
						if q, err := strconv.ParseInt(f[0], 10, 64); err == nil {
							cpu["quota_us"] = q
						}
					}
					if per, err := strconv.ParseInt(f[1], 10, 64); err == nil && per > 0 {
						cpu["period_us"] = per
					}
				}
			}
			if kv := readKVFile(filepath.Join(paths.cpuDir, "cpu.stat")); kv != nil {
				cpu["nr_periods"], cpu["nr_throttled"] = kvOrNil(kv, "nr_periods"), kvOrNil(kv, "nr_throttled")
				if t, ok := kv["throttled_usec"]; ok {
					cpu["throttled_ms"] = round2(float64(t) / 1000)
				}
			}
		} else {
			if q, ok := readIntFile(filepath.Join(paths.cpuDir, "cpu.cfs_quota_us")); ok && q > 0 {
				cpu["quota_us"] = q
			}
			if per, ok := readIntFile(filepath.Join(paths.cpuDir, "cpu.cfs_period_us")); ok && per > 0 {
				cpu["period_us"] = per
			}
			if s, ok := readIntFile(filepath.Join(paths.cpuDir, "cpu.shares")); ok {
				cpu["shares"] = s
			}
			if kv := readKVFile(filepath.Join(paths.cpuDir, "cpu.stat")); kv != nil {
				cpu["nr_periods"], cpu["nr_throttled"] = kvOrNil(kv, "nr_periods"), kvOrNil(kv, "nr_throttled")
				if t, ok := kv["throttled_time"]; ok {
					cpu["throttled_ms"] = round2(float64(t) / 1e6)
				}
			}
		}
		if q, ok := cpu["quota_us"].(int64); ok {
			if per, ok := cpu["period_us"].(int64); ok && per > 0 {
				cpu["quota_cores"] = round2(float64(q) / float64(per))
			}
		}
		if n, ok := cpu["nr_periods"].(int64); ok && n > 0 {
			if th, ok := cpu["nr_throttled"].(int64); ok {
				ratio := round2(float64(th) / float64(n))
				cpu["throttle_ratio"] = ratio
				if ratio >= 0.01 {
					warnings = append(warnings, fmt.Sprintf("CPU throttled in %.0f%% of periods (%v ms stalled so far): the CPU quota is saturated, expect latency spikes", ratio*100, cpu["throttled_ms"]))
				}
			}
		}
	}

	// ---- Memory ----
	if paths.memDir != "" {
		var limit, usage, peak int64
		var hasLimit, hasPeak bool
		if paths.version == "v2" {
			if s, ok := readTrim(filepath.Join(paths.memDir, "memory.max")); ok && s != "max" {
				if v, err := strconv.ParseInt(s, 10, 64); err == nil && v < unlimitedBytes {
					limit, hasLimit = v, true
				}
			}
			usage, _ = readIntFile(filepath.Join(paths.memDir, "memory.current"))
			if peak, hasPeak = readIntFile(filepath.Join(paths.memDir, "memory.peak")); !hasPeak {
				_, hasPeak = false, false
			}
			if kv := readKVFile(filepath.Join(paths.memDir, "memory.events")); kv != nil {
				mem["oom_kills"] = kvOrNil(kv, "oom_kill")
			}
		} else {
			if v, ok := readIntFile(filepath.Join(paths.memDir, "memory.limit_in_bytes")); ok && v < unlimitedBytes {
				limit, hasLimit = v, true
			}
			usage, _ = readIntFile(filepath.Join(paths.memDir, "memory.usage_in_bytes"))
			peak, hasPeak = readIntFile(filepath.Join(paths.memDir, "memory.max_usage_in_bytes"))
			if kv := readKVFile(filepath.Join(paths.memDir, "memory.oom_control")); kv != nil {
				mem["oom_kills"] = kvOrNil(kv, "oom_kill")
			}
		}
		if hasLimit {
			mem["limit_bytes"] = limit
			if limit > 0 {
				pct := round2(float64(usage) / float64(limit) * 100)
				mem["usage_percent"] = pct
				if pct >= 90 {
					warnings = append(warnings, fmt.Sprintf("Memory at %.0f%% of the cgroup limit (%d of %d bytes)", pct, usage, limit))
				}
			}
		}
		mem["usage_bytes"] = usage
		if hasPeak {
			mem["max_usage_bytes"] = peak
		}
		if k, ok := mem["oom_kills"].(int64); ok && k > 0 {
			warnings = append(warnings, fmt.Sprintf("%d OOM kill(s) recorded for this cgroup", k))
		}
	}

	// ---- PIDs ----
	if paths.pidsDir != "" {
		cur, okCur := readIntFile(filepath.Join(paths.pidsDir, "pids.current"))
		lim, okLim := readIntFile(filepath.Join(paths.pidsDir, "pids.max"))
		if okCur {
			pids["current"] = cur
		}
		if okLim {
			pids["limit"] = lim
		}
		if okCur && okLim && lim > 0 && float64(cur)/float64(lim) >= 0.9 {
			warnings = append(warnings, fmt.Sprintf("%d of %d allowed processes/threads in use", cur, lim))
		}
	}

	// ---- Pressure stall information (v2 only) ----
	if paths.version == "v2" {
		if v, ok := readPSIAvg10(filepath.Join(paths.cpuDir, "cpu.pressure")); ok {
			pressure["cpu_some_avg10"] = v
		}
		if v, ok := readPSIAvg10(filepath.Join(paths.memDir, "memory.pressure")); ok {
			pressure["memory_some_avg10"] = v
		}
		if v, ok := readPSIAvg10(filepath.Join(paths.memDir, "io.pressure")); ok {
			pressure["io_some_avg10"] = v
		}
	}
	// appends above may have reallocated: publish the final slice, not the
	// empty one captured when the map was built.
	result["warnings"] = warnings
	return result
}

// ---------- get_tcp_connection_states ----------

type tcpConn struct {
	Local, Remote, State string
}

var tcpStateNames = map[string]string{
	"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1", "05": "FIN_WAIT2",
	"06": "TIME_WAIT", "07": "CLOSE", "08": "CLOSE_WAIT", "09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING",
}

func collectTCPStates(limit int) map[string]any {
	return collectTCPStatesCtx(context.Background(), limit)
}

func collectTCPStatesCtx(ctx context.Context, limit int) map[string]any {
	conns, source, reason := readTCPConnectionsCtx(ctx)
	result := map[string]any{
		"platform":             runtime.GOOS,
		"available":            reason == "",
		"source":               source,
		"total":                len(conns),
		"by_state":             map[string]int{},
		"top_remote_endpoints": []map[string]any{},
		"warnings":             []string{},
	}
	if reason != "" {
		result["reason"] = reason
		return result
	}
	for k, v := range summarizeTCP(conns, limit) {
		result[k] = v
	}
	return result
}

// summarizeTCP aggregates sockets by state and by remote endpoint (listening
// sockets excluded) and derives leak / churn warnings.
func summarizeTCP(conns []tcpConn, limit int) map[string]any {
	byState, remotes := map[string]int{}, map[string]int{}
	for _, c := range conns {
		byState[c.State]++
		if c.State != "LISTEN" && c.Remote != "" {
			remotes[c.Remote]++
		}
	}
	keys := make([]string, 0, len(remotes))
	for k := range remotes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if remotes[keys[i]] != remotes[keys[j]] {
			return remotes[keys[i]] > remotes[keys[j]]
		}
		return keys[i] < keys[j]
	})
	top := []map[string]any{}
	for i, k := range keys {
		if i >= limit {
			break
		}
		top = append(top, map[string]any{"remote_address": k, "count": remotes[k]})
	}
	warnings := []string{}
	if cw := byState["CLOSE_WAIT"]; cw >= 50 {
		warnings = append(warnings, fmt.Sprintf("%d sockets in CLOSE_WAIT: the application is not closing connections (possible leak)", cw))
	}
	if tw := byState["TIME_WAIT"]; tw >= 1000 {
		warnings = append(warnings, fmt.Sprintf("%d sockets in TIME_WAIT: high churn of short-lived connections may exhaust ephemeral ports", tw))
	}
	for _, t := range top {
		if t["count"].(int) >= 200 {
			warnings = append(warnings, fmt.Sprintf("%d connections to %s", t["count"], t["remote_address"]))
			break
		}
	}
	return map[string]any{"total": len(conns), "by_state": byState, "top_remote_endpoints": top, "warnings": warnings}
}

// readTCPConnections lists the host's TCP sockets: procfs on Linux, netstat on
// macOS and Windows. reason is non-empty when no source could be read.
func readTCPConnections() (conns []tcpConn, source, reason string) {
	return readTCPConnectionsCtx(context.Background())
}

func readTCPConnectionsCtx(parentCtx context.Context) (conns []tcpConn, source, reason string) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if runtime.GOOS == "linux" {
		for _, p := range procNetTCPPaths {
			if parsed, err := parseProcNetTCP(p); err == nil {
				conns = append(conns, parsed...)
			}
		}
		if len(conns) > 0 {
			return conns, "procfs", ""
		}
		return nil, "procfs", "no TCP sockets found in procfs"
	}
	if netstatCommand == nil {
		return nil, "", "TCP connection states are only available on Linux, macOS and Windows"
	}
	ctx, cancel := context.WithTimeout(parentCtx, netstatTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, netstatCommand[0], netstatCommand[1:]...).Output()
	if err != nil {
		return nil, "netstat", "netstat failed: " + err.Error()
	}
	conns = parseNetstat(string(out))
	if len(conns) == 0 {
		// Honest "unknown" rather than a misleading "no connections": sandboxes
		// and some macOS setups hide the TCP table from netstat.
		return nil, "netstat", "netstat returned no TCP sockets (the TCP table may be hidden by a sandbox or OS policy)"
	}
	return conns, "netstat", ""
}

// parseProcNetTCP parses /proc/net/tcp (and tcp6): hex little-endian addresses
// and two-digit hex state codes.
func parseProcNetTCP(path string) ([]tcpConn, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := []tcpConn{}
	for _, line := range strings.Split(string(data), "\n")[1:] { // skip header
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		localIP, localPort, lok := parseProcAddr(f[1])
		remoteIP, remotePort, rok := parseProcAddr(f[2])
		if !lok || !rok {
			continue
		}
		out = append(out, tcpConn{
			Local:  net.JoinHostPort(localIP, localPort),
			Remote: net.JoinHostPort(remoteIP, remotePort),
			State:  tcpStateNames[f[3]],
		})
	}
	return out, nil
}

// parseProcAddr decodes "0100007F:0BB8" (IPv4) or 32 hex chars (IPv6) into IP
// and port strings; procfs stores each 32-bit word in little-endian order.
func parseProcAddr(s string) (ip, port string, ok bool) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return "", "", false
	}
	raw, err := hex.DecodeString(s[:i])
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return "", "", false
	}
	b := make([]byte, len(raw))
	for w := 0; w < len(raw); w += 4 {
		for k := 0; k < 4; k++ {
			b[w+k] = raw[w+3-k]
		}
	}
	p, err := strconv.ParseInt(s[i+1:], 16, 64)
	if err != nil {
		return "", "", false
	}
	return net.IP(b).String(), strconv.FormatInt(p, 10), true
}

// parseNetstat parses `netstat -an -p tcp` output:
//
//	macOS:   "tcp4  0  0  127.0.0.1.5432  127.0.0.1.52341  ESTABLISHED"
//	Windows: "TCP  127.0.0.1:5432  127.0.0.1:52341  ESTABLISHED"
func parseNetstat(out string) []tcpConn {
	conns := []tcpConn{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !strings.EqualFold(f[0], "tcp") && !(len(f) >= 6 && strings.EqualFold(strings.TrimRight(f[0], "46"), "tcp")) {
			continue
		}
		li, ri, si := 1, 2, 3 // Windows layout
		if len(f) >= 6 {
			li, ri, si = 3, 4, 5 // macOS layout (tcp4/tcp6, recv-q, send-q)
		}
		conns = append(conns, tcpConn{
			Local:  normalizeNetstatAddr(f[li]),
			Remote: normalizeNetstatAddr(f[ri]),
			State:  strings.ToUpper(f[si]),
		})
	}
	return conns
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// normalizeNetstatAddr turns "127.0.0.1.5432" / "::1.5432" into "ip:port" and
// wildcard endpoints ("*.*", "*.3000") into "".
func normalizeNetstatAddr(s string) string {
	if s == "" || strings.HasPrefix(s, "*") {
		return ""
	}
	if i := strings.LastIndex(s, ":"); i > 0 {
		if strings.HasSuffix(s[:i], "]") { // Windows "[::1]:port"
			return s
		}
		if !strings.Contains(s[:i], ":") && isDigits(s[i+1:]) { // Windows "127.0.0.1:port"
			return s
		}
	}
	if i := strings.LastIndex(s, "."); i > 0 {
		return s[:i] + ":" + s[i+1:]
	}
	return s
}
