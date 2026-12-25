//go:build unix

package adapter

import (
	"os"
	"os/exec"
	"strconv"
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

var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT", syscall.SIGILL: "SIGILL",
	syscall.SIGTRAP: "SIGTRAP", syscall.SIGABRT: "SIGABRT", syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE",
	syscall.SIGKILL: "SIGKILL", syscall.SIGUSR1: "SIGUSR1", syscall.SIGSEGV: "SIGSEGV", syscall.SIGUSR2: "SIGUSR2",
	syscall.SIGPIPE: "SIGPIPE", syscall.SIGALRM: "SIGALRM", syscall.SIGTERM: "SIGTERM", syscall.SIGXCPU: "SIGXCPU",
	syscall.SIGXFSZ: "SIGXFSZ", syscall.SIGSYS: "SIGSYS",
}

// exitStatus says how a failed program ended, as status=N or signal=NAME. A
// signal without a name here keeps its number.
func exitStatus(s *os.ProcessState) string {
	if s != nil {
		if w, ok := s.Sys().(syscall.WaitStatus); ok && w.Signaled() {
			name := signalNames[w.Signal()]
			if name == "" {
				name = strconv.Itoa(int(w.Signal()))
			}
			return "signal=" + name
		}
	}
	return "status=" + strconv.Itoa(s.ExitCode())
}
