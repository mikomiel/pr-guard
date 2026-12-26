//go:build unix

// Package procgroup runs a command so that a stop also reaches its children.
package procgroup

import (
	"os/exec"
	"syscall"
	"time"
)

// Run runs a command of exec.CommandContext in its own session, without a
// terminal to ask on. When the context ends, the whole process group gets
// SIGTERM and, after grace, SIGKILL. What is left of the group gets SIGKILL
// also after a normal end. A child that left the group is not stopped.
func Run(cmd *exec.Cmd, grace time.Duration) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	signal := func(s syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, s) }
	var deadline time.Time // Of a requested stop.
	cmd.Cancel = func() error {
		deadline = time.Now().Add(grace)
		return signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = grace // A child can keep an output open.
	if err := cmd.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	// The main process can end at once while a child still cleans up.
	for time.Now().Before(deadline) && signal(0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	signal(syscall.SIGKILL)
	return err
}
