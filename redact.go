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
	pemBlockRe          = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	pemTruncatedRe      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)
	jwtValueRe          = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\b`)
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
// re-serialize) and arbitrary text strings (value-pattern matching).
func redactString(s string) string {
	if s == "" || s == redactedMask {
		return s
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
		if redactedJSON, ok := tryRedactJSONString(trimmed); ok {
			return redactedJSON
		}
	}
	return redactStringByValue(s)
}

func tryRedactJSONString(s string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return "", false
	}
	// Ensure no trailing tokens after the JSON value.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return "", false
	}
	redacted := redactValueDepth(parsed, 0)
	out, err := json.Marshal(redacted)
	if err != nil {
		return "", false
	}
	return string(out), true
}

// redactJSONPayload parses a serialized JSON tool payload, applies recursive
// redaction, and re-serializes it (catching custom json.Marshaler outputs too).
func redactJSONPayload(raw string) string {
	if redacted, ok := tryRedactJSONString(raw); ok {
		return redacted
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
// strings, and plain strings) without mutating the input in place.
func redactValue(v any) any {
	return redactValueDepth(v, 0)
}

func redactField(key string, v any) any {
	return redactFieldDepth(key, v, 0)
}

func redactFieldDepth(key string, v any, depth int) any {
	if v == nil {
		return nil
	}
	if isSensitiveKeyName(key) {
		if s, ok := v.(string); ok && isSessionIDKey(key) && isHashedSessionID(s) {
			return s
		}
		if _, isBool := v.(bool); isBool {
			return v
		}
		return redactedMask
	}
	return redactValueDepth(v, depth)
}

func redactValueDepth(v any, depth int) any {
	if v == nil || depth > maxRedactDepth {
		return v
	}

	switch val := v.(type) {
	case string:
		return redactString(val)
	case bool, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, json.Number, time.Time:
		return val
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			out[k] = redactFieldDepth(k, elem, depth+1)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(val))
		for k, elem := range val {
			if isSensitiveKeyName(k) {
				if isSessionIDKey(k) && isHashedSessionID(elem) {
					out[k] = elem
				} else {
					out[k] = redactedMask
				}
			} else {
				out[k] = redactString(elem)
			}
		}
		return out
	case map[int]int64:
		out := make(map[int]int64, len(val))
		for k, elem := range val {
			out[k] = elem
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactValueDepth(elem, depth+1)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(val))
		for i, elem := range val {
			if elem == nil {
				continue
			}
			out[i] = redactValueDepth(elem, depth+1).(map[string]any)
		}
		return out
	case []string:
		out := make([]string, len(val))
		for i, elem := range val {
			out[i] = redactString(elem)
		}
		return out
	case error:
		return redactString(val.Error())
	}

	return redactReflect(reflect.ValueOf(v), depth)
}

func redactReflect(rv reflect.Value, depth int) any {
	if !rv.IsValid() || depth > maxRedactDepth {
		return nil
	}
	if rv.Type() == timeType {
		return rv.Interface()
	}

	switch rv.Kind() {
	case reflect.Ptr:
		if rv.IsNil() {
			return nil
		}
		return redactReflect(rv.Elem(), depth+1)
	case reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return redactValueDepth(rv.Elem().Interface(), depth+1)
	case reflect.String:
		return redactString(rv.String())
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return rv.Interface()
	case reflect.Map:
		if rv.IsNil() {
			return rv.Interface()
		}
		if rv.Type().Key().Kind() == reflect.String {
			out := make(map[string]any, rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				k := iter.Key().String()
				mv := iter.Value()
				var elem any
				if mv.CanInterface() {
					elem = mv.Interface()
				}
				out[k] = redactFieldDepth(k, elem, depth+1)
			}
			return out
		}
		return rv.Interface()
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return rv.Interface()
		}
		n := rv.Len()
		elemType := rv.Type().Elem()
		sameType := true
		redactedElems := make([]any, n)
		for i := 0; i < n; i++ {
			elem := rv.Index(i)
			if !elem.CanInterface() {
				sameType = false
				continue
			}
			r := redactValueDepth(elem.Interface(), depth+1)
			redactedElems[i] = r
			if r == nil || reflect.TypeOf(r) != elemType {
				sameType = false
			}
		}
		if sameType && rv.Kind() == reflect.Slice {
			outSlice := reflect.MakeSlice(rv.Type(), n, n)
			for i, r := range redactedElems {
				outSlice.Index(i).Set(reflect.ValueOf(r))
			}
			return outSlice.Interface()
		}
		return redactedElems
	case reflect.Struct:
		return redactStruct(rv, depth)
	default:
		if rv.CanInterface() {
			return rv.Interface()
		}
		return nil
	}
}

// redactStruct redacts all exported fields of a struct. If every redacted field
// retains its Go field type (e.g. activeEntry, ErrorEntry, LogEntry), a typed
// struct copy is returned to preserve existing Go callers' type assertions;
// otherwise a map[string]any is returned (e.g. when a numeric/object sensitive
// field must become "[REDACTED]").
func redactStruct(rv reflect.Value, depth int) any {
	rt := rv.Type()
	copyVal := reflect.New(rt).Elem()
	canKeepStruct := true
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

		// Sensitive if EITHER the Go field name or its JSON tag is sensitive.
		effectiveKey := jsonName
		if isSensitiveKeyName(sf.Name) && !isSensitiveKeyName(jsonName) {
			effectiveKey = sf.Name
		}

		redacted := redactFieldDepth(effectiveKey, fv.Interface(), depth+1)
		asMap[jsonName] = redacted

		if canKeepStruct {
			dst := copyVal.Field(i)
			if redacted == nil {
				if dst.Kind() == reflect.Ptr || dst.Kind() == reflect.Map || dst.Kind() == reflect.Slice || dst.Kind() == reflect.Interface {
					dst.Set(reflect.Zero(dst.Type()))
				} else {
					canKeepStruct = false
				}
			} else {
				rvRedacted := reflect.ValueOf(redacted)
				if rvRedacted.Type().AssignableTo(dst.Type()) {
					dst.Set(rvRedacted)
				} else {
					canKeepStruct = false
				}
			}
		}
	}

	if canKeepStruct {
		return copyVal.Interface()
	}
	return asMap
}
