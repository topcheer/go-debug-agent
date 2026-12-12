package debugagent

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestReadmeGoVersionMatchesGoMod(t *testing.T) {
	goModBytes, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	re := regexp.MustCompile(`(?m)^go\s+([0-9]+\.[0-9]+(?:\.[0-9]+)?)\s*$`)
	m := re.FindSubmatch(goModBytes)
	if len(m) < 2 {
		t.Fatalf("could not find go version directive in go.mod")
	}
	goModVer := string(m[1])
	parts := strings.Split(goModVer, ".")
	majorMinor := parts[0] + "." + parts[1]

	readmeBytes, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(readmeBytes)

	if !strings.Contains(readme, "go.mod-v"+goModVer) {
		t.Errorf("README.md go.mod badge does not match go.mod version %q", goModVer)
	}
	if !strings.Contains(readme, "Go-"+majorMinor+"%2B") {
		t.Errorf("README.md Go badge does not match %q+", majorMinor)
	}
	if !strings.Contains(readme, goModVer) {
		t.Errorf("README.md does not mention go.mod version %q", goModVer)
	}
	if strings.Contains(readme, "Go 1.21") || strings.Contains(readme, "| 1.21") {
		t.Errorf("README.md still mentions outdated Go 1.21 requirement while go.mod requires %s", goModVer)
	}
}
