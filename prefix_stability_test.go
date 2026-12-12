package debugagent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

func schemaToolNames(schemas []map[string]any) []string {
	names := make([]string, 0, len(schemas))
	for _, s := range schemas {
		fn, _ := s["function"].(map[string]any)
		if n, ok := fn["name"].(string); ok {
			names = append(names, n)
		}
	}
	return names
}

func TestAllSchemasSortedRegardlessOfRegistrationOrder(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })
	SetAllowMutating(false)

	// Built-in registry must always be sorted by name across repeated calls.
	for i := range 10 {
		names := schemaToolNames(AllSchemas())
		if !sort.StringsAreSorted(names) {
			t.Fatalf("call %d: AllSchemas() not sorted by name; first 5 = %v", i, names[:min(5, len(names))])
		}
	}

	// Snapshot and restore global registry so we can test arbitrary registration orders in isolation.
	registry.mu.Lock()
	saved := make(map[string]*ToolDefinition, len(registry.tools))
	for k, v := range registry.tools {
		saved[k] = v
	}
	registry.mu.Unlock()
	t.Cleanup(func() {
		registry.mu.Lock()
		registry.tools = saved
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	})

	params := map[string]ToolParam{
		"z_param": {Type: "string", Description: "z", Required: true},
		"a_param": {Type: "string", Description: "a", Required: true},
		"m_param": {Type: "string", Description: "m", Required: true},
	}
	noop := func(args map[string]any) (any, error) { return "ok", nil }

	orders := [][]string{
		{"z_tool", "a_tool", "m_tool", "b_tool"},
		{"m_tool", "b_tool", "z_tool", "a_tool"},
		{"b_tool", "z_tool", "a_tool", "m_tool"},
	}

	var firstJSON []byte
	for idx, order := range orders {
		registry.mu.Lock()
		registry.tools = make(map[string]*ToolDefinition)
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
		for _, name := range order {
			RegisterTool(name, "desc "+name, params, noop)
		}
		schemas := AllSchemas()
		gotNames := schemaToolNames(schemas)
		wantNames := []string{"a_tool", "b_tool", "m_tool", "z_tool"}
		if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
			t.Fatalf("order %d: AllSchemas names = %v, want %v", idx, gotNames, wantNames)
		}

		// Required parameter list must also be sorted for deterministic JSON.
		fn := schemas[0]["function"].(map[string]any)
		p := fn["parameters"].(map[string]any)
		req := p["required"].([]string)
		if !sort.StringsAreSorted(req) {
			t.Errorf("order %d: required params not sorted: %v", idx, req)
		}

		encoded, err := json.Marshal(schemas)
		if err != nil {
			t.Fatalf("json.Marshal(schemas): %v", err)
		}
		if idx == 0 {
			firstJSON = encoded
		} else if string(encoded) != string(firstJSON) {
			t.Errorf("order %d: serialized schemas differ across registration orders", idx)
		}
	}
}

type noopChatCallback struct{}

func (noopChatCallback) OnContent(string)                  {}
func (noopChatCallback) OnToolStart(string, string)        {}
func (noopChatCallback) OnToolResult(string, string)       {}
func (noopChatCallback) OnComplete()                       {}
func (noopChatCallback) OnError(string)                    {}
func (noopChatCallback) OnContextCompressed(int, int, int) {}

func TestConsecutiveRequestsHaveByteIdenticalPrefix(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })
	SetAllowMutating(false)

	// Log exact byte sizes for measurement (read-only default and mutating enabled).
	roToolsBytes, _ := json.Marshal(AllSchemas())
	roPrompt := NewSystemPromptBuilder().Build()
	SetAllowMutating(true)
	allToolsBytes, _ := json.Marshal(AllSchemas())
	allPrompt := NewSystemPromptBuilder().Build()
	SetAllowMutating(false)

	t.Logf("MEASURE read-only (%d tools): tools_json=%d bytes, system_prompt=%d bytes",
		len(AllSchemas()), len(roToolsBytes), len(roPrompt))
	t.Logf("MEASURE all-tools (mutating on): tools_json=%d bytes, system_prompt=%d bytes",
		len(allToolsBytes), len(allPrompt))

	var mu sync.Mutex
	var recorded [][]byte
	callCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		callCount++
		n := callCount
		recorded = append(recorded, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if n == 1 {
			// First round of chat 1: issue a tool call so the engine executes a second round.
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_runtime_info","arguments":"{}"}}]}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.LLM.BaseURL = srv.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 5
		c.LLM.TimeoutSeconds = 10
	})
	engine := NewDebugEngine(cfg)

	// Two consecutive chats: chat 1 takes 2 LLM rounds, chat 2 takes 1 LLM round = 3 LLM requests.
	engine.Chat("first question", "sess-1", noopChatCallback{})
	engine.Chat("second question", "sess-2", noopChatCallback{})

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 3 {
		t.Fatalf("recorded %d LLM requests, want 3", len(recorded))
	}

	type wireReq struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools json.RawMessage `json:"tools"`
	}

	var first wireReq
	if err := json.Unmarshal(recorded[0], &first); err != nil {
		t.Fatalf("unmarshal req 0: %v", err)
	}
	if len(first.Messages) == 0 || first.Messages[0].Role != "system" {
		t.Fatalf("req 0 missing leading system message")
	}

	for i := 1; i < len(recorded); i++ {
		var cur wireReq
		if err := json.Unmarshal(recorded[i], &cur); err != nil {
			t.Fatalf("unmarshal req %d: %v", i, err)
		}
		if string(cur.Tools) != string(first.Tools) {
			t.Errorf("req %d tools JSON differs byte-for-byte from req 0", i)
		}
		if len(cur.Messages) == 0 || cur.Messages[0].Content != first.Messages[0].Content {
			t.Errorf("req %d system prompt differs byte-for-byte from req 0", i)
		}
	}
}

func TestSystemPromptOmitsToolNamesAndHasSortedCategories(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })

	allNames := ToolNames()
	for _, allowMut := range []bool{false, true} {
		SetAllowMutating(allowMut)
		b := NewSystemPromptBuilder()
		prompt := b.Build()

		for _, name := range allNames {
			if strings.Contains(prompt, name) {
				t.Errorf("allowMutating=%v: system prompt contains tool name %q", allowMut, name)
			}
		}

		// Extract bulleted categories under "## Your Capabilities" up to "## Workflow".
		capIdx := strings.Index(prompt, "## Your Capabilities")
		wfIdx := strings.Index(prompt, "## Workflow")
		if capIdx < 0 || wfIdx <= capIdx {
			t.Fatalf("missing Capabilities/Workflow sections in prompt:\n%s", prompt)
		}
		section := prompt[capIdx:wfIdx]
		var categories []string
		seen := map[string]bool{}
		for _, line := range strings.Split(section, "\n") {
			if strings.HasPrefix(line, "- ") {
				cat := strings.TrimSpace(strings.TrimPrefix(line, "- "))
				if seen[cat] {
					t.Errorf("duplicate category %q in prompt", cat)
				}
				seen[cat] = true
				categories = append(categories, cat)
			}
		}
		if len(categories) == 0 {
			t.Fatalf("expected non-empty sorted category list in Capabilities section, got:\n%s", section)
		}
		if !sort.StringsAreSorted(categories) {
			t.Errorf("categories not sorted: %v", categories)
		}

		// Repeated builds must be byte-for-byte identical.
		for range 20 {
			if again := NewSystemPromptBuilder().Build(); again != prompt {
				t.Fatalf("allowMutating=%v: system prompt drifted between consecutive Build() calls", allowMut)
			}
		}
	}
}

func TestCacheInvalidationOnRegisterAndMutatingToggle(t *testing.T) {
	initInspectors()
	t.Cleanup(func() { SetAllowMutating(false) })
	SetAllowMutating(false)

	// Consecutive AllSchemas calls with unchanged registry must reuse the cached slice.
	s1 := AllSchemas()
	s2 := AllSchemas()
	if len(s1) == 0 || len(s1) != len(s2) {
		t.Fatalf("unexpected schema counts: %d vs %d", len(s1), len(s2))
	}
	if &s1[0] != &s2[0] {
		t.Errorf("AllSchemas() recomputed instead of reusing cached slice when registry is unchanged")
	}

	// Toggling mutating tools must invalidate cache and update exposed tools.
	SetAllowMutating(true)
	sMut := AllSchemas()
	if len(sMut) <= len(s1) {
		t.Errorf("AllSchemas() after SetAllowMutating(true) has %d tools, want > %d", len(sMut), len(s1))
	}
	if !sort.StringsAreSorted(schemaToolNames(sMut)) {
		t.Errorf("AllSchemas() after SetAllowMutating(true) is not sorted")
	}
	SetAllowMutating(false)
	sBack := AllSchemas()
	if len(sBack) != len(s1) {
		t.Errorf("AllSchemas() after SetAllowMutating(false) has %d tools, want %d", len(sBack), len(s1))
	}

	// Registering a new tool must invalidate both schema cache and prompt cache.
	const customTool = "m2_custom_xyzzy_probe"
	t.Cleanup(func() {
		registry.mu.Lock()
		delete(registry.tools, customTool)
		registry.version++
		registry.cachedSchemas = nil
		registry.mu.Unlock()
	})

	b := NewSystemPromptBuilder()
	promptBefore := b.Build()
	if promptAgain := b.Build(); promptAgain != promptBefore {
		t.Errorf("consecutive Build() calls differed while registry was unchanged")
	}

	RegisterTool(customTool, "Custom probe for cache invalidation test", nil, func(args map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})

	sAfter := AllSchemas()
	namesAfter := schemaToolNames(sAfter)
	if !sort.StringsAreSorted(namesAfter) {
		t.Errorf("AllSchemas() after RegisterTool is not sorted")
	}
	found := false
	for _, n := range namesAfter {
		if n == customTool {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("newly registered tool %q not present in AllSchemas() after registration", customTool)
	}

	promptAfter := b.Build()
	if strings.Contains(promptAfter, customTool) {
		t.Errorf("system prompt must not include newly registered tool name %q", customTool)
	}
	if !strings.Contains(promptBefore, "- Other Tools") && !strings.Contains(promptAfter, "- Other Tools") {
		t.Errorf("system prompt did not refresh categories after registering tool in Other Tools")
	}

	// Verify prompt cache version tracks registry version across invalidation.
	promptCacheMu.RLock()
	cachedVer := cachedPromptVersion
	promptCacheMu.RUnlock()
	regVer, _ := registryRevision()
	if cachedVer != regVer {
		t.Errorf("prompt cache version = %d, want registry version %d", cachedVer, regVer)
	}

	// Concurrent reads + toggles + registrations must be race-free.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_ = AllSchemas()
				_ = b.Build()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			SetAllowMutating(i%2 == 0)
		}
		SetAllowMutating(false)
	}()
	wg.Wait()
}
