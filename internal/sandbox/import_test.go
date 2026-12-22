package sandbox

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestNotInProduction(t *testing.T) {
	const module = "github.com/mikomiel/pr-guard/"
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps",
		module+"cmd/pr-guard", module+"cmd/pr-guard-bench", module+"internal/adapter").Output()
	if err != nil {
		t.Fatal(err)
	}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, module+"internal/contract") {
		t.Fatal("dependency list is incomplete")
	}
	for _, dep := range deps {
		if strings.HasPrefix(dep, module+"internal/sandbox") {
			t.Errorf("production code imports %s", dep)
		}
	}
}
