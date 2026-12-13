package debugagent

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// ─── Tool result formatting (M6) ─────────────────────────────────────────────
//
// The engine writes every tool result into the conversation as a JSON string.
// Results are left untouched while they fit the budget; larger results are
// trimmed by shape (long arrays, long strings, deep nesting) rather than cut
// at a byte offset, so the model always receives valid JSON.

const (
	toolResultMaxCharsEnv     = "DEBUG_AGENT_TOOL_RESULT_MAX_CHARS"
	defaultToolResultMaxChars = 12000
	minToolResultMaxChars     = 1000
	maxToolResultMaxChars     = 100000

	// Shape rules applied in each trimming round (same in every round).
	arrayTrimThreshold = 50   // arrays with more items than this are trimmed
	longStringChars    = 2000 // string values longer than this are trimmed
	depthLimit         = 6    // containers at level 7 or deeper become a placeholder

	truncatedFlagKey  = "truncated"
	fallbackCharsKept = 2000
	fallbackReserve   = 400
)

// Array keep sizes tried in order; each round restarts from the original result.
var trimRounds = []int{20, 10, 5, 2}

// toolResultMaxCharsOverride stores an explicit budget in characters when set
// through SetToolResultMaxChars / NewDebugEngine (0 = read the environment).
var toolResultMaxCharsOverride atomic.Int64

// SetToolResultMaxChars sets the tool result budget (0 = DEBUG_AGENT_TOOL_RESULT_MAX_CHARS
// or the 12000 default).
func SetToolResultMaxChars(n int) {
	if n < 0 {
		n = 0
	}
	toolResultMaxCharsOverride.Store(int64(n))
}

// parseToolResultMaxChars implements the shared clamping rules: below 1000 ->
// 1000, above 100000 -> 100000, not a number -> 12000, unset -> 12000.
func parseToolResultMaxChars(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultToolResultMaxChars
	}
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err != nil {
		return defaultToolResultMaxChars
	}
	// Reject values with trailing non-numeric text (e.g. "1.5", "12abc").
	if fmt.Sprint(n) != raw && !(strings.HasPrefix(raw, "-") && fmt.Sprint(n) == raw) {
		return defaultToolResultMaxChars
	}
	return clampToolResultMaxChars(n)
}

func clampToolResultMaxChars(n int) int {
	if n < minToolResultMaxChars {
		return minToolResultMaxChars
	}
	if n > maxToolResultMaxChars {
		return maxToolResultMaxChars
	}
	return n
}

// toolResultMaxChars returns the active budget in characters (runes).
func toolResultMaxChars() int {
	if n := toolResultMaxCharsOverride.Load(); n > 0 {
		return clampToolResultMaxChars(int(n))
	}
	return toolResultMaxCharsFromEnv()
}

// toolResultMaxCharsFromEnv reads the budget from the environment only.
func toolResultMaxCharsFromEnv() int {
	return parseToolResultMaxChars(getenv(toolResultMaxCharsEnv))
}

func truncatedSuffix(totalChars int) string {
	return fmt.Sprintf("… [truncated, total %d chars]", totalChars)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// formatEngineToolResult serializes a tool result for the tool message: redact
// (M3) first, then apply the character budget (M6). Within budget the string
// is returned unchanged.
func formatEngineToolResult(result any) string {
	resultStr, _ := json.Marshal(result)
	finalForm := redactJSONPayload(string(resultStr))
	budget := toolResultMaxChars()
	if utf8.RuneCountInString(finalForm) <= budget {
		return finalForm
	}
	return formatTrimmedToolResult(finalForm, budget)
}

// formatTrimmedToolResult applies the shape-trimming rounds to an already
// serialized + redacted final-form string that exceeds the budget.
func formatTrimmedToolResult(finalForm string, budget int) string {
	// A top-level string cannot be parsed into a shape tree usefully: apply the
	// string rule directly.
	if len(finalForm) >= 2 && strings.HasPrefix(finalForm, "\"") {
		var topString string
		if err := json.Unmarshal([]byte(finalForm), &topString); err == nil {
			out := map[string]any{
				"result":    truncateRunes(topString, longStringChars) + truncatedSuffix(utf8.RuneCountInString(topString)),
				"truncated": true,
			}
			if encoded, err := json.Marshal(out); err == nil && utf8.RuneCountInString(string(encoded)) <= budget {
				return string(encoded)
			}
		}
	}

	for _, keep := range trimRounds {
		tree, ok := decodeToolResultTree(finalForm)
		if !ok {
			break
		}
		trimmed, didTrim := shapeTrim(tree, keep)
		if !didTrim {
			// Nothing to trim but still over budget (e.g. many distinct keys):
			// no later round can help either.
			break
		}
		trimmed = markTopLevelTruncated(trimmed)
		encoded, err := marshalToolResult(trimmed)
		if err != nil {
			break
		}
		if utf8.RuneCountInString(encoded) <= budget {
			return encoded
		}
	}
	return toolResultFallback(finalForm, budget)
}

// decodeToolResultTree parses the final-form JSON into a generic tree, keeping
// large integers as json.Number so their digits survive the round trip.
func decodeToolResultTree(s string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

// markTopLevelTruncated adds the top-level "truncated": true marker. A trimmed
// top-level array has already been wrapped as {"items", "items_truncated"} by the
// shape rules; an untrimmed top-level array (trimmed only inside its elements)
// is wrapped here so the marker always sits on an object.
func markTopLevelTruncated(trimmed any) any {
	switch t := trimmed.(type) {
	case map[string]any:
		t[truncatedFlagKey] = true
		return t
	case []any:
		return map[string]any{
			"items":          t,
			truncatedFlagKey: true,
		}
	default:
		return trimmed
	}
}

// shapeTrim returns a trimmed copy of the tree under the shape rules with the
// given array keep size. It never mutates the input. didTrim reports whether
// anything was changed.
func shapeTrim(tree any, keep int) (any, bool) {
	trimmed, didTrim := shapeTrimValue(tree, keep, 1)
	return trimmed, didTrim
}

// shapeTrimValue trims one value and returns the replacement plus whether
// anything changed.
//
// An array that sits in an object is handled by its parent (the field keeps the
// trimmed array and the parent gains a sibling "<field>_truncated" key). An
// array with no containing object - the top level or an array directly inside an
// array - is written as {"items": [kept...], "items_truncated": N}.
func shapeTrimValue(v any, keep, level int) (any, bool) {
	switch val := v.(type) {
	case map[string]any:
		if level >= depthLimit+1 {
			return "[object, depth limit]", true
		}
		outObj := make(map[string]any, len(val))
		changed := false
		for k, elem := range val {
			if arr, ok := elem.([]any); ok && len(arr) > arrayTrimThreshold && level < depthLimit {
				// Field stays an array; the sibling key records the omission.
				outArr := make([]any, 0, keep)
				for i := 0; i < keep; i++ {
					t, _ := shapeTrimValue(arr[i], keep, level+2)
					outArr = append(outArr, t)
				}
				outObj[k] = outArr
				outObj[k+"_truncated"] = len(arr) - keep
				changed = true
				continue
			}
			t, c := shapeTrimValue(elem, keep, level+1)
			outObj[k] = t
			changed = changed || c
		}
		return outObj, changed
	case []any:
		if level >= depthLimit+1 {
			return "[object, depth limit]", true
		}
		if len(val) > arrayTrimThreshold {
			outArr := make([]any, 0, keep)
			for i := 0; i < keep; i++ {
				t, _ := shapeTrimValue(val[i], keep, level+1)
				outArr = append(outArr, t)
			}
			return map[string]any{
				"items":           outArr,
				"items_truncated": len(val) - keep,
			}, true
		}
		outArr := make([]any, len(val))
		changed := false
		for i, elem := range val {
			t, c := shapeTrimValue(elem, keep, level+1)
			outArr[i] = t
			changed = changed || c
		}
		return outArr, changed
	case string:
		n := utf8.RuneCountInString(val)
		if n > longStringChars {
			return truncateRunes(val, longStringChars) + truncatedSuffix(n), true
		}
		return val, false
	default:
		return v, false
	}
}

// marshalToolResult serializes a trimmed tree without escaping non-ASCII text.
func marshalToolResult(v any) (string, error) {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// toolResultFallback builds the always-valid fallback object for results that
// cannot be brought within budget by shape trimming. The preview is the first
// 2000 characters (or budget-400 when the budget is below 2400) of the
// original final-form string followed by an ellipsis.
func toolResultFallback(finalForm string, budget int) string {
	chars := utf8.RuneCountInString(finalForm)
	keep := fallbackCharsKept
	if budget < 2400 {
		keep = budget - fallbackReserve
		if keep < 0 {
			keep = 0
		}
	}
	preview := truncateRunes(finalForm, keep) + "…"
	out := map[string]any{
		"error":   "result too large",
		"chars":   chars,
		"preview": preview,
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		// Unreachable for this fixed structure; keep the never-half-JSON promise.
		return fmt.Sprintf(`{"error":"result too large","chars":%d}`, chars)
	}
	if utf8.RuneCountInString(string(encoded)) > budget {
		// Escaping expanded the preview (e.g. many quotes); shrink and retry once.
		preview = truncateRunes(finalForm, keep/2) + "…"
		out["preview"] = preview
		if encoded2, err2 := json.Marshal(out); err2 == nil {
			return string(encoded2)
		}
	}
	return string(encoded)
}
