package debugagent

import (
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RuntimeSwitch is the process-wide on/off gate of the agent.
//
// Without the opt-in (AgentConfig.RuntimeToggle) it is always open and the
// agent behaves exactly as before: DEBUG_AGENT_ENABLED=false at start-up is a
// hard-off that nothing can undo while the process runs.
//
// With the opt-in the gate can be closed and opened while the process runs,
// from two sources:
//
//   - a switch file (AgentConfig.EnabledFile) polled once a second - content
//     true/false, 1/0, yes/no, on/off, enabled/disabled; a missing, unreadable
//     or unparsable file keeps the last state;
//   - SetEnabled, for applications that drive the switch from their own admin
//     UI or config centre. The result sticks until the file content changes.
//
// While the gate is closed every agent endpoint answers 404 (before CORS,
// auth, rate limiting and body limits, so nothing of the agent is visible) and
// the flight recorder pauses. A request that already passed the gate finishes;
// sessions, history and the ring buffers are kept for when the gate reopens.
type runtimeSwitch struct {
	toggleable atomic.Bool
	open       atomic.Bool

	mu          sync.Mutex // guards file, lastContent, stop, warned
	file        string     // switch file, "" = no file polling
	lastContent string     // last content applied from the file
	stop        chan struct{}
	warned      string
}

// theSwitch starts open: the zero value of atomic.Bool is false, and tools
// may run without an engine ever being created.
var theSwitch = newOpenRuntimeSwitch()

func newOpenRuntimeSwitch() *runtimeSwitch {
	s := &runtimeSwitch{}
	s.open.Store(true)
	return s
}

// switchPollInterval is how often the switch file is re-read.
const switchPollInterval = time.Second

// configureRuntimeSwitch applies the opt-in and the switch file. It runs once
// per process: the first configuration wins, like the flight recorder.
func configureRuntimeSwitch(cfg *AgentConfig) {
	s := theSwitch
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.toggleable.Load() {
		// Already configured: a later mount neither re-reads the file nor
		// reopens a gate that was closed since.
		return
	}
	s.open.Store(true)
	s.toggleable.Store(cfg.RuntimeToggle)
	if !cfg.RuntimeToggle || cfg.EnabledFile == "" {
		return
	}
	s.file = cfg.EnabledFile
	// The file decides the initial state; when it cannot be read the agent
	// starts open (the operator asked for a toggle, not for "off").
	if content, ok := readSwitchFile(s.file); ok {
		if enabled, ok := parseSwitchContent(content); ok {
			s.lastContent = content
			s.open.Store(enabled)
		}
	}
	s.stop = make(chan struct{})
	go runSwitchPoller(s.stop)
}

// Enabled reports whether the agent currently serves requests and samples.
func Enabled() bool { return theSwitch.open.Load() }

// SetEnabled opens or closes the gate and reports whether the call had an
// effect. It is a no-op (false) unless RuntimeToggle was opted into: a
// hard-off agent (DEBUG_AGENT_ENABLED=false) can then also never be switched
// on from inside the process.
func SetEnabled(enabled bool) bool {
	s := theSwitch
	if !s.toggleable.Load() {
		return false
	}
	if s.open.Swap(enabled) != enabled {
		log.Printf("[debug-agent] runtime switch: agent %s (API)", onOff(enabled))
	}
	return true
}

// allows is the per-request/per-sample check.
func (s *runtimeSwitch) allows() bool { return s.open.Load() }

func runSwitchPoller(stop <-chan struct{}) {
	ticker := time.NewTicker(switchPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			theSwitch.pollSwitchFile(time.Now())
		case <-stop:
			return
		}
	}
}

// pollSwitchFile applies the file only when its content changed since the last
// application, so a programmatic SetEnabled is not overwritten every second.
func (s *runtimeSwitch) pollSwitchFile(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == "" {
		return
	}
	content, ok := readSwitchFile(s.file)
	if !ok {
		s.warnOncePer("read", "switch file %s cannot be read; the last state is kept", s.file)
		return
	}
	if content == s.lastContent {
		return
	}
	enabled, ok := parseSwitchContent(content)
	if !ok {
		s.warnOncePer("parse", "switch file %s holds %q (want true/false); the last state is kept", s.file, content)
		return
	}
	s.lastContent = content
	s.warned = ""
	if s.open.Swap(enabled) != enabled {
		log.Printf("[debug-agent] runtime switch: agent %s (file %s)", onOff(enabled), s.file)
	}
}

// warnOncePer logs each kind of problem once until a valid change is applied.
func (s *runtimeSwitch) warnOncePer(kind, format string, args ...any) {
	if s.warned == kind {
		return
	}
	s.warned = kind
	log.Printf("[debug-agent] runtime switch: "+format, args...)
}

// readSwitchFile returns the trimmed content; ok is false when it cannot be read.
func readSwitchFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

// parseSwitchContent maps the file content onto on/off.
func parseSwitchContent(content string) (enabled, ok bool) {
	switch strings.ToLower(content) {
	case "true", "1", "yes", "on", "enabled":
		return true, true
	case "false", "0", "no", "off", "disabled":
		return false, true
	}
	return false, false
}

func onOff(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

// resetRuntimeSwitch restores the package state between tests.
func resetRuntimeSwitch(toggleable bool) {
	s := theSwitch
	s.mu.Lock()
	if s.stop != nil {
		close(s.stop)
	}
	s.file, s.lastContent, s.warned, s.stop = "", "", "", nil
	s.mu.Unlock()
	s.toggleable.Store(toggleable)
	s.open.Store(true)
}
