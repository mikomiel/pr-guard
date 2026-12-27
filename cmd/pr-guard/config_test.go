//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func configFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic-marker")
	if err := os.WriteFile(path, []byte("version = 1\n[[repositories]]\nalias = \"sample\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigOption(t *testing.T) {
	path := configFile(t)
	program, _ := script(t, "")
	t.Chdir(filepath.Dir(path))
	for _, args := range [][]string{
		{"read", "--config", "synthetic-marker", "lanes"},
		{"read", "--config", filepath.Dir(path), "lanes"},
		{"read", "--config", path + "x", "lanes"},
		{"read", "--config", path, "--config", path, "lanes"},
		{"read", "--config", path, "--backend", program, "lanes"},
		{"read", "--backend", program, "--config", path, "lanes"},
		{"read", "--config=" + path, "lanes"},
		{"read", "lanes", "--config"},
		{"doctor", "--config", path, "--backend", program},
		{"tools", "--config", "synthetic-marker"},
		{"mcp", "--config", "synthetic-marker"},
		{"mcp", "--config", path, "--config", path},
		{"mcp", "--config", path, "--backend", program},
		{"version", "--config", path},
	} {
		// A nil input fails the test if a command reads it.
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), args, nil, &out, &diag, adapter.Example)
		if code != 2 || !strings.HasSuffix(diag.String(), helpHint+"\n") || strings.Contains(out.String()+diag.String(), "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), diag.String())
		}
	}
}

// --config runs this executable as the backend, one process for each request.
func TestBuiltInCommands(t *testing.T) {
	path := configFile(t)
	for _, tc := range []struct {
		args []string
		in   string
		code int
		out  string
	}{
		{[]string{"read", "--config", path, "lanes"}, `{}`, 0, `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["sample"],"lanes":[]}}`},
		{[]string{"read", "lanes", "--config", path}, `{"repository":"other"}`, 3, `{"version":1,"outcome":"refused","reason":"not_found","field":"repository"}`},
		{[]string{"read", "--config", path, "status"}, `{"pull_request":1}`, 3, `{"version":1,"outcome":"refused","reason":"backend_unavailable"}`},
		{[]string{"doctor", "--config", path}, "", 0, `"backend":"program"`},
	} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), tc.args, strings.NewReader(tc.in), &out, &diag, adapter.Example)
		if code != tc.code || !strings.Contains(out.String(), tc.out) || strings.Contains(out.String()+diag.String(), "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", tc.args, code, out.String(), diag.String())
		}
	}
}

// publish, refresh and resolve are offered only if a repository has a choice about the
// secret scan.
func TestBuiltInTools(t *testing.T) {
	const head = `version = 1
[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "/etc/pr-guard/token" }
[[repositories]]
alias = "sample"
repository = "owner/name"
`
	const other = `[[repositories]]
alias = "other"
repository = "owner/other"
`
	for name, tc := range map[string]struct {
		content string
		pushes  int
	}{
		"no choice":         {head + other, 0},
		"off":               {head + "secret_scan = \"off\"\n", 1},
		"one of two":        {head + other + "secret_scan = \"off\"\n", 1},
		"a file not usable": {head + "secret_scan = \"off\"\ntoken = 1\n", 0},
	} {
		path := configFile(t)
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"tools", "--config", path}, nil, &out, &diag, nil)
		for tool, count := range map[string]int{"lanes": 1, "prepare": 1, "claim": 1, "preview": 1, "hold": 1,
			"release_hold": 1, "retire": 1, "publish": tc.pushes, "refresh": tc.pushes,
			"resolve": tc.pushes} {
			if code != 0 || strings.Count(out.String(), `"name":"`+tool+`"`) != count {
				t.Errorf("%s: exit %d, %s is not listed %d times", name, code, tool, count)
			}
		}
	}
}

func TestBuiltInMCP(t *testing.T) {
	ctx := context.Background()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp", "--config", configFile(t))
	var diag bytes.Buffer
	cmd.Stderr = &diag
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != len(cases)+6 { // The reads and the workspace tools of the backend.
		t.Fatalf("tools: %+v, %v", list, err)
	}
	for _, tool := range list.Tools {
		if !knownRead(contract.Operation(tool.Name)) &&
			!slices.Contains([]string{"prepare", "claim", "preview", "hold", "release_hold", "retire"}, tool.Name) {
			t.Errorf("unimplemented tool %s", tool.Name)
		}
	}
	// A tool that is not offered is unknown, also with arguments that no contract accepts.
	for _, name := range []string{"resolve", "publish", "refresh"} { // No repository has a choice to push.
		for _, args := range []map[string]any{{"repository": "sample"}, {"credentials": "synthetic-marker"}} {
			if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args}); err == nil {
				t.Errorf("%s %v: %+v", name, args, res)
			}
		}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "lanes", Arguments: map[string]any{}})
	if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != "ok" {
		t.Errorf("lanes: %+v, %v", res, err)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: map[string]any{"pull_request": 1}})
	if err != nil || res.Meta["io.github.mikomiel/pr-guard-reason"] != "backend_unavailable" {
		t.Errorf("status: %+v, %v", res, err)
	}
	if err := cs.Close(); err != nil || diag.Len() != 0 {
		t.Errorf("close: %v, stderr %q", err, diag.String())
	}
}

// A file that cannot be used refuses every read, and only "config check" and
// "doctor" say why.
func TestUnusableConfig(t *testing.T) {
	path := configFile(t)
	const content = "version = 1\ntoken = \"synthetic-marker\"\n[[repositories]]\nalias = \"sample\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	const refused = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}` + "\n"
	const problem = "pr-guard: unknown key token\n"
	for _, tc := range []struct {
		args      []string
		code      int
		out, diag string
		in        string
	}{
		{[]string{"read", "--config", path, "lanes"}, 3, refused, "pr-guard: refused\n", `{}`},
		{[]string{"read", "--config", path, "publish_requirements"}, 3, refused, "pr-guard: refused\n", `{"pull_request":1}`},
		{[]string{"doctor", "--config", path}, 3, `"reason":"backend_unavailable"`, problem, `{}`},
		{[]string{"config", "check", "--config", path}, 3, `{"outcome":"refused"}`, problem, `{}`},
		{[]string{"config", "check", "--config", path + "x"}, 3, `{"outcome":"refused"}`, "pr-guard: the configuration file does not exist\n", `{}`},
		{[]string{"config", "check", "--config", configFile(t)}, 0, `{"outcome":"ok"}`, "", `{}`},
		{[]string{"config", "check", "--config", "synthetic-marker"}, 2, `{"outcome":"invalid_request"}`, helpHint, `{}`},
		{[]string{"config", "check", path}, 2, `{"outcome":"invalid_request"}`, helpHint, `{}`},
		{[]string{"config"}, 2, `{"outcome":"invalid_request"}`, helpHint, `{}`},
		{[]string{"config", "--help"}, 0, "config check --config FILE", "", `{}`},
	} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), tc.args, strings.NewReader(tc.in), &out, &diag, nil)
		if code != tc.code || !strings.Contains(out.String(), tc.out) || !strings.Contains(diag.String(), tc.diag) ||
			strings.Contains(out.String()+diag.String(), "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", tc.args, code, out.String(), diag.String())
		}
	}
}

// The subcommand keeps stdout for the reply and reads nothing without a file.
func TestBackendSubcommand(t *testing.T) {
	path := configFile(t)
	for _, args := range [][]string{
		nil,
		{"--config"},
		{"--config", "synthetic-marker"},
		{"--config", path, "synthetic-marker"},
		{"--backend", path},
	} {
		var out, diag bytes.Buffer
		if code := runBackend(args, nil, &out, &diag); code != 2 || out.Len() != 0 || strings.Contains(diag.String(), "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), diag.String())
		}
	}
	var diag bytes.Buffer
	code := runBackend([]string{"--config", path}, strings.NewReader("synthetic-marker"), io.Discard, &diag)
	if code != 4 || diag.String() != "pr-guard: cannot read the request\n" {
		t.Errorf("exit %d, stderr %q", code, diag.String())
	}
}

// The adapter stops a program with one SIGTERM, so it must end the backend at once.
func TestBackendSIGTERM(t *testing.T) {
	cmd := exec.Command(os.Args[0], "backend", "--config", configFile(t))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	// More than a pipe holds, so the backend reads its request when this returns.
	if _, err := in.Write(bytes.Repeat([]byte(" "), 512<<10)); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitAdapter(t, cmd, func() {})
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGTERM {
		t.Errorf("backend: %v", cmd.ProcessState)
	}
}
