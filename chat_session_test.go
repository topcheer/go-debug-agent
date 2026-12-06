package debugagent

import (
	"testing"
	"time"
)

func roles(msgs []chatMessage) string {
	s := ""
	for _, m := range msgs {
		s += m.Role[:1]
	}
	return s
}

func TestHistoryTrimCutsAtUserBoundary(t *testing.T) {
	s := NewChatSession("t")
	s.MaxHistory = 4
	// user, assistant(tool_calls), tool, user, assistant, tool
	msgs := []chatMessage{
		{Role: "user"},
		{Role: "assistant", ToolCalls: []toolCall{{ID: "1"}}},
		{Role: "tool"},
		{Role: "user"},
		{Role: "assistant"},
		{Role: "tool"},
	}
	for _, m := range msgs {
		s.AddMessage(m)
	}
	if got := roles(s.Messages); got != "uat" {
		t.Errorf("after trim roles = %q, want \"uat\" (never starting with a tool result)", got)
	}
	if s.Messages[0].Role != "user" {
		t.Errorf("first kept message role = %q, want user", s.Messages[0].Role)
	}
}

func TestHistoryTrimKeepsEverythingWhenNoSafeCut(t *testing.T) {
	s := NewChatSession("t")
	s.MaxHistory = 2
	for _, m := range []chatMessage{{Role: "assistant"}, {Role: "tool"}, {Role: "assistant"}, {Role: "tool"}} {
		s.AddMessage(m)
	}
	if len(s.Messages) != 4 {
		t.Errorf("len = %d, want 4 (no user boundary to cut at)", len(s.Messages))
	}
}

func TestHistoryUnlimitedWhenZero(t *testing.T) {
	s := NewChatSession("t")
	s.MaxHistory = 0
	for i := 0; i < 250; i++ {
		s.AddMessage(chatMessage{Role: "user"})
	}
	if len(s.Messages) != 250 {
		t.Errorf("len = %d, want 250", len(s.Messages))
	}
}

func TestLastActiveIsReadableWithoutLock(t *testing.T) {
	s := NewChatSession("t")
	past := time.Now().Add(-2 * time.Hour)
	s.lastActiveNano.Store(past.UnixNano())
	if s.LastActive().Before(past) || s.LastActive().After(past.Add(time.Second)) {
		t.Errorf("LastActive = %v, want ~%v", s.LastActive(), past)
	}
}
