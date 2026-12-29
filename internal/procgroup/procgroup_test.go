//go:build unix

package procgroup

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

type failWriter struct{ err error }

func (w failWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunClosesPipeOnWriteError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	boom := errors.New("write failed")
	cmd := exec.CommandContext(ctx, "sh", "-c", "head -c 300000 /dev/zero")
	cmd.Stdout = failWriter{err: boom}
	start := time.Now()
	stopped, err := Run(cmd, time.Second)
	if stopped || !errors.Is(err, boom) || time.Since(start) >= 2*time.Second {
		t.Fatalf("stopped=%t err=%v took=%v", stopped, err, time.Since(start))
	}
}
