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

// TestRegistryCount mirrors the registry assertions the other agents run in CI.
func TestRegistryCount(t *testing.T) {
	initInspectors()
	if n := len(ToolNames()); n < 90 {
		t.Errorf("registered tools = %d, want >= 90", n)
	}
}
