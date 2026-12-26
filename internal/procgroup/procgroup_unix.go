//go:build unix

// Package procgroup runs a command so that a stop also reaches its children.
package procgroup

import (
	"os/exec"
	"syscall"
	"time"
)

// Supported reports whether Run can run a command.
const Supported = true

// Run runs a command of exec.CommandContext in its own session, without a
// terminal to ask on. When the context ends, the whole process group gets
// SIGTERM and, after grace, SIGKILL. What is left of the group gets SIGKILL
// also after a normal end. A child that left the group is not stopped. stopped
// says that the context ended while the command ran. cmd.Process stays nil if
// the command did not start.
func Run(cmd *exec.Cmd, grace time.Duration) (stopped bool, err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// The kernel does not reuse a process ID while a group has that ID. Once the
	// group is empty, a wrong target would need a new group leader with the same
	// ID right after the exit. IDs are given out in order, so the whole range
	// would have to pass in that moment.
	signal := func(s syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, s) }
	var deadline time.Time // Of a requested stop.
	cmd.Cancel = func() error {
		deadline = time.Now().Add(grace)
		return signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = grace // A child can keep an output open.
	if err := cmd.Start(); err != nil {
		return false, err
	}
	err = cmd.Wait()
	// The main process can end at once while a child still cleans up.
	for time.Now().Before(deadline) && signal(0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	signal(syscall.SIGKILL)
	return !deadline.IsZero(), err
}
