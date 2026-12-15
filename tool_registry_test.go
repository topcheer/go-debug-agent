package debugagent

import (
	"errors"
	"strings"
	"testing"
)

var errTest = errors.New("deliberate")

func TestExecuteToolRecoversPanic(t *testing.T) {
	RegisterTool("test_panic_tool", "always panics", nil, func(args map[string]any) (any, error) {
		panic("boom")
	})
	res, ok := ExecuteTool("test_panic_tool", nil).(map[string]any)
	if !ok {
		t.Fatalf("panic result = %T, want map", res)
	}
	err, _ := res["error"].(string)
	if !strings.Contains(err, "panicked") || !strings.Contains(err, "boom") {
		t.Errorf("error = %q, want it to mention the panic", err)
	}
}

func TestExecuteToolReturnsToolErrorAsResult(t *testing.T) {
	RegisterTool("test_err_tool", "returns error", nil, func(args map[string]any) (any, error) {
		return nil, errTest
	})
	res := ExecuteTool("test_err_tool", nil).(map[string]any)
	if res["error"] != "deliberate" {
		t.Errorf("error = %v, want \"deliberate\"", res["error"])
	}
}

func TestExecuteToolUnknownTool(t *testing.T) {
	res := ExecuteTool("no_such_tool_exists", nil).(map[string]any)
	if !strings.Contains(res["error"].(string), "Unknown tool") {
		t.Errorf("error = %v, want Unknown tool", res["error"])
	}
}

// TestRegistryCount mirrors the registry assertions the other agents run in CI
// (the workflow runs it again in its own step). It counts every registered
// tool with ToolNames(): 107 at v0.16.0, the 103 read-only tools of AllSchemas()
// plus the 4 mutating ones that are hidden by default.
//
// The floor is the exact count, without a margin: thirteen inspectors register
// exactly one tool, so any margin would let one of them stop registering
// without this test noticing. When a tool is removed on purpose, lower the
// number here in the same commit as the README's tool count.
func TestRegistryCount(t *testing.T) {
	initInspectors()
	if n := len(ToolNames()); n < 107 {
		t.Errorf("registered tools = %d, want >= 107 (the v0.16.0 count; an inspector may have stopped registering its tools)", n)
	}
}
