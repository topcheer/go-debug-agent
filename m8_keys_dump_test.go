package debugagent

// M8 step 2, rule K9: the key dump of go-debug-agent.
//
// Not shipped in the package (a _test.go file). Runs every contracted tool the
// port owns with the sample_args of its contract (or {}), through the same path
// the engine uses (ExecuteToolContext: M5 timeout, M3 redaction; then the M6
// budget in formatEngineToolResult), and writes the top-level keys of each
// answer to the file named by DEBUG_AGENT_KEYS_OUT:
//
//	{"<tool name>": ["key", ...] | null}
//
// null when the tool is not registered or did not answer with a JSON object.
//
// Run it on a throwaway export (git archive) of a commit, offline:
//
//	M8_CONTRACTS=docs/design/probes/m8/contracts.json \
//	DEBUG_AGENT_KEYS_OUT=/tmp/keys/go-debug-agent.json \
//	go test -run '^TestM8KeysDump$' -count=1 .
//
// contracts.json is {"<tool>": {"ports": ["<repo>", ...], "aliases": {"<repo>": "<local name>"},
// "sample_args": {...}}}. Only the contracts that list go-debug-agent are run.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
)

type m8Contract struct {
	Ports      []string          `json:"ports"`
	Aliases    map[string]string `json:"aliases"`
	SampleArgs map[string]any    `json:"sample_args"`
}

type m8NoopCallback struct{}

func (m8NoopCallback) OnContent(string)                  {}
func (m8NoopCallback) OnToolStart(string, string)        {}
func (m8NoopCallback) OnToolResult(string, string)       {}
func (m8NoopCallback) OnComplete()                       {}
func (m8NoopCallback) OnError(string)                    {}
func (m8NoopCallback) OnContextCompressed(int, int, int) {}

const m8Repo = "go-debug-agent"

func TestM8KeysDump(t *testing.T) {
	contractsPath := os.Getenv("M8_CONTRACTS")
	outPath := os.Getenv("DEBUG_AGENT_KEYS_OUT")
	if contractsPath == "" || outPath == "" {
		t.Skip("key dump only: set M8_CONTRACTS and DEBUG_AGENT_KEYS_OUT")
	}

	raw, err := os.ReadFile(contractsPath)
	if err != nil {
		t.Fatalf("read contracts: %v", err)
	}
	var contracts map[string]m8Contract
	if err := json.Unmarshal(raw, &contracts); err != nil {
		t.Fatalf("parse contracts: %v", err)
	}

	// What the real process does at start-up: register every built-in inspector
	// and apply the mutating-tools switch and the default tool timeout.
	engine := NewDebugEngine(DefaultConfig())

	names := make([]string, 0, len(contracts))
	for name, c := range contracts {
		for _, p := range c.Ports {
			if p == m8Repo {
				names = append(names, name)
				break
			}
		}
	}
	sort.Strings(names)

	dump := make(map[string]any, len(names))
	for _, name := range names {
		c := contracts[name]
		toolName := name
		if local, ok := c.Aliases[m8Repo]; ok && local != "" {
			toolName = local
		}
		dump[name] = m8DumpToolKeys(t, engine, toolName, c.SampleArgs)
	}

	out, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		t.Fatalf("marshal dump: %v", err)
	}
	if err := os.WriteFile(outPath, append(out, '\n'), 0o644); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	fmt.Fprintf(os.Stderr, "key dump: %d contracted tools -> %s\n", len(names), outPath)
}

// m8DumpToolKeys runs one tool the way the engine runs it and returns the
// sorted top-level keys of the tool message, or nil.
func m8DumpToolKeys(t *testing.T, engine *DebugEngine, toolName string, sampleArgs map[string]any) any {
	t.Helper()
	registry.mu.RLock()
	_, registered := registry.tools[toolName]
	registry.mu.RUnlock()
	if !registered {
		return nil
	}

	argsJSON := []byte("{}")
	if len(sampleArgs) > 0 {
		b, err := json.Marshal(sampleArgs)
		if err != nil {
			t.Fatalf("%s: marshal sample_args: %v", toolName, err)
		}
		argsJSON = b
	}

	session := NewChatSession("m8-keys-dump")
	engine.executeToolCalls(session, []toolCall{{
		ID:       "call_m8_keys",
		Type:     "function",
		Function: toolFunction{Name: toolName, Arguments: string(argsJSON)},
	}}, m8NoopCallback{}, nil)
	if len(session.Messages) != 1 {
		return nil
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(session.Messages[0].Content), &obj); err != nil {
		return nil // not a JSON object: no top-level keys to report
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
