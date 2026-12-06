package debugagent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// withCgroup points the inspector at a fake filesystem for one test.
func withCgroup(t *testing.T, files map[string]string, selfCgroup string) {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	selfPath := filepath.Join(root, "self", "cgroup")
	if selfCgroup != "" {
		if err := os.MkdirAll(filepath.Dir(selfPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(selfPath, []byte(selfCgroup), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldRoot, oldSelf := cgroupRoot, procSelfCgroup
	cgroupRoot, procSelfCgroup = root, selfPath
	t.Cleanup(func() { cgroupRoot, procSelfCgroup = oldRoot, oldSelf })
}

func sub(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("%v is not an object: %T", key, m[key])
	}
	return v
}

func wantWarnings(t *testing.T, m map[string]any, substrings ...string) {
	t.Helper()
	joined := ""
	for _, w := range m["warnings"].([]string) {
		joined += w + "\n"
	}
	for _, s := range substrings {
		if !strings.Contains(joined, s) {
			t.Errorf("warnings missing %q in:\n%s", s, joined)
		}
	}
}

func activeEntries(t *testing.T, m map[string]any) []activeEntry {
	t.Helper()
	reqs, ok := m["requests"].([]activeEntry)
	if !ok {
		t.Fatalf("requests has unexpected type %T", m["requests"])
	}
	return reqs
}

func TestResourceLimitsCgroupV2(t *testing.T) {
	withCgroup(t, map[string]string{
		"app/cpu.max":         "150000 100000",
		"app/cpu.stat":        "usage_usec 1000\nuser_usec 600\nnr_periods 100\nnr_throttled 10\nthrottled_usec 50000\n",
		"app/cpu.pressure":    "some avg10=1.25 avg60=0.50 avg300=0.10 total=1000000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"app/memory.max":      "200000000",
		"app/memory.current":  "190000000",
		"app/memory.peak":     "195000000",
		"app/memory.events":   "low 0\nhigh 0\nmax 1\noom 1\noom_kill 2\n",
		"app/memory.pressure": "some avg10=0.40 avg60=0.10 avg300=0.02 total=5000\n",
		"app/io.pressure":     "some avg10=0.10 avg60=0.02 avg300=0.00 total=200\n",
		"app/pids.current":    "50",
		"app/pids.max":        "100",
	}, "12:cpu,cpuacct:/x\n0::/app\n")

	res, _ := ExecuteTool("get_resource_limits", nil).(map[string]any)
	if res["available"] != true || res["cgroup_version"] != "v2" {
		t.Fatalf("cgroup not detected: %v / %v", res["available"], res["cgroup_version"])
	}
	cpu := sub(t, res, "cpu")
	if cpu["quota_cores"] != 1.5 || cpu["quota_us"] != int64(150000) || cpu["period_us"] != int64(100000) {
		t.Errorf("cpu quota = %v / %v / %v", cpu["quota_cores"], cpu["quota_us"], cpu["period_us"])
	}
	if cpu["nr_periods"] != int64(100) || cpu["nr_throttled"] != int64(10) || cpu["throttled_ms"] != 50.0 || cpu["throttle_ratio"] != 0.1 {
		t.Errorf("cpu throttling = %v", cpu)
	}
	mem := sub(t, res, "memory")
	if mem["limit_bytes"] != int64(200000000) || mem["usage_bytes"] != int64(190000000) || mem["max_usage_bytes"] != int64(195000000) {
		t.Errorf("memory = %v", mem)
	}
	if mem["usage_percent"] != 95.0 || mem["oom_kills"] != int64(2) {
		t.Errorf("memory percent / oom = %v / %v", mem["usage_percent"], mem["oom_kills"])
	}
	pids := sub(t, res, "pids")
	if pids["current"] != int64(50) || pids["limit"] != int64(100) {
		t.Errorf("pids = %v", pids)
	}
	press := sub(t, res, "pressure")
	if press["cpu_some_avg10"] != 1.25 || press["memory_some_avg10"] != 0.40 || press["io_some_avg10"] != 0.10 {
		t.Errorf("pressure = %v", press)
	}
	wantWarnings(t, res, "CPU throttled in 10%", "Memory at 95%", "2 OOM kill")
	for _, k := range []string{"open_files_soft", "open_files_hard"} {
		if sub(t, res, "rlimits")[k] == nil && runtime.GOOS != "windows" {
			t.Errorf("rlimits.%s not reported", k)
		}
	}
}

func TestResourceLimitsCgroupV1Unlimited(t *testing.T) {
	withCgroup(t, map[string]string{
		"cpu,cpuacct/app/cpu.cfs_quota_us":  "-1",
		"cpu,cpuacct/app/cpu.cfs_period_us": "100000",
		"cpu,cpuacct/app/cpu.shares":        "512",
		"cpu,cpuacct/app/cpu.stat":          "nr_periods 50\nnr_throttled 0\nthrottled_time 0\n",
		"memory/app/memory.limit_in_bytes":  "9223372036854771712",
		"memory/app/memory.usage_in_bytes":  "123456",
		"memory/app/memory.oom_control":     "oom_kill_disable 0\nunder_oom 0\noom_kill 3\n",
		"pids/app/pids.current":             "10",
		"pids/app/pids.max":                 "max",
	}, "3:cpu,cpuacct:/app\n4:blkio:/app\n5:memory:/app\n6:pids:/app\n")

	res, _ := ExecuteTool("get_resource_limits", nil).(map[string]any)
	if res["cgroup_version"] != "v1" {
		t.Fatalf("version = %v", res["cgroup_version"])
	}
	cpu := sub(t, res, "cpu")
	if cpu["quota_us"] != nil || cpu["quota_cores"] != nil || cpu["period_us"] != int64(100000) || cpu["shares"] != int64(512) {
		t.Errorf("unlimited v1 cpu = %v", cpu)
	}
	if cpu["throttle_ratio"] != 0.0 {
		t.Errorf("throttle_ratio = %v", cpu["throttle_ratio"])
	}
	mem := sub(t, res, "memory")
	if mem["limit_bytes"] != nil || mem["usage_percent"] != nil || mem["usage_bytes"] != int64(123456) || mem["oom_kills"] != int64(3) {
		t.Errorf("unlimited v1 memory = %v", mem)
	}
	pids := sub(t, res, "pids")
	if pids["limit"] != nil || pids["current"] != int64(10) {
		t.Errorf("pids.max should be unlimited: %v", pids)
	}
	wantWarnings(t, res, "3 OOM kill")
	if len(res["warnings"].([]string)) != 1 {
		t.Errorf("unexpected extra warnings: %v", res["warnings"])
	}
}

func TestResourceLimitsUnavailable(t *testing.T) {
	withCgroup(t, map[string]string{}, "")
	res, _ := ExecuteTool("get_resource_limits", nil).(map[string]any)
	if res["available"] != false || res["reason"] == nil {
		t.Fatalf("expected unavailable + reason, got %v", res)
	}
	for _, k := range []string{"cpu", "memory", "pids", "pressure"} {
		for f, v := range sub(t, res, k) {
			if v != nil {
				t.Errorf("%s.%s should be nil when unavailable: %v", k, f, v)
			}
		}
	}
}

func TestResourceLimitsToleratePartialCgroup(t *testing.T) {
	// A cgroup directory that exists but with files missing must not panic.
	withCgroup(t, map[string]string{"app/note": "nothing useful"}, "0::/app")
	res, _ := ExecuteTool("get_resource_limits", nil).(map[string]any)
	if res["available"] != true {
		t.Fatalf("cgroup dir should be detected")
	}
	if len(res["warnings"].([]string)) != 0 {
		t.Errorf("no warnings expected for an unknown cgroup: %v", res["warnings"])
	}
}

func TestParseProcAddr(t *testing.T) {
	cases := map[string][2]string{
		"0100007F:0BB8":                         {"127.0.0.1", "3000"},
		"00000000:0000":                         {"0.0.0.0", "0"},
		"00000000000000000000000001000000:1F90": {"::1", "8080"},
		"0000000000000000FFFF00000100007F:0035": {"127.0.0.1", "53"},
	}
	for in, want := range cases {
		ip, port, ok := parseProcAddr(in)
		if !ok || ip != want[0] || port != want[1] {
			t.Errorf("parseProcAddr(%s) = %q, %q, %v; want %q, %q", in, ip, port, ok, want[0], want[1])
		}
	}
	if _, _, ok := parseProcAddr("zz:1"); ok {
		t.Errorf("invalid hex accepted")
	}
}

func TestParseProcNetTCP(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tcp")
	body := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:0BB8 0A0A0A0A:1538 01 00000000:00000000 00:00000000 00000000 1000        0 12345 1\n" +
		"   1: 0100007F:0BB8 0A0A0A0A:1538 08 00000000:00000000 00:00000000 00000000 1000        0 12346 1\n" +
		"   2: 0100007F:C350 0A0A0A0A:1538 06 00000000:00000000 00:00000000 00000000 1000        0 12347 1\n" +
		"   3: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000        0 12348 1\n" +
		"garbage line\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	conns, err := parseProcNetTCP(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []tcpConn{
		{"127.0.0.1:3000", "10.10.10.10:5432", "ESTABLISHED"},
		{"127.0.0.1:3000", "10.10.10.10:5432", "CLOSE_WAIT"},
		{"127.0.0.1:50000", "10.10.10.10:5432", "TIME_WAIT"},
		{"0.0.0.0:3000", "0.0.0.0:0", "LISTEN"},
	}
	if len(conns) != len(want) {
		t.Fatalf("parsed %d connections: %+v", len(conns), conns)
	}
	for i := range want {
		if conns[i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, conns[i], want[i])
		}
	}
}

func TestParseNetstat(t *testing.T) {
	mac := "Active Internet connections\nProto Recv-Q Send-Q  Local Address          Foreign Address        (state)\n" +
		"tcp4       0      0  127.0.0.1.5432         10.0.0.5.52341         ESTABLISHED\n" +
		"tcp6       0      0  ::1.5432              ::1.52341              CLOSE_WAIT\n" +
		"tcp4      0      0  *.3000                *.*                   LISTEN\n" +
		"udp4       0      0  *.*                   *.*\n"
	win := "\nActive Connections\n\n  Proto  Local Address          Foreign Address        State\n" +
		"  TCP    127.0.0.1:5432         10.0.0.5:52341          ESTABLISHED\n" +
		"  TCP    [::1]:3000             [::1]:52341              ESTABLISHED\n"
	got := parseNetstat(mac)
	want := []tcpConn{
		{"127.0.0.1:5432", "10.0.0.5:52341", "ESTABLISHED"},
		{"::1:5432", "::1:52341", "CLOSE_WAIT"},
		{"", "", "LISTEN"},
	}
	if len(got) != len(want) {
		t.Fatalf("mac: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("mac line %d = %+v want %+v", i, got[i], want[i])
		}
	}
	got = parseNetstat(win)
	if len(got) != 2 || got[0].Remote != "10.0.0.5:52341" || got[1].Local != "[::1]:3000" {
		t.Errorf("windows parse = %+v", got)
	}
}

func TestSummarizeTCP(t *testing.T) {
	conns := []tcpConn{}
	for i := 0; i < 60; i++ {
		conns = append(conns, tcpConn{Local: "10.0.0.2:40000", Remote: "10.0.0.9:5432", State: "CLOSE_WAIT"})
	}
	for i := 0; i < 3; i++ {
		conns = append(conns, tcpConn{Local: "10.0.0.2:40001", Remote: "10.0.0.9:6379", State: "ESTABLISHED"})
	}
	conns = append(conns, tcpConn{Local: "0.0.0.0:3000", Remote: "0.0.0.0:0", State: "LISTEN"})

	res := summarizeTCP(conns, 1)
	byState := res["by_state"].(map[string]int)
	if byState["CLOSE_WAIT"] != 60 || byState["ESTABLISHED"] != 3 || byState["LISTEN"] != 1 || res["total"] != 64 {
		t.Errorf("by_state = %v total=%v", byState, res["total"])
	}
	top := res["top_remote_endpoints"].([]map[string]any)
	if len(top) != 1 || top[0]["remote_address"] != "10.0.0.9:5432" || top[0]["count"] != 60 {
		t.Errorf("limit / ordering not honoured: %v", top)
	}
	wantWarnings(t, res, "60 sockets in CLOSE_WAIT")

	full := summarizeTCP(conns, 10)["top_remote_endpoints"].([]map[string]any)
	if len(full) != 2 {
		t.Errorf("LISTEN sockets must not appear as remote endpoints: %v", full)
	}

	none := summarizeTCP(nil, 10)
	if none["total"] != 0 || len(none["warnings"].([]string)) != 0 {
		t.Errorf("empty summary = %v", none)
	}
}

func TestTCPStatesToolRunsOnThisPlatform(t *testing.T) {
	res, _ := ExecuteTool("get_tcp_connection_states", map[string]any{"limit": 3.0}).(map[string]any)
	if res["platform"] != runtime.GOOS || res["available"] == nil {
		t.Fatalf("unexpected shape: %v", res)
	}
	if res["available"] == true {
		if _, ok := res["by_state"].(map[string]int); !ok {
			t.Errorf("by_state missing: %v", res)
		}
		if len(res["top_remote_endpoints"].([]map[string]any)) > 3 {
			t.Errorf("limit ignored: %v", res["top_remote_endpoints"])
		}
	} else if res["reason"] == nil {
		t.Errorf("unavailable without reason: %v", res)
	}
}

func withActive(t *testing.T, table map[uint64]*activeRequest) {
	t.Helper()
	activeMu.Lock()
	saved := activeByID
	activeByID = table
	activeMu.Unlock()
	t.Cleanup(func() { activeMu.Lock(); activeByID = saved; activeMu.Unlock() })
}

func TestActiveRequestsLifecycle(t *testing.T) {
	withActive(t, map[uint64]*activeRequest{})

	endA := BeginRequest("GET", "/slow", "10.0.0.1")
	endB := BeginRequest("POST", "/fast", "10.0.0.2")
	time.Sleep(15 * time.Millisecond)
	endB(200)

	res, _ := ExecuteTool("get_active_requests", nil).(map[string]any)
	if res["total"] != 1 {
		t.Fatalf("total = %v, want 1 (the finished request must be gone)", res["total"])
	}
	reqs := activeEntries(t, res)
	if len(reqs) != 1 || reqs[0].Path != "/slow" || reqs[0].Method != "GET" || reqs[0].Client != "10.0.0.1" {
		t.Fatalf("in-flight request = %+v", reqs)
	}
	if reqs[0].AgeMs < 10 || res["oldest_age_ms"].(float64) < 10 {
		t.Errorf("age not advancing: %+v", res)
	}
	// min_duration_ms filters the list but keeps the real total.
	filtered, _ := ExecuteTool("get_active_requests", map[string]any{"min_duration_ms": 3600000.0}).(map[string]any)
	if len(activeEntries(t, filtered)) != 0 || filtered["total"] != 1 {
		t.Errorf("filter should hide young requests but keep total: %v", filtered)
	}

	// Ending twice records once; the ring buffer receives the real duration.
	before := len(httpBufferSnapshot())
	endA(500)
	endA(500)
	after := httpBufferSnapshot()
	if len(after) != before+1 {
		t.Fatalf("ring buffer grew by %d, want 1", len(after)-before)
	}
	last := after[len(after)-1]
	if last.Path != "/slow" || last.Status != 500 || last.DurationMs < 10 {
		t.Errorf("recorded %+v", last)
	}
	empty, _ := ExecuteTool("get_active_requests", nil).(map[string]any)
	if empty["total"] != 0 || len(empty["warnings"].([]string)) != 0 {
		t.Errorf("expected no active requests: %v", empty)
	}
}

func TestActiveRequestsStuckWarning(t *testing.T) {
	withActive(t, map[uint64]*activeRequest{999: {id: 999, method: "GET", path: "/hung", started: time.Now().Add(-45 * time.Second)}})
	res, _ := ExecuteTool("get_active_requests", nil).(map[string]any)
	wantWarnings(t, res, "1 request(s) in flight for more than 30 s")
}

func TestNewToolsAreReadOnlyAndCategorised(t *testing.T) {
	for _, n := range []string{"get_resource_limits", "get_tcp_connection_states", "get_active_requests"} {
		if registry.tools[n] == nil || registry.tools[n].Mutating {
			t.Errorf("%s missing or marked mutating", n)
		}
	}
	cases := map[string]string{"get_resource_limits": "System Info", "get_tcp_connection_states": "Network", "get_active_requests": "HTTP Requests"}
	for name, want := range cases {
		if got := extractCategory(name); got != want {
			t.Errorf("extractCategory(%s) = %q, want %q", name, got, want)
		}
	}
}
