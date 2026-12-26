//go:build unix

package gitcmd

import (
	"os/exec"
	"syscall"
	"time"
)

const supported = true

// runGroup runs Git in its own session, without a terminal to ask on. A stop
// sends SIGTERM to the whole group, so that Git can remove its lock files, and
// later SIGKILL. A child that left the group is not stopped.
func runGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	signal := func(s syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, s) }
	var deadline time.Time // Of a requested stop.
	cmd.Cancel = func() error {
		deadline = time.Now().Add(stopGrace)
		return signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = stopGrace
	if err := cmd.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	// Git can end at once while a child of it still runs.
	for time.Now().Before(deadline) && signal(0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	signal(syscall.SIGKILL)
	return err
}
