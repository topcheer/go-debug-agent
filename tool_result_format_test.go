package debugagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// decodeGeneric parses a JSON document into a generic tree that preserves large
// integers exactly (json.Number), the same way the formatter does.
func decodeGeneric(t *testing.T, s string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, s)
	}
	return v
}

func TestToolResultBudgetParsing(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultToolResultMaxChars},
		{"abc", defaultToolResultMaxChars},
		{"1200", 1200},
		{"100", minToolResultMaxChars},
		{"999999", maxToolResultMaxChars},
		{"0", minToolResultMaxChars},
		{"-5", minToolResultMaxChars},
		{"1.5", defaultToolResultMaxChars},
	}
	for _, tc := range cases {
		t.Run("env="+tc.raw, func(t *testing.T) {
			old := getenv
			getenv = func(k string) string {
				if k == toolResultMaxCharsEnv {
					return tc.raw
				}
				return old(k)
			}
			t.Cleanup(func() { getenv = old })
			SetToolResultMaxChars(0)
			if got := toolResultMaxChars(); got != tc.want {
				t.Errorf("toolResultMaxChars(env=%q) = %d, want %d", tc.raw, got, tc.want)
			}
			if got := DefaultConfig().ToolResultMaxChars; got != tc.want {
				t.Errorf("DefaultConfig().ToolResultMaxChars(env=%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestToolResultWithinBudgetIsUnchanged(t *testing.T) {
	SetToolResultMaxChars(0)
	defer SetToolResultMaxChars(0)

	// 1. Small result: byte-identical to json.Marshal output, no "truncated" key.
	small := map[string]any{"status": "ok", "count": 3}
	got := formatEngineToolResult(small)
	want, _ := json.Marshal(small)
	if got != string(want) {
		t.Errorf("small result = %q, want %q", got, want)
	}
	if strings.Contains(got, "truncated") {
		t.Errorf("within-budget result gained a truncated key: %q", got)
	}

	// 2. A 2 KB list of 60 short items must stay complete (no 20-item cut).
	items := make([]map[string]any, 0, 60)
	for i := 0; i < 60; i++ {
		items = append(items, map[string]any{"id": i, "name": fmt.Sprintf("item-%03d", i), "active": true})
	}
	sixty := map[string]any{"items": items}
	gotSixty := formatEngineToolResult(sixty)
	wantSixty, _ := json.Marshal(sixty)
	if gotSixty != string(wantSixty) {
		t.Errorf("60-item list within budget was altered:\n got %d chars\nwant %d chars", utf8.RuneCountInString(gotSixty), utf8.RuneCountInString(string(wantSixty)))
	}
	parsed := decodeGeneric(t, gotSixty).(map[string]any)
	if len(parsed["items"].([]any)) != 60 {
		t.Errorf("60-item list was cut to %d items", len(parsed["items"].([]any)))
	}
	if _, exists := parsed["items_truncated"]; exists {
		t.Errorf("within-budget list gained items_truncated: %s", gotSixty)
	}
	if _, exists := parsed["truncated"]; exists {
		t.Errorf("within-budget list gained truncated: %s", gotSixty)
	}

	// 3. Typed struct within budget: byte-identical to json.Marshal output.
	type typedRow struct {
		ID      int64          `json:"id"`
		Name    string         `json:"name"`
		Created string         `json:"created"`
		Tags    []string       `json:"tags"`
		Extra   map[string]int `json:"extra"`
	}
	typed := typedRow{ID: 9007199254740993, Name: "row", Created: "2026-12-13T00:00:00Z", Tags: []string{"a", "b"}, Extra: map[string]int{"x": 1}}
	gotTyped := formatEngineToolResult(typed)
	wantTyped, _ := json.Marshal(typed)
	if gotTyped != string(wantTyped) {
		t.Errorf("typed struct within budget = %q, want %q", gotTyped, wantTyped)
	}
}

func TestToolResultOverBudgetTrimsArrays(t *testing.T) {
	SetToolResultMaxChars(3000)
	defer SetToolResultMaxChars(0)

	items := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		items = append(items, map[string]any{
			"id":          i,
			"name":        fmt.Sprintf("order-item-%03d", i),
			"description": strings.Repeat("d", 60),
		})
	}
	res := map[string]any{"total": 100, "orders": items}

	out := formatEngineToolResult(res)
	if utf8.RuneCountInString(out) > 3000 {
		t.Errorf("trimmed output has %d chars, want <= 3000", utf8.RuneCountInString(out))
	}
	parsed := decodeGeneric(t, out).(map[string]any)
	if parsed["truncated"] != true {
		t.Errorf("trimmed top-level object lacks truncated=true: %s", out)
	}
	kept := parsed["orders"].([]any)
	if len(kept) != 20 {
		t.Errorf("kept %d items, want 20 (round K=20)", len(kept))
	}
	if parsed["orders_truncated"] != json.Number("80") {
		t.Errorf("orders_truncated = %#v, want 80", parsed["orders_truncated"])
	}
	if parsed["total"] != json.Number("100") {
		t.Errorf("total = %v, want 100", parsed["total"])
	}
	first := kept[0].(map[string]any)
	if first["id"] != json.Number("0") || first["name"] != "order-item-000" {
		t.Errorf("first kept item = %v", first)
	}
}

func TestToolResultTrimsNestedArraysAndArraysInsideArrays(t *testing.T) {
	SetToolResultMaxChars(0)

	inner := make([]any, 0, 70)
	for i := 0; i < 70; i++ {
		inner = append(inner, map[string]any{"v": i})
	}
	arr := make([]any, 0, 70)
	for i := 0; i < 70; i++ {
		arr = append(arr, inner)
	}
	res := map[string]any{"rows": arr}

	trimmed, didTrim := shapeTrim(res, 20)
	out := trimmed.(map[string]any)
	rows := out["rows"].([]any)
	if len(rows) != 20 {
		t.Errorf("rows kept %d, want 20", len(rows))
	}
	if out["rows_truncated"] != 50 {
		t.Errorf("rows_truncated = %v, want 50", out["rows_truncated"])
	}
	nested := rows[0].(map[string]any)
	if _, ok := nested["items"].([]any); !ok {
		t.Fatalf("nested array-in-array was not wrapped as items: %#v", rows[0])
	}
	if nested["items_truncated"] != 50 {
		t.Errorf("nested items_truncated = %v, want 50", nested["items_truncated"])
	}
	if len(nested["items"].([]any)) != 20 {
		t.Errorf("nested items kept %d, want 20", len(nested["items"].([]any)))
	}
	if !didTrim {
		t.Errorf("shapeTrim reported no trimming")
	}
}

func TestToolResultTrimsLongStrings(t *testing.T) {
	SetToolResultMaxChars(0)

	long := strings.Repeat("a", 5000)
	res := map[string]any{"note": "keep", "body": long}

	trimmed, _ := shapeTrim(res, 20)
	out := trimmed.(map[string]any)
	body := out["body"].(string)
	wantSuffix := "… [truncated, total 5000 chars]"
	if !strings.HasSuffix(body, wantSuffix) {
		t.Errorf("trimmed body lacks suffix %q: ...%s", wantSuffix, body[len(body)-60:])
	}
	if got := strings.TrimSuffix(body, wantSuffix); got != strings.Repeat("a", 2000) {
		t.Errorf("trimmed body keeps %d chars before suffix, want 2000", len(got))
	}
	if out["note"] != "keep" {
		t.Errorf("short string was altered: %v", out["note"])
	}

	exact := strings.Repeat("b", 2000)
	trimmed2, _ := shapeTrim(map[string]any{"s": exact}, 20)
	if trimmed2.(map[string]any)["s"] != exact {
		t.Errorf("2000-char string was altered")
	}
	trimmed3, didTrim := shapeTrim(map[string]any{"s": exact + "x"}, 20)
	if !didTrim || trimmed3.(map[string]any)["s"] != exact+"… [truncated, total 2001 chars]" {
		t.Errorf("2001-char string = %v", trimmed3.(map[string]any)["s"].(string)[1990:])
	}
}

func TestToolResultDepthLimit(t *testing.T) {
	SetToolResultMaxChars(0)

	// level 1 (top) -> 2 -> 3 -> 4 -> 5 -> 6 -> 7: wrap six times so l7 lands at level 7.
	l7 := map[string]any{"leaf": "deep-value"}
	node := l7
	for i := 0; i < 6; i++ {
		node = map[string]any{"child": node}
	}
	res := node

	trimmed, didTrim := shapeTrim(res, 20)
	out := trimmed.(map[string]any)
	cur := out
	for level := 1; level <= 5; level++ {
		next, ok := cur["child"].(map[string]any)
		if !ok {
			t.Fatalf("level %d child = %T, want object", level+1, cur["child"])
		}
		cur = next
	}
	if cur["child"] != "[object, depth limit]" {
		t.Errorf("level-7 value = %#v, want [object, depth limit]", cur["child"])
	}
	if !didTrim {
		t.Errorf("depth trimming not reported")
	}

	// A 6-level structure is kept entirely.
	six := map[string]any{"leaf": "kept"}
	n := six
	for i := 0; i < 4; i++ {
		n = map[string]any{"child": n}
	}
	trimmedSix, didTrimSix := shapeTrim(n, 20)
	if didTrimSix {
		t.Errorf("6-level structure was trimmed: %#v", trimmedSix)
	}
	if trimmedSix.(map[string]any)["child"].(map[string]any)["child"].(map[string]any)["child"].(map[string]any)["child"].(map[string]any)["leaf"] != "kept" {
		t.Errorf("6-level structure was altered: %#v", trimmedSix)
	}

	// Arrays also count as a level: an array at level 7 is replaced too.
	an := []any{1, 2, 3}
	for i := 0; i < 6; i++ {
		an = []any{an}
	}
	trimmedArr, didTrimArr := shapeTrim(an, 20)
	if !didTrimArr {
		t.Fatalf("level-7 array was not trimmed: %#v", trimmedArr)
	}
	curArr, ok := trimmedArr.([]any)
	if !ok {
		t.Fatalf("top-level array became %T", trimmedArr)
	}
	for i := 0; i < 5; i++ {
		next, ok := curArr[0].([]any)
		if !ok {
			t.Fatalf("depth %d element = %T, want array", i+2, curArr[0])
		}
		curArr = next
	}
	if curArr[0] != "[object, depth limit]" {
		t.Errorf("level-7 array = %#v, want [object, depth limit]", curArr[0])
	}

	// Full path: depth-only trimming must still mark the top-level object.
	SetToolResultMaxChars(1000)
	deepVal := strings.Repeat("z", 1500) // forces over-budget via a long string at the leaf
	deep := map[string]any{"deep": deepVal}
	for i := 0; i < 6; i++ {
		deep = map[string]any{"child": deep}
	}
	deepOut := formatEngineToolResult(deep)
	pDeep := decodeGeneric(t, deepOut).(map[string]any)
	if pDeep["truncated"] != true {
		t.Errorf("depth+string trimmed object lacks truncated=true: %s", deepOut[:min(120, len(deepOut))])
	}
	SetToolResultMaxChars(0)
}

func TestToolResultRoundsStartFromOriginal(t *testing.T) {
	items := make([]map[string]any, 0, 60)
	for i := 0; i < 60; i++ {
		items = append(items, map[string]any{"id": i, "text": strings.Repeat("x", 250)})
	}
	res := map[string]any{"rows": items}

	SetToolResultMaxChars(3500)
	out10 := formatEngineToolResult(res)
	p10 := decodeGeneric(t, out10).(map[string]any)
	if len(p10["rows"].([]any)) != 10 || p10["rows_truncated"] != json.Number("50") {
		t.Errorf("K=10 round: kept %d, truncated %v", len(p10["rows"].([]any)), p10["rows_truncated"])
	}

	SetToolResultMaxChars(1500)
	out5 := formatEngineToolResult(res)
	p5 := decodeGeneric(t, out5).(map[string]any)
	if len(p5["rows"].([]any)) != 5 || p5["rows_truncated"] != json.Number("55") {
		t.Errorf("K=5 round: kept %d, truncated %v", len(p5["rows"].([]any)), p5["rows_truncated"])
	}

	SetToolResultMaxChars(1000)
	out2 := formatEngineToolResult(res)
	p2 := decodeGeneric(t, out2).(map[string]any)
	if len(p2["rows"].([]any)) != 2 || p2["rows_truncated"] != json.Number("58") {
		t.Errorf("K=2 round: kept %d, truncated %v", len(p2["rows"].([]any)), p2["rows_truncated"])
	}
	for _, raw := range p2["rows"].([]any) {
		s := raw.(map[string]any)["text"].(string)
		if c := strings.Count(s, "[truncated, total"); c > 1 {
			t.Errorf("string suffix applied more than once: %q", s[len(s)-80:])
		}
	}
	// Each round restarts from the original: re-trimming an already trimmed
	// long value must still carry exactly one suffix.
	longVal := strings.Repeat("L", 2100)
	once, _ := shapeTrim(map[string]any{"v": longVal}, 2)
	twice, _ := shapeTrim(once, 2)
	if c := strings.Count(twice.(map[string]any)["v"].(string), "[truncated, total"); c != 1 {
		t.Errorf("re-trimming accumulated %d suffixes, want 1", c)
	}
	SetToolResultMaxChars(0)
}

func TestToolResultTopLevelArrayAndStringWrappers(t *testing.T) {
	SetToolResultMaxChars(1000)

	arr := make([]any, 0, 60)
	for i := 0; i < 60; i++ {
		arr = append(arr, map[string]any{"id": i, "text": strings.Repeat("y", 40)})
	}
	outArr := formatEngineToolResult(arr)
	if utf8.RuneCountInString(outArr) > 1000 {
		t.Errorf("top-level array output has %d chars, want <= 1000", utf8.RuneCountInString(outArr))
	}
	pArr := decodeGeneric(t, outArr).(map[string]any)
	if pArr["truncated"] != true {
		t.Errorf("top-level array wrapper lacks truncated: %s", outArr)
	}
	if _, ok := pArr["items"].([]any); !ok {
		t.Errorf("top-level array wrapper lacks items: %s", outArr)
	}
	if pArr["items_truncated"] == nil {
		t.Errorf("top-level array wrapper lacks items_truncated: %s", outArr)
	}

	SetToolResultMaxChars(2500)
	long := strings.Repeat("汉", 5000)
	outStr := formatEngineToolResult(long)
	pStr := decodeGeneric(t, outStr).(map[string]any)
	if pStr["truncated"] != true {
		t.Errorf("top-level string wrapper lacks truncated: %s", outStr[:80])
	}
	want := strings.Repeat("汉", 2000) + "… [truncated, total 5000 chars]"
	if pStr["result"] != want {
		r := pStr["result"].(string)
		t.Errorf("top-level string result has %d chars and suffix %q", utf8.RuneCountInString(r), r[len(r)-40:])
	}

	for _, v := range []any{12345, true, nil, 3.5} {
		got := formatEngineToolResult(v)
		wantScalar, _ := json.Marshal(v)
		if got != string(wantScalar) {
			t.Errorf("top-level scalar %v = %q, want %q", v, got, wantScalar)
		}
	}
	SetToolResultMaxChars(0)
}

func TestToolResultFallbackObject(t *testing.T) {
	big := map[string]any{}
	for i := 0; i < 400; i++ {
		big[fmt.Sprintf("k%03d", i)] = strings.Repeat("z", 1000)
	}

	SetToolResultMaxChars(12000)
	out := formatEngineToolResult(big)
	if utf8.RuneCountInString(out) > 12000 {
		t.Errorf("fallback output has %d chars, want <= 12000", utf8.RuneCountInString(out))
	}
	p := decodeGeneric(t, out).(map[string]any)
	if p["error"] != "result too large" {
		t.Errorf("fallback error = %v", p["error"])
	}
	origBytes, _ := json.Marshal(big)
	orig := redactJSONPayload(string(origBytes))
	if p["chars"] != json.Number(fmt.Sprint(utf8.RuneCountInString(orig))) {
		t.Errorf("fallback chars = %v, want %d", p["chars"], utf8.RuneCountInString(orig))
	}
	preview := p["preview"].(string)
	if !strings.HasSuffix(preview, "…") {
		t.Errorf("preview lacks ellipsis")
	}
	if got := utf8.RuneCountInString(preview); got != 2001 {
		t.Errorf("preview has %d chars, want 2001", got)
	}

	SetToolResultMaxChars(1000)
	out1000 := formatEngineToolResult(big)
	if utf8.RuneCountInString(out1000) > 1000 {
		t.Errorf("fallback(1000) output has %d chars, want <= 1000", utf8.RuneCountInString(out1000))
	}
	p1000 := decodeGeneric(t, out1000).(map[string]any)
	preview1000 := p1000["preview"].(string)
	if got := utf8.RuneCountInString(preview1000); got != 601 {
		t.Errorf("fallback(1000) preview has %d chars, want 601", got)
	}
	SetToolResultMaxChars(0)
}

func TestToolResultMultibyteSafety(t *testing.T) {
	SetToolResultMaxChars(2500)

	text := strings.Repeat("中文", 1500) + strings.Repeat("😀", 300) // 3300 runes
	out := formatEngineToolResult(map[string]any{"body": text})
	if !utf8.ValidString(out) {
		t.Errorf("output is not valid UTF-8")
	}
	if strings.ContainsRune(out, utf8.RuneError) {
		t.Errorf("output contains U+FFFD")
	}
	p := decodeGeneric(t, out).(map[string]any)
	body := p["body"].(string)
	suffix := fmt.Sprintf("… [truncated, total %d chars]", utf8.RuneCountInString(text))
	if !strings.HasSuffix(body, suffix) {
		t.Errorf("multibyte body suffix wrong: %q", body[len(body)-50:])
	}
	prefix := strings.TrimSuffix(body, suffix)
	if got := utf8.RuneCountInString(prefix); got != 2000 {
		t.Errorf("multibyte prefix has %d chars, want 2000", got)
	}
	if !utf8.ValidString(prefix) {
		t.Errorf("prefix ends in the middle of a character")
	}

	SetToolResultMaxChars(12000)
	huge := strings.Repeat("汉", 6000)
	unchanged := formatEngineToolResult(huge)
	if !strings.HasPrefix(unchanged, "\"汉") {
		t.Errorf("within-char-budget CJK string was altered")
	}
	SetToolResultMaxChars(0)
}

func TestToolResultLargeIntegersSurviveTrimming(t *testing.T) {
	SetToolResultMaxChars(1500)

	items := make([]map[string]any, 0, 60)
	for i := 0; i < 60; i++ {
		items = append(items, map[string]any{"id": 9007199254740993, "big": int64(9223372036854775807), "pad": strings.Repeat("p", 100)})
	}
	out := formatEngineToolResult(map[string]any{"rows": items})
	p := decodeGeneric(t, out).(map[string]any)
	row := p["rows"].([]any)[0].(map[string]any)
	if row["id"] != json.Number("9007199254740993") {
		t.Errorf("large integer id = %v, want exact digits 9007199254740993", row["id"])
	}
	if row["big"] != json.Number("9223372036854775807") {
		t.Errorf("int64 max = %v, want 9223372036854775807", row["big"])
	}
	SetToolResultMaxChars(0)
}

func TestToolResultBudgetAppliesAfterRedaction(t *testing.T) {
	SetToolResultMaxChars(1000)

	rows := make([]map[string]any, 0, 80)
	for i := 0; i < 80; i++ {
		rows = append(rows, map[string]any{"token": strings.Repeat("s", 300), "name": "n"})
	}
	out := formatEngineToolResult(map[string]any{"rows": rows})
	if utf8.RuneCountInString(out) > 1000 {
		t.Errorf("output has %d chars, want <= 1000", utf8.RuneCountInString(out))
	}
	p := decodeGeneric(t, out).(map[string]any)
	for _, raw := range p["rows"].([]any) {
		if raw.(map[string]any)["token"] != "[REDACTED]" {
			t.Fatalf("secret not redacted before formatting: %v", raw)
		}
	}
	if p["truncated"] != true {
		t.Errorf("expected trimming, got %s", out)
	}
	SetToolResultMaxChars(0)
}

func TestToolResultBudgetReallyBoundsOutputAtMinimum(t *testing.T) {
	SetToolResultMaxChars(1000)

	out := formatEngineToolResult(map[string]any{"body": strings.Repeat("q", 9000)})
	if utf8.RuneCountInString(out) > 1000 {
		t.Errorf("output has %d chars, want <= 1000", utf8.RuneCountInString(out))
	}
	p := decodeGeneric(t, out).(map[string]any)
	if p["error"] == nil && p["truncated"] != true {
		t.Errorf("unexpected output: %s", out[:min(200, len(out))])
	}
	SetToolResultMaxChars(0)
}

func TestToolResultEnginePathWithinBudgetValidJSONAndMarked(t *testing.T) {
	initInspectors()
	SetToolResultMaxChars(1500)

	huge := make([]map[string]any, 0, 200)
	for i := 0; i < 200; i++ {
		huge = append(huge, map[string]any{"id": i, "name": fmt.Sprintf("row-%03d", i), "secret": "sk-SENTINEL_M6_SECRET_KEY", "pad": strings.Repeat("p", 80)})
	}
	registerTempTool(t, "m6_huge_result_tool", func(args map[string]any) (any, error) {
		return map[string]any{"rows": huge}, nil
	})
	registerTempTool(t, "m6_small_result_tool", func(args map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})

	var mu sync.Mutex
	var requests [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, body)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"h1","type":"function","function":{"name":"m6_huge_result_tool","arguments":"{}"}},`+
				`{"index":1,"id":"s1","type":"function","function":{"name":"m6_small_result_tool","arguments":"{}"}}`+
				`]}}]}`+"\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	cfg := hardeningConfig(func(c *AgentConfig) {
		c.LLM.BaseURL = srv.URL
		c.LLM.APIKey = "test-key"
		c.LLM.Model = "test-model"
		c.LLM.MaxToolRounds = 5
		c.LLM.TimeoutSeconds = 10
		c.ToolResultMaxChars = 1500
	})
	engine := NewDebugEngine(cfg)
	engine.Chat("run huge tool", "m6-sess", noopChatCallback{})

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected >= 2 LLM requests, got %d", len(requests))
	}
	var round2 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(requests[1], &round2); err != nil {
		t.Fatalf("unmarshal round 2: %v", err)
	}
	var toolContents []string
	for _, m := range round2.Messages {
		if m.Role == "tool" {
			toolContents = append(toolContents, m.Content)
		}
	}
	if len(toolContents) != 2 {
		t.Fatalf("tool messages = %d, want 2", len(toolContents))
	}
	hugeMsg := toolContents[0]
	if utf8.RuneCountInString(hugeMsg) > 1500 {
		t.Errorf("tool message has %d chars, want <= 1500", utf8.RuneCountInString(hugeMsg))
	}
	p := decodeGeneric(t, hugeMsg).(map[string]any)
	if p["truncated"] != true {
		t.Errorf("huge tool message not marked truncated: %s", hugeMsg[:min(200, len(hugeMsg))])
	}
	if strings.Contains(hugeMsg, "SENTINEL_M6_SECRET_KEY") {
		t.Errorf("secret leaked into tool message")
	}
	smallMsg := toolContents[1]
	if smallMsg != `{"ok":true}` {
		t.Errorf("small tool message = %q, want {\"ok\":true}", smallMsg)
	}
	SetToolResultMaxChars(0)
}

func TestToolResultOwnTruncatedKeyWinsOnlyWhenTrimmed(t *testing.T) {
	SetToolResultMaxChars(0)

	own := map[string]any{"truncated": "tool-value", "rows_truncated": 7, "rows": []any{1, 2, 3}}
	out := formatEngineToolResult(own)
	want, _ := json.Marshal(own)
	if out != string(want) {
		t.Errorf("own truncated keys altered within budget: %q", out)
	}

	SetToolResultMaxChars(2500)
	items := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		items = append(items, map[string]any{"id": i, "pad": strings.Repeat("p", 50)})
	}
	conflict := map[string]any{"truncated": "tool-value", "rows": items}
	outConflict := formatEngineToolResult(conflict)
	p := decodeGeneric(t, outConflict).(map[string]any)
	if p["truncated"] != true {
		t.Errorf("formatter truncated flag did not win: %v", p["truncated"])
	}
	if p["rows_truncated"] != json.Number("80") {
		t.Errorf("rows_truncated = %v, want 80", p["rows_truncated"])
	}
	SetToolResultMaxChars(0)
}

func TestToolResultEncoderDoesNotEscapeNonASCII(t *testing.T) {
	SetToolResultMaxChars(1000)

	out := formatEngineToolResult([]any{strings.Repeat("汉", 50), strings.Repeat("汉", 50), strings.Repeat("汉", 50), strings.Repeat("汉", 50)})
	if strings.Contains(out, `\u`) {
		t.Errorf("trimmed output escapes non-ASCII: %s", out[:min(200, len(out))])
	}
	if !strings.Contains(out, "汉") {
		t.Errorf("trimmed output lost non-ASCII text")
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	_ = enc.Encode(map[string]string{"k": "汉字😀"})
	if !strings.Contains(buf.String(), "汉字😀") {
		t.Errorf("json.Encoder escapes non-ASCII: %s", buf.String())
	}
	SetToolResultMaxChars(0)
}

// ─── Rework after the leader's independent verification (ruler 34 vectors) ───

func TestToolResultKeyCollisionIsOrderIndependent(t *testing.T) {
	SetToolResultMaxChars(2500)
	defer SetToolResultMaxChars(0)

	// A tool's own "truncated" and "rows_truncated" keys must lose to the
	// formatter's generated keys regardless of Go's map iteration order.
	items := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		items = append(items, map[string]any{"id": i, "pad": strings.Repeat("p", 50)})
	}

	for run := 0; run < 50; run++ {
		// Rebuild the map each run so the iteration order differs.
		conflict := map[string]any{}
		conflict["rows"] = items
		conflict["truncated"] = "stale"
		conflict["rows_truncated"] = 999
		out := formatEngineToolResult(conflict)
		p := decodeGeneric(t, out).(map[string]any)
		if p["rows_truncated"] != json.Number("80") {
			t.Fatalf("run %d: rows_truncated = %v, want 80 (original key overwrote the generated one)", run, p["rows_truncated"])
		}
		if p["truncated"] != true {
			t.Fatalf("run %d: truncated = %v, want true", run, p["truncated"])
		}
	}
}

func TestToolResultEnvMustBeExactlyAnInteger(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"+500", minToolResultMaxChars},      // +500 is the integer 500 -> clamped to 1000
		{"0500", minToolResultMaxChars},      // leading zeros are the integer 500 -> clamped to 1000
		{" 500 ", defaultToolResultMaxChars}, // whitespace is not trimmed -> not an integer
		{"1_000", defaultToolResultMaxChars}, // underscore is not an integer
		{"1500.7", defaultToolResultMaxChars},
		{"1.0", defaultToolResultMaxChars},
		{"1e3", defaultToolResultMaxChars},
		{"abc", defaultToolResultMaxChars},
		{"", defaultToolResultMaxChars},
		{"1200", 1200},
		{"-5", minToolResultMaxChars},
		{"999999", maxToolResultMaxChars},
		{"１２００", defaultToolResultMaxChars}, // non-ASCII digits are not integers
	}
	for _, tc := range cases {
		t.Run("env="+tc.raw, func(t *testing.T) {
			if got := parseToolResultMaxChars(tc.raw); got != tc.want {
				t.Errorf("parseToolResultMaxChars(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestToolResultTopLevelStringFallsStraightBackWhenWrapperDoesNotFit(t *testing.T) {
	// The {"result","truncated"} wrapper for a top-level string is about 2050
	// characters. When it does not fit, the fallback object is returned; the
	// bare trimmed string is never returned (rule 5).
	for _, budget := range []int{1000, 1500, 2032, 2040, 2050, 2061, 2100, 2400} {
		SetToolResultMaxChars(budget)
		out := formatEngineToolResult(strings.Repeat("t", 9000))
		if n := utf8.RuneCountInString(out); n > budget {
			t.Errorf("budget %d: output has %d chars, want <= %d", budget, n, budget)
		}
		p := decodeGeneric(t, out)
		obj, ok := p.(map[string]any)
		if !ok {
			t.Errorf("budget %d: output is %T, want an object: %s", budget, p, out[:min(80, len(out))])
			continue
		}
		// Either the rule-5 wrapper or the fallback; nothing else.
		isWrapper := obj["result"] != nil && obj["truncated"] == true
		isFallback := obj["error"] == "result too large"
		if !isWrapper && !isFallback {
			t.Errorf("budget %d: neither wrapper nor fallback, keys %v", budget, sortedKeysOf(obj))
		}
	}
	SetToolResultMaxChars(0)
}

func sortedKeysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestToolResultFallbackHalvesPreviewUntilItFits(t *testing.T) {
	// A payload of only double quotes: JSON escaping doubles every character,
	// so the first fallback object can still exceed the budget. The preview must
	// be halved and rebuilt until the object fits. These budgets are low enough
	// that every shape round fails (a 9000-quote string stays over budget even
	// after the 2000-char string rule), so the fallback is what is exercised.
	for _, budget := range []int{1000, 1100, 1200, 1500} {
		SetToolResultMaxChars(budget)
		out := formatEngineToolResult(map[string]any{"body": strings.Repeat(`"`, 9000)})
		if n := utf8.RuneCountInString(out); n > budget {
			t.Errorf("budget %d: fallback output has %d chars, want <= %d", budget, n, budget)
		}
		p := decodeGeneric(t, out).(map[string]any)
		if p["error"] != "result too large" {
			t.Errorf("budget %d: expected fallback, got %v", budget, sortedKeysOf(p))
		}
		preview, ok := p["preview"].(string)
		if !ok {
			t.Errorf("budget %d: fallback lacks a string preview", budget)
			continue
		}
		if !strings.HasSuffix(preview, "…") {
			t.Errorf("budget %d: preview does not end with an ellipsis", budget)
		}
		if set := strings.Join(sortedKeysOf(p), ","); set != "chars,error,preview" {
			t.Errorf("budget %d: fallback keys = %s", budget, set)
		}
	}
	SetToolResultMaxChars(0)
}
