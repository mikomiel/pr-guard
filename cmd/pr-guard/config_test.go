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
// secret scan; hold and release_hold are offered only with forge.hold_label.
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
	const github = `version = 1
[forge]
kind = "github"
url = "https://github.com"
token = { file = "/etc/pr-guard/token" }
[[repositories]]
alias = "sample"
repository = "owner/name"
secret_scan = "off"
`
	const gitlab = `version = 1
[forge]
kind = "gitlab"
url = "https://gitlab.example"
token = { file = "/etc/pr-guard/token" }
[[repositories]]
alias = "sample"
repository = "group/subgroup/project"
secret_scan = "off"
`
	for name, tc := range map[string]struct {
		content string
		pushes  int
		holds   int
		reads   bool
	}{
		"no choice":        {head + other, 0, 0, true},
		"off":              {head + "secret_scan = \"off\"\n", 1, 0, true},
		"one of two":       {head + other + "secret_scan = \"off\"\n", 1, 0, true},
		"hold label":       {strings.Replace(head, "[[repositories]]", "hold_label = \"hold\"\n[[repositories]]", 1), 0, 1, true},
		"github":           {github, 1, 0, true},
		"github with hold": {strings.Replace(github, "[[repositories]]", "hold_label = \"hold\"\n[[repositories]]", 1), 1, 1, true},
		"gitlab":           {gitlab, 1, 0, true},
		"gitlab with hold": {strings.Replace(gitlab, "[[repositories]]", "hold_label = \"hold\"\n[[repositories]]", 1), 1, 1, true},
	} {
		path := configFile(t)
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"tools", "--config", path}, nil, &out, &diag, nil)
		ws := 0
		if tc.reads {
			ws = 1
		}
		for tool, count := range map[string]int{"lanes": 1, "status": 1, "publish_requirements": 1,
			"workflow_status": 1, "ci_status": 1, "wait_event": 1,
			"prepare": ws, "claim": ws, "preview": ws, "hold": tc.holds, "release_hold": tc.holds, "retire": ws,
			"publish": tc.pushes, "refresh": tc.pushes, "resolve": tc.pushes} {
			if code != 0 || strings.Count(out.String(), `"name":"`+tool+`"`) != count {
				t.Errorf("%s: exit %d, %s is not listed %d times", name, code, tool, count)
			}
		}
	}
	badPath := configFile(t)
	badContent := strings.Replace(head, `{ file = "/etc/pr-guard/token" }`, "1", 1) + "secret_scan = \"off\"\n"
	if err := os.WriteFile(badPath, []byte(badContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"tools", "--config", badPath}, nil, &out, &diag, nil)
	if code != 3 || out.String() != "{\"outcome\":\"refused\"}\n" || diag.String() != "pr-guard: key forge.token must be a table with file or command\n" {
		t.Errorf("unusable: exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	// mcp --config rejects unusable files with exit 3 and no help hint.
	out.Reset()
	diag.Reset()
	code = runCLI(t.Context(), []string{"mcp", "--config", badPath}, nil, &out, &diag, nil)
	if code != 3 || out.Len() != 0 || !strings.HasPrefix(diag.String(), "pr-guard: ") || strings.Contains(diag.String(), helpHint) {
		t.Errorf("mcp unusable: exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	// mcp --config with github or gitlab (secret_scan = "off", no hold_label) advertises reads plus workspace and push tools.
	for forgeName, content := range map[string]string{"github": github, "gitlab": gitlab} {
		cfgPath := configFile(t)
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp", "--config", cfgPath)
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, err := cs.ListTools(t.Context(), nil)
		cs.Close()
		if err != nil || len(list.Tools) != len(cases)+7 {
			t.Fatalf("%s mcp tools: %+v, %v", forgeName, list, err)
		}
		for _, tool := range list.Tools {
			if !knownRead(contract.Operation(tool.Name)) &&
				!slices.Contains([]string{"prepare", "claim", "preview", "retire", "publish", "refresh", "resolve"}, tool.Name) {
				t.Errorf("unexpected %s tool %s", forgeName, tool.Name)
			}
		}
	}
	// Hold label path/percent checks through config check and doctor.
	for _, label := range []string{"a/../b", "a%2fb"} {
		hp := configFile(t)
		content := strings.Replace(head, "[[repositories]]", "hold_label = "+`"`+label+`"`+"\n[[repositories]]", 1)
		if err := os.WriteFile(hp, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"config", "check", "--config", hp}, {"doctor", "--config", hp}} {
			out.Reset()
			diag.Reset()
			code := runCLI(t.Context(), args, nil, &out, &diag, nil)
			if code != 3 || !strings.Contains(diag.String(), "key forge.hold_label must not contain % or a . or .. part") {
				t.Errorf("%v (%s): exit %d, stdout %q, stderr %q", args, label, code, out.String(), diag.String())
			}
		}
	}
	// --version keeps its argument out of backendOption flag parsing.
	validPath := configFile(t)
	program, _ := script(t, "")
	for _, args := range [][]string{
		{"read", "--version", "--config", validPath, "1", "lanes"},
		{"read", "--version", "--backend", program, "1", "lanes"},
		{"read", "--config", validPath, "--version", "--max-programs", "lanes"},
	} {
		out.Reset()
		diag.Reset()
		if code := runCLI(t.Context(), args, nil, &out, &diag, nil); code != 2 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), diag.String())
		}
	}
	// Unsupported version skips unknown-operation stderr hint.
	out.Reset()
	diag.Reset()
	code = runCLI(t.Context(), []string{"read", "--version", "2", "synthetic-marker"}, nil, &out, &diag, nil)
	if code != 2 || out.String() != `{"version":2,"outcome":"invalid_request","reason":"unsupported_version"}`+"\n" ||
		diag.String() != "pr-guard: invalid_request\n" {
		t.Errorf("unsupported version: exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	// Single-flag limit overrides validate against the config file, not defaults;
	// on unusable configs, single overrides preserve the config refusal (exit 3)
	// while conflicting dual overrides still report exit 2 with helpHint.
	badLabel := "hold_label = \"a/../b\"\n"
	forgeHead := "[forge]\nkind = \"forgejo\"\nurl = \"https://forge.example\"\ntoken = { file = \"/etc/pr-guard/token\" }\n" + badLabel
	for _, tc := range []struct {
		cmd     string
		content string
		args    []string
		code    int
		hint    bool
		want    string
	}{
		{"tools", "version = 1\nmax_programs = 24\nmax_waits = 16\n", []string{"--max-waits", "20"}, 0, false, ""},
		{"tools", "version = 1\nmax_programs = 10\nmax_waits = 4\n", []string{"--max-programs", "6"}, 0, false, ""},
		{"doctor", "version = 1\nmax_programs = 24\nmax_waits = 16\n" + forgeHead, []string{"--max-waits", "20"}, 3, false, "key forge.hold_label must not contain % or a . or .. part"},
		{"doctor", "version = 1\nmax_programs = 10\nmax_waits = 4\n" + forgeHead, []string{"--max-programs", "6"}, 3, false, "key forge.hold_label must not contain % or a . or .. part"},
		{"tools", badContent, []string{"--max-programs", "10", "--max-waits", "12"}, 2, true, ""},
	} {
		lp := configFile(t)
		if err := os.WriteFile(lp, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		diag.Reset()
		args := append([]string{tc.cmd, "--config", lp}, tc.args...)
		if code := runCLI(t.Context(), args, nil, &out, &diag, nil); code != tc.code || tc.hint != strings.HasSuffix(diag.String(), helpHint+"\n") ||
			tc.want != "" && !strings.Contains(diag.String(), tc.want) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), diag.String())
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
	if err != nil || len(list.Tools) != len(cases)+4 { // The reads and the workspace tools offered without secret_scan or hold_label.
		t.Fatalf("tools: %+v, %v", list, err)
	}
	for _, tool := range list.Tools {
		if !knownRead(contract.Operation(tool.Name)) &&
			!slices.Contains([]string{"prepare", "claim", "preview", "retire"}, tool.Name) {
			t.Errorf("unimplemented tool %s", tool.Name)
		}
	}
	// A tool that is not offered is unknown, also with arguments that no contract accepts.
	for _, name := range []string{"resolve", "publish", "refresh", "hold", "release_hold"} { // No repository has a choice to push or a hold_label.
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
