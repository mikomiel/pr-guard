//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	var out, diag bytes.Buffer
	if code := runCLI(t.Context(), []string{"tools", "--config", path}, nil, &out, &diag, nil); code != 0 ||
		strings.Count(out.String(), `"name":"lanes"`) != 1 || strings.Count(out.String(), `"name":"prepare"`) != 1 ||
		strings.Count(out.String(), `"name":"claim"`) != 1 || strings.Count(out.String(), `"name":"preview"`) != 1 ||
		strings.Count(out.String(), `"name":"publish"`) != 1 || strings.Count(out.String(), `"name":"hold"`) != 1 ||
		strings.Count(out.String(), `"name":"release_hold"`) != 1 || strings.Count(out.String(), `"name":"retire"`) != 1 {
		t.Errorf("tools: exit %d, stdout %q", code, out.String())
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
	if err != nil || len(list.Tools) != len(cases)+7 { // The reads and the workspace tools of the backend.
		t.Fatalf("tools: %+v, %v", list, err)
	}
	for _, tool := range list.Tools {
		if !knownRead(contract.Operation(tool.Name)) && tool.Name != "prepare" && tool.Name != "claim" && tool.Name != "preview" && tool.Name != "publish" &&
			tool.Name != "hold" && tool.Name != "release_hold" && tool.Name != "retire" {
			t.Errorf("unimplemented tool %s", tool.Name)
		}
	}
	// A tool that is not offered is unknown, also with arguments that no contract accepts.
	for _, args := range []map[string]any{{"repository": "sample"}, {"credentials": "synthetic-marker"}} {
		if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "refresh", Arguments: args}); err == nil {
			t.Errorf("refresh %v: %+v", args, res)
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
