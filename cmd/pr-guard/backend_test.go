//go:build unix

package main

import (
	"bytes"
	"context"
	"fmt"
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

// Two visible repositories: a read of one pull request would have to name one.
const emptyLanes = `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["alpha","beta"],"lanes":[]}}`

// ignoreTERM in a body of script also runs before the pid file is written.
const ignoreTERM = "trap '' TERM; "

// script writes a backend program that keeps its process ID in the file "pid".
func script(t *testing.T, body string) (path, pid string) {
	t.Helper()
	dir := t.TempDir()
	path, pid = filepath.Join(dir, "synthetic-marker"), filepath.Join(dir, "pid")
	text := "#!/bin/sh\n"
	// The pid file says that the program is ready for a signal.
	if strings.Contains(body, ignoreTERM) {
		text += ignoreTERM + "\n"
	}
	text += "echo $$ > '" + dir + "/new'; mv '" + dir + "/new' '" + pid + "'\n" + body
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
	for _, tc := range []struct {
		args     []string
		wantDiag string
	}{
		{[]string{"read", "--backend", "synthetic-marker", "lanes"}, "a backend program path must be absolute"},
		{[]string{"read", "--backend", filepath.Dir(path), "lanes"}, "the backend program path must be a regular file"},
		{[]string{"read", "--backend", path + "x", "lanes"}, "the backend program file cannot be found or read"},
		{[]string{"read", "--backend", path, "--backend", path, "lanes"}, "use only one --backend or --config"},
		{[]string{"read", "--version", "--backend", path, "lanes"}, "unexpected argument"},
		{[]string{"read", "--backend"}, "--backend needs a path"},
		{[]string{"read", "--config"}, "--config needs a path"},
		{[]string{"doctor", "--backend"}, "--backend needs a path"},
		{[]string{"mcp", "--config"}, "--config needs a path"},
		{[]string{"read", "--backend=" + path, "lanes"}, "write --backend and the path as two arguments"},
		{[]string{"read", "--config=" + path, "lanes"}, "write --config and the path as two arguments"},
		{[]string{"mcp", "--backend=" + path}, "write --backend and the path as two arguments"},
		{[]string{"mcp", "--backend", "synthetic-marker"}, "a backend program path must be absolute"},
		{[]string{"mcp", "--backend", path, "extra"}, "unexpected argument"},
		{[]string{"version", "--backend", path}, "unexpected argument"},
		{[]string{"--backend", path, "read", "lanes"}, "unknown command"},
		{[]string{"read", "--backend", path, "--max-programs", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-waits", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-programs"}, "--max-programs needs a number"},
		{[]string{"read", "--backend", path, "--max-waits"}, "--max-waits needs a number"},
		{[]string{"read", "--backend", path, "--max-programs", "20", "--max-programs", "24", "lanes"}, "use --max-programs only once"},
		{[]string{"read", "--backend", path, "--max-waits", "4", "--max-waits", "6", "lanes"}, "use --max-waits only once"},
		{[]string{"read", "--backend", path, "--max-programs=20", "lanes"}, "write --max-programs and the number as two arguments"},
		{[]string{"read", "--backend", path, "--max-waits=4", "lanes"}, "write --max-waits and the number as two arguments"},
		{[]string{"read", "--backend", path, "--max-programs", "synthetic-marker", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-waits", "synthetic-marker", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-programs", "01", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-programs", "+2", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-waits", "01", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-waits", "+2", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-programs", "1", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-programs", "129", "lanes"}, "--max-programs must be a number from 2 to 128"},
		{[]string{"read", "--backend", path, "--max-waits", "0", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-waits", "128", "lanes"}, "--max-waits must be a number from 1 to 127"},
		{[]string{"read", "--backend", path, "--max-programs", "8", "lanes"}, "max_waits must be less than max_programs"},
		{[]string{"read", "--backend", path, "--max-waits", "16", "lanes"}, "max_waits must be less than max_programs"},
		{[]string{"read", "--backend", path, "--max-programs", "10", "--max-waits", "10", "lanes"}, "max_waits must be less than max_programs"},
		{[]string{"read", "--backend", path, "--max-programs", "10", "--max-waits", "12", "lanes"}, "max_waits must be less than max_programs"},
		{[]string{"read", "--max-programs", "20", "lanes"}, "--max-programs and --max-waits need --backend or --config"},
		{[]string{"read", "--max-waits", "4", "lanes"}, "--max-programs and --max-waits need --backend or --config"},
		{[]string{"mcp", "--max-programs", "20"}, "--max-programs and --max-waits need --backend or --config"},
		{[]string{"mcp", "--max-waits", "4"}, "--max-programs and --max-waits need --backend or --config"},
	} {
		want := "{\"outcome\":\"invalid_request\"}\n"
		if tc.args[0] == "mcp" { // Its stdout is only for the protocol.
			want = ""
		}
		wantDiag := "pr-guard: " + tc.wantDiag + helpHint + "\n"
		if tc.wantDiag == "--version must be an integer" {
			want = "{\"outcome\":\"invalid_request\",\"reason\":\"unsupported_version\"}\n"
			wantDiag = "pr-guard: " + tc.wantDiag + "\n"
		}
		if code, out, diag := run(tc.args...); code != 2 || out != want || diag != wantDiag || strings.Contains(diag, "synthetic-marker") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q (want %q)", tc.args, code, out, diag, wantDiag)
		}
	}
	for _, tc := range []struct {
		args     []string
		wantDiag string
	}{
		{[]string{"--config"}, "--config needs a path"},
		{[]string{"--config=synthetic-marker"}, "write --config and the path as two arguments"},
		{[]string{"--config", path, "extra"}, "unexpected argument"},
	} {
		var diag bytes.Buffer
		wantDiag := "pr-guard: " + tc.wantDiag + helpHint + "\n"
		if code := runBackend(tc.args, strings.NewReader("{}"), io.Discard, &diag); code != 2 || diag.String() != wantDiag || strings.Contains(diag.String(), "synthetic-marker") {
			t.Errorf("backend %v: exit %d, stderr %q (want %q)", tc.args, code, diag.String(), wantDiag)
		}
	}
	if _, err := os.Stat(pid); err == nil {
		t.Fatal("a rejected command started the program")
	}
	for _, args := range [][]string{
		{"read", "--backend", path, "lanes"},
		{"read", "--backend", path, "--max-programs", "20", "--max-waits", "10", "lanes"},
		{"read", "--max-programs", "24", "--backend", path, "--max-waits", "12", "lanes"},
		{"read", "--version", "1", "--backend", path, "lanes"},
		{"read", "--backend", path, "--version", "1", "lanes"},
	} {
		if code, out, diag := run(args...); code != 0 || out != emptyLanes+"\n" || diag != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, diag)
		}
	}
	cfgPath := filepath.Join(filepath.Dir(path), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("version = 1\nmax_programs = 24\nmax_waits = 16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"tools", "--config", cfgPath},
		{"tools", "--config", cfgPath, "--max-waits", "12"},
		{"tools", "--config", cfgPath, "--max-programs", "32", "--max-waits", "20"},
	} {
		if code, _, diag := run(args...); code != 0 || diag != "" {
			t.Errorf("%v: exit %d, stderr %q", args, code, diag)
		}
	}
	if code, out, diag := run("tools", "--config", cfgPath, "--max-programs", "10"); code != 2 || out != "{\"outcome\":\"invalid_request\"}\n" || !strings.HasSuffix(diag, helpHint+"\n") {
		t.Errorf("conflicting config and flag: exit %d, stdout %q, stderr %q", code, out, diag)
	}
	code, out, diag := run("doctor", "--backend", path)
	if code != 0 || !strings.Contains(out, `"backend":"program"`) || strings.Contains(out, "synthetic-marker") ||
		strings.Contains(out, "private") || diag != "private\n" {
		t.Errorf("doctor: exit %d, stdout %q, stderr %q", code, out, diag)
	}
	if code, out, _ := run("tools", "--backend", path); code != 0 || strings.Count(out, `"name":"prepare"`) != 1 {
		t.Errorf("tools: exit %d, stdout %q", code, out)
	}
	if _, out, _ := run("tools"); strings.Contains(out, `"name":"prepare"`) {
		t.Error("the example has a workspace tool")
	}
}

// The executable starts a server only for a complete mcp command.
func TestBackendCommand(t *testing.T) {
	path, _ := script(t, `echo '`+emptyLanes+`'`)
	for _, tc := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"doctor", "--backend", path}, 0, `"backend":"program"`},
		{[]string{"mcp", "--backend", path, "extra"}, 2, ""},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], tc.args...)
		if _, err := cmd.StdinPipe(); err != nil { // Stays open.
			t.Fatal(err)
		}
		out, err := cmd.Output()
		if cmd.ProcessState.ExitCode() != tc.code || !strings.Contains(string(out), tc.out) || (tc.out == "" && len(out) > 0) {
			t.Errorf("%v: %v, stdout %q", tc.args, err, out)
		}
	}
}

// startAdapter runs one wait_event, or prepare if that is the command, and
// returns when its program runs. The program is outside the adapter's process
// group. The shell runs setup first. For each release the
// program appends a list of its files to "released".
func startAdapter(t *testing.T, setup, command, body string) (cmd *exec.Cmd, in io.WriteCloser, out io.ReadCloser, program int) {
	t.Helper()
	const args = `{"pull_request":1,"after":0,"timeout_ms":60000}`
	call := `"wait_event","arguments":` + args
	if command == "prepare" {
		command, call = "mcp", `"prepare","arguments":{"repository":"sample","base":"`+head+`"}`
	}
	path, pid := script(t, `case "$(cat)" in *'"operation":"release","arguments":{}'*)
		ls "${0%/*}" >> "${0%/*}/released"; echo '{"version":1,"outcome":"ok"}'; exit;; esac
`+body)
	cmd = exec.Command("/bin/sh", "-c", setup+`exec "$0" "$@"`, os.Args[0], command, "--backend", path)
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":` + call + "}}\n"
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
		cmd, in, out, program := startAdapter(t, "", tc.command, "exec sleep 60")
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
		cmd, _, _, program := startAdapter(t, "", command, ignoreTERM+"while :; do sleep 0.05; done")
		start := time.Now()
		waitAdapter(t, cmd, func() { cmd.Process.Signal(syscall.SIGTERM) })
		status := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if took := time.Since(start); status.Signal() != syscall.SIGTERM || took > 1500*time.Millisecond || syscall.Kill(program, 0) != nil {
			t.Errorf("%s: %v after %v, program: %v", command, cmd.ProcessState, took, syscall.Kill(program, 0))
		}
	}
}

// The adapter waits for a program that ignores the signal, but not for a client
// that reads nothing.
func TestStopWithoutReader(t *testing.T) {
	cmd, in, _, program := startAdapter(t, "", "mcp", ignoreTERM+"while :; do sleep 0.05; done")
	for id := range 100 { // Their replies fill the pipe.
		fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%d,"method":"tools/list"}`+"\n", id+10)
	}
	cmd.Process.Signal(syscall.SIGTERM)
	waitAdapter(t, cmd, func() {})
	if err := syscall.Kill(program, 0); cmd.ProcessState.ExitCode() != 0 || err != syscall.ESRCH {
		t.Errorf("%v, program: %v", cmd.ProcessState, err)
	}
}

func TestIgnoredHangup(t *testing.T) {
	cmd, in, _, program := startAdapter(t, "trap '' HUP; ", "mcp", "exec sleep 60")
	cmd.Process.Signal(syscall.SIGHUP)
	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(program, 0); err != nil {
		t.Errorf("SIGHUP stopped the program: %v", err)
	}
	in.Close()
	waitAdapter(t, cmd, func() {})
}

// slowPrepare records its result, then replies.
const slowPrepare = `sleep 0.4; touch "$(dirname "$0")/record"
echo '{"version":1,"outcome":"ok","data":{"repository":"sample","base":"` + head + `","handle":"work-1"}}'`

// A write ends normally after a signal or a disconnect. Its reply still reaches
// a client that is connected.
func TestStopDuringWrite(t *testing.T) {
	for _, name := range []string{"signal", "disconnect", "two signals"} {
		cmd, in, out, program := startAdapter(t, "", "prepare", slowPrepare)
		record := filepath.Join(filepath.Dir(cmd.Args[len(cmd.Args)-1]), "record")
		if name == "disconnect" {
			in.Close()
		} else {
			cmd.Process.Signal(syscall.SIGTERM)
		}
		replies := make(chan string, 1)
		go func() {
			raw, _ := io.ReadAll(out)
			replies <- string(raw)
		}()
		reply := ""
		if name == "two signals" {
			waitAdapter(t, cmd, func() { cmd.Process.Signal(syscall.SIGTERM) })
			if _, err := os.Stat(record); err == nil || syscall.Kill(program, 0) != nil {
				t.Errorf("%s: the adapter waited for the write", name)
			}
			for end := time.Now().Add(5 * time.Second); syscall.Kill(program, 0) == nil && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
		} else {
			reply = <-replies // Read everything before Wait closes the pipe.
			waitAdapter(t, cmd, func() {})
			if code := cmd.ProcessState.ExitCode(); code != 0 {
				t.Errorf("%s: %v", name, cmd.ProcessState)
			}
		}
		if _, err := os.Stat(record); err != nil {
			t.Errorf("%s: the write did not end: %v", name, err)
		}
		releases := 1 // It comes after the write, so its list has the record.
		if name == "two signals" {
			releases = 0
		}
		released, _ := os.ReadFile(filepath.Join(filepath.Dir(record), "released"))
		if strings.Count(string(released), "record\n") != releases || strings.Count(string(released), "pid\n") != releases {
			t.Errorf("%s: released: %q", name, released)
		}
		if name == "signal" && !strings.Contains(reply, `"handle":"work-1"`) {
			t.Errorf("no reply in %q", reply)
		}
	}
}

// A program that hangs in the release delays the exit only for a limited time.
func TestHangingRelease(t *testing.T) {
	path, pid := script(t, ignoreTERM+`cat > "${0%/*}/request"; while :; do sleep 0.05; done`)
	cmd := exec.Command(os.Args[0], "mcp", "--backend", path) // Its stdin is empty.
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	program := 0
	t.Cleanup(func() {
		cmd.Process.Kill()
		if program > 0 {
			syscall.Kill(-program, syscall.SIGKILL)
		}
	})
	for end := time.Now().Add(5 * time.Second); program == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		raw, _ := os.ReadFile(pid)
		program, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	if program == 0 {
		t.Fatal("no release")
	}
	waitAdapter(t, cmd, func() {})
	request, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "request"))
	if err := syscall.Kill(program, 0); cmd.ProcessState.ExitCode() != 0 || err != syscall.ESRCH || !strings.Contains(string(request), `"operation":"release"`) {
		t.Errorf("%v, program: %v, request: %s", cmd.ProcessState, err, request)
	}
}
