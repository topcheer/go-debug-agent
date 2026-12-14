package debugagent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// redactedMask is the single uniform replacement marker across all tools and
// ports. It never exposes prefix/suffix characters or original secret length.
const redactedMask = "[REDACTED]"

const maxRedactDepth = 32

// ─── Key-name classification (M3 Rules 2 & 3) ────────────────────────────────

var metadataKeyWords = map[string]struct{}{
	"count":      {},
	"size":       {},
	"length":     {},
	"enabled":    {},
	"present":    {},
	"type":       {},
	"name":       {},
	"ttl":        {},
	"expiry":     {},
	"max":        {},
	"min":        {},
	"limit":      {},
	"timeout":    {},
	"age":        {},
	"status":     {},
	"policy":     {},
	"algorithm":  {},
	"configured": {},
	"required":   {},
	"rotation":   {},
}

// Short stems matched only as whole tokens (to avoid substring false positives).
var sensitiveTokenStems = map[string]struct{}{
	"password":      {},
	"passwords":     {},
	"passwd":        {},
	"pwd":           {},
	"secret":        {},
	"secrets":       {},
	"token":         {},
	"tokens":        {},
	"credential":    {},
	"credentials":   {},
	"authorization": {},
	"cookie":        {},
	"cookies":       {},
	"jwt":           {},
	"jwts":          {},
	"bearer":        {},
	"dsn":           {},
	"dsns":          {},
}

// Long / multi-word stems matched against the normalized separator-free key.
var sensitiveJoinedStems = []string{
	"password",
	"passwd",
	"secret",
	"token",
	"apikey",
	"accesskey",
	"privatekey",
	"signingkey",
	"encryptionkey",
	"credential",
	"authorization",
	"cookie",
	"setcookie",
	"sessionid",
	"connectionstring",
	"clientsecret",
	"accountkey",
	"sharedaccesskey",
	"bearer",
}

// splitKeyWords splits a key on separators (-, _, space, ., /, :) and camelCase
// / acronym boundaries, returning lowercase alphanumeric tokens.
func splitKeyWords(key string) []string {
	var words []string
	runes := []rune(key)
	var cur []rune

	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}

	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextIsLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}

// isSensitiveKeyName reports whether key refers to a secret value rather than
// metadata, following M3 Rules 2 & 3 (case-insensitive, separator-insensitive,
// camelCase-aware, with metadata exemptions).
func isSensitiveKeyName(key string) bool {
	words := splitKeyWords(key)
	if len(words) == 0 {
		return false
	}
	// Metadata prefix exemptions: has_*, is_*
	if words[0] == "has" || words[0] == "is" {
		return false
	}
	for _, w := range words {
		if _, exempt := metadataKeyWords[w]; exempt {
			return false
		}
	}
	for _, w := range words {
		if _, hit := sensitiveTokenStems[w]; hit {
			return true
		}
	}
	joined := strings.Join(words, "")
	for _, stem := range sensitiveJoinedStems {
		if strings.Contains(joined, stem) {
			return true
		}
	}
	return false
}

func isSessionIDKey(key string) bool {
	words := splitKeyWords(key)
	if len(words) == 0 || words[0] == "has" || words[0] == "is" {
		return false
	}
	for _, w := range words {
		if _, exempt := metadataKeyWords[w]; exempt {
			return false
		}
	}
	joined := strings.Join(words, "")
	return strings.Contains(joined, "sessionid")
}

// ─── Session ID fingerprinting (M3 Rule 6) ───────────────────────────────────

var hashedSessionIDRe = regexp.MustCompile(`^sha256:[0-9a-f]{8}$`)

func isHashedSessionID(s string) bool {
	return hashedSessionIDRe.MatchString(s)
}

// hashSessionID returns a non-reversible 8-hex-char SHA-256 fingerprint for a
// raw session identifier, prefixed with "sha256:" so it is self-describing and
// preserved idempotently by the exit redactor.
func hashSessionID(raw string) string {
	if raw == "" {
		return ""
	}
	if isHashedSessionID(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])[:8]
}

// ─── Value-pattern redaction (M3 Rule 4) ─────────────────────────────────────

var (
	pemBlockRe     = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	pemTruncatedRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)
	// R7: a token starts with eyJ, goes on with at least 4 base64url
	// characters and is followed by two or more dot-separated segments; every
	// further segment belongs to the token and a segment after the first may
	// be empty (an encrypted token whose key is not in it). \b stands in for
	// the "not next to a letter, digit or underscore" rule (Go has no
	// lookaround). The whole token is masked, never its first three segments.
	jwtValueRe          = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}(?:\.[A-Za-z0-9_-]*){2,}\b`)
	secretPrefixRe      = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{6,}|ghp_[A-Za-z0-9_]{6,}|github_pat_[A-Za-z0-9_]{6,}|AKIA[0-9A-Z]{12,}|AIza[0-9A-Za-z_-]{10,}|xox[a-zA-Z]-[0-9A-Za-z-]{6,}|glpat-[0-9A-Za-z_-]{6,}|hvs\.[0-9A-Za-z_-]{6,})`)
	urlCredsRe          = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@:]*):([^/\s@]+)@`)
	connStringSecretRe  = regexp.MustCompile(`(?i)(\b(?:password|pwd|accountkey|sharedaccesskey)\s*=\s*)(?:"[^"]*"|'[^']*'|[^;\s,&"']+)`)
	queryParamSecretRe  = regexp.MustCompile(`(?i)([?&])((?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|token|secret|client[_-]?secret|password|passwd|pwd|sig|signature|session[_-]?id|key|credential|jwt|bearer|x-api-key))=([^&#\s"']+)`)
	bearerAuthRe        = regexp.MustCompile(`(?i)\b(Bearer)\s+([A-Za-z0-9._~+/=-]{4,})`)
	basicAuthRe         = regexp.MustCompile(`\b(Basic)\s+([A-Za-z0-9._~+/=-]{6,})`)
	sensitiveHeaderLine = regexp.MustCompile(`(?im)^(\s*(?:Authorization|Proxy-Authorization|Cookie|Set-Cookie|X-API-Key)\s*:\s*)(.+)$`)
	sensitiveHeaderInl  = regexp.MustCompile(`(?i)(\b(?:Authorization|Proxy-Authorization|Set-Cookie|X-API-Key)\s*:\s*)([^\r\n,;"']+)`)
)

func isAllLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}

// redactStringByValue scrubs secret value patterns from any string regardless
// of its enclosing key name (M3 Rule 4).
func redactStringByValue(s string) string {
	if s == "" || s == redactedMask {
		return s
	}
	if strings.Contains(s, "PRIVATE KEY") {
		s = pemBlockRe.ReplaceAllString(s, redactedMask)
		s = pemTruncatedRe.ReplaceAllString(s, redactedMask)
	}
	if strings.Contains(s, ":") {
		s = sensitiveHeaderLine.ReplaceAllString(s, "${1}"+redactedMask)
		s = sensitiveHeaderInl.ReplaceAllString(s, "${1}"+redactedMask)
	}
	if strings.Contains(s, "://") && strings.Contains(s, "@") {
		s = urlCredsRe.ReplaceAllString(s, "${1}"+redactedMask+"@")
	}
	if strings.Contains(s, "=") {
		s = connStringSecretRe.ReplaceAllString(s, "${1}"+redactedMask)
		if strings.Contains(s, "?") || strings.Contains(s, "&") {
			s = queryParamSecretRe.ReplaceAllString(s, "${1}${2}="+redactedMask)
		}
	}
	if strings.Contains(s, "eyJ") {
		s = jwtValueRe.ReplaceAllString(s, redactedMask)
	}
	s = secretPrefixRe.ReplaceAllString(s, redactedMask)
	if strings.Contains(s, " ") || strings.Contains(s, "\t") {
		s = bearerAuthRe.ReplaceAllStringFunc(s, func(m string) string {
			parts := bearerAuthRe.FindStringSubmatch(m)
			if len(parts) < 3 {
				return m
			}
			tok := parts[2]
			switch strings.ToLower(tok) {
			case "token", "auth", "authentication", "header":
				return m
			}
			return parts[1] + " " + redactedMask
		})
		s = basicAuthRe.ReplaceAllStringFunc(s, func(m string) string {
			parts := basicAuthRe.FindStringSubmatch(m)
			if len(parts) < 3 {
				return m
			}
			// Avoid false positives on English prose like "Basic authentication".
			if isAllLowerASCII(parts[2]) {
				return m
			}
			return parts[1] + " " + redactedMask
		})
	}
	return s
}

// redactString handles both JSON strings (parse -> recursively redact ->
// re-serialize only if changed) and arbitrary text strings (value-pattern matching).
func redactString(s string) string {
	out, _ := redactStringChanged(s)
	return out
}

func redactStringChanged(s string) (string, bool) {
	if s == "" || s == redactedMask {
		return s, false
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
		if res, isJSON, changed := tryRedactJSONStringChanged(s, trimmed); isJSON {
			return res, changed
		}
	}
	out := redactStringByValue(s)
	return out, out != s
}

func tryRedactJSONStringChanged(orig, trimmed string) (result string, isJSON bool, changed bool) {
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return "", false, false
	}
	// Ensure no trailing tokens after the JSON value.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return "", false, false
	}
	redacted, didChange := redactValueChanged(parsed, 0)
	if !didChange {
		return orig, true, false
	}
	out, err := json.Marshal(redacted)
	if err != nil {
		return "", false, false
	}
	return string(out), true, true
}

// redactJSONPayload parses a serialized JSON tool payload, applies recursive
// redaction, and re-serializes it only when something was actually redacted
// (preserving original key order, number formatting, and whitespace otherwise).
func redactJSONPayload(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
		if res, isJSON, _ := tryRedactJSONStringChanged(raw, trimmed); isJSON {
			return res
		}
	}
	return redactStringByValue(raw)
}

// redactCacheKey redacts sensitive segments inside cache keys such as
// "session:<raw-id>", "token:<raw-token>", or keys containing URL/token values,
// while keeping non-sensitive keys like "order:12345" intact.
func redactCacheKey(key string) string {
	for _, sep := range []string{":", "="} {
		if idx := strings.Index(key, sep); idx > 0 && idx < len(key)-1 {
			prefix := key[:idx]
			if isSensitiveCacheKeyPrefix(prefix) {
				return prefix + sep + redactedMask
			}
		}
	}
	return redactStringByValue(key)
}

func isSensitiveCacheKeyPrefix(prefix string) bool {
	if isSensitiveKeyName(prefix) {
		return true
	}
	words := splitKeyWords(prefix)
	for _, w := range words {
		switch w {
		case "session", "sessions", "sess", "auth":
			return true
		}
	}
	return false
}

// ─── Recursive value redaction (M3 Rule 1) ───────────────────────────────────

var timeType = reflect.TypeOf(time.Time{})

// redactValue recursively redacts any Go value (maps, slices, structs, JSON
// strings, and plain strings) without mutating the input in place. For any
// subtree with no secret masked, it returns the original value unchanged,
// preserving exact Go dynamic types and reference identity.
func redactValue(v any) any {
	out, _ := redactValueChanged(v, 0)
	return out
}

func redactField(key string, v any) any {
	out, _ := redactFieldChanged(key, v, 0)
	return out
}

func redactFieldChanged(key string, v any, depth int) (any, bool) {
	if v == nil {
		return nil, false
	}
	if isSensitiveKeyName(key) {
		if s, ok := v.(string); ok {
			if s == redactedMask || (isSessionIDKey(key) && isHashedSessionID(s)) {
				return s, false
			}
			return redactedMask, true
		}
		if _, isBool := v.(bool); isBool {
			return v, false
		}
		return redactedMask, true
	}
	return redactValueChanged(v, depth)
}

func redactValueChanged(v any, depth int) (any, bool) {
	if v == nil || depth > maxRedactDepth {
		return v, false
	}

	switch val := v.(type) {
	case string:
		return redactStringChanged(val)
	case bool, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, json.Number, time.Time:
		return val, false
	case map[string]any:
		var out map[string]any
		for k, elem := range val {
			r, c := redactFieldChanged(k, elem, depth+1)
			if c {
				if out == nil {
					out = make(map[string]any, len(val))
					for k2, v2 := range val {
						out[k2] = v2
					}
				}
				out[k] = r
			}
		}
		if out == nil {
			return val, false
		}
		return out, true
	case map[string]string:
		var out map[string]string
		for k, elem := range val {
			var r string
			var c bool
			if isSensitiveKeyName(k) {
				if elem == redactedMask || (isSessionIDKey(k) && isHashedSessionID(elem)) {
					r, c = elem, false
				} else {
					r, c = redactedMask, true
				}
			} else {
				r, c = redactStringChanged(elem)
			}
			if c {
				if out == nil {
					out = make(map[string]string, len(val))
					for k2, v2 := range val {
						out[k2] = v2
					}
				}
				out[k] = r
			}
		}
		if out == nil {
			return val, false
		}
		return out, true
	case map[int]int64:
		return val, false
	case []any:
		var out []any
		for i, elem := range val {
			r, c := redactValueChanged(elem, depth+1)
			if c {
				if out == nil {
					out = make([]any, len(val))
					copy(out, val)
				}
				out[i] = r
			}
		}
		if out == nil {
			return val, false
		}
		return out, true
	case []map[string]any:
		var out []map[string]any
		for i, elem := range val {
			if elem == nil {
				continue
			}
			r, c := redactValueChanged(elem, depth+1)
			if c {
				if out == nil {
					out = make([]map[string]any, len(val))
					copy(out, val)
				}
				out[i] = r.(map[string]any)
			}
		}
		if out == nil {
			return val, false
		}
		return out, true
	case []string:
		var out []string
		for i, elem := range val {
			r, c := redactStringChanged(elem)
			if c {
				if out == nil {
					out = make([]string, len(val))
					copy(out, val)
				}
				out[i] = r
			}
		}
		if out == nil {
			return val, false
		}
		return out, true
	case error:
		orig := val.Error()
		out, c := redactStringChanged(orig)
		if !c {
			return val, false
		}
		return out, true
	}

	return redactReflectChanged(reflect.ValueOf(v), depth)
}

func redactReflectChanged(rv reflect.Value, depth int) (any, bool) {
	if !rv.IsValid() || depth > maxRedactDepth {
		if rv.IsValid() && rv.CanInterface() {
			return rv.Interface(), false
		}
		return nil, false
	}
	if rv.Type() == timeType {
		return rv.Interface(), false
	}

	switch rv.Kind() {
	case reflect.Ptr:
		if rv.IsNil() {
			return rv.Interface(), false
		}
		r, changed := redactReflectChanged(rv.Elem(), depth+1)
		if !changed {
			return rv.Interface(), false
		}
		if r != nil && reflect.TypeOf(r).AssignableTo(rv.Type().Elem()) {
			p := reflect.New(rv.Type().Elem())
			p.Elem().Set(reflect.ValueOf(r))
			return p.Interface(), true
		}
		return r, true
	case reflect.Interface:
		if rv.IsNil() {
			return nil, false
		}
		r, changed := redactValueChanged(rv.Elem().Interface(), depth+1)
		if !changed {
			return rv.Interface(), false
		}
		return r, true
	case reflect.String:
		orig := rv.String()
		out, changed := redactStringChanged(orig)
		if !changed {
			return rv.Interface(), false
		}
		return reflect.ValueOf(out).Convert(rv.Type()).Interface(), true
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return rv.Interface(), false
	case reflect.Map:
		return redactReflectMapChanged(rv, depth)
	case reflect.Slice, reflect.Array:
		return redactReflectSeqChanged(rv, depth)
	case reflect.Struct:
		return redactStructChanged(rv, depth)
	default:
		if rv.CanInterface() {
			return rv.Interface(), false
		}
		return nil, false
	}
}

func isScalarNonStringKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func redactReflectMapChanged(rv reflect.Value, depth int) (any, bool) {
	if rv.IsNil() {
		return rv.Interface(), false
	}
	if rv.Type().Key().Kind() == reflect.String {
		elemType := rv.Type().Elem()
		var updates map[string]any
		canKeepType := true

		iter := rv.MapRange()
		for iter.Next() {
			k := iter.Key().String()
			mv := iter.Value()
			if !mv.CanInterface() {
				continue
			}
			r, c := redactFieldChanged(k, mv.Interface(), depth+1)
			if c {
				if updates == nil {
					updates = make(map[string]any)
				}
				updates[k] = r
				if r == nil {
					if elemType.Kind() != reflect.Ptr && elemType.Kind() != reflect.Map && elemType.Kind() != reflect.Slice && elemType.Kind() != reflect.Interface {
						canKeepType = false
					}
				} else if !reflect.TypeOf(r).AssignableTo(elemType) {
					canKeepType = false
				}
			}
		}
		if len(updates) == 0 {
			return rv.Interface(), false
		}
		if canKeepType {
			out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
			iter = rv.MapRange()
			for iter.Next() {
				rk := iter.Key()
				if r, ok := updates[rk.String()]; ok {
					if r == nil {
						out.SetMapIndex(rk, reflect.Zero(elemType))
					} else {
						out.SetMapIndex(rk, reflect.ValueOf(r))
					}
				} else {
					out.SetMapIndex(rk, iter.Value())
				}
			}
			return out.Interface(), true
		}
		outAny := make(map[string]any, rv.Len())
		iter = rv.MapRange()
		for iter.Next() {
			k := iter.Key().String()
			if r, ok := updates[k]; ok {
				outAny[k] = r
			} else if iter.Value().CanInterface() {
				outAny[k] = iter.Value().Interface()
			}
		}
		return outAny, true
	}

	// Non-string-keyed map: skip scalar-only value types immediately.
	elemType := rv.Type().Elem()
	if isScalarNonStringKind(elemType.Kind()) {
		return rv.Interface(), false
	}
	var out reflect.Value
	canKeepType := true
	type kvUpdate struct {
		key reflect.Value
		val any
	}
	var updates []kvUpdate
	iter := rv.MapRange()
	for iter.Next() {
		mv := iter.Value()
		if !mv.CanInterface() {
			continue
		}
		r, c := redactValueChanged(mv.Interface(), depth+1)
		if c {
			updates = append(updates, kvUpdate{key: iter.Key(), val: r})
			if r != nil && !reflect.TypeOf(r).AssignableTo(elemType) {
				canKeepType = false
			}
		}
	}
	if len(updates) == 0 {
		return rv.Interface(), false
	}
	if canKeepType {
		out = reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter = rv.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), iter.Value())
		}
		for _, u := range updates {
			if u.val == nil {
				out.SetMapIndex(u.key, reflect.Zero(elemType))
			} else {
				out.SetMapIndex(u.key, reflect.ValueOf(u.val))
			}
		}
		return out.Interface(), true
	}
	outAny := make(map[any]any, rv.Len())
	iter = rv.MapRange()
	for iter.Next() {
		if iter.Key().CanInterface() && iter.Value().CanInterface() {
			outAny[iter.Key().Interface()] = iter.Value().Interface()
		}
	}
	for _, u := range updates {
		if u.key.CanInterface() {
			outAny[u.key.Interface()] = u.val
		}
	}
	return outAny, true
}

func redactReflectSeqChanged(rv reflect.Value, depth int) (any, bool) {
	if rv.Kind() == reflect.Slice && rv.IsNil() {
		return rv.Interface(), false
	}
	n := rv.Len()
	elemType := rv.Type().Elem()
	if isScalarNonStringKind(elemType.Kind()) {
		return rv.Interface(), false
	}

	var updates map[int]any
	canKeepType := true
	for i := 0; i < n; i++ {
		elem := rv.Index(i)
		if !elem.CanInterface() {
			continue
		}
		r, c := redactValueChanged(elem.Interface(), depth+1)
		if c {
			if updates == nil {
				updates = make(map[int]any)
			}
			updates[i] = r
			if r == nil {
				if elemType.Kind() != reflect.Ptr && elemType.Kind() != reflect.Map && elemType.Kind() != reflect.Slice && elemType.Kind() != reflect.Interface {
					canKeepType = false
				}
			} else if !reflect.TypeOf(r).AssignableTo(elemType) {
				canKeepType = false
			}
		}
	}
	if len(updates) == 0 {
		return rv.Interface(), false
	}
	if canKeepType {
		var out reflect.Value
		if rv.Kind() == reflect.Slice {
			out = reflect.MakeSlice(rv.Type(), n, n)
			reflect.Copy(out, rv)
		} else {
			out = reflect.New(rv.Type()).Elem()
			out.Set(rv)
		}
		for i, r := range updates {
			if r == nil {
				out.Index(i).Set(reflect.Zero(elemType))
			} else {
				out.Index(i).Set(reflect.ValueOf(r))
			}
		}
		return out.Interface(), true
	}
	outAny := make([]any, n)
	for i := 0; i < n; i++ {
		if r, ok := updates[i]; ok {
			outAny[i] = r
		} else if rv.Index(i).CanInterface() {
			outAny[i] = rv.Index(i).Interface()
		}
	}
	return outAny, true
}

// redactStructChanged redacts exported fields of a struct. If no field changes,
// the original struct value is returned unchanged. If any field changes and all
// changed values still fit their struct field types, a typed copy is returned;
// otherwise a map[string]any is returned (e.g. when a numeric/object sensitive
// field must become "[REDACTED]").
func redactStructChanged(rv reflect.Value, depth int) (any, bool) {
	rt := rv.Type()
	var changedFields map[int]any
	canKeepStruct := true

	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		fv := rv.Field(i)
		if !fv.CanInterface() {
			continue
		}
		jsonName := sf.Name
		if tag := sf.Tag.Get("json"); tag != "" {
			if tag == "-" {
				continue
			}
			if idx := strings.Index(tag, ","); idx >= 0 {
				if tag[:idx] != "" {
					jsonName = tag[:idx]
				}
			} else {
				jsonName = tag
			}
		}

		// Sensitive if EITHER the Go field name or its JSON tag is sensitive.
		effectiveKey := jsonName
		if isSensitiveKeyName(sf.Name) && !isSensitiveKeyName(jsonName) {
			effectiveKey = sf.Name
		}

		r, c := redactFieldChanged(effectiveKey, fv.Interface(), depth+1)
		if c {
			if changedFields == nil {
				changedFields = make(map[int]any)
			}
			changedFields[i] = r
			if r == nil {
				k := sf.Type.Kind()
				if k != reflect.Ptr && k != reflect.Map && k != reflect.Slice && k != reflect.Interface {
					canKeepStruct = false
				}
			} else if !reflect.TypeOf(r).AssignableTo(sf.Type) {
				canKeepStruct = false
			}
		}
	}

	if len(changedFields) == 0 {
		return rv.Interface(), false
	}

	if canKeepStruct {
		copyVal := reflect.New(rt).Elem()
		copyVal.Set(rv)
		for i, r := range changedFields {
			dst := copyVal.Field(i)
			if r == nil {
				dst.Set(reflect.Zero(dst.Type()))
			} else {
				dst.Set(reflect.ValueOf(r))
			}
		}
		return copyVal.Interface(), true
	}

	asMap := make(map[string]any, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		fv := rv.Field(i)
		if !fv.CanInterface() {
			continue
		}
		jsonName := sf.Name
		if tag := sf.Tag.Get("json"); tag != "" {
			if tag == "-" {
				continue
			}
			if idx := strings.Index(tag, ","); idx >= 0 {
				if tag[:idx] != "" {
					jsonName = tag[:idx]
				}
			} else {
				jsonName = tag
			}
		}
		if r, ok := changedFields[i]; ok {
			asMap[jsonName] = r
		} else {
			asMap[jsonName] = fv.Interface()
		}
	}
	return asMap, true
}
