//go:build linux || darwin

package main

import (
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The adapter accepts the prepare reply of the built-in backend.
func TestBuiltInPrepare(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	git("init", "--quiet", "--initial-branch=main", "seed")
	git("-C", "seed", "commit", "--quiet", "--allow-empty", "-m", "base")
	git("clone", "--quiet", "--bare", "seed", "owner/name.git")
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	path := forgeConfig(t, "", (&cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}).ServeHTTP)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Keys of the top level come before the first table.
	top := "version = 1\nprincipal = \"agent\"\nstate_dir = \"" + filepath.Join(root, "state") +
		"\"\nworkspace_dir = \"" + filepath.Join(root, "work") + "\"\n"
	if err := os.WriteFile(path, append([]byte(top), raw[len("version = 1\n"):]...), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp", "--config", path)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare", Arguments: map[string]any{"repository": "sample"}})
	if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != "ok" {
		t.Fatalf("prepare: %+v, %v", res, err)
	}
	made := res.StructuredContent.(map[string]any)
	if _, err := os.Stat(filepath.Join(made["path"].(string), ".git")); err != nil || made["repository"] != "sample" {
		t.Errorf("prepare: %v, %v", made, err)
	}
}
