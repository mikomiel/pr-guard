//go:build unix

package adapter

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only the operator's start arguments reach the process of a backend.
func TestProcessArguments(t *testing.T) {
	const record = `printf '%s\n' "$@" >>"$d/args"; cat >>"$d/requests"`
	recorder, dir := testProgram(t, record)
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	builtIn, err := NewBuiltIn(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	builtIn.path = recorder.path // The test binary cannot record its arguments.
	for _, tc := range []struct {
		program *Program
		want    string
	}{
		{builtIn, "backend\n--config\n" + config + "\n"},
		{recorder, "\n"}, // A --backend program gets none. printf then prints one empty line.
	} {
		os.Remove(filepath.Join(dir, "args"))
		os.Remove(filepath.Join(dir, "requests"))
		tc.program.Read(t.Context(), contract.Request{Version: 1, Operation: contract.Lanes, Repository: "from-the-client"})
		args, _ := os.ReadFile(filepath.Join(dir, "args"))
		requests, _ := os.ReadFile(filepath.Join(dir, "requests"))
		if string(args) != tc.want || !strings.Contains(string(requests), "from-the-client") {
			t.Errorf("arguments %q, request %s", args, requests)
		}
	}
}

// The built-in backend has only the workspace tools that it implements.
func TestOfferedTools(t *testing.T) {
	p, _ := testProgram(t, "")
	p.offers = func(op contract.Operation) bool { return op == contract.OpPreview }
	ct, st := mcp.NewInMemoryTransports()
	ss, err := NewProgramServer(p).Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	var names []string
	for tool, err := range cs.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"ci_status", "lanes", "preview", "publish_requirements", "status", "wait_event", "workflow_status"}
	if !slices.Equal(names, want) {
		t.Errorf("tools: %v", names)
	}
}
