package debugagent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Shared JWT vectors of M8 rule R7 (docs/design/probes/m8/jwt-vectors.json,
// byte-identical copy in testdata/): what counts as a JWT-like token. The whole
// token is masked, never a part of it; segments after the first may be empty or
// short, and every further dot-separated segment belongs to the token.
//
// redacted:false -> the output equals the input.
// redacted:true  -> the output changes, and no dot-separated segment of 6 or
//
//	more characters of any token appears in the output. A token is a
//	string, or a list of parts to join (a part is a string, or
//	{"repeat": [unit, times]}).
type jwtVectorPart = json.RawMessage

type jwtVector struct {
	Name     string          `json:"name"`
	Redacted bool            `json:"redacted"`
	Tokens   []jwtVectorPart `json:"tokens"`
	Parts    []jwtVectorPart `json:"parts"`
	Note     string          `json:"note"`
}

type jwtVectorFile struct {
	Vectors []jwtVector `json:"vectors"`
}

// joinJWTVectorParts renders parts: a string, or {"repeat": [unit, times]}.
func joinJWTVectorParts(t *testing.T, parts []jwtVectorPart) string {
	t.Helper()
	var sb strings.Builder
	for i, raw := range parts {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			sb.WriteString(s)
			continue
		}
		var rep struct {
			Repeat []json.RawMessage `json:"repeat"`
		}
		if err := json.Unmarshal(raw, &rep); err != nil || len(rep.Repeat) != 2 {
			t.Fatalf("part %d: neither a string nor {\"repeat\": [unit, times]}: %s", i, string(raw))
		}
		if err := json.Unmarshal(rep.Repeat[0], &s); err != nil {
			t.Fatalf("part %d: repeat unit is not a string: %s", i, string(rep.Repeat[0]))
		}
		var times int
		if err := json.Unmarshal(rep.Repeat[1], &times); err != nil {
			t.Fatalf("part %d: repeat count is not an integer: %s", i, string(rep.Repeat[1]))
		}
		sb.WriteString(strings.Repeat(s, times))
	}
	return sb.String()
}

// renderJWTVectorToken renders one entry of "tokens": a string, or an array of
// parts.
func renderJWTVectorToken(t *testing.T, raw jwtVectorPart) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var pieces []jwtVectorPart
	if err := json.Unmarshal(raw, &pieces); err != nil {
		t.Fatalf("token entry is neither a string nor an array of parts: %s", string(raw))
	}
	return joinJWTVectorParts(t, pieces)
}

func longTokenSegments(token string) []string {
	var segs []string
	for _, seg := range strings.Split(token, ".") {
		if len(seg) >= 6 {
			segs = append(segs, seg)
		}
	}
	return segs
}

func TestM3R7_JWTVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/jwt-vectors.json")
	if err != nil {
		t.Fatalf("read shared vectors: %v", err)
	}
	var file jwtVectorFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	if len(file.Vectors) != 17 {
		t.Errorf("vectors = %d, want 17 (the shared file of rule R7)", len(file.Vectors))
	}

	for _, v := range file.Vectors {
		v := v
		t.Run(v.Name, func(t *testing.T) {
			in := joinJWTVectorParts(t, v.Parts)
			out := redactString(in)
			if !v.Redacted {
				if out != in {
					t.Errorf("must come back unchanged; input %q, output %q", in, out)
				}
				return
			}
			if out == in {
				t.Errorf("must change, but the output equals the input (%d characters)", len(in))
			}
			for i, rawToken := range v.Tokens {
				token := renderJWTVectorToken(t, rawToken)
				for _, seg := range longTokenSegments(token) {
					if strings.Contains(out, seg) {
						t.Errorf("token %d: a segment of %d characters survived in the output (starts %q); output: %.160q",
							i, len(seg), seg[:12], out)
					}
				}
			}
		})
	}
}
