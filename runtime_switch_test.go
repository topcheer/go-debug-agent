package debugagent

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// runtimeSwitchConfig returns a config that opts into the runtime switch and
// resets the package-level switch when the test ends.
func runtimeSwitchConfig(t *testing.T, mut func(*AgentConfig)) *AgentConfig {
	t.Helper()
	resetRuntimeSwitch(false)
	t.Cleanup(func() { resetRuntimeSwitch(false) })
	cfg := hardeningConfig(func(c *AgentConfig) {
		c.RuntimeToggle = true
		if mut != nil {
			mut(c)
		}
	})
	return cfg
}

func expectStatus(t *testing.T, h http.Handler, method, path string, want int) {
	t.Helper()
	if rec := doRequest(t, h, method, path, "", nil); rec.Code != want {
		t.Errorf("%s %s = %d, want %d", method, path, rec.Code, want)
	}
}

// agentPaths are the endpoints that must all disappear when the gate closes,
// with the status each answers while the agent is open.
var agentPaths = []struct {
	method, path string
	open         int
}{
	{http.MethodGet, "/agent", http.StatusOK},
	{http.MethodGet, "/agent/", http.StatusOK},
	{http.MethodGet, "/agent/api/health", http.StatusOK},
	{http.MethodGet, "/agent/api/tools", http.StatusOK},
	{http.MethodPost, "/agent/api/chat", http.StatusBadRequest}, // empty body is rejected before the LLM is used
	{http.MethodOptions, "/agent/api/chat", http.StatusNoContent},
}

func TestRuntimeSwitchNeedsOptIn(t *testing.T) {
	resetRuntimeSwitch(false)
	t.Cleanup(func() { resetRuntimeSwitch(false) })
	h := Middleware(hardeningConfig(nil))
	if SetEnabled(false) {
		t.Error("SetEnabled reported an effect without RuntimeToggle")
	}
	if !Enabled() {
		t.Error("agent switched off without the RuntimeToggle opt-in")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusOK)
}

func TestRuntimeSwitchTogglesEveryEndpoint(t *testing.T) {
	h := Middleware(runtimeSwitchConfig(t, nil))
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusOK)

	if !SetEnabled(false) {
		t.Fatal("SetEnabled(false) had no effect with RuntimeToggle")
	}
	if Enabled() {
		t.Error("Enabled() true after SetEnabled(false)")
	}
	for _, p := range agentPaths {
		expectStatus(t, h, p.method, p.path, http.StatusNotFound)
	}

	if !SetEnabled(true) {
		t.Fatal("SetEnabled(true) had no effect")
	}
	for _, p := range agentPaths {
		expectStatus(t, h, p.method, p.path, p.open)
	}
}

func TestSecondMountKeepsClosedGate(t *testing.T) {
	h := Middleware(runtimeSwitchConfig(t, nil))
	SetEnabled(false)
	// A second mount in the same process (another base path, a test, an app
	// that mounts twice) must behave like the first configuration won.
	Middleware(hardeningConfig(func(c *AgentConfig) {
		c.RuntimeToggle = true
		c.BasePath = "/debug"
	}))
	if Enabled() {
		t.Error("a second mount reopened a gate that was closed")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusNotFound)
}

func TestRuntimeSwitchPrecedesAuth(t *testing.T) {
	// With a key configured an open agent answers 401 without the key; a closed
	// one answers 404, so the closed state reveals nothing about the agent.
	h := Middleware(runtimeSwitchConfig(t, func(c *AgentConfig) { c.APIKey = "secret" }))
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusUnauthorized)
	SetEnabled(false)
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusNotFound)
	SetEnabled(true)
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusUnauthorized)
}

func TestHardOffIgnoresRuntimeSwitch(t *testing.T) {
	file := filepath.Join(t.TempDir(), "enabled")
	if err := os.WriteFile(file, []byte("true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := Middleware(runtimeSwitchConfig(t, func(c *AgentConfig) {
		c.Enabled = false
		c.EnabledFile = file
	}))
	for _, p := range agentPaths {
		expectStatus(t, h, p.method, p.path, http.StatusNotFound)
	}
	if SetEnabled(true) {
		t.Error("a hard-off agent (Enabled=false) could be switched on from inside the process")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusNotFound)
}

func TestRuntimeSwitchFileIsSourceOfTruth(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "enabled")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The file decides the initial state: the agent starts closed.
	write("false\n")
	h := Middleware(runtimeSwitchConfig(t, func(c *AgentConfig) { c.EnabledFile = file }))
	if Enabled() {
		t.Error("agent started open although the switch file said false")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusNotFound)

	// A changed file opens it again.
	write("on")
	theSwitch.pollSwitchFile(time.Now())
	if !Enabled() {
		t.Error("switch file \"on\" did not open the gate")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusOK)

	// A programmatic change sticks while the file content stays the same.
	SetEnabled(false)
	theSwitch.pollSwitchFile(time.Now())
	if Enabled() {
		t.Error("an unchanged switch file overrode SetEnabled(false)")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusNotFound)

	// Missing, empty and unparsable files keep the last state.
	for _, content := range []string{"", "maybe", "  "} {
		write(content)
		theSwitch.pollSwitchFile(time.Now())
		if Enabled() {
			t.Errorf("switch file %q (state was closed) opened the gate", content)
		}
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	theSwitch.pollSwitchFile(time.Now())
	if Enabled() {
		t.Error("a removed switch file opened the gate")
	}

	write("1")
	theSwitch.pollSwitchFile(time.Now())
	if !Enabled() {
		t.Error("switch file \"1\" did not open the gate")
	}
}

func TestRuntimeSwitchFileStartsWithoutFile(t *testing.T) {
	// The operator asked for a toggle, not for "off": no file yet means open.
	file := filepath.Join(t.TempDir(), "enabled")
	h := Middleware(runtimeSwitchConfig(t, func(c *AgentConfig) { c.EnabledFile = file }))
	if !Enabled() {
		t.Error("agent started closed with a switch file that does not exist yet")
	}
	expectStatus(t, h, http.MethodGet, "/agent/api/health", http.StatusOK)
}

func TestRuntimeSwitchPollerNoticesFileWithinInterval(t *testing.T) {
	file := filepath.Join(t.TempDir(), "enabled")
	Middleware(runtimeSwitchConfig(t, func(c *AgentConfig) { c.EnabledFile = file }))
	if err := os.WriteFile(file, []byte("off\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for Enabled() {
		if time.Now().After(deadline) {
			t.Fatal("the poller did not notice the switch file within 3 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(file, []byte("yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for !Enabled() {
		if time.Now().After(deadline) {
			t.Fatal("the poller did not notice the switch file turning the agent back on")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSamplerPausesWhileSwitchClosed(t *testing.T) {
	calls := 0
	previous := historyCollect
	historyCollect = func() MetricSample {
		calls++
		return MetricSample{}
	}
	t.Cleanup(func() { historyCollect = previous })

	Middleware(runtimeSwitchConfig(t, nil))
	sampleMetrics()
	first := calls
	SetEnabled(false)
	sampleMetrics()
	sampleMetrics()
	if calls != first {
		t.Errorf("the recorder took %d sample(s) while the switch was closed", calls-first)
	}
	SetEnabled(true)
	sampleMetrics()
	if calls != first+1 {
		t.Errorf("the recorder took %d sample(s) after the switch reopened, want 1", calls-first)
	}
}
