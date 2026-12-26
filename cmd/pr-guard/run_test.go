//go:build linux || darwin

package main

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type runFixture struct {
	t                                  *testing.T
	root, config, handle, dir, records string
}

func newRunFixture(t *testing.T) *runFixture {
	t.Helper()
	root, path, _, _ := workspaceConfig(t)
	f := &runFixture{t: t, root: root, config: path}
	reply := f.request(`"session":"agent","operation":"prepare","arguments":{"repository":"sample"}`)
	_, rest, _ := strings.Cut(reply, `"handle":"`)
	f.handle, _, _ = strings.Cut(rest, `"`)
	f.dir = filepath.Join(root, "work", f.handle)
	f.records = filepath.Join(root, "state", "workspaces", f.handle+".json")
	if _, err := os.Stat(f.records); err != nil {
		t.Fatal(reply, err)
	}
	return f
}

// request sends one request to the built-in backend, as a connection would.
func (f *runFixture) request(fields string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), os.Args[0], "backend", "--config", f.config)
	cmd.Stdin = strings.NewReader(`{"version":1,` + fields + `}`)
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return string(out)
}

func (f *runFixture) claim() string {
	f.t.Helper()
	return f.request(`"session":"other","operation":"claim","arguments":{"handle":"` + f.handle + `"}`)
}

func (f *runFixture) command(args ...string) *exec.Cmd {
	return exec.CommandContext(f.t.Context(), os.Args[0], append([]string{"run", "--config", f.config}, args...)...)
}

// start starts cmd, which leads to "run" with a shell script, and returns the
// words of the first line of the script, the write end of its stdin and the rest
// of its stdout.
func start(t *testing.T, cmd *exec.Cmd) ([]string, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	// Pipes of the test: Wait then does not close them.
	stdin, in, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stdin.Close()
	stdout.Close()
	t.Cleanup(func() { in.Close(); out.Close() })
	out.SetReadDeadline(time.Now().Add(time.Minute))
	reader := bufio.NewReader(out)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(line), in, reader
}

// The program leaves a child that reads stdin until the test closes it.
const withChild = `exec 4<&0; cat <&4 >/dev/null & echo ready $PPID $$; wait`

func TestRun(t *testing.T) {
	f := newRunFixture(t)
	before, err := os.ReadFile(f.records)
	if err != nil {
		t.Fatal(err)
	}

	cmd := f.command(f.handle, "/bin/sh", "-c", `pwd -P; printf '%s|' "$@"; exit 7`, "sh", "a b", "$HOME", "--help")
	out, err := cmd.Output()
	dir, _ := filepath.EvalSymlinks(f.dir)
	if cmd.ProcessState.ExitCode() != 7 || string(out) != dir+"\na b|$HOME|--help|" {
		t.Errorf("run: %v, %q", err, out)
	}
	cmd = f.command(f.handle, "/bin/sh", "-c", `kill -KILL $$`)
	if cmd.Run(); cmd.ProcessState.ExitCode() != 128+int(syscall.SIGKILL) {
		t.Error("killed program:", cmd.ProcessState)
	}

	marker := filepath.Join(f.root, "ran")
	refused := func(code int, want string, args ...string) {
		t.Helper()
		cmd := f.command(args...)
		var diag strings.Builder
		cmd.Stderr = &diag
		out, _ := cmd.Output()
		_, err := os.Stat(marker)
		if cmd.ProcessState.ExitCode() != code || !strings.Contains(diag.String(), want) || len(out) != 0 || err == nil {
			t.Errorf("%v: %v, %q, %q, started %v", args, cmd.ProcessState, out, diag.String(), err == nil)
		}
	}
	touch := []string{"/bin/sh", "-c", `: >"$0"`, marker}
	refused(3, "no workspace has this handle", append([]string{"work-unknown"}, touch...)...)
	if _, err := os.Stat(filepath.Join(f.root, "state", "workspaces", "work-unknown.lock")); err == nil {
		t.Error("a lock file for an unknown handle")
	}
	refused(2, "absolute", f.handle, "sh", "-c", ":")
	refused(2, "absolute", f.handle)
	refused(3, "cannot start the program", f.handle, filepath.Join(f.root, "missing"))

	running := f.command(f.handle, "/bin/sh", "-c", withChild)
	_, in, _ := start(t, running)
	refused(3, "busy", append([]string{f.handle}, touch...)...)
	in.Close()
	if err := running.Wait(); err != nil {
		t.Error(err)
	}

	after, err := os.ReadFile(f.records)
	if err != nil || string(after) != string(before) {
		t.Errorf("record changed: %s, %v", after, err)
	}

	raw, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	lost := strings.Replace(string(raw), "principal = \"agent\"\n", "", 1)
	if err := os.WriteFile(f.config, []byte(lost), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(3, "run needs the keys", append([]string{f.handle}, touch...)...)
	if err := os.WriteFile(f.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(f.dir, f.dir+".moved"); err != nil {
		t.Fatal(err)
	}
	refused(3, "no complete directory", append([]string{f.handle}, touch...)...)
}

// The lock stays while any process that kept the file of the lock still runs.
func TestRunKeepsLockAfterKills(t *testing.T) {
	f := newRunFixture(t)
	// The lease of the connection that prepared the workspace has ended.
	raw, err := os.ReadFile(f.records)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(raw), `"lease_end":"`)
	_, tail, _ := strings.Cut(rest, `"`)
	if err := os.WriteFile(f.records, []byte(head+`"lease_end":"2000-01-01T00:00:00Z"`+tail), 0o600); err != nil {
		t.Fatal(err)
	}

	parent := exec.CommandContext(t.Context(), "/bin/sh", "-c", `"$@"; true`, "parent",
		os.Args[0], "run", "--config", f.config, f.handle, "/bin/sh", "-c", withChild)
	words, in, out := start(t, parent)
	busy := func(when string) {
		t.Helper()
		if reply := f.claim(); !strings.Contains(reply, `"reason":"busy"`) {
			t.Errorf("claim %s: %s", when, reply)
		}
	}
	kill := func(word string) {
		t.Helper()
		pid, err := strconv.Atoi(word)
		if err != nil || pid < 2 {
			t.Fatal(words)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	busy("while the program runs")
	parent.Process.Kill()
	parent.Wait()
	busy("after the parent")
	kill(words[1]) // "run"
	busy("after the command")
	kill(words[2]) // The program.
	busy("after the program")
	in.Close()
	if _, err := io.ReadAll(out); err != nil { // Ends with the child.
		t.Fatal(err)
	}
	if reply := f.claim(); !strings.Contains(reply, `"outcome":"ok"`) {
		t.Error("claim after the child:", reply)
	}
}

// A program that closes the file of the lock stays protected while "run" lives.
func TestRunKeepsLockForProgram(t *testing.T) {
	f := newRunFixture(t)
	cmd := f.command(f.handle, "/bin/sh", "-c", `exec 3>&-; echo ready; read line`)
	_, in, _ := start(t, cmd)
	if reply := f.claim(); !strings.Contains(reply, `"reason":"busy"`) {
		t.Error("claim:", reply)
	}
	in.Close()
	cmd.Wait()
}

func TestRunSignals(t *testing.T) {
	f := newRunFixture(t)
	stops := []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if signal.Ignored(syscall.SIGHUP) { // Under nohup, "run" does not pass it on.
		stops = stops[:1]
	}
	for _, stop := range stops {
		cmd := f.command(f.handle, "/bin/sh", "-c", `trap 'exit 6' INT QUIT; trap 'exit 5' TERM HUP; `+withChild)
		_, in, _ := start(t, cmd)
		// Ends the program if no signal does.
		timer := time.AfterFunc(20*time.Second, func() { in.Close() })
		defer timer.Stop()
		// Ctrl+C and Ctrl+\ must not end "run", and it does not pass them on.
		cmd.Process.Signal(syscall.SIGINT)
		cmd.Process.Signal(syscall.SIGQUIT)
		time.Sleep(100 * time.Millisecond)
		cmd.Process.Signal(stop)
		cmd.Wait()
		if cmd.ProcessState.ExitCode() != 5 {
			t.Errorf("%v: %v", stop, cmd.ProcessState)
		}
		in.Close()
	}
}

// A shell starts a background job with SIGINT ignored, and nohup ignores SIGHUP.
// The program keeps both, as without "run".
func TestRunKeepsIgnoredSignals(t *testing.T) {
	f := newRunFixture(t)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `trap '' INT HUP; exec "$@"`, "parent",
		os.Args[0], "run", "--config", f.config, f.handle, "/bin/sh", "-c", `kill -INT $$; kill -HUP $$; echo survived`)
	if out, err := cmd.Output(); string(out) != "survived\n" {
		t.Errorf("%v, %q", err, out)
	}
}
