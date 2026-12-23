//go:build unix

package adapter

import (
	"os/exec"
	"syscall"
)

const programsSupported = true

// newGroup gives the program its own session. Without a terminal, a tool that
// wants to ask for a password fails instead of waiting. The session also has a
// new group with the ID of the process.
func newGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func stopGroup(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGTERM) }
func killGroup(cmd *exec.Cmd)       { signalGroup(cmd, syscall.SIGKILL) }
func groupRuns(cmd *exec.Cmd) bool  { return signalGroup(cmd, 0) == nil }

// The kernel does not reuse a process ID while a group has that ID. Once the
// group is empty, a wrong target would need a new group leader with the same
// ID right after the exit. IDs are given out in order, so the whole range
// would have to pass in that moment.
func signalGroup(cmd *exec.Cmd, s syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, s) }
