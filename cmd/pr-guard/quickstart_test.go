//go:build unix

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestQuickStart runs the commands of docs/quick-start.md against the built
// program and a fake Forgejo. Only the address and the token are replaced, and
// "go install" is left out. It then checks the built-in backend of the same
// configuration with TestConformance.
func TestQuickStart(t *testing.T) {
	page, err := os.ReadFile("../../docs/quick-start.md")
	if err != nil {
		t.Fatal(err)
	}
	const token = "synthetic-quick-start-token"
	server := httptest.NewServer(fakeForgejo(token,
		`{"id":1,"context":"CI / test (pull_request)","status":"success","description":"","target_url":"","creator":null}`))
	defer server.Close()
	bin, home := t.TempDir(), t.TempDir()
	program := filepath.Join(bin, "pr-guard")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	config := filepath.Join(home, ".config", "pr-guard", "config.toml")
	tokenFile := filepath.Join(filepath.Dir(config), "token")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	shell := func(script string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-ec", script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return string(out)
	}
	value := func(raw string) (v any) {
		t.Helper()
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("%v: %q", err, raw)
		}
		return v
	}

	var last, github string
	var answers []any
	for _, block := range regexp.MustCompile("(?ms)^```(\\w+)\n(.*?)^```$").FindAllStringSubmatch(string(page), -1) {
		language, text := block[1], block[2]
		switch {
		case language == "json": // The page shows the output of the command before.
			if !reflect.DeepEqual(value(last), value(text)) {
				t.Errorf("the page shows %s, the command printed %s", text, last)
			}
			answers = append(answers, value(last))
		case language == "toml" && strings.HasPrefix(text, "kind ="):
			github = text
		case language == "toml": // The required checks, at the end of the file.
			raw, err := os.ReadFile(config)
			if err == nil {
				err = os.WriteFile(config, append(raw, text...), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := shell(`echo '{"pull_request":7}' | pr-guard read --config "$HOME/.config/pr-guard/config.toml" status`); !strings.Contains(got, `"conclusion":"success"`) {
				t.Errorf("with the required checks of the page, status answered %s", got)
			}
		case language != "sh":
			t.Fatalf("a block that the test does not know: %s", language)
		case text != "go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest\n":
			last = shell(strings.ReplaceAll(text, "https://forge.example", server.URL))
			if strings.Contains(text, "touch ") { // The reader now saves the token.
				if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if len(answers) != 2 {
		t.Fatalf("the page shows %d answers, want those of config check and of one read", len(answers))
	}
	for path, mode := range map[string]os.FileMode{filepath.Dir(config): 0o700, tokenFile: 0o600, config: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Errorf("%s: mode %o, want %o", path, got, mode)
		}
	}

	// The last command printed the entry for the MCP client.
	var client struct {
		Servers map[string]struct {
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(last), &client); err != nil {
		t.Fatalf("%v: %q", err, last)
	}
	entry := client.Servers["pr-guard"]
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(ctx,
		&mcp.CommandTransport{Command: exec.CommandContext(ctx, entry.Command, entry.Args...)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(tool, outcome string, args any) any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != outcome {
			t.Fatalf("%s: got %+v, %v, want %s", tool, res, err, outcome)
		}
		return res.StructuredContent
	}
	read := answers[1].(map[string]any)["data"]
	got, _ := json.Marshal(call("ci_status", "ok", map[string]any{"pull_request": 7}))
	if !reflect.DeepEqual(value(string(got)), read) {
		t.Errorf("MCP gave %s, the command line %v", got, read)
	}
	wait := map[string]any{"pull_request": 7, "after": 0, "timeout_ms": 1}
	call("wait_event", "refused", wait)
	wait["until"] = "settled"
	call("wait_event", "ok", wait)

	// The GitHub lines give a file that passes the check. It contacts no forge.
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), "kind = \"forgejo\"\nurl = \""+server.URL+"\"\n", github, 1)
	other := filepath.Join(home, "github.toml")
	if err := os.WriteFile(other, []byte(changed), 0o600); err != nil || changed == string(raw) {
		t.Fatalf("the two lines of the page do not replace those of the file: %v", err)
	}
	shell("pr-guard config check --config " + other)

	// Read the test that runs below, so that a change to it ends a cached result.
	if _, err := os.ReadFile("../../internal/adapter/conformance_test.go"); err != nil {
		t.Fatal(err)
	}
	// A wrapper makes the built-in backend a program for --backend.
	wrapper := filepath.Join(bin, "built-in")
	script := "#!/bin/sh\nexec '" + program + "' backend --config '" + config + "'\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(ctx, "go", "test", "-count=1", "-v", "-run", "^TestConformance$", "../../internal/adapter",
		"-args", "-backend="+wrapper, "-repository=sample", "-pull-request=7").CombinedOutput()
	if err != nil {
		t.Fatalf("TestConformance: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"lanes": "PASS", "status": "PASS", "publish_requirements": "PASS", "workflow_status": "PASS",
		"ci_status": "PASS", "wait_event": "SKIP", "wait_event_until_settled": "PASS", "unknown_repository": "PASS", "unknown_pull_request": "PASS",
	} {
		if !strings.Contains(string(out), "--- "+want+": TestConformance/"+name+" ") {
			t.Errorf("TestConformance/%s did not %s:\n%s", name, want, out)
		}
	}
}
