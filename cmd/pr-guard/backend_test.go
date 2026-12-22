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

// startAdapter runs one wait_event and returns when its program runs. The
// program is outside the adapter's process group.
func startAdapter(t *testing.T, command, body string) (cmd *exec.Cmd, in io.WriteCloser, out io.Closer, program int) {
	t.Helper()
	const args = `{"pull_request":1,"after":0,"timeout_ms":60000}`
	path, pid := script(t, body)
	cmd = exec.Command(os.Args[0], command, "--backend", path)
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait_event","arguments":` + args + "}}\n"
	if command == "read" {
		cmd.Args, input = append(cmd.Args, "wait_event"), args
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if out, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	io.WriteString(in, input)
	if command == "read" {
		in.Close()
	}
	var raw []byte
	for end := time.Now().Add(10 * time.Second); len(raw) == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		raw, _ = os.ReadFile(pid)
	}
	if program, err = strconv.Atoi(strings.TrimSpace(string(raw))); err != nil {
		t.Fatalf("%s: program did not start: %v", command, err)
	}
	t.Cleanup(func() { syscall.Kill(-program, syscall.SIGKILL) })
	return cmd, in, out, program
}

// waitAdapter calls again until the adapter has ended.
func waitAdapter(t *testing.T, cmd *exec.Cmd, again func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	for end := time.After(10 * time.Second); ; {
		select {
		case <-done:
			return
		case <-end:
			t.Fatalf("%v: adapter still runs", cmd.Args[1:])
		case <-time.After(20 * time.Millisecond):
			again()
		}
	}
}

func TestStopWithProgram(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		signal  os.Signal
		code    int
	}{
		"mcp SIGTERM":       {"mcp", syscall.SIGTERM, 0},
		"mcp SIGINT":        {"mcp", syscall.SIGINT, 0},
		"mcp SIGHUP":        {"mcp", syscall.SIGHUP, 0},
		"mcp disconnect":    {"mcp", nil, 0},
		"mcp closed stdout": {"mcp", syscall.SIGPIPE, 1},
		"read SIGTERM":      {"read", syscall.SIGTERM, 130},
		"read SIGINT":       {"read", syscall.SIGINT, 130},
		"read SIGHUP":       {"read", syscall.SIGHUP, 130},
	} {
		cmd, in, out, program := startAdapter(t, tc.command, "exec sleep 60")
		switch tc.signal {
		case nil:
			in.Close()
		case syscall.SIGPIPE: // The adapter causes it with its next answer.
			out.Close()
			io.WriteString(in, `{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n")
		default:
			if err := cmd.Process.Signal(tc.signal); err != nil {
				t.Fatal(err)
			}
		}
		waitAdapter(t, cmd, func() {})
		if err := syscall.Kill(program, 0); cmd.ProcessState.ExitCode() != tc.code || err != syscall.ESRCH {
			t.Errorf("%s: %v, program: %v", name, cmd.ProcessState, err)
		}
	}
}

// The first signal waits for a program that ignores it. The second does not.
func TestSecondSignal(t *testing.T) {
	for _, command := range []string{"mcp", "read"} {
		cmd, _, _, program := startAdapter(t, command, "trap '' TERM; while :; do sleep 0.05; done")
		start := time.Now()
		waitAdapter(t, cmd, func() { cmd.Process.Signal(syscall.SIGTERM) })
		status := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if took := time.Since(start); status.Signal() != syscall.SIGTERM || took > 1500*time.Millisecond || syscall.Kill(program, 0) != nil {
			t.Errorf("%s: %v after %v, program: %v", command, cmd.ProcessState, took, syscall.Kill(program, 0))
		}
	}
}
