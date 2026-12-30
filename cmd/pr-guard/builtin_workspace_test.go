//go:build linux || darwin

package main

import (
	"bytes"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// bareRepository makes the repository owner/name below a new directory. It
// returns the directory, a server of Git for it and the tip of the main branch.
func bareRepository(t *testing.T) (root string, server *cgi.Handler, tip string) {
	t.Helper()
	root = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--initial-branch=main", "seed")
	git("-C", "seed", "commit", "--quiet", "--allow-empty", "-m", "base")
	git("clone", "--quiet", "--bare", "seed", "owner/name.git")
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	return root, &cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}, git("-C", "seed", "rev-parse", "HEAD")
}

// workspaceConfig writes a configuration that can make workspaces of one
// repository. It returns the directory of the test, the file, the content of the
// file without the keys of the top level, and those keys.
func workspaceConfig(t *testing.T) (root, path string, raw []byte, top string) {
	t.Helper()
	root, repositories, _ := bareRepository(t)
	path = forgeConfig(t, "", repositories.ServeHTTP)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Keys of the top level come before the first table.
	top = "version = 1\nprincipal = \"agent\"\nstate_dir = \"" + filepath.Join(root, "state") +
		"\"\nworkspace_dir = \"" + filepath.Join(root, "work") + "\"\n"
	if err := os.WriteFile(path, append([]byte(top), raw[len("version = 1\n"):]...), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, path, raw, top
}

// The adapter accepts the workspace replies of the built-in backend, and the
// end of a connection releases its leases.
func TestBuiltInWorkspaces(t *testing.T) {
	t.Parallel()
	_, path, raw, top := workspaceConfig(t)

	connect := func() (*mcp.ClientSession, func(string, map[string]any) map[string]any) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp", "--config", path)
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return cs, func(name string, args map[string]any) map[string]any {
			t.Helper()
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != "ok" {
				t.Fatalf("%s: %+v, %v", name, res, err)
			}
			return res.StructuredContent.(map[string]any)
		}
	}
	first, call := connect()
	made := call("prepare", map[string]any{"repository": "sample"})
	handle := made["handle"]
	if _, err := os.Stat(filepath.Join(made["path"].(string), ".git")); err != nil || made["repository"] != "sample" {
		t.Errorf("prepare: %v, %v", made, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, call := connect()
	defer second.Close()
	lane := call("lanes", map[string]any{})["lanes"].([]any)[0].(map[string]any)
	if lane["handle"] != handle || lane["holder"] != "none" {
		t.Errorf("after the release: %v", lane)
	}
	if got := call("claim", map[string]any{"handle": handle}); got["taken_over"] != true {
		t.Errorf("claim: %v", got)
	}
	if got := call("preview", map[string]any{"handle": handle}); got["tip"] != "absent" || len(got["changes"].([]any)) != 0 {
		t.Errorf("preview: %v", got)
	}

	// Without a principal, an empty list would hide the workspaces.
	lost := strings.Replace(top, "principal = \"agent\"\n", "", 1) + string(raw[len("version = 1\n"):])
	if err := os.WriteFile(path, []byte(lost), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if code := runCLI(t.Context(), []string{"doctor", "--config", path}, nil, &out, &diag, nil); code != 3 ||
		!strings.Contains(out.String(), `"reason":"backend_unavailable"`) || !strings.Contains(diag.String(), "lanes needs principal") {
		t.Errorf("doctor: exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
}
