package debugagent

import (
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
