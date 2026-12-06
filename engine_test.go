package debugagent

import (
	"testing"
	"time"
)

func sessionCount(e *DebugEngine) int {
	n := 0
	e.sessions.Range(func(k, v any) bool { n++; return true })
	return n
}

func TestSessionCapEvictsLeastRecentlyActive(t *testing.T) {
	e := NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.MaxSessions = 2 }))
	s1 := e.getOrCreateSession("s1")
	s1.lastActiveNano.Store(time.Now().Add(-time.Hour).UnixNano()) // make s1 the oldest
	e.getOrCreateSession("s2")
	e.getOrCreateSession("s3")
	if n := sessionCount(e); n != 2 {
		t.Fatalf("sessions = %d, want 2", n)
	}
	if _, ok := e.sessions.Load("s1"); ok {
		t.Errorf("least-recently-active session s1 was not evicted")
	}
	for _, id := range []string{"s2", "s3"} {
		if _, ok := e.sessions.Load(id); !ok {
			t.Errorf("session %s missing after eviction", id)
		}
	}
}

func TestSessionCapUnlimitedWhenZero(t *testing.T) {
	e := NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.MaxSessions = 0 }))
	for i := 0; i < 5; i++ {
		e.getOrCreateSession(string(rune('a' + i)))
	}
	if n := sessionCount(e); n != 5 {
		t.Errorf("sessions = %d, want 5 (no cap)", n)
	}
}

func TestSessionTTLStartsFreshHistory(t *testing.T) {
	e := NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.SessionTTLSeconds = 1 }))
	s := e.getOrCreateSession("t")
	s.AddMessage(chatMessage{Role: "user", Content: "old"})
	s.lastActiveNano.Store(time.Now().Add(-2 * time.Second).UnixNano())
	fresh := e.getOrCreateSession("t")
	if fresh == s {
		t.Fatalf("expired session was reused")
	}
	if len(fresh.Messages) != 0 {
		t.Errorf("fresh session messages = %d, want 0", len(fresh.Messages))
	}
	// Within the TTL the same session is returned.
	if again := e.getOrCreateSession("t"); again != fresh {
		t.Errorf("live session was replaced")
	}
}

func TestSessionTTLDisabledWhenZero(t *testing.T) {
	e := NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.SessionTTLSeconds = 0 }))
	s := e.getOrCreateSession("t")
	s.lastActiveNano.Store(time.Now().Add(-48 * time.Hour).UnixNano())
	if again := e.getOrCreateSession("t"); again != s {
		t.Errorf("session replaced although TTL is disabled")
	}
}

func TestSessionInheritsMaxHistoryFromConfig(t *testing.T) {
	e := NewDebugEngine(hardeningConfig(func(c *AgentConfig) { c.MaxHistoryMessages = 7 }))
	if got := e.getOrCreateSession("h").MaxHistory; got != 7 {
		t.Errorf("MaxHistory = %d, want 7", got)
	}
}
