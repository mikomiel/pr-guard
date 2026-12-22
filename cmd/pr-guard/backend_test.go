package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
)

const emptyLanes = `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":[],"lanes":[]}}`

// script writes a backend program that keeps its process ID in the file "pid".
func script(t *testing.T, body string) (path, pid string) {
	t.Helper()
	dir := t.TempDir()
	path, pid = filepath.Join(dir, "synthetic-marker"), filepath.Join(dir, "pid")
	text := "#!/bin/sh\necho $$ > '" + dir + "/new'; mv '" + dir + "/new' '" + pid + "'\n" + body
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, pid
}

func TestBackendOption(t *testing.T) {
	path, pid := script(t, `case "$(cat)" in *'"operation":"lanes","arguments":{}'*) echo '`+emptyLanes+`';; esac; echo private >&2`)
	t.Chdir(filepath.Dir(path))
	run := func(args ...string) (int, string, string) {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), args, strings.NewReader("{}"), &out, &diag, adapter.Example)
		return code, out.String(), diag.String()
	}
	for _, args := range [][]string{
		{"read", "--backend", "synthetic-marker", "lanes"},
		{"read", "--backend", filepath.Dir(path), "lanes"},
		{"read", "--backend", path + "x", "lanes"},
		{"read", "--backend", path, "--backend", path, "lanes"},
		{"read", "--version", "--backend", path, "lanes"},
		{"read", "--backend"},
		{"mcp", "--backend", "synthetic-marker"},
		{"mcp", "--backend", path, "extra"},
		{"tools", "--backend", path},
		{"--backend", path, "read", "lanes"},
	} {
		if code, out, diag := run(args...); code != 2 || out != "{\"outcome\":\"invalid_request\"}\n" || strings.Contains(diag, "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, diag)
		}
	}
	if _, err := os.Stat(pid); err == nil {
		t.Fatal("a rejected command started the program")
	}
	for _, args := range [][]string{
		{"read", "--backend", path, "lanes"},
		{"read", "--version", "1", "--backend", path, "lanes"},
		{"read", "--backend", path, "--version", "1", "lanes"},
	} {
		if code, out, diag := run(args...); code != 0 || out != emptyLanes+"\n" || diag != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, diag)
		}
	}
	code, out, diag := run("doctor", "--backend", path)
	if code != 0 || !strings.Contains(out, `"backend":"program"`) || strings.Contains(out, "synthetic-marker") ||
		strings.Contains(out, "private") || diag != "private\n" {
		t.Errorf("doctor: exit %d, stdout %q, stderr %q", code, out, diag)
	}
}

// The program is outside the adapter's process group. It must still end when
// the adapter is told to stop or loses its client.
func TestStopWithProgram(t *testing.T) {
	const args = `{"pull_request":1,"after":0,"timeout_ms":60000}`
	for name, tc := range map[string]struct {
		command string
		signal  os.Signal
		code    int
	}{
		"mcp SIGTERM":    {"mcp", syscall.SIGTERM, 0},
		"mcp SIGINT":     {"mcp", syscall.SIGINT, 0},
		"mcp disconnect": {"mcp", nil, 0},
		"read SIGTERM":   {"read", syscall.SIGTERM, 130},
		"read SIGINT":    {"read", syscall.SIGINT, 130},
	} {
		path, pid := script(t, "exec sleep 60")
		cmd := exec.Command(os.Args[0], tc.command, "--backend", path)
		input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait_event","arguments":` + args + "}}\n"
		if tc.command == "read" {
			cmd.Args, input = append(cmd.Args, "wait_event"), args
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		io.WriteString(in, input)
		if tc.command == "read" {
			in.Close()
		}
		var raw []byte
		for end := time.Now().Add(10 * time.Second); len(raw) == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			raw, _ = os.ReadFile(pid)
		}
		program, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			cmd.Process.Kill()
			t.Fatalf("%s: program did not start: %v", name, err)
		}
		if tc.signal == nil {
			in.Close()
		} else if err := cmd.Process.Signal(tc.signal); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			syscall.Kill(-program, syscall.SIGKILL)
			t.Fatalf("%s: adapter still runs", name)
		}
		if code := cmd.ProcessState.ExitCode(); code != tc.code || syscall.Kill(program, 0) != syscall.ESRCH {
			t.Errorf("%s: exit %d, program error %v", name, code, syscall.Kill(program, 0))
		}
	}
}
