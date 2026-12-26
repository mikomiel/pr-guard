//go:build unix

package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// slow takes longer for its first write than a stopped command gets. It does
// not embed the buffer, whose ReadFrom would go past Write.
type slow struct {
	buf    bytes.Buffer
	waited bool
}

func (w *slow) Write(b []byte) (int, error) {
	if !w.waited {
		w.waited = true
		time.Sleep(stopGrace * 3 / 2)
	}
	return w.buf.Write(b)
}

// The rest of the output fits in the pipe, so the command ends during the wait.
func TestSlowReaderOfAFinishedCommand(t *testing.T) {
	const size = 40_000
	out := &slow{}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "head -c "+strconv.Itoa(size)+" /dev/zero")
	if err := run(t.Context(), cmd, nil, out); err != nil || out.buf.Len() != size {
		t.Errorf("%d bytes, %v", out.buf.Len(), err)
	}
}

// A child in the group is killed when the command ends, so it cannot hold the
// output open.
func TestChildKeepsTheOutput(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 60 & echo $!")
	start := time.Now()
	if err := run(t.Context(), cmd, nil, &out); err != nil || time.Since(start) > 30*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the child stayed", func() bool { return syscall.Kill(pid, 0) != nil })
}

// flooded keeps the first output and is slow, so the pipe stays full.
type flooded struct{ bytes.Buffer }

func (w *flooded) Write(b []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	if w.Len() < 100 {
		w.Buffer.Write(b)
	}
	return len(b), nil
}

// The test binary is the command here. It leaves a child outside its group, which
// holds the output, and ends.
func TestEscapedChild(t *testing.T) {
	if script := os.Getenv("GITCMD_TEST_ESCAPE"); script != "" {
		child := exec.Command("/bin/sh", "-c", script)
		child.Stdout, child.SysProcAttr = os.Stdout, &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		fmt.Println("child", child.Process.Pid)
		os.Exit(0)
	}
	for name, test := range map[string]struct {
		script string
		want   error
	}{
		"silent":       {"exec sleep 60", exec.ErrWaitDelay},
		"keeps saying": {"while sleep 0.2; do echo; done", exec.ErrWaitDelay},
		"floods":       {"sleep 0.2; exec yes", context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEscapedChild$")
			cmd.Env = append(os.Environ(), "GITCMD_TEST_ESCAPE="+test.script)
			var out flooded
			done := make(chan error, 1)
			go func() { done <- run(ctx, cmd, nil, &out) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("run is blocked")
			}
			var pid int
			if _, scan := fmt.Sscanf(out.String(), "child %d", &pid); scan != nil {
				t.Fatalf("no child: %q, %v", out.String(), err)
			}
			syscall.Kill(pid, syscall.SIGKILL)
			if !errors.Is(err, test.want) {
				t.Errorf("err = %v, want %v", err, test.want)
			}
		})
	}
}
