//go:build unix

package procgroup

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func isGone(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return true
	}
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if i := bytes.LastIndexByte(raw, ')'); i >= 0 && i+2 < len(raw) && raw[i+2] == 'Z' {
				return true
			}
		}
	}
	return false
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); !isGone(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("process %d still runs", pid)
		}
	}
}

func TestCancelGroupESRCH(t *testing.T) {
	var deadline time.Time
	err := cancelGroup(func(syscall.Signal) error { return syscall.ESRCH }, time.Second, &deadline)
	if !errors.Is(err, os.ErrProcessDone) || !deadline.IsZero() {
		t.Fatalf("ESRCH: err=%v, deadline=%v", err, deadline)
	}

	err = cancelGroup(func(syscall.Signal) error { return nil }, time.Second, &deadline)
	if err != nil || deadline.IsZero() {
		t.Fatalf("nil: err=%v, deadline=%v", err, deadline)
	}

	// After a clean exit finishes, cmd.Cancel sees ESRCH and reports os.ErrProcessDone.
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	stopped, err := Run(cmd, time.Second)
	if stopped || err != nil {
		t.Fatalf("Run: stopped=%t, err=%v", stopped, err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("cmd.Cancel after exit: got %v, want os.ErrProcessDone", err)
	}
}

func TestRunIOWriterLeftoverChild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `(trap '' TERM; exec sleep 60) & echo $! >"$0.new"; mv "$0.new" "$0"; echo ok`, pidFile)
	var out bytes.Buffer
	cmd.Stdout = &out
	const grace = 2 * time.Second
	start := time.Now()
	stopped, err := Run(cmd, grace)
	took := time.Since(start)
	if stopped || err != nil || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("stopped=%t, err=%v, out=%q, took=%v", stopped, err, out.String(), took)
	}
	if took >= grace/2 {
		t.Errorf("Run waited %v (grace=%v) before killing leftover child", took, grace)
	}
	waitGone(t, pidFile)
}

type serialWriter struct {
	busy atomic.Bool
	race atomic.Bool
	buf  bytes.Buffer
}

func (w *serialWriter) Write(p []byte) (int, error) {
	if !w.busy.CompareAndSwap(false, true) {
		w.race.Store(true)
	}
	time.Sleep(2 * time.Millisecond)
	n, err := w.buf.Write(p)
	w.busy.Store(false)
	return n, err
}

func TestRunAliasedStdoutStderr(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `i=0; while [ "$i" -lt 10 ]; do echo "out-$i"; echo "err-$i" >&2; i=$((i+1)); done`)
	var out serialWriter
	cmd.Stdout, cmd.Stderr = &out, &out
	stopped, err := Run(cmd, time.Second)
	if stopped || err != nil || out.race.Load() {
		t.Fatalf("stopped=%t, err=%v, race=%t", stopped, err, out.race.Load())
	}
	text := out.buf.String()
	if !strings.Contains(text, "out-0\n") || !strings.Contains(text, "out-9\n") ||
		!strings.Contains(text, "err-0\n") || !strings.Contains(text, "err-9\n") {
		t.Fatalf("missing output: %q", text)
	}
}

func TestRunIOWriterEscapedChild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs setsid")
	}
	pidFile := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`setsid sh -c 'echo $$ >"$0.new"; mv "$0.new" "$0"; exec sleep 60' "$0" &
		while [ ! -e "$0" ]; do sleep 0.01; done; echo ok`, pidFile)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	var out bytes.Buffer
	cmd.Stdout = &out
	const grace = 200 * time.Millisecond
	start := time.Now()
	stopped, err := Run(cmd, grace)
	took := time.Since(start)
	if stopped || !errors.Is(err, exec.ErrWaitDelay) || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("stopped=%t, err=%v, out=%q, took=%v", stopped, err, out.String(), took)
	}
	if took < grace || took > grace+2*time.Second {
		t.Errorf("Run took %v, expected roughly %v", took, grace)
	}
}
