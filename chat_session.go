package debugagent

import (
	"sync"
	"sync/atomic"
	"time"
)

// defaultMaxHistory is the per-session message cap unless configured otherwise.
const defaultMaxHistory = 100

// ChatSession manages conversation history and cumulative token usage.
type ChatSession struct {
	SessionID                  string
	Messages                   []chatMessage
	CreatedAt                  time.Time
	LastActiveAt               time.Time
	LastTokenUsage             *tokenUsage
	CumulativePromptTokens     int
	CumulativeCompletionTokens int

	// MaxHistory caps len(Messages); 0 means unlimited.
	MaxHistory int

	// lastActiveNano mirrors LastActiveAt for lock-free reads (eviction/TTL).
	lastActiveNano atomic.Int64

	// turnMu serializes engine turns and Clear on the same session so a
	// follow-up request after a cancelled turn waits for paired history writes.
	turnMu sync.Mutex
}

type tokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func NewChatSession(sessionID string) *ChatSession {
	now := time.Now()
	s := &ChatSession{
		SessionID:    sessionID,
		Messages:     []chatMessage{},
		CreatedAt:    now,
		LastActiveAt: now,
		MaxHistory:   defaultMaxHistory,
	}
	s.lastActiveNano.Store(now.UnixNano())
	return s
}

func (s *ChatSession) touch() {
	now := time.Now()
	s.LastActiveAt = now
	s.lastActiveNano.Store(now.UnixNano())
}

// LastActive returns the last activity time, safe for concurrent readers.
func (s *ChatSession) LastActive() time.Time {
	return time.Unix(0, s.lastActiveNano.Load())
}

func (s *ChatSession) AddMessage(msg chatMessage) {
	s.Messages = append(s.Messages, msg)
	s.trimHistory()
	s.touch()
}

func (s *ChatSession) ReplaceMessages(msgs []chatMessage) {
	s.Messages = msgs
	s.touch()
}

// trimHistory drops the oldest whole rounds until len(Messages) <= MaxHistory.
// Cuts only happen at a `user` message boundary so the remaining history never
// starts with an assistant tool_call or an orphaned tool result (which the LLM
// API rejects). If no safe cut point exists the history is left untouched.
func (s *ChatSession) trimHistory() {
	if s.MaxHistory <= 0 || len(s.Messages) <= s.MaxHistory {
		return
	}
	for len(s.Messages) > s.MaxHistory {
		cut := -1
		for i := 1; i < len(s.Messages); i++ {
			if s.Messages[i].Role == "user" {
				cut = i
				break
			}
		}
		if cut < 0 {
			return
		}
		s.Messages = s.Messages[cut:]
	}
}

func (s *ChatSession) RecordTokenUsage(usage *tokenUsage) {
	if usage == nil {
		return
	}
	s.LastTokenUsage = usage
	s.CumulativePromptTokens = usage.PromptTokens
	s.CumulativeCompletionTokens += usage.CompletionTokens
}

func (s *ChatSession) GetCurrentContextTokens() int {
	return s.CumulativePromptTokens
}

func (s *ChatSession) Clear() {
	s.Messages = []chatMessage{}
	s.LastTokenUsage = nil
	s.CumulativePromptTokens = 0
	s.CumulativeCompletionTokens = 0
	s.touch()
}
