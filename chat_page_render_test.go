package debugagent

import (
	"os"
	"strings"
	"testing"
)

// Tool, metric and environment-variable names are full of underscores. The chat
// UI's markdown renderer used to turn get_build_info into get<em>build</em>info
// and __init__ into bold "init", so the page showed names that do not exist.
// The rules are served as-is (the page is a raw string), so they are asserted
// in their browser form.
func TestChatPageDoesNotRenderIdentifiersAsEmphasis(t *testing.T) {
	page := renderChatPage("/agent")

	for _, rule := range []string{
		"t = t.replace(/(?<![\\w>])(__[A-Za-z0-9]+__)(?![\\w<])/g, '<code>$1</code>');",
		"t = t.replace(/(?<![\\w>])__([^_]+)__(?!\\w)/g, '<strong>$1</strong>');",
		"t = t.replace(/(?<![\\w>])_([^_]+)_(?!\\w)/g, '<em>$1</em>');",
	} {
		if !strings.Contains(page, rule) {
			t.Errorf("chat page lacks rule %s", rule)
		}
	}

	for _, old := range []string{
		"t = t.replace(/__([^_]+)__/g, '<strong>$1</strong>');",
		"t = t.replace(/(?<!_)_([^_]+)_(?!_)/g, '<em>$1</em>');",
	} {
		if strings.Contains(page, old) {
			t.Errorf("chat page still applies emphasis inside identifiers: %s", old)
		}
	}
}

// TestWriteRenderedChatPage writes the rendered chat page HTML to the file
// named by DEBUG_AGENT_WRITE_PAGE_HTML when invoked by page-tests/run.sh.
func TestWriteRenderedChatPage(t *testing.T) {
	out := os.Getenv("DEBUG_AGENT_WRITE_PAGE_HTML")
	if out == "" {
		return
	}
	if err := os.WriteFile(out, []byte(renderChatPage("/agent")), 0o644); err != nil {
		t.Fatalf("write rendered chat page to %s: %v", out, err)
	}
}

func TestChatPage_B1_B2_BasePath(t *testing.T) {
	pageA := renderChatPage("/agent")
	pageB := renderChatPage("/custom/prefix")
	if pageA != pageB {
		t.Errorf("B2: renderChatPage must ignore basePath and let the browser compute it")
	}

	const wantLine = `const BASE_PATH = window.location.pathname.replace(/\/+$/, '');`
	if got := strings.Count(pageA, wantLine); got != 1 {
		t.Errorf("B1: expected exactly 1 base-path line %q, got %d", wantLine, got)
	}
	for _, forbidden := range []string{"%s", "%%", "${basePath}", "__BASE_PATH__"} {
		if strings.Contains(pageA, forbidden) {
			t.Errorf("B1: rendered page must not contain leftover placeholder %q", forbidden)
		}
	}
}

func TestChatPage_C1_1_ClientAbort(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{"new AbortController()", "signal:"} {
		if !strings.Contains(page, needle) {
			t.Errorf("C1.1: chat page missing %q", needle)
		}
	}
}

func TestChatPage_C1_2_U1_U2_StopButtonAndEscape(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{
		"setSendState(",
		"data-state",
		"stopGeneration(",
		`aria-label="Stop generating"`,
		"setAttribute('aria-label', 'Stop generating')",
		"Stopping\u2026",
		"'Escape'",
	} {
		if !strings.Contains(page, needle) {
			t.Errorf("C1.2/U1/U2: chat page missing %q", needle)
		}
	}
}

func TestChatPage_C1_3_StoppedNotice(t *testing.T) {
	page := renderChatPage("/agent")
	if !strings.Contains(page, "addSystemNotice('Stopped')") {
		t.Errorf("C1.3: chat page missing addSystemNotice('Stopped')")
	}
}

func TestChatPage_C2_1_C2_2_C2_6_SyntaxHighlight(t *testing.T) {
	page := renderChatPage("/agent")
	if !strings.Contains(page, "function highlight") {
		t.Errorf("C2.1: chat page missing function highlight")
	}
	for _, cls := range []string{"tok-k", "tok-s", "tok-n", "tok-c", "tok-t", "tok-l", "tok-f"} {
		if !strings.Contains(page, "."+cls) {
			t.Errorf("C2.6: chat page missing CSS rule for .%s", cls)
		}
		if !strings.Contains(page, "'"+cls+"'") {
			t.Errorf("C2.2: chat page highlight missing token class %q", cls)
		}
	}
}

func TestChatPage_C3_1_ViewportMeta(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{"viewport-fit=cover", "interactive-widget=resizes-content"} {
		if !strings.Contains(page, needle) {
			t.Errorf("C3.1: chat page viewport meta missing %q", needle)
		}
	}
}

func TestChatPage_C3_2_MobileBreakpoint(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{
		"@media (max-width: 640px)",
		"100dvh",
		"safe-area-inset-top",
		"safe-area-inset-bottom",
		"font-size: 16px",
		"min-width: 44px",
		"min-height: 44px",
	} {
		if !strings.Contains(page, needle) {
			t.Errorf("C3.2: chat page mobile layout missing %q", needle)
		}
	}
}

func TestChatPage_C3_3_VisualViewportResize(t *testing.T) {
	page := renderChatPage("/agent")
	if !strings.Contains(page, "visualViewport") {
		t.Errorf("C3.3: chat page missing visualViewport resize handler")
	}
}

func TestChatPage_C3_4_CodeBlockHorizontalScroll(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{
		"white-space: pre",
		"overflow-x: auto",
		"-webkit-overflow-scrolling: touch",
	} {
		if !strings.Contains(page, needle) {
			t.Errorf("C3.4: chat page code block CSS missing %q", needle)
		}
	}
}

func TestChatPage_C3_5_ToolBadgesEllipsisAndCollapse(t *testing.T) {
	page := renderChatPage("/agent")
	for _, needle := range []string{
		"text-overflow: ellipsis",
		"tool-badge-more",
		"updateToolBadgesCollapse",
	} {
		if !strings.Contains(page, needle) {
			t.Errorf("C3.5: chat page tool badges missing %q", needle)
		}
	}
}
